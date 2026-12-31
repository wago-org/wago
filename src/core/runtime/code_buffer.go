// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"errors"
	"fmt"
	"os"
	goruntime "runtime"
	"sync"
	"unsafe"
)

const maxCachedStagingCodeBytes = 8 << 20

var stagingCodeCache struct {
	mu  sync.Mutex
	mem []byte
}

func acquireStagingCodeMem(capacity int) ([]byte, error) {
	need := capacity
	if enableMmapReuseCache && need <= maxCachedStagingCodeBytes {
		stagingCodeCache.mu.Lock()
		mem := stagingCodeCache.mem
		if len(mem) >= need {
			stagingCodeCache.mem = nil
			stagingCodeCache.mu.Unlock()
			return mem, nil
		}
		stagingCodeCache.mu.Unlock()
	}
	return mmapRW(capacity)
}

func releaseStagingCodeMem(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	if enableMmapReuseCache && len(mem) <= maxCachedStagingCodeBytes {
		stagingCodeCache.mu.Lock()
		prev := stagingCodeCache.mem
		if len(mem) > len(prev) {
			stagingCodeCache.mem = mem
			stagingCodeCache.mu.Unlock()
			if prev != nil {
				return munmap(prev)
			}
			return nil
		}
		stagingCodeCache.mu.Unlock()
	}
	return munmap(mem)
}

// ReleaseStagingCodeMem returns an anonymous RW staging mapping to the
// reusable staging cache (or unmaps it if larger than the cache cap).
func ReleaseStagingCodeMem(mem []byte) error {
	return releaseStagingCodeMem(mem)
}

// CodeBuffer owns a growable off-heap machine-code image. It is writable while
// the compiler appends and patches code, then permanently sealed executable.
// The zero value is not usable.
//
// CodeBuffer is deliberately not safe for concurrent use. Compilation and
// sealing transfer exclusive ownership between phases.
type CodeBuffer struct {
	mem        []byte
	n          int
	heap       bool
	staging    bool
	sealed     bool
	registered bool
	closed     bool
	// A failed growth retirement can leave both mappings owned. The buffer
	// rejects further use and Close retries their release independently.
	retired     []byte
	file        *codeStagingFile
	ops         *codeBufferOps
	streamBuf   []byte
	streamStart int
}

// Per-owner fault injection avoids changing process-wide mapping operations.
// The ordinary path uses the platform functions directly.
type codeBufferOps struct {
	mapRW func(int) ([]byte, error)
	unmap func([]byte) error
	seal  func([]byte) error
}

func (b *CodeBuffer) mapRW(n int) ([]byte, error) {
	if b.ops != nil && b.ops.mapRW != nil {
		return b.ops.mapRW(n)
	}
	if b.file != nil {
		return b.file.mapCode(n)
	}
	if b.staging && goruntime.GOOS != "darwin" {
		return mmapRW(n)
	}
	return mmapCodeRW(n)
}

func (b *CodeBuffer) unmap(mem []byte) error {
	if len(mem) == 0 {
		return nil
	}
	if b.ops != nil && b.ops.unmap != nil {
		return b.ops.unmap(mem)
	}
	return munmap(mem)
}

func (b *CodeBuffer) seal(mem []byte) error {
	if b.ops != nil && b.ops.seal != nil {
		return b.ops.seal(mem)
	}
	return SealCode(mem)
}

// NewHeapCodeBuffer creates a staging image whose address need not remain
// stable after compilation. It is used when executable mapping is deferred
// until first instantiation.
func NewHeapCodeBuffer(capacity int) (*CodeBuffer, error) {
	if capacity < 0 {
		return nil, fmt.Errorf("jit: negative code capacity %d", capacity)
	}
	return &CodeBuffer{mem: make([]byte, capacity), heap: true}, nil
}

