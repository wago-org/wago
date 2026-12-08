//go:build arm64 && !wago_standalone

package wago

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// A body larger than the native scratch threshold, with a trapping operation,
// exercises the target operand arena while independent compiles overlap.
func TestConcurrentLargeOperandScratch(t *testing.T) {
	const workers, increments = 4, 3000
	rt := NewRuntime()
	t.Cleanup(func() { _ = rt.Close() })
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			body := []byte{0x41, 1, 0x41, 1, 0x6d, 0x1a, 0x41, byte(worker)}
			for i := 0; i < increments; i++ {
				body = append(body, 0x41, 1, 0x6a)
			}
			body = append(body, 0x0b)
			module := wasmtest.Module(
				wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(nil, []wasm.ValType{wasm.I32}))),
				wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
				wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
				wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(body))),
			)
			<-start
			compiled, err := rt.Compile(module)
			if err != nil {
				errs <- err
				return
			}
			defer compiled.Close()
			instance, err := rt.Instantiate(context.Background(), compiled)
			if err != nil {
				errs <- err
				return
			}
			defer instance.Close()
			got, err := instance.Invoke("run")
			if err != nil || len(got) != 1 || AsI32(got[0]) != int32(worker+increments) {
				errs <- fmt.Errorf("worker %d: run = %v, %v", worker, got, err)
			}
		}(worker)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestLargeLiveOperandPreservesTrapEffects(t *testing.T) {
	body := []byte{0x41, 0, 0x41, 7, 0x36, 2, 0, 0x41, 42}
	for i := 0; i < 40000; i++ {
		body = append(body, 0x41, 1, 0x1a)
	}
	// Leave the result live across the long run, then optionally trap.
	body = append(body, 0x20, 0, 0x04, 0x40, 0x00, 0x0b, 0x0b)
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(5, wasmtest.Vec([]byte{0, 1})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0), wasmtest.ExportEntry("memory", 2, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(body))),
	)
	compiled, err := Compile(NewRuntimeConfig().WithFunctionWorkers(1), module)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	instance, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	memory, err := instance.ExportedMemory("memory")
	if err != nil {
		t.Fatal(err)
	}
	got, err := instance.Invoke("run", 0)
	if err != nil || len(got) != 1 || AsI32(got[0]) != 42 || memory.UnsafeBytes()[0] != 7 {
		t.Fatalf("normal result = %v, %v; memory[0] = %d", got, err, memory.UnsafeBytes()[0])
	}
	memory.UnsafeBytes()[0] = 0
	_, err = instance.Invoke("run", 1)
	var trap *TrapError
	if !errors.As(err, &trap) || trap.Code != TrapUnreachable || memory.UnsafeBytes()[0] != 7 {
		t.Fatalf("trap = %v; memory[0] = %d", err, memory.UnsafeBytes()[0])
	}
}

func TestLargeRegisterOperandSurvivesArenaRewind(t *testing.T) {
	// Division forces the parameter value into a register before the long run
	// of short-lived operands. The result must remain owned across rewinds.
	body := []byte{0x20, 0, 0x41, 3, 0x6d}
	for i := 0; i < 40000; i++ {
		body = append(body, 0x41, 1, 0x1a)
	}
	body = append(body, 0x0b)
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(wasmtest.Code(body))),
	)
	compiled, err := Compile(NewRuntimeConfig().WithFunctionWorkers(1), module)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	instance, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	for _, input := range []uint64{0, 42, 0x80000000, 0xffffffff} {
		got, err := instance.Invoke("run", input)
		if err != nil || len(got) != 1 || AsI32(got[0]) != int32(uint32(input))/3 {
			t.Fatalf("run(%d) = %v, %v", input, got, err)
		}
	}
}
