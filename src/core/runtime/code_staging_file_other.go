// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (!linux || (!amd64 && !arm64 && !(riscv64 && !wago_target_tinygo)) || tinygo) && !(darwin && arm64 && !tinygo)

package runtime

import (
	"errors"
	"os"
	"syscall"
)

const codeStagingFileSupported = false
const codeStagingLargeDarwin = false

type codeStagingFile struct{}

func newCodeStagingFile(int) (*codeStagingFile, []byte) { return nil, nil }
func (*codeStagingFile) mapCode(int) ([]byte, error) {
	return nil, errors.New("jit: executable file staging is unavailable")
}
func (*codeStagingFile) reclaimPrefix([]byte, int) {}
func (*codeStagingFile) reclaimImage([]byte, int)  {}
func (*codeStagingFile) close()                    {}

func (*codeStagingFile) resetReclaim() {}

func (*codeStagingFile) writeAt([]byte, int64) (int, error) { return 0, syscall.EINVAL }

func (*codeStagingFile) duplicateFile() (*os.File, error) { return nil, nil }
