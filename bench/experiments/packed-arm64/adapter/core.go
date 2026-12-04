package main

import (
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/wasmbench/wasmbench/protocol"
)

var sourceRevision = "unknown"

type adapter struct {
	barrier       func(protocol.PhaseEvent) error
	prep          *protocol.Preparation
	wasm          []byte
	compileConfig *historicalRuntimeConfig
	compiled      *historicalCompiled
	instance      *historicalInstance
	fn            *historicalFunction
	imports       historicalImports
}

func (a *adapter) close() {
	if a.instance != nil {
		a.instance.Close()
	}
	if a.compiled != nil {
		a.compiled.Close()
	}
	a.instance = nil
	a.compiled = nil
	a.fn = nil
}
func (a *adapter) closeAll() {
	a.close()
	a.imports = nil
}
func (a *adapter) instantiate(c *historicalCompiled) (*historicalInstance, error) {
	return historicalInstantiate(c, a.imports)
}
func (a *adapter) initialize(m *historicalInstance) error {
	if name := a.prep.Workload.Initialize; name != "" {
		f, e := m.WasmFunc(name)
		if e != nil {
			return e
		}
		_, e = f.Invoke()
		if e != nil {
			return e
		}
	}
	return a.applyInput(m)
}
func (a *adapter) applyInput(m *historicalInstance) error {
	return a.prep.Workload.Input.Apply(func(name string) ([]uint64, error) {
		f, err := m.WasmFunc(name)
		if err != nil {
			return nil, err
		}
		return f.Invoke()
	}, m.Write)
}
func (a *adapter) fresh() error {
	if a.instance != nil {
		a.instance.Close()
	}
	var e error
	a.instance, e = a.instantiate(a.compiled)
	if e != nil {
		return e
	}
	if e = a.initialize(a.instance); e != nil {
		return e
	}
	a.fn, e = a.instance.WasmFunc(a.prep.Workload.Export)
	return e
}
func (a *adapter) compilePrepared() error {
	if a.compiled == nil {
		var e error
		a.compiled, e = historicalCompile(a.compileConfig, a.wasm)
		if e != nil {
			return e
		}
	}
	return nil
}
func (a *adapter) setup() error {
	if err := a.compilePrepared(); err != nil {
		return err
	}
	if a.instance == nil {
		return a.fresh()
	}
	return nil
}
func (a *adapter) verify(m *historicalInstance, v []uint64) error {
	return a.verifyCompiled(a.compiled, m, v)
}
func (a *adapter) verifyCompiled(c *historicalCompiled, m *historicalInstance, v []uint64) error {
	if a.prep.Workload.Oracle.Kind != "exact_u64" || !slices.Equal(v, a.prep.Workload.Oracle.Expected) {
		return fmt.Errorf("incorrect result: got %v want %v", v, a.prep.Workload.Oracle.Expected)
	}
	var base uint64
	if name := a.prep.Workload.Oracle.OutputPointerExport; name != "" {
		f, err := m.WasmFunc(name)
		if err != nil {
			return fmt.Errorf("incorrect result: output pointer: %w", err)
		}
		v, err := f.Invoke()
		if err != nil || len(v) != 1 || v[0] > 0xffffffff {
			return fmt.Errorf("incorrect result: invalid output pointer")
		}
		base = v[0]
	}
	for _, check := range a.prep.Workload.Oracle.Memory {
		want, e := hex.DecodeString(check.Hex)
		if e != nil {
			return e
		}
		offset := base + uint64(check.Offset)
		if offset > 0xffffffff || uint64(len(want)) > 0x100000000-offset {
			return fmt.Errorf("incorrect result: output pointer overflow")
		}
		got, ok := m.Read(uint32(offset), uint32(len(want)))
		if !ok || !slices.Equal(got, want) {
			return fmt.Errorf("incorrect result: memory oracle mismatch")
		}
	}
	return nil
}
func (a *adapter) checkModule(c *historicalCompiled) error {
	m, e := a.instantiate(c)
	if e != nil {
		return e
	}
	defer m.Close()
	if e = a.initialize(m); e != nil {
		return e
	}
	if a.prep.Workload.Vectors != nil {
		return a.checkVectors(m)
	}
	f, e := m.WasmFunc(a.prep.Workload.Export)
	if e != nil {
		return e
	}
	v, e := f.Invoke(a.prep.Workload.Args...)
	if e != nil {
		return e
	}
	return a.verifyCompiled(c, m, v)
}
func (a *adapter) run(r *protocol.RunRequest) ([]protocol.Sample, error) {
	if a.prep == nil || r == nil {
		return nil, fmt.Errorf("prepare required")
	}
	if !slices.Contains([]string{"compile", "instantiate", "first-call", "steady"}, r.Scenario) || r.PhaseBarriers || a.prep.Profile != "timing" {
		return nil, fmt.Errorf("reactor diagnostic supports four timing phases")
	}
	if r.Samples < 1 || r.Samples > 100000 || r.Operations < 1 || r.Operations > 1000000 || r.Warmup < 0 {
		return nil, fmt.Errorf("invalid batch")
	}
	if a.prep.Workload.Vectors != nil {
		return a.runVectors(r)
	}
	// Compile samples validate their own fresh module; no unmeasured setup compile.
	if r.Scenario != "compile" {
		if e := a.setup(); e != nil {
			return nil, e
		}
	}
	warmup := 0
	if r.Scenario == "steady" {
		warmup = r.Warmup
	}
	out := make([]protocol.Sample, 0, r.Samples+warmup)
	for i := -warmup; i < r.Samples; i++ {
		ops := r.Operations
		if r.Scenario == "first-call" || a.prep.Workload.Reset == "fresh_instance_per_sample" {
			ops = 1
		}
		if r.Scenario == "first-call" || (r.Scenario == "steady" && a.prep.Workload.Reset == "fresh_instance_per_sample") {
			if e := a.fresh(); e != nil {
				return nil, e
			}
		}
		var result []uint64
		var elapsed int64
		if r.Scenario == "steady" || r.Scenario == "first-call" {
			results := make([][]uint64, ops)
			for j := range results {
				results[j] = make([]uint64, 0, len(a.prep.Workload.Oracle.Expected))
			}
			var e error
			start := time.Now()
			for j := 0; j < ops; j++ {
				v, err := a.fn.Invoke(a.prep.Workload.Args...)
				if err != nil {
					e = err
					break
				}
				// Wago invalidates its instance-owned result slice on the next
				// invocation, including an oracle's output-pointer export.
				results[j] = append(results[j], v...)
			}
			elapsed = time.Since(start).Nanoseconds()
			if e != nil {
				return nil, e
			}
			for _, v := range results {
				if e = a.verify(a.instance, v); e != nil {
					return nil, e
				}
			}
			result = results[len(results)-1]
		} else {
			for j := 0; j < ops; j++ {
				switch r.Scenario {
				case "compile":
					start := time.Now()
					c, e := historicalCompile(a.compileConfig, a.wasm)
					elapsed += time.Since(start).Nanoseconds()
					if e != nil {
						return nil, e
					}
					e = a.checkModule(c)
					c.Close()
					if e != nil {
						return nil, e
					}
				case "instantiate":
					start := time.Now()
					m, e := a.instantiate(a.compiled)
					elapsed += time.Since(start).Nanoseconds()
					if e != nil {
						return nil, e
					}
					if e = a.initialize(m); e == nil {
						var f *historicalFunction
						f, e = m.WasmFunc(a.prep.Workload.Export)
						if e == nil {
							var v []uint64
							v, e = f.Invoke(a.prep.Workload.Args...)
							if e == nil {
								e = a.verify(m, v)
							}
						}
					}
					m.Close()
					if e != nil {
						return nil, e
					}
				}
			}
		}
		s := protocol.Sample{Index: i + warmup, Warmup: i < 0, ElapsedNS: elapsed, Operations: ops, SampleType: "batch_average", Verified: true, Result: result}
		if ops == 1 {
			s.SampleType = "individual_operation"
		}
		out = append(out, s)
	}
	return out, nil
}
