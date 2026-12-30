// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package codeimage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

const (
	cacheMagic       = "WAGO\x00\x01"
	cacheFormatVer   = uint16(1)
	cacheFlagIsoTab  = uint32(1 << 0)
	cacheFlagARM64LS = uint32(1 << 1)
)

// CacheEntry holds the page-aligned native machine code and entrypoint tables
// persisted in a `.wago` precompiled code cache artifact.
type CacheEntry struct {
	Key                   [32]byte
	CodeDigest            IntegrityDigest
	CodeOffset            int64 // page-aligned byte offset of Code in the file
	CodeLen               int
	Code                  []byte // populated on write or non-mmap read fallback
	Entry                 []int
	InternalEntry         []int
	DirectPrepared        []uint64
	DirectPreparedLight   []uint64
	DirectPreparedBounded []uint64
	PreparedIsolatedTab   bool
	RequiredAMD64Features uint32
	RequiredARM64Features uint32
	RequiresARM64LSE      bool
	GCHelperUses          uint64
	AtomicHelperUses      uint8
}

func archID(goarch string) uint8 {
	switch goarch {
	case "amd64":
		return 1
	case "arm64":
		return 2
	case "riscv64":
		return 3
	default:
		return 0
	}
}

func osID(goos string) uint8 {
	switch goos {
	case "linux":
		return 1
	case "darwin":
		return 2
	case "windows":
		return 3
	default:
		return 0
	}
}

// WriteCacheFile atomically writes entry to path with its raw machine code
// aligned to the host OS page boundary so readers can zero-copy mmap it with
// PROT_READ|PROT_EXEC.
func WriteCacheFile(path string, entry *CacheEntry) error {
	if entry == nil || len(entry.Code) == 0 {
		return errors.New("codeimage: empty cache entry")
	}
	pageSize := os.Getpagesize()
	if pageSize < 4096 || pageSize&(pageSize-1) != 0 {
		pageSize = 4096
	}
	digest := Digest(entry.Code)
	entry.CodeDigest = digest

	var meta []byte
	meta = append(meta, cacheMagic...) // 6 bytes
	meta = binary.LittleEndian.AppendUint16(meta, cacheFormatVer)
	meta = append(meta, archID(runtime.GOARCH), osID(runtime.GOOS), entry.AtomicHelperUses, 0)
	meta = binary.LittleEndian.AppendUint32(meta, uint32(pageSize))
	meta = append(meta, entry.Key[:]...)
	meta = append(meta, digest[:]...)

	var flags uint32
	if entry.PreparedIsolatedTab {
		flags |= cacheFlagIsoTab
	}
	if entry.RequiresARM64LSE {
		flags |= cacheFlagARM64LS
	}
	meta = binary.LittleEndian.AppendUint32(meta, flags)
	meta = binary.LittleEndian.AppendUint32(meta, entry.RequiredAMD64Features)
	meta = binary.LittleEndian.AppendUint32(meta, entry.RequiredARM64Features)
	meta = binary.LittleEndian.AppendUint32(meta, 0) // reserved
	meta = binary.LittleEndian.AppendUint64(meta, entry.GCHelperUses)

	codeOffPos := len(meta)
	meta = binary.LittleEndian.AppendUint64(meta, 0) // placeholder for CodeOffset
	meta = binary.LittleEndian.AppendUint64(meta, uint64(len(entry.Code)))

	appendIntSlice := func(s []int) {
		meta = binary.LittleEndian.AppendUint32(meta, uint32(len(s)))
		for _, v := range s {
			meta = binary.LittleEndian.AppendUint64(meta, uint64(int64(v)))
		}
	}
	appendU64Slice := func(s []uint64) {
		meta = binary.LittleEndian.AppendUint32(meta, uint32(len(s)))
		for _, v := range s {
			meta = binary.LittleEndian.AppendUint64(meta, v)
		}
	}
	appendIntSlice(entry.Entry)
	appendIntSlice(entry.InternalEntry)
	appendU64Slice(entry.DirectPrepared)
	appendU64Slice(entry.DirectPreparedLight)
	appendU64Slice(entry.DirectPreparedBounded)

	// Pad header to page boundary so the code payload starts at an exact page offset.
	codeOffset := (len(meta) + pageSize - 1) &^ (pageSize - 1)
	binary.LittleEndian.PutUint64(meta[codeOffPos:], uint64(codeOffset))
	if pad := codeOffset - len(meta); pad > 0 {
		meta = append(meta, make([]byte, pad)...)
	}
	entry.CodeOffset = int64(codeOffset)
	entry.CodeLen = len(entry.Code)

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".wago-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(meta); err != nil {
		return err
	}
	if _, err := tmp.Write(entry.Code); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ReadCacheFile opens, parses, and cryptographically authenticates a `.wago`
