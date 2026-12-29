// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package types

import (
	"errors"
	"sync"
	"sync/atomic"
)

// TypeID is a 24-bit canonical type identifier stored in bits 31..8 of every
// heap object header.
type TypeID uint32

const (
	// InvalidTypeID fills unused SuperDisplay slots so subtype casts at
	// depth < SuperDisplayLen require no depth check.
	InvalidTypeID TypeID = 0x00FF_FFFF
	MaxTypeID     TypeID = 0x00FF_FFFE

	// SuperDisplayLen is the inline fixed display length for O(1) subtype checks.
	SuperDisplayLen = 6
)

// TypeKind distinguishes struct, array, exception package, and func types.
type TypeKind uint8

const (
	KindStruct TypeKind = iota
	KindArray
	KindExn
	KindFunc
)

// StorageKind describes the storage representation of a struct field or array element.
type StorageKind uint8

const (
	StorageI8 StorageKind = iota
	StorageI16
	StorageI32
	StorageI64
	StorageF32
	StorageF64
	StorageV128
	// StorageGCWord is a traced 32-bit WasmRef (any, extern, exn, eq, struct, array, i31).
	StorageGCWord
	// StorageFuncRef is an untraced 32-bit WasmFuncRef (disjoint hierarchy).
	StorageFuncRef
)

// StorageSize returns the byte size of a storage kind.
func StorageSize(k StorageKind) uint32 {
	switch k {
	case StorageI8:
		return 1
	case StorageI16:
		return 2
	case StorageI32, StorageF32, StorageGCWord, StorageFuncRef:
		return 4
	case StorageI64, StorageF64:
		return 8
	case StorageV128:
		return 16
	default:
		return 4
	}
}

// StorageAlign returns the natural alignment of a storage kind inside an 8-byte
// aligned heap object.
func StorageAlign(k StorageKind) uint32 {
	switch k {
	case StorageI8:
		return 1
	case StorageI16:
		return 2
	case StorageI32, StorageF32, StorageGCWord, StorageFuncRef:
		return 4
	case StorageI64, StorageF64, StorageV128:
		return 8
	default:
		return 4
	}
}

// IsTracedRef reports whether a storage kind holds a traced 32-bit WasmRef.
func IsTracedRef(k StorageKind) bool {
	return k == StorageGCWord
}

// FieldSpec is the input specification for a struct or exception field.
type FieldSpec struct {
	Storage StorageKind
	Mutable bool
}

// FieldDesc describes a laid-out struct or exception field.
type FieldDesc struct {
	Offset  uint32
	Size    uint32
	Storage StorageKind
	Mutable bool
}

// TypeFlags are stored on TypeDesc.
type TypeFlags uint32

const (
	FlagFinal       TypeFlags = 1 << 0
	FlagIsArray     TypeFlags = 1 << 1
	FlagIsExn       TypeFlags = 1 << 2
	FlagPointerFree TypeFlags = 1 << 3
)

// TypeDesc is the immutable runtime descriptor for a canonical TypeID.
type TypeDesc struct {
	ID            TypeID
	Kind          TypeKind
	Flags         TypeFlags
	HeaderWord    uint32 // precomputed MakeLiveHeader(ID, headerFlags)
	Size          uint32 // structs/exns: total 8-byte-aligned byte size; arrays: element size
	RawEnd        uint32 // structs/exns: end offset of last field before Align8 (for subtype extension)
	ElemSize      uint32 // arrays: byte size per element
	ElemStorage   StorageKind
	ElemMutable   bool
	SuperDepth    uint16
	SuperDisplay  [SuperDisplayLen]TypeID
	SuperOverflow []TypeID
	// PtrBitmap has 1 bit per 4-byte word in [0, 256) bytes (bit 0 = header, always 0).
	PtrBitmap    uint64
	PtrBitmapExt []uint64 // overflow words for structs > 256 bytes
	Fields       []FieldDesc
	GroupID      uint32
}

// IsPointerFree reports whether instances of this type contain zero traced refs.
func (d *TypeDesc) IsPointerFree() bool { return (d.Flags & FlagPointerFree) != 0 }

// IsArray reports whether this type is a WasmGC array (including synthetic table/segment arrays).
func (d *TypeDesc) IsArray() bool { return (d.Flags & FlagIsArray) != 0 }

