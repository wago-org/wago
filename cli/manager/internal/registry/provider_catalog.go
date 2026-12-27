// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/project"
	"github.com/wago-org/wago/internal/atomicfile"
)

const providerCatalogFileLimit = 2 << 20

type providerCatalogBuild struct {
	generated []byte
	providers []publishProvider
	version   string
	path      string
}

func registryCatalogContext(ctx context.Context, request CatalogRequest) {
	if err := generateProviderCatalog(ctx, request); err != nil {
		fatal("catalog: %v", err)
	}
}

func generateProviderCatalog(ctx context.Context, request CatalogRequest) error {
	manifestPath := request.Manifest
	if manifestPath == "" {
		manifestPath = project.File
	}
	_, metadata, err := readPublishManifest(manifestPath)
	if err != nil {
		return err
	}
	catalog, err := buildProviderCatalog(ctx, manifestPath, metadata)
	if err != nil {
		return err
	}
	if request.Check {
		if err := checkProviderCatalogCurrent(catalog); err != nil {
			return err
		}
		fmt.Printf("%s %s is current (%d provider%s)\n", cyan("✓"), catalog.path, len(catalog.providers), pluralRegistry(len(catalog.providers)))
		return nil
	}
	if err := atomicfile.ReplaceFileWithMode(catalog.path, atomicfile.Options{Mode: 0o644}, func(writer io.Writer) error {
		_, err := writer.Write(catalog.generated)
		return err
	}); err != nil {
		return fmt.Errorf("write %s: %w", catalog.path, err)
	}
	fmt.Printf("%s Wrote %s with %d provider%s\n", cyan("✓"), catalog.path, len(catalog.providers), pluralRegistry(len(catalog.providers)))
	return nil
}

func buildProviderCatalog(ctx context.Context, manifestPath string, metadata publishMetadata) (providerCatalogBuild, error) {
	generated, providers, err := generateLocalProviderCatalog(ctx, filepath.Dir(manifestPath), metadata)
	if err != nil {
		return providerCatalogBuild{}, err
	}
	version, err := catalogVersion(metadata.Version, providers)
	if err != nil {
		return providerCatalogBuild{}, err
	}
	if err := validatePublishProviders(providers, metadata, version); err != nil {
		return providerCatalogBuild{}, err
	}
	return providerCatalogBuild{
		generated: generated,
		providers: providers,
		version:   version,
		path:      filepath.Join(filepath.Dir(manifestPath), wago.ProviderCatalogFile),
	}, nil
}

func checkProviderCatalogCurrent(catalog providerCatalogBuild) error {
	committed, err := readRegularFile(catalog.path, providerCatalogFileLimit)
	if err != nil {
		return fmt.Errorf("%s is missing or unreadable: %v (run: wago plugin catalog)", catalog.path, err)
	}
	if !bytes.Equal(committed, catalog.generated) {
		return fmt.Errorf("%s is stale (run: wago plugin catalog)", catalog.path)
	}
	return nil
}

func readPublishManifest(path string) (map[string]any, publishMetadata, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, publishMetadata{}, fmt.Errorf("reading manifest: %w", err)
	}
	manifest, metadata, _, err := parsePublishManifest(raw)
	if err != nil {
		return nil, publishMetadata{}, fmt.Errorf("%s: %w", path, err)
	}
	return manifest, metadata, nil
}

func catalogVersion(declared string, providers []publishProvider) (string, error) {
	if version := strings.TrimSpace(declared); version != "" {
		return version, nil
	}
	if len(providers) == 0 {
		return "", errors.New("provider catalog returned no providers")
	}
	version := providers[0].Definition.Version
	for _, provider := range providers[1:] {
		if strings.TrimPrefix(provider.Definition.Version, "v") != strings.TrimPrefix(version, "v") {
			return "", fmt.Errorf("provider versions disagree: %s uses %s while %s uses %s", providers[0].Definition.ID, version, provider.Definition.ID, provider.Definition.Version)
		}
	}
	return version, nil
}

