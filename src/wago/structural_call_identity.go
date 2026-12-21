// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"encoding/binary"
	"fmt"
	sha256 "github.com/wago-org/wago/internal/sha256lite"
)

type structuralCallIdentity struct {
	canonical []byte
	groups    [][]byte
	rootID    uint32
	member    uint32
	hasMember bool
}

func (a structuralCallIdentity) equal(b structuralCallIdentity) bool {
	if a.hasMember != b.hasMember || a.member != b.member || a.rootID != b.rootID {
		return false
	}
	if !a.hasMember {
		return bytes.Equal(a.canonical, b.canonical)
	}
	if len(a.groups) != len(b.groups) {
		return false
	}
	for i := range a.groups {
		ga, gb := a.groups[i], b.groups[i]
		if len(ga) != len(gb) {
			return false
		}
		if len(ga) > 0 && &ga[0] == &gb[0] {
			continue
		}
		if !bytes.Equal(ga, gb) {
			return false
		}
	}
	return true
}

type structuralGroupBuildCache struct {
	// rootPayloads caches the built (groups, rootID) per rootGroup for a module.
	rootPayloads map[uint32]structuralGroupPayload
	// intern deduplicates identical canonical group encodings by digest so
	// multiple singleton types referencing a large shared rec-group reuse one
	// backing byte slice instead of multiplying memory and budget accounting.
	intern map[[32]byte][][]byte
}

type structuralGroupPayload struct {
	groups [][]byte
	rootID uint32
}

func (c *structuralGroupBuildCache) internBytes(encoded []byte, digest [32]byte) []byte {
	if c == nil {
		return encoded
	}
	if c.intern == nil {
		c.intern = make(map[[32]byte][][]byte)
	}
	for _, existing := range c.intern[digest] {
		if bytes.Equal(existing, encoded) {
			return existing
		}
	}
	c.intern[digest] = append(c.intern[digest], encoded)
	return encoded
}

type structuralCallIdentityCache struct {
	entries []structuralCallIdentity
	valid   []bool
}

type structuralTypeGroupBounds struct {
	start int
	count int
}

func compiledStructuralTypeGroups(types []DefinedTypeDescriptor) map[uint32]structuralTypeGroupBounds {
	groups := make(map[uint32]structuralTypeGroupBounds)
	for i := range types {
		group := types[i].RecGroup
		bounds, exists := groups[group]
		if !exists {
			bounds.start = i
		}
		bounds.count++
		groups[group] = bounds
	}
	return groups
}

var structuralCallIdentitySeenSentinel = &structuralCallIdentityCache{}

const (
	maxStructuralCallIdentityCacheBytes    = 64 << 10
	structuralCallIdentityCacheHeaderBytes = 48
	structuralCallIdentitySpanBytes        = 48
)

