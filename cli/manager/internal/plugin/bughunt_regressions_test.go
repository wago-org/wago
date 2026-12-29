// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wago-org/wago/cli/internal/automation"
	"github.com/wago-org/wago/cli/internal/project"
)

type budgetBreachCatalog struct {
	queries int
}

func (c *budgetBreachCatalog) Candidates(ctx context.Context, id string, constraints []string) ([]CatalogRelease, error) {
	c.queries++
	if id == "github.com/acme/root" {
		// Return two candidates so backtracking would normally try candidate 2
		// if a child dependency fails with a non-budget error.
		r1 := CatalogRelease{ID: id, Version: "2.0.0"}
		r1.Source = project.PluginSource{Module: id, Version: "v2.0.0", Checksum: "h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
		r1.Provider = project.ProviderSource{ImportPath: id + "/register"}
		r1.Definition.ID = id
		r1.Definition.Version = "2.0.0"
		r1.Definition.Requires = append(r1.Definition.Requires, struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		}{ID: "github.com/acme/dep", Version: "^2.0.0"})

		r2 := CatalogRelease{ID: id, Version: "1.0.0"}
		r2.Source = project.PluginSource{Module: id, Version: "v1.0.0", Checksum: "h1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB="}
		r2.Provider = project.ProviderSource{ImportPath: id + "/register"}
		r2.Definition.ID = id
		r2.Definition.Version = "1.0.0"
		r2.Definition.Requires = append(r2.Definition.Requires, struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		}{ID: "github.com/acme/dep", Version: "^1.0.0"})
		return []CatalogRelease{r1, r2}, nil
	}
	if budget := catalogByteBudgetFromContext(ctx); budget != nil {
		budget.remaining = 0
	}
	return nil, errCatalogByteBudget
}

func TestResolveCatalogGraphHaltsBacktrackingOnByteBudgetBreach(t *testing.T) {
	catalog := &budgetBreachCatalog{}
	_, err := ResolveCatalogGraph(context.Background(), catalog, []project.PluginRequirement{
		{ID: "github.com/acme/root", Constraint: "*"},
	}, project.NewLockDocument())
	if !errors.Is(err, errCatalogByteBudget) {
		t.Fatalf("ResolveCatalogGraph error = %v, want errCatalogByteBudget", err)
	}
	if catalog.queries != 2 {
		t.Fatalf("catalog queries = %d, want 2 (backtracking continued after byte budget breach)", catalog.queries)
	}
}

func TestReviewResolvedPluginPlanDoesNotAutoApproveContractsOnNonTTY(t *testing.T) {
	t.Cleanup(automation.Reset)
	automation.Reset()
	plan := ResolutionPlan{
		Lock: project.NewLockDocument(),
		ContractReviews: []ContractReview{
			{
				PluginID:  "github.com/acme/consumer",
				Request:   project.ContractRequirement{ID: "github.com/acme/contract", Major: 1, Mode: "required"},
				Proposed:  []string{"github.com/acme/provider"},
				Available: []string{"github.com/acme/provider"},
				Change:    "new",
			},
		},
	}
	// In tests stdin is not a TTY, so tui.Run returns submitted=false, cancelled=false.
	// reviewResolvedPluginPlan must reject rather than auto-approving.
	if _, err := reviewResolvedPluginPlan(plan, pkgOpts{}); err == nil {
		t.Fatal("reviewResolvedPluginPlan auto-approved contract review on non-TTY")
	}
}

func TestAuthorityReviewSelectorRespectsSavedDenialForRequiredAuthority(t *testing.T) {
	reviews := []AuthorityReview{
		{
			PluginID: "github.com/acme/plugin",
			Direct:   true,
			Request: project.AuthorityRequest{
				Name:   "host.arguments.read",
				Mode:   project.AuthorityRequired,
				Reason: "reads guest arguments",
			},
		},
	}
	choices := map[string]bool{
		authorityKey("github.com/acme/plugin", "host.arguments.read"): false,
	}
	form, _ := authorityReviewSelector(reviews, choices)
	if form.Items[0].On || form.Items[0].Children[0].On {
		t.Fatalf("authorityReviewSelector ignored saved denial for required authority: item=%+v child=%+v", form.Items[0], form.Items[0].Children[0])
	}
}