func generateLocalProviderCatalog(ctx context.Context, moduleRoot string, metadata publishMetadata) ([]byte, []publishProvider, error) {
	root, err := filepath.Abs(moduleRoot)
	if err != nil {
		return nil, nil, err
	}
	module, err := modulePathFromGoMod(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, nil, err
	}
	if module != metadata.Module {
		return nil, nil, fmt.Errorf("go.mod module is %q, but wago.json package.module is %q", module, metadata.Module)
	}
	workspace, err := os.MkdirTemp("", "wago-provider-catalog-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(workspace)
	outputPath := filepath.Join(workspace, "catalog.json")
	source := fmt.Sprintf(`package main

import (
	"fmt"
	"os"

	wago "github.com/wago-org/wago"
	providers %s
)

func main() {
	data, err := wago.EncodeProviderCatalog(%s, providers.Providers())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(os.Args[1], data, 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`, strconv.Quote(metadata.Module+"/register"), strconv.Quote(metadata.Module+"/register"))
	runnerPath := filepath.Join(workspace, "main.go")
	if err := os.WriteFile(runnerPath, []byte(source), 0o600); err != nil {
		return nil, nil, err
	}
	tempGoMod := filepath.Join(workspace, "go.mod")
	if err := copyModuleFilesForModfile(root, tempGoMod); err != nil {
		return nil, nil, err
	}
	command := exec.CommandContext(ctx, "go", "run", "-mod=mod", "-modfile="+tempGoMod, runnerPath, outputPath)
	command.Dir = root
	command.Env = appendEnvironment(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local")
	automation.ConfigureCommand(command)
	output, err := command.CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("run %s/register catalog: %w: %s", metadata.Module, err, strings.TrimSpace(string(output)))
	}
	generated, err := readRegularFile(outputPath, providerCatalogFileLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("read generated provider catalog: %w", err)
	}
	document, err := wago.DecodeProviderCatalog(generated)
	if err != nil {
		return nil, nil, fmt.Errorf("decode generated provider catalog: %w", err)
	}
	providers := providerEntries(document.Providers)
	return generated, providers, nil
}

func providerEntries(entries []wago.ProviderCatalogEntry) []publishProvider {
	providers := make([]publishProvider, len(entries))
	for index, entry := range entries {
		providers[index] = publishProvider(entry)
	}
	return providers
}

func appendEnvironment(environment []string, values ...string) []string {
	names := make(map[string]struct{}, len(values))
	for _, value := range values {
		name, _, _ := strings.Cut(value, "=")
		names[name] = struct{}{}
	}
	result := make([]string, 0, len(environment)+len(values))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := names[name]; !replaced {
			result = append(result, entry)
		}
	}
	return append(result, values...)
}

func copyModuleFilesForModfile(root, dstGoMod string) error {
	rawMod, err := readRegularFile(filepath.Join(root, "go.mod"), 1<<20)
	if err != nil {
		return fmt.Errorf("read go.mod: %w", err)
	}
	rewritten := rewriteRelativeReplaceTargets(string(rawMod), root)
	if err := os.WriteFile(dstGoMod, []byte(rewritten), 0o600); err != nil {
		return err
	}
	srcSum := filepath.Join(root, "go.sum")
	if rawSum, err := readRegularFile(srcSum, 16<<20); err == nil {
		dstSum := strings.TrimSuffix(dstGoMod, ".mod") + ".sum"
		if err := os.WriteFile(dstSum, rawSum, 0o600); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read go.sum: %w", err)
	}
	return nil
}

func rewriteRelativeReplaceTargets(contents, root string) string {
	lines := strings.Split(contents, "\n")
	for index, line := range lines {
		before, after, ok := strings.Cut(line, "=>")
		if !ok {
			continue
		}
		comment := ""
		rest := strings.TrimSpace(after)
		target, trailing := splitGoModToken(rest)
		if strings.HasPrefix(trailing, "//") {
			comment = " " + trailing
		}
		if target == "" {
			continue
		}
		quoted := strings.HasPrefix(target, "\"") || strings.HasPrefix(target, "`")
		unquoted := target
		if quoted {
			var err error
			unquoted, err = strconv.Unquote(target)
			if err != nil {
				continue
			}
		}
		if unquoted == "." || unquoted == ".." || strings.HasPrefix(unquoted, "./") || strings.HasPrefix(unquoted, "../") || strings.HasPrefix(unquoted, `.\`) || strings.HasPrefix(unquoted, `..\`) {
			abs := filepath.Clean(filepath.Join(root, filepath.FromSlash(unquoted)))
			if quoted || strings.ContainsAny(abs, " \t") {
				abs = strconv.Quote(abs)
			}
			lines[index] = before + "=> " + abs + comment
		}
	}
	return strings.Join(lines, "\n")
}

func splitGoModToken(value string) (token, rest string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", ""
	}
	switch value[0] {
	case '"':
		escaped := false
		for i := 1; i < len(value); i++ {
			if escaped {
				escaped = false
				continue
			}
			if value[i] == '\\' {
				escaped = true
				continue
			}
			if value[i] == '"' {
				return value[:i+1], strings.TrimSpace(value[i+1:])
			}
		}
		return value, ""
	case '`':
		if end := strings.IndexByte(value[1:], '`'); end >= 0 {
			return value[:end+2], strings.TrimSpace(value[end+2:])
		}
		return value, ""
	default:
		if comment := strings.Index(value, "//"); comment >= 0 {
			return strings.TrimSpace(value[:comment]), strings.TrimSpace(value[comment:])
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			return "", ""
		}
		token = fields[0]
		return token, strings.TrimSpace(strings.TrimPrefix(value, token))
	}
}

func modulePathFromGoMod(path string) (string, error) {
	raw, err := readRegularFile(path, 1<<20)
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") || strings.HasPrefix(line, "module\t") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "module"))
			module, trailing := splitGoModToken(rest)
			if trailing != "" && !strings.HasPrefix(trailing, "//") {
				return "", fmt.Errorf("%s has invalid module directive", path)
			}
			if strings.HasPrefix(module, "\"") || strings.HasPrefix(module, "`") {
				unquoted, err := strconv.Unquote(module)
				if err != nil {
					return "", fmt.Errorf("%s has invalid quoted module directive: %w", path, err)
				}
				module = unquoted
			}
			if module == "" {
				break
			}
			return module, nil
		}
	}
	return "", fmt.Errorf("%s has no module directive", path)
}

func readRegularFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return data, nil
}
