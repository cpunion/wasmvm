package codegen

import (
	"encoding/binary"
	"math"
	"runtime"
	"testing"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/numeric"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestU32DivMagicExhaustiveAndBoundaries(t *testing.T) {
	divisors := []uint32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 15, 17, 19, 20, 24, 25, 100, 1000, 65535, 0x7fffffff, 0x80000000, 0x80000001, 0xfffffffe, 0xffffffff}
	for d := uint32(3); d <= 256; d++ {
		divisors = append(divisors, d)
	}
	mustSucceed := map[uint32]bool{3: true, 5: true, 6: true, 9: true, 10: true, 11: true, 12: true, 15: true, 20: true, 25: true, 100: true}
	for _, d := range divisors {
		m, sh, ok := u32DivMagic(d)
		if mustSucceed[d] && !ok {
			t.Fatalf("expected u32DivMagic(%d) to succeed", d)
		}
		if !ok {
			continue
		}
		if d < 3 || d&(d-1) == 0 {
			t.Fatalf("u32DivMagic(%d) unexpectedly succeeded", d)
		}
		xa := uint32(((uint64(1)<<32)/uint64(d))*uint64(d) - 1)
		xs := []uint32{0, 1, 2, d - 1, d, d + 1, 2*d - 1, 2 * d, 0x7fffffff, 0x80000000, xa - 1, xa, xa + 1, 0xfffffffe, 0xffffffff}
		state := uint32(0x12345678 ^ d)
		for i := 0; i < 4096; i++ {
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			xs = append(xs, state)
		}
		for _, x := range xs {
			got := uint32((uint64(x) * uint64(m)) >> (32 + sh))
			want := x / d
			if got != want {
				t.Fatalf("u32DivMagic(%d) failed at x=%#x: got=%#x want=%#x (m=%#x sh=%d)", d, x, got, want, m, sh)
			}
		}
	}
}

func makeConstDivRemFunc(op uint32, divisor uint64, alias bool) *slots.Function {
	wide := integerWide(op)
	typ := wasm.I32
	constOp := uint32(0x41)
	if wide {
		typ = wasm.I64
		constOp = 0x42
	}
	dst := slots.Slot(2)
	if alias {
		dst = 0
	}
	f := &slots.Function{
		LocalCount: 1,
		Slots:      []wasm.ValueType{typ, typ, typ},
		Signature:  module.FuncType{Params: []wasm.ValueType{typ}, Results: []wasm.ValueType{typ}},
	}
	emit := func(op uint32, dst, a, b slots.Slot, bits uint64) {
		src := uint32(len(f.Sources))
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: op, Bits: bits, Offset: uint64(src) + 10}})
		f.Code = append(f.Code, slots.Instruction{Op: op, Source: src, Dst: dst, A: a, B: b, C: slots.NoSlot})
	}
	emit(constOp, 1, slots.NoSlot, slots.NoSlot, divisor)
	emit(op, dst, 0, 1, 0)
	emit(slots.ControlBase+uint32(ir.Return), slots.NoSlot, slots.NoSlot, slots.NoSlot, 0)
	f.Code[len(f.Code)-1].Count = 1
	f.Args = []slots.Slot{dst}
	return f
}

