package nativeexec

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/execute"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestSharedIndirectTableFitsLinearCodeBudget(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	const count = 128
	d := &module.Module{Types: []module.FuncType{{Results: []wasm.ValueType{wasm.I32}}},
		Tables: []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 1}}}}
	for range count {
		d.Functions = append(d.Functions, module.Function{Body: module.Expr{{Op: 0x41}, {Op: 0x11}, {Op: 0xb}}})
	}
	m := callSlots(t, d, wasm.Core3Features)
	config := codegen.Config{SharedDispatch: true, FunctionCount: count, TableCount: 1,
		LinkedCallees: map[uint32]*slots.Function{}, LinkedSignatures: make([]uint32, count), LinkedTypeLabels: m.IR.Validated.TypeLabels()}
	for i, f := range m.Functions {
		config.LinkedCallees[uint32(i)] = f
		config.LinkedSignatures[i] = config.LinkedTypeLabels[0]
	}
	dispatchSize := count * uint64(codegen.DispatchRowBytes(runtime.GOARCH))
	var tier0Size, tier1Size uint64 = dispatchSize, dispatchSize
	for _, unmetered := range []bool{false, true} {
		config.Unmetered, config.NativeAllocations, config.NativeFrameRegisters = unmetered, unmetered, unmetered
		config.NativeCallLimits = unmetered
		config.OmitOffsets = true
		config.ResumablePCsOnly = unmetered
		config.StickyCancel = unmetered
		config.CalleeSavedCalls = unmetered && runtime.GOARCH == "arm64"
		if unmetered {
			config.NativeFunction = 1
		}
		body, err := codegen.CompileFunctionWithConfig(runtime.GOARCH, m.Functions[0], codegen.DefaultLimits(), config)
		if err != nil || len(body.DispatchRelocations) != 1 {
			t.Fatal(body, err)
		}
		single := config
		single.FunctionCount = 1
		single.LinkedSignatures = config.LinkedSignatures[:1]
		single.LinkedCallees = map[uint32]*slots.Function{0: m.Functions[0]}
		small, err := codegen.CompileFunctionWithConfig(runtime.GOARCH, m.Functions[0], codegen.DefaultLimits(), single)
		// Allow bounded differences in immediate/address encodings, without
		// imposing one architecture's absolute body size on the other.
		if err != nil || len(body.Entry.Code) > len(small.Entry.Code)+64 {
			t.Fatal("caller body grows with dispatch table", err)
		}
		if !unmetered {
			tier1Size += uint64(len(body.Entry.Code)) * count
			continue
		}
		// Packed call-site immediates can use fewer words for function zero.
		// Sum the exact production identities instead of extrapolating it.
		for i := range count {
			config.NativeFunction = uint64(i) + 1
			body, err := codegen.CompileFunctionWithConfig(runtime.GOARCH, m.Functions[i], codegen.DefaultLimits(), config)
			if err != nil {
				t.Fatal(err)
			}
			tier0Size += uint64(len(body.Entry.Code))
		}
	}
	limits := codegen.DefaultLimits()
	limits.MaxCodeBytes = tier0Size
	c, err := Compile(context.Background(), m, limits)
	if err != nil {
		t.Fatal("shared rows did not fit exact Tier 0 image budget", tier0Size, err)
	}
	c.Close()
	if !c.linked {
		t.Fatal("indirect metadata is not linear", c.linked, tier0Size)
	}
	limits.MaxCodeBytes = tier0Size - 1
	if c, err := compileModule(context.Background(), m, limits, true, false); !errors.Is(err, wasm.ErrLimit) {
		if c != nil {
			c.Close()
		}
		t.Fatal("shared table escaped aggregate code budget", err)
	}
	// Linking still yields to complete ordinary tiers under a smaller quota.
	c, err = Compile(context.Background(), m, limits)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if c.linked {
		t.Fatal("expected bounded ordinary fallback")
	}
	// Lazy metered Tier 1 respects the exact remaining aggregate budget.
	limits.MaxCodeBytes = tier0Size + tier1Size
	c, err = Compile(context.Background(), m, limits)
	if err != nil {
		t.Fatal("both tiers should fit aggregate budget", err)
	}
	l, err := c.Acquire()
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	c.Close()
	if err := l.ensureMetered(context.Background()); err != nil || !l.shared.meteredLinked {
		l.Close()
		t.Fatal("expected linked lazy metered tier", l.shared.meteredLinked, err)
	}
	l.Close()
	limits.MaxCodeBytes = tier0Size + tier1Size - 1
	c, err = Compile(context.Background(), m, limits)
	if err != nil {
		t.Fatal(err)
	}
	l, err = c.Acquire()
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	c.Close()
	if err := l.ensureMetered(context.Background()); err != nil || l.shared.meteredLinked {
		l.Close()
		t.Fatal("expected lazy metered tier to fall back to unlinked under tight budget", l.shared.meteredLinked, err)
	}
	l.Close()
}

