package lower

import (
	"testing"

	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func compileSingleFunc(t *testing.T, sig module.FuncType, locals []module.Local, body []module.Instr, hasMem bool) *Module {
	t.Helper()
	var localCount uint32
	for _, g := range locals {
		localCount += g.Count
	}
	d := &module.Module{
		Types:     []module.FuncType{sig},
		Functions: []module.Function{{Type: 0, Locals: locals, LocalCount: localCount, Body: body}},
	}
	if hasMem {
		d.Memories = []module.Limits{{Min: 1}}
	}
	v, err := validate.CheckWithFeatures(d, validate.DefaultLimits(), wasm.SupportedFeatures)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Compile(v, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestScheduleHighLatencyHoistsIndependentSqrt(t *testing.T) {
	sig := module.FuncType{Params: []wasm.ValueType{wasm.F32}, Results: []wasm.ValueType{wasm.F32}}
	locals := []module.Local{{Count: 1, Type: wasm.F32}}
	body := []module.Instr{
		// Independent ceil + floor -> local.set 1
		{Op: 0x20, A: 0}, {Op: 0x8d}, // local.get 0; f32.ceil
		{Op: 0x20, A: 0}, {Op: 0x8e}, // local.get 0; f32.floor
		{Op: 0x92}, {Op: 0x21, A: 1}, // f32.add; local.set 1
		// Independent sqrt chain reading only local 0
		{Op: 0x20, A: 0}, {Op: 0x20, A: 0}, {Op: 0x94}, // x * x
		{Op: 0x43, Bits: 0x3f000000}, {Op: 0x92}, // + 0.5
		{Op: 0x91},                   // f32.sqrt
		{Op: 0x20, A: 1}, {Op: 0x95}, // / y
		{Op: 0xb},
	}
	m := compileSingleFunc(t, sig, locals, body, false)
	ops := m.Functions[0].Blocks[0].Ops
	sqrtPos, ceilPos := -1, -1
	for i, op := range ops {
		switch m.Functions[0].Sources[op.Source].Wasm.Op {
		case 0x91:
			sqrtPos = i
		case 0x8d:
			ceilPos = i
		}
	}
	if sqrtPos < 0 || ceilPos < 0 || sqrtPos > ceilPos {
		t.Fatalf("expected f32.sqrt hoisted before f32.ceil: sqrtPos=%d ceilPos=%d", sqrtPos, ceilPos)
	}
}

func TestScheduleHighLatencyRespectsHazardsAndCaps(t *testing.T) {
	sig := module.FuncType{Params: []wasm.ValueType{wasm.F32}, Results: []wasm.ValueType{wasm.F32}}
	t.Run("clobbered-local", func(t *testing.T) {
		body := []module.Instr{
			{Op: 0x20, A: 0}, {Op: 0x8d}, {Op: 0x21, A: 0}, // local 0 overwritten
			{Op: 0x20, A: 0}, {Op: 0x91}, // f32.sqrt(new local 0) must stay after set
			{Op: 0xb},
		}
		m := compileSingleFunc(t, sig, nil, body, false)
		ops := m.Functions[0].Blocks[0].Ops
		setPos, sqrtPos := -1, -1
		for i, op := range ops {
			switch m.Functions[0].Sources[op.Source].Wasm.Op {
			case 0x21:
				setPos = i
			case 0x91:
				sqrtPos = i
			}
		}
		if setPos < 0 || sqrtPos <= setPos {
			t.Fatalf("sqrt crossed clobbering local.set: set=%d sqrt=%d", setPos, sqrtPos)
		}
	})

	t.Run("memory-barrier-and-tee", func(t *testing.T) {
		locals := []module.Local{{Count: 1, Type: wasm.F32}}
		body := []module.Instr{
			{Op: 0x41, Bits: 0}, {Op: 0x2a}, // f32.load (MayTrap/ReadMemory barrier)
			{Op: 0x22, A: 1},             // local.tee 1 (WriteLocal producer)
			{Op: 0x20, A: 0}, {Op: 0x8d}, // independent ceil
			{Op: 0x20, A: 1}, {Op: 0x91}, // sqrt depends on local 1
			{Op: 0x92}, {Op: 0x92}, // consume all values
			{Op: 0xb},
		}
		m := compileSingleFunc(t, sig, locals, body, true)
		ops := m.Functions[0].Blocks[0].Ops
		loadPos, teePos, sqrtPos := -1, -1, -1
		for i, op := range ops {
			switch m.Functions[0].Sources[op.Source].Wasm.Op {
			case 0x2a:
				loadPos = i
			case 0x22:
				teePos = i
			case 0x91:
				sqrtPos = i
			}
		}
		if loadPos < 0 || teePos < 0 || sqrtPos <= loadPos || sqrtPos <= teePos {
			t.Fatalf("sqrt crossed memory/tee barrier: load=%d tee=%d sqrt=%d", loadPos, teePos, sqrtPos)
		}
	})

	t.Run("exceeds-member-cap", func(t *testing.T) {
		body := []module.Instr{
			{Op: 0x20, A: 0}, {Op: 0x8d}, // independent ceil
			// 9-op chain feeding sqrt (> maxScheduleHoistOps=8)
			{Op: 0x20, A: 0}, {Op: 0x8b}, {Op: 0x8c}, {Op: 0x8d}, {Op: 0x8e}, {Op: 0x8f}, {Op: 0x90}, {Op: 0x8b}, {Op: 0x91},
			{Op: 0x92},
			{Op: 0xb},
		}
		m := compileSingleFunc(t, sig, nil, body, false)
		ops := m.Functions[0].Blocks[0].Ops
		firstCeil, sqrtPos := -1, -1
		for i, op := range ops {
			switch m.Functions[0].Sources[op.Source].Wasm.Op {
			case 0x8d:
				if firstCeil < 0 {
					firstCeil = i
				}
			case 0x91:
				sqrtPos = i
			}
		}
		if firstCeil < 0 || sqrtPos <= firstCeil {
			t.Fatalf("oversized chain should not hoist: firstCeil=%d sqrt=%d", firstCeil, sqrtPos)
		}
	})
}
