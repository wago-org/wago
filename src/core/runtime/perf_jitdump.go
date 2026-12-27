// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package runtime

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Linux perf jitdump binary format constants (tools/perf/util/jitdump.h).
const (
	jitDumpMagic         uint32 = 0x4A695444 // "JiTD" (little-endian)
	jitDumpVersion       uint32 = 1
	jitDumpHeaderSize    uint32 = 40
	jitDumpCodeLoad      uint32 = 0
	jitDumpCodeDebugInfo uint32 = 2
	jitDumpCodeLoadHdr   uint32 = 56
	jitDumpDebugHdr      uint32 = 32
)

func jitDumpELFMachine() uint32 {
	switch goruntime.GOARCH {
	case "amd64":
		return 62 // EM_X86_64
	case "arm64":
		return 183 // EM_AARCH64
	case "riscv64":
		return 243 // EM_RISCV
	default:
		return 0
	}
}

// PerfSymbol describes one compiled native Wasm function for perf map / jitdump.
type PerfSymbol struct {
	Addr       uintptr
	Size       uint64
	Name       string
	Code       []byte
	DebugLines []PerfDebugLine
}

// PerfDebugLine maps one native code address to a guest source file and line.
type PerfDebugLine struct {
	Addr uintptr
	Line int
	File string
}

// PerfJitDumpWriter writes Linux perf-compatible binary jit-<pid>.dump files
// (consumable via `perf record -k 1` + `perf inject --jit` + `perf report`)
// and optional /tmp/perf-<pid>.map files.
type PerfJitDumpWriter struct {
	mu      sync.Mutex
	file    *os.File
	bw      *bufio.Writer
	path    string
	codeIdx atomic.Uint64
	closed  bool
}

// OpenPerfJitDump creates or opens jit-<pid>.dump inside dir and writes the
// standard 40-byte JITHEADER.
func OpenPerfJitDump(dir string) (*PerfJitDumpWriter, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("runtime: create jitdump dir: %w", err)
	}
	pid := os.Getpid()
	path := filepath.Join(dir, fmt.Sprintf("jit-%d.dump", pid))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("runtime: open jitdump %q: %w", path, err)
	}
	bw := bufio.NewWriterSize(f, 32<<10)
	info, statErr := f.Stat()
	if statErr != nil || info.Size() == 0 {
		var hdr [jitDumpHeaderSize]byte
		binary.LittleEndian.PutUint32(hdr[0:4], jitDumpMagic)
		binary.LittleEndian.PutUint32(hdr[4:8], jitDumpVersion)
		binary.LittleEndian.PutUint32(hdr[8:12], jitDumpHeaderSize)
		binary.LittleEndian.PutUint32(hdr[12:16], jitDumpELFMachine())
		binary.LittleEndian.PutUint32(hdr[16:20], 0) // pad1
		binary.LittleEndian.PutUint32(hdr[20:24], uint32(pid))
		binary.LittleEndian.PutUint64(hdr[24:32], uint64(time.Now().UnixNano()))
		binary.LittleEndian.PutUint64(hdr[32:40], 0) // flags
		if _, err := bw.Write(hdr[:]); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("runtime: write jitdump header: %w", err)
		}
		if err := bw.Flush(); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("runtime: flush jitdump header: %w", err)
		}
	}
	return &PerfJitDumpWriter{file: f, bw: bw, path: path}, nil
}