func TestConstantDivRemStrengthReduction(t *testing.T) {
	ops := []uint32{0x6d, 0x6e, 0x6f, 0x70, 0x7f, 0x80, 0x81, 0x82}
	divisors32 := []uint64{0, 1, 0xffffffff, 2, 4, 8, 16, 128, 256, 3, 5, 7, 10, 20, 100, 0xfffffffe, 0xfffffffd, 1 << 30, 1 << 31}
	divisors64 := []uint64{0, 1, ^uint64(0), 2, 4, 8, 256, 3, 5, 7, 10, 20, 1 << 31, 1 << 32, 1 << 40, 1 << 62, 1 << 63}
	lhs32 := []uint64{0, 1, 2, 3, 4, 5, 7, 19, 20, 21, 99, 100, 101, 0x7fffffff, 0x80000000, 0x80000001, 0xfffffffe, 0xffffffff}
	lhs64 := []uint64{0, 1, 2, 3, 7, 19, 20, 100, 0x7fffffff, 0x80000000, 0xffffffff, 1 << 32, (1 << 63) - 1, 1 << 63, (1 << 63) + 1, ^uint64(1), ^uint64(0)}

	for _, op := range ops {
		wide := integerWide(op)
		divs, lhss := divisors32, lhs32
		if wide {
			divs, lhss = divisors64, lhs64
		}
		for _, d := range divs {
			for _, alias := range []bool{false, true} {
				f := makeConstDivRemFunc(op, d, alias)
				for _, arch := range []string{"amd64", "arm64"} {
					if _, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), Config{Unmetered: true}); err != nil {
						t.Fatalf("compile arch=%s op=%#x d=%#x alias=%v: %v", arch, op, d, alias, err)
					}
				}
				if !native.Available {
					continue
				}
				_, lease, ctx := configuredContext(t, f, Config{Unmetered: true})
				for _, x := range lhss {
					wantVal, wantTrap := numeric.Eval(op, x, d)
					writeSlot(t, ctx, 16, 0, value.Value{Lo: x})
					writeSlot(t, ctx, 16, 1, value.Value{Lo: 0xdeadbeef})
					writeSlot(t, ctx, 16, 2, value.Value{Lo: 0xcafebabe})
					state := native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
					exit, err := ctx.RunState(lease, 0, &state)
					if err != nil {
						t.Fatalf("run op=%#x x=%#x d=%#x alias=%v: %v", op, x, d, alias, err)
					}
					if wantTrap != 0 {
						if exit != nativeabi.Trap || wasm.TrapCode(state.Payload[0]) != wantTrap {
							t.Fatalf("trap mismatch op=%#x x=%#x d=%#x: got exit=%v trap=%v want=%v", op, x, d, exit, wasm.TrapCode(state.Payload[0]), wantTrap)
						}
						continue
					}
					if exit != nativeabi.Return {
						t.Fatalf("unexpected exit op=%#x x=%#x d=%#x: %v", op, x, d, exit)
					}
					dst := slots.Slot(2)
					if alias {
						dst = 0
					}
					got := readSlot(t, ctx, 16, dst)
					if got.Lo != wantVal {
						t.Fatalf("value mismatch op=%#x x=%#x d=%#x alias=%v: got=%#x want=%#x", op, x, d, alias, got.Lo, wantVal)
					}
				}
			}
		}
	}
}

