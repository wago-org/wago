// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago_test

import (
	"context"
	"strings"
	"testing"

	"github.com/wago-org/wago"
)

func ssULEB(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func ssSLEB(v int64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		more := !((v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0))
		if more {
			b |= 0x80
		}
		out = append(out, b)
		if !more {
			return out
		}
	}
}

func ssSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, ssULEB(uint64(len(payload)))...)
	return append(out, payload...)
}

func ssFuncBody(locals []byte, body []byte) []byte {
	var b []byte
	if len(locals) == 0 {
		b = append(b, 0) // 0 local decl groups
	} else {
		b = append(b, locals...)
	}
	b = append(b, body...)
	b = append(b, 0x0b) // end
	return append(ssULEB(uint64(len(b))), b...)
}

func TestStackSwitchingDefaultEnabled(t *testing.T) {
	cfg := wago.NewRuntimeConfig()
	if !cfg.CoreFeatures().IsEnabled(wago.CoreFeatureStackSwitching) {
		t.Fatal("CoreFeatureStackSwitching must be enabled by default")
	}
}

// TestStackSwitchingGeneratorSuspendResume exercises:
//   - cont.new
//   - suspend $yield (i32) -> (i32)
//   - resume $ct (on $yield $on_yield)
//   - multi-step yield/resume ping-pong
func TestStackSwitchingGeneratorSuspendResume(t *testing.T) {
	// Types:
	//   0: func (i32) -> (i32)   (worker & tag $yield)
	//   1: cont 0                (cont (i32) -> (i32))
	//   2: func () -> (i32)      (run export)
	//   3: func () -> (i32, ref 1) (block type for on $yield)
	typeSec := []byte{
		4,
		0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32)->(i32)
		0x5d, 0, // type 1: cont 0
		0x60, 0, 1, 0x7f, // type 2: ()->(i32)
		0x60, 0, 2, 0x7f, 0x64, 1, // type 3: ()->(i32, ref 1)
	}
	// Funcs: 0=worker(type 0), 1=run(type 2)
	funcSec := []byte{2, 0, 2}
	// Tags: 0=yield(type 0)
	tagSec := []byte{1, 0x00, 0}
	// Elem (declarative so ref.func 0 is valid)
	elemSec := []byte{1, 0x03, 0x00, 1, 0}
	// Exports: "run" -> func 1
	expSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}

	// worker(x: i32) -> i32:
	//   a = suspend $yield(x + 10)
	//   b = suspend $yield(a + 20)
	//   return b + 30
	workerBody := []byte{
		0x20, 0, // local.get 0 (x)
		0x41, 10, // i32.const 10
		0x6a,    // i32.add
		0xe2, 0, // suspend 0 -> returns a
		0x41, 20, // i32.const 20
		0x6a,    // i32.add
		0xe2, 0, // suspend 0 -> returns b
		0x41, 30, // i32.const 30
		0x6a, // i32.add
	}

	// run() -> i32:
	//   local 0: i32 (val), local 1: (ref null 1) (cont)
	//   k = cont.new 1 (ref.func 0)
	//   block $done (result i32)
	//     block $on_yield2 (type 3: -> i32, ref 1)
	//       block $on_yield1 (type 3: -> i32, ref 1)
	//         i32.const 5
	//         local.get 1 (k)
	//         resume 1 (on 0 0) -> if returns, br $done
	//         br 2 ($done)
	//       end ($on_yield1 -> stack: [15, k1])
	//       local.set 1 (k1)
	//       i32.const 100
	//       i32.add         (15 + 100 = 115)
	//       local.get 1
	//       resume 1 (on 0 0) -> if returns, br $done
	//       br 1 ($done)
	//     end ($on_yield2 -> stack: [135, k2])
	//     local.set 1 (k2)
	//     i32.const 1000
	//     i32.add         (135 + 1000 = 1135)
	//     local.get 1
	//     resume 1 ()     (returns 1135 + 30 = 1165)
	//   end
	runLocals := []byte{2, 1, 0x7f, 1, 0x63, 1}
	runBody := []byte{
		0xd2, 0, // ref.func 0
		0xe0, 1, // cont.new 1
		0x21, 1, // local.set 1
		0x02, 0x7f, // block $done (result i32)
		0x02, 3, // block $on_yield2 (type 3)
		0x02, 3, // block $on_yield1 (type 3)
		0x41, 5, // i32.const 5
		0x20, 1, // local.get 1
		0xe3, 1, 1, 0x00, 0, 0, // resume 1 (on 0 label 0)
		0x0c, 2, // br 2 ($done)
		0x0b,    // end $on_yield1 -> [15, k1]
		0x21, 1, // local.set 1
		0x41, 0xe4, 0x00, // i32.const 100 (sleb)
		0x6a,    // i32.add (115)
		0x20, 1, // local.get 1
		0xe3, 1, 1, 0x00, 0, 0, // resume 1 (on 0 label 0)
		0x0c, 1, // br 1 ($done)
		0x0b,    // end $on_yield2 -> [135, k2]
		0x21, 1, // local.set 1
	}
	runBody = append(runBody, 0x41)
	runBody = append(runBody, ssSLEB(1000)...)
	runBody = append(runBody,
		0x6a,    // i32.add (1135)
		0x20, 1, // local.get 1
		0xe3, 1, 0, // resume 1 () -> 1165
		0x0b, // end $done
	)

	codeSec := []byte{2}
	codeSec = append(codeSec, ssFuncBody(nil, workerBody)...)
	codeSec = append(codeSec, ssFuncBody(runLocals, runBody)...)

	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, ssSection(1, typeSec)...)
	mod = append(mod, ssSection(3, funcSec)...)
	mod = append(mod, ssSection(13, tagSec)...)
	mod = append(mod, ssSection(7, expSec)...)
	mod = append(mod, ssSection(9, elemSec)...)
	mod = append(mod, ssSection(10, codeSec)...)

	// Disabled feature flag must reject.
	disabledCfg := wago.NewRuntimeConfig().WithFeature(wago.CoreFeatureStackSwitching, false)
	if _, err := disabledCfg.Compile(mod); err == nil {
		t.Fatal("expected error when CoreFeatureStackSwitching is disabled")
	}

	rt := wago.NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("run")
	if err != nil {
		t.Fatalf("Invoke(run): %v", err)
	}
	if len(res) != 1 || res[0] != 1165 {
		t.Fatalf("run() = %v, want [1165]", res)
	}
}