// Path returns the filesystem path of the jitdump file.
func (w *PerfJitDumpWriter) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// WriteSymbol emits a JIT_CODE_DEBUG_INFO record (if DebugLines is non-empty)
// followed by a JIT_CODE_LOAD record for sym.
func (w *PerfJitDumpWriter) WriteSymbol(sym PerfSymbol) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return fmt.Errorf("runtime: jitdump writer is closed")
	}
	ts := uint64(time.Now().UnixNano())

	if len(sym.DebugLines) > 0 {
		totalSize64 := uint64(jitDumpDebugHdr)
		sanitizedFiles := make([][]byte, len(sym.DebugLines))
		for i, dl := range sym.DebugLines {
			fb := []byte(dl.File)
			for j, b := range fb {
				if b == 0 {
					fb = fb[:j]
					break
				}
			}
			sanitizedFiles[i] = fb
			totalSize64 += 16 + uint64(len(fb)) + 1
			if totalSize64 > uint64(^uint32(0)) {
				return fmt.Errorf("runtime: jitdump debug info record exceeds uint32 size")
			}
		}
		totalSize := uint32(totalSize64)
		buf := make([]byte, 0, totalSize)
		var recHdr [jitDumpDebugHdr]byte
		binary.LittleEndian.PutUint32(recHdr[0:4], jitDumpCodeDebugInfo)
		binary.LittleEndian.PutUint32(recHdr[4:8], totalSize)
		binary.LittleEndian.PutUint64(recHdr[8:16], ts)
		binary.LittleEndian.PutUint64(recHdr[16:24], uint64(sym.Addr))
		binary.LittleEndian.PutUint64(recHdr[24:32], uint64(len(sym.DebugLines)))
		buf = append(buf, recHdr[:]...)
		for i, dl := range sym.DebugLines {
			var entry [16]byte
			binary.LittleEndian.PutUint64(entry[0:8], uint64(dl.Addr))
			binary.LittleEndian.PutUint32(entry[8:12], uint32(dl.Line))
			binary.LittleEndian.PutUint32(entry[12:16], 0) // discrim
			buf = append(buf, entry[:]...)
			buf = append(buf, sanitizedFiles[i]...)
			buf = append(buf, 0)
		}
		if _, err := w.bw.Write(buf); err != nil {
			return fmt.Errorf("runtime: write jitdump debug info: %w", err)
		}
	}

	nameBytes := []byte(sym.Name)
	for i, b := range nameBytes {
		if b == 0 {
			nameBytes = nameBytes[:i]
			break
		}
	}
	// Per Linux perf jitdump spec, JIT_CODE_LOAD.code_size MUST match the
	// trailing machine-code payload byte count so total_size is self-consistent.
	codeSize := uint64(len(sym.Code))
	totalSize64 := uint64(jitDumpCodeLoadHdr) + uint64(len(nameBytes)) + 1 + codeSize
	if totalSize64 > uint64(^uint32(0)) {
		return fmt.Errorf("runtime: jitdump code load record exceeds uint32 size")
	}
	totalSize := uint32(totalSize64)
	buf := make([]byte, 0, totalSize)
	var rec [jitDumpCodeLoadHdr]byte
	pid := uint32(os.Getpid())
	binary.LittleEndian.PutUint32(rec[0:4], jitDumpCodeLoad)
	binary.LittleEndian.PutUint32(rec[4:8], totalSize)
	binary.LittleEndian.PutUint64(rec[8:16], ts)
	binary.LittleEndian.PutUint32(rec[16:20], pid)
	binary.LittleEndian.PutUint32(rec[20:24], pid) // tid
	binary.LittleEndian.PutUint64(rec[24:32], uint64(sym.Addr))
	binary.LittleEndian.PutUint64(rec[32:40], uint64(sym.Addr))
	binary.LittleEndian.PutUint64(rec[40:48], codeSize)
	binary.LittleEndian.PutUint64(rec[48:56], w.codeIdx.Add(1))
	buf = append(buf, rec[:]...)
	buf = append(buf, nameBytes...)
	buf = append(buf, 0)
	buf = append(buf, sym.Code...)
	if _, err := w.bw.Write(buf); err != nil {
		return fmt.Errorf("runtime: write jitdump code load: %w", err)
	}
	if err := w.bw.Flush(); err != nil {
		return fmt.Errorf("runtime: flush jitdump code load: %w", err)
	}
	return nil
}

// Close flushes and closes the jitdump file.
func (w *PerfJitDumpWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	var flushErr error
	if w.bw != nil {
		flushErr = w.bw.Flush()
		w.bw = nil
	}
	if w.file != nil {
		f := w.file
		w.file = nil
		if err := f.Close(); err != nil && flushErr == nil {
			flushErr = err
		}
	}
	return flushErr
}

// AppendPerfMap appends standard Linux `perf-<pid>.map` lines (`<addr> <size> <name>`)
// to path (defaulting to `/tmp/perf-<pid>.map` when path is empty).
func AppendPerfMap(path string, symbols []PerfSymbol) error {
	if path == "" {
		path = filepath.Join(os.TempDir(), fmt.Sprintf("perf-%d.map", os.Getpid()))
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("runtime: open perf map %q: %w", path, err)
	}
	defer f.Close()
	bw := bufio.NewWriterSize(f, 32<<10)
	for _, sym := range symbols {
		if sym.Size == 0 || sym.Name == "" {
			continue
		}
		name := sanitizePerfMapName(sym.Name)
		if name == "" {
			continue
		}
		if _, err := fmt.Fprintf(bw, "%x %x %s\n", uint64(sym.Addr), sym.Size, name); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func sanitizePerfMapName(name string) string {
	clean := true
	for i := 0; i < len(name); i++ {
		if name[i] == '\n' || name[i] == '\r' || name[i] == 0 {
			clean = false
			break
		}
	}
	if clean {
		return name
	}
	buf := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		switch name[i] {
		case '\n', '\r', 0:
			buf = append(buf, ' ')
		default:
			buf = append(buf, name[i])
		}
	}
	return string(buf)
}