// IsExn reports whether this type is a synthetic exception package type.
func (d *TypeDesc) IsExn() bool { return (d.Flags & FlagIsExn) != 0 }

// IsFinal reports whether this type is declared final.
func (d *TypeDesc) IsFinal() bool { return (d.Flags & FlagFinal) != 0 }

// ObjectSize returns the 8-byte-aligned byte size of an instance. For arrays,
// length is the element count; for structs/exns, length is ignored.
func (d *TypeDesc) ObjectSize(length uint32) uint32 {
	if d.IsArray() {
		return Align8(ArrayPayloadOffset + length*d.ElemSize)
	}
	return d.Size
}

// ObjectSizeChecked returns the 8-byte-aligned byte size of an instance, or
// (_, false) if the computed size overflows uint32 or Align8.
func (d *TypeDesc) ObjectSizeChecked(length uint32) (uint32, bool) {
	if !d.IsArray() {
		return d.Size, true
	}
	raw := uint64(ArrayPayloadOffset) + uint64(length)*uint64(d.ElemSize)
	aligned := (raw + 7) &^ 7
	// Bound single-object size well below 4 GiB cage capacity so chunk-size
	// alignment cannot wrap uint32 and oversized arrays trap cleanly.
	const maxObjectBytes = 1 << 30 // 1 GiB
	if aligned > maxObjectBytes || aligned == 0 {
		return 0, false
	}
	return uint32(aligned), true
}

// IsSubtypeOf checks whether d is a subtype of target (including d.ID == target.ID)
// using the O(1) SuperDisplay[6] + overflow slice.
func (d *TypeDesc) IsSubtypeOf(target *TypeDesc) bool {
	if d == nil || target == nil {
		return false
	}
	if d.ID == target.ID {
		return true
	}
	depth := int(target.SuperDepth)
	if depth < SuperDisplayLen {
		return d.SuperDisplay[depth] == target.ID
	}
	idx := depth - SuperDisplayLen
	if idx < len(d.SuperOverflow) {
		return d.SuperOverflow[idx] == target.ID
	}
	return false
}

// TypeSpec describes a type to register in a TypeRegistry.
type TypeSpec struct {
	Kind        TypeKind
	Final       bool
	Super       TypeID // InvalidTypeID if no supertype
	Fields      []FieldSpec
	ElemStorage StorageKind
	ElemMutable bool
}

// RecGroupHandle is a refcounted handle to a canonical rec group in a TypeRegistry.
type RecGroupHandle struct {
	GroupID uint32
	IDs     []TypeID
}

type recGroupEntry struct {
	id       uint32
	key      string
	ids      []TypeID
	refCount int32
}

var (
	// ErrTypeIDExhausted is returned if all 24-bit TypeIDs are in use.
	ErrTypeIDExhausted = errors.New("gc/types: 24-bit TypeID space exhausted")
	// ErrUnknownSupertype is returned when a TypeSpec references an unregistered supertype.
	ErrUnknownSupertype = errors.New("gc/types: unknown supertype")
)

const (
	descChunkShift = 10 // 1024 TypeDescs per chunk
	descChunkSize  = 1 << descChunkShift
	descChunkMask  = descChunkSize - 1
	maxDescChunks  = (int(MaxTypeID) >> descChunkShift) + 1
)

// Registry is the Engine-scoped canonical TypeRegistry with lock-free O(1)
// Lookup(TypeID), refcounted rec groups, and TypeID free-list recycling.
type Registry struct {
	// Two-level fixed directory so Lookup(id) is completely lock-free and never
	// reallocates a live slice under concurrent readers/markers.
	chunks [maxDescChunks]atomic.Pointer[[descChunkSize]atomic.Pointer[TypeDesc]]

	mu          sync.Mutex
	nextID      TypeID
	freeIDs     []TypeID
	nextGroupID uint32
	groupsByKey map[string]*recGroupEntry
	groupsByID  map[uint32]*recGroupEntry
}

// NewRegistry creates an empty Engine TypeRegistry.
func NewRegistry() *Registry {
	return &Registry{
		nextID:      1, // 0 reserved as null/uninitialized sentinel
		nextGroupID: 1,
		groupsByKey: make(map[string]*recGroupEntry),
		groupsByID:  make(map[uint32]*recGroupEntry),
	}
}

