package version

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/cli/internal/tui"
	"github.com/wago-org/wago/internal/wagopaths"
)

// installFake writes a fake installed binary for ver under d.
func installFake(t *testing.T, d wago.Dirs, ver string) {
	t.Helper()
	dir := filepath.Join(d.Versions, ver)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.VersionBinary(ver), []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestVersionManagerState(t *testing.T) {
	t.Setenv("WAGO_HOME", t.TempDir())
	d := wago.DirsFor("test")

	if got := installedVersions(d); len(got) != 0 {
		t.Fatalf("expected no versions, got %v", got)
	}
	installFake(t, d, "0.3.0")
	installFake(t, d, "0.5.0")
	installFake(t, d, "0.10.0")

	got := installedVersions(d)
	want := []string{"0.3.0", "0.5.0", "0.10.0"} // numeric semver order, not lexical
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("installedVersions = %v, want %v", got, want)
	}

	if activeVersion(d) != "" {
		t.Fatal("expected no active version")
	}
	if err := setActiveVersion(d, "0.5.0"); err != nil {
		t.Fatalf("setActiveVersion: %v", err)
	}
	if activeVersion(d) != "0.5.0" {
		t.Fatalf("activeVersion = %q, want 0.5.0", activeVersion(d))
	}
}

func TestVersionStorageRejectsPathTraversal(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config:   filepath.Join(root, "config"),
		Data:     filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"),
		Cache:    filepath.Join(root, "cache"),
	}
	outside := filepath.Join(root, "data", "outside")
	if err := os.MkdirAll(filepath.Join(outside, "standard", "normal"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outside, "keep")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "standard", "normal", "wago-runtime"), []byte("outside"), 0o700); err != nil {
		t.Fatal(err)
	}

	unsafeNames := []string{
		"../outside", ".", "..", "/outside", `C:\outside`, "nested/version", `nested\version`,
		" version", "version ", "version\n", "version:", "version*", "version?", `version"`,
		"version<", "version>", "version|", "version.", "CON", "con.txt", "AUX", "NUL",
		"COM1", "com9.release", "LPT1", "lpt9.release",
	}
	for _, name := range unsafeNames {
		if _, _, _, ok := installedRuntime(d, name, wagopaths.ProfileStandard, wagopaths.BuildNormal); ok {
			t.Errorf("installedRuntime accepted unsafe version %q", name)
		}
		if err := setActiveInstallation(d, name, wagopaths.ProfileStandard, wagopaths.BuildNormal); err == nil {
			t.Errorf("setActiveInstallation accepted unsafe version %q", name)
		}
	}
	if _, err := os.Stat(d.Config); !os.IsNotExist(err) {
		t.Fatalf("invalid active version mutated config directory: %v", err)
	}
	if err := removeInstalledVersion(d, "../outside"); err == nil {
		t.Fatal("path-traversing uninstall succeeded")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("path-traversing uninstall changed outside data: %q, %v", data, err)
	}
	for _, name := range []string{
		"v1.2.3", "v1.2.3-rc.1+build", "canary", "v0.1.0-beta.2",
		"beta@0123456789abcdef0123456789abcdef01234567", "release_candidate",
	} {
		if err := validateVersionStorageName(name); err != nil {
			t.Errorf("valid version %q rejected: %v", name, err)
		}
	}
}