func TestLinkedIndirectRetargetingFallbacksAndQuotas(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	sig := module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}
	d := &module.Module{Types: []module.FuncType{sig, {Results: []wasm.ValueType{wasm.I64}}},
		Tables:    []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 1}}},
		Functions: []module.Function{{Body: module.Expr{{Op: 0x20}, {Op: 0x41}, {Op: 0x11}, {Op: 0xb}}}}}
	for i := uint64(1); i <= 64; i++ {
		d.Functions = append(d.Functions, module.Function{Body: module.Expr{{Op: 0x20}, {Op: 0x41, Bits: i}, {Op: 0x6a}, {Op: 0xb}}})
	}
	d.Functions = append(d.Functions, module.Function{Type: 1, Body: module.Expr{{Op: 0x42}, {Op: 0xb}}})
	m := callSlots(t, d, wasm.Core3Features)
	for _, metered := range []bool{false, true} {
		s := state.NewNative(state.DefaultLimits())
		t.Cleanup(s.Close)
		in, err := s.Allocate(m, nil)
		if err != nil {
			t.Fatal(err)
		}
		other, err := s.Allocate(m, nil)
		if err != nil {
			t.Fatal(err)
		}
		host, err := s.NewHost(sig, "echo")
		if err != nil {
			t.Fatal(err)
		}
		limits := execute.Limits{MaxFrames: 128, MaxSlots: 2048}
		e, n := callExecution(t, s, m, in, metered, limits)
		for _, target := range []struct {
			ref, want uint64
			host      bool
			trap      wasm.TrapCode
		}{
			{ref: in.Functions[64], want: 71},
			{ref: in.Functions[63], want: 70},
			{ref: in.Functions[1], want: 8},
			{trap: wasm.TrapUninitializedElement},
			{ref: in.Functions[65], trap: wasm.TrapIndirectCallType},
			{ref: host.Function, host: true, want: 20},
			{ref: other.Functions[64], want: 71},
			{ref: in.Functions[64], want: 71},
		} {
			in.Tables[0].Values[0] = target.ref
			if err := e.Start(in.Functions[0], []value.Value{{Lo: 7}}); err != nil {
				t.Fatal(err)
			}
			status := e.Run()
			if target.host {
				if status != execute.HostRequest || e.Host().Args[0].Lo != 7 {
					t.Fatal("lost imported target", status, e.Err())
				}
				if err := e.ResumeHost([]value.Value{{Lo: target.want}}, nil); err != nil {
					t.Fatal(err)
				}
				status = e.Run()
			}
			if target.trap != wasm.NoTrap {
				var trap *wasm.Trap
				if status != execute.Failed || !errors.As(e.Err(), &trap) || trap.Code != target.trap {
					t.Fatal("changed indirect trap", target, status, e.Err())
				}
			} else if status != execute.Done || e.Results()[0].Lo != target.want {
				t.Fatal("changed indirect target", metered, target, status, e.Err(), e.Results())
			}
		}
		if n.callWords[nativeabi.CallHeaderBytes/8+nativeabi.CallResumeOffset/8] == 0 {
			t.Fatal("the distant indirect target never used generated frames")
		}
		for _, limited := range []execute.Limits{{MaxFrames: 1, MaxSlots: 2048}, {MaxFrames: 128, MaxSlots: uint32(len(m.Functions[0].Slots))}} {
			if err := e.SetLimits(limited); err != nil {
				t.Fatal(err)
			}
			if err := e.Start(in.Functions[0], []value.Value{{Lo: 7}}); err != nil || e.Run() != execute.Failed || !errors.Is(e.Err(), wasm.ErrLimit) {
				t.Fatal("indirect call exceeded invocation quota", metered, limited, err, e.Err())
			}
		}
	}
}

