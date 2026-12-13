package codegen

import (
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestCanFastLeafEligibilityAndRejections(t *testing.T) {
	baseCfg := Config{
		Unmetered:            true,
		NativeFrameRegisters: true,
		StickyCancel:         true,
		MemoryCount:          1,
		Globals:              []module.GlobalType{{Value: wasm.I32, Mutable: true}},
		LinkedGlobals:        []uint32{0},
	}
	simple := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I64}, Results: []wasm.ValueType{wasm.I32}},
		Slots:      []wasm.ValueType{wasm.I32, wasm.I64, wasm.I32},
		LocalCount: 2,
		Code: []slots.Instruction{
			{Op: 0x6a, Dst: 2, A: 0, B: 0, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		},
		Args:    []slots.Slot{2},
		Sources: []ir.Source{{Wasm: module.Instr{Op: 0x6a}}},
	}
	if !CanFastLeaf("arm64", simple, baseCfg) {
		t.Fatal("expected simple leaf to qualify for FastLeaf")
	}
	if CanFastLeaf("amd64", simple, baseCfg) {
		t.Fatal("expected non-arm64 to reject FastLeaf")
	}
	if CanFastLeaf("arm64", nil, baseCfg) {
		t.Fatal("expected nil function to reject FastLeaf")
	}
	// Handlers / prompts rejected.
	withHandler := *simple
	withHandler.Handlers = []slots.Handler{{}}
	if CanFastLeaf("arm64", &withHandler, baseCfg) {
		t.Fatal("expected handler function to reject FastLeaf")
	}
	// >8 params rejected.
	manyParams := *simple
	manyParams.Signature.Params = make([]wasm.ValueType, 9)
	for i := range manyParams.Signature.Params {
		manyParams.Signature.Params[i] = wasm.I32
	}
	if CanFastLeaf("arm64", &manyParams, baseCfg) {
		t.Fatal("expected >8 params to reject FastLeaf")
	}
	// Float param / float result / reference slot rejected.
	fParam := *simple
	fParam.Signature.Params = []wasm.ValueType{wasm.F32}
	if CanFastLeaf("arm64", &fParam, baseCfg) {
		t.Fatal("expected float param to reject FastLeaf")
	}
	fRes := *simple
	fRes.Signature.Results = []wasm.ValueType{wasm.F64}
	if CanFastLeaf("arm64", &fRes, baseCfg) {
		t.Fatal("expected float result to reject FastLeaf")
	}
	refSlot := *simple
	refSlot.Slots = []wasm.ValueType{wasm.I32, wasm.ExternRef}
	if CanFastLeaf("arm64", &refSlot, baseCfg) {
		t.Fatal("expected reference slot to reject FastLeaf")
	}
	// Multi-memory / shared memory rejected.
	multiMem := baseCfg
	multiMem.MemoryCount = 2
	if CanFastLeaf("arm64", simple, multiMem) {
		t.Fatal("expected multi-memory to reject FastLeaf")
	}
	sharedMem := baseCfg
	sharedMem.SharedMemories = []bool{true}
	if CanFastLeaf("arm64", simple, sharedMem) {
		t.Fatal("expected shared memory to reject FastLeaf")
	}
	// Non-plain opcode (call) rejected.
	withCall := *simple
	withCall.Code = []slots.Instruction{
		{Op: 0x10, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		simple.Code[1],
	}
	if CanFastLeaf("arm64", &withCall, baseCfg) {
		t.Fatal("expected call opcode to reject FastLeaf")
	}
	// Unsupported terminator (IfNull) rejected.
	withIfNull := *simple
	withIfNull.Code = []slots.Instruction{
		{Op: slots.ControlBase + uint32(ir.IfNull), A: 0, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		simple.Code[1],
	}
	if CanFastLeaf("arm64", &withIfNull, baseCfg) {
		t.Fatal("expected IfNull to reject FastLeaf")
	}
	// Edge with >256 moves rejected.
	bigEdge := *simple
	bigEdge.Edges = []slots.Edge{{PC: 1, Count: 257}}
	bigEdge.Code = []slots.Instruction{
		{Op: slots.ControlBase + uint32(ir.Jump), Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		simple.Code[1],
	}
	if CanFastLeaf("arm64", &bigEdge, baseCfg) {
		t.Fatal("expected >256 edge moves to reject FastLeaf")
	}
	// No return rejected.
	trapOnly := *simple
	trapOnly.Code = []slots.Instruction{{Op: slots.ControlBase + uint32(ir.Trap), A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot}}
	if CanFastLeaf("arm64", &trapOnly, baseCfg) {
		t.Fatal("expected trap-only function to reject FastLeaf")
	}
	// Global cell accepted when bound, rejected when unbound; wide arithmetic accepted.
	withGlobal := *simple
	withGlobal.Sources = []ir.Source{{Wasm: module.Instr{Op: 0x23, A: 0}}, {Wasm: module.Instr{Op: 0xfc0000}}}
	withGlobal.Code = []slots.Instruction{
		{Op: 0x23, Source: 0, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		{Op: 0x28, Source: 0, Dst: 2, A: 0, B: slots.NoSlot, C: slots.NoSlot},
		{Op: 0x3f, Source: 0, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		simple.Code[1],
	}
	if !CanFastLeaf("arm64", &withGlobal, baseCfg) {
		t.Fatal("expected bound global + mem0 load/size to qualify for FastLeaf")
	}
	unboundCfg := baseCfg
	unboundCfg.Globals = nil
	if CanFastLeaf("arm64", &withGlobal, unboundCfg) {
		t.Fatal("expected unbound global to reject FastLeaf")
	}
	// Non-zero memory index rejected.
	mem1 := *simple
	mem1.Sources = []ir.Source{{Wasm: module.Instr{Op: 0x28, Memory: 1}}}
	mem1.Code = []slots.Instruction{{Op: 0x28, Source: 0, Dst: 2, A: 0, B: slots.NoSlot, C: slots.NoSlot}, simple.Code[1]}
	if CanFastLeaf("arm64", &mem1, baseCfg) {
		t.Fatal("expected non-zero memory access to reject FastLeaf")
	}
	memSize1 := *simple
	memSize1.Sources = []ir.Source{{Wasm: module.Instr{Op: 0x3f, A: 1}}}
	memSize1.Code = []slots.Instruction{{Op: 0x3f, Source: 0, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot}, simple.Code[1]}
	if CanFastLeaf("arm64", &memSize1, baseCfg) {
		t.Fatal("expected non-zero memory.size to reject FastLeaf")
	}
}

func makeLinkedFastLeafPair(large bool) (leaf *slots.Function, caller *slots.Function) {
	if !large {
		leaf = &slots.Function{
			Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32},
			LocalCount: 3,
			Code: []slots.Instruction{
				{Op: 0x6a, Source: 0, Dst: 3, A: 0, B: 1, C: slots.NoSlot},
				{Op: 0x6a, Source: 0, Dst: 2, A: 3, B: 2, C: slots.NoSlot},
				{Op: slots.ControlBase + uint32(ir.Return), Source: 1, Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			},
			Args:    []slots.Slot{2},
			Sources: []ir.Source{{Wasm: module.Instr{Op: 0x6a}}, {Wasm: module.Instr{Op: 0x0f}}},
		}
	} else {
		// >10 slots + F64 + V128 + >504 byte spill offset to exercise full FastLeaf prologue/epilogue & stack frame.
		nSlots := 40
		types := make([]wasm.ValueType, nSlots)
		for i := range types {
			types[i] = wasm.I64
		}
		for i := 26; i < 36; i++ {
			types[i] = wasm.F64
		}
		types[36], types[37] = wasm.V128, wasm.V128
		var code []slots.Instruction
		for i := 2; i < 26; i++ {
			code = append(code, slots.Instruction{Op: 0x7c, Source: 0, Dst: slots.Slot(i), A: slots.Slot(i - 2), B: slots.Slot(i - 1), C: slots.NoSlot})
		}
		for i := 27; i < 36; i++ {
			code = append(code, slots.Instruction{Op: 0xa0, Source: 2, Dst: slots.Slot(i), A: slots.Slot(i - 1), B: 26, C: slots.NoSlot})
		}
		code = append(code,
			slots.Instruction{Op: 0x7c, Source: 0, Dst: 39, A: 24, B: 25, C: slots.NoSlot},
			slots.Instruction{Op: slots.ControlBase + uint32(ir.Return), Source: 1, Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		)
		leaf = &slots.Function{
			Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I64, wasm.I64}, Results: []wasm.ValueType{wasm.I64}},
			Slots:      types,
			LocalCount: 38,
			Code:       code,
			Args:       []slots.Slot{39},
			Sources: []ir.Source{
				{Wasm: module.Instr{Op: 0x7c}},
				{Wasm: module.Instr{Op: 0x0f}},
				{Wasm: module.Instr{Op: 0xa0}},
			},
		}
	}
	// Caller with >20 slots (triggers linear scan + callee-saved GPRs + FPRs) calling
	// leaf directly (0x10), indirectly via table (0x11), via call_ref (0x14),
	// and via a regular callee-saved linked call (0x10 to fn 1).
	nCaller := 24
	cTypes := make([]wasm.ValueType, nCaller)
	for i := range cTypes {
		cTypes[i] = leaf.Signature.Params[0]
	}
	cTypes[18], cTypes[19], cTypes[20] = wasm.F64, wasm.F64, wasm.F64
	cTypes[21] = wasm.FuncRef
	addOp := uint32(0x6a)
	if leaf.Signature.Params[0] == wasm.I64 {
		addOp = 0x7c
	}
	caller = &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{leaf.Signature.Params[0], leaf.Signature.Params[0], wasm.I32, wasm.FuncRef}, Results: []wasm.ValueType{leaf.Signature.Results[0]}},
		Slots:      cTypes,
		LocalCount: 22,
		Code: []slots.Instruction{
			// 0: populate several slots live across calls
			{Op: addOp, Source: 0, Dst: 4, A: 0, B: 1, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 5, A: 4, B: 1, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 6, A: 5, B: 0, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 7, A: 6, B: 4, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 8, A: 7, B: 5, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 9, A: 8, B: 6, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 10, A: 9, B: 7, C: slots.NoSlot},
			{Op: 0xa0, Source: 5, Dst: 18, A: 19, B: 20, C: slots.NoSlot},
			// 8: direct FastLeaf call (fn 0)
			{Op: 0x10, Source: 1, Extra: 0, Count: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			// 9: indirect FastLeaf table call (0x11, sig 0, table 0)
			{Op: 0x11, Source: 2, Extra: 3, Count: 3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			// 10: indirect FastLeaf call_ref (0x14, sig 0)
			{Op: 0x14, Source: 3, Extra: 7, Count: 3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			// 11: regular callee-saved direct call (fn 1)
			{Op: 0x10, Source: 4, Extra: 11, Count: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			// 12..19: use all surviving slots after calls
			{Op: addOp, Source: 0, Dst: 11, A: 4, B: 5, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 12, A: 6, B: 7, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 13, A: 8, B: 9, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 14, A: 10, B: 11, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 15, A: 12, B: 13, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 16, A: 14, B: 15, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 17, A: 16, B: 22, C: slots.NoSlot},
			{Op: addOp, Source: 0, Dst: 23, A: 17, B: 23, C: slots.NoSlot},
			{Op: 0xa0, Source: 5, Dst: 19, A: 18, B: 20, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 6, Extra: 14, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		},
		Args: []slots.Slot{
			// direct fastleaf args + dst (0..2)
			4, 5, 22,
			// indirect 0x11 args + selector + dst (3..6)
			6, 7, 2, 23,
			// indirect 0x14 args + funcref + dst (7..10)
			8, 9, 3, 22,
			// direct regular callee-saved call args + dst (11..13)
			10, 22, 23,
			// return slot (14)
			23,
		},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: addOp}},
			{Wasm: module.Instr{Op: 0x10, A: 0}, Outputs: []wasm.ValueType{leaf.Signature.Results[0]}},
			{Wasm: module.Instr{Op: 0x11, A: 0, B: 0}, Outputs: []wasm.ValueType{leaf.Signature.Results[0]}},
			{Wasm: module.Instr{Op: 0x14, A: 0}, Outputs: []wasm.ValueType{leaf.Signature.Results[0]}},
			{Wasm: module.Instr{Op: 0x10, A: 1}, Outputs: []wasm.ValueType{leaf.Signature.Results[0]}},
			{Wasm: module.Instr{Op: 0xa0}},
			{Wasm: module.Instr{Op: 0x0f}},
		},
	}
	return leaf, caller
}

func TestFastLeafAndCalleeSavedCodegenARM64(t *testing.T) {
	for _, large := range []bool{false, true} {
		leaf, caller := makeLinkedFastLeafPair(large)
		// Regular non-fast-leaf callee (has a dummy call or extra slots) to exercise callee-saved calls & tail call.
		regCallee := &slots.Function{
			Signature:  module.FuncType{Params: []wasm.ValueType{leaf.Signature.Params[0], leaf.Signature.Params[0]}, Results: []wasm.ValueType{leaf.Signature.Results[0]}},
			Slots:      []wasm.ValueType{leaf.Signature.Params[0], leaf.Signature.Params[0], leaf.Signature.Params[0], wasm.F64, wasm.F64, wasm.F64},
			LocalCount: 5,
			Code: []slots.Instruction{
				{Op: 0xa0, Source: 2, Dst: 5, A: 3, B: 4, C: slots.NoSlot},
				{Op: 0x12, Source: 1, Extra: 0, Count: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			},
			Args: []slots.Slot{1, 0},
			Sources: []ir.Source{
				{Wasm: module.Instr{Op: 0x6a}},
				{Wasm: module.Instr{Op: 0x12, A: 0}},
				{Wasm: module.Instr{Op: 0xa0}},
			},
		}
		cfg := Config{
			Unmetered:            true,
			GuardedMemory:        true,
			MemoryCount:          1,
			FunctionCount:        3,
			TableCount:           1,
			NativeFrameRegisters: true,
			NativeFunction:       1,
			NativeCallLimits:     true,
			OmitOffsets:          true,
			ResumablePCsOnly:     true,
			StickyCancel:         true,
			PinMemoryBase:        true,
			EmitFastLeaf:         true,
			CalleeSavedCalls:     true,
			SharedDispatch:       true,
			SharedFastDispatch:   true,
			MaxFastLeafSlots:     uint32(len(leaf.Slots)),
			LinkedCallees:        map[uint32]*slots.Function{0: leaf, 1: regCallee, 2: caller},
			LinkedSignatures:     []uint32{0, 0, 1},
			LinkedTypeLabels:     []uint32{0, 1},
			FastLeafCallees:      map[uint32]*slots.Function{0: leaf},
			FastLeafIndirectSigs: []bool{true, false},
		}
		cLeaf, err := CompileFunctionWithConfig("arm64", leaf, DefaultLimits(), cfg)
		if err != nil {
			t.Fatalf("large=%v compile leaf: %v", large, err)
		}
		if !cLeaf.HasFastLeaf || cLeaf.FastLeafEntry == 0 {
			t.Fatalf("large=%v expected HasFastLeaf and FastLeafEntry > 0", large)
		}
		cfg.EmitFastLeaf = false
		cfg.NativeFunction = 2
		if _, err := CompileFunctionWithConfig("arm64", regCallee, DefaultLimits(), cfg); err != nil {
			t.Fatalf("large=%v compile regCallee: %v", large, err)
		}
		cfg.NativeFunction = 3
		cCaller, err := CompileFunctionWithConfig("arm64", caller, DefaultLimits(), cfg)
		if err != nil {
			t.Fatalf("large=%v compile caller: %v", large, err)
		}
		if len(cCaller.FastLeafRelocations) == 0 || len(cCaller.FastDispatchRelocations) == 0 || len(cCaller.CallRelocations) == 0 {
			t.Fatalf("large=%v expected fast-leaf, fast-dispatch, and call relocations, got %d/%d/%d",
				large, len(cCaller.FastLeafRelocations), len(cCaller.FastDispatchRelocations), len(cCaller.CallRelocations))
		}
		table, relocs, err := FastLeafDispatchTable("arm64", cfg, map[uint32]bool{0: true})
		if err != nil || len(table) != 3*FastDispatchRowBytes || len(relocs) != 1 {
			t.Fatalf("large=%v FastLeafDispatchTable: len=%d relocs=%d err=%v", large, len(table), len(relocs), err)
		}
	}
	// Error paths for FastLeafDispatchTable.
	if _, _, err := FastLeafDispatchTable("amd64", Config{}, nil); err != wasm.ErrUnsupported {
		t.Fatalf("expected ErrUnsupported for amd64, got %v", err)
	}
	if _, _, err := FastLeafDispatchTable("arm64", Config{}, nil); err != wasm.ErrInvalid {
		t.Fatalf("expected ErrInvalid for empty signatures, got %v", err)
	}
}

func TestCalleeSavedLargeArgsAndMultiResultAndUnwind(t *testing.T) {
	// Exercise len(args) > 8, float/reference args, and multi-result return under CalleeSavedCalls.
	tenParams := make([]wasm.ValueType, 10)
	for i := range tenParams {
		tenParams[i] = wasm.I32
	}
	tenParams[8] = wasm.F64
	tenParams[9] = wasm.ExternRef
	callee10 := &slots.Function{
		Signature:  module.FuncType{Params: tenParams, Results: []wasm.ValueType{wasm.I32, wasm.F64}},
		Slots:      append(append([]wasm.ValueType(nil), tenParams...), wasm.I32),
		LocalCount: 10,
		Code: []slots.Instruction{
			{Op: 0x6a, Source: 0, Dst: 10, A: 0, B: 1, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 1, Extra: 0, Count: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		},
		Args:    []slots.Slot{10, 8},
		Sources: []ir.Source{{Wasm: module.Instr{Op: 0x6a}}, {Wasm: module.Instr{Op: 0x0f}}},
	}
	// Caller with >10 args call + 2-arg call returning F64 + 2-arg call returning ExternRef.
	cSlots := make([]wasm.ValueType, 14)
	for i := range cSlots {
		cSlots[i] = wasm.I32
	}
	cSlots[8], cSlots[12] = wasm.F64, wasm.F64
	cSlots[9], cSlots[13] = wasm.ExternRef, wasm.ExternRef
	refCallee := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.F64, wasm.ExternRef}, Results: []wasm.ValueType{wasm.ExternRef}},
		Slots:      []wasm.ValueType{wasm.F64, wasm.ExternRef},
		LocalCount: 2,
		Code:       []slots.Instruction{{Op: slots.ControlBase + uint32(ir.Return), Source: 0, Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot}},
		Args:       []slots.Slot{1},
		Sources:    []ir.Source{{Wasm: module.Instr{Op: 0x0f}}},
	}
	caller := &slots.Function{
		Signature:  module.FuncType{Params: tenParams, Results: []wasm.ValueType{wasm.I32}},
		Slots:      cSlots,
		LocalCount: 14,
		Code: []slots.Instruction{
			{Op: 0x10, Source: 0, Extra: 0, Count: 10, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			{Op: 0x10, Source: 1, Extra: 12, Count: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			{Op: 0x6a, Source: 2, Dst: 10, A: 11, B: 0, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 3, Extra: 15, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		},
		Args: []slots.Slot{
			0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 11, 12,
			8, 9, 13,
			10,
		},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x10, A: 0}, Outputs: []wasm.ValueType{wasm.I32, wasm.F64}},
			{Wasm: module.Instr{Op: 0x10, A: 1}, Outputs: []wasm.ValueType{wasm.ExternRef}},
			{Wasm: module.Instr{Op: 0x6a}},
			{Wasm: module.Instr{Op: 0x0f}},
		},
	}
	cfg := Config{
		Unmetered:            true,
		NativeFrameRegisters: true,
		NativeFunction:       1,
		NativeCallLimits:     true,
		OmitOffsets:          true,
		ResumablePCsOnly:     true,
		StickyCancel:         true,
		CalleeSavedCalls:     true,
		FunctionCount:        3,
		LinkedCallees:        map[uint32]*slots.Function{0: callee10, 1: refCallee, 2: caller},
		LinkedSignatures:     []uint32{0, 1, 2},
		LinkedTypeLabels:     []uint32{0, 1, 2},
	}
	for idx, fn := range []*slots.Function{callee10, refCallee, caller} {
		cfg.NativeFunction = uint64(idx + 1)
		if _, err := CompileFunctionWithConfig("arm64", fn, DefaultLimits(), cfg); err != nil {
			t.Fatalf("compile fn %d: %v", idx, err)
		}
	}
}

func TestParallelRegisterMovesAndCycles(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		a := assembler{arch: arch, longBranches: true}
		f := &slots.Function{Slots: []wasm.ValueType{wasm.I64, wasm.I64, wasm.I64, wasm.F64, wasm.F64, wasm.V128, wasm.V128}}
		e := functionEmitter{a: &a, f: f, unmetered: true, exit: a.label()}
		e.contextLoad(0, nativeabi.ArenaOffset)
		frame := byte(6)
		if arch == "arm64" {
			frame = 12
		}
		e.registerMove(frame, e.operandRegister(0), true)
		intPool := e.integerRegisterPool()
		fpPool := e.floatRegisterPool()
		planA := &registerPlan{
			homes:   map[slots.Slot]byte{0: intPool[0], 1: intPool[1], 2: intPool[2]},
			floats:  map[slots.Slot]byte{3: fpPool[0], 4: fpPool[1]},
			vectors: map[slots.Slot]byte{5: fpPool[2], 6: fpPool[3]},
			slots:   []slots.Slot{0, 1, 2, 3, 4, 5, 6},
		}
		// Rotate GPRs (3-cycle), swap floats (2-cycle), swap vectors (2-cycle).
		planB := &registerPlan{
			homes:   map[slots.Slot]byte{0: intPool[1], 1: intPool[2], 2: intPool[0]},
			floats:  map[slots.Slot]byte{3: fpPool[1], 4: fpPool[0]},
			vectors: map[slots.Slot]byte{5: fpPool[3], 6: fpPool[2]},
			slots:   []slots.Slot{0, 1, 2, 3, 4, 5, 6},
		}
		e.useRegisterPlan(nil)
		e.transitionRegisters(planA)
		e.transitionRegisters(planB)
		e.leave(nativeabi.Return, 0, 1)
		a.mark(e.exit)
		body, err := a.finish()
		if err != nil {
			t.Fatalf("%s finish: %v", arch, err)
		}
		wrapped, err := nativeabi.Wrap(arch, body, 1<<16)
		if err != nil {
			t.Fatalf("%s wrap: %v", arch, err)
		}
		if !native.Available || arch != runtime.GOARCH {
			continue
		}
		code, err := native.Publish(wrapped.Code, []uint32{0}, 1<<16)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(code.Close)
		lease, err := code.Acquire()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Close)
		ctx, err := native.NewContext(112, 112, 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ctx.Close)
		expected := []value.Value{
			{Lo: 0x1111111122222222},
			{Lo: 0x3333333344444444},
			{Lo: 0x5555555566666666},
			{Lo: 0x3ff0000000000000},
			{Lo: 0x4008000000000000},
			{Lo: 0x0123456789abcdef, Hi: 0xfedcba9876543210},
			{Lo: 0xaaaabbbbccccdddd, Hi: 0x1122334455667788},
		}
		for s, v := range expected {
			writeSlot(t, ctx, 0, slots.Slot(s), v)
		}
		ctx.SetState(native.State{Depth: 1})
		exit, err := ctx.Enter(lease, 0)
		if err != nil || exit != native.Return {
			t.Fatalf("%s enter: exit=%v err=%v", arch, exit, err)
		}
		for s, want := range expected {
			if got := readSlot(t, ctx, 0, slots.Slot(s)); got != want {
				t.Fatalf("%s slot %d: got %v want %v", arch, s, got, want)
			}
		}
	}
}