func (c *Compiled) prepareStructuralCallIdentities() error {
	if c.validateMemo == nil || len(c.FuncTypeID) == 0 || len(c.Types) == 0 {
		return nil
	}
	c.ensureCodeCache()
	cc := c.codeCache
	cc.mu.Lock()
	defer cc.mu.Unlock()
	memo := c.validateMemo
	published := memo.structuralCallIdentities.Load()
	if published != nil && published != structuralCallIdentitySeenSentinel {
		return nil
	}
	if published == nil {
		memo.structuralCallIdentities.Store(structuralCallIdentitySeenSentinel)
		return nil
	}
	spanBytes := uint64(len(c.Types)) * structuralCallIdentitySpanBytes
	if spanBytes > maxStructuralCallIdentityCacheBytes-structuralCallIdentityCacheHeaderBytes {
		// A non-nil empty cache records that this module exceeded the bounded
		// retention budget. Registrations keep reconstructing identities exactly.
		memo.structuralCallIdentities.Store(&structuralCallIdentityCache{})
		return nil
	}
	identityBudget := maxStructuralCallIdentityCacheBytes - structuralCallIdentityCacheHeaderBytes - int(spanBytes)
	cache := &structuralCallIdentityCache{
		entries: make([]structuralCallIdentity, len(c.Types)),
		valid:   make([]bool, len(c.Types)),
	}
	groups := compiledStructuralTypeGroups(c.Types)
	buildCache := &structuralGroupBuildCache{
		rootPayloads: make(map[uint32]structuralGroupPayload),
	}
	counted := make(map[*byte]bool)
	usedBytes := 0
	for i := range c.FuncTypeID {
		sig, ok := compiledFunctionSignature(c, i)
		if !ok || !sig.HasTypeIndex || int(sig.TypeIndex) >= len(c.Types) {
			continue
		}
		if cache.valid[sig.TypeIndex] {
			continue
		}
		id, _, err := compiledStructuralCallIdentityParts(c, i, groups, buildCache)
		if err != nil {
			return fmt.Errorf("function %d exact type: %w", i, err)
		}
		charge := id.uniqueByteCharge(counted)
		if charge > identityBudget-usedBytes {
			// Later entries cannot all be retained under this budget. Let
			// registration construct them once with its per-type memo instead of
			// spending another full graph walk merely to discard each identity.
			break
		}
		id.markCounted(counted)
		usedBytes += charge
		cache.entries[sig.TypeIndex] = id
		cache.valid[sig.TypeIndex] = true
	}
	memo.structuralCallIdentities.Store(cache)
	return nil
}

func (id structuralCallIdentity) uniqueByteCharge(counted map[*byte]bool) int {
	if !id.hasMember {
		if len(id.canonical) > 0 && !counted[&id.canonical[0]] {
			return len(id.canonical)
		}
		return 0
	}
	total := 0
	for _, g := range id.groups {
		if len(g) > 0 && !counted[&g[0]] {
			total += len(g)
		}
	}
	return total
}

func (id structuralCallIdentity) markCounted(counted map[*byte]bool) {
	if !id.hasMember {
		if len(id.canonical) > 0 {
			counted[&id.canonical[0]] = true
		}
		return
	}
	for _, g := range id.groups {
		if len(g) > 0 {
			counted[&g[0]] = true
		}
	}
}

func (c *Compiled) cachedStructuralCallIdentity(functionIndex int) (structuralCallIdentity, bool) {
	if c.validateMemo == nil {
		return structuralCallIdentity{}, false
	}
	// A single acquire load observes one fully constructed immutable cache.
	cache := c.validateMemo.structuralCallIdentities.Load()
	if cache == nil || cache == structuralCallIdentitySeenSentinel {
		return structuralCallIdentity{}, false
	}
	sig, ok := compiledFunctionSignature(c, functionIndex)
	if !ok || !sig.HasTypeIndex || int(sig.TypeIndex) >= len(cache.valid) {
		return structuralCallIdentity{}, false
	}
	if !cache.valid[sig.TypeIndex] {
		return structuralCallIdentity{}, false
	}
	return cache.entries[sig.TypeIndex], true
}

// compiledStructuralCallIdentity reconstructs the exact canonical byte program
// underlying native structural-key generation from persisted compiled metadata.
// The store compares these bytes after a fast-key match; no hash width is treated
// as proof of type equality.
func compiledStructuralCallIdentity(c *Compiled, functionIndex int) (structuralCallIdentity, error) {
	id, _, err := compiledStructuralCallIdentityParts(c, functionIndex, nil, nil)
	return id, err
}

// Keep the bounded encoding operations shared: inlining their growth and error
// paths at every field makes the minimal runtime substantially larger.
//
//go:noinline
func appendCallIdentityByte(dst *[]byte, b byte) error {
	const maxIdentityBytes = 1 << 20
	if len(*dst) >= maxIdentityBytes {
		return fmt.Errorf("structural call identity exceeds %d bytes", maxIdentityBytes)
	}
	*dst = append(*dst, b)
	return nil
}

//go:noinline
func appendCallIdentityU32(dst *[]byte, value uint32) error {
	const maxIdentityBytes = 1 << 20
	if len(*dst) > maxIdentityBytes-4 {
		return fmt.Errorf("structural call identity exceeds %d bytes", maxIdentityBytes)
	}
	*dst = binary.LittleEndian.AppendUint32(*dst, value)
	return nil
}

