package opt

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/lower"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func lowerModule(t *testing.T, m *module.Module, features wasm.Features) *lower.Module {
	t.Helper()
	v, err := validate.CheckWithFeatures(m, validate.DefaultLimits(), features)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	lm, err := lower.Compile(v, lower.DefaultLimits())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	return lm
}

func verifyIR(t *testing.T, f *ir.Function) {
	t.Helper()
	if err := ir.Verify(f, 10<<20); err != nil {
		t.Fatalf("ir.Verify failed: %v", err)
	}
}

func countOp(f *ir.Function, opcode uint32) int {
	n := 0
	for bi := range f.Blocks {
		for _, op := range f.Blocks[bi].Ops {
			if f.Sources[op.Source].Wasm.Op == opcode {
				n++
			}
		}
	}
	return n
}

func TestHasStackSwitchingAndClone(t *testing.T) {
	if HasStackSwitching(nil) || ModuleHasStackSwitching(nil) || CloneFunction(nil) != nil {
		t.Fatal("nil helpers failed")
	}
	if OptimizeIntra(nil, ModuleInfo{}, DefaultLimits()) {
		t.Fatal("nil OptimizeIntra should return false")
	}
	fEmpty := &ir.Function{Blocks: []ir.Block{{Term: ir.Terminator{Kind: ir.Return}}}}
	if OptimizeIntra(fEmpty, ModuleInfo{}, Limits{MaxWork: 0}) {
		t.Fatal("zero budget should not mutate")
	}
	stackMod := &module.Module{
		Functions: []module.Function{{Body: module.Expr{{Op: 0xe2}}}},
	}
	if !ModuleHasStackSwitching(stackMod) {
		t.Fatal("expected ModuleHasStackSwitching true")
	}
	normalMod := &module.Module{
		Functions: []module.Function{{Body: module.Expr{{Op: 0x01}, {Op: 0x0b}}}},
	}
	if ModuleHasStackSwitching(normalMod) {
		t.Fatal("expected ModuleHasStackSwitching false")
	}

	orig := &ir.Function{
		Signature: module.FuncType{Results: []wasm.ValueType{wasm.I32}},
		Locals:    []wasm.ValueType{wasm.I32},
		Values:    []wasm.ValueType{wasm.I32},
		Sources:   []ir.Source{{Wasm: module.Instr{Op: 0xe3}}, {Wasm: module.Instr{Op: 0x0b}}},
		Blocks: []ir.Block{{
			Handler: 1,
			Params:  []ir.Value{0},
			Ops:     []ir.Operation{{Source: 0, Results: []ir.Value{0}}},
			Term:    ir.Terminator{Kind: ir.Return, Source: 1, Args: []ir.Value{0}},
		}},
		Handlers: []ir.Handler{{Parent: 0, Catches: []ir.Catch{{Kind: 2, Target: 0}}}},
		Prompts:  map[uint32][]ir.Catch{0: {{Kind: 1, Tag: 0}}},
	}
	if !HasStackSwitching(orig) {
		t.Fatal("expected HasStackSwitching true via Prompts")
	}
	origNoPrompts := CloneFunction(orig)
	origNoPrompts.Prompts = nil
	if !HasStackSwitching(origNoPrompts) {
		t.Fatal("expected HasStackSwitching true via source op 0xe3")
	}
	cloned := CloneFunction(orig)
	cloned.Locals[0] = wasm.I64
	cloned.Blocks[0].Handler = 0
	cloned.Handlers[0].Catches[0].Kind = 3
	cloned.Prompts[0][0].Kind = 0
	if orig.Locals[0] != wasm.I32 || orig.Blocks[0].Handler != 1 || orig.Handlers[0].Catches[0].Kind != 2 || orig.Prompts[0][0].Kind != 1 {
		t.Fatal("CloneFunction aliased original slices")
	}
}