func TestProfileInstallationState(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	for _, profile := range []wagopaths.Profile{wagopaths.ProfileStandard, wagopaths.ProfileMinimal} {
		path := d.RunnerBinary("canary", string(profile))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("runner"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(installedProfiles(d, "canary"), ","); got != "standard/normal,minimal/normal" {
		t.Fatalf("installed profiles = %q", got)
	}
	if err := setActiveInstallation(d, "canary", wagopaths.ProfileMinimal, wagopaths.BuildNormal); err != nil {
		t.Fatal(err)
	}
	path, version, profile, build, ok := activeRunner(d)
	if !ok || version != "canary" || profile != wagopaths.ProfileMinimal || build != wagopaths.BuildNormal || path != d.RunnerBinary("canary", string(profile)) {
		t.Fatalf("active runtime = %q, %q, %q, %q, %v", path, version, profile, build, ok)
	}
}

func TestRuntimeBuildsInstallSideBySide(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	for _, build := range wagopaths.Builds {
		path := d.RuntimeBinary("canary", string(wagopaths.ProfileStandard), string(build))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(build), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := setActiveInstallation(d, "canary", wagopaths.ProfileStandard, wagopaths.BuildTiny); err != nil {
		t.Fatal(err)
	}
	path, version, profile, build, ok := activeRunner(d)
	if !ok || version != "canary" || profile != wagopaths.ProfileStandard || build != wagopaths.BuildTiny {
		t.Fatalf("active runtime = %q, %q, %q, %q, %v", path, version, profile, build, ok)
	}
	if want := d.RuntimeBinary("canary", "standard", "tiny"); path != want {
		t.Fatalf("active path = %q, want %q", path, want)
	}
}

func TestVersionUseDoesNotShowInstallationLocation(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	path := d.RunnerBinary("canary", string(wagopaths.ProfileMinimal))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("runner"), 0o755); err != nil {
		t.Fatal(err)
	}

	oldStdout := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = write
	t.Cleanup(func() { os.Stdout = oldStdout })
	vmUse(d, "canary", wagopaths.ProfileMinimal, wagopaths.BuildNormal)
	_ = write.Close()
	os.Stdout = oldStdout
	output, err := io.ReadAll(read)
	_ = read.Close()
	if err != nil {
		t.Fatal(err)
	}
	if text := string(output); !strings.Contains(text, "Using Wago Canary (minimal/normal)") {
		t.Fatalf("version use output missing result:\n%s", text)
	} else if strings.Contains(text, "location") || strings.Contains(text, path) {
		t.Fatalf("version use unexpectedly showed installation location:\n%s", text)
	}
}

func TestInstallShowsInstallationLocation(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	path := d.RunnerBinary("v0.2.0", string(wagopaths.ProfileStandard))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("runner"), 0o755); err != nil {
		t.Fatal(err)
	}

	oldStdout := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = write
	t.Cleanup(func() { os.Stdout = oldStdout })
	installVersion(d, "v0.2.0", wagopaths.ProfileStandard, wagopaths.BuildNormal, false, true, "no")
	_ = write.Close()
	os.Stdout = oldStdout
	output, err := io.ReadAll(read)
	_ = read.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Wago v0.2.0 (standard/normal) is already installed", "location", displayPath(path)} {
		if !strings.Contains(string(output), want) {
			t.Fatalf("version install output missing %q:\n%s", want, output)
		}
	}
}

func TestPromptYesNoDefaultsYesAndAcceptsNo(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{"y", true},
		{"YES\n", true},
		{"n\n", false},
		{"\n", true},
		{"", false},
		{"unexpected\n", false},
	} {
		var out bytes.Buffer
		if got := promptYesNo(strings.NewReader(tt.input), &out, "Use it?"); got != tt.want {
			t.Fatalf("promptYesNo(%q) = %v, want %v", tt.input, got, tt.want)
		}
		if got := out.String(); got != "Use it? [Y/n] " {
			t.Fatalf("prompt output = %q", got)
		}
	}
}

