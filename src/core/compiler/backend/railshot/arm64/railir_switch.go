//go:build arm64

package arm64

// convertCmpChainToSwitch lowers long linear chains of constant equality tests
// against the same i32 value:
//
//	if (x == c0) -> B0; else if (x == c1) -> B1; ... else -> default
//
// into a single O(1) irTermBrTable jump table when the chain has >= 5 unique
// cases within a bounded span (<= 256 entries and reasonable density).
func (f *irFunc) convertCmpChainToSwitch() bool {
	if len(f.rpo) < 6 || len(f.nodes) >= railIRMaxNodes-16 {
		return false
	}

	matchEqConst := func(condID, succ0, succ1 uint16, knownX uint16) (xVal uint16, c uint32, matchBlk, missBlk uint16, ok bool) {
		if condID == railIRNoVal || int(condID) >= len(f.nodes) {
			return 0, 0, 0, 0, false
		}
		cn := &f.nodes[condID]
		if cn.dead {
			return 0, 0, 0, 0, false
		}
		switch cn.op {
		case irI32Eq:
			a0, a1 := cn.arg0, cn.arg1
			if a0 == railIRNoVal || a1 == railIRNoVal {
				return 0, 0, 0, 0, false
			}
			if f.nodes[a1].op == irConstI32 && f.nodes[a0].typ == mtI32 && !f.nodes[a0].op.isConst() {
				return a0, uint32(f.nodes[a1].imm64), succ0, succ1, true
			}
			if f.nodes[a0].op == irConstI32 && f.nodes[a1].typ == mtI32 && !f.nodes[a1].op.isConst() {
				return a1, uint32(f.nodes[a0].imm64), succ0, succ1, true
			}
		case irI32Ne:
			a0, a1 := cn.arg0, cn.arg1
			if a0 == railIRNoVal || a1 == railIRNoVal {
				return 0, 0, 0, 0, false
			}
			if f.nodes[a1].op == irConstI32 && f.nodes[a0].typ == mtI32 && !f.nodes[a0].op.isConst() {
				return a0, uint32(f.nodes[a1].imm64), succ1, succ0, true
			}
			if f.nodes[a0].op == irConstI32 && f.nodes[a1].typ == mtI32 && !f.nodes[a1].op.isConst() {
				return a1, uint32(f.nodes[a0].imm64), succ1, succ0, true
			}
		case irI32Eqz:
			a0 := cn.arg0
			if a0 != railIRNoVal && f.nodes[a0].typ == mtI32 && !f.nodes[a0].op.isConst() {
				return a0, 0, succ0, succ1, true
			}
		default:
			if knownX != railIRNoVal && condID == knownX && cn.typ == mtI32 {
				return knownX, 0, succ1, succ0, true
			}
		}
		return 0, 0, 0, 0, false
	}

	// Fast O(B) pre-check: require at least one 2-step chain on the same xVal.
	hasCand := false
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term != irTermBranch || b.termOvf || b.succ0 == b.succ1 {
			continue
		}
		x0, _, _, miss0, ok := matchEqConst(b.termCond, b.succ0, b.succ1, railIRNoVal)
		if !ok || miss0 == railIRNoBlock || miss0 == bid {
			continue
		}
		nb := &f.blocks[miss0]
		if nb.isLoopHdr || len(nb.preds) != 1 || nb.term != irTermBranch || nb.termOvf {
			continue
		}
		x1, _, _, _, ok1 := matchEqConst(nb.termCond, nb.succ0, nb.succ1, x0)
		if ok1 && x1 == x0 {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false
	}

	// Count exact uses of every IR node so we only fold pure chain link blocks
	// whose internal nodes (cond + const) have zero external uses.
	nNodes := len(f.nodes)
	mark := f.tmpArena.Mark()
	defer f.tmpArena.Rewind(mark)
	useCnt := irArenaMake[uint16](f.tmpArena, nNodes)
	bumpUse := func(v uint16) {
		if v != railIRNoVal && int(v) < nNodes && useCnt[v] < 0xFFFF {
			useCnt[v]++
		}
	}
	for _, bid := range f.rpo {
		b := &f.blocks[bid]
		if b.term == irTermBranch || b.term == irTermBrTable || b.term == irTermReturn {
			bumpUse(b.termCond)
		}
		for _, pnid := range b.phis {
			pnd := &f.nodes[pnid]
			if pnd.dead || pnd.op != irPhi {
				continue
			}
			p := &f.phis[pnd.arg0]
			for k := uint16(0); k < p.inCount; k++ {
				bumpUse(f.phiInputs[p.inStart+uint32(k)].val)
			}
		}
		for _, nid := range b.nodes {
			nd := &f.nodes[nid]
			if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
				continue
			}
			switch nd.op {
			case irCall, irCallIndirect:
				for k := uint16(0); k < nd.arg1; k++ {
					bumpUse(f.extraArgs[nd.arg0+k])
				}
				if nd.op == irCallIndirect {
					bumpUse(nd.arg2)
				}
			case irSelect, irMemCopy, irMemFill, irMemScanI32, irV128Ternary:
				bumpUse(nd.arg0)
				bumpUse(nd.arg1)
				bumpUse(nd.arg2)
			case irLoad:
				bumpUse(nd.arg0)
				if nd.sub&irMemConstBaseFlag != 0 {
					bumpUse(nd.arg2)
				}
			case irStore:
				bumpUse(nd.arg0)
				bumpUse(nd.arg1)
				if nd.sub&irMemConstBaseFlag != 0 {
					bumpUse(nd.arg2)
				}
			case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable:
			default:
				bumpUse(nd.arg0)
				if nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
					bumpUse(nd.arg1)
				}
			}
		}
	}

	nBlks := len(f.blocks)
	consumed := irArenaMake[bool](f.tmpArena, nBlks)
	inChain := irArenaMake[bool](f.tmpArena, nBlks)
	changed := false

	type caseEntry struct {
		c        uint32
		matchBlk uint16
	}
	type stepInfo struct {
		blkID    uint16
		c        uint32
		matchBlk uint16
		missBlk  uint16
	}

	computeSpan := func(minU, maxU uint32, minS, maxS int32) (base uint32, span uint64) {
		uSpan := uint64(maxU) - uint64(minU) + 1
		sSpan := uint64(int64(maxS)-int64(minS)) + 1
		if sSpan < uSpan {
			return uint32(minS), sSpan
		}
		return minU, uSpan
	}

	for _, headID := range f.rpo {
		if consumed[headID] || len(f.nodes) >= railIRMaxNodes-4 {
			continue
		}
		head := &f.blocks[headID]
		if head.term != irTermBranch || head.termOvf || head.succ0 == head.succ1 {
			continue
		}
		xVal, c0, match0, miss0, ok := matchEqConst(head.termCond, head.succ0, head.succ1, railIRNoVal)
		if !ok || miss0 == railIRNoBlock || miss0 == headID {
			continue
		}

		steps := []stepInfo{{blkID: headID, c: c0, matchBlk: match0, missBlk: miss0}}
		seenConst := map[uint32]bool{c0: true}
		cases := []caseEntry{{c: c0, matchBlk: match0}}
		inChain[headID] = true
		minU, maxU := c0, c0
		minS, maxS := int32(c0), int32(c0)

		curID := miss0
		for curID != railIRNoBlock && !consumed[curID] && !inChain[curID] && len(cases) < 256 {
			cur := &f.blocks[curID]
			if cur.isLoopHdr || len(cur.preds) != 1 || cur.preds[0] != steps[len(steps)-1].blkID {
				break
			}
			if cur.term != irTermBranch || cur.termOvf || cur.succ0 == cur.succ1 {
				break
			}
			hasLivePhi := false
			for _, pnid := range cur.phis {
				if !f.nodes[pnid].dead {
					hasLivePhi = true
					break
				}
			}
			if hasLivePhi {
				break
			}
			xc, cc, mc, msc, okc := matchEqConst(cur.termCond, cur.succ0, cur.succ1, xVal)
			if !okc || xc != xVal {
				break
			}
			// Verify cur.nodes contains ONLY dead nodes, cur.termCond (sole use = termCond),
			// and constants whose sole use is cur.termCond.
			condNd := &f.nodes[cur.termCond]
			pureLink := true
			for _, nid := range cur.nodes {
				nd := &f.nodes[nid]
				if nd.dead {
					continue
				}
				if nid == cur.termCond {
					if int(nid) >= nNodes || useCnt[nid] != 1 {
						pureLink = false
						break
					}
					continue
				}
				if nd.op.isConst() {
					if int(nid) < nNodes && useCnt[nid] == 1 && (nid == condNd.arg0 || nid == condNd.arg1) {
						continue
					}
				}
				pureLink = false
				break
			}
			if !pureLink {
				break
			}

			// Check if adding cc keeps the span within 256 entries.
			nMinU, nMaxU := minU, maxU
			nMinS, nMaxS := minS, maxS
			if !seenConst[cc] {
				if cc < nMinU {
					nMinU = cc
				}
				if cc > nMaxU {
					nMaxU = cc
				}
				sc := int32(cc)
				if sc < nMinS {
					nMinS = sc
				}
				if sc > nMaxS {
					nMaxS = sc
				}
				_, nSpan := computeSpan(nMinU, nMaxU, nMinS, nMaxS)
				if nSpan > 256 {
					break
				}
			}

			inChain[curID] = true
			steps = append(steps, stepInfo{blkID: curID, c: cc, matchBlk: mc, missBlk: msc})
			if !seenConst[cc] {
				seenConst[cc] = true
				cases = append(cases, caseEntry{c: cc, matchBlk: mc})
				minU, maxU, minS, maxS = nMinU, nMaxU, nMinS, nMaxS
			}
			curID = msc
		}

		// Clean helper for inChain flags on exit.
		clearInChain := func() {
			for _, st := range steps {
				inChain[st.blkID] = false
			}
		}

		baseC, span := computeSpan(minU, maxU, minS, maxS)
		if len(cases) < 5 || span > 256 || (span > 64 && span > uint64(len(cases))*12) {
			clearInChain()
			continue
		}

		defaultBlk := steps[len(steps)-1].missBlk
		if defaultBlk == railIRNoBlock || inChain[defaultBlk] {
			clearInChain()
			continue
		}
		// Reject if any matchBlk is itself an internal chain link.
		badTgt := false
		for _, ce := range cases {
			if ce.matchBlk == railIRNoBlock || inChain[ce.matchBlk] {
				badTgt = true
				break
			}
		}
		if badTgt {
			clearInChain()
			continue
		}

		// Collect unique target blocks (all matchBlks + defaultBlk) and verify Phi safety:
		// every live Phi in any target T must agree on a single value across all chain preds
		// (and headID if already a pred of T), and no Phi input may be defined inside steps[1:].
		tgtSeen := make(map[uint16]bool, len(cases)+1)
		targets := make([]uint16, 0, len(cases)+1)
		addTgt := func(t uint16) {
			if !tgtSeen[t] {
				tgtSeen[t] = true
				targets = append(targets, t)
			}
		}
		addTgt(defaultBlk)
		for _, ce := range cases {
			addTgt(ce.matchBlk)
		}

		phiOK := true
		for _, tid := range targets {
			tb := &f.blocks[tid]
			for _, pnid := range tb.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				p := &f.phis[pnd.arg0]
				var agreed uint16 = railIRNoVal
				for k := uint16(0); k < p.inCount; k++ {
					inp := f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == railIRNoBlock || !inChain[inp.pred] {
						continue
					}
					if inp.val != railIRNoVal && int(inp.val) < len(f.nodes) {
						vBlk := f.nodes[inp.val].block
						if vBlk != headID && inChain[vBlk] {
							phiOK = false
							break
						}
					}
					if agreed == railIRNoVal {
						agreed = inp.val
					} else if agreed != inp.val {
						phiOK = false
						break
					}
				}
				if !phiOK {
					break
				}
			}
			if !phiOK {
				break
			}
		}
		if !phiOK {
			clearInChain()
			continue
		}

		// All checks passed! Rewrite headID to an O(1) irTermBrTable.
		idxVal := xVal
		if baseC != 0 {
			cID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irConstI32, typ: mtI32, block: headID,
				arg0: railIRNoVal, arg1: railIRNoVal, arg2: railIRNoVal,
				imm64: uint64(baseC), physReg: regNone, homeSlot: railIRNoSlot,
			})
			subID := uint16(len(f.nodes))
			f.nodes = append(f.nodes, irNode{
				op: irI32Sub, typ: mtI32, block: headID,
				arg0: xVal, arg1: cID, arg2: railIRNoVal,
				physReg: regNone, homeSlot: railIRNoSlot,
			})
			head.nodes = append(head.nodes, cID, subID)
			idxVal = subID
		}

		tblStart := uint32(len(f.tableTargets))
		for i := uint64(0); i < span; i++ {
			f.tableTargets = append(f.tableTargets, defaultBlk)
		}
		for _, ce := range cases {
			off := uint32(ce.c - baseC)
			f.tableTargets[tblStart+off] = ce.matchBlk
		}
		head.term = irTermBrTable
		head.termCond = idxVal
		head.succ0 = defaultBlk
		head.succ1 = railIRNoBlock
		head.tableStart = tblStart
		head.tableCount = uint32(span)

		// Rewrite Phi predecessor entries in every target block from steps[1:] -> headID
		// (keeping at most one entry for headID).
		for _, tid := range targets {
			tb := &f.blocks[tid]
			for _, pnid := range tb.phis {
				pnd := &f.nodes[pnid]
				if pnd.dead || pnd.op != irPhi {
					continue
				}
				p := &f.phis[pnd.arg0]
				hasHead := false
				for k := uint16(0); k < p.inCount; k++ {
					if f.phiInputs[p.inStart+uint32(k)].pred == headID {
						hasHead = true
						break
					}
				}
				for k := uint16(0); k < p.inCount; k++ {
					inp := &f.phiInputs[p.inStart+uint32(k)]
					if inp.pred == railIRNoBlock || inp.pred == headID || !inChain[inp.pred] {
						continue
					}
					if !hasHead {
						inp.pred = headID
						hasHead = true
					} else {
						inp.pred = railIRNoBlock
					}
				}
			}
		}

		for _, st := range steps {
			consumed[st.blkID] = true
		}
		clearInChain()
		changed = true
	}

	if changed {
		f.rebuildPredsAndPrunePhis()
	}
	return changed
}