func TestSimplifyCFG(t *testing.T) {
	// 1. Constant If (true & false), identical If targets, Table const, empty jump threading, linear merge.
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		},
		Functions: []module.Function{
			// if (1) { if (0) { 10 } else { 20 } } else { 30 } -> folds to 20
			{Type: 0, Body: module.Expr{
				{Op: 0x41, Bits: 1},
				{Op: 0x04, Block: -1},
				{Op: 0x41, Bits: 0},
				{Op: 0x04, Block: -1},
				{Op: 0x41, Bits: 10},
				{Op: 0x05},
				{Op: 0x41, Bits: 20},
				{Op: 0x0b},
				{Op: 0x05},
				{Op: 0x41, Bits: 30},
				{Op: 0x0b},
				{Op: 0x0b},
			}},
			// br_table with constant index (both in-bounds and clamped default)
			{Type: 0, Body: module.Expr{
				{Op: 0x02, Block: -1},
				{Op: 0x02, Block: -64},
				{Op: 0x02, Block: -64},
				{Op: 0x41, Bits: 5},
				{Op: 0x0e, Labels: []uint32{0, 1}, A: 1},
				{Op: 0x0b},
				{Op: 0x41, Bits: 11},
				{Op: 0x0c, A: 1},
				{Op: 0x0b},
				{Op: 0x41, Bits: 22},
				{Op: 0x0b},
				{Op: 0x0b},
			}},
			// identical-target If (both arms yield same local 0)
			{Type: 0, Body: module.Expr{
				{Op: 0x20, A: 0},
				{Op: 0x04, Block: -1},
				{Op: 0x20, A: 0},
				{Op: 0x05},
				{Op: 0x20, A: 0},
				{Op: 0x0b},
				{Op: 0x0b},
			}},
			// trivial param elimination + empty jump threading across nested blocks
			{Type: 0, Body: module.Expr{
				{Op: 0x02, Block: -1},
				{Op: 0x02, Block: -1},
				{Op: 0x20, A: 0},
				{Op: 0x04, Block: -1},
				{Op: 0x20, A: 0},
				{Op: 0x0c, A: 2},
				{Op: 0x05},
				{Op: 0x20, A: 0},
				{Op: 0x0b},
				{Op: 0x0b},
				{Op: 0x0b},
				{Op: 0x0b},
			}},
		},
	}
	lm := lowerModule(t, m, 0)
	for i, f := range lm.Functions {
		clone := CloneFunction(f)
		if !OptimizeIntra(clone, ModuleInfo{}, DefaultLimits()) {
			t.Fatalf("func %d: expected OptimizeIntra to simplify CFG", i)
		}
		verifyIR(t, clone)
		if i <= 1 && len(clone.Blocks) != 1 {
			t.Fatalf("func %d: expected single collapsed block, got %d", i, len(clone.Blocks))
		}
	}

	// 2. IfNull folding (ref.null -> null branch; non-null ref -> non-null branch) + protected catch target.
	gcMod := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.AnyRef.NonNull()}, Results: []wasm.ValueType{wasm.I32}},
			{Results: []wasm.ValueType{wasm.I32}},
		},
		TypeDefs: []module.TypeDef{
			{Kind: module.FunctionKind},
			{Kind: module.FunctionKind},
		},
		Functions: []module.Function{
			// br_on_null on ref.null -> folds to Jump(edge[0])
			{Type: 1, Body: module.Expr{
				{Op: 0x02, Block: -64},
				{Op: 0xd0, A: uint32(wasm.AnyRef), Bits: uint64(wasm.AnyRef)},
				{Op: 0xd5, A: 0}, // br_on_null 0
				{Op: 0x1a},
				{Op: 0x41, Bits: 1},
				{Op: 0x0f},
				{Op: 0x0b},
				{Op: 0x41, Bits: 99},
				{Op: 0x0b},
			}},
			// br_on_null on non-null ref -> folds to Jump(edge[1])
			{Type: 0, Body: module.Expr{
				{Op: 0x02, Block: -64},
				{Op: 0x20, A: 0},
				{Op: 0xd5, A: 0},
				{Op: 0x1a},
				{Op: 0x41, Bits: 7},
				{Op: 0x0f},
				{Op: 0x0b},
				{Op: 0x41, Bits: 8},
				{Op: 0x0b},
			}},
		},
	}
	lmGC := lowerModule(t, gcMod, wasm.Core3Features)
	for i, f := range lmGC.Functions {
		clone := CloneFunction(f)
		if !OptimizeIntra(clone, ModuleInfo{}, DefaultLimits()) {
			t.Fatalf("gc func %d: expected IfNull fold", i)
		}
		verifyIR(t, clone)
		if len(clone.Blocks) != 1 {
			t.Fatalf("gc func %d: expected 1 block after IfNull fold, got %d", i, len(clone.Blocks))
		}
	}

	// 3. Ensure empty jump block whose param is used directly in dominated block is NOT bypassed.
	domParamFunc := &ir.Function{
		Signature: module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Locals:    []wasm.ValueType{wasm.I32},
		Values:    []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x20, A: 0}, Outputs: []wasm.ValueType{wasm.I32}, Effects: ir.ReadLocal},
			{Wasm: module.Instr{Op: 0x41, Bits: 1}, Outputs: []wasm.ValueType{wasm.I32}},
			{Wasm: module.Instr{Op: 0x41, Bits: 2}, Outputs: []wasm.ValueType{wasm.I32}},
			{Wasm: module.Instr{Op: 0x04}},
			{Wasm: module.Instr{Op: 0x0c}},
			{Wasm: module.Instr{Op: 0x0b}},
		},
		Blocks: []ir.Block{
			{
				Ops: []ir.Operation{
					{Source: 0, Results: []ir.Value{0}},
					{Source: 1, Results: []ir.Value{1}},
					{Source: 2, Results: []ir.Value{2}},
				},
				Term: ir.Terminator{Kind: ir.If, Source: 3, Args: []ir.Value{0}, Edges: []ir.Edge{
					{Target: 1, Args: []ir.Value{1}},
					{Target: 1, Args: []ir.Value{2}},
				}},
			},
			// Block 1 is an empty jump with param v3, jumping to block 2 with 0 edge args,
			// while block 2 returns v3 directly!
			{
				Params: []ir.Value{3},
				Term:   ir.Terminator{Kind: ir.Jump, Source: 4, Edges: []ir.Edge{{Target: 2}}},
			},
			{
				Term: ir.Terminator{Kind: ir.Return, Source: 5, Args: []ir.Value{3}},
			},
		},
	}
	verifyIR(t, domParamFunc)
	OptimizeIntra(domParamFunc, ModuleInfo{}, DefaultLimits())
	verifyIR(t, domParamFunc)
}