func TestReleaseAssetVersionCanonicalizesNumericShorthand(t *testing.T) {
	if got := releaseAssetVersion("1.2.3"); got != "v1.2.3" {
		t.Fatalf("releaseAssetVersion(1.2.3) = %q, want v1.2.3", got)
	}
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	bin := d.RuntimeBinary("v1.2.3", string(wagopaths.ProfileStandard), string(wagopaths.BuildNormal))
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeInstalledVersion(d, "1.2.3"); err != nil {
		t.Fatalf("removeInstalledVersion(1.2.3) failed for installed v1.2.3: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.Versions, "v1.2.3")); !os.IsNotExist(err) {
		t.Fatalf("v1.2.3 directory survived uninstall: %v", err)
	}
}

func TestUseInstalledPickerUsesRadioButtonsAndDefaultsYes(t *testing.T) {
	p := useInstalledPicker("canary", wagopaths.ProfileMinimal, wagopaths.BuildTiny)
	if got := p.Selected(); got != "yes" {
		t.Fatalf("default selection = %q, want yes", got)
	}
	frame := p.Frame()
	for _, want := range []string{"Use Wago Canary (minimal/tiny) now?", "› ◉ Yes", "○ No", "↑/↓ move · enter/→ select · ←/esc cancel"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("use picker missing %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "browse") {
		t.Fatalf("flat radio picker should not advertise drill-down:\n%s", frame)
	}
}

func TestOfferUseUpdatedPromptsEvenWhenChannelIsCurrentAndDefaultsYes(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	path := d.RuntimeBinary("beta", "standard", "normal")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := setActiveInstallation(d, "beta", wagopaths.ProfileStandard, wagopaths.BuildNormal); err != nil {
		t.Fatal(err)
	}

	oldStdin, oldStdout := os.Stdin, os.Stdout
	inputRead, inputWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outputRead, outputWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Stdin, os.Stdout = oldStdin, oldStdout
	})
	if _, err := inputWrite.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	_ = inputWrite.Close()
	os.Stdin, os.Stdout = inputRead, outputWrite
	offerUseUpdated(d, "beta", wagopaths.ProfileStandard, wagopaths.BuildNormal, "")
	_ = outputWrite.Close()
	os.Stdin, os.Stdout = oldStdin, oldStdout
	output, err := io.ReadAll(outputRead)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(output); !strings.Contains(text, "Use Wago Beta (standard/normal) now? [Y/n]") || !strings.Contains(text, "Using Wago Beta") {
		t.Fatalf("updated-version prompt/output = %q", text)
	}
}

func TestUpdateChannelPickerDefaultsToCurrentChannel(t *testing.T) {
	p := updateChannelPicker("beta")
	if got := p.Selected(); got != "beta" {
		t.Fatalf("selected channel = %q, want beta", got)
	}
	frame := p.Frame()
	for _, want := range []string{"Update Wago channel", "Canary", "Beta", "enter/→ select"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("update picker missing %q:\n%s", want, frame)
		}
	}
	if done, cancelled := p.Apply(tui.KeyRight); !done || cancelled {
		t.Fatalf("right submit = done %v, cancelled %v", done, cancelled)
	}
}