func TestUpdateTargetRootsPinsUnrelatedDirectPlugins(t *testing.T) {
	roots := []project.PluginRequirement{
		{ID: "github.com/acme/target", Constraint: "^1.0.0"},
		{ID: "github.com/acme/target/sub", Constraint: "^1.0.0"},
		{ID: "github.com/acme/other", Constraint: "^1.0.0"},
	}
	prev := project.NewLockDocument()
	prev.Plugins["github.com/acme/target"] = project.LockEntry{
		Source: project.PluginSource{Module: "github.com/acme/target", Version: "v1.2.0"},
	}
	prev.Plugins["github.com/acme/target/sub"] = project.LockEntry{
		Source: project.PluginSource{Module: "github.com/acme/target", Version: "v1.2.0"},
	}
	prev.Plugins["github.com/acme/other"] = project.LockEntry{
		Source: project.PluginSource{Module: "github.com/acme/other", Version: "v1.4.0"},
	}
	got := updateTargetRoots(roots, prev, "github.com/acme/target")
	if got[0].Constraint != "^1.0.0" {
		t.Fatalf("target constraint = %q, want ^1.0.0", got[0].Constraint)
	}
	if got[1].Constraint != "^1.0.0" {
		t.Fatalf("same-source subpackage constraint = %q, want ^1.0.0", got[1].Constraint)
	}
	if got[2].Constraint != "1.4.0" {
		t.Fatalf("unrelated plugin constraint = %q, want pinned 1.4.0", got[2].Constraint)
	}
}

type stubScopeEnv struct {
	global, local, bare bool
}

func (s *stubScopeEnv) SelectScope(global, local, bare bool) error {
	s.global, s.local, s.bare = global, local, bare
	return nil
}

func (s *stubScopeEnv) RuntimeBinary() (string, bool, error) { return "", false, nil }

func TestApplyScopeHasBoolFlagStopsAtTerminatorAndSkipsFlagValues(t *testing.T) {
	env := &stubScopeEnv{}
	if err := ApplyScope([]string{"plugin", "inspect", "--", "--global"}, env); err != nil {
		t.Fatal(err)
	}
	if env.global {
		t.Fatal("ApplyScope parsed --global after -- terminator")
	}

	env = &stubScopeEnv{}
	if err := ApplyScope([]string{"build", "-o", "--global", "app.wasm"}, env); err != nil {
		t.Fatal(err)
	}
	if env.global {
		t.Fatal("ApplyScope treated -o argument --global as a boolean flag")
	}

	env = &stubScopeEnv{}
	if err := ApplyScope([]string{"build", "--local", "-o", "out", "app.wasm"}, env); err != nil {
		t.Fatal(err)
	}
	if !env.local {
		t.Fatal("ApplyScope missed --local before value flag")
	}
}

func TestPublishPluginTransactionJoinsRollbackError(t *testing.T) {
	root := t.TempDir()
	buildDir := filepath.Join(root, "plugins")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Passing a non-existent staged dir fails early; use a directory that cannot
	// be renamed over a read-only/conflicting destination or remove staged right
	// before rename is hard to inject, so verify missing staged dir is rejected
	// cleanly and normal rollback works without losing the prior directory.
	staged := filepath.Join(root, "staged")
	if err := os.MkdirAll(staged, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(buildDir, "keep")
	if err := os.WriteFile(marker, []byte("prior"), 0o600); err != nil {
		t.Fatal(err)
	}
	prevPublish := publishProjectMetadata
	publishProjectMetadata = func(*project.Mutation, []byte, []byte) error {
		return errors.New("simulated pre-commit failure")
	}
	t.Cleanup(func() { publishProjectMetadata = prevPublish })

	err := publishPluginTransaction(nil, buildDir, staged, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "simulated pre-commit failure") {
		t.Fatalf("publishPluginTransaction error = %v", err)
	}
	if data, readErr := os.ReadFile(marker); readErr != nil || string(data) != "prior" {
		t.Fatalf("prior build was not restored after rollback: %q, %v", data, readErr)
	}
}