func TestGVNConstantFoldAndAlgebra(t *testing.T) {
	nanF32 := uint64(math.Float32bits(float32(math.NaN())))
	nanF64 := math.Float64bits(math.NaN())
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32, wasm.I64, wasm.F32, wasm.F64}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.I64}, Results: []wasm.ValueType{wasm.I64}},
		},
		Globals: []module.Global{
			{Type: module.GlobalType{Value: wasm.I32, Mutable: false}, Init: module.Expr{{Op: 0x41, Bits: 9}, {Op: 0x0b}}},
		},
		Functions: []module.Function{
			// Constant folding (i32, i64, f32, f64, trunc_sat), NaN skip, trap skip, algebraic rules,
			// 2-step reassociation, strength reduction, eqz(cmp), wrap(extend), select, GVN, local.tee.
			{Type: 0, Locals: []module.Local{{Count: 2, Type: wasm.I32}}, Body: module.Expr{
				// 3 + 4 -> 7, plus nop & drop
				{Op: 0x41, Bits: 3}, {Op: 0x41, Bits: 4}, {Op: 0x6a}, {Op: 0x01}, {Op: 0x1a},
				// f32 NaN + 1.0 -> must NOT crash or fold NaN
				{Op: 0x43, Bits: nanF32}, {Op: 0x43, Bits: uint64(math.Float32bits(1.0))}, {Op: 0x92}, {Op: 0x1a},
				// f64 NaN + 1.0 -> must NOT fold NaN
				{Op: 0x44, Bits: nanF64}, {Op: 0x44, Bits: math.Float64bits(1.0)}, {Op: 0xa0}, {Op: 0x1a},
				// f64 2.0 + 3.0 -> folds to 5.0 -> i32.trunc_sat_f64_s -> folds to 5
				{Op: 0x44, Bits: math.Float64bits(2.0)}, {Op: 0x44, Bits: math.Float64bits(3.0)}, {Op: 0xa0}, {Op: 0xfc0002}, {Op: 0x1a},
				// const trap: 1 / 0 (under if (p0) so reachable) must stay intact
				{Op: 0x20, A: 0}, {Op: 0x04, Block: -64},
				{Op: 0x41, Bits: 1}, {Op: 0x41, Bits: 0}, {Op: 0x6d}, {Op: 0x1a},
				{Op: 0x0b},
				// commutative const-on-LHS + reassociation: ((10 + p0) + 5) - 5 -> p0 + 10; ((p0 - 3) - 2) + 5 -> p0
				{Op: 0x41, Bits: 10}, {Op: 0x20, A: 0}, {Op: 0x6a},
				{Op: 0x41, Bits: 5}, {Op: 0x6a},
				{Op: 0x41, Bits: 5}, {Op: 0x6b},
				{Op: 0x22, A: 4},             // local.tee 4
				{Op: 0x20, A: 4}, {Op: 0x6b}, // x - x -> 0
				{Op: 0x20, A: 0}, {Op: 0x6a}, // 0 + p0 -> p0
				// mul by 8 -> shl 3; div_u by 4 -> shr_u 2; rem_u by 16 -> and 15
				{Op: 0x41, Bits: 8}, {Op: 0x6c},
				{Op: 0x41, Bits: 4}, {Op: 0x6e},
				{Op: 0x41, Bits: 16}, {Op: 0x70},
				// mul 1, mul 0, div_s 1, div_u 1, rem_s 1, rem_s -1, rem_u 1
				{Op: 0x41, Bits: 1}, {Op: 0x6c},
				{Op: 0x41, Bits: 1}, {Op: 0x6d},
				{Op: 0x41, Bits: 1}, {Op: 0x6e},
				{Op: 0x41, Bits: 1}, {Op: 0x6f},
				{Op: 0x1a},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 0xffffffff}, {Op: 0x6f}, {Op: 0x1a},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x70}, {Op: 0x1a},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 0}, {Op: 0x6c}, {Op: 0x1a},
				// bitwise identities & mask combining + shifts
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 0xff}, {Op: 0x71}, {Op: 0x41, Bits: 0x0f}, {Op: 0x71},
				{Op: 0x41, Bits: 0xffffffff}, {Op: 0x71},
				{Op: 0x41, Bits: 0}, {Op: 0x72},
				{Op: 0x41, Bits: 0x10}, {Op: 0x72}, {Op: 0x41, Bits: 0x20}, {Op: 0x72},
				{Op: 0x41, Bits: 0}, {Op: 0x73},
				{Op: 0x41, Bits: 0x05}, {Op: 0x73}, {Op: 0x41, Bits: 0x05}, {Op: 0x73}, // xor cancel
				{Op: 0x41, Bits: 0}, {Op: 0x74}, // shl 0
				{Op: 0x41, Bits: 1}, {Op: 0x74}, {Op: 0x41, Bits: 2}, {Op: 0x74}, // shl 3
				{Op: 0x22, A: 5},
				// self identities: and/or/eq/ne
				{Op: 0x20, A: 5}, {Op: 0x71},
				{Op: 0x20, A: 5}, {Op: 0x20, A: 5}, {Op: 0x46}, {Op: 0x1a},
				{Op: 0x20, A: 5}, {Op: 0x20, A: 5}, {Op: 0x47}, {Op: 0x1a},
				// wrap(extend(x)) -> x
				{Op: 0x20, A: 0}, {Op: 0xad}, {Op: 0xa7},
				// eqz(lt_s(a, b)) -> ge_s(a, b) + select(x, x, cond) & select(a, b, 1)
				{Op: 0x41, Bits: 7}, {Op: 0x48}, {Op: 0x45},
				{Op: 0x20, A: 0}, {Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x1b}, {Op: 0x6a},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 9}, {Op: 0x41, Bits: 0}, {Op: 0x1b}, {Op: 0x6a},
				// CSE / GVN: immutable global.get + repeated pure add
				{Op: 0x23, A: 0}, {Op: 0x23, A: 0}, {Op: 0x6a}, {Op: 0x6a},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 13}, {Op: 0x6a},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 13}, {Op: 0x6a}, {Op: 0x6a}, {Op: 0x6a},
				{Op: 0x6a}, // combine with previous self-and result on stack
				{Op: 0x0b},
			}},
			// i64 strength reduction, mask folding, sub/add reassociation, eqz(i64.cmp)
			{Type: 1, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x42, Bits: 16}, {Op: 0x7e}, // mul 16 -> shl 4
				{Op: 0x42, Bits: 8}, {Op: 0x80}, // div_u 8 -> shr_u 3
				{Op: 0x42, Bits: 32}, {Op: 0x82}, // rem_u 32 -> and 31
				{Op: 0x42, Bits: 0}, {Op: 0x83}, {Op: 0x1a}, // and 0 -> 0
				{Op: 0x20, A: 0}, {Op: 0x42, Bits: ^uint64(0)}, {Op: 0x84}, {Op: 0x1a}, // or -1 -> -1
				{Op: 0x20, A: 0}, {Op: 0x42, Bits: 3}, {Op: 0x7d}, {Op: 0x42, Bits: 4}, {Op: 0x7d}, // (x-3)-4 -> x-7
				{Op: 0x42, Bits: 7}, {Op: 0x7c}, // (x-7)+7 -> x
				{Op: 0x0b},
			}},
		},
	}
	info := ModuleInfo{Globals: []module.GlobalType{m.Globals[0].Type}}
	lm := lowerModule(t, m, 0)
	for i, f := range lm.Functions {
		clone := CloneFunction(f)
		if !OptimizeIntra(clone, info, DefaultLimits()) {
			t.Fatalf("func %d: expected GVN/algebra changes", i)
		}
		verifyIR(t, clone)
	}
	f0 := CloneFunction(lm.Functions[0])
	OptimizeIntra(f0, info, DefaultLimits())
	if countOp(f0, 0x23) != 1 {
		t.Fatalf("expected immutable global.get GVN to 1, got %d", countOp(f0, 0x23))
	}
	if countOp(f0, 0x6c) != 0 || countOp(f0, 0x6e) != 0 || countOp(f0, 0x70) != 0 {
		t.Fatalf("expected power-of-2 mul/div_u/rem_u strength-reduced, got mul=%d div_u=%d rem_u=%d",
			countOp(f0, 0x6c), countOp(f0, 0x6e), countOp(f0, 0x70))
	}
	if countOp(f0, 0x01) != 0 || countOp(f0, 0x1a) != 0 {
		t.Fatalf("expected nop/drop eliminated")
	}

	// Cover invertIntCompare across every i32/i64 comparison opcode.
	for _, op := range []uint32{0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a} {
		inv, ok := invertIntCompare(op)
		if !ok {
			t.Fatalf("invertIntCompare(%#x) failed", op)
		}
		back, ok2 := invertIntCompare(inv)
		if !ok2 || back != op {
			t.Fatalf("invertIntCompare not involution for %#x", op)
		}
	}
	if _, ok := invertIntCompare(0x45); ok {
		t.Fatal("0x45 should not invert")
	}
}

