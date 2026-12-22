//go:build linux && amd64 && !tinygo

package riscv64

import (
	core "github.com/wago-org/wago/src/core/runtime"
	"testing"
)

func TestCurrentCoreStackContract(t *testing.T) {
	if DefaultNativeStackBytes != core.DefaultNativeStackBytes || MinNativeStackBytes != core.MinNativeStackBytes || MaxNativeStackBytes != core.MaxNativeStackBytes || trapBufferBytes != core.TrapBufferBytes {
		t.Fatal("current runtime stack/trap contract drifted")
	}
	e, err := core.NewEngineWithStackBytes(core.MinNativeStackBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	// On Linux amd64 with the P-retaining scheduler enabled, Engine reserves
	// 1024 bytes at the top of the foreign stack for its durable nativeActivation
	// (matching darwin/arm64).
	want := uintptr(core.MinNativeStackBytes - stackFenceMargin)
	got := e.StackTop() - e.StackLimit()
	if got != want && got != want-1024 {
		t.Fatalf("current stack fence margin drifted: got %d, want %d (or %d with activation reserve)", got, want, want-1024)
	}
}