// TestStackSwitchingContBindAndLinearTraps verifies:
//   - cont.bind partial application
//   - double-resume trap ("continuation already consumed")
//   - unhandled suspend trap ("unhandled suspend")
func TestStackSwitchingContBindAndLinearTraps(t *testing.T) {
	// Types:
	//   0: func (i32, i32) -> (i32)
	//   1: cont 0
	//   2: func (i32) -> (i32)
	//   3: cont 2
	//   4: func () -> (i32)
	//   5: func () -> ()
	typeSec := []byte{
		6,
		0x60, 2, 0x7f, 0x7f, 1, 0x7f, // 0
		0x5d, 0, // 1: cont (i32,i32)->(i32)
		0x60, 1, 0x7f, 1, 0x7f, // 2
		0x5d, 2, // 3: cont (i32)->(i32)
		0x60, 0, 1, 0x7f, // 4
		0x60, 0, 0, // 5
	}
	// Funcs:
	//   0: sub(a, b) = a - b (type 0)
	//   1: test_bind() -> i32 (type 4)
	//   2: test_double_resume() -> i32 (type 4)
	//   3: test_unhandled() -> () (type 5)
	funcSec := []byte{4, 0, 4, 4, 5}
	tagSec := []byte{1, 0x00, 5} // tag 0: () -> ()
	elemSec := []byte{1, 0x03, 0x00, 1, 0}
	expSec := []byte{3}
	addExp := func(name string, idx byte) {
		expSec = append(expSec, byte(len(name)))
		expSec = append(expSec, name...)
		expSec = append(expSec, 0x00, idx)
	}
	addExp("test_bind", 1)
	addExp("test_double_resume", 2)
	addExp("test_unhandled", 3)

	// sub(a, b) = a - b
	subBody := []byte{0x20, 0, 0x20, 1, 0x6b}
	// test_bind(): bind(50, cont.new(sub)) then resume(8) -> 42
	bindBody := []byte{
		0x41, 50, // i32.const 50
		0xd2, 0, // ref.func 0
		0xe0, 1, // cont.new 1
		0xe1, 1, 3, // cont.bind 1 -> 3 (binds 50 as arg 0)
		0x41, 8, // i32.const 8 (arg 1)
		// swap order? resume expects [params..., contref] -> store bound cont in local 0!
	}
	bindLocals := []byte{1, 1, 0x63, 3}
	bindBody = []byte{
		0x41, 50, // i32.const 50
		0xd2, 0, // ref.func 0
		0xe0, 1, // cont.new 1
		0xe1, 1, 3, // cont.bind 1 -> 3
		0x21, 0, // local.set 0
		0x41, 8, // i32.const 8
		0x20, 0, // local.get 0
		0xe3, 3, 0, // resume 3 () -> 50 - 8 = 42
	}
	// test_double_resume(): resume same cont twice -> trap!
	doubleLocals := []byte{1, 1, 0x63, 1}
	doubleBody := []byte{
		0xd2, 0, // ref.func 0
		0xe0, 1, // cont.new 1
		0x21, 0, // local.set 0
		0x41, 10, 0x41, 3, 0x20, 0, 0xe3, 1, 0, 0x1a, // resume 1 (); drop
		0x41, 10, 0x41, 3, 0x20, 0, 0xe3, 1, 0, // second resume -> TRAP!
	}
	// test_unhandled(): suspend 0 -> trap!
	unhandledBody := []byte{0xe2, 0}

	codeSec := []byte{4}
	codeSec = append(codeSec, ssFuncBody(nil, subBody)...)
	codeSec = append(codeSec, ssFuncBody(bindLocals, bindBody)...)
	codeSec = append(codeSec, ssFuncBody(doubleLocals, doubleBody)...)
	codeSec = append(codeSec, ssFuncBody(nil, unhandledBody)...)

	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, ssSection(1, typeSec)...)
	mod = append(mod, ssSection(3, funcSec)...)
	mod = append(mod, ssSection(13, tagSec)...)
	mod = append(mod, ssSection(7, expSec)...)
	mod = append(mod, ssSection(9, elemSec)...)
	mod = append(mod, ssSection(10, codeSec)...)

	rt := wago.NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("test_bind")
	if err != nil || len(res) != 1 || res[0] != 42 {
		t.Fatalf("test_bind() = %v, %v; want [42]", res, err)
	}
	if _, err := inst.Invoke("test_double_resume"); err == nil || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("test_double_resume() err = %v, want continuation already consumed", err)
	}
	if _, err := inst.Invoke("test_unhandled"); err == nil || !strings.Contains(err.Error(), "unhandled suspend") {
		t.Fatalf("test_unhandled() err = %v, want unhandled suspend", err)
	}
}

