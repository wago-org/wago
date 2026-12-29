// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"bytes"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
	coreruntime "github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// Declared-type indirect source lowering. The production qualification profile
// binds address-free indirect/reference plans through the exact entry owner
// lease, including certified native imports. Host descriptor rows stay closed.
func (f *integerEmitter) dynamicIndirectTailCall(typeIndex uint32, sig *wasm.CompType, key uint64, base, indexSlot int, indexWide bool, tableIndex uint32, spill func(int) int32, stride int) {
	if !f.mode.dynamicTailCalls || !f.mode.importTailCalls || !f.mode.invocationContext || !f.mode.foreignTableCalls || f.mode.tailPlans == nil || !f.admitLocalTailFrame() || !f.dynamicTailType(typeIndex, sig) || spill == nil {
		f.err = unsupported("private dynamic indirect source contract")
		return
	}
	if directory := f.mode.primitiveTailTypes; directory != nil && directory.localNumericTails && !f.mode.gcRootedScalar && f.mode.exceptionModule == nil {
		keys, ok := directory.subtypeKeys(typeIndex)
		if ok && len(keys) == 1 && keys[0] == key {
			// Closed numeric boundaries can only select this instance's framed
			// definitions. Keep the local wrapper/home/context checks, including
			// for nonzero and table64 indices, without a runtime code factory.
			foreign := f.mode.foreignTableCalls
			f.mode.foreignTableCalls = false
			f.localIndirectTailCallAt(sig, key, base, indexSlot, indexWide, tableIndex, spill)
			f.mode.foreignTableCalls = foreign
			return
		}
	}
	n := len(*f.mode.tailPlans)
	if f.mode.tailSiteBase > tailRAMaxSites || n >= tailRAMaxSites-int(f.mode.tailSiteBase) {
		f.err = unsupported("private dynamic indirect site bound")
		return
	}
	p := tailImportPlan{kind: 1, typeIndex: typeIndex, referenceBase: int(spill(indexSlot)), site: f.mode.tailSiteBase + uint32(n), functionIndex: f.mode.functionIndex, sourcePC: f.sourcePC, sourceBase: int(spill(base)), sourceStride: stride}
	if (stride != 8 && stride != 16) || p.sourceBase < callFrameHeader || p.sourceBase > f.frameBytes || len(sig.Params) > (f.frameBytes-p.sourceBase)/stride || p.referenceBase < callFrameHeader || p.referenceBase > f.frameBytes-8 || p.referenceBase&7 != 0 || p.referenceBase < p.sourceBase+len(sig.Params)*stride {
		f.err = unsupported("private dynamic reference/argument homes")
		return
	}
	// Table storage belongs to the retained invocation context. Read only the
	// bounded row and full-width canonical token; the factory establishes token
	// membership before dereferencing any candidate descriptor or producer.
	f.Load(5, spill(indexSlot), indexWide)
	if tableIndex == 0 {
		f.a.Ld(enc.X6, enc.X25, -80)
	} else {
		f.a.Ld(enc.X6, enc.X25, -abi.TableDirPtrOffset)
		f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X6, enc.Zero))
		base, off := f.addressAt(enc.X6, int32(tableIndex*8), enc.Scratch1)
		f.a.Ld(enc.X6, base, off)
	}
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X6, enc.Zero))
	f.a.Lwu(enc.X7, enc.X6, 0)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.GEU, enc.X5, enc.X7))
	f.a.Slli(enc.X5, enc.X5, 5)
	f.a.Add(enc.X6, enc.X6, enc.X5)
	f.a.Ld(enc.X7, enc.X6, 8)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X7, enc.Zero))
	if f.mode.primitiveTailTypes == nil {
		f.a.Ld(enc.X7, enc.X6, 16)
		f.a.Constant64(enc.X5, int64(key))
		f.trap(trapIndirectSignature, f.a.BranchLong(enc.NE, enc.X7, enc.X5))
	} else if !f.mode.primitiveTailTypes.needsSubtypeHelper(typeIndex) {
		keys, ok := f.mode.primitiveTailTypes.subtypeKeys(typeIndex)
		if !ok {
			f.err = unsupported("dynamic indirect tail subtype key bound")
			return
		}
		f.a.Ld(enc.X7, enc.X6, 16)
		f.guardSignatureKeys(enc.X7, keys)
	}
	// Open structural subtype sets require the retained dispatcher's full type
	// match. Closed sets also reject a stale cached key before transport writes;
	// their accepted keys include every validated proper subtype.
	f.a.Ld(enc.X14, enc.X6, 32)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X14, enc.Zero))
	// The selected reference home is eight bytes physically. Sd preserves
	// every reference bit; a narrow Store would truncate the selected address.
	f.Store(int32(p.referenceBase), 14, true)
	if buildfeatures.RISCV64CollectorFrameRoots {
		f.guardCollectorTailContext(sig)
	}
	*f.mode.tailPlans = append(*f.mode.tailPlans, p)
	f.tailRAProofCall(p.site, sig, base, spill)
}