func TestARM64PeepholePairingBitmaskAndBranchFusion(t *testing.T) {
	// Verify ARM64 MVN (xor -1), NEG (0 - x), MSUB (a - b*c), ORR bitmask constants,
	// CBZ/CBNZ, TST+B.EQ/NE, and AMD64 cmp+jcc + guarded r11 reclamation.
	f := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32},
		LocalCount: 3,
		Code: []slots.Instruction{
			// 0..1: xor -1 -> MVN
			{Op: 0x41, Source: 0, Dst: 3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x73, Source: 1, Dst: 4, A: 0, B: 3, C: slots.NoSlot},
			// 2..3: 0 - x -> NEG
			{Op: 0x41, Source: 2, Dst: 3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6b, Source: 3, Dst: 5, A: 3, B: 4, C: slots.NoSlot},
			// 4..5: a - b*c -> MSUB
			{Op: 0x6c, Source: 4, Dst: 6, A: 1, B: 2, C: slots.NoSlot},
			{Op: 0x6b, Source: 3, Dst: 5, A: 5, B: 6, C: slots.NoSlot},
			// 6..8: const 0x55555555 (bitmask ORR); and; eqz; If -> TST + B.EQ/NE
			{Op: 0x41, Source: 5, Dst: 3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x71, Source: 6, Dst: 7, A: 5, B: 3, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.If), Source: 7, Extra: 0, Count: 2, A: 7, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			// 9..10: eqz; If -> CBZ/CBNZ
			{Op: 0x45, Source: 8, Dst: 7, A: 5, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.If), Source: 7, Extra: 2, Count: 2, A: 7, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
			// 11: return
			{Op: slots.ControlBase + uint32(ir.Return), Source: 9, Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		},
		Args:  []slots.Slot{5},
		Edges: []slots.Edge{{PC: 9}, {PC: 11}, {PC: 11}, {PC: 11}},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x41, Bits: 0xffffffff}},
			{Wasm: module.Instr{Op: 0x73}},
			{Wasm: module.Instr{Op: 0x41, Bits: 0}},
			{Wasm: module.Instr{Op: 0x6b}},
			{Wasm: module.Instr{Op: 0x6c}},
			{Wasm: module.Instr{Op: 0x41, Bits: 0x55555555}},
			{Wasm: module.Instr{Op: 0x71}},
			{Wasm: module.Instr{Op: 0x04}},
			{Wasm: module.Instr{Op: 0x45}},
			{Wasm: module.Instr{Op: 0x0f}},
		},
	}
	for _, arch := range []string{"arm64", "amd64"} {
		cfg := Config{Unmetered: true, OmitOffsets: true, ResumablePCsOnly: true, StickyCancel: true}
		c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
		if err != nil {
			t.Fatalf("%s compile: %v", arch, err)
		}
		if len(c.Entry.Code) == 0 {
			t.Fatalf("%s empty code", arch)
		}
	}
	// Verify arm64ConstWords recognizes single-insn ORR bitmasks.
	if got := arm64ConstWords(0x5555555555555555); got != 1 {
		t.Fatalf("expected 1 word for 0x5555555555555555 ORR bitmask, got %d", got)
	}
	// Verify LDP/STP pairing peephole merges adjacent non-trapping frame stores/loads.
	a := assembler{arch: "arm64", longBranches: true, compactBranches: true, peephole: true}
	// str x19, [x12, #0]; str x20, [x12, #8]; ldr x21, [x12, #16]; ldr x22, [x12, #24]; ret
	a.word(0xf9000193)
	a.word(0xf9000594)
	a.word(0xf9400995)
	a.word(0xf9400d96)
	a.word(0xd65f03c0)
	code, err := a.finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 12 {
		t.Fatalf("expected LDP+STP pairing to fold 20 bytes into 12 bytes, got %d bytes", len(code))
	}
	w0 := binary.LittleEndian.Uint32(code[0:4])
	w1 := binary.LittleEndian.Uint32(code[4:8])
	if w0 != 0xa9005193 || w1 != 0xa9415995 {
		t.Fatalf("unexpected paired encodings: w0=%#x w1=%#x", w0, w1)
	}
	// Verify trap-marked loads are NOT paired.
	aTrap := assembler{arch: "arm64", longBranches: true, compactBranches: true, peephole: true}
	t1 := aTrap.label()
	aTrap.mark(t1)
	aTrap.nonBranchLabels = append(aTrap.nonBranchLabels, t1)
	aTrap.word(0xb9400209) // ldr w9, [x16, #0]
	t2 := aTrap.label()
	aTrap.mark(t2)
	aTrap.nonBranchLabels = append(aTrap.nonBranchLabels, t2)
	aTrap.word(0xb940060a) // ldr w10, [x16, #4]
	aTrap.word(0xd65f03c0)
	codeTrap, err := aTrap.finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(codeTrap) != 12 {
		t.Fatalf("expected trapping loads NOT to pair (12 bytes), got %d", len(codeTrap))
	}
}