func compiledStructuralCallIdentityParts(c *Compiled, functionIndex int, groups map[uint32]structuralTypeGroupBounds, buildCache *structuralGroupBuildCache) (structuralCallIdentity, uint32, error) {
	sig, ok := compiledFunctionSignature(c, functionIndex)
	if !ok {
		return structuralCallIdentity{}, 0, fmt.Errorf("function %d signature is unavailable", functionIndex)
	}
	params, results, err := exactFuncSignature(sig, c.Types)
	if err != nil {
		return structuralCallIdentity{}, 0, err
	}
	if !sig.HasTypeIndex {
		flat, err := encodeFlatCallIdentity(params, results)
		return structuralCallIdentity{canonical: flat}, 0, err
	}
	if int(sig.TypeIndex) >= len(c.Types) || c.Types[sig.TypeIndex].Kind != CompositeTypeFunction {
		return structuralCallIdentity{}, 0, fmt.Errorf("function %d type index %d is unavailable", functionIndex, sig.TypeIndex)
	}
	rootGroup := c.Types[sig.TypeIndex].RecGroup
	if groups == nil {
		groups = compiledStructuralTypeGroups(c.Types)
	}
	rootBounds, foundGroup := groups[rootGroup]
	if !foundGroup {
		return structuralCallIdentity{}, 0, fmt.Errorf("function %d recursive type group is unavailable", functionIndex)
	}
	rootStart, rootCount := rootBounds.start, rootBounds.count
	indexed := false
	for _, values := range [][]ValueTypeDescriptor{params, results} {
		for _, value := range values {
			indexed = indexed || (value.Kind == ValueTypeReference && value.Ref.Heap.Defined)
		}
	}
	if !indexed && rootCount <= 1 {
		flat, err := encodeFlatCallIdentity(params, results)
		return structuralCallIdentity{canonical: flat}, 0, err
	}
	if buildCache != nil && buildCache.rootPayloads != nil {
		if payload, ok := buildCache.rootPayloads[rootGroup]; ok {
			return structuralCallIdentity{
				groups:    payload.groups,
				rootID:    payload.rootID,
				member:    sig.TypeIndex - uint32(rootStart),
				hasMember: true,
			}, rootGroup, nil
		}
	}
	payload, err := compiledStructuralGroupIdentity(c, rootGroup, groups, buildCache)
	if err != nil {
		return structuralCallIdentity{}, 0, err
	}
	if buildCache != nil {
		if buildCache.rootPayloads == nil {
			buildCache.rootPayloads = make(map[uint32]structuralGroupPayload)
		}
		buildCache.rootPayloads[rootGroup] = payload
	}
	return structuralCallIdentity{
		groups:    payload.groups,
		rootID:    payload.rootID,
		member:    sig.TypeIndex - uint32(rootStart),
		hasMember: true,
	}, rootGroup, nil
}