// A typed reference is already a full-width stack carrier. Its declared type
// remains separate from the source/target function namespace. Only the retained
// factory may authenticate or dereference the selected canonical descriptor.
func (f *integerEmitter) dynamicReferenceTailCall(typeIndex uint32, sig *wasm.CompType, base, referenceSlot int, spill func(int) int32, stride int) {
	if !f.mode.dynamicTailCalls || !f.mode.importTailCalls || !f.mode.invocationContext || !f.mode.foreignTableCalls || f.mode.tailPlans == nil || !f.admitLocalTailFrame() || !f.dynamicTailType(typeIndex, sig) || spill == nil {
		f.err = unsupported("private dynamic reference source contract")
		return
	}
	n := len(*f.mode.tailPlans)
	if f.mode.tailSiteBase > tailRAMaxSites || n >= tailRAMaxSites-int(f.mode.tailSiteBase) {
		f.err = unsupported("private dynamic reference site bound")
		return
	}
	p := tailImportPlan{kind: 2, typeIndex: typeIndex, referenceBase: int(spill(referenceSlot)), site: f.mode.tailSiteBase + uint32(n), functionIndex: f.mode.functionIndex, sourcePC: f.sourcePC, sourceBase: int(spill(base)), sourceStride: stride}
	if (stride != 8 && stride != 16) || p.sourceBase < callFrameHeader || p.sourceBase > f.frameBytes || len(sig.Params) > (f.frameBytes-p.sourceBase)/stride || p.referenceBase < callFrameHeader || p.referenceBase > f.frameBytes-8 || p.referenceBase&7 != 0 || p.referenceBase < p.sourceBase+len(sig.Params)*stride {
		f.err = unsupported("private dynamic typed reference/argument homes")
		return
	}
	// Maximum numeric transport can put this full-width home beyond the
	// instruction's signed 12-bit offset. Use the bounded frame address helper.
	f.Load(14, int32(p.referenceBase), true)
	f.trap(trapNullReference, f.a.BranchLong(enc.EQ, enc.X14, enc.Zero))
	if buildfeatures.RISCV64CollectorFrameRoots {
		f.guardCollectorTailContext(sig)
	}
	*f.mode.tailPlans = append(*f.mode.tailPlans, p)
	f.tailRAProofCall(p.site, sig, base, spill)
}

func (f *integerEmitter) dynamicTailType(typeIndex uint32, sig *wasm.CompType) bool {
	if sig == nil || uint64(typeIndex) >= uint64(MaxTypeDeclarations) || f.mode.primitiveTailTypes == nil {
		return false
	}
	declared, ok := f.mode.primitiveTailTypes.function(typeIndex)
	return ok && declared != nil
}

// Compact object references can leave a discarded frame only through an
// authenticated callable context in the same GC domain. The dispatcher still
// validates the complete retained descriptor and declared signature afterward.
func (f *integerEmitter) guardCollectorTailContext(sig *wasm.CompType) {
	if !f.mode.gcRootedScalar || !referenceCallCarriesCollector(sig) {
		return
	}
	f.canonicalReferenceGuard(enc.X14, enc.X5, enc.X7)
	f.a.Ld(enc.X7, enc.X14, 32)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X7, enc.Zero))
	f.a.Ld(enc.X7, enc.X7, coreruntime.InstanceContextGCDomainOffset)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X7, enc.Zero))
	f.a.Ld(enc.X5, enc.X25, -abi.RV64NativeContextOffset)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.EQ, enc.X5, enc.Zero))
	f.a.Ld(enc.X5, enc.X5, coreruntime.InstanceContextGCDomainOffset)
	f.trap(trapIndirectBounds, f.a.BranchLong(enc.NE, enc.X7, enc.X5))
}