func TestLinkedIndirectLargeCalleeAndLiveCallerRegs(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	// Caller keeps a live local across a linked call_indirect into both a tiny
	// callee and a callee with >256 local slots (exercising callZeroDynamic slow path).
	sig := module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}
	d := &module.Module{
		Types:  []module.FuncType{sig, {Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}}},
		Tables: []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
		Elements: []module.Element{{
			Mode: module.Active, Offset: module.Expr{{Op: 0x41, Bits: 0}, {Op: 0xb}},
			Type: wasm.FuncRef, Functions: []uint32{1, 2},
		}},
		Functions: []module.Function{
			{
				Type: 1,
				// (param $x i32) (param $idx i32) -> (i32.add $x (call_indirect (type 0) $x $idx))
				Body: module.Expr{
					{Op: 0x20, A: 0},
					{Op: 0x20, A: 0},
					{Op: 0x20, A: 1},
					{Op: 0x11, A: 0, B: 0},
					{Op: 0x6a},
					{Op: 0xb},
				},
			},
			{
				Type:       0,
				Locals:     []module.Local{{Count: 300, Type: wasm.I64}},
				LocalCount: 300,
				// Returns (local.get 0) + i32(local.get 299) + 10; local 299 must be zeroed.
				Body: module.Expr{
					{Op: 0x20, A: 0},
					{Op: 0x20, A: 299},
					{Op: 0xa7},
					{Op: 0x6a},
					{Op: 0x41, Bits: 10},
					{Op: 0x6a},
					{Op: 0xb},
				},
			},
			{
				Type: 0,
				Body: module.Expr{
					{Op: 0x20, A: 0},
					{Op: 0x41, Bits: 20},
					{Op: 0x6a},
					{Op: 0xb},
				},
			},
		},
	}
	m := callSlots(t, d, wasm.Core3Features)
	s := state.NewNative(state.DefaultLimits())
	t.Cleanup(s.Close)
	in, err := s.Allocate(m, nil)
	if err != nil {
		t.Fatal(err)
	}
	in.Tables[0].Values[0] = in.Functions[1]
	in.Tables[0].Values[1] = in.Functions[2]
	e, _ := callExecution(t, s, m, in, false, execute.Limits{MaxFrames: 64, MaxSlots: 2048})
	for _, tc := range []struct {
		x, idx, want uint64
	}{{5, 0, 20}, {5, 1, 30}} {
		if err := e.Start(in.Functions[0], []value.Value{{Lo: tc.x}, {Lo: tc.idx}}); err != nil {
			t.Fatal(tc, err)
		}
		if status := e.Run(); status != execute.Done || e.Results()[0].Lo != tc.want {
			t.Fatal(tc, status, e.Err(), e.Results())
		}
	}
}