func compiledStructuralGroupIdentity(c *Compiled, rootGroup uint32, groups map[uint32]structuralTypeGroupBounds, buildCache *structuralGroupBuildCache) (structuralGroupPayload, error) {

	const maxIdentityBytes = 1 << 20
	type canonicalGroup struct {
		encoding []byte
		digest   [32]byte
	}
	groupsByID := groups
	groupIDs := make(map[uint32]uint32)
	building := make(map[uint32]bool)
	uniqueGroups := make([]canonicalGroup, 0, 8)
	groupsByDigest := make(map[[32]byte][]uint32)
	uniqueGraphBytes := 0
	var buildGroup func(uint32) (uint32, error)
	var writeValue func(*[]byte, ValueTypeDescriptor, uint32) error
	var writeField func(*[]byte, FieldTypeDescriptor, uint32) error
	writeRef := func(dst *[]byte, ownerGroup, index uint32) error {
		if int(index) >= len(c.Types) {
			return fmt.Errorf("structural type index %d out of range", index)
		}
		targetGroup := c.Types[index].RecGroup
		bounds, ok := groupsByID[targetGroup]
		if !ok || index < uint32(bounds.start) || uint64(index) >= uint64(bounds.start+bounds.count) {
			return fmt.Errorf("structural type index %d has no recursive-group member", index)
		}
		member := index - uint32(bounds.start)
		if targetGroup == ownerGroup {
			if err := appendCallIdentityByte(dst, 0xf2); err != nil {
				return err
			}
			return appendCallIdentityU32(dst, member)
		}
		id, err := buildGroup(targetGroup)
		if err != nil {
			return err
		}
		if err := appendCallIdentityByte(dst, 0xf4); err != nil {
			return err
		}
		if err := appendCallIdentityU32(dst, id); err != nil {
			return err
		}
		return appendCallIdentityU32(dst, member)
	}
	writeValue = func(dst *[]byte, value ValueTypeDescriptor, ownerGroup uint32) error {
		if err := appendCallIdentityByte(dst, byte(value.Kind)); err != nil {
			return err
		}
		if value.Kind != ValueTypeReference {
			return nil
		}
		for _, flag := range []bool{value.Ref.Nullable, value.Ref.Exact} {
			b := byte(0)
			if flag {
				b = 1
			}
			if err := appendCallIdentityByte(dst, b); err != nil {
				return err
			}
		}
		if value.Ref.Heap.Defined {
			if err := appendCallIdentityByte(dst, 1); err != nil {
				return err
			}
			return writeRef(dst, ownerGroup, value.Ref.Heap.TypeIndex)
		}
		if err := appendCallIdentityByte(dst, 0); err != nil {
			return err
		}
		return appendCallIdentityByte(dst, byte(value.Ref.Heap.Abstract))
	}
	writeField = func(dst *[]byte, field FieldTypeDescriptor, ownerGroup uint32) error {
		packed := byte(0)
		if field.Storage.Packed {
			packed = 1
		}
		if err := appendCallIdentityByte(dst, packed); err != nil {
			return err
		}
		if field.Storage.Packed {
			if err := appendCallIdentityByte(dst, byte(field.Storage.PackedType)); err != nil {
				return err
			}
		} else if err := writeValue(dst, field.Storage.Value, ownerGroup); err != nil {
			return err
		}
		mutable := byte(0)
		if field.Mutable {
			mutable = 1
		}
		return appendCallIdentityByte(dst, mutable)
	}
	buildGroup = func(group uint32) (uint32, error) {
		if id, ok := groupIDs[group]; ok {
			return id, nil
		}
		bounds, ok := groupsByID[group]
		if !ok || bounds.start < 0 || bounds.count <= 0 || bounds.start+bounds.count > len(c.Types) {
			return 0, fmt.Errorf("structural recursive type group %d is unavailable", group)
		}
		if building[group] {
			return 0, fmt.Errorf("structural recursive type groups contain a cross-group cycle")
		}
		building[group] = true
		defer delete(building, group)
		encoded := make([]byte, 0, 64)
		if err := appendCallIdentityU32(&encoded, uint32(bounds.count)); err != nil {
			return 0, err
		}
		for i := 0; i < bounds.count; i++ {
			index := uint32(bounds.start + i)
			d := &c.Types[index]
			if err := appendCallIdentityByte(&encoded, 0xf1); err != nil {
				return 0, err
			}
			final := byte(0)
			if d.Final {
				final = 1
			}
			if err := appendCallIdentityByte(&encoded, final); err != nil {
				return 0, err
			}
			if err := appendCallIdentityU32(&encoded, uint32(len(d.Supers))); err != nil {
				return 0, err
			}
			for _, super := range d.Supers {
				if err := writeRef(&encoded, group, super); err != nil {
					return 0, err
				}
			}
			for _, metadata := range []struct {
				has   bool
				index uint32
			}{{d.HasDescribes, d.Describes}, {d.HasDescriptor, d.Descriptor}} {
				if !metadata.has {
					if err := appendCallIdentityByte(&encoded, 0); err != nil {
						return 0, err
					}
				} else if err := appendCallIdentityByte(&encoded, 1); err != nil {
					return 0, err
				} else if err := writeRef(&encoded, group, metadata.index); err != nil {
					return 0, err
				}
			}
			if err := appendCallIdentityByte(&encoded, byte(d.Kind)); err != nil {
				return 0, err
			}
			switch d.Kind {
			case CompositeTypeFunction:
				if err := appendCallIdentityU32(&encoded, uint32(len(d.Params))); err != nil {
					return 0, err
				}
				for _, value := range d.Params {
					if err := writeValue(&encoded, value, group); err != nil {
						return 0, err
					}
				}
				if err := appendCallIdentityU32(&encoded, uint32(len(d.Results))); err != nil {
					return 0, err
				}
				for _, value := range d.Results {
					if err := writeValue(&encoded, value, group); err != nil {
						return 0, err
					}
				}
			case CompositeTypeStruct:
				if err := appendCallIdentityU32(&encoded, uint32(len(d.Fields))); err != nil {
					return 0, err
				}
				for _, field := range d.Fields {
					if err := writeField(&encoded, field, group); err != nil {
						return 0, err
					}
				}
			case CompositeTypeArray:
				if err := writeField(&encoded, d.Array, group); err != nil {
					return 0, err
				}
			default:
				return 0, fmt.Errorf("structural type %d has unknown kind %d", index, d.Kind)
			}
		}
		digest := sha256.Sum256(encoded)
		for _, candidate := range groupsByDigest[digest] {
			if bytes.Equal(uniqueGroups[candidate].encoding, encoded) {
				groupIDs[group] = candidate
				return candidate, nil
			}
		}
		if len(encoded)+4 > maxIdentityBytes-uniqueGraphBytes {
			return 0, fmt.Errorf("structural call identity exceeds %d bytes", maxIdentityBytes)
		}
		encoded = buildCache.internBytes(encoded, digest)
		uniqueGraphBytes += len(encoded) + 4
		id := uint32(len(uniqueGroups))
		uniqueGroups = append(uniqueGroups, canonicalGroup{encoding: encoded, digest: digest})
		groupsByDigest[digest] = append(groupsByDigest[digest], id)
		groupIDs[group] = id
		return id, nil
	}
	rootID, err := buildGroup(rootGroup)
	if err != nil {
		return structuralGroupPayload{}, err
	}
	if uniqueGraphBytes > maxIdentityBytes-13 {
		return structuralGroupPayload{}, fmt.Errorf("structural call identity exceeds %d bytes", maxIdentityBytes)
	}
	outGroups := make([][]byte, len(uniqueGroups))
	for i, group := range uniqueGroups {
		outGroups[i] = group.encoding
	}
	return structuralGroupPayload{groups: outGroups, rootID: rootID}, nil
}

func encodeFlatCallIdentity(params, results []ValueTypeDescriptor) ([]byte, error) {
	out := make([]byte, 0, 16+4*(len(params)+len(results)))
	appendU32 := func(v uint32) { out = append(out, byte(v), byte(v>>8), byte(v>>16), byte(v>>24)) }
	write := func(value ValueTypeDescriptor) error {
		out = append(out, byte(value.Kind))
		if value.Kind != ValueTypeReference {
			return nil
		}
		if value.Ref.Heap.Defined {
			return fmt.Errorf("flat structural call identity contains defined reference")
		}
		flags := byte(0)
		if value.Ref.Nullable {
			flags |= 1
		}
		if value.Ref.Exact {
			flags |= 2
		}
		out = append(out, flags, byte(value.Ref.Heap.Abstract))
		return nil
	}
	appendU32(uint32(len(params)))
	for _, value := range params {
		if err := write(value); err != nil {
			return nil, err
		}
	}
	out = append(out, 0xfe)
	appendU32(uint32(len(results)))
	for _, value := range results {
		if err := write(value); err != nil {
			return nil, err
		}
	}
	return out, nil
}
