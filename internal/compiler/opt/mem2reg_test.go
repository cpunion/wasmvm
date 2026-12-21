package opt

import (
	"os"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/lower"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/internal/engine/execute"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func runIRParity(t *testing.T, def *module.Module, args []value.Value, want uint64) {
	t.Helper()
	valMod, err := validate.CheckWithFeatures(def, validate.DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	irMod, err := lower.Compile(valMod, lower.DefaultLimits())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	info := ModuleInfo{}
	for _, g := range def.Globals {
		info.Globals = append(info.Globals, g.Type)
	}
	for i, fn := range irMod.Functions {
		promoted := OptimizeDirectIR(fn, info, DefaultLimits())
		if err := ir.Verify(fn, 10<<20); err != nil {
			t.Fatalf("fn %d failed ir.Verify after OptimizeDirectIR (promoted=%v): %v", i, promoted, err)
		}
		// Verify zero local.set/local.tee and zero non-entry local.get remain.
		for bi, blk := range fn.Blocks {
			for _, op := range blk.Ops {
				w := fn.Sources[op.Source].Wasm
				if w.Op == 0x21 || w.Op == 0x22 {
					t.Fatalf("fn %d block %d still has local write op %#x", i, bi, w.Op)
				}
				if w.Op == 0x20 && bi != 0 {
					t.Fatalf("fn %d non-entry block %d still has local.get", i, bi)
				}
			}
		}
	}
	slMod, err := slots.Compile(irMod, slots.DefaultLimits())
	if err != nil {
		t.Fatalf("slots.Compile: %v", err)
	}
	st := state.New(state.DefaultLimits())
	defer st.Close()
	inst, err := st.Allocate(slMod, nil)
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	ex := execute.New(st, nil, execute.Config{Limits: execute.DefaultLimits()})
	defer ex.Close()
	if err := ex.Start(inst.Functions[0], args); err != nil {
		t.Fatalf("start: %v", err)
	}
	if status := ex.Run(); status != execute.Done {
		t.Fatalf("run status=%v err=%v", status, ex.Err())
	}
	if got := ex.Results(); len(got) != 1 || got[0].Lo != want {
		t.Fatalf("result got=%v want=%d", got, want)
	}
}

func TestPromoteLocalsToSSALoopsDiamondsAndBrTable(t *testing.T) {
	// Loop with mutable locals + diamond if/else + local.tee + zero-initialized local.
	def := &module.Module{
		Types: []module.FuncType{{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}},
		Functions: []module.Function{{
			Type: 0,
			Locals: []module.Local{
				{Count: 3, Type: wasm.I32}, // 1=i, 2=sum, 3=tmp
			},
			Body: module.Expr{
				{Op: 0x03, Block: -64},                            // loop
				{Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x71}, // i & 1
				{Op: 0x04, Block: -64},                                           // if
				{Op: 0x20, A: 2}, {Op: 0x20, A: 1}, {Op: 0x6a}, {Op: 0x21, A: 2}, // sum += i
				{Op: 0x05},                                                                                        // else
				{Op: 0x20, A: 2}, {Op: 0x20, A: 1}, {Op: 0x41, Bits: 2}, {Op: 0x6c}, {Op: 0x6a}, {Op: 0x21, A: 2}, // sum += i*2
				{Op: 0x0b},                                                          // end if
				{Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 1}, // i = i + 1
				{Op: 0x20, A: 0}, {Op: 0x48}, {Op: 0x0d, A: 0}, // br_if 0 (i < n)
				{Op: 0x0b}, // end loop
				{Op: 0x20, A: 2},
				{Op: 0x0b},
			},
		}},
	}
	// n = 10: even i (0,2,4,6,8 -> 20)*2 = 40; odd i (1,3,5,7,9 -> 25); sum = 65.
	runIRParity(t, def, []value.Value{{Lo: 10}}, 65)

	// br_table with local updates and float locals (f64).
	def2 := &module.Module{
		Types: []module.FuncType{{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}},
		Functions: []module.Function{{
			Type: 0,
			Locals: []module.Local{
				{Count: 1, Type: wasm.I32},
				{Count: 1, Type: wasm.I64},
				{Count: 1, Type: wasm.F32},
				{Count: 1, Type: wasm.F64},
			},
			Body: module.Expr{
				{Op: 0x02, Block: -64}, // block $done
				{Op: 0x02, Block: -64}, // block $c1
				{Op: 0x02, Block: -64}, // block $c0
				{Op: 0x20, A: 0},
				{Op: 0x0e, Labels: []uint32{0, 1}, A: 2}, // br_table 0 1 2
				{Op: 0x0b},
				{Op: 0x41, Bits: 11}, {Op: 0x21, A: 1}, {Op: 0x0c, A: 1},
				{Op: 0x0b},
				{Op: 0x41, Bits: 22}, {Op: 0x21, A: 1}, {Op: 0x0c, A: 0},
				{Op: 0x0b},
				{Op: 0x20, A: 1}, {Op: 0x20, A: 2}, {Op: 0xa7}, {Op: 0x6a},
				{Op: 0x20, A: 3}, {Op: 0xbc}, {Op: 0x6a},
				{Op: 0x20, A: 4}, {Op: 0xbd}, {Op: 0xa7}, {Op: 0x6a},
				{Op: 0x0b},
			},
		}},
	}
	runIRParity(t, def2, []value.Value{{Lo: 0}}, 11)
	runIRParity(t, def2, []value.Value{{Lo: 1}}, 22)
	runIRParity(t, def2, []value.Value{{Lo: 9}}, 0)
}

func TestPromoteLocalsToSSAFailClosedGuards(t *testing.T) {
	if PromoteLocalsToSSA(nil, DefaultLimits()) {
		t.Fatal("expected nil to fail closed")
	}
	if OptimizeDirectIR(nil, ModuleInfo{}, DefaultLimits()) {
		t.Fatal("expected nil OptimizeDirectIR to return false")
	}
	// Non-promotable reference local leaves function untouched.
	f := &ir.Function{
		Locals: []wasm.ValueType{wasm.FuncRef},
		Blocks: []ir.Block{{Term: ir.Terminator{Kind: ir.Return}}},
	}
	if PromoteLocalsToSSA(f, DefaultLimits()) {
		t.Fatal("expected ref-only local function to return false")
	}
	// Function with Handlers fails closed.
	fH := &ir.Function{
		Locals:   []wasm.ValueType{wasm.I32},
		Handlers: []ir.Handler{{}},
		Blocks:   []ir.Block{{Term: ir.Terminator{Kind: ir.Return}}},
	}
	if PromoteLocalsToSSA(fH, DefaultLimits()) {
		t.Fatal("expected handler function to fail closed")
	}
	// Zero budget fails closed.
	fZ := &ir.Function{
		Locals: []wasm.ValueType{wasm.I32},
		Blocks: []ir.Block{{Term: ir.Terminator{Kind: ir.Return}}},
	}
	if PromoteLocalsToSSA(fZ, Limits{MaxWork: 0}) {
		t.Fatal("expected 0 budget to fail closed")
	}
}

func TestDevirtualizeStaticTable0AndUnroll(t *testing.T) {
	raw, err := os.ReadFile("../../../benchmarks/native/runtime-fixtures/indirect-calls.wasm")
	if err != nil {
		t.Fatal(err)
	}
	def, err := decode.Decode(raw, decode.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	v, err := validate.Check(def, validate.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t0 := StaticTable0(def, 0)
	t.Logf("StaticTable0(indirect-calls.wasm) = %v (tables=%d, elems=%d)", t0, len(def.Tables), len(def.Elements))
	if len(t0) != 2 || t0[0] != 0 || t0[1] != 1 {
		t.Fatalf("unexpected StaticTable0: %v", t0)
	}
	irMod, err := lower.Compile(v, lower.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	typeKeys := v.TypeLabels()
	funcTypeKeys := make([]uint32, len(def.Functions))
	for i, fnDef := range def.Functions {
		funcTypeKeys[i] = typeKeys[fnDef.Type]
	}
	caller := irMod.Functions[2]
	changed := DevirtualizeStaticTable0(caller, t0, funcTypeKeys, typeKeys)
	t.Logf("DevirtualizeStaticTable0 changed=%v blocks=%d", changed, len(caller.Blocks))
	if !changed {
		t.Fatal("expected DevirtualizeStaticTable0 to transform indirect-calls")
	}
	if err := ir.Verify(caller, 100<<20); err != nil {
		t.Fatalf("ir.Verify after DevirtualizeStaticTable0: %v", err)
	}
	getCallee := func(defIdx uint32) (*ir.Function, uint32, bool, uint32, uint32, bool) {
		if defIdx < 2 {
			return irMod.Functions[defIdx], 4, false, 0, 0, true
		}
		return nil, 0, false, 0, 0, false
	}
	inlChanged, frames, slotsUsed := InlineFunction(caller, ModuleInfo{}, getCallee, DefaultLimits())
	t.Logf("InlineFunction changed=%v frames=%d slots=%d blocks=%d vals=%d", inlChanged, frames, slotsUsed, len(caller.Blocks), len(caller.Values))
	if err := ir.Verify(caller, 100<<20); err != nil {
		for bi, b := range caller.Blocks {
			t.Logf("B%d params=%v ops=%d term=%v edges=%v", bi, b.Params, len(b.Ops), b.Term.Kind, b.Term.Edges)
			for oi, o := range b.Ops {
				t.Logf("  op%d (wasm=0x%x) args=%v res=%v", oi, caller.Sources[o.Source].Wasm.Op, o.Args, o.Results)
			}
		}
		t.Fatalf("ir.Verify right after InlineFunction: %v", err)
	}
	PromoteLocalsToSSA(caller, DefaultLimits())
	if err := ir.Verify(caller, 100<<20); err != nil {
		for bi, b := range caller.Blocks {
			t.Logf("B%d params=%v ops=%d term=%v edges=%v", bi, b.Params, len(b.Ops), b.Term.Kind, b.Term.Edges)
			for oi, o := range b.Ops {
				t.Logf("  op%d (wasm=0x%x) args=%v res=%v", oi, caller.Sources[o.Source].Wasm.Op, o.Args, o.Results)
			}
		}
		t.Fatalf("ir.Verify right after PromoteLocalsToSSA: %v", err)
	}
	OptimizeDirectIR(caller, ModuleInfo{}, DefaultLimits())
	if err := ir.Verify(caller, 100<<20); err != nil {
		t.Fatalf("ir.Verify after Inline+OptimizeDirectIR: %v", err)
	}
	prevSources := len(caller.Sources)
	TrimDirectIRSources(caller)
	if len(caller.Sources) > prevSources || len(caller.Sources) == 0 {
		t.Fatalf("unexpected trimmed source count: %d (was %d)", len(caller.Sources), prevSources)
	}
	for i, s := range caller.Sources {
		if len(s.Inputs) != 0 || len(s.Outputs) != 0 {
			t.Fatalf("source %d still has Inputs/Outputs after TrimDirectIRSources", i)
		}
	}
	for bi, blk := range caller.Blocks {
		for oi, op := range blk.Ops {
			if int(op.Source) >= len(caller.Sources) {
				t.Fatalf("block %d op %d source %d out of range %d", bi, oi, op.Source, len(caller.Sources))
			}
		}
		if int(blk.Term.Source) >= len(caller.Sources) {
			t.Fatalf("block %d term source %d out of range %d", bi, blk.Term.Source, len(caller.Sources))
		}
	}
	TrimDirectIRSources(nil)
	TrimDirectIRSources(&ir.Function{})
}

func TestStaticTable0EdgeCases(t *testing.T) {
	if StaticTable0(nil, 0) != nil {
		t.Fatal("expected nil for nil module")
	}
	if StaticTable0(&module.Module{}, 0) != nil {
		t.Fatal("expected nil for empty tables")
	}
	// Imported table 0 rejected.
	if StaticTable0(&module.Module{
		Imports: []module.Import{{Kind: 1}},
		Tables:  []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
	}, 0) != nil {
		t.Fatal("expected nil for imported table")
	}
	// Exported table 0 rejected.
	if StaticTable0(&module.Module{
		Tables:  []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
		Exports: []module.Export{{Kind: 1, Index: 0}},
	}, 0) != nil {
		t.Fatal("expected nil for exported table 0")
	}
	// Table size > 8 rejected.
	if StaticTable0(&module.Module{
		Tables: []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 9}}},
	}, 0) != nil {
		t.Fatal("expected nil for table min > 8")
	}
	// Table mutation rejected.
	if StaticTable0(&module.Module{
		Tables:    []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
		Functions: []module.Function{{Body: module.Expr{{Op: 0x26, A: 0}}}},
	}, 0) != nil {
		t.Fatal("expected nil when table.set present")
	}
	// Active elem using Expressions with ref.func (with trailing 0x0b), ref.null, and passive elem skipped.
	def := &module.Module{
		Imports: []module.Import{{Kind: 0, Type: 0}},
		Tables:  []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 3}}},
		Elements: []module.Element{
			{Mode: module.Passive},
			{
				Mode:   module.Active,
				Table:  0,
				Offset: module.Expr{{Op: 0x41, Bits: 0}, {Op: 0x0b}},
				Expressions: []module.Expr{
					{{Op: 0xd2, A: 1}, {Op: 0x0b}},
					{{Op: 0xd0}},
				},
			},
		},
	}
	got := StaticTable0(def, 0)
	if len(got) != 3 || got[0] != 1 || got[1] != -1 || got[2] != -1 {
		t.Fatalf("unexpected StaticTable0 expressions result: %v", got)
	}
	// Imported function inside elem rejected (Functions and Expressions).
	defImpFn := &module.Module{
		Imports:  []module.Import{{Kind: 0, Type: 0}},
		Tables:   []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
		Elements: []module.Element{{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 0}}, Functions: []uint32{0}}},
	}
	if StaticTable0(defImpFn, 0) != nil {
		t.Fatal("expected nil for imported func in elem Functions")
	}
	defImpExpr := &module.Module{
		Imports:  []module.Import{{Kind: 0, Type: 0}},
		Tables:   []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
		Elements: []module.Element{{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 0}}, Expressions: []module.Expr{{{Op: 0xd2, A: 0}}}}},
	}
	if StaticTable0(defImpExpr, 0) != nil {
		t.Fatal("expected nil for imported func in elem Expressions")
	}
	// Out-of-bounds offset or non-const offset or unsupported elem expr rejected.
	for _, el := range []module.Element{
		{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x23, A: 0}}, Functions: []uint32{0}},
		{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 5}}, Functions: []uint32{0}},
		{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 5}}, Expressions: []module.Expr{{{Op: 0xd0}}}},
		{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 0}}, Expressions: []module.Expr{{{Op: 0x23, A: 0}}}},
	} {
		m := &module.Module{
			Tables:   []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
			Elements: []module.Element{el},
		}
		if StaticTable0(m, 0) != nil {
			t.Fatalf("expected nil for elem %+v", el)
		}
	}
}