func TestCombineCompareSelect(t *testing.T) {
	cmpOps := []uint32{
		0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
		0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
	}
	for _, cmpOp := range cmpOps {
		wide := integerWide(cmpOp)
		unary := cmpOp == 0x45 || cmpOp == 0x50
		cmpTyp := wasm.I32
		constOp := uint32(0x41)
		if wide {
			cmpTyp = wasm.I64
			constOp = 0x42
		}
		for _, withConst := range []bool{false, true} {
			if withConst && unary {
				continue
			}
			for _, withSet := range []bool{false, true} {
				// Slots: 0=x, 1=y, 2=a, 3=b, 4=litTemp, 5=cmpTemp, 6=selTemp, 7=outLocal
				f := &slots.Function{
					LocalCount: 8,
					Slots:      []wasm.ValueType{cmpTyp, cmpTyp, wasm.I64, wasm.I64, cmpTyp, wasm.I32, wasm.I64, wasm.I64},
					Signature:  module.FuncType{Params: []wasm.ValueType{cmpTyp, cmpTyp, wasm.I64, wasm.I64}, Results: []wasm.ValueType{wasm.I64}},
				}
				// Make 4,5,6 non-local temps so isDeadTemp can verify single-use!
				f.LocalCount = 4
				emit := func(op uint32, dst, a, b, c slots.Slot, bits, local uint64) {
					src := uint32(len(f.Sources))
					f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: op, Bits: bits, A: uint32(local), Offset: uint64(src) + 1}})
					f.Code = append(f.Code, slots.Instruction{Op: op, Source: src, Dst: dst, A: a, B: b, C: c})
				}
				constVal := uint64(42)
				if withConst {
					emit(constOp, 4, slots.NoSlot, slots.NoSlot, slots.NoSlot, constVal, 0)
					emit(cmpOp, 5, 0, 4, slots.NoSlot, 0, 0)
				} else if unary {
					emit(cmpOp, 5, 0, slots.NoSlot, slots.NoSlot, 0, 0)
				} else {
					emit(cmpOp, 5, 0, 1, slots.NoSlot, 0, 0)
				}
				emit(0x1b, 6, 2, 3, 5, 0, 0)
				retSlot := slots.Slot(6)
				if withSet {
					emit(0x21, slots.NoSlot, 6, slots.NoSlot, slots.NoSlot, 0, 2) // local.set 2
					retSlot = 2
				}
				// Overwrite temps 4 and 5 so even without frameRegisters they are dead.
				emit(constOp, 4, slots.NoSlot, slots.NoSlot, slots.NoSlot, 0, 0)
				emit(0x41, 5, slots.NoSlot, slots.NoSlot, slots.NoSlot, 0, 0)
				emit(slots.ControlBase+uint32(ir.Return), slots.NoSlot, slots.NoSlot, slots.NoSlot, slots.NoSlot, 0, 0)
				f.Code[len(f.Code)-1].Count = 1
				f.Args = []slots.Slot{retSlot}

				for _, arch := range []string{"amd64", "arm64"} {
					cf, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), Config{Unmetered: true})
					if err != nil {
						t.Fatalf("compile arch=%s cmp=%#x const=%v set=%v: %v", arch, cmpOp, withConst, withSet, err)
					}
					if cf.FusedIntegers == 0 {
						t.Fatalf("expected combineCompareSelect fusion arch=%s cmp=%#x const=%v set=%v", arch, cmpOp, withConst, withSet)
					}
				}
				if !native.Available {
					continue
				}
				_, lease, ctx := configuredContext(t, f, Config{Unmetered: true})
				vals := []uint64{0, 1, 41, 42, 43, 0x7fffffff, 0x80000000, 0xffffffff}
				if wide {
					vals = append(vals, (1<<63)-1, 1<<63, ^uint64(0))
				}
				for _, x := range vals {
					rhsList := vals
					if withConst {
						rhsList = []uint64{constVal}
					} else if unary {
						rhsList = []uint64{0}
					}
					for _, y := range rhsList {
						aVal, bVal := uint64(0x1111222233334444), uint64(0x5555666677778888)
						writeSlot(t, ctx, 16, 0, value.Value{Lo: x})
						writeSlot(t, ctx, 16, 1, value.Value{Lo: y})
						writeSlot(t, ctx, 16, 2, value.Value{Lo: aVal})
						writeSlot(t, ctx, 16, 3, value.Value{Lo: bVal})
						state := native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
						exit, err := ctx.RunState(lease, 0, &state)
						if err != nil || exit != nativeabi.Return {
							t.Fatalf("run cmp=%#x x=%#x y=%#x: exit=%v err=%v", cmpOp, x, y, exit, err)
						}
						condVal, _ := numeric.Eval(cmpOp, x, y)
						want := bVal
						if condVal != 0 {
							want = aVal
						}
						got := readSlot(t, ctx, 16, retSlot)
						if got.Lo != want {
							t.Fatalf("mismatch cmp=%#x const=%v set=%v x=%#x y=%#x: got=%#x want=%#x", cmpOp, withConst, withSet, x, y, got.Lo, want)
						}
					}
				}
			}
		}
	}
}