// TestStackSwitchingResumeThrowCatch verifies resume_throw delivers an
// exception into a suspended continuation where try_table catches it.
func TestStackSwitchingResumeThrowCatch(t *testing.T) {
	// Types:
	//   0: func () -> (i32)
	//   1: cont 0
	//   2: func () -> ()         (tag 0: yield)
	//   3: func (i32) -> ()      (tag 1: err_tag)
	//   4: func () -> (ref 1)    (block type for on yield)
	typeSec := []byte{
		5,
		0x60, 0, 1, 0x7f, // 0
		0x5d, 0, // 1: cont ()->(i32)
		0x60, 0, 0, // 2
		0x60, 1, 0x7f, 0, // 3
		0x60, 0, 1, 0x64, 1, // 4: () -> (ref 1)
	}
	funcSec := []byte{2, 0, 0} // 0=worker, 1=run
	tagSec := []byte{2, 0x00, 2, 0x00, 3}
	elemSec := []byte{1, 0x03, 0x00, 1, 0}
	expSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}

	// worker():
	//   block $caught (result i32)
	//     try_table (catch 1 0)
	//       suspend 0
	//       i32.const 999
	//       br 1
	//     end
	//     i32.const 888
	//   end
	workerBody := []byte{
		0x02, 0x7f, // block $caught (result i32)
		0x1f, 0x40, 1, 0x00, 1, 0, // try_table () (catch tag=1 label=0 -> $caught)
		0xe2, 0, // suspend 0
		0x41, 0xe7, 0x07, // i32.const 999
		0x0c, 1, // br 1
		0x0b,             // end try_table
		0x41, 0xf8, 0x06, // i32.const 888
		0x0b, // end block
	}

	// run():
	//   block $yielded (type 4: -> ref 1)
	//     ref.func 0; cont.new 1; resume 1 (on 0 0)
	//     return
	//   end -> stack has [k]
	//   local.set 0
	//   i32.const 77
	//   local.get 0
	//   resume_throw 1 1 () -> catches 77 and returns 77!
	runLocals := []byte{1, 1, 0x63, 1}
	runBody := []byte{
		0x02, 4, // block $yielded (type 4)
		0xd2, 0, // ref.func 0
		0xe0, 1, // cont.new 1
		0xe3, 1, 1, 0x00, 0, 0, // resume 1 (on 0 0)
		0x0f,    // return
		0x0b,    // end block -> [k]
		0x21, 0, // local.set 0
		0x41, 0xcd, 0x00, // i32.const 77
		0x20, 0, // local.get 0
		0xe4, 1, 1, 0, // resume_throw cont=1 tag=1 ()
	}

	codeSec := []byte{2}
	codeSec = append(codeSec, ssFuncBody(nil, workerBody)...)
	codeSec = append(codeSec, ssFuncBody(runLocals, runBody)...)

	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, ssSection(1, typeSec)...)
	mod = append(mod, ssSection(3, funcSec)...)
	mod = append(mod, ssSection(13, tagSec)...)
	mod = append(mod, ssSection(7, expSec)...)
	mod = append(mod, ssSection(9, elemSec)...)
	mod = append(mod, ssSection(10, codeSec)...)

	rt := wago.NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("run")
	if err != nil || len(res) != 1 || res[0] != 77 {
		t.Fatalf("run() = %v, %v; want [77]", res, err)
	}
}

