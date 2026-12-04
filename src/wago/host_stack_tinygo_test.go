//go:build tinygo && scheduler.threads

package wago

import (
	"errors"
	"testing"
)

func TestReusableHostStack(t *testing.T) {
	rt := NewRuntime()
	in := Instance{rt: rt}
	errTest := errors.New("test host error")
	outer := func() ([]uint64, error) {
		// A nested host call must get another stack. Waiting for the
		// first worker here would deadlock this invocation.
		return in.invokeOnHostStack(func() ([]uint64, error) { return []uint64{42}, errTest })
	}
	got, err := in.invokeOnHostStack(outer)
	if err != errTest || len(got) != 1 || got[0] != 42 {
		t.Fatalf("nested host stack returned %v, %v", got, err)
	}
	worker := rt.hostStack.worker
	if worker == nil {
		t.Fatal("runtime did not create a worker")
	}
	panicTest := func() (got any) {
		defer func() { got = recover() }()
		_, _ = in.invokeOnHostStack(func() ([]uint64, error) { panic(errTest) })
		return
	}
	if got := panicTest(); got != errTest {
		t.Errorf("host panic = %v, want %v", got, errTest)
	}
	got, err = in.invokeOnHostStack(outer)
	if err != errTest || len(got) != 1 || got[0] != 42 || rt.hostStack.worker != worker {
		t.Fatalf("host stack failed to reuse worker after panic, result %v, %v", got, err)
	}
	nilPanic := runHostStackCall(func() ([]uint64, error) { panic(nil) })
	if nilPanic.returned {
		t.Fatal("worker reported a successful return after panic(nil)")
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	<-worker.done
	if _, ok := rt.hostStack.tryCall(outer); ok {
		t.Fatal("runtime accepted a job after shutdown")
	}
}
