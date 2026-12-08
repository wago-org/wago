// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

// CompileStage identifies a module-compilation stage in CompileResourceStats.
// Keep this list architecture-neutral so both Railshot targets expose the same
// resource ledger.
type CompileStage uint8

const (
	CompileStageHints CompileStage = iota
	CompileStageFunctions
	CompileStageFinalize
	CompileStageCount
)

// CompileResourceStats attributes retained compiler metadata, scratch and
// repeated work. It is populated only when the caller enables ModuleStats.
// Payload and Go runtime/GC metrics remain separate: callers can pair this
// ledger with runtime/metrics without conflating the two.
type CompileResourceStats struct {
	ScalarScratchPeak, ScalarScratchRetained, ScalarScratchDiscarded uint64

	StageNanos [CompileStageCount]uint64

	HintHeaderBytes  uint64
	HintSidecarBytes uint64

	FunctionAttempts uint64

	// EmissionScratchPeak is the serial function buffer plus staged write buffer.
	EmissionScratchPeak uint64

	// NodeScratchReserved is the sum of workers' initial operand-node backing.
	// Peak is the sum of each worker's individual high-water (an envelope, not a
	// claim that every worker peaked simultaneously). Retained is the backing left
	// when compilation finishes; Discarded is cumulative backing released after a
	// smaller successor no longer used a worker's overflow chunks.
	NodeScratchReserved  uint64
	NodeScratchPeak      uint64
	NodeScratchRetained  uint64
	NodeScratchDiscarded uint64

	// ControlScratch fields use the same summed-worker envelope convention for
	// pointer-rich control-frame backing. ARM64 can discard unusually large
	// backing at function boundaries as well as at worker completion.
	ControlScratchReserved  uint64
	ControlScratchPeak      uint64
	ControlScratchRetained  uint64
	ControlScratchDiscarded uint64
}

// WorkerScratchStats is the scalar handoff retained after one parallel compiler
// worker releases its scratch object. It deliberately contains no slice, map, or
// pointer fields, so final module assembly cannot keep worker scratch reachable.
type WorkerScratchStats struct {
	ScalarPeak, ScalarRetained, ScalarDiscarded uint64

	NodeReserved  uint64
	NodePeak      uint64
	NodeRetained  uint64
	NodeDiscarded uint64

	ControlReserved  uint64
	ControlPeak      uint64
	ControlRetained  uint64
	ControlDiscarded uint64
}

// AddWorkerScratch merges one worker's pointer-free scratch snapshot into the
// module resource ledger.
func (s *CompileResourceStats) AddWorkerScratch(w WorkerScratchStats) {
	s.ScalarScratchPeak += w.ScalarPeak
	s.ScalarScratchRetained += w.ScalarRetained
	s.ScalarScratchDiscarded += w.ScalarDiscarded

	s.NodeScratchReserved += w.NodeReserved
	s.NodeScratchPeak += w.NodePeak
	s.NodeScratchRetained += w.NodeRetained
	s.NodeScratchDiscarded += w.NodeDiscarded
	s.ControlScratchReserved += w.ControlReserved
	s.ControlScratchPeak += w.ControlPeak
	s.ControlScratchRetained += w.ControlRetained
	s.ControlScratchDiscarded += w.ControlDiscarded
}