func TestARM64BitfieldUBFX(t *testing.T) {
	cases := []struct {
		name  string
		shift uint32
		k     uint64
		mask  uint64
		fused bool
	}{
		{"i32-shr_u-4-0xf", 0x76, 4, 0xf, true},
		{"i32-shr_u-16-0xff", 0x76, 16, 0xff, true},
		{"i32-shr_u-clamp-36-0xf", 0x76, 36, 0xf, true},
		{"i32-shr_s-4-0xf-ok", 0x75, 4, 0xf, true},
		{"i32-shr_s-28-0xff-sign-reject", 0x75, 28, 0xff, false},
		{"i64-shr_u-12-0x3ff", 0x88, 12, 0x3ff, true},
		{"i64-shr_s-60-0x1f-sign-reject", 0x87, 60, 0x1f, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wide := integerWide(tc.shift)
			typ, constOp, andOp := wasm.I32, uint32(0x41), uint32(0x71)
			if wide {
				typ, constOp, andOp = wasm.I64, 0x42, 0x83
			}
			f := &slots.Function{
				LocalCount: 1,
				Slots:      []wasm.ValueType{typ, typ, typ, typ, typ},
				Signature:  module.FuncType{Params: []wasm.ValueType{typ}, Results: []wasm.ValueType{typ}},
			}
			emit := func(op uint32, dst, a, b slots.Slot, bits uint64) {
				src := uint32(len(f.Sources))
				f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: op, Bits: bits, Offset: uint64(src) + 1}})
				f.Code = append(f.Code, slots.Instruction{Op: op, Source: src, Dst: dst, A: a, B: b, C: slots.NoSlot})
			}
			emit(constOp, 1, slots.NoSlot, slots.NoSlot, tc.k)
			emit(tc.shift, 2, 0, 1, 0)
			emit(constOp, 3, slots.NoSlot, slots.NoSlot, tc.mask)
			emit(andOp, 4, 2, 3, 0)
			emit(constOp, 1, slots.NoSlot, slots.NoSlot, 0)
			emit(constOp, 2, slots.NoSlot, slots.NoSlot, 0)
			emit(constOp, 3, slots.NoSlot, slots.NoSlot, 0)
			emit(slots.ControlBase+uint32(ir.Return), slots.NoSlot, slots.NoSlot, slots.NoSlot, 0)
			f.Code[len(f.Code)-1].Count = 1
			f.Args = []slots.Slot{4}

			cf, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), Config{Unmetered: true})
			if err != nil {
				t.Fatal(err)
			}
			if tc.fused {
				hasUBFX := false
				body := cf.Entry.Code[cf.Entry.BodyOffset:]
				for off := 0; off+4 <= len(body); off += 4 {
					w := binary.LittleEndian.Uint32(body[off:])
					// UBFM: 32-bit 0x53000000 or 64-bit 0xd3400000
					if w&0xffc00000 == 0x53000000 || w&0xffc00000 == 0xd3400000 {
						imms := (w >> 10) & 0x3f
						immr := (w >> 16) & 0x3f
						if imms >= immr && imms < 31 || wide && imms >= immr && imms < 63 {
							hasUBFX = true
							break
						}
					}
				}
				if !hasUBFX {
					t.Fatalf("expected UBFX instruction in arm64 code for %s", tc.name)
				}
			}
			if !native.Available {
				return
			}
			_, lease, ctx := configuredContext(t, f, Config{Unmetered: true})
			for _, x := range []uint64{0, 1, 0x12345678, 0x80000000, 0xfedcba98, 0xffffffff, 0xfedcba9876543210} {
				s1, _ := numeric.Eval(tc.shift, x, tc.k)
				want, _ := numeric.Eval(andOp, s1, tc.mask)
				writeSlot(t, ctx, 16, 0, value.Value{Lo: x})
				state := native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
				exit, err := ctx.RunState(lease, 0, &state)
				if err != nil || exit != nativeabi.Return {
					t.Fatalf("run %s x=%#x: exit=%v err=%v", tc.name, x, exit, err)
				}
				got := readSlot(t, ctx, 16, 4)
				if got.Lo != want {
					t.Fatalf("mismatch %s x=%#x: got=%#x want=%#x", tc.name, x, got.Lo, want)
				}
			}
		})
	}
}

func TestAcyclicBackwardJumpPollElisionAndCyclePoll(t *testing.T) {
	// Function layout:
	// pc 0: if (slot0) -> pc 2 else pc 1
	// pc 1: return slot0
	// pc 2: jump -> pc 1 (acyclic backward exit! should NOT need poll)
	fAcyclic := &slots.Function{
		LocalCount: 1,
		Slots:      []wasm.ValueType{wasm.I32},
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Sources:    make([]ir.Source, 3),
		Edges: []slots.Edge{
			{PC: 2},
			{PC: 1},
			{PC: 1},
		},
		Args: []slots.Slot{0},
		Code: []slots.Instruction{
			{Op: slots.ControlBase + uint32(ir.If), Source: 0, A: 0, Extra: 0, Count: 2, Dst: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 1, Extra: 0, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Jump), Source: 2, Extra: 2, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		},
	}
	e := functionEmitter{f: fAcyclic}
	if e.needsControlPoll(2) {
		t.Fatal("expected acyclic backward exit jump at pc=2 to skip poll")
	}

	// Cycle layout:
	// pc 0: nop
	// pc 1: if (slot0) -> pc 3 else pc 2
	// pc 2: return slot0
	// pc 3: jump -> pc 1 (real cycle! MUST poll)
	fCycle := &slots.Function{
		LocalCount: 1,
		Slots:      []wasm.ValueType{wasm.I32},
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Sources:    make([]ir.Source, 4),
		Edges: []slots.Edge{
			{PC: 3},
			{PC: 2},
			{PC: 1},
		},
		Args: []slots.Slot{0},
		Code: []slots.Instruction{
			{Op: 1, Source: 0, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.If), Source: 1, A: 0, Extra: 0, Count: 2, Dst: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 2, Extra: 0, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Jump), Source: 3, Extra: 2, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		},
	}
	eCycle := functionEmitter{f: fCycle}
	if !eCycle.needsControlPoll(3) {
		t.Fatal("expected cyclic backedge jump at pc=3 to require poll")
	}
}

