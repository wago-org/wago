package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func field(raw []byte) (string, []byte) {
	if len(raw) < 4 {
		panic("short input header")
	}
	length := uint64(binary.LittleEndian.Uint32(raw))
	if length > uint64(len(raw)-4) {
		panic("short input field")
	}
	end := 4 + int(length)
	return string(raw[4:end]), raw[end:]
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	must(err)
	if len(raw) < 4 || string(raw[:4]) != "WGR1" {
		panic("wrong input transport")
	}
	path, raw := field(raw[4:])
	want, _ := field(raw)
	data, err := os.ReadFile(path)
	must(err)
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != want {
		panic("wrong Wasm artifact")
	}
	features := wasm.ValidationFeatures{
		CompactImports:       true,
		MultiMemory:          true,
		ExtendedConstGlobals: true,
		GCConstExpr:          true,
	}
	start := time.Now()
	module, err := wasm.DecodeModuleWithFeatures(data, wasm.ValidationFeatures{MultiMemory: features.MultiMemory})
	must(err)
	var analysis wasm.ValidatedModuleAnalysis
	err = wasm.ValidateModuleWithAnalysis(module, features, 1, wasm.ValidationLimits{}, &analysis)
	elapsed := time.Since(start)
	must(err)
	fmt.Printf("VALIDATED %s %d\n", want, elapsed.Nanoseconds())
}