// Lookup returns the *TypeDesc for id in O(1) with zero locking.
func (r *Registry) Lookup(id TypeID) *TypeDesc {
	if id == 0 || id > MaxTypeID {
		return nil
	}
	ch := r.chunks[id>>descChunkShift].Load()
	if ch == nil {
		return nil
	}
	return ch[id&descChunkMask].Load()
}

func (r *Registry) storeDescLocked(id TypeID, d *TypeDesc) {
	chunkIdx := id >> descChunkShift
	ch := r.chunks[chunkIdx].Load()
	if ch == nil {
		ch = new([descChunkSize]atomic.Pointer[TypeDesc])
		r.chunks[chunkIdx].Store(ch)
	}
	ch[id&descChunkMask].Store(d)
}

func (r *Registry) allocIDLocked() (TypeID, error) {
	if n := len(r.freeIDs); n > 0 {
		id := r.freeIDs[n-1]
		r.freeIDs = r.freeIDs[:n-1]
		return id, nil
	}
	if r.nextID > MaxTypeID {
		return InvalidTypeID, ErrTypeIDExhausted
	}
	id := r.nextID
	r.nextID++
	return id, nil
}

// RegisterSingle registers a standalone type (outside an explicit canonical key)
// and returns its TypeDesc.
func (r *Registry) RegisterSingle(spec TypeSpec) (*TypeDesc, error) {
	h, err := r.RegisterGroup("", []TypeSpec{spec})
	if err != nil {
		return nil, err
	}
	return r.Lookup(h.IDs[0]), nil
}

// RegisterGroup registers (or increments the refcount of an existing canonical)
// rec group identified by canonicalKey. If canonicalKey is empty, a fresh
// non-deduplicated group is created.
func (r *Registry) RegisterGroup(canonicalKey string, specs []TypeSpec) (RecGroupHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if canonicalKey != "" {
		if existing, ok := r.groupsByKey[canonicalKey]; ok {
			existing.refCount++
			idsCopy := append([]TypeID(nil), existing.ids...)
			return RecGroupHandle{GroupID: existing.id, IDs: idsCopy}, nil
		}
	}

	groupID := r.nextGroupID
	r.nextGroupID++

	ids := make([]TypeID, len(specs))
	for i := range specs {
		id, err := r.allocIDLocked()
		if err != nil {
			for j := 0; j < i; j++ {
				r.freeIDs = append(r.freeIDs, ids[j])
			}
			return RecGroupHandle{}, err
		}
		ids[i] = id
	}

	descs := make([]*TypeDesc, len(specs))
	for i, spec := range specs {
		d, err := r.buildDescLocked(ids[i], groupID, spec)
		if err != nil {
			for j := 0; j < i; j++ {
				r.storeDescLocked(ids[j], nil)
			}
			r.freeIDs = append(r.freeIDs, ids...)
			return RecGroupHandle{}, err
		}
		descs[i] = d
		r.storeDescLocked(ids[i], d)
	}

	entry := &recGroupEntry{
		id:       groupID,
		key:      canonicalKey,
		ids:      ids,
		refCount: 1,
	}
	r.groupsByID[groupID] = entry
	if canonicalKey != "" {
		r.groupsByKey[canonicalKey] = entry
	}
	idsCopy := append([]TypeID(nil), ids...)
	return RecGroupHandle{GroupID: groupID, IDs: idsCopy}, nil
}

// AcquireGroup increments the refcount of a registered rec group.
func (r *Registry) AcquireGroup(groupID uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.groupsByID[groupID]
	if !ok {
		return false
	}
	entry.refCount++
	return true
}

// ReleaseGroup decrements the refcount of a rec group and recycles its TypeIDs
// when the refcount reaches 0.
func (r *Registry) ReleaseGroup(groupID uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.groupsByID[groupID]
	if !ok {
		return false
	}
	entry.refCount--
	if entry.refCount > 0 {
		return false
	}
	delete(r.groupsByID, groupID)
	if entry.key != "" {
		delete(r.groupsByKey, entry.key)
	}
	for _, id := range entry.ids {
		r.storeDescLocked(id, nil)
		r.freeIDs = append(r.freeIDs, id)
	}
	return true
}