func TestBranchTableDirectTargetsAndBranchlessClamp(t *testing.T) {
	// pc 0: br_table slot0 -> [pc 1 (direct), pc 3 (move), pc 5 (direct/default)]
	// pc 1: slot1 = 10; pc 2: return slot1
	// pc 3: slot1 = slot1 + 100; pc 4: return slot1 (edge copies slot0 -> slot1)
	// pc 5: slot1 = 999; pc 6: return slot1
	f := &slots.Function{
		LocalCount: 2,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32},
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x0e, Offset: 1}},
			{Wasm: module.Instr{Op: 0x41, Bits: 10, Offset: 2}},
			{Wasm: module.Instr{Op: 0x0f, Offset: 3}},
			{Wasm: module.Instr{Op: 0x41, Bits: 100, Offset: 4}},
			{Wasm: module.Instr{Op: 0x6a, Offset: 5}},
			{Wasm: module.Instr{Op: 0x0f, Offset: 6}},
			{Wasm: module.Instr{Op: 0x41, Bits: 999, Offset: 7}},
			{Wasm: module.Instr{Op: 0x0f, Offset: 8}},
		},
		Moves: []slots.Move{{Dst: 1, Src: 0}},
		Edges: []slots.Edge{
			{PC: 1, Start: 0, Count: 0},
			{PC: 3, Start: 0, Count: 1},
			{PC: 6, Start: 0, Count: 0},
		},
		Args: []slots.Slot{1, 1, 1},
		Code: []slots.Instruction{
			{Op: slots.ControlBase + uint32(ir.Table), Source: 0, A: 0, Extra: 0, Count: 3, Dst: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x41, Source: 1, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 2, Extra: 0, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x41, Source: 3, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6a, Source: 4, Dst: 1, A: 1, B: 2, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 5, Extra: 1, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x41, Source: 6, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 7, Extra: 2, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		},
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if _, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), Config{Unmetered: true}); err != nil {
			t.Fatalf("compile br_table arch=%s: %v", arch, err)
		}
	}
	if !native.Available {
		return
	}
	_, lease, ctx := configuredContext(t, f, Config{Unmetered: true})
	tests := []struct{ in, want uint64 }{{0, 10}, {1, 101}, {2, 999}, {3, 999}, {0xffffffff, 999}}
	for _, tc := range tests {
		writeSlot(t, ctx, 16, 0, value.Value{Lo: tc.in})
		writeSlot(t, ctx, 16, 1, value.Value{Lo: 0})
		state := native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
		exit, err := ctx.RunState(lease, 0, &state)
		if err != nil || exit != nativeabi.Return {
			t.Fatalf("br_table in=%d: exit=%v err=%v", tc.in, exit, err)
		}
		if got := readSlot(t, ctx, 16, 1).Lo; got != tc.want {
			t.Fatalf("br_table in=%d: got=%d want=%d", tc.in, got, tc.want)
		}
	}
}