func TestUninstallVersionPickerListsAllVersionsAndCurrent(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	for _, version := range []string{"canary", "beta", "v0.2.0"} {
		path := d.RuntimeBinary(version, "standard", "normal")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("runtime"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := setActiveInstallation(d, "beta", wagopaths.ProfileStandard, wagopaths.BuildNormal); err != nil {
		t.Fatal(err)
	}
	m := uninstallVersionPicker(d, installedVersions(d))
	if len(m.Items) != 3 {
		t.Fatalf("uninstall items = %d, want 3", len(m.Items))
	}
	frame := m.Frame()
	for _, want := range []string{"Uninstall Wago versions", "canary", "beta", "v0.2.0", "current", "space toggle", "a toggle all", "enter/→ uninstall"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("uninstall picker missing %q:\n%s", want, frame)
		}
	}
}

func TestInstalledVersionPickerShowsCurrentProfileAndBrowsesProfiles(t *testing.T) {
	root := t.TempDir()
	d := wagopaths.Dirs{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Versions: filepath.Join(root, "data", "versions"), Cache: filepath.Join(root, "cache"),
	}
	installProfile := func(version string, profile wagopaths.Profile) {
		t.Helper()
		path := d.RunnerBinary(version, string(profile))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("runner"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	installProfile("canary", wagopaths.ProfileStandard)
	installProfile("v0.1.0-beta.1", wagopaths.ProfileMinimal)
	if err := setActiveInstallation(d, "canary", wagopaths.ProfileStandard, wagopaths.BuildNormal); err != nil {
		t.Fatal(err)
	}

	p := installedVersionPicker(d, installedVersions(d))
	frame := p.Frame()
	for _, want := range []string{
		"Select installed Wago version",
		"› ◉ canary        (standard/normal) →  current",
		"current",
		"○ v0.1.0-beta.1 (minimal/normal)  →",
		"→ select/browse",
	} {
		if !strings.Contains(frame, want) {
			t.Fatalf("installed picker missing %q:\n%s", want, frame)
		}
	}
	if done, cancelled := p.Apply(tui.KeyRight); done || cancelled {
		t.Fatalf("right arrow unexpectedly finished picker")
	}
	profiles := p.Frame()
	for _, want := range []string{
		"Standard", "Minimal",
		"Everything", "Run only",
		"current", "not installed", "←/esc back",
	} {
		if !strings.Contains(profiles, want) {
			t.Fatalf("profile picker missing %q:\n%s", want, profiles)
		}
	}
	if got, want := p.Selected(), installedSelectionValue("canary", wagopaths.ProfileStandard, wagopaths.BuildNormal); got != want {
		t.Fatalf("selected profile = %q, want %q", got, want)
	}
	p.Apply(tui.KeyDown)
	if got, want := p.Selected(), installedSelectionValue("canary", wagopaths.ProfileMinimal, wagopaths.BuildNormal); got != want {
		t.Fatalf("switched profile = %q, want %q", got, want)
	}
}

func TestInstalledWagoLabel(t *testing.T) {
	tests := []struct {
		requested string
		resolved  string
		profile   wagopaths.Profile
		build     wagopaths.Build
		want      string
	}{
		{"canary", "v0.1.0-canary.g7d8c58a", wagopaths.ProfileStandard, wagopaths.BuildTiny, "Wago Canary (7d8c58a/standard/tiny)"},
		{"v0.1.0-beta.1", "v0.1.0-beta.1", wagopaths.ProfileMinimal, wagopaths.BuildNormal, "Wago Beta (minimal/normal)"},
		{"v0.2.0", "v0.2.0", wagopaths.ProfileStandard, wagopaths.BuildNormal, "Wago v0.2.0 (standard/normal)"},
	}
	for _, tt := range tests {
		if got := installedWagoLabel(tt.requested, tt.resolved, tt.profile, tt.build); got != tt.want {
			t.Fatalf("installedWagoLabel(%q, %q, %q) = %q, want %q", tt.requested, tt.resolved, tt.profile, got, tt.want)
		}
	}
}

func TestUpdateVersionTarget(t *testing.T) {
	tests := []struct {
		name         string
		active       string
		args         []string
		beta, canary bool
		want         string
		wantErr      string
	}{
		{name: "active canary", active: "canary", want: "canary"},
		{name: "named beta", active: "0.5.0", args: []string{"beta"}, want: "beta"},
		{name: "active pinned", active: "0.5.0", wantErr: "is pinned"},
		{name: "named pinned", active: "0.5.0", args: []string{"0.6.0"}, wantErr: "is pinned"},
		{name: "beta", active: "0.5.0", beta: true, want: "beta"},
		{name: "canary", active: "0.5.0", canary: true, want: "canary"},
		{name: "missing active", wantErr: "no active version"},
		{name: "both channels", beta: true, canary: true, wantErr: "cannot be used together"},
		{name: "channel plus version", args: []string{"0.6.0"}, beta: true, wantErr: "cannot be used with [version]"},
		{name: "too many versions", args: []string{"0.5.0", "0.6.0"}, wantErr: "at most one"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := updateVersionTarget(tt.active, tt.args, tt.beta, tt.canary)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("updateVersionTarget() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("updateVersionTarget() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("updateVersionTarget() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInstallPickerHidesImmutableChannelTagsAtTopLevel(t *testing.T) {
	tags := []string{"v0.1.0-beta.2", "v0.1.4", "v0.1.0-canary.gcafef00", "v0.1.0-beta.1", "v0.2.0", "0.1.0", "canary"}
	if got, want := stableReleaseNames(tags), []string{"v0.2.0", "v0.1.4", "v0.1.0"}; !slices.Equal(got, want) {
		t.Fatalf("stableReleaseNames = %v, want %v", got, want)
	}
	if got, want := channelReleaseNames(tags, "beta"), []string{"v0.1.0-beta.2", "v0.1.0-beta.1"}; !slices.Equal(got, want) {
		t.Fatalf("channelReleaseNames = %v, want %v", got, want)
	}
	releases := []remoteRelease{
		{TagName: "v0.1.0-beta.2", TargetCommitish: "7d8c58a123456789012345678901234567890123", PublishedAt: "2026-07-28T08:31:22Z"},
		{TagName: "v0.1.4", PublishedAt: "2026-06-30T12:00:00Z"},
		{TagName: "v0.1.0-canary.gcafef00", PublishedAt: "2026-07-28T00:48:44Z"},
		{TagName: "v0.1.0-beta.1", PublishedAt: "2026-07-11T08:31:22Z"},
		{TagName: "v0.2.0", PublishedAt: "2026-07-28T08:31:22Z"},
		{TagName: "0.1.0", PublishedAt: "2026-06-01T12:00:00Z"},
		{TagName: "canary"},
	}
	commits := []remoteCommit{{SHA: "cafef00123456789012345678901234567890123"}, {SHA: "deadbee123456789012345678901234567890123"}}
	commits[0].Commit.Author.Date = "2026-07-28T00:48:44Z"
	commits[1].Commit.Author.Date = "2026-07-27T00:48:44Z"
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	items := versionPickerItemsWithCommits(releases, commits, now)
	if got, want := []string{items[0].Label, items[1].Label, items[2].Label}, []string{"Official", "Beta", "Canary"}; !slices.Equal(got, want) {
		t.Fatalf("channel order = %v, want %v", got, want)
	}
	if got, want := []string{items[2].Children[0].Value, items[2].Children[1].Value, items[2].Children[2].Value}, []string{"canary", canaryCommitTarget(commits[0].SHA), canaryCommitTarget(commits[1].SHA)}; !slices.Equal(got, want) {
		t.Fatalf("canary picker children = %v, want %v", got, want)
	}
	if got, want := []string{items[0].Children[0].Value, items[0].Children[1].Value, items[0].Children[2].Value}, []string{"latest", "v0.2.0", "v0.1.4"}; !slices.Equal(got, want) {
		t.Fatalf("latest picker children = %v, want %v", got, want)
	}
	beta := items[1].Children[1]
	if beta.Label != "v0.1.0-beta.2" || beta.Value != "v0.1.0-beta.2" || beta.Description != "07/28/2026  1d ago" {
		t.Fatalf("beta picker item = %#v", beta)
	}
	canary := items[2].Children[1]
	if canary.Label != "canary-cafef00" || canary.Description != "07/28/2026  1d ago" {
		t.Fatalf("canary picker item = %#v", canary)
	}
	if got := releaseAssetVersion(canary.Value); got != canary.Value {
		t.Fatalf("canary commit release asset = %q", got)
	}
	if got := releasePickerLabel("canary"); got != "canary" {
		t.Fatalf("releasePickerLabel(canary) = %q", got)
	}
}

func TestRemoteReleasePickerAcceptsOnlyCanonicalPublishedTags(t *testing.T) {
	var releases []remoteRelease
	if err := json.Unmarshal([]byte(`[
		{"tag_name":"v1.2.3"},
		{"tag_name":"v1.2.3"},
		{"tag_name":"1.2.4"},
		{"tag_name":"V1.2.5"},
		{"tag_name":" v1.2.6"},
		{"tag_name":"v1.2.7 "},
		{"tag_name":"v2.0.0-rc.1"},
		{"tag_name":"v3.0.0","prerelease":true},
		{"tag_name":"v4.0.0","draft":true},
		{"tag_name":"v2.0.0-BETA.3"},
		{"tag_name":"v2.0.0-beta.2 "},
		{"tag_name":"v2.0.0-beta.1"},
		{"tag_name":"v0.1.0-CANARY.Gdeadbee"},
		{"tag_name":"V0.1.0-canary.gcafef00"},
		{"tag_name":"v0.1.0-canary.gcafef00"}
	]`), &releases); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		channel string
		want    []string
	}{
		{channel: "", want: []string{"v1.2.3"}},
		{channel: "beta", want: []string{"v2.0.0-beta.1"}},
		{channel: "canary", want: []string{"v0.1.0-canary.gcafef00"}},
	} {
		items := releasePickerItems(releases, test.channel, time.Time{})
		got := make([]string, len(items))
		for index := range items {
			got[index] = items[index].Value
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("releasePickerItems(channel %q) = %q, want %q", test.channel, got, test.want)
		}
	}

	resolved, sourceOnly, err := resolveRunnerVersion("1.2.2", nil)
	if err != nil || sourceOnly || resolved != "v1.2.2" {
		t.Fatalf("numeric CLI shorthand resolved to %q, source-only %v, error %v", resolved, sourceOnly, err)
	}
	const sha = "deadbee123456789012345678901234567890123"
	resolved, sourceOnly, err = resolveRunnerVersion("canary@"+sha, nil)
	if err != nil || !sourceOnly || resolved != "canary@"+sha {
		t.Fatalf("rolling canary resolved to %q, source-only %v, error %v", resolved, sourceOnly, err)
	}
}

func TestInstallPickerMovesUnavailableChannelsToBottom(t *testing.T) {
	releases := []remoteRelease{{TagName: "v0.2.0", PublishedAt: "2026-07-28T08:31:22Z"}}
	items := installPickerItemsWithCommits(releases, nil, time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC))
	if got, want := []string{items[0].Label, items[1].Label, items[2].Label, items[3].Label}, []string{"Official", "v0.2.0", "Beta", "Canary"}; !slices.Equal(got, want) {
		t.Fatalf("picker order = %v, want %v", got, want)
	}
	for _, item := range items[2:] {
		if !item.Disabled || item.Description != "no releases available" || len(item.AcceptItems) != 0 || len(item.Children) != 0 {
			t.Fatalf("unavailable channel is selectable: %#v", item)
		}
	}
	p := tui.NewPicker("Install Wago version", items)
	p.Apply(tui.KeyDown)
	p.Apply(tui.KeyDown)
	if got := p.Selected(); got != "v0.2.0" {
		t.Fatalf("picker moved onto unavailable channel: %q", got)
	}
}

func TestInstallPickerIncludesBetaReleasesWithBranchTargets(t *testing.T) {
	releases := []remoteRelease{
		{TagName: "v0.1.0-beta.6", TargetCommitish: "main", PublishedAt: "2026-09-10T22:36:40Z"},
		{TagName: "v0.1.0-beta.5", TargetCommitish: "main", PublishedAt: "2026-09-10T21:58:04Z"},
	}
	items := versionPickerItemsWithCommits(releases, nil, time.Date(2026, 9, 10, 23, 0, 0, 0, time.UTC))
	for _, item := range items {
		if item.Value != "beta" {
			continue
		}
		if item.Disabled {
			t.Fatal("Beta channel is disabled")
		}
		got := make([]string, len(item.Children))
		for index := range item.Children {
			got[index] = item.Children[index].Label
		}
		if want := []string{"latest", "v0.1.0-beta.6", "v0.1.0-beta.5"}; !slices.Equal(got, want) {
			t.Fatalf("Beta releases = %v, want %v", got, want)
		}
		return
	}
	t.Fatal("Beta channel is missing")
}

func TestInstallPickerProfilePageReturnsToReleasePage(t *testing.T) {
	releases := []remoteRelease{
		{TagName: "v0.2.0", PublishedAt: "2026-07-27T08:31:22Z"},
	}
	commits := []remoteCommit{{SHA: "7d8c58a123456789012345678901234567890123"}}
	commits[0].Commit.Author.Date = "2026-07-28T08:31:22Z"
	p := tui.NewPicker("Install Wago version", installPickerItemsWithCommits(releases, commits, time.Now()))
	p.Apply(tui.KeyDown)  // choose Canary
	p.Apply(tui.KeyRight) // browse canary releases
	p.Apply(tui.KeyDown)  // choose the immutable canary build
	if done, cancelled := p.Apply(tui.KeyAccept); done || cancelled {
		t.Fatalf("release accept unexpectedly finished picker")
	}
	if frame := p.Frame(); !strings.Contains(frame, "Choose Wago profile") || !strings.Contains(frame, "Standard") || !strings.Contains(frame, "←/esc back") {
		t.Fatalf("profile page is incomplete:\n%s", frame)
	}
	if done, cancelled := p.Apply(tui.KeyLeft); done || cancelled || p.Depth() != 2 {
		t.Fatalf("left did not return to release page: done %v, cancelled %v, pages %d", done, cancelled, p.Depth())
	}
	p.Apply(tui.KeyAccept)
	p.Apply(tui.KeyDown) // Minimal
	if done, cancelled := p.Apply(tui.KeyAccept); done || cancelled {
		t.Fatalf("profile accept unexpectedly finished picker")
	}
	if frame := p.Frame(); !strings.Contains(frame, "Choose Wago build") || !strings.Contains(frame, "Normal") || !strings.Contains(frame, "Tiny") {
		t.Fatalf("build page is incomplete:\n%s", frame)
	}
	p.Apply(tui.KeyDown) // Tiny
	if done, cancelled := p.Apply(tui.KeyAccept); !done || cancelled {
		t.Fatalf("build accept = done %v, cancelled %v", done, cancelled)
	}
	version, profile, build, ok := parseInstalledSelection(p.Selected())
	if !ok || version != canaryCommitTarget(commits[0].SHA) || profile != wagopaths.ProfileMinimal || build != wagopaths.BuildTiny {
		t.Fatalf("install selection = %q, %q, %q, %v", version, profile, build, ok)
	}
}

func TestPaginatedInstallPickerKeepsChannelsSelectableAndLoadActionsTerminal(t *testing.T) {
	items := paginatedInstallPickerItems(nil, nil, time.Now(), true, true)
	if len(items) != 4 {
		t.Fatalf("root picker items = %d, want 4", len(items))
	}
	tests := []struct {
		name       string
		item       tui.Item
		channel    string
		loadAction string
	}{
		{name: "official", item: items[0], channel: "latest", loadAction: pickerLoadMoreReleases},
		{name: "beta", item: items[1], channel: "beta", loadAction: pickerLoadMoreReleases},
		{name: "canary", item: items[2], channel: "canary", loadAction: pickerLoadMoreCommits},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if len(test.item.Children) != 2 {
				t.Fatalf("children = %d, want channel and load action", len(test.item.Children))
			}
			if test.item.Children[0].Value != test.channel || len(test.item.Children[0].AcceptItems) == 0 {
				t.Fatalf("channel child = %#v", test.item.Children[0])
			}
			load := test.item.Children[1]
			if load.Value != test.loadAction || len(load.AcceptItems) != 0 || len(load.Children) != 0 {
				t.Fatalf("load action = %#v", load)
			}
		})
	}
	load := items[len(items)-1]
	if load.Value != pickerLoadMoreReleases || len(load.AcceptItems) != 0 || len(load.Children) != 0 {
		t.Fatalf("root load action = %#v", load)
	}
}

func TestRelativeReleaseAgeUsesCompactElapsedUnits(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		published time.Time
		want      string
	}{
		{now.Add(-18 * time.Minute), "18m ago"},
		{now.Add(-18 * time.Hour), "18h ago"},
		{now.Add(-(6*24*time.Hour + 2*time.Hour)), "6d ago"},
		{now.Add(-(400 * 24 * time.Hour)), "1y ago"},
		{now.Add(-(800 * 24 * time.Hour)), "2y ago"},
		{now.Add(18 * time.Minute), "in 18m"},
		{now.Add(800 * 24 * time.Hour), "in 2y"},
	}
	for _, tt := range tests {
		if got := relativeReleaseAge(tt.published, now); got != tt.want {
			t.Fatalf("relativeReleaseAge(%s) = %q, want %q", tt.published, got, tt.want)
		}
	}
}

func TestRISCV64InstallBuildSelection(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "riscv64" {
		t.Skip("native riscv64 build selection")
	}
	if _, err := requestedBuild("tiny"); err == nil {
		t.Fatal("TinyGo install accepted on riscv64")
	}
	if got := availableBuilds(); !slices.Equal(got, []wagopaths.Build{wagopaths.BuildNormal}) {
		t.Fatalf("available builds = %v", got)
	}
	dir := t.TempDir()
	if err := installRunnerPayload("canary", wagopaths.ProfileStandard, wagopaths.BuildTiny, filepath.Join(dir, "runtime"), false, nil); err == nil || !strings.Contains(err.Error(), "--build normal") {
		t.Fatalf("unsupported install did not fail before discovery: %v", err)
	}
}
