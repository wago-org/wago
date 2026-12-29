// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package initcmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPluginInitValidatesStrictHTTPSHomepageAndRepositoryBeforeWritingFiles(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{
			name: "http-homepage",
			args: []string{
				"--plugin", "--yes",
				"--module", "github.com/acme/demo",
				"--name", "Demo",
				"--description", "Demo plugin",
				"--version", "0.1.0",
				"--license", "MIT",
				"--repository", "https://github.com/acme/demo",
				"--homepage", "http://example.com",
				"--author", "Alice",
			},
		},
		{
			name: "userinfo-homepage",
			args: []string{
				"--plugin", "--yes",
				"--module", "github.com/acme/demo",
				"--name", "Demo",
				"--description", "Demo plugin",
				"--version", "0.1.0",
				"--license", "MIT",
				"--repository", "https://github.com/acme/demo",
				"--homepage", "https://user:pass@example.com",
				"--author", "Alice",
			},
		},
		{
			name: "fragment-repository",
			args: []string{
				"--plugin", "--yes",
				"--module", "github.com/acme/demo",
				"--name", "Demo",
				"--description", "Demo plugin",
				"--version", "0.1.0",
				"--license", "MIT",
				"--repository", "https://github.com/acme/demo#frag",
				"--author", "Alice",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			orig, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(dir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(orig) })

			cmd := Command()
			ctx, err := cmd.Parse("wago init", tc.args)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if _, err := run(ctx, bytes.NewReader(nil), &out, false); err == nil {
				t.Fatalf("init accepted invalid URL case %s", tc.name)
			}
			for _, name := range []string{"wago.json", "go.mod", filepath.Join("register", "register.go")} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatalf("init wrote %s despite validation failure: %v", name, err)
				}
			}
		})
	}
}