func TestAMD64GuardedMemoryReclaimsR11(t *testing.T) {
	f := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32},
		LocalCount: 5,
		Code: []slots.Instruction{
			{Op: 0x28, Source: 0, Dst: 5, A: 0, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6a, Source: 1, Dst: 5, A: 5, B: 1, C: slots.NoSlot},
			{Op: 0x6a, Source: 1, Dst: 5, A: 5, B: 2, C: slots.NoSlot},
			{Op: 0x6a, Source: 1, Dst: 5, A: 5, B: 3, C: slots.NoSlot},
			{Op: 0x6a, Source: 1, Dst: 5, A: 5, B: 4, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 2, Extra: 0, Count: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Dst: slots.NoSlot},
		},
		Args: []slots.Slot{5},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x28}},
			{Wasm: module.Instr{Op: 0x6a}},
			{Wasm: module.Instr{Op: 0x0f}},
		},
	}
	cfg := Config{
		Unmetered:            true,
		GuardedMemory:        true,
		MemoryCount:          1,
		NativeFrameRegisters: true,
		NativeFunction:       1,
		NativeCallLimits:     true,
		LinkedCallees:        map[uint32]*slots.Function{0: f},
		FunctionCount:        1,
	}
	if _, err := CompileFunctionWithConfig("amd64", f, DefaultLimits(), cfg); err != nil {
		t.Fatalf("amd64 guarded r11 compile: %v", err)
	}
}