func TestLICMAndDCE(t *testing.T) {
	// Loop with invariant expression (p0 * 3 + global0) + dead local.set + dead pure ops.
	// Also a second loop with two outside entries to force preheader creation.
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		},
		Globals: []module.Global{
			{Type: module.GlobalType{Value: wasm.I32, Mutable: true}, Init: module.Expr{{Op: 0x41, Bits: 5}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.I32, Mutable: true}, Init: module.Expr{{Op: 0x41, Bits: 7}, {Op: 0x0b}}},
		},
		Functions: []module.Function{
			// Single-entry loop: hoist (p0 * 3) and global.get 0 (since loop only writes global 1).
			{Type: 0, Locals: []module.Local{{Count: 3, Type: wasm.I32}}, Body: module.Expr{
				// dead unread local 4, and overwritten local 2
				{Op: 0x41, Bits: 11}, {Op: 0x21, A: 4},
				{Op: 0x41, Bits: 12}, {Op: 0x21, A: 2},
				{Op: 0x41, Bits: 0}, {Op: 0x21, A: 2},
				{Op: 0x03, Block: -64}, // loop
				// invariant chain: p0 * 3 + global.get 0
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 3}, {Op: 0x6c},
				{Op: 0x23, A: 0}, {Op: 0x6a},
				{Op: 0x20, A: 2}, {Op: 0x6a}, {Op: 0x21, A: 2},
				// write global 1 (different from global 0)
				{Op: 0x20, A: 2}, {Op: 0x24, A: 1},
				// i = i + 1; br_if 0 (i < p1)
				{Op: 0x20, A: 3}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 3},
				{Op: 0x20, A: 1}, {Op: 0x48}, {Op: 0x0d, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 2},
				{Op: 0x0b},
			}},
			// Two-outside-entry loop (if/else converging at loop header) -> tests preheader creation!
			{Type: 0, Locals: []module.Local{{Count: 2, Type: wasm.I32}}, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x04, Block: -64},
				{Op: 0x41, Bits: 1}, {Op: 0x21, A: 2},
				{Op: 0x05},
				{Op: 0x41, Bits: 2}, {Op: 0x21, A: 2},
				{Op: 0x0b},
				{Op: 0x03, Block: -64},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 5}, {Op: 0x6c}, // invariant p0 * 5
				{Op: 0x20, A: 2}, {Op: 0x6a}, {Op: 0x21, A: 2},
				{Op: 0x20, A: 3}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 3},
				{Op: 0x20, A: 1}, {Op: 0x48}, {Op: 0x0d, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 2},
				{Op: 0x0b},
			}},
		},
	}
	info := ModuleInfo{
		Globals: []module.GlobalType{m.Globals[0].Type, m.Globals[1].Type},
	}
	lm := lowerModule(t, m, 0)
	for i, f := range lm.Functions {
		clone := CloneFunction(f)
		if !OptimizeIntra(clone, info, DefaultLimits()) {
			t.Fatalf("func %d: expected LICM/DCE changes", i)
		}
		verifyIR(t, clone)
		// Verify mul (0x6c) was hoisted out of the loop header (its block must not have a self-backedge).
		for bi := range clone.Blocks {
			isLoop := false
			for _, e := range clone.Blocks[bi].Term.Edges {
				if e.Target == ir.BlockID(bi) {
					isLoop = true
				}
			}
			if isLoop {
				for _, op := range clone.Blocks[bi].Ops {
					if clone.Sources[op.Source].Wasm.Op == 0x6c {
						t.Fatalf("func %d: expected invariant mul hoisted out of loop block %d", i, bi)
					}
				}
			}
		}
	}
}

