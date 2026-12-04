package main

import (
	wago "github.com/wago-org/wago"
	"github.com/wasmbench/wasmbench/protocol"
)

type historicalRuntimeConfig = wago.RuntimeConfig

func historicalConfig() *historicalRuntimeConfig { return wago.NewRuntimeConfig() }

type historicalCompiled struct{ *wago.Compiled }

func historicalArtifact(*historicalCompiled) ([]byte, error) {
	return nil, unsupportedRequest("pinned Wago source removed trusted compiled-artifact serialization")
}

func historicalCompile(cfg *historicalRuntimeConfig, b []byte) (*historicalCompiled, error) {
	c, e := wago.CompileWithConfig(cfg, b)
	if e != nil {
		return nil, e
	}
	return &historicalCompiled{c}, nil
}
func historicalLoad(b []byte) (*historicalCompiled, error) {
	c, e := wago.Load(b)
	if e != nil {
		return nil, e
	}
	return &historicalCompiled{c}, nil
}

type historicalImports = *wago.Imports

func historicalIdentityImports() (historicalImports, error) {
	im := wago.NewImports()
	im.HostFunc("wasmbench", "identity", func(v int32) int32 { return v })
	return im, nil
}
func historicalAbortImports() (historicalImports, error) {
	im := wago.NewImports()
	im.HostFunc("env", "abort", wago.HostCallFunc(func(call wago.HostCall) {
		panic(protocol.AssemblyScriptAbort(uint32(call.I32(0)), uint32(call.I32(1)), uint32(call.I32(2)), uint32(call.I32(3))))
	})).Params(wago.ValI32, wago.ValI32, wago.ValI32, wago.ValI32).Results()
	return im, nil
}

type historicalInstance struct {
	*wago.Instance
	c *historicalCompiled
}

func (in *historicalInstance) nativeCodeInstance() any { return in.Instance }
func historicalInstantiate(c *historicalCompiled, imports historicalImports) (*historicalInstance, error) {
	m, e := wago.Instantiate(c.Compiled, imports)
	if e != nil {
		return nil, e
	}
	return &historicalInstance{m, c}, nil
}

type historicalFunction struct {
	m      *historicalInstance
	name   string
	params []byte
}

func (m *historicalInstance) WasmFunc(name string) (*historicalFunction, error) {
	p, _, e := m.c.Signature(name)
	if e != nil {
		return nil, e
	}
	types := make([]byte, len(p))
	for i, v := range p {
		types[i] = byte(v)
	}
	return &historicalFunction{m, name, types}, nil
}
func (f *historicalFunction) Invoke(args ...uint64) ([]uint64, error) {
	return f.m.Instance.Invoke(f.name, args...)
}
