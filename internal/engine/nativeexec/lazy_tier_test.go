package nativeexec

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/execute"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestLazyMeteredAfterModuleCloseAndConcurrentAcquire(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	d := &module.Module{
		Types: []module.FuncType{{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}},
		Functions: []module.Function{
			{Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 1}, {Op: 0xb}}},
			{Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0xb}}},
		},
	}
	m := callSlots(t, d, wasm.Core3Features)
	c, err := Compile(context.Background(), m, codegen.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	// Metered Tier 1 must NOT be compiled eagerly.
	if c.shared.meteredReady.Load() {
		c.Close()
		t.Fatal("metered tier compiled eagerly")
	}
	l1, err := c.Acquire()
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	l2, err := c.Acquire()
	if err != nil {
		l1.Close()
		c.Close()
		t.Fatal(err)
	}
	// Close Module before any metered call; Acquire must fail, existing leases must stay live.
	c.Close()
	c.Close() // idempotent
	if _, err := c.Acquire(); !errors.Is(err, native.ErrClosed) {
		l1.Close()
		l2.Close()
		t.Fatalf("expected ErrClosed after Module.Close, got %v", err)
	}
	// Concurrent metered executions on both surviving leases trigger lazy Tier 1 once cleanly.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, lease := range []*Lease{l1, l2} {
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(l *Lease) {
				defer wg.Done()
				s := state.NewNative(state.DefaultLimits())
				defer s.Close()
				in, err := s.Allocate(m, nil)
				if err != nil {
					errs <- err
					return
				}
				b, err := New(context.Background(), map[*slots.Module]*Lease{m: l}, 256, 32, true)
				if err != nil {
					errs <- err
					return
				}
				defer b.Close()
				exec := execute.New(s, nil, execute.Config{
					Limits:  execute.Limits{MaxFrames: 32, MaxSlots: 256},
					Backend: b,
					Metered: true,
					Fuel:    100,
				})
				defer exec.Close()
				if err := exec.Start(in.Functions[0], []value.Value{{Lo: 41}}); err != nil {
					errs <- err
					return
				}
				if status := exec.Run(); status != execute.Done {
					errs <- errors.New("expected Done")
					return
				}
				if got := exec.Results(); len(got) != 1 || got[0].Lo != 42 {
					errs <- errors.New("wrong result")
					return
				}
			}(lease)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		l1.Close()
		l2.Close()
		t.Fatal(err)
	}
	if !l1.shared.meteredReady.Load() {
		l1.Close()
		l2.Close()
		t.Fatal("lazy metered tier did not become ready")
	}
	// Closing leases frees sharedState cleanly and rejects post-close lazy requests.
	l1.Close()
	l1.Close() // idempotent
	if err := l1.ensureMetered(context.Background()); !errors.Is(err, native.ErrClosed) {
		l2.Close()
		t.Fatalf("closed lease admitted ensureMetered: %v", err)
	}
	if _, err := l1.ensureUnexpanded(context.Background(), 0); !errors.Is(err, native.ErrClosed) {
		l2.Close()
		t.Fatalf("closed lease admitted ensureUnexpanded: %v", err)
	}
	l2.Close()
}

func TestLazyTierEdgeCasesAndUnexpandedFallback(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	// 1. Empty module (0 functions): ensureMetered marks ready cleanly without code.
	empty := callSlots(t, &module.Module{}, wasm.Core3Features)
	ec, err := Compile(context.Background(), empty, codegen.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	el, err := ec.Acquire()
	if err != nil {
		ec.Close()
		t.Fatal(err)
	}
	if err := el.ensureMetered(context.Background()); err != nil || !el.shared.meteredReady.Load() {
		t.Fatalf("empty module ensureMetered failed: %v", err)
	}
	el.Close()
	ec.Close()

	// 2. Module with guarded memory + leaf call: test ensureUnexpanded (trapped + cache hit + canceled + ErrLimit).
	d := &module.Module{
		Types:    []module.FuncType{{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}},
		Memories: []module.Limits{{Min: 1, Max: 1, HasMax: true}},
		Functions: []module.Function{
			{Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x28, A: 2, B: 0}, // i32.load
				{Op: 0x10, A: 1}, // call leaf
				{Op: 0xb},
			}},
			{Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x41, Bits: 5}, {Op: 0x6a}, {Op: 0xb}}},
		},
	}
	m := callSlots(t, d, wasm.Core3Features)
	c, err := Compile(context.Background(), m, codegen.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	l, err := c.Acquire()
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	defer l.Close()
	c.Close()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.ensureUnexpanded(canceled, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ensureUnexpanded, got %v", err)
	}
	if err := l.ensureMetered(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ensureMetered, got %v", err)
	}
	u1, err := l.ensureUnexpanded(context.Background(), 0)
	if err != nil || u1 == nil {
		t.Fatalf("ensureUnexpanded trapped func failed: %v", err)
	}
	u2, err := l.ensureUnexpanded(context.Background(), 0)
	if err != nil || u2 != u1 {
		t.Fatalf("ensureUnexpanded cache miss: %v", err)
	}
	if _, err := l.ensureUnexpanded(context.Background(), 99); !errors.Is(err, wasm.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for OOB row, got %v", err)
	}
	// Tight remainingBytes forces ErrLimit on unexpanded and metered compilation.
	l.shared.mu.Lock()
	savedRem := l.shared.remainingBytes
	l.shared.remainingBytes = 0
	l.shared.mu.Unlock()
	if _, err := l.ensureUnexpanded(context.Background(), 1); !errors.Is(err, wasm.ErrLimit) {
		t.Fatalf("expected ErrLimit for 0-budget unexpanded, got %v", err)
	}
	if err := l.ensureMetered(context.Background()); !errors.Is(err, wasm.ErrLimit) {
		t.Fatalf("expected ErrLimit for 0-budget metered, got %v", err)
	}
	l.shared.mu.Lock()
	l.shared.remainingBytes = savedRem
	l.shared.mu.Unlock()

	// 3. selectUnmeteredEntry SSA-inline ordinary fallback branch & invalid code branch.
	f1, f2 := m.Functions[0], m.Functions[1]
	fe := &functionEntries{ordinaryCode: f1, inlineCode: f2, expanded: 7, hasExpansion: true}
	if entry, _, _, needUnexp, ok := selectUnmeteredEntry(fe, f2, 0, 1, 100, 10); !ok || needUnexp || entry != 7 {
		t.Fatalf("expected inlineCode entry 7, got %d %v %v", entry, needUnexp, ok)
	}
	if _, _, _, needUnexp, ok := selectUnmeteredEntry(fe, f1, 0, 1, 100, 10); !ok || !needUnexp {
		t.Fatalf("expected needUnexpanded for ordinaryCode when inlineCode present: %v %v", needUnexp, ok)
	}
	if _, _, _, _, ok := selectUnmeteredEntry(fe, nil, 0, 1, 100, 10); ok {
		t.Fatal("expected ok=false for mismatched activeCode")
	}
	// 4. ChunkBuffer multi-chunk append crossing >512 KiB boundary.
	var cb chunkBuffer
	cb.appendBytes(make([]byte, 4096))
	cb.appendBytes(make([]byte, codeChunkSize))
	if len(cb.chunks) != 2 || len(cb.chunks[0]) != codeChunkSize || cb.total != codeChunkSize+4096 {
		t.Fatalf("unexpected chunkBuffer layout: chunks=%d len0=%d total=%d", len(cb.chunks), len(cb.chunks[0]), cb.total)
	}
	cb.release()
}