// NewDeferredCompilerCodeBuffer picks storage for a serial compiler image.
// Small images stay on the heap. File-backed staging allows large sources to
// retire emitted pages while retaining their bytes for relocations.
func NewDeferredCompilerCodeBuffer(capacity, bodyBytes, functions int, mapped bool) (*CodeBuffer, error) {
	minMapped := 256 << 10
	if functions >= 16 {
		minMapped = 64 << 10
	}
	if mapped && capacity >= minMapped && (capacity <= 8<<20 || capacity >= 64<<20 || codeStagingFileSupported) {
		// If a Darwin backing file cannot be created, preserve the ordinary
		// heap path instead of imposing a new filesystem requirement.
		if codeStagingLargeDarwin && capacity >= 8<<20 && bodyBytes >= 64<<10 {
			stagingCapacity := capacity
			if capacity >= 64<<20 {
				const maxInt = int(^uint(0) >> 1)
				stagingCapacity += min(capacity/4, maxInt-capacity)
			}
			file, mem := newCodeStagingFile(stagingCapacity)
			if file == nil {
				return NewHeapCodeBuffer(capacity)
			}
			return &CodeBuffer{mem: mem, staging: true, file: file}, nil
		}
		stagingCapacity := capacity
		if capacity >= 64<<20 {
			// Committing on write makes room for an underestimated large image
			// without copying output that has already been emitted.
			const maxInt = int(^uint(0) >> 1)
			stagingCapacity += min(capacity/4, maxInt-capacity)
		}
		var image *CodeBuffer
		if bodyBytes >= 64<<10 {
			image, _ = NewReclaimableStagingCodeBuffer(stagingCapacity)
		} else {
			image, _ = NewStagingCodeBuffer(stagingCapacity)
		}
		if image != nil {
			return image, nil
		}
	}
	return NewHeapCodeBuffer(capacity)
}

// NewStagingCodeBuffer reserves non-executable working storage for a deferred
// code image. The caller must copy the completed bytes into executable storage.
func NewStagingCodeBuffer(capacity int) (*CodeBuffer, error) {
	if capacity < 0 {
		return nil, fmt.Errorf("jit: negative code capacity %d", capacity)
	}
	mem, err := acquireStagingCodeMem(capacity)
	if err != nil {
		return nil, err
	}
	return &CodeBuffer{mem: mem, staging: true}, nil
}

// NewReclaimableStagingCodeBuffer stages large images in an owned file when
// the platform supports reclaimable staging. Activation either seals that
// mapping or copies it into an executable mapping, depending on the platform.
// Ordinary staging is the fallback when file-backed staging is unavailable.
func NewReclaimableStagingCodeBuffer(capacity int) (*CodeBuffer, error) {
	if capacity < 0 {
		return NewStagingCodeBuffer(capacity)
	}
	if file, mem := newCodeStagingFile(capacity); file != nil {
		return &CodeBuffer{mem: mem, staging: true, file: file}, nil
	}
	return NewStagingCodeBuffer(capacity)
}

// ReclaimStagingPrefix retires old, committed staging pages while keeping a
// window for adjacent function finalization. The file preserves all bytes
// for relocation, diagnostics, and executable mapping.
func (b *CodeBuffer) ReclaimStagingPrefix() {
	if codeStagingFileSupported && b.file != nil {
		b.file.reclaimPrefix(b.mem, b.n)
	}
}

// ReclaimStagingImage also retires pages repopulated by final relocation.
func (b *CodeBuffer) ReclaimStagingImage() {
	if codeStagingFileSupported && b.file != nil {
		b.file.reclaimImage(b.mem, b.n)
	}
}

// BeginStagingFixups restarts sequential retirement after emission.
func (b *CodeBuffer) BeginStagingFixups() bool {
	if !codeStagingFileSupported || b == nil || b.file == nil {
		return false
	}
	b.streamBuf = nil
	b.file.resetReclaim()
	return true
}

// ReclaimStagingFixups retires completed sequential patch sites.
func (b *CodeBuffer) ReclaimStagingFixups(end int) {
	if codeStagingFileSupported && b != nil && b.file != nil {
		b.file.reclaimPrefix(b.mem, end)
	}
}

// StreamingStaging reports whether the image can be appended without mapping writes.
func (b *CodeBuffer) StreamingStaging() bool {
	return codeStagingLargeDarwin && b != nil && b.file != nil
}

// AppendStreamed buffers completed function bytes for the backing file. Until
// FlushStreaming, Bytes has the correct length but its pending suffix is
// visible only through PendingStaging. No other mutating method may be used
// before the suffix is flushed.
func (b *CodeBuffer) AppendStreamed(code []byte) error {
	if !b.StreamingStaging() {
		if b != nil && b.heap {
			return b.Append(code)
		}
		return fmt.Errorf("jit: streaming staging unavailable")
	}
	if err := b.grow(len(code)); err != nil {
		if b.closed {
			return err
		}
		if fallback := b.fallbackStreamingToHeap(); fallback != nil {
			return errors.Join(err, fallback)
		}
		return b.Append(code)
	}
	const limit = codeStreamBufLimit
	if len(b.streamBuf) > 0 && len(code) > limit-len(b.streamBuf) {
		if err := b.FlushStreaming(); err != nil {
			return err
		}
		if b.heap {
			return b.Append(code)
		}
	}
	if len(b.streamBuf) == 0 {
		b.streamStart = b.n
	}
	if len(code) > limit {
		n, err := b.file.writeAt(code, int64(b.n))
		if err != nil || n != len(code) {
			if err := b.fallbackStreamingToHeap(); err != nil {
				return err
			}
			return b.Append(code)
		}
	} else {
		if b.streamBuf == nil {
			b.streamBuf = make([]byte, 0, limit)
		}
		b.streamBuf = append(b.streamBuf, code...)
	}
	b.n += len(code)
	return nil
}

