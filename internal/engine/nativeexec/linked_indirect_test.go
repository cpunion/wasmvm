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
	m := callSlots(t, d)
	config := codegen.Config{SharedDispatch: true, FunctionCount: count, TableCount: 1,
		LinkedCallees: map[uint32]*slots.Function{}, LinkedSignatures: make([]uint32, count), LinkedTypeLabels: m.IR.Validated.TypeLabels()}
	for i, f := range m.Functions {
		config.LinkedCallees[uint32(i)] = f
		config.LinkedSignatures[i] = config.LinkedTypeLabels[0]
	}
	var size uint64 = 2 * count * uint64(codegen.DispatchRowBytes(runtime.GOARCH))
	for _, unmetered := range []bool{false, true} {
		config.Unmetered, config.NativeAllocations, config.NativeFrameRegisters = unmetered, unmetered, unmetered
		config.NativeCallLimits = unmetered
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
			size += uint64(len(body.Entry.Code)) * count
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
			size += uint64(len(body.Entry.Code))
		}
	}
	limits := codegen.DefaultLimits()
	limits.MaxCodeBytes = size
	c, err := Compile(context.Background(), m, limits)
	if err != nil {
		t.Fatal("shared rows did not fit exact image budget", size, err)
	}
	c.Close()
	if !c.linked {
		t.Fatal("indirect metadata is not linear", c.linked, size)
	}
	limits.MaxCodeBytes--
	if c, err := compileModule(context.Background(), m, limits, true); !errors.Is(err, wasm.ErrLimit) {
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
	m := callSlots(t, d)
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
	m := callSlots(t, d)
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