func TestPlanAndInlineFunction(t *testing.T) {
	// Module with:
	// f0: caller invoking f1 (multi-block callee -> calls f2), f3 (self-recursive, skipped),
	//     f4 (mutual recursion with f5, skipped), and tail-calling f2 via return_call.
	// f1: multi-block callee with local zero-init (i32, i64, f32, f64, v128, funcref) and try_table handler, calling f2.
	// f2: small leaf callee.
	// f3: self-recursive.
	// f4 <-> f5: mutually recursive SCC.
	// f6: tail-call caller inside try_table -> return_call f2 (verifies handler is NOT inherited on tail call!).
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{},
		},
		Tags: []uint32{1},
		Functions: []module.Function{
			// f0: f1(p0) + f2(p0) + f3(p0) + f4(p0)
			{Type: 0, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x10, A: 1},
				{Op: 0x20, A: 0}, {Op: 0x10, A: 2}, {Op: 0x6a},
				{Op: 0x20, A: 0}, {Op: 0x10, A: 3}, {Op: 0x6a},
				{Op: 0x20, A: 0}, {Op: 0x10, A: 4}, {Op: 0x6a},
				{Op: 0x0b},
			}},
			// f1: multi-block callee with diverse local types + try_table + call f2
			{Type: 0, Locals: []module.Local{
				{Count: 1, Type: wasm.I32},
				{Count: 1, Type: wasm.I64},
				{Count: 1, Type: wasm.F32},
				{Count: 1, Type: wasm.F64},
				{Count: 1, Type: wasm.V128},
				{Count: 1, Type: wasm.FuncRef},
			}, Body: module.Expr{
				{Op: 0x02, Block: -64},
				{Op: 0x1f, Block: -64, Catches: []module.Catch{{Kind: 0, Tag: 0, Label: 0}}},
				{Op: 0x20, A: 0}, {Op: 0x04, Block: -1},
				{Op: 0x20, A: 0}, {Op: 0x10, A: 2},
				{Op: 0x05},
				{Op: 0x20, A: 1}, {Op: 0x41, Bits: 3}, {Op: 0x6a},
				{Op: 0x0b},
				{Op: 0x0f},
				{Op: 0x0b},
				{Op: 0x0b},
				{Op: 0x41, Bits: 99},
				{Op: 0x0b},
			}},
			// f2: p0 + 7
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x41, Bits: 7}, {Op: 0x6a}, {Op: 0x0b}}},
			// f3: self-recursive
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 3}, {Op: 0x0b}}},
			// f4: calls f5
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 5}, {Op: 0x0b}}},
			// f5: calls f4
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 4}, {Op: 0x0b}}},
			// f6: try_table { return_call f2 } -> handler must NOT wrap inlined tail callee!
			{Type: 0, Body: module.Expr{
				{Op: 0x02, Block: -64},
				{Op: 0x1f, Block: -64, Catches: []module.Catch{{Kind: 0, Tag: 0, Label: 0}}},
				{Op: 0x20, A: 0}, {Op: 0x12, A: 2},
				{Op: 0x0b},
				{Op: 0x0b},
				{Op: 0x41, Bits: 0},
				{Op: 0x0b},
			}},
		},
	}

	limits := DefaultLimits()
	plan := PlanInlining(m, 0, limits)
	if !plan.Candidate[1] || !plan.Candidate[2] {
		t.Fatalf("expected f1,f2 candidates: %v", plan.Candidate)
	}
	if plan.Candidate[3] || plan.Candidate[4] || plan.Candidate[5] {
		t.Fatalf("recursive f3,f4,f5 must not be candidates: %v", plan.Candidate)
	}
	if !plan.HasInlineableCall[0] || !plan.HasInlineableCall[6] {
		t.Fatalf("expected f0,f6 to have inlineable calls: %v", plan.HasInlineableCall)
	}
	if plan.CallerCount[2] < 3 {
		t.Fatalf("expected transitive caller count >= 3 for f2, got %d", plan.CallerCount[2])
	}

	lm := lowerModule(t, m, wasm.Core3Features)
	getCallee := func(defIdx uint32) (*ir.Function, uint32, bool, uint32, uint32, bool) {
		if !plan.Candidate[defIdx] {
			return nil, 0, false, 0, 0, false
		}
		f := lm.Functions[defIdx]
		return f, uint32(len(f.Locals)) + 2, plan.SingleCaller[defIdx], 0, 0, true
	}

	// Inline f0: should inline f1 (depth 0 -> depth 1 f2) AND sequential f2, skip f3/f4.
	f0 := CloneFunction(lm.Functions[0])
	changed, inlFrames, inlSlots := InlineFunction(f0, ModuleInfo{}, getCallee, limits)
	if !changed || inlFrames != 2 || inlSlots == 0 {
		t.Fatalf("f0 inline result unexpected: changed=%v frames=%d slots=%d", changed, inlFrames, inlSlots)
	}
	verifyIR(t, f0)
	OptimizeIntra(f0, ModuleInfo{}, limits)
	verifyIR(t, f0)
	// f1 and f2 calls should be gone; only f3 and f4 remain.
	if calls := countOp(f0, 0x10); calls != 2 {
		t.Fatalf("expected 2 remaining recursive calls in f0, got %d", calls)
	}

	// Inline f6: tail call inside try_table -> callee block must have Handler == 0.
	f6 := CloneFunction(lm.Functions[6])
	changed6, frames6, _ := InlineFunction(f6, ModuleInfo{}, getCallee, limits)
	if !changed6 || frames6 != 0 {
		t.Fatalf("f6 tail inline unexpected: changed=%v frames=%d", changed6, frames6)
	}
	verifyIR(t, f6)
	for bi := range f6.Blocks {
		for _, op := range f6.Blocks[bi].Ops {
			if f6.Sources[op.Source].Wasm.Op == 0x6a && f6.Blocks[bi].Handler != 0 {
				t.Fatalf("tail-inlined callee block %d must not inherit caller handler %d", bi, f6.Blocks[bi].Handler)
			}
		}
	}
	OptimizeIntra(f6, ModuleInfo{}, limits)
	verifyIR(t, f6)

	// Guard paths: nil / zero depth / cold block / non-returning callee / loop hotSite / budgets.
	if ch, _, _ := InlineFunction(nil, ModuleInfo{}, getCallee, limits); ch {
		t.Fatal("nil caller")
	}
	if ch, _, _ := InlineFunction(f0, ModuleInfo{}, nil, limits); ch {
		t.Fatal("nil provider")
	}
	zeroDepth := limits
	zeroDepth.MaxInlineDepth = 0
	if ch, _, _ := InlineFunction(CloneFunction(lm.Functions[0]), ModuleInfo{}, getCallee, zeroDepth); ch {
		t.Fatal("zero depth should not inline")
	}
	if PlanInlining(&module.Module{}, 0, limits) == nil {
		t.Fatal("empty module plan")
	}
}