// FlushStreaming makes all staged bytes visible in the shared mapping. If
// file writes fail, preserve all previously emitted bytes in heap storage.
func (b *CodeBuffer) FlushStreaming() error {
	if len(b.streamBuf) == 0 {
		return nil
	}
	n, err := b.file.writeAt(b.streamBuf, int64(b.streamStart))
	if err != nil || n != len(b.streamBuf) {
		return b.fallbackStreamingToHeap()
	}
	b.streamBuf = b.streamBuf[:0]
	return nil
}

// ReleaseStreamingScratch frees the transient streaming write buffer once all
// streamed bytes have been flushed to the backing file.
func (b *CodeBuffer) ReleaseStreamingScratch() {
	if b != nil {
		b.streamBuf = nil
	}
}

func (b *CodeBuffer) fallbackStreamingToHeap() error {
	mem := make([]byte, len(b.mem))
	copy(mem, b.mem[:b.n])
	copy(mem[b.streamStart:], b.streamBuf)
	if err := b.unmap(b.mem); err != nil {
		return fmt.Errorf("jit: retire failed staging image: %w", err)
	}
	b.mem = mem
	b.closeStagingFile()
	b.staging = false
	b.heap = true
	b.streamBuf = nil
	return nil
}

// StreamingScratchCapacity reports retained write-buffer capacity in bytes.
func (b *CodeBuffer) StreamingScratchCapacity() int { return cap(b.streamBuf) }

// PendingStaging exposes the unflushed suffix for bounded native lookback.
func (b *CodeBuffer) PendingStaging() (int, []byte) {
	if len(b.streamBuf) == 0 {
		return b.n, nil
	}
	return b.streamStart, b.streamBuf
}

// DuplicateStagingFile retains a readable descriptor across mapping transfer.
// A nil file means activation must use the mapped view instead.
func (b *CodeBuffer) DuplicateStagingFile() (*os.File, error) {
	if !b.StreamingStaging() {
		return nil, nil
	}
	return b.file.duplicateFile()
}

// IsStaging reports whether the mapping owns deferred, non-executable code.
func (b *CodeBuffer) IsStaging() bool { return b != nil && b.staging }

// NewCodeBuffer allocates an RW code image with at least capacity bytes.
func NewCodeBuffer(capacity int) (*CodeBuffer, error) {
	if capacity < 0 {
		return nil, fmt.Errorf("jit: negative code capacity %d", capacity)
	}
	mem, err := mmapCodeRW(capacity)
	if err != nil {
		return nil, err
	}
	return &CodeBuffer{mem: mem}, nil
}

// Append adds p to the image. A capacity underestimate grows the mapping
// geometrically instead of turning a valid Wasm module into a compile failure.
func (b *CodeBuffer) Append(p []byte) error {
	aliasOffset, preserveEnd := -1, 0
	if b != nil && len(p) > len(b.mem)-b.n && len(b.mem) != 0 {
		base := uintptr(unsafe.Pointer(unsafe.SliceData(b.mem)))
		source := uintptr(unsafe.Pointer(unsafe.SliceData(p)))
		if source >= base && source-base < uintptr(len(b.mem)) {
			aliasOffset = int(source - base)
			if len(p) > len(b.mem)-aliasOffset {
				return fmt.Errorf("jit: append source exceeds code mapping")
			}
			preserveEnd = aliasOffset + len(p)
		} else if source < base && uintptr(len(p)) > base-source {
			return fmt.Errorf("jit: append source overlaps code mapping boundary")
		}
	}
	if err := b.growPreserving(len(p), preserveEnd); err != nil {
		return err
	}
	if aliasOffset >= 0 {
		p = b.mem[aliasOffset:preserveEnd]
	}
	copy(b.mem[b.n:], p)
	b.n += len(p)
	return nil
}