func TestPeepholeAcrossGuardTrapAndRepeatedSpilledReads(t *testing.T) {
	// Create 24 scalar slots so the lowest-priority slot (slot 23) is guaranteed
	// spilled on ARM64, then read slot 23 repeatedly across guarded memory loads.
	const numSlots = 24
	slotTypes := make([]wasm.ValueType, numSlots)
	for i := range slotTypes {
		slotTypes[i] = wasm.I32
	}
	f := &slots.Function{
		LocalCount: numSlots,
		Slots:      slotTypes,
		Signature:  module.FuncType{Params: slotTypes, Results: []wasm.ValueType{wasm.I32}},
	}
	emit := func(op uint32, dst, a, b slots.Slot, bits, offset uint64) {
		src := uint32(len(f.Sources))
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: op, Bits: bits, B: uint32(offset), Offset: uint64(src) + 500}})
		f.Code = append(f.Code, slots.Instruction{Op: op, Source: src, Dst: dst, A: a, B: b, C: slots.NoSlot})
	}
	// Make slots 0..22 high weight so slot 23 is spilled.
	for i := 0; i < 23; i++ {
		s := slots.Slot(i)
		emit(0x6a, s, s, slots.Slot((i+1)%23), 0, 0)
		emit(0x6a, s, s, slots.Slot((i+2)%23), 0, 0)
	}
	// Now read spilled slot 23, do a guarded load at addr=slot0, then read slot 23 again!
	emit(0x6a, 1, 1, 23, 0, 0)
	emit(0x28, 2, 0, slots.NoSlot, 0, 0) // guarded i32.load
	emit(0x6a, 1, 1, 2, 0, 0)
	emit(0x6a, 1, 1, 23, 0, 0)
	emit(0x28, 3, 0, slots.NoSlot, 0, 4) // second guarded i32.load
	emit(0x6a, 1, 1, 3, 0, 0)
	emit(0x6a, 1, 1, 23, 0, 0)
	emit(slots.ControlBase+uint32(ir.Return), slots.NoSlot, slots.NoSlot, slots.NoSlot, 0, 0)
	f.Code[len(f.Code)-1].Count = 1
	f.Args = []slots.Slot{1}

	cfg := Config{Unmetered: true, MemoryCount: 1, GuardedMemory: true}
	cf, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cf.TrapSites) < 2 {
		t.Fatalf("expected at least 2 guard trap sites, got %d", len(cf.TrapSites))
	}
	// Verify the trap sites point to real ARM64 load instructions in compacted code!
	for _, ts := range cf.TrapSites {
		if int(ts.PCOffset)+4 > len(cf.Entry.Code) {
			t.Fatalf("trap site out of bounds: %+v", ts)
		}
		w := binary.LittleEndian.Uint32(cf.Entry.Code[ts.PCOffset:])
		if w&0x3b000000 != 0x39000000 && w&0x3b200c00 != 0x38200800 {
			t.Fatalf("trap site %+v does not point to a load instruction: %#08x", ts, w)
		}
	}
	if !native.Available || !native.GuardPagesSupported() {
		return
	}
	cfHost, err := CompileFunctionWithConfig(runtime.GOARCH, f, DefaultLimits(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	code, err := native.PublishTrapped(cfHost.Entry.Code, []uint32{0}, cfHost.TrapSites, DefaultLimits().MaxCodeBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { code.Close() })
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lease.Close() })
	ctx, err := native.NewContext(4096, 4096, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctx.Close() })
	mem, err := native.NewGuardedMemory(65536, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mem.Close() })
	var data [8]byte
	binary.LittleEndian.PutUint32(data[0:4], 1000)
	binary.LittleEndian.PutUint32(data[4:8], 2000)
	if err := mem.Write(0, data[:]); err != nil {
		t.Fatal(err)
	}
	ctx.BindMemory(mem)

	// Normal in-bounds run.
	for i := 0; i < numSlots; i++ {
		writeSlot(t, ctx, 16, slots.Slot(i), value.Value{Lo: uint64(i)})
	}
	writeSlot(t, ctx, 16, 0, value.Value{Lo: 0})
	writeSlot(t, ctx, 16, 23, value.Value{Lo: 7})
	state := native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
	exit, err := ctx.RunState(lease, 0, &state)
	if err != nil || exit != nativeabi.Return {
		t.Fatalf("in-bounds run failed: exit=%v err=%v", exit, err)
	}
	// Compute expected result via reference simulation of slots.
	refSlots := make([]uint32, numSlots)
	for i := range refSlots {
		refSlots[i] = uint32(i)
	}
	refSlots[0] = 0
	refSlots[23] = 7
	for i := 0; i < 23; i++ {
		refSlots[i] += refSlots[(i+1)%23]
		refSlots[i] += refSlots[(i+2)%23]
	}
	// Note slot0 changed during loop; check mem address = refSlots[0].
	// Re-run with all initial 0..22 = 0 so slot0 stays 0!
	for i := 0; i < 23; i++ {
		writeSlot(t, ctx, 16, slots.Slot(i), value.Value{Lo: 0})
	}
	writeSlot(t, ctx, 16, 23, value.Value{Lo: 7})
	state = native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
	exit, err = ctx.RunState(lease, 0, &state)
	if err != nil || exit != nativeabi.Return {
		t.Fatalf("in-bounds zero run failed: exit=%v err=%v", exit, err)
	}
	if got := readSlot(t, ctx, 16, 1).Lo; got != 3021 {
		t.Fatalf("expected 1000+2000+3*7=3021, got %d", got)
	}

	// Out-of-bounds run: set slot0 = 65536 (first byte of guard region), keep others 0.
	// Wait: slot0 is updated by slot1 and slot2 (both 0), so slot0 stays 65536!
	for i := 0; i < 23; i++ {
		writeSlot(t, ctx, 16, slots.Slot(i), value.Value{Lo: 0})
	}
	writeSlot(t, ctx, 16, 0, value.Value{Lo: 65536})
	writeSlot(t, ctx, 16, 23, value.Value{Lo: 7})
	state = native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
	exit, err = ctx.RunState(lease, 0, &state)
	if err != nil || exit != nativeabi.Trap || wasm.TrapCode(state.Payload[0]) != wasm.TrapMemoryBounds {
		t.Fatalf("expected guarded TrapMemoryBounds, got exit=%v trap=%v err=%v", exit, wasm.TrapCode(state.Payload[0]), err)
	}
	_ = math.MaxUint32
}

