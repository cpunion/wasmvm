package nativeexec

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/lower"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestIntegerModuleIncludesEveryBodyAndColdOperation(t *testing.T) {
	proves := func(m *slots.Module) bool {
		t.Helper()
		ok, err := integerModule(context.Background(), m)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	pure := &slots.Function{Slots: []wasm.ValueType{wasm.I32, wasm.V128}, Code: []slots.Instruction{
		{Op: 0x41}, {Op: 0xad}, {Op: 0xfc000a}, {Op: 0xfe001e},
		{Op: 0xfd0000}, {Op: 0xfd0001}, {Op: 0xfd0008}, {Op: 0xfd000b},
		{Op: 0xfd000c}, {Op: 0xfd000d}, {Op: 0xfd000e}, {Op: 0xfd0011},
		{Op: 0xfd001b}, {Op: 0xfd0051}, {Op: 0xfd0056}, {Op: 0xfd005a},
		{Op: 0xfd005c}, {Op: 0xfd008e}, {Op: 0xfd00ae}, {Op: 0xfd00ba},
		{Op: 0xfb0000}, {Op: 0xfb0002}, {Op: 0xfb0005}, {Op: 0xfb001c},
		{Op: slots.ControlBase + uint32(ir.Return)},
	}}
	if !proves(&slots.Module{Functions: []*slots.Function{pure}}) {
		t.Fatal("integer, non-saturating integer SIMD, bulk and atomic operations need no FP transition")
	}
	if proves(nil) || proves(&slots.Module{Functions: []*slots.Function{nil}}) {
		t.Fatal("missing proof admitted")
	}
	// An otherwise unused body still belongs to the linked image. Floating-point
	// types in signatures or storage reject even if the body is empty, whereas
	// V128 storage with strictly non-FP, non-saturating integer SIMD qualifies.
	for _, typ := range []wasm.ValueType{wasm.F32, wasm.F64} {
		for place := 0; place < 3; place++ {
			other := &slots.Function{}
			switch place {
			case 0:
				other.Slots = []wasm.ValueType{typ}
			case 1:
				other.Signature.Params = []wasm.ValueType{typ}
			case 2:
				other.Signature.Results = []wasm.ValueType{typ}
			}
			if proves(&slots.Module{Functions: []*slots.Function{pure, other}}) {
				t.Fatal("mixed image admitted", typ, place)
			}
		}
	}
	for place := 0; place < 3; place++ {
		other := &slots.Function{}
		switch place {
		case 0:
			other.Slots = []wasm.ValueType{wasm.V128}
		case 1:
			other.Signature.Params = []wasm.ValueType{wasm.V128}
		case 2:
			other.Signature.Results = []wasm.ValueType{wasm.V128}
		}
		if !proves(&slots.Module{Functions: []*slots.Function{pure, other}}) {
			t.Fatal("pure V128 integer image rejected", place)
		}
	}
	// Reject scalar FP, FP SIMD (splat/lane/cmp/arith/trunc/convert), saturating
	// integer SIMD (narrow/add_sat/sub_sat/q15mulr_sat which set ARM64 FPSR.QC),
	// relaxed SIMD, and unknown/new opcodes.
	for _, op := range []uint32{
		0x43, 0x44, 0x2a, 0x39, 0x5b, 0x8b, 0xa8, 0xbb,
		0xfd0013, 0xfd0014, // f32x4/f64x2.splat
		0xfd001f, 0xfd0022, // f32x4/f64x2 extract/replace lane
		0xfd0041, 0xfd004c, // f32x4/f64x2 comparisons
		0xfd0065, 0xfd0066, // i8x16.narrow_i16x8_s/u (SQXTN/SQXTUN)
		0xfd006f, 0xfd0070, // i8x16.add_sat_s/u (SQADD/UQADD)
		0xfd0072, 0xfd0073, // i8x16.sub_sat_s/u (SQSUB/UQSUB)
		0xfd0082,           // i16x8.q15mulr_sat_s (SQRDMULH)
		0xfd0085, 0xfd0086, // i16x8.narrow_i32x4_s/u (SQXTN/SQXTUN)
		0xfd008f, 0xfd0090, // i16x8.add_sat_s/u (SQADD/UQADD)
		0xfd0092, 0xfd0093, // i16x8.sub_sat_s/u (SQSUB/UQSUB)
		0xfd00e0, 0xfd00e4, 0xfd00f0, 0xfd00f8, 0xfd00ff, // f32x4/f64x2/trunc_sat/convert
		0xfd0100, 0xfd0105, 0xfd0111, // relaxed SIMD
		0xfc0000, 0xfb001f, 0xe0, 0x19, 0xfe0004, 0xfe004f, ^uint32(0),
	} {
		cold := &slots.Function{Code: []slots.Instruction{{Op: slots.ControlBase + uint32(ir.Return)}, {Op: op}}}
		if proves(&slots.Module{Functions: []*slots.Function{pure, cold}}) {
			t.Fatalf("FP, saturating SIMD or unknown cold operation %x admitted", op)
		}
	}
	// Verify real integer SIMD benchmark fixtures qualify for integer entry.
	for _, fixture := range []string{
		"../../../benchmarks/native/runtime-fixtures/simd-memory-widen.wasm",
		"../../../benchmarks/native/runtime-fixtures/simd-memory-lanes.wasm",
		"../../../benchmarks/native/runtime-fixtures/simd-i32x4.wasm",
	} {
		raw, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(fixture, err)
		}
		d, err := decode.Decode(raw, decode.DefaultLimits())
		if err != nil {
			t.Fatal(fixture, err)
		}
		v, err := validate.Check(d, validate.DefaultLimits())
		if err != nil {
			t.Fatal(fixture, err)
		}
		lowered, err := lower.Compile(v, lower.DefaultLimits())
		if err != nil {
			t.Fatal(fixture, err)
		}
		sm, err := slots.Compile(lowered, slots.DefaultLimits())
		if err != nil {
			t.Fatal(fixture, err)
		}
		if !proves(sm) {
			t.Fatal("integer SIMD fixture rejected", fixture)
		}
	}
}

