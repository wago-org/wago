// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"path/filepath"
	goruntime "runtime"
	"sync"

	sha256 "github.com/wago-org/wago/internal/sha256lite"
	"github.com/wago-org/wago/src/core/codeimage"
	wruntime "github.com/wago-org/wago/src/core/runtime"
)

const precompileCacheABIVersion = "wago-precompile-v1"

// WithCodeCacheDir returns a copy of RuntimeConfig that caches and loads
// page-aligned `.wago` precompiled native code artifacts in dir. Cache hits
// verify the embedded SHA-256 IntegrityDigest, skip Railshot codegen, and
// zero-copy mmap(PROT_READ|PROT_EXEC) the code pages on Linux (falling back to
// MapCode on platforms requiring MAP_JIT). Passing "" disables disk caching.
func (c *RuntimeConfig) WithCodeCacheDir(dir string) *RuntimeConfig {
	cp := c.clone()
	cp.codeCacheDir = dir
	return cp
}

// sealedCodeImage wraps an already-executable mapping (from MapFileCode or
// MapCode) as a codeimage.Image so aaa_hot_source_compilation_enabled.go can
// take ownership without re-copying or re-sealing.
type sealedCodeImage struct {
	mu    sync.Mutex
	mem   []byte
	base  uintptr
	taken bool
}

func (s *sealedCodeImage) Take() ([]byte, uintptr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken || s.mem == nil {
		return nil, 0, errors.New("codeimage: already taken or closed")
	}
	s.taken = true
	mem, base := s.mem, s.base
	s.mem = nil
	s.base = 0
	return mem, base, nil
}

func (s *sealedCodeImage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken || s.mem == nil {
		return nil
	}
	mem := s.mem
	s.mem = nil
	s.base = 0
	return wruntime.Unmap(mem)
}

func computeCodeCacheKey(wasmBytes []byte, cfg *RuntimeConfig, boundsMode BoundsCheckMode, elide, interruptible bool, pgoWeights []uint64) [32]byte {
	var buf []byte
	buf = append(buf, precompileCacheABIVersion...)
	buf = append(buf, 0)
	buf = append(buf, goruntime.GOOS...)
	buf = append(buf, 0)
	buf = append(buf, goruntime.GOARCH...)
	buf = append(buf, 0)
	buf = append(buf, byte(boundsMode))
	if elide {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	if cfg.cpuBaseline {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	if cfg.noDeferBounds {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	if interruptible {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	buf = binary.LittleEndian.AppendUint64(buf, uint64(cfg.features))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(pgoWeights)))
	for _, w := range pgoWeights {
		buf = binary.LittleEndian.AppendUint64(buf, w)
	}
	wasmSum := sha256.Sum256(wasmBytes)
	buf = append(buf, wasmSum[:]...)
	return sha256.Sum256(buf)
}

func codeCacheFilePath(dir string, key [32]byte) string {
	return filepath.Join(dir, hex.EncodeToString(key[:16])+".wago")
}

func codeCacheEligible(
	cfg *RuntimeConfig,
	useLazy bool,
	customInstructions int,
	exactNativeGCRoots, gcStructHelpers, gcArrayHelpers, usesGCHelpers bool,
	opts *railshotCompileOptions,
) bool {
	if cfg == nil || cfg.codeCacheDir == "" || cfg.pgoCollector != nil || useLazy || customInstructions != 0 ||
		exactNativeGCRoots || gcStructHelpers || gcArrayHelpers || usesGCHelpers ||
		opts.Profile || opts.SourceMaps || opts.UnwindMaps ||
		len(cfg.optimizations) != 0 || len(cfg.optimizationDeltas) != 0 || len(cfg.cpuFeatures) != 0 {
		return false
	}
	return goruntime.GOARCH == "arm64" || goruntime.GOARCH == "amd64"
}

func tryLoadPrecompiledCode(path string, key [32]byte) (*railshotCompiledModule, bool) {
	entry, file, err := codeimage.ReadCacheFile(path, key)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()

	// Attempt zero-copy file-backed PROT_READ|PROT_EXEC mmap (Linux).
	// On macOS/Windows (ErrFileCodeMapUnsupported), cleanly fall back to MapCode.
	mem, base, err := wruntime.MapFileCode(int(file.Fd()), entry.CodeOffset, entry.CodeLen)
	if err != nil {
		mem, base, err = wruntime.MapCode(entry.Code)
		if err != nil {
			return nil, false
		}
	}
	cm := &railshotCompiledModule{
		Code:                   entry.Code,
		CodeImage:              &sealedCodeImage{mem: mem, base: base},
		Entry:                  entry.Entry,
		InternalEntry:          entry.InternalEntry,
		DirectPrepared:         entry.DirectPrepared,
		DirectPreparedLight:    entry.DirectPreparedLight,
		DirectPreparedBounded:  entry.DirectPreparedBounded,
		PreparedIsolatedTables: entry.PreparedIsolatedTab,
		RequiredAMD64Features:  entry.RequiredAMD64Features,
		RequiredARM64Features:  entry.RequiredARM64Features,
		RequiresARM64LSE:       entry.RequiresARM64LSE,
		GCHelperUses:           entry.GCHelperUses,
		AtomicHelperUses:       entry.AtomicHelperUses,
	}
	return cm, true
}

func tryStorePrecompiledCode(path string, key [32]byte, cm *railshotCompiledModule) {
	if cm == nil || len(cm.Code) == 0 || len(cm.GCDeadInductionLayouts) != 0 || len(cm.GCI31Inductions) != 0 {
		return
	}
	_ = codeimage.WriteCacheFile(path, &codeimage.CacheEntry{
		Key:                   key,
		Code:                  cm.Code,
		Entry:                 cm.Entry,
		InternalEntry:         cm.InternalEntry,
		DirectPrepared:        cm.DirectPrepared,
		DirectPreparedLight:   cm.DirectPreparedLight,
		DirectPreparedBounded: cm.DirectPreparedBounded,
		PreparedIsolatedTab:   cm.PreparedIsolatedTables,
		RequiredAMD64Features: cm.RequiredAMD64Features,
		RequiredARM64Features: cm.RequiredARM64Features,
		RequiresARM64LSE:      cm.RequiresARM64LSE,
		GCHelperUses:          cm.GCHelperUses,
		AtomicHelperUses:      cm.AtomicHelperUses,
	})
}
