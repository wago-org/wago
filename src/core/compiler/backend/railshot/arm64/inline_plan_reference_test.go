//go:build (linux || darwin) && arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

func collectInlinedCallees(caller *wasm.Func, targets inlineTargetTable) []*inlineTarget {
	callees, _ := planInlinedCallees(caller, targets, false)
	return callees
}

// allCallsWillInline reports whether every call in caller is a direct call that
// the current inline plan will splice. This lets frame/register planning treat
// such a caller as truly call-free: no BL remains to clobber LR or local pins.
// Calls in loops honor the same regression guard as callOp.
func allCallsWillInline(caller *wasm.Func, targets inlineTargetTable, policy CodegenPolicy) bool {
	if targets.empty() || len(caller.BodyBytes) == 0 {
		return false
	}
	r := wasm.NewReader(caller.BodyBytes)
	var imm wasm.InstructionImmediate
	var controlLoops uint64 // one bit per ordinary control frame
	controlDepth := 0
	var deepControls []bool // pathological depth beyond the fixed 64-bit stack
	loopDepth := 0
	sawCall := false
	for r.HasNext() {
		op, err := r.Byte()
		if err != nil {
			return false
		}
		if err := targets.classifier.ClassifyInto(r, op, &imm); err != nil {
			return false
		}
		switch op {
		case 0x02, 0x04: // block, if
			if controlDepth < 64 {
				controlLoops &^= uint64(1) << controlDepth
			} else {
				deepControls = append(deepControls, false)
			}
			controlDepth++
		case 0x03: // loop
			if controlDepth < 64 {
				controlLoops |= uint64(1) << controlDepth
			} else {
				deepControls = append(deepControls, true)
			}
			controlDepth++
			loopDepth++
		case 0x0b: // end (the final function end has no matching entry here)
			if controlDepth != 0 {
				controlDepth--
				wasLoop := false
				if controlDepth < 64 {
					bit := uint64(1) << controlDepth
					wasLoop = controlLoops&bit != 0
					controlLoops &^= bit
				} else {
					i := controlDepth - 64
					wasLoop = deepControls[i]
					deepControls = deepControls[:i]
				}
				if wasLoop {
					loopDepth--
				}
			}
		}
		switch imm.Kind {
		case wasm.InstrCall:
			sawCall = true
			t := targets.target(int(imm.Index))
			if t == nil || t.recursive() || (loopDepth != 0 && t.inlineInLoopIsRegressive()) {
				return false
			}
		case wasm.InstrReturnCall, wasm.InstrCallIndirect, wasm.InstrReturnCallIndirect, wasm.InstrCallRef, wasm.InstrReturnCallRef:
			return false
		}
	}
	return sawCall
}