func TestGuardedStoreInliningOrderingUsesMemoryAndTailCall(t *testing.T) {
	if !native.Available || !native.GuardPagesSupported() {
		t.Skip("guarded native platform unavailable")
	}
	// fn 0 (caller has NO memory ops of its own): calls fn 1 (guarded store+load), then calls fn 2 (return_call fn 1).
	// fn 1(addr, val): stores val at [addr], loads [addr], stores val+1 at [addr+4], returns loaded val.
	// fn 2(addr, val): return_call fn 1(addr, val).
	sig2 := module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}}
	d := &module.Module{
		Types:    []module.FuncType{sig2},
		Memories: []module.Limits{{Min: 1, Max: 1, HasMax: true}},
		Functions: []module.Function{
			{
				Type: 0,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x10, A: 1},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 8}, {Op: 0x6a},
					{Op: 0x20, A: 1}, {Op: 0x41, Bits: 10}, {Op: 0x6a},
					{Op: 0x10, A: 2},
					{Op: 0x6a}, {Op: 0xb},
				},
			},
			{
				Type: 0,
				Body: module.Expr{
					// [addr] = val
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x36, A: 2, B: 0},
					// load [addr] (must observe val just stored!)
					{Op: 0x20, A: 0}, {Op: 0x28, A: 2, B: 0},
					// [addr+4] = val + 1 (if addr == 65532, traps AFTER first store committed!)
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x36, A: 2, B: 4},
					{Op: 0xb},
				},
			},
			{
				Type: 0,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x12, A: 1}, {Op: 0xb},
				},
			},
		},
	}
	m := callSlots(t, d, wasm.Core3Features)
	s := state.NewNative(state.DefaultLimits())
	t.Cleanup(s.Close)
	in, err := s.Allocate(m, nil)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := callExecution(t, s, m, in, false, execute.Limits{MaxFrames: 64, MaxSlots: 1024})
	gotWord := func(off uint64) uint32 {
		var buf [4]byte
		if !in.Memories[0].Read(off, buf[:]) {
			t.Fatalf("read memory at %d failed", off)
		}
		return uint32(buf[0]) | uint32(buf[1])<<8 | uint32(buf[2])<<16 | uint32(buf[3])<<24
	}
	// Normal call: writes [0]=42, [4]=43, [8]=52, [12]=53, returns 42+52=94.
	if err := e.Start(in.Functions[0], []value.Value{{Lo: 0}, {Lo: 42}}); err != nil {
		t.Fatal(err)
	}
	if st := e.Run(); st != execute.Done || e.Results()[0].Lo != 94 {
		t.Fatalf("guarded store inline failed: status=%v err=%v res=%v", st, e.Err(), e.Results())
	}
	if gotWord(0) != 42 || gotWord(4) != 43 || gotWord(8) != 52 || gotWord(12) != 53 {
		t.Fatalf("unexpected memory after inlined stores: %d %d %d %d", gotWord(0), gotWord(4), gotWord(8), gotWord(12))
	}
	// Trap ordering test: addr=65532 -> [65532]=99 succeeds, then [65536] traps OOB.
	if err := e.Start(in.Functions[0], []value.Value{{Lo: 65532}, {Lo: 99}}); err != nil {
		t.Fatal(err)
	}
	var trap *wasm.Trap
	if st := e.Run(); st != execute.Failed || !errors.As(e.Err(), &trap) || trap.Code != wasm.TrapMemoryBounds {
		t.Fatalf("expected OOB trap, got status=%v err=%v", st, e.Err())
	}
	if gotWord(65532) != 99 {
		t.Fatalf("first store was not committed before second store trapped: got %d want 99", gotWord(65532))
	}
	// Root-frame return_call fallback test (callTop == 0 on fn 2).
	if err := e.Start(in.Functions[2], []value.Value{{Lo: 16}, {Lo: 77}}); err != nil {
		t.Fatal(err)
	}
	if st := e.Run(); st != execute.Done || e.Results()[0].Lo != 77 || gotWord(16) != 77 || gotWord(20) != 78 {
		t.Fatalf("root return_call fallback failed: status=%v err=%v res=%v mem=(%d,%d)", st, e.Err(), e.Results(), gotWord(16), gotWord(20))
	}
}