func (r *Registry) buildDescLocked(id TypeID, groupID uint32, spec TypeSpec) (*TypeDesc, error) {
	d := &TypeDesc{
		ID:      id,
		Kind:    spec.Kind,
		GroupID: groupID,
	}
	for i := range d.SuperDisplay {
		d.SuperDisplay[i] = InvalidTypeID
	}

	var super *TypeDesc
	if spec.Super != 0 && spec.Super != InvalidTypeID {
		super = r.Lookup(spec.Super)
		if super == nil {
			return nil, ErrUnknownSupertype
		}
		d.SuperDepth = super.SuperDepth + 1
		d.SuperDisplay = super.SuperDisplay
		if len(super.SuperOverflow) > 0 {
			d.SuperOverflow = append([]TypeID(nil), super.SuperOverflow...)
		}
	}
	// Place own ID at SuperDepth.
	if int(d.SuperDepth) < SuperDisplayLen {
		d.SuperDisplay[d.SuperDepth] = id
	} else {
		idx := int(d.SuperDepth) - SuperDisplayLen
		for len(d.SuperOverflow) <= idx {
			d.SuperOverflow = append(d.SuperOverflow, InvalidTypeID)
		}
		d.SuperOverflow[idx] = id
	}

	if spec.Final {
		d.Flags |= FlagFinal
	}

	switch spec.Kind {
	case KindArray:
		d.Flags |= FlagIsArray
		d.ElemStorage = spec.ElemStorage
		d.ElemMutable = spec.ElemMutable
		d.ElemSize = StorageSize(spec.ElemStorage)
		d.Size = d.ElemSize
		if !IsTracedRef(spec.ElemStorage) {
			d.Flags |= FlagPointerFree
		}
	case KindStruct, KindExn:
		if spec.Kind == KindExn {
			d.Flags |= FlagIsExn
		}
		// Lay out fields. If there is a supertype, preserve its exact field offsets
		// for the prefix of fields matching len(super.Fields).
		fields := make([]FieldDesc, len(spec.Fields))
		var offset uint32 = ObjectHeaderSize
		prefixLen := 0
		if super != nil {
			prefixLen = len(super.Fields)
			if prefixLen > len(spec.Fields) {
				prefixLen = len(spec.Fields)
			}
			for i := 0; i < prefixLen; i++ {
				fields[i] = super.Fields[i]
				fields[i].Mutable = spec.Fields[i].Mutable
			}
			offset = super.RawEnd
		}
		for i := prefixLen; i < len(spec.Fields); i++ {
			fs := spec.Fields[i]
			align := StorageAlign(fs.Storage)
			size := StorageSize(fs.Storage)
			offset = (offset + align - 1) &^ (align - 1)
			fields[i] = FieldDesc{
				Offset:  offset,
				Size:    size,
				Storage: fs.Storage,
				Mutable: fs.Mutable,
			}
			offset += size
		}
		d.Fields = fields
		d.RawEnd = offset
		d.Size = Align8(offset)

		hasPtr := false
		for _, f := range fields {
			if !IsTracedRef(f.Storage) {
				continue
			}
			hasPtr = true
			wordIdx := f.Offset >> 2 // 1 bit per 4-byte word
			if wordIdx < 64 {
				d.PtrBitmap |= uint64(1) << wordIdx
			} else {
				extIdx := int((wordIdx - 64) >> 6)
				for len(d.PtrBitmapExt) <= extIdx {
					d.PtrBitmapExt = append(d.PtrBitmapExt, 0)
				}
				d.PtrBitmapExt[extIdx] |= uint64(1) << (wordIdx & 63)
			}
		}
		if !hasPtr {
			d.Flags |= FlagPointerFree
		}
	case KindFunc:
		d.Flags |= FlagPointerFree
	}

	var hdrFlags uint32
	if d.IsArray() {
		hdrFlags |= HeaderFlagIsArray
	}
	if d.IsExn() {
		hdrFlags |= HeaderFlagIsExn
	}
	if d.IsPointerFree() {
		hdrFlags |= HeaderFlagPointerFree
	}
	if d.IsFinal() {
		hdrFlags |= HeaderFlagFinal
	}
	d.HeaderWord = MakeLiveHeader(id, hdrFlags)
	return d, nil
}