type proofCancellation struct {
	context.Context
	cancel           context.CancelFunc
	polls, remaining int
}

func (c *proofCancellation) Err() error {
	c.polls++
	if c.polls == c.remaining {
		c.cancel()
	}
	return c.Context.Err()
}

func TestIntegerProofCancellationDuringEachScan(t *testing.T) {
	for _, kind := range []string{"functions", "slots", "instructions"} {
		m := &slots.Module{}
		for i := 0; i < 1024; i++ {
			switch kind {
			case "functions":
				m.Functions = append(m.Functions, &slots.Function{})
			case "slots":
				if i == 0 {
					m.Functions = []*slots.Function{{}}
				}
				m.Functions[0].Slots = append(m.Functions[0].Slots, wasm.I32)
			case "instructions":
				if i == 0 {
					m.Functions = []*slots.Function{{}}
				}
				m.Functions[0].Code = append(m.Functions[0].Code, slots.Instruction{Op: 1})
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		probe := &proofCancellation{Context: ctx, cancel: cancel, remaining: 5}
		_, err := integerModule(probe, m)
		cancel()
		if !errors.Is(err, context.Canceled) || probe.polls != 5 {
			t.Fatal(kind, "proof ignored cancellation", probe.polls, err)
		}
	}
}

func TestIntegerFunctionsPerFunctionReachability(t *testing.T) {
	// fn 0: pure integer leaf
	// fn 1: pure integer calling fn 0 (stays integerOnly)
	// fn 2: FP function
	// fn 3: integer calling fn 2 (tainted via direct call)
	// fn 4: integer calling fn 3 (transitively tainted)
	// fn 5: integer with call_indirect (conservatively tainted in mixed module)
	m := &slots.Module{Functions: []*slots.Function{
		{Slots: []wasm.ValueType{wasm.I32}, Code: []slots.Instruction{{Op: 0x41}, {Op: slots.ControlBase + uint32(ir.Return)}}},
		{Slots: []wasm.ValueType{wasm.I32}, Sources: []ir.Source{{Wasm: module.Instr{Op: 0x10, A: 1}}}, Code: []slots.Instruction{{Op: 0x10, Source: 0}}},
		{Slots: []wasm.ValueType{wasm.F64}, Code: []slots.Instruction{{Op: 0x44}}},
		{Slots: []wasm.ValueType{wasm.I32}, Sources: []ir.Source{{Wasm: module.Instr{Op: 0x10, A: 3}}}, Code: []slots.Instruction{{Op: 0x10, Source: 0}}},
		{Slots: []wasm.ValueType{wasm.I32}, Sources: []ir.Source{{Wasm: module.Instr{Op: 0x12, A: 4}}}, Code: []slots.Instruction{{Op: 0x12, Source: 0}}},
		{Slots: []wasm.ValueType{wasm.I32}, Sources: []ir.Source{{Wasm: module.Instr{Op: 0x11, A: 0}}}, Code: []slots.Instruction{{Op: 0x11, Source: 0}}},
	}}
	// With 1 imported function (first = 1): module funcs are indices 1..6.
	allInt, perFunc, err := integerFunctions(context.Background(), m, 1, true)
	if err != nil || allInt {
		t.Fatalf("expected mixed module, got allInt=%v err=%v", allInt, err)
	}
	want := []bool{true, true, false, false, false, false}
	for i, w := range want {
		if perFunc[i] != w {
			t.Fatalf("fn %d: got %v want %v (all=%v)", i, perFunc[i], w, perFunc)
		}
	}
	// When unlinked, direct calls exit to Go, so fn 3/4/5 only check their own bodies.
	allInt, perFunc, err = integerFunctions(context.Background(), m, 1, false)
	if err != nil || allInt {
		t.Fatalf("expected mixed unlinked module, got allInt=%v err=%v", allInt, err)
	}
	wantUnlinked := []bool{true, true, false, true, true, true}
	for i, w := range wantUnlinked {
		if perFunc[i] != w {
			t.Fatalf("unlinked fn %d: got %v want %v", i, perFunc[i], w)
		}
	}
}