func TestTryTableDeadStoreAndColdInlineAndLoopInline(t *testing.T) {
	// Function 0: try_table { local.set 1 = 10; call f1 (throws!); local.set 1 = 20; } catch -> return local.get 1
	// Must NOT delete local.set 1 = 10!
	// Function 1: throws tag 0 (non-returning callee -> must NOT be inlined!).
	// Function 2: loop calling f3 (multi-block helper -> inlined at hotSite) + cold trap block calling f3 (skipped!).
	// Function 3: multi-block helper with 2 callers (so !singleCaller; inlined ONLY at hotSite!).
	// Function 4: calls f3 outside a loop (not hotSite, not singleCaller, not tinyLeaf -> NOT inlined).
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{},
		},
		Tags: []uint32{1},
		Functions: []module.Function{
			// f0: local.set before throwing call inside try_table must survive DCE and GVN!
			{Type: 0, Locals: []module.Local{{Count: 2, Type: wasm.I32}}, Body: module.Expr{
				{Op: 0x02, Block: -64},
				{Op: 0x1f, Block: -64, Catches: []module.Catch{{Kind: 0, Tag: 0, Label: 0}}},
				{Op: 0x41, Bits: 10}, {Op: 0x21, A: 1},
				{Op: 0x20, A: 0}, {Op: 0x10, A: 1}, {Op: 0x1a},
				{Op: 0x41, Bits: 20}, {Op: 0x21, A: 1},
				{Op: 0x0b},
				{Op: 0x20, A: 1}, {Op: 0x0f},
				{Op: 0x0b},
				{Op: 0x20, A: 1}, {Op: 0x0b},
			}},
			// f1: always throws (non-returning!)
			{Type: 0, Body: module.Expr{{Op: 0x08, A: 0}, {Op: 0x0b}}},
			// f2: loop calling f3 + cold trap branch calling f3
			{Type: 0, Locals: []module.Local{{Count: 1, Type: wasm.I32}}, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x04, Block: -64},
				{Op: 0x20, A: 0}, {Op: 0x10, A: 3}, {Op: 0x1a}, {Op: 0x00}, // cold trap block
				{Op: 0x0b},
				{Op: 0x03, Block: -64},
				{Op: 0x20, A: 1}, {Op: 0x10, A: 3}, {Op: 0x22, A: 1},
				{Op: 0x41, Bits: 100}, {Op: 0x48}, {Op: 0x0d, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 1}, {Op: 0x0b},
			}},
			// f3: multi-block helper (>12 ops so not tinyLeaf)
			{Type: 0, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x71},
				{Op: 0x04, Block: -1},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 3}, {Op: 0x6c}, {Op: 0x41, Bits: 1}, {Op: 0x6a},
				{Op: 0x05},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 5}, {Op: 0x6c}, {Op: 0x41, Bits: 2}, {Op: 0x6a},
				{Op: 0x0b},
				{Op: 0x0b},
			}},
			// f4: calls f3 outside any loop (makes f3 have >1 call site)
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 3}, {Op: 0x0b}}},
		},
	}
	lm := lowerModule(t, m, wasm.Core3Features)
	limits := DefaultLimits()
	plan := PlanInlining(m, 0, limits)
	// Verify f0 preserves BOTH local.set 1 = 10 and local.set 1 = 20!
	f0 := CloneFunction(lm.Functions[0])
	OptimizeIntra(f0, ModuleInfo{}, limits)
	verifyIR(t, f0)
	if sets := countOp(f0, 0x21); sets < 2 {
		t.Fatalf("try_table local.set before throwing call was wrongly deleted: sets=%d", sets)
	}
	// Verify compactLocals removed unused local 2 in f0 (3 locals -> 2 locals).
	if len(f0.Locals) != 2 {
		t.Fatalf("expected compactLocals to drop unused local 2, got %d locals", len(f0.Locals))
	}

	getCallee := func(defIdx uint32) (*ir.Function, uint32, bool, uint32, uint32, bool) {
		if !plan.Candidate[defIdx] {
			return nil, 0, false, 0, 0, false
		}
		return lm.Functions[defIdx], uint32(len(lm.Functions[defIdx].Locals)) + 2, plan.SingleCaller[defIdx], 0, 0, true
	}
	// f0 calls non-returning f1 -> must NOT inline!
	if ch, _, _ := InlineFunction(CloneFunction(lm.Functions[0]), ModuleInfo{}, getCallee, limits); ch {
		t.Fatal("non-returning throw callee must not be inlined")
	}
	// f2 calls f3 in cold trap block (skipped) AND inside a loop (inlined if not single-block self-loop or multi-block).
	f2 := CloneFunction(lm.Functions[2])
	InlineFunction(f2, ModuleInfo{}, getCallee, limits)
	verifyIR(t, f2)
	// f4 calls f3 outside loop with !singleCaller and >12 ops -> NOT inlined!
	if ch, _, _ := InlineFunction(CloneFunction(lm.Functions[4]), ModuleInfo{}, getCallee, limits); ch {
		t.Fatal("cold non-single-caller multi-block callee should not be inlined")
	}
	// Exhaustive tight MaxWork budget test (must never panic or produce invalid IR).
	for _, work := range []uint64{1, 5, 10, 25, 50, 100} {
		tight := limits
		tight.MaxWork = work
		fc := CloneFunction(lm.Functions[2])
		OptimizeIntra(fc, ModuleInfo{}, tight)
		verifyIR(t, fc)
	}
}

