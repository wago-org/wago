package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	apiwago "github.com/wago-org/wago/src/wago"
	"io"
	"os"
	"strconv"
	"syscall"

	"github.com/wasmbench/wasmbench/protocol"
)

type requestReader struct {
	bytes []byte
	bad   bool
}

func (r *requestReader) take(n int) []byte {
	if n < 0 || n > len(r.bytes) {
		r.bad = true
		return nil
	}
	head := r.bytes[:n]
	r.bytes = r.bytes[n:]
	return head
}
func (r *requestReader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}
func (r *requestReader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}
func (r *requestReader) text() string { return string(r.take(int(r.u32()))) }
func (r *requestReader) count(minimumBytes int) int {
	n := int(r.u32())
	if n < 0 || n > len(r.bytes)/minimumBytes {
		r.bad = true
		return 0
	}
	return n
}
func (r *requestReader) values() []uint64 {
	v := make([]uint64, r.count(8))
	for i := range v {
		v[i] = r.u64()
	}
	return v
}

func readPreparation(data []byte) (*protocol.Preparation, error) {
	r := requestReader{bytes: data}
	if string(r.take(4)) != "WGR1" {
		return nil, fmt.Errorf("unsupported reactor transport")
	}
	p := &protocol.Preparation{Profile: "timing", Artifact: r.text(), ArtifactSHA256: r.text()}
	w := &p.Workload
	w.ABI = "core"
	w.Export, w.Reset, w.HostProfile, w.Initialize = r.text(), r.text(), r.text(), r.text()
	w.Oracle.Kind, w.Oracle.OutputPointerExport = r.text(), r.text()
	w.Args, w.Oracle.Expected = r.values(), r.values()
	w.Oracle.Memory = make([]protocol.MemoryCheck, r.count(8))
	for i := range w.Oracle.Memory {
		w.Oracle.Memory[i] = protocol.MemoryCheck{Offset: r.u32(), Hex: r.text()}
	}
	flags := r.take(2)
	if flags == nil || flags[0] > 1 || flags[1] > 1 {
		return nil, fmt.Errorf("invalid reactor input flags")
	}
	if flags[0] == 1 {
		w.Input = &protocol.MemoryInput{PointerExport: r.text(), Offset: r.u32(), Hex: r.text()}
	}
	if flags[1] == 1 {
		v := &protocol.VectorContract{InputOffset: r.u32(), OutputOffset: r.u32(), OutputLen: int(r.u32()), Mod: int(r.u32())}
		w.VectorByteBudget = r.u64()
		v.InputPointerExport, v.OutputPointerExport = r.text(), r.text()
		v.Cases = make([]protocol.VectorCase, r.count(8))
		for i := range v.Cases {
			v.Cases[i] = protocol.VectorCase{Len: int(r.u32()), Out: r.text()}
		}
		w.Vectors = v
	}
	if r.bad || len(r.bytes) != 0 {
		return nil, fmt.Errorf("invalid reactor request length")
	}
	return p, nil
}

func mapInput(path string) ([]byte, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > int64(^uint(0)>>1) {
		return nil, nil, fmt.Errorf("invalid regular artifact")
	}
	buf, err := syscall.Mmap(int(f.Fd()), 0, int(info.Size()), syscall.PROT_READ, syscall.MAP_PRIVATE)
	if err != nil {
		return nil, nil, err
	}
	clearSource := apiwago.FixtureOwnReadOnlySource(buf)
	return buf, func() {
		clearSource()
		if err := syscall.Munmap(buf); err != nil {
			panic(err)
		}
	}, nil
}

func runRequest() error {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		return err
	}
	prep, err := readPreparation(data)
	if err != nil {
		return err
	}
	a := &adapter{prep: prep}
	var release func()
	defer func() {
		a.closeAll()
		if release != nil {
			release()
		}
	}()
	switch prep.Workload.HostProfile {
	case "":
	case "identity-v1":
		a.imports, err = historicalIdentityImports()
	case protocol.AssemblyScriptAbortProfile:
		a.imports, err = historicalAbortImports()
	default:
		return fmt.Errorf("unsupported host profile")
	}
	if err != nil {
		return err
	}
	if os.Getenv("WAGO_REACTOR_MAP_INPUT") == "1" {
		a.wasm, release, err = mapInput(prep.Artifact)
	} else {
		a.wasm, err = os.ReadFile(prep.Artifact)
	}
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(a.wasm)) != prep.ArtifactSHA256 {
		return fmt.Errorf("artifact digest mismatch")
	}
	a.compileConfig = historicalConfig()
	fmt.Println(`{"version":1,"id":1,"status":"ok"}`)
	if len(os.Args) != 2 {
		return fmt.Errorf("need one lifecycle scenario")
	}
	request := protocol.RunRequest{Scenario: os.Args[1], Samples: 1, Operations: 1}
	switch request.Scenario {
	case "compile":
	case "instantiate", "first-call":
		request.Samples = 3
	case "steady":
		request.Samples, request.Warmup = 5, 2
	default:
		return fmt.Errorf("unsupported reactor scenario")
	}
	samples, err := a.run(&request)
	if err != nil {
		return err
	}
	if len(samples) != request.Samples+request.Warmup {
		return fmt.Errorf("wrong sample count")
	}
	line := []byte(`{"version":1,"id":2,"status":"ok","samples":[`)
	for i, sample := range samples {
		if !sample.Verified || sample.ElapsedNS <= 0 || sample.Operations != 1 {
			return fmt.Errorf("unverified reactor sample")
		}
		if i != 0 {
			line = append(line, ',')
		}
		line = append(line, `{"verified":true,"operations":1,"elapsed_ns":`...)
		line = strconv.AppendInt(line, sample.ElapsedNS, 10)
		line = append(line, `,"warmup":`...)
		line = strconv.AppendBool(line, sample.Warmup)
		line = append(line, '}')
	}
	line = append(line, "]}\n"...)

	if _, err = os.Stdout.Write(line); err != nil {
		return err
	}
	if os.Getenv("WAGO_DIGEST_NATIVE") != "1" {
		return nil
	}
	compiled, err := historicalCompile(a.compileConfig, a.wasm)
	if err != nil {
		return err
	}
	defer compiled.Close()
	digest := sha256.New()
	size, err := compiled.WriteCodeTo(digest)
	if err != nil {
		return err
	}
	fmt.Printf("NATIVE %d %x\n", size, digest.Sum(nil))
	return nil
}

func main() {
	if err := runRequest(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