// collapseEmptyPhiJoinBlocks collapses chains of empty Phi-only join blocks
// (B1 -> B2 -> ... -> S) produced by nested Wasm structured blocks around
// br_table/switch arms. Eliminating intermediate Phi layers prevents linear-scan
// regalloc from assigning distinct registers to each layer and emitting long
// cascading mov chains on every dispatch iteration.
func (f *irFunc) collapseEmptyPhiJoinBlocks() bool {
	if len(f.phis) == 0 || len(f.rpo) < 4 {
		return false
	}
	anyChanged := false
	for pass := 0; pass < 8; pass++ {
		nNodes := len(f.nodes)
		totalUses := make([]uint32, nNodes)
		addUse := func(v uint16) {
			if v != railIRNoVal && int(v) < nNodes {
				totalUses[v]++
			}
		}
		for _, bid := range f.rpo {
			b := &f.blocks[bid]
			addUse(b.termCond)
			for _, pnid := range b.phis {
				if f.nodes[pnid].dead {
					continue
				}
				pd := &f.phis[f.nodes[pnid].arg0]
				for k := uint16(0); k < pd.inCount; k++ {
					addUse(f.phiInputs[pd.inStart+uint32(k)].val)
				}
			}
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if nd.dead || nd.op.isConst() || nd.op == irParam || nd.op == irPhi || nd.op == irNop {
					continue
				}
				switch nd.op {
				case irCall, irCallIndirect:
					for k := uint16(0); k < nd.arg1; k++ {
						addUse(f.extraArgs[nd.arg0+k])
					}
					if nd.op == irCallIndirect {
						addUse(nd.arg2)
					}
				case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irV128Ternary:
					addUse(nd.arg0)
					addUse(nd.arg1)
					addUse(nd.arg2)
				case irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable:
				case irLoad:
					addUse(nd.arg0)
					if nd.sub&irMemConstBaseFlag != 0 {
						addUse(nd.arg2)
					}
				case irStore:
					addUse(nd.arg0)
					addUse(nd.arg1)
					if nd.sub&irMemConstBaseFlag != 0 {
						addUse(nd.arg2)
					}
				default:
					addUse(nd.arg0)
					if nd.arg1 != railIRNoVal && nd.op != irCopy && nd.op != irHostBase && nd.op != irGlobalSet && nd.op != irSpillGap && nd.op != irI32Eqz && nd.op != irI64Eqz {
						addUse(nd.arg1)
					}
				}
			}
		}

		changed := false
		for ri := len(f.rpo) - 1; ri >= 1; ri-- {
			bid := f.rpo[ri]
			b := &f.blocks[bid]
			if b.isLoopHdr || b.term != irTermJump || len(b.phis) == 0 || len(b.preds) == 0 {
				continue
			}
			sid := b.succ0
			if sid == railIRNoBlock || sid == bid || sid == f.rpo[0] {
				continue
			}
			s := &f.blocks[sid]
			if s.isLoopHdr || s.loopDepth != b.loopDepth || len(s.phis) == 0 {
				continue
			}
			hasLiveNode := false
			for _, nid := range b.nodes {
				nd := &f.nodes[nid]
				if !nd.dead && nd.op != irNop && nd.op != irPhi && nd.op != irParam {
					hasLiveNode = true
					break
				}
			}
			if hasLiveNode {
				continue
			}
			var uniqPreds [64]uint16
			nPreds := 0
			predBad := false
			for _, pid := range b.preds {
				if pid == bid || pid == sid {
					predBad = true
					break
				}
				dup := false
				for j := 0; j < nPreds; j++ {
					if uniqPreds[j] == pid {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
				if nPreds >= len(uniqPreds) {
					predBad = true
					break
				}
				uniqPreds[nPreds] = pid
				nPreds++
			}
			if predBad || nPreds == 0 || len(s.preds)+nPreds > 64 {
				continue
			}
			for _, spid := range s.preds {
				for j := 0; j < nPreds; j++ {
					if spid == uniqPreds[j] {
						predBad = true
						break
					}
				}
				if predBad {
					break
				}
			}
			if predBad {
				continue
			}
			phiBad := false
			for _, bpnid := range b.phis {
				if f.nodes[bpnid].dead {
					continue
				}
				var succUses uint32
				for _, spnid := range s.phis {
					if f.nodes[spnid].dead {
						continue
					}
					spd := &f.phis[f.nodes[spnid].arg0]
					for k := uint16(0); k < spd.inCount; k++ {
						in := f.phiInputs[spd.inStart+uint32(k)]
						if in.pred == bid && in.val == bpnid {
							succUses++
						}
					}
				}
				if totalUses[bpnid] != succUses {
					phiBad = true
					break
				}
				bpd := &f.phis[f.nodes[bpnid].arg0]
				for j := 0; j < nPreds; j++ {
					found := false
					for k := uint16(0); k < bpd.inCount; k++ {
						if f.phiInputs[bpd.inStart+uint32(k)].pred == uniqPreds[j] {
							found = true
							break
						}
					}
					if !found {
						phiBad = true
						break
					}
				}
				if phiBad {
					break
				}
			}
			if phiBad {
				continue
			}
			for _, spnid := range s.phis {
				if f.nodes[spnid].dead {
					continue
				}
				spd := &f.phis[f.nodes[spnid].arg0]
				found := false
				for k := uint16(0); k < spd.inCount; k++ {
					if f.phiInputs[spd.inStart+uint32(k)].pred == bid {
						found = true
						break
					}
				}
				if !found {
					phiBad = true
					break
				}
			}
			if phiBad {
				continue
			}

			for _, spnid := range s.phis {
				if f.nodes[spnid].dead {
					continue
				}
				spd := &f.phis[f.nodes[spnid].arg0]
				var bVal uint16 = railIRNoVal
				for k := uint16(0); k < spd.inCount; k++ {
					in := f.phiInputs[spd.inStart+uint32(k)]
					if in.pred == bid {
						bVal = in.val
						break
					}
				}
				newStart := uint32(len(f.phiInputs))
				for k := uint16(0); k < spd.inCount; k++ {
					in := f.phiInputs[spd.inStart+uint32(k)]
					if in.pred != bid {
						f.phiInputs = append(f.phiInputs, in)
					}
				}
				isBPhi := bVal != railIRNoVal && int(bVal) < nNodes && f.nodes[bVal].op == irPhi && f.nodes[bVal].block == bid
				for j := 0; j < nPreds; j++ {
					pid := uniqPreds[j]
					val := bVal
					if isBPhi {
						bpd := &f.phis[f.nodes[bVal].arg0]
						for k := uint16(0); k < bpd.inCount; k++ {
							in := f.phiInputs[bpd.inStart+uint32(k)]
							if in.pred == pid {
								val = in.val
								break
							}
						}
					}
					f.phiInputs = append(f.phiInputs, irPhiInput{pred: pid, val: val})
				}
				spd.inStart = newStart
				spd.inCount = uint16(uint32(len(f.phiInputs)) - newStart)
			}
			for j := 0; j < nPreds; j++ {
				pb := &f.blocks[uniqPreds[j]]
				switch pb.term {
				case irTermJump:
					if pb.succ0 == bid {
						pb.succ0 = sid
					}
				case irTermBranch:
					if pb.succ0 == bid {
						pb.succ0 = sid
					}
					if pb.succ1 == bid {
						pb.succ1 = sid
					}
				case irTermBrTable:
					if pb.succ0 == bid {
						pb.succ0 = sid
					}
					for k := uint32(0); k < pb.tableCount; k++ {
						if f.tableTargets[pb.tableStart+k] == bid {
							f.tableTargets[pb.tableStart+k] = sid
						}
					}
				}
			}
			newPreds := make([]uint16, 0, len(s.preds)+nPreds)
			for _, spid := range s.preds {
				if spid != bid {
					newPreds = append(newPreds, spid)
				}
			}
			newPreds = append(newPreds, uniqPreds[:nPreds]...)
			s.preds = newPreds
			for _, bpnid := range b.phis {
				f.nodes[bpnid].dead = true
			}
			b.phis = nil
			b.preds = nil
			b.term = irTermTrap
			b.succ0 = railIRNoBlock
			b.succ1 = railIRNoBlock
			changed = true
			anyChanged = true
		}
		if !changed {
			break
		}
		f.rebuildPredsAndPrunePhis()
	}
	if anyChanged {
		f.runDCE()
	}
	return anyChanged
}