func TestPrecheckDirectIRModule(t *testing.T) {
	if c, ok := PrecheckDirectIRModule("wasm", &module.Module{Functions: []module.Function{{}}}, 0, 0, nil, nil); ok || c != nil {
		t.Fatal("expected unsupported arch to return nil, false")
	}
	if c, ok := PrecheckDirectIRModule("arm64", &module.Module{}, 0, 0, nil, nil); ok || c != nil {
		t.Fatal("expected empty module to return nil, false")
	}

	// Synthetic module exercising scalar/non-scalar sigs, locals, globals, memory,
	// direct/tail calls, indirect closure, and fail-closed propagation.
	types := []module.FuncType{
		{Params: []wasm.ValueType{wasm.I32, wasm.F64}, Results: []wasm.ValueType{wasm.I32, wasm.F32}},                     // 0: valid scalar
		{Params: []wasm.ValueType{wasm.FuncRef}, Results: nil},                                                            // 1: non-scalar param
		{Params: nil, Results: []wasm.ValueType{wasm.ExternRef}},                                                          // 2: non-scalar result
		{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}}, // 3: 5 int params (ok arm64, >4 amd64)
		{Params: make([]wasm.ValueType, 65), Results: nil},                                                                // 4: >64 params
	}
	labels := []uint32{0, 1, 2, 3, 4}
	globals := []module.GlobalType{
		{Value: wasm.I32, Mutable: true},
		{Value: wasm.FuncRef},
	}
	def := &module.Module{
		Types:   types,
		Imports: []module.Import{{Kind: 0, Type: 1}}, // func 0 = imported (sig 1)
		Tables:  []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 2}}},
		Elements: []module.Element{
			{Mode: module.Passive},
			{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 0}}, Functions: []uint32{1}},
			{Mode: module.Active, Table: 0, Offset: module.Expr{{Op: 0x41, Bits: 1}}, Expressions: []module.Expr{{{Op: 0xd2, A: 1}}}},
		},
		Functions: []module.Function{
			// defIdx 0 (fnIdx 1): clean leaf with scalar ops, global, mem0, memory.size, trunc_sat
			{Type: 0, Locals: []module.Local{{Count: 2, Type: wasm.I64}}, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x23, A: 0}, {Op: 0x28, Memory: 0}, {Op: 0x3f, A: 0}, {Op: 0xfc0000}, {Op: 0x0b},
			}},
			// defIdx 1 (fnIdx 2): direct call to fnIdx 1 + indirect call to sig 0 -> closed!
			{Type: 0, Body: module.Expr{{Op: 0x10, A: 1}, {Op: 0x11, A: 0, B: 0}, {Op: 0x0b}}},
			// defIdx 2 (fnIdx 3): calls imported fnIdx 0 -> rejected; also has sig 3
			{Type: 3, Body: module.Expr{{Op: 0x10, A: 0}, {Op: 0x0b}}},
			// defIdx 3 (fnIdx 4): calls defIdx 2 (rejected) -> pruned by closure!
			{Type: 0, Body: module.Expr{{Op: 0x12, A: 3}, {Op: 0x0b}}},
			// defIdx 4 (fnIdx 5): non-scalar param -> rejected
			{Type: 1, Body: module.Expr{{Op: 0x0b}}},
			// defIdx 5 (fnIdx 6): non-scalar result -> rejected
			{Type: 2, Body: module.Expr{{Op: 0x0b}}},
			// defIdx 6 (fnIdx 7): >512 locals -> rejected
			{Type: 0, Locals: []module.Local{{Count: 513, Type: wasm.I32}}, Body: module.Expr{{Op: 0x0b}}},
			// defIdx 7 (fnIdx 8): non-scalar global -> rejected
			{Type: 3, Body: module.Expr{{Op: 0x23, A: 1}, {Op: 0x0b}}},
			// defIdx 8 (fnIdx 9): non-zero memory load -> rejected
			{Type: 3, Body: module.Expr{{Op: 0x28, Memory: 1}, {Op: 0x0b}}},
			// defIdx 9 (fnIdx 10): memory.size mem 1 -> rejected
			{Type: 3, Body: module.Expr{{Op: 0x3f, A: 1}, {Op: 0x0b}}},
			// defIdx 10 (fnIdx 11): indirect call on table 1 -> rejected
			{Type: 3, Body: module.Expr{{Op: 0x11, A: 0, B: 1}, {Op: 0x0b}}},
			// defIdx 11 (fnIdx 12): memory.grow (unsupported op) -> rejected
			{Type: 3, Body: module.Expr{{Op: 0x40}, {Op: 0x0b}}},
			// defIdx 12 (fnIdx 13): >64 params -> rejected
			{Type: 4, Body: module.Expr{{Op: 0x0b}}},
			// defIdx 13 (fnIdx 14): 5 int params clean -> closed on arm64, rejected on amd64
			{Type: 3, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x0b}}},
		},
	}
	closedA64, okA64 := PrecheckDirectIRModule("arm64", def, 1, 0, labels, globals)
	if !okA64 || !closedA64[0] || !closedA64[13] || closedA64[3] {
		t.Fatalf("unexpected arm64 precheck: ok=%v closed=%v", okA64, closedA64)
	}
	// Because defIdx 3 (sig 0) is rejected, indirect sig 0 is NOT closed -> defIdx 1 is pruned!
	if closedA64[1] {
		t.Fatalf("expected defIdx 1 to be pruned when another sig-0 fn is rejected: %v", closedA64)
	}
	closedX64, okX64 := PrecheckDirectIRModule("amd64", def, 1, 0, labels, globals)
	if !okX64 || !closedX64[0] || closedX64[13] {
		t.Fatalf("unexpected amd64 precheck (5-param should be rejected): ok=%v closed=%v", okX64, closedX64)
	}

	// Imported table, exported table 0, table mutation, and imported elem functions force table0Pure=false.
	defTableMut := &module.Module{
		Types:    []module.FuncType{{Results: []wasm.ValueType{wasm.I32}}},
		Imports:  []module.Import{{Kind: 0, Type: 0}, {Kind: 1}},
		Tables:   []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 1}}},
		Exports:  []module.Export{{Kind: 1, Index: 0}},
		Elements: []module.Element{{Mode: module.Active, Table: 0, Functions: []uint32{0}, Expressions: []module.Expr{{{Op: 0xd2, A: 0}}}}},
		Functions: []module.Function{
			{Type: 0, Body: module.Expr{{Op: 0x26, A: 0}, {Op: 0x11, A: 0, B: 0}, {Op: 0x0b}}},
		},
	}
	if c, ok := PrecheckDirectIRModule("arm64", defTableMut, 1, 0, []uint32{0}, nil); ok || c != nil {
		t.Fatalf("expected rejected module to return nil, false: ok=%v c=%v", ok, c)
	}

	// Lazy RawBody streaming path on real WASI binary (fd_readdir.wasm).
	raw, err := os.ReadFile("../../../artifacts/preview1/fixtures/rust/fd_readdir.wasm")
	if err != nil {
		t.Fatal(err)
	}
	lazyDef, err := decode.DecodeIndexedWithFeatures(raw, decode.DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatal(err)
	}
	valMod, err := validate.CheckWithFeatures(lazyDef, validate.DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatal(err)
	}
	var impFns uint32
	var globs []module.GlobalType
	for _, im := range lazyDef.Imports {
		if im.Kind == 0 {
			impFns++
		} else if im.Kind == 3 {
			globs = append(globs, im.Global)
		}
	}
	for _, g := range lazyDef.Globals {
		globs = append(globs, g.Type)
	}
	closedWASI, okWASI := PrecheckDirectIRModule("arm64", lazyDef, impFns, wasm.Core3Features, valMod.TypeLabels(), globs)
	if !okWASI || len(closedWASI) != len(lazyDef.Functions) {
		t.Fatalf("expected partial Direct-IR closure on fd_readdir.wasm: ok=%v len=%d", okWASI, len(closedWASI))
	}
	closedCnt := 0
	for _, c := range closedWASI {
		if c {
			closedCnt++
		}
	}
	if closedCnt == 0 || closedCnt == len(lazyDef.Functions) {
		t.Fatalf("expected strict subset closed on WASI binary, got %d/%d", closedCnt, len(lazyDef.Functions))
	}
}