func TestARM64LoopHeaderAlignment32(t *testing.T) {
	// pc 0: nop
	// pc 1: slot0 = slot0 + 1  (loop header!)
	// pc 2: slot1 = slot0 < slot2
	// pc 3: if slot1 -> pc 1 else pc 4
	// pc 4: return slot0
	f := &slots.Function{
		LocalCount: 3,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32},
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 1, Offset: 1}},
			{Wasm: module.Instr{Op: 0x41, Bits: 1, Offset: 2}},
			{Wasm: module.Instr{Op: 0x6a, Offset: 3}},
			{Wasm: module.Instr{Op: 0x48, Offset: 4}},
			{Wasm: module.Instr{Op: 0x0d, Offset: 5}},
			{Wasm: module.Instr{Op: 0x0f, Offset: 6}},
		},
		Edges: []slots.Edge{{PC: 1}, {PC: 5}},
		Args:  []slots.Slot{0},
		Code: []slots.Instruction{
			{Op: 1, Source: 0, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x41, Source: 1, Dst: 3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6a, Source: 2, Dst: 0, A: 0, B: 3, C: slots.NoSlot},
			{Op: 0x48, Source: 3, Dst: 1, A: 0, B: 2, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.If), Source: 4, A: 1, Extra: 0, Count: 2, Dst: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 5, Extra: 0, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		},
	}
	cf, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), Config{Unmetered: true})
	if err != nil {
		t.Fatal(err)
	}
	if cf.Offsets[1]%32 != 0 {
		t.Fatalf("expected loop header pc=1 to be 32-byte aligned, got offset 0x%x", cf.Offsets[1])
	}
	if len(cf.Entry.Code)%32 != 0 {
		t.Fatalf("expected wrapped arm64 image to be 32-byte multiple, got len=%d", len(cf.Entry.Code))
	}
	if !native.Available || runtime.GOARCH != "arm64" {
		return
	}
	_, lease, ctx := configuredContext(t, f, Config{Unmetered: true})
	writeSlot(t, ctx, 16, 0, value.Value{Lo: 0})
	writeSlot(t, ctx, 16, 2, value.Value{Lo: 100})
	state := native.State{Used: 16, Depth: 1, Continuation: 0, Budget: 10000}
	exit, err := ctx.RunState(lease, 0, &state)
	if err != nil || exit != nativeabi.Return {
		t.Fatalf("aligned loop run failed: exit=%v err=%v", exit, err)
	}
	if got := readSlot(t, ctx, 16, 0).Lo; got != 100 {
		t.Fatalf("aligned loop result: got=%d want=100", got)
	}
}