func TestOptimizeArrayLenAndCrossBlockGVN(t *testing.T) {
	// Non-nullable array.len GVN, LICM, and dead-code elimination.
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.ArrayRef.NonNull(), wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{},
		},
		TypeDefs: []module.TypeDef{
			{Kind: module.FunctionKind},
			{Kind: module.ArrayKind, Fields: []module.FieldType{{Value: wasm.I32, Mutable: true}}},
		},
		Functions: []module.Function{
			{Type: 0, Locals: []module.Local{{Count: 1, Type: wasm.I32}}, Body: module.Expr{
				// dead array.len
				{Op: 0x20, A: 0}, {Op: 0xfb000f}, {Op: 0x1a},
				// repeated array.len in loop -> hoisted & GVN'd
				{Op: 0x03, Block: -64},
				{Op: 0x20, A: 0}, {Op: 0xfb000f},
				{Op: 0x20, A: 0}, {Op: 0xfb000f}, {Op: 0x6a},
				{Op: 0x20, A: 2}, {Op: 0x6a}, {Op: 0x21, A: 2},
				{Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x22, A: 1},
				{Op: 0x0d, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 2}, {Op: 0x0b},
			}},
		},
	}
	lm := lowerModule(t, m, wasm.Core3Features)
	limits := DefaultLimits()
	limits.MaxCrossBlockGVN = 4
	f := CloneFunction(lm.Functions[0])
	if !OptimizeIntra(f, ModuleInfo{}, limits) {
		t.Fatal("expected array.len optimization")
	}
	verifyIR(t, f)
	if got := countOp(f, 0xfb000f); got != 1 {
		t.Fatalf("expected array.len GVN+DCE to 1, got %d", got)
	}
}