func BenchmarkStackSwitchingSuspendResumePingPong(b *testing.B) {
	// Types: 0=(i32)->(i32), 1=cont 0, 2=(i32)->(i32) loop runner, 3=()->(i32, ref 1)
	typeSec := []byte{
		4,
		0x60, 1, 0x7f, 1, 0x7f,
		0x5d, 0,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 0, 2, 0x7f, 0x64, 1,
	}
	funcSec := []byte{2, 0, 2}
	tagSec := []byte{1, 0x00, 0}
	elemSec := []byte{1, 0x03, 0x00, 1, 0}
	expSec := []byte{1, 4, 'p', 'i', 'n', 'g', 0x00, 1}

	// worker(n): loops suspending n times, incrementing x each time.
	// loop: if n == 0 return 0; n--; suspend(n); br 0
	workerBody := []byte{
		0x03, 0x40, // loop
		0x20, 0, 0x45, // local.get 0; i32.eqz
		0x04, 0x40, 0x41, 0, 0x0f, 0x0b, // if return 0 end
		0x20, 0, 0x41, 1, 0x6b, 0x22, 0, // local.tee 0 (n-1)
		0xe2, 0, 0x1a, // suspend 0; drop
		0x0c, 0, // br 0
		0x0b, // end loop
		0x41, 0,
	}

	// ping(n): runs worker(n) to completion handling every suspend in a loop.
	pingLocals := []byte{1, 1, 0x63, 1}
	pingBody := []byte{
		0xd2, 0, 0xe0, 1, 0x21, 1, // k = cont.new(worker)
		0x03, 0x40, // loop
		0x02, 3, // block $on_yield (type 3: -> i32, ref 1)
		0x20, 0, 0x20, 1, // args: n, k
		0xe3, 1, 1, 0x00, 0, 0, // resume 1 (on 0 0)
		0x0f,    // return result when finished
		0x0b,    // end block -> [val, k']
		0x21, 1, // local.set 1 (k')
		0x1a,    // drop val
		0x0c, 0, // br loop
		0x0b,
		0x41, 0,
	}

	codeSec := []byte{2}
	codeSec = append(codeSec, ssFuncBody(nil, workerBody)...)
	codeSec = append(codeSec, ssFuncBody(pingLocals, pingBody)...)

	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, ssSection(1, typeSec)...)
	mod = append(mod, ssSection(3, funcSec)...)
	mod = append(mod, ssSection(13, tagSec)...)
	mod = append(mod, ssSection(7, expSec)...)
	mod = append(mod, ssSection(9, elemSec)...)
	mod = append(mod, ssSection(10, codeSec)...)

	rt := wago.NewRuntime()
	defer rt.Close()
	compiled, err := rt.Compile(mod)
	if err != nil {
		b.Fatal(err)
	}
	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := inst.Invoke("ping", 10); err != nil {
			b.Fatal(err)
		}
	}
}