func TestLeafCallRegistersReturnInX26ToX28(t *testing.T) {
	// Leaf callee with >15 slots enables leafCallRegisters on ARM64, reclaiming
	// x26/x27/x28 for scalar slots. Verify private linked return preserves a
	// result cached in x26/x27/x28 across restoreLoopCallRegisters().
	const nSlots = 18
	slotTypes := make([]wasm.ValueType, nSlots)
	for i := range slotTypes {
		slotTypes[i] = wasm.I32
	}
	callee := &slots.Function{
		LocalCount: nSlots,
		Slots:      slotTypes,
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
	}
	emitC := func(op uint32, dst, a, b slots.Slot, bits uint64) {
		src := uint32(len(callee.Sources))
		callee.Sources = append(callee.Sources, ir.Source{Wasm: module.Instr{Op: op, Bits: bits, Offset: uint64(src) + 1}})
		callee.Code = append(callee.Code, slots.Instruction{Op: op, Source: src, Dst: dst, A: a, B: b, C: slots.NoSlot})
	}
	// Assign distinct priorities so slot 8..10 land in x26/x27/x28 (positions 7..9 of arm64IntRegisterPool).
	for i := 0; i < 12; i++ {
		s := slots.Slot(i)
		reps := 12 - i
		for r := 0; r < reps; r++ {
			emitC(0x41, 17, slots.NoSlot, slots.NoSlot, uint64(i+1))
			emitC(0x6a, s, s, 17, 0)
		}
	}
	// Return slot 9 (in x26..x28 on ARM64).
	emitC(slots.ControlBase+uint32(ir.Return), slots.NoSlot, slots.NoSlot, slots.NoSlot, 0)
	callee.Code[len(callee.Code)-1].Count = 1
	callee.Args = []slots.Slot{9}

	caller := &slots.Function{
		LocalCount: 2,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32},
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x10, A: 1, Offset: 1}, Outputs: []wasm.ValueType{wasm.I32}},
			{Wasm: module.Instr{Op: 0x0f, Offset: 2}},
		},
		Args: []slots.Slot{0, 1, 1},
		Code: []slots.Instruction{
			{Op: 0x10, Source: 0, Extra: 0, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 1, Extra: 2, Count: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		},
	}
	callees := map[uint32]*slots.Function{0: caller, 1: callee}
	cfgCaller := Config{Unmetered: true, LinkedCallees: callees, NativeFrameRegisters: true, NativeFunction: 1, NativeCallLimits: true, FunctionCount: 2}
	cfgCallee := Config{Unmetered: true, LinkedCallees: callees, NativeFrameRegisters: true, NativeFunction: 2, NativeCallLimits: true, FunctionCount: 2}
	c0, err := CompileFunctionWithConfig("arm64", caller, DefaultLimits(), cfgCaller)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := CompileFunctionWithConfig("arm64", callee, DefaultLimits(), cfgCallee)
	if err != nil {
		t.Fatal(err)
	}
	if !native.Available || runtime.GOARCH != "arm64" {
		return
	}
	img := append([]byte(nil), c0.Entry.Code...)
	off1 := uint32(len(img))
	img = append(img, c1.Entry.Code...)
	targets := map[uint32]uint32{0: c0.LinkedEntry, 1: off1 + c1.LinkedEntry}
	if err := LinkCalls("arm64", img, c0.CallRelocations, targets); err != nil {
		t.Fatal(err)
	}
	code, err := native.Publish(img, []uint32{0, off1}, DefaultLimits().MaxCodeBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx, err := native.NewContext(8192, 8192, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Close()
	metadata, err := native.NewMemory(nativeabi.CallHeaderBytes+16*nativeabi.CallFrameBytes, nativeabi.CallHeaderBytes+16*nativeabi.CallFrameBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer metadata.Close()
	data, err := metadata.Buffer()
	if err != nil {
		t.Fatal(err)
	}
	words := unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(data))), len(data)/8)
	words[1], words[2], words[3] = 16, 8192, 64
	view := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(data))))
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 7})
	state := native.State{Used: 0, Depth: 1, Continuation: 0, Budget: 10000, Payload: [4]uint64{0, view, view, 0}}
	exit, err := ctx.RunState(lease, 0, &state)
	if err != nil || exit != nativeabi.Return {
		t.Fatalf("linked call failed: exit=%v err=%v", exit, err)
	}
	// slot 9 is initialized to 0 and incremented (12-9)=3 times by (9+1)=10 => 30!
	if got := readSlot(t, ctx, 0, 1).Lo; got != 30 {
		t.Fatalf("leafCallRegisters return clobbered: got=%d want=30", got)
	}
}