// AppendZeros adds n zero bytes, used for deterministic function alignment.
func (b *CodeBuffer) AppendZeros(n int) error {
	if n < 0 {
		return fmt.Errorf("jit: negative code padding %d", n)
	}
	if err := b.grow(n); err != nil {
		return err
	}
	clear(b.mem[b.n : b.n+n])
	b.n += n
	return nil
}

// AppendSpace extends the image and returns the new writable range. The caller
// must initialize every byte before the image is read or sealed.
func (b *CodeBuffer) AppendSpace(n int) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("jit: negative code space %d", n)
	}
	if err := b.grow(n); err != nil {
		return nil, err
	}
	start := b.n
	b.n += n
	return b.mem[start:b.n:b.n], nil
}

// Truncate shortens the logical image without changing its mapping. It is used
// by bounded finalization after compacting code toward the start of the buffer.
func (b *CodeBuffer) Truncate(n int) error {
	if b == nil {
		return fmt.Errorf("jit: nil code buffer")
	}
	if b.closed {
		return fmt.Errorf("jit: code buffer is closed")
	}
	if b.sealed {
		return fmt.Errorf("jit: code buffer is sealed")
	}
	if n < 0 || n > b.n {
		return fmt.Errorf("jit: invalid code length %d (current %d)", n, b.n)
	}
	b.n = n
	return nil
}

// AppendTail returns a zero-length writable slice at the logical end of the
// image with at least minCapacity bytes available. The caller may append into
// the slice, then pass the result to CommitTail. Calling another mutating
// CodeBuffer method invalidates the returned slice.
//
// This lets a serial compiler emit directly into the final code image instead
// of first building a heap-backed function and copying it with Append.
func (b *CodeBuffer) AppendTail(minCapacity int) ([]byte, error) {
	if minCapacity < 0 {
		return nil, fmt.Errorf("jit: negative code tail capacity %d", minCapacity)
	}
	if err := b.grow(minCapacity); err != nil {
		return nil, err
	}
	return b.mem[b.n:b.n:len(b.mem)], nil
}

// CommitTail advances the logical image over code emitted into the slice from
// AppendTail. It returns false without changing the image if code was moved to
// another allocation while growing; callers can then fall back to Append.
func (b *CodeBuffer) CommitTail(code []byte) bool {
	if b == nil || b.closed || b.sealed || len(code) > len(b.mem)-b.n {
		return false
	}
	if len(code) == 0 {
		return true
	}
	if b.n == len(b.mem) || unsafe.SliceData(code) != unsafe.SliceData(b.mem[b.n:]) {
		return false
	}
	b.n += len(code)
	return true
}

// AdoptHeapImage transfers exclusive ownership of code to an empty heap staging
// image. It avoids a second allocation and copy when a first function outgrows
// its reserved tail. The caller must stop using code after a successful transfer.
// Mapped, nonempty, closed and sealed images are left unchanged and return false.
func (b *CodeBuffer) AdoptHeapImage(code []byte) bool {
	if b == nil || !b.heap || b.closed || b.sealed || b.n != 0 || len(code) == 0 {
		return false
	}
	b.mem = code[:cap(code)]
	b.n = len(code)
	return true
}

// Bytes returns the logical image. After AppendStreamed its pending suffix
// becomes visible only after FlushStreaming; PendingStaging supplies that
// suffix in the meantime. The image is writable until Seal succeeds and
// read-only afterward. Callers must not retain it after Close.
func (b *CodeBuffer) Bytes() []byte {
	if b == nil || b.closed {
		return nil
	}
	return b.mem[:b.n:b.n]
}

// Mapping returns the opaque page-rounded mapping used for registration and
// unmapping. Most callers should use Bytes.
func (b *CodeBuffer) Mapping() []byte {
	if b == nil || b.closed {
		return nil
	}
	return b.mem
}

// Base returns the stable address of the code image.
func (b *CodeBuffer) Base() uintptr {
	if b == nil || b.closed || len(b.mem) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&b.mem[0]))
}

// Seal changes the complete mapping from RW to RX and registers it with the
// host interruption machinery. Sealing is idempotent.
func (b *CodeBuffer) Seal() error {
	if b == nil {
		return fmt.Errorf("jit: nil code buffer")
	}
	if b.closed {
		return fmt.Errorf("jit: code buffer is closed")
	}
	if b.sealed {
		return nil
	}
	if b.heap || b.staging {
		return fmt.Errorf("jit: staging code buffer cannot be sealed")
	}
	if err := b.seal(b.mem); err != nil {
		// Sealing may already have made this mapping RX. Never reopen it for
		// writes or transfer it after failure; keep ownership if cleanup fails.
		unregisterExecutableCode(b.mem)
		b.closed = true
		return errors.Join(err, b.Close())
	}
	b.sealed = true
	b.registered = true
	return nil
}

