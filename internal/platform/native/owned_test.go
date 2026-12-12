package native

import (
	"runtime"
	"testing"
	"time"
)

func TestOwnedEntryKeepsSchedulerProgressAndDrainsClosedLease(t *testing.T) {
	if !Available {
		return
	}
	code, err := Publish(cancelProbe(), []uint32{0}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(code.Close)
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	code.Close()
	type result struct {
		status Exit
		err    error
	}
	done := make(chan result, 2)
	var contexts []*Context
	pending := 0
	defer func() {
		for _, ctx := range contexts {
			ctx.Cancel()
		}
		for pending != 0 {
			select {
			case <-done:
				pending--
			case <-time.After(5 * time.Second):
				// A failing entry still owns its record; do not free it early.
				t.Error("owned entry cleanup did not drain")
				return
			}
		}
		for _, ctx := range contexts {
			ctx.Close()
		}
	}()
	for range 2 {
		ctx, err := NewContext(0, 0, 16)
		if err != nil {
			t.Fatal(err)
		}
		contexts = append(contexts, ctx)
		pending++
		go func() {
			state := State{Depth: 1}
			status, err := ctx.RunOwnedState(lease, 0, &state)
			done <- result{status, err}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for lease.state.Load() != 2 {
		if time.Now().After(deadline) {
			t.Fatal("both owned entries did not acquire their code pins")
		}
		runtime.Gosched()
	}
	// Native execution remains inside the supported C transition, allowing a
	// collection to finish while both entries wait for an explicit interrupt.
	runtime.GC()
	lease.Close()
	for _, ctx := range contexts {
		ctx.Cancel()
	}
	for range 2 {
		select {
		case got := <-done:
			pending--
			if got.status != Poll || got.err != nil {
				t.Fatal("owned cancellation lost its entry pin", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("owned entry did not drain")
		}
	}
	if code.address != nil {
		t.Fatal("retired code survived its final owned entry")
	}
}

func TestOwnedEntryFastPathAndErrors(t *testing.T) {
	if !Available {
		return
	}
	ret1 := []byte{0xb8, 0x01, 0x00, 0x00, 0x00, 0xc3} // amd64: mov eax, 1; ret
	if runtime.GOARCH == "arm64" {
		ret1 = armWords(0x52800020, 0xd65f03c0) // arm64: mov w0, #1; ret
	}
	code, err := Publish(ret1, []uint32{0}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(code.Close)
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	ctx, err := NewContext(64, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ctx.Close)
	mem, err := NewMemory(65536, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mem.Close)
	if !mem.OwnedOpen() {
		t.Fatal("expected live non-shared memory to report OwnedOpen")
	}
	if err := ctx.BindOwnedMemory(mem); err != nil {
		t.Fatal(err)
	}
	// Rebinding identical memory keeps owned fast path intact.
	if err := ctx.BindOwnedMemory(mem); err != nil {
		t.Fatal(err)
	}
	state := State{Depth: 1, Fuel: 7}
	if exit, err := ctx.RunOwnedEntry(lease, 0, &state, true, true); err != nil || exit != Return {
		t.Fatalf("RunOwnedEntry with owned memory failed: exit=%v err=%v", exit, err)
	}
	if exit, err := ctx.RunOwnedEntry(lease, 0, &state, false, false); err != nil || exit != Return {
		t.Fatalf("RunOwnedEntry without needsMemory failed: exit=%v err=%v", exit, err)
	}
	if _, err := ctx.RunOwnedEntry(nil, 0, &state, true, false); err != ErrInvalid {
		t.Fatalf("nil lease: got %v want ErrInvalid", err)
	}
	if _, err := ctx.RunOwnedEntry(lease, 0, nil, true, false); err != ErrInvalid {
		t.Fatalf("nil state: got %v want ErrInvalid", err)
	}
	bad := State{Depth: 10}
	if _, err := ctx.RunOwnedEntry(lease, 0, &bad, true, false); err != ErrLimit {
		t.Fatalf("depth limit: got %v want ErrLimit", err)
	}
	if GuardPagesSupported() {
		probeCode, traps := guardedMemoryProbe()
		tCode, err := PublishTrapped(probeCode, []uint32{0}, traps, 1024)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tCode.Close)
		tLease, err := tCode.Acquire()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tLease.Close)
		gmem, err := NewGuardedMemory(65536, 65536)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(gmem.Close)
		if err := ctx.BindOwnedMemory(gmem); err != nil {
			t.Fatal(err)
		}
		tState := State{Depth: 1}
		if exit, err := ctx.RunOwnedEntry(tLease, 0, &tState, true, true); err != nil || exit != Return {
			t.Fatalf("RunOwnedEntry trapped failed: exit=%v err=%v", exit, err)
		}
	}
}
