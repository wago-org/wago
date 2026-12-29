// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_profile

package profilecmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wago-org/wago"
	"github.com/wago-org/wago/internal/profcapture"
)

func TestLoadCaptureValidatesSourcesInlineFramesAndUnwind(t *testing.T) {
	writeCapture := func(t *testing.T, im wago.CodeProfileImage) string {
		t.Helper()
		dir := t.TempDir()
		manifestData, err := json.Marshal(profcapture.Manifest{Version: 1, Complete: true, Backend: "none"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestData, 0o600); err != nil {
			t.Fatal(err)
		}
		eventsData, err := json.Marshal([]wago.CodeProfileEvent{{Kind: "load", ImageID: 1, Image: &im}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "images.json"), eventsData, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	base := wago.CodeProfileImage{
		ID: 1, ModuleID: "m", ArtifactID: "a", Base: 4096, Size: 8,
		Regions: []wago.CodeProfileRegion{{Offset: 0, Size: 8, Kind: "guest-body", Function: 0}},
	}

	badSource := base
	badSource.Sources = []wago.CodeProfileSourceRange{{Offset: 0, Size: 16, Function: 0, WasmOffset: 1}}
	if _, err := loadCapture(writeCapture(t, badSource)); err == nil {
		t.Fatal("loadCapture accepted out-of-bounds source range")
	}

	badInline := base
	badInline.Sources = []wago.CodeProfileSourceRange{{Offset: 0, Size: 4, Function: 0, WasmOffset: 1, InlineParent: 5}}
	if _, err := loadCapture(writeCapture(t, badInline)); err == nil {
		t.Fatal("loadCapture accepted dangling inline parent")
	}

	badUnwind := base
	badUnwind.Unwind = []wago.CodeProfileUnwindRange{{Offset: 0, Size: 16, CFARegister: 7, CFAOffset: 16, ReturnOffset: -8}}
	if _, err := loadCapture(writeCapture(t, badUnwind)); err == nil {
		t.Fatal("loadCapture accepted out-of-bounds unwind range")
	}
}
