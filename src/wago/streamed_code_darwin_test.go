//go:build darwin && arm64 && !tinygo && !wago_standalone

package wago

import (
	"bytes"
	"testing"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

func TestStreamedCodeActivation(t *testing.T) {
	compiled, err := Compile(NewRuntimeConfig().WithLazyCompilation(false), benchAddOneModule())
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	want := bytes.Clone(compiled.code)
	staging, err := coreruntime.NewDeferredCompilerCodeBuffer(9<<20, 9<<20, 32, true)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Close()
	if !staging.StreamingStaging() {
		t.Skip("file-backed staging unavailable")
	}
	if err := staging.AppendStreamed(want); err != nil {
		t.Fatal(err)
	}
	file, err := staging.DuplicateStagingFile()
	if err != nil {
		t.Fatal(err)
	}
	mapping, _, err := staging.Take()
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	compiled.retainCodeStaging(mapping)
	compiled.retainCodeStagingFile(file)
	compiled.code = mapping[:len(want):len(want)]
	compiled.executionView().code = compiled.code
	if err := compiled.prepareCodeMapping(); err != nil {
		t.Fatal(err)
	}
	if compiled.stagingCodeFile() != nil || compiled.stagingCodeMapping() != nil {
		t.Fatal("activation retained staging resources")
	}
	if !bytes.Equal(compiled.code, want) {
		t.Fatal("activation changed code bytes")
	}
	instance, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	got, err := instance.Invoke("f", 41)
	if err != nil || len(got) != 1 || got[0] != 42 {
		t.Fatalf("invoke = %v, %v", got, err)
	}
}
