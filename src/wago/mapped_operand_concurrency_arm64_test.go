//go:build arm64 && !wago_standalone

package wago

import (
	"context"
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
