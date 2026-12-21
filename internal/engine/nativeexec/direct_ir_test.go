package nativeexec

import (
	"context"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/lower"
	"github.com/cpunion/wasmvm/internal/compiler/opt"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func compileDirectIRFixture(t *testing.T, def *module.Module) (*slots.Module, []DirectIRInput, []uint32, []uint32) {
	t.Helper()
	valMod, err := validate.CheckWithFeatures(def, validate.DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	irMod, err := lower.Compile(valMod, lower.DefaultLimits())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	slMod, err := slots.Compile(irMod, slots.DefaultLimits())
	if err != nil {
		t.Fatalf("slots.Compile: %v", err)
	}
	directIRs := make([]DirectIRInput, len(irMod.Functions))
	info := opt.ModuleInfo{}
	for _, im := range def.Imports {
		if im.Kind == 0 {
			info.ImportedFunctions++
		} else if im.Kind == 3 {
			info.Globals = append(info.Globals, im.Global)
		}
	}
	for _, g := range def.Globals {
		info.Globals = append(info.Globals, g.Type)
	}
	for i, fn := range irMod.Functions {
		opt.OptimizeDirectIR(fn, info, opt.DefaultLimits())
		directIRs[i] = DirectIRInput{IR: fn}
	}
	keys := valMod.TypeLabels()
	linkedSigs := make([]uint32, len(def.Functions))
	for i, fnDef := range def.Functions {
		linkedSigs[i] = keys[fnDef.Type]
	}
	return slMod, directIRs, linkedSigs, keys
}

func TestComputeDirectIRClosureGuardsAndEdgeCases(t *testing.T) {
	// Empty module fast return.
	if a, _, _, _, _, _ := computeDirectIRClosure("arm64", &slots.Module{}, &module.Module{}, nil, codegen.Config{}, 0, 0, nil, nil, true, true); a != nil {
		t.Fatal("expected nil for empty module")
	}

	// Build a module with direct call, tail call, indirect call (non-leaf target),
	// active elem expressions (ref.func + ref.null), passive elem, and global ref.func init.
	def := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}, // 0
		},
		Tables: []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 3}}},
		Globals: []module.Global{
			{Type: module.GlobalType{Value: wasm.FuncRef}, Init: module.Expr{{Op: 0xd2, A: 0}, {Op: 0x0b}}},
		},
		Elements: []module.Element{
			{Mode: module.Passive, Type: wasm.FuncRef},
			{
				Mode:   module.Active,
				Type:   wasm.FuncRef,
				Table:  0,
				Offset: module.Expr{{Op: 0x41, Bits: 0}, {Op: 0x0b}},
				Expressions: []module.Expr{
					{{Op: 0xd2, A: 0}, {Op: 0x0b}},
					{{Op: 0xd0, A: uint32(wasm.FuncRef)}, {Op: 0x0b}},
					{{Op: 0xd2, A: 1}, {Op: 0x0b}},
				},
			},
		},
		Functions: []module.Function{
			// fn 0: leaf
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x0b}}},
			// fn 1: conditional return + tail call to fn 0 (has canonical Return PC, clears noTailCalls and indirectAllLeaf)
			{Type: 0, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x04, Block: -64},
				{Op: 0x20, A: 0}, {Op: 0x12, A: 0},
				{Op: 0x0b},
				{Op: 0x41, Bits: 0}, {Op: 0x0b},
			}},
			// fn 2: indirect call (top-level only -> gets leafPrecheck)
			{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 0}, {Op: 0x11, A: 0, B: 0}, {Op: 0x0b}}},
		},
	}
	slMod, directIRs, linkedSigs, keys := compileDirectIRFixture(t, def)
	cfg := codegen.Config{
		Unmetered:        true,
		StickyCancel:     true,
		FunctionCount:    3,
		TableCount:       1,
		LinkedTypeLabels: keys,
		Globals:          []module.GlobalType{{Value: wasm.FuncRef}},
	}
	for _, arch := range []string{"arm64", "amd64"} {
		active, callees, indSigs, indAllLeaf, noTail, precheck := computeDirectIRClosure(
			arch, slMod, def, directIRs, cfg, 0, 1, linkedSigs, keys, true, true,
		)
		if len(active) != 3 || active[0] == nil || active[1] == nil || active[2] == nil {
			t.Fatalf("%s: expected all 3 active, got %v", arch, active)
		}
		if len(callees) != 3 || !callees[0].IsLeaf || callees[1].IsLeaf || noTail {
			t.Fatalf("%s: unexpected callees/noTail: %+v noTail=%v", arch, callees, noTail)
		}
		if len(indSigs) != 1 || !indSigs[0] || indAllLeaf[0] {
			t.Fatalf("%s: expected indSigs=[true] indAllLeaf=[false], got %v %v", arch, indSigs, indAllLeaf)
		}
		if len(precheck) != 3 || precheck[0] || precheck[1] || !precheck[2] {
			t.Fatalf("%s: expected precheck=[false false true], got %v", arch, precheck)
		}
		// allowLink=false rejects callers (fn 1, fn 2) and keeps only leaf fn 0.
		activeNoLink, _, _, _, _, _ := computeDirectIRClosure(
			arch, slMod, def, directIRs, cfg, 0, 1, linkedSigs, keys, false, true,
		)
		if activeNoLink[0] == nil || activeNoLink[1] != nil || activeNoLink[2] != nil {
			t.Fatalf("%s: allowLink=false unexpected active: %v", arch, activeNoLink)
		}
	}

	// Missing canonical Return PC on a returning function rejects it.
	savedCode := slMod.Functions[0].Code
	slMod.Functions[0].Code = nil
	activeNoRet, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, def, directIRs, cfg, 0, 1, linkedSigs, keys, true, true)
	if activeNoRet != nil {
		t.Fatalf("expected all functions pruned when fn 0 lacks canonical Return PC, got %v", activeNoRet)
	}
	slMod.Functions[0].Code = savedCode

	// Nil directIRs -> anyEligible=false.
	nilIRs := make([]DirectIRInput, len(directIRs))
	if a, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, def, nilIRs, cfg, 0, 1, linkedSigs, keys, true, true); a != nil {
		t.Fatal("expected nil when all directIRs are nil")
	}

	// Table purity rejection branches: imported table, exported table 0,
	// imported func in elem Functions/Expressions, non-ref.func elem expr, and table.set.
	defImpTable := *def
	defImpTable.Imports = []module.Import{{Kind: 1}}
	a1, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, &defImpTable, directIRs, cfg, 0, 1, linkedSigs, keys, true, true)
	if a1[2] != nil {
		t.Fatal("expected indirect caller pruned on imported table")
	}
	defExpTable := *def
	defExpTable.Exports = []module.Export{{Kind: 1, Index: 0}}
	a2, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, &defExpTable, directIRs, cfg, 0, 1, linkedSigs, keys, true, true)
	if a2[2] != nil {
		t.Fatal("expected indirect caller pruned on exported table 0")
	}
	defImpElemFn := *def
	defImpElemFn.Elements = []module.Element{{Mode: module.Active, Table: 0, Functions: []uint32{0}}}
	a3, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, &defImpElemFn, directIRs, cfg, 1, 1, linkedSigs, keys, true, true)
	if a3 != nil && a3[2] != nil {
		t.Fatal("expected indirect caller pruned on imported elem function")
	}
	defBadExpr := *def
	defBadExpr.Elements = []module.Element{{Mode: module.Active, Table: 0, Expressions: []module.Expr{{{Op: 0x23, A: 0}}}}}
	a4, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, &defBadExpr, directIRs, cfg, 0, 1, linkedSigs, keys, true, true)
	if a4[2] != nil {
		t.Fatal("expected indirect caller pruned on non-const elem expr")
	}
	defImpSig := *def
	defImpSig.Imports = []module.Import{{Kind: 0, Type: 0}}
	a5, _, _, _, _, _ := computeDirectIRClosure("arm64", slMod, &defImpSig, directIRs, cfg, 0, 1, linkedSigs, keys, true, true)
	if a5[2] != nil {
		t.Fatal("expected indirect caller pruned on imported matching signature")
	}
	slModMut := *slMod
	slModMut.Functions = append([]*slots.Function(nil), slMod.Functions...)
	mutFn := *slMod.Functions[0]
	mutFn.Code = append(append([]slots.Instruction(nil), mutFn.Code...), slots.Instruction{Op: 0x26})
	slModMut.Functions[0] = &mutFn
	a6, _, _, _, _, _ := computeDirectIRClosure("arm64", &slModMut, def, directIRs, cfg, 0, 1, linkedSigs, keys, true, true)
	if a6[2] != nil {
		t.Fatal("expected indirect caller pruned on table.set")
	}

	// DirectIRPublished nil/out-of-bounds checks and CompileWithIR end-to-end.
	var nilMod *Module
	if nilMod.DirectIRPublished(0) {
		t.Fatal("nil Module.DirectIRPublished must return false")
	}
	if !native.Available {
		return
	}
	compiled, err := CompileWithIR(context.Background(), slMod, directIRs, codegen.DefaultLimits())
	if err != nil {
		t.Fatalf("CompileWithIR: %v", err)
	}
	defer compiled.Close()
	if !compiled.DirectIRPublished(0) || !compiled.DirectIRPublished(2) || compiled.DirectIRPublished(-1) || compiled.DirectIRPublished(99) {
		t.Fatalf("unexpected DirectIRPublished states: 0=%v 2=%v", compiled.DirectIRPublished(0), compiled.DirectIRPublished(2))
	}
	// Tight code budget triggers fallback retry path cleanly.
	tight := codegen.DefaultLimits()
	tight.MaxCodeBytes = 16
	if _, err := CompileWithIR(context.Background(), slMod, directIRs, tight); err == nil {
		t.Fatal("expected ErrLimit for 16-byte code budget")
	}
}