func TestOptimizeCore2Corpus(t *testing.T) {
	checked := 0
	err := filepath.WalkDir("../../../artifacts/core2/fixtures", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != "script.json" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var script struct {
			Commands []struct{ Type, Filename string }
		}
		if err := json.Unmarshal(data, &script); err != nil {
			return err
		}
		for _, cmd := range script.Commands {
			if cmd.Filename == "" || cmd.Type == "assert_malformed" || cmd.Type == "assert_invalid" {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), cmd.Filename))
			if err != nil {
				return err
			}
			m, err := decode.Decode(raw, decode.DefaultLimits())
			if err != nil {
				continue
			}
			v, err := validate.Check(m, validate.DefaultLimits())
			if err != nil {
				continue
			}
			lm, err := lower.Compile(v, lower.DefaultLimits())
			if err != nil {
				continue
			}
			def := v.Definition()
			var info ModuleInfo
			for _, im := range def.Imports {
				if im.Kind == 0 {
					info.ImportedFunctions++
				} else if im.Kind == 3 {
					info.ImportedGlobals++
					info.Globals = append(info.Globals, im.Global)
				}
			}
			for _, g := range def.Globals {
				info.Globals = append(info.Globals, g.Type)
			}
			limits := DefaultLimits()
			plan := PlanInlining(def, info.ImportedFunctions, limits)
			for i, f := range lm.Functions {
				c := CloneFunction(f)
				OptimizeIntra(c, info, limits)
				if err := ir.Verify(c, 10<<20); err != nil {
					t.Fatalf("%s func %d post-OptimizeIntra ir.Verify failed: %v", cmd.Filename, i, err)
				}
				d := CloneFunction(f)
				OptimizeDirectIR(d, info, limits)
				if err := ir.Verify(d, 10<<20); err != nil {
					t.Fatalf("%s func %d post-OptimizeDirectIR ir.Verify failed: %v", cmd.Filename, i, err)
				}
				if plan.HasInlineableCall[i] {
					ch, _, _ := InlineFunction(c, info, func(defIdx uint32) (*ir.Function, uint32, bool, uint32, uint32, bool) {
						if !plan.Candidate[defIdx] {
							return nil, 0, false, 0, 0, false
						}
						return lm.Functions[defIdx], uint32(len(lm.Functions[defIdx].Locals)) + 2, plan.SingleCaller[defIdx], 0, 0, true
					}, limits)
					if ch {
						OptimizeIntra(c, info, limits)
						if err := ir.Verify(c, 10<<20); err != nil {
							t.Fatalf("%s func %d post-InlineFunction ir.Verify failed: %v", cmd.Filename, i, err)
						}
					}
				}
				checked++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 6000 {
		t.Fatalf("expected >= 6000 Core 2.0 functions verified, got %d", checked)
	}
	t.Logf("Verified OptimizeIntra + InlineFunction + ir.Verify across %d Core 2.0 functions", checked)
}

func TestLICMPreservesVectorConstAndDeepInlineParamElision(t *testing.T) {
	// 1. v128.const inside a loop must remain inside the loop (not hoisted standalone).
	vm := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		},
		Functions: []module.Function{
			{Type: 0, Locals: []module.Local{{Count: 1, Type: wasm.V128}}, Body: module.Expr{
				{Op: 0x03, Block: -64},
				{Op: 0x20, A: 1},
				{Op: 0xfd000c, Vector: [16]byte{1, 0, 0, 0, 3, 0, 0, 0}},
				{Op: 0xfd00ae},
				{Op: 0x21, A: 1},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x22, A: 0},
				{Op: 0x0d, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 1}, {Op: 0xfd001b, A: 0}, {Op: 0x0b},
			}},
		},
	}
	vlm := lowerModule(t, vm, wasm.Core3Features)
	vf := CloneFunction(vlm.Functions[0])
	OptimizeIntra(vf, ModuleInfo{}, DefaultLimits())
	verifyIR(t, vf)
	// v128.const must stay in the loop block (not block 0 preheader).
	for _, op := range vf.Blocks[0].Ops {
		if vf.Sources[op.Source].Wasm.Op == 0xfd000c {
			t.Fatal("v128.const was unexpectedly hoisted out of loop into block 0")
		}
	}

	// 2. 3-deep call chain (f3 -> f2 -> f1 -> f0) inside a loop must inline all 3
	// levels and eliminate all single-block callee parameter copies.
	im := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		},
		Functions: []module.Function{
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x41, Bits: 3}, {Op: 0x6c}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x0b}}},
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 0}, {Op: 0x0b}}},
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x10, A: 1}, {Op: 0x0b}}},
			{Type: 0, Locals: []module.Local{{Count: 1, Type: wasm.I32}}, Body: module.Expr{
				{Op: 0x03, Block: -64},
				{Op: 0x20, A: 1}, {Op: 0x10, A: 2}, {Op: 0x21, A: 1},
				{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x22, A: 0},
				{Op: 0x0d, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 1}, {Op: 0x0b},
			}},
		},
	}
	ilm := lowerModule(t, im, wasm.Core3Features)
	limits := DefaultLimits()
	plan := PlanInlining(im, 0, limits)
	optFns := make([]*ir.Function, len(ilm.Functions))
	for i, fn := range ilm.Functions {
		c := CloneFunction(fn)
		OptimizeIntra(c, ModuleInfo{}, limits)
		optFns[i] = c
	}
	caller := optFns[3]
	changed, frames, _ := InlineFunction(caller, ModuleInfo{}, func(defIdx uint32) (*ir.Function, uint32, bool, uint32, uint32, bool) {
		if !plan.Candidate[defIdx] {
			return nil, 0, false, 0, 0, false
		}
		return optFns[defIdx], uint32(len(optFns[defIdx].Locals)) + 2, plan.SingleCaller[defIdx], 0, 0, true
	}, limits)
	if !changed || frames != 3 {
		t.Fatalf("expected 3-deep inlining, got changed=%v frames=%d", changed, frames)
	}
	// Borrow caller.Sources before OptimizeIntra/compactLocals runs and verify
	// compactLocals copies on write rather than mutating a shared backing array.
	borrowed := caller.Sources
	savedA := make([]uint32, len(borrowed))
	for i := range borrowed {
		savedA[i] = borrowed[i].Wasm.A
	}
	OptimizeIntra(caller, ModuleInfo{}, limits)
	verifyIR(t, caller)
	for i := range borrowed {
		if borrowed[i].Wasm.A != savedA[i] {
			t.Fatalf("compactLocals mutated shared Sources[%d].Wasm.A: %d -> %d", i, savedA[i], borrowed[i].Wasm.A)
		}
	}
	if got := countOp(caller, 0x10); got != 0 {
		t.Fatalf("expected 0 remaining calls after 3-deep inlining, got %d", got)
	}
	if len(caller.Locals) != 2 {
		t.Fatalf("expected single-block inlined param locals compacted to 2, got %d", len(caller.Locals))
	}
}