func compileDynamicTailSource(source []byte, siteBase uint32, forceSWAR bool) (*tailImportImage, error) {
	if len(source) < 8 || len(source) > MaxModuleBytes || siteBase > tailRAMaxSites {
		return nil, unsupported("private dynamic source/base bound")
	}
	owned := bytes.Clone(source)
	d, err := wasm.DecodeModuleByteBackedWithLimits(owned, wasm.ValidationFeatures{}, wasm.DecodeLimits{MaxTypes: MaxTypeDeclarations, MaxMetadataBytes: MaxModuleBytes})
	if err != nil {
		return nil, err
	}
	m := d.Module
	if len(m.Code) == 0 || len(m.Code) > MaxModuleFunctions || len(m.Types) > MaxTypeDeclarations || len(m.Imports) > MaxFunctionImports || len(m.Tables) != 1 || m.Tables[0].Init != nil || m.Tables[0].Type.Limits.Addr64 || !wasm.EqualValType(wasm.RefVal(m.Tables[0].Type.Ref), wasm.FuncRef) || len(m.Memories) != 0 || len(m.Globals) != 0 || len(m.Data) != 0 || len(m.Tags) != 0 || len(m.StringRefs) != 0 || m.Start != nil || m.BranchHints != nil || m.UsesCompactImports {
		return nil, unsupported("private dynamic owned-table whole-module profile")
	}
	for _, im := range m.Imports {
		if im.Type.Kind != wasm.ExternFunc {
			return nil, unsupported("private dynamic function import profile")
		}
	}
	for _, ex := range m.Exports {
		if ex.Index.Kind != wasm.ExternFunc || ex.Index.Index < uint32(len(m.Imports)) || uint64(ex.Index.Index) >= uint64(len(m.Imports)+len(m.Code)) {
			return nil, unsupported("private dynamic defined export profile")
		}
	}
	i := &tailImportImage{siteBase: siteBase, imports: len(m.Imports)}
	for _, rec := range m.Types {
		if len(rec.SubTypes) != 1 || !rec.SubTypes[0].Final || rec.SubTypes[0].HasPrefix || len(rec.SubTypes[0].Supers) != 0 || rec.SubTypes[0].Metadata.Describes.Present() || rec.SubTypes[0].Metadata.Descriptor.Present() {
			return nil, unsupported("private dynamic exact function types")
		}
		sig := &rec.SubTypes[0].Comp
		if err := tailRASignature(sig); err != nil {
			return nil, err
		}
		i.types = append(i.types, sig)
	}
	if err := wasm.ValidateModuleWithConfig(m, wasm.ValidationFeatures{}, 1, wasm.ValidationLimits{MaxFunctionLocals: 256}); err != nil {
		return nil, err
	}
	for n := range m.Imports {
		sig, ok := m.ImportFuncType(n)
		if !ok || swarSignatureSlots(sig.Params) > 64 || swarSignatureSlots(sig.Results) > 64 {
			return nil, unsupported("private dynamic import signature")
		}
		i.signatures = append(i.signatures, sig)
	}
	for n := range m.Code {
		sig, ok := m.LocalFuncType(n)
		if !ok {
			return nil, unsupported("private dynamic defined signature")
		}
		i.signatures = append(i.signatures, sig)
	}
	vector, err := moduleUsesSWAR(m)
	if err != nil {
		return nil, err
	}
	if vector || forceSWAR {
		mode := emissionMode{production: true, interruptible: true, invocationContext: true, foreignTableCalls: true, localTailCalls: true, importTailCalls: true, dynamicTailCalls: true, tailPlans: &i.plans, tailSiteBase: siteBase}
		c, err := compileSWARDecodedModuleProfile(m, mode, swarModuleTables, swarStateProfile{publicInitializers: true, publicStarts: true, exports: true, importedTable: true, functionTableImports: true})
		if err != nil {
			return nil, err
		}
		i.code, i.functions = c.code, c.functions
	} else {
		opts := CompileOptions{production: true, publicStarts: true, hostImports: true, Interruptible: true, InvocationContext: true, ForeignTableCalls: true, localTailCalls: true, importTailCalls: true, dynamicTailCalls: true, tailPlans: &i.plans, tailSiteBase: siteBase}
		c, err := compileDecodedModule(m, scalarRegisters[:], opts)
		if err != nil {
			return nil, err
		}
		i.code, i.functions = c.code, c.functions
	}
	return i, nil
}

