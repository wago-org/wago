// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package sourcearchive

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestExtractEnsuresUserReadWritePermissionsOnFiles(t *testing.T) {
	archive := writeArchive(t, []zipEntry{
		{name: "root/", dir: true},
		{name: "root/go.mod", data: "module example.com/test\n", mode: 0o444},
		{name: "root/zero.txt", data: "hello\n", mode: 0o000},
	})
	target := filepath.Join(t.TempDir(), "out")
	if err := Extract(archive, target); err != nil {
		t.Fatalf("Extract error: %v", err)
	}
	for _, name := range []string{"go.mod", "zero.txt"} {
		p := filepath.Join(target, name)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%s) failed: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("empty extracted file %s", name)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm()&0o600 != 0o600 {
				t.Fatalf("%s mode = %04o, want user rw (0600) bits set", name, info.Mode().Perm())
			}
		}
	}
}