// Take transfers an unsealed mapping to another owner. It is used at the
// compiler/runtime boundary to keep Compiled's cache compact.
func (b *CodeBuffer) Take() ([]byte, uintptr, error) {
	if b == nil {
		return nil, 0, fmt.Errorf("jit: nil code buffer")
	}
	if b.closed {
		return nil, 0, fmt.Errorf("jit: code buffer is closed")
	}
	if b.sealed {
		return nil, 0, fmt.Errorf("jit: sealed code buffer cannot transfer ownership")
	}
	if b.heap {
		return nil, 0, fmt.Errorf("jit: heap code buffer has no mapping")
	}
	if err := b.FlushStreaming(); err != nil {
		return nil, 0, err
	}
	if b.heap {
		return nil, 0, fmt.Errorf("jit: staging fell back to heap")
	}
	mem, base := b.mem, b.Base()
	b.streamBuf = nil
	b.closeStagingFile()
	b.mem = nil
	b.n = 0
	b.closed = true
	return mem, base, nil
}

// TakeHeap transfers an unsealed heap staging image to its compiler owner.
func (b *CodeBuffer) TakeHeap() ([]byte, error) {
	if b == nil {
		return nil, fmt.Errorf("jit: nil code buffer")
	}
	if b.closed {
		return nil, fmt.Errorf("jit: code buffer is closed")
	}
	if b.sealed || !b.heap {
		return nil, fmt.Errorf("jit: code buffer is not heap staging")
	}
	mem := b.mem[:b.n:b.n]
	b.mem = nil
	b.n = 0
	b.closed = true
	return mem, nil
}

// Close releases all owned mappings, retaining failed releases for another
// Close attempt. Callers must ensure no instance can still enter the image.
func (b *CodeBuffer) Close() error {
	if b == nil {
		return nil
	}
	if b.registered {
		unregisterExecutableCode(b.mem)
		b.registered = false
	}
	b.n = 0
	b.closed = true
	b.streamBuf = nil
	b.closeStagingFile()
	if b.heap {
		b.mem = nil
		return nil
	}
	var currentErr error
	if b.staging && !b.sealed && b.ops == nil && b.file == nil {
		currentErr = releaseStagingCodeMem(b.mem)
	} else {
		currentErr = b.unmap(b.mem)
	}
	if currentErr == nil {
		b.mem = nil
	}
	retiredErr := b.unmap(b.retired)
	if retiredErr == nil {
		b.retired = nil
	}
	return errors.Join(currentErr, retiredErr)
}

func (b *CodeBuffer) closeStagingFile() {
	if b.file != nil {
		b.file.close()
		b.file = nil
	}
}

func (b *CodeBuffer) grow(extra int) error {
	return b.growPreserving(extra, 0)
}

func (b *CodeBuffer) growPreserving(extra, preserveEnd int) error {
	if b == nil {
		return fmt.Errorf("jit: nil code buffer")
	}
	if b.closed {
		return fmt.Errorf("jit: code buffer is closed")
	}
	if b.sealed {
		return fmt.Errorf("jit: code buffer is sealed")
	}
	if extra < 0 || b.n > int(^uint(0)>>1)-extra {
		return fmt.Errorf("jit: code image size overflow")
	}
	need := b.n + extra
	if need <= len(b.mem) {
		return nil
	}
	capacity := len(b.mem) * 2
	if capacity < need {
		capacity = need
	}
	var mem []byte
	if b.heap {
		mem = make([]byte, capacity)
	} else {
		var err error
		mem, err = b.mapRW(capacity)
		if err != nil {
			return err
		}
	}
	if b.file == nil {
		// An append source can include writable bytes beyond the image.
		copy(mem, b.mem[:max(b.n, preserveEnd)])
	}
	old := b.mem
	b.mem = mem
	if b.heap {
		return nil
	}
	if err := b.unmap(old); err != nil {
		b.retired = old
		b.n = 0
		b.closed = true
		cleanup := b.unmap(mem)
		if cleanup == nil {
			b.mem = nil
		}
		return errors.Join(err, cleanup)
	}
	return nil
}