// This stages only immutable symbolic metadata. Public compilation and native
// runtime admission still reject these dynamic plans until leases are wired.
func (i *tailImportImage) symbolicTailPlans() (*enc.NativeTailModule, error) {
	if i == nil || i.siteBase != 0 || len(i.plans) > tailRAMaxSites {
		return nil, unsupported("private symbolic tail image/count")
	}
	if _, _, err := NativeTailInstanceBudget(len(i.plans), len(i.code)); err != nil {
		return nil, err
	}
	values := 0
	for n, p := range i.plans {
		local := int(p.functionIndex) - i.imports
		if p.site != uint32(n) || local < 0 || local >= len(i.functions) || uint64(p.functionIndex) >= uint64(len(i.signatures)) || i.functions[local].FrameHeaderBytes != callFrameHeader || p.kind > enc.NativeTailReference {
			return nil, unsupported("private symbolic tail source frame/kind")
		}
		var sig *wasm.CompType
		if p.kind == enc.NativeTailDirectImport {
			if uint64(p.importIndex) >= uint64(i.imports) || p.typeIndex != 0 || p.referenceBase != 0 {
				return nil, unsupported("private symbolic direct tail fields")
			}
			sig = i.signatures[p.importIndex]
		} else {
			if p.importIndex != 0 || uint64(p.typeIndex) >= uint64(len(i.types)) {
				return nil, unsupported("private symbolic declared tail type")
			}
			sig = i.types[p.typeIndex]
		}
		if err := tailRASignature(sig); err != nil {
			return nil, err
		}
		if err := admitSWARLocalTailSignature(i.signatures[p.functionIndex], sig); err != nil {
			return nil, err
		}
		frame := i.functions[local].FrameBytes
		if frame < callFrameHeader || frame > MaxFrameBytes || frame&15 != 0 || p.sourceBase < callFrameHeader || p.sourceBase > frame || p.sourceBase&7 != 0 || p.sourceStride != 8 && p.sourceStride != 16 || len(sig.Params) > (frame-p.sourceBase)/p.sourceStride {
			return nil, unsupported("private symbolic tail parameter homes")
		}
		for _, typ := range sig.Params {
			if wasm.EqualValType(typ, wasm.V128) && p.sourceStride != 16 {
				return nil, unsupported("private symbolic tail vector home")
			}
		}
		if p.kind != enc.NativeTailDirectImport && (p.referenceBase < p.sourceBase+len(sig.Params)*p.sourceStride || p.referenceBase > frame-8 || p.referenceBase&7 != 0) {
			return nil, unsupported("private symbolic tail reference home")
		}
		values += len(sig.Params) + len(sig.Results)
		if err := NativeTailMetadataBudget(len(i.plans), values); err != nil {
			return nil, err
		}
	}
	m := &enc.NativeTailModule{Plans: make([]enc.NativeTailPlan, len(i.plans))}
	for n, p := range i.plans {
		m.Plans[n] = enc.NativeTailPlan{Kind: p.kind, TypeIndex: p.typeIndex, ReferenceBase: p.referenceBase, FunctionIndex: p.functionIndex, ImportIndex: p.importIndex, SourcePC: p.sourcePC, FrameBytes: i.functions[int(p.functionIndex)-i.imports].FrameBytes, SourceBase: p.sourceBase, SourceStride: p.sourceStride}
	}
	return m, nil
}

func stageNativeTailMetadata(c *Compiled, opts CompileOptions) (*enc.NativeTailModule, error) {
	var tail *enc.NativeTailModule
	if opts.NativeTailCalls {
		if _, _, err := NativeTailInstanceBudget(len(*opts.tailPlans), len(c.code)); err != nil {
			return nil, err
		}
		tail = &enc.NativeTailModule{}
		values := 0
		for _, p := range *opts.tailPlans {
			if opts.tailModule == nil {
				return nil, unsupported("staged tail module metadata")
			}
			var sig *wasm.CompType
			var ok bool
			switch p.kind {
			case enc.NativeTailDirectImport:
				sig, ok = opts.tailModule.FuncSignature(p.importIndex)
			case enc.NativeTailIndirect, enc.NativeTailReference:
				if !opts.dynamicTailCalls {
					return nil, unsupported("indirect tail requires native owner generations")
				}
				sig, ok = opts.tailModule.TypeFunc(p.typeIndex)
			default:
				return nil, unsupported("unknown native tail runtime attachment")
			}
			if !ok {
				return nil, unsupported("staged tail signature metadata")
			}
			values += len(sig.Params) + len(sig.Results)
			if err := NativeTailMetadataBudget(len(*opts.tailPlans), values); err != nil {
				return nil, err
			}
			local := int(p.functionIndex) - c.state.importedFunctions
			if local < 0 || local >= len(c.functions) || c.functions[local].FrameHeaderBytes != callFrameHeader {
				return nil, unsupported("staged tail finalized frame metadata")
			}
			tail.Plans = append(tail.Plans, enc.NativeTailPlan{Kind: p.kind, TypeIndex: p.typeIndex, ReferenceBase: p.referenceBase, FunctionIndex: p.functionIndex, ImportIndex: p.importIndex, SourcePC: p.sourcePC, FrameBytes: c.functions[local].FrameBytes, SourceBase: p.sourceBase, SourceStride: p.sourceStride})
		}
	}
	// The validated source can contain only unreachable dynamic tails. Those
	// instructions emit no code and need no plan. Each emitted plan above still
	// requires the retained source, native owner protocol and finalized frame.
	if (opts.referenceTailInstructions || opts.referenceFunctions && opts.indirectTailInstructions) &&
		(tail == nil || !opts.dynamicTailCalls || opts.tailModule == nil) {
		return nil, unsupported("dynamic tails require qualified native source metadata")
	}
	return tail, nil
}