// precompiled cache file against expectedKey and its embedded SHA-256
// IntegrityDigest. On success, it returns the parsed CacheEntry (with Code
// verified and populated) and the open *os.File positioned for zero-copy mmap.
// The caller is responsible for closing the returned *os.File.
func ReadCacheFile(path string, expectedKey [32]byte) (*CacheEntry, *os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	fileSize := st.Size()
	const fixedHdr = 6 + 2 + 4 + 4 + 32 + 32 + 4 + 4 + 4 + 4 + 8 + 8 + 8
	if fileSize < fixedHdr {
		return nil, nil, errors.New("codeimage: truncated cache header")
	}
	var hdr [fixedHdr]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, nil, err
	}
	if string(hdr[:6]) != cacheMagic {
		return nil, nil, errors.New("codeimage: invalid cache magic")
	}
	if binary.LittleEndian.Uint16(hdr[6:8]) != cacheFormatVer {
		return nil, nil, errors.New("codeimage: unsupported cache format version")
	}
	if hdr[8] != archID(runtime.GOARCH) || hdr[9] != osID(runtime.GOOS) {
		return nil, nil, errors.New("codeimage: cache target arch/os mismatch")
	}
	atomicUses := hdr[10]
	pageSize := int64(binary.LittleEndian.Uint32(hdr[12:16]))
	hostPage := int64(os.Getpagesize())
	if pageSize <= 0 || hostPage <= 0 || pageSize%hostPage != 0 {
		return nil, nil, errors.New("codeimage: incompatible page size")
	}
	var key [32]byte
	copy(key[:], hdr[16:48])
	if key != expectedKey {
		return nil, nil, errors.New("codeimage: cache key mismatch")
	}
	var storedDigest IntegrityDigest
	copy(storedDigest[:], hdr[48:80])

	flags := binary.LittleEndian.Uint32(hdr[80:84])
	reqAMD64 := binary.LittleEndian.Uint32(hdr[84:88])
	reqARM64 := binary.LittleEndian.Uint32(hdr[88:92])
	gcHelpers := binary.LittleEndian.Uint64(hdr[96:104])
	codeOffset := int64(binary.LittleEndian.Uint64(hdr[104:112]))
	codeLen := int64(binary.LittleEndian.Uint64(hdr[112:120]))

	if codeOffset < fixedHdr || codeOffset%hostPage != 0 || codeLen <= 0 || codeOffset+codeLen > fileSize {
		return nil, nil, fmt.Errorf("codeimage: invalid code layout (off=%d len=%d size=%d)", codeOffset, codeLen, fileSize)
	}
	metaLen := codeOffset - fixedHdr
	if metaLen > 64<<20 {
		return nil, nil, errors.New("codeimage: metadata section too large")
	}
	metaBuf := make([]byte, metaLen)
	if _, err := io.ReadFull(f, metaBuf); err != nil {
		return nil, nil, err
	}
	pos := 0
	readIntSlice := func() ([]int, error) {
		if pos+4 > len(metaBuf) {
			return nil, errors.New("codeimage: truncated int slice count")
		}
		n := int(binary.LittleEndian.Uint32(metaBuf[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n*8 > len(metaBuf) {
			return nil, errors.New("codeimage: truncated int slice body")
		}
		out := make([]int, n)
		for i := 0; i < n; i++ {
			out[i] = int(int64(binary.LittleEndian.Uint64(metaBuf[pos : pos+8])))
			pos += 8
		}
		return out, nil
	}
	readU64Slice := func() ([]uint64, error) {
		if pos+4 > len(metaBuf) {
			return nil, errors.New("codeimage: truncated u64 slice count")
		}
		n := int(binary.LittleEndian.Uint32(metaBuf[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n*8 > len(metaBuf) {
			return nil, errors.New("codeimage: truncated u64 slice body")
		}
		out := make([]uint64, n)
		for i := 0; i < n; i++ {
			out[i] = binary.LittleEndian.Uint64(metaBuf[pos : pos+8])
			pos += 8
		}
		return out, nil
	}
	entrySlice, err := readIntSlice()
	if err != nil {
		return nil, nil, err
	}
	internalSlice, err := readIntSlice()
	if err != nil {
		return nil, nil, err
	}
	dp, err := readU64Slice()
	if err != nil {
		return nil, nil, err
	}
	dpl, err := readU64Slice()
	if err != nil {
		return nil, nil, err
	}
	dpb, err := readU64Slice()
	if err != nil {
		return nil, nil, err
	}

	code := make([]byte, codeLen)
	if _, err := f.ReadAt(code, codeOffset); err != nil {
		return nil, nil, err
	}
	if Digest(code) != storedDigest {
		return nil, nil, errors.New("codeimage: integrity digest mismatch")
	}

	closeOnErr = false
	return &CacheEntry{
		Key:                   key,
		CodeDigest:            storedDigest,
		CodeOffset:            codeOffset,
		CodeLen:               int(codeLen),
		Code:                  code,
		Entry:                 entrySlice,
		InternalEntry:         internalSlice,
		DirectPrepared:        dp,
		DirectPreparedLight:   dpl,
		DirectPreparedBounded: dpb,
		PreparedIsolatedTab:   flags&cacheFlagIsoTab != 0,
		RequiredAMD64Features: reqAMD64,
		RequiredARM64Features: reqARM64,
		RequiresARM64LSE:      flags&cacheFlagARM64LS != 0,
		GCHelperUses:          gcHelpers,
		AtomicHelperUses:      atomicUses,
	}, f, nil
}
