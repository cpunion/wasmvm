package slots

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestSourceImagePreservesMetadataAndIndependentReaders(t *testing.T) {
	source := ir.Source{Wasm: module.Instr{Op: 0xe6, Offset: 1 << 40, A: 3, B: 7, Memory: 2, MemoryOffsetHigh: 9, Block: -64, Bits: 0xfff8000000001234, Vector: [16]byte{0xff, 3, 7}, Lane: 15, Labels: []uint32{3, 8, 0}, Types: []wasm.ValueType{wasm.I64, wasm.FuncRef}, Catches: []module.Catch{{Kind: 1, Tag: 3, Label: 2}}, On: []module.Catch{{Kind: 0, Tag: 7, Label: 9}}}, Inputs: []wasm.ValueType{wasm.V128, wasm.I32}, Outputs: []wasm.ValueType{wasm.F64}, Effects: ir.MayCallHost | ir.MayTrap}
	f := &Function{Sources: []ir.Source{source, {Wasm: module.Instr{Op: 0xb, Offset: 77}}}}
	if a, b := f.SourceIndices(0); a != 3 || b != 7 {
		t.Fatal("rich source indices", a, b)
	}
	var before ir.Source
	if got := f.ReadSource(0, &before); got != &f.Sources[0] || f.SourceCount() != 2 || f.SourceOffset(0) != source.Wasm.Offset || f.SourceOutputs(0) != 1 {
		t.Fatal("rich source view changed")
	}
	if err := f.FreezeSources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.Sources != nil || f.SourceCount() != 2 || f.SourceOffset(0) != source.Wasm.Offset || f.SourceOutputs(0) != 1 {
		t.Fatal("source image metadata")
	}
	if a, b := f.SourceIndices(0); a != 3 || b != 7 {
		t.Fatal("packed source indices", a, b)
	}
	var first, second ir.Source
	if got := f.ReadSource(0, &first); got != &first || !reflect.DeepEqual(first, source) || first.Fuel() != 1 {
		t.Fatal(first)
	}
	f.ReadSource(1, &second)
	if second.Fuel() != 0 || second.Wasm.Offset != 77 || len(second.Wasm.Types) != 0 || !reflect.DeepEqual(first, source) {
		t.Fatal("independent execution scratch was overwritten", first, second)
	}
	source.Wasm.Labels[0] = 99
	source.Wasm.Types[0] = wasm.F32
	source.Wasm.Catches[0].Tag = 99
	source.Wasm.On[0].Tag = 99
	source.Inputs[0] = wasm.I64
	source.Outputs[0] = wasm.I32
	f.ReadSource(0, &second)
	if second.Wasm.Labels[0] != 3 || second.Wasm.Types[0] != wasm.I64 || second.Wasm.Catches[0].Tag != 3 || second.Wasm.On[0].Tag != 7 || second.Inputs[0] != wasm.V128 || second.Outputs[0] != wasm.F64 {
		t.Fatal("image retained compiler slices", second)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.FreezeSources(ctx); err != nil {
		t.Fatal("already published image changed", err)
	}
}

func TestSourceImageCanceledPublicationAndPointerFreeStorage(t *testing.T) {
	f := &Function{Sources: []ir.Source{{Wasm: module.Instr{Op: 0x41, Bits: 42}}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.FreezeSources(ctx); !errors.Is(err, context.Canceled) || f.image != nil || len(f.Sources) != 1 {
		t.Fatal("partial image published", err)
	}
	var pointerFree func(reflect.Type) bool
	pointerFree = func(typ reflect.Type) bool {
		switch typ.Kind() {
		case reflect.Array:
			return pointerFree(typ.Elem())
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				if !pointerFree(typ.Field(i).Type) {
					return false
				}
			}
			return true
		case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface, reflect.Func, reflect.String, reflect.UnsafePointer:
			return false
		}
		return true
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(sourceRecord{}), reflect.TypeOf(sourceAux{}), reflect.TypeOf(uint32(0)), reflect.TypeOf(wasm.I32), reflect.TypeOf(module.Catch{})} {
		if !pointerFree(typ) {
			t.Fatal("runtime source array contains pointers", typ)
		}
	}
}

func TestFreezeCompactSourcesAndAccessors(t *testing.T) {
	vec := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	sources := []ir.Source{
		{Wasm: module.Instr{Op: 0x41, Offset: 10, A: 1, B: 2, Bits: 12345}, Inputs: []wasm.ValueType{wasm.I32}, Outputs: []wasm.ValueType{wasm.I32}, Effects: ir.EffectsOf(0x41)},
		{Wasm: module.Instr{Op: 0x42, Offset: 20, Bits: 0xdeadbeefcafebabe}, Effects: ir.EffectsOf(0x42)},
		{Wasm: module.Instr{Op: 0xfd000c, Offset: 30, Vector: vec, Lane: 7}, Effects: ir.EffectsOf(0xfd000c)},
		{Wasm: module.Instr{Op: 0x10, Offset: 40, A: 9, B: 4}, Outputs: []wasm.ValueType{wasm.I32, wasm.I64}, Effects: ir.EffectsOf(0x10)},
		{Wasm: module.Instr{Op: 0x28, Offset: 1 << 35, A: 2, B: 8, Memory: 1, MemoryOffsetHigh: 3}, Effects: ir.EffectsOf(0x28)},
		{Wasm: module.Instr{Op: 0x0b, Offset: 60}, Effects: ir.EffectsOf(0x0b)}, // unreferenced
		{Wasm: module.Instr{Op: 0xe3, Offset: 70, A: 5, B: 6, On: []module.Catch{{Kind: 0, Tag: 1, Label: 2}}}, Outputs: []wasm.ValueType{wasm.I32}, Effects: ir.EffectsOf(0xe3)},
	}
	f := &Function{
		Code: []Instruction{
			{Op: 0x41, Source: 0},
			{Op: 0x42, Source: 1},
			{Op: 0xfd000c, Source: 2},
			{Op: 0x10, Source: 3},
			{Op: 0x28, Source: 4},
		},
		Prompts: map[uint32][]Catch{6: {{Tag: 1, PC: 0}}},
		Sources: append([]ir.Source(nil), sources...),
	}
	// Check unfrozen accessors first.
	if f.SourceOp(0) != 0x41 || f.SourceA(0) != 1 || f.SourceB(0) != 2 || f.SourceBits(0) != 12345 || f.SourceFuel(0) != 1 || f.SourceFuel(5) != 0 {
		t.Fatal("unfrozen scalar accessors failed")
	}
	if f.SourceMemory(4) != 1 || f.SourceMemoryOffsetHigh(4) != 3 || f.SourceMemoryOffset(4) != (uint64(3)<<32|8) {
		t.Fatal("unfrozen memory accessors failed")
	}
	if f.SourceVector(2) != vec || f.SourceLane(2) != 7 || len(f.SourceOutputTypes(3)) != 2 || f.SourceWasm(1).Bits != 0xdeadbeefcafebabe {
		t.Fatal("unfrozen vector/output accessors failed")
	}
	// Canceled FreezeCompactSources leaves f untouched.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.FreezeCompactSources(ctx); !errors.Is(err, context.Canceled) || f.image != nil {
		t.Fatal("canceled compact freeze mutated function", err)
	}
	if err := f.FreezeCompactSources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.Sources != nil || f.SourceCount() != 6 {
		t.Fatalf("expected 6 compacted records, got %d (Sources=%v)", f.SourceCount(), f.Sources)
	}
	if f.SourceOp(0) != 0x41 || f.SourceA(0) != 1 || f.SourceB(0) != 2 || f.SourceBits(0) != 12345 || f.SourceOutputs(0) != 0 || f.SourceOutputTypes(0) != nil {
		t.Fatal("frozen bits32 / stripped output failed")
	}
	if f.SourceBits(1) != 0xdeadbeefcafebabe || f.SourceVector(1) != ([16]byte{}) || f.SourceMemory(1) != 0 || f.SourceMemoryOffsetHigh(1) != 0 {
		t.Fatal("frozen bits64 / defaults failed")
	}
	if f.SourceVector(2) != vec || f.SourceLane(2) != 7 || f.SourceBits(2) != 0 {
		t.Fatal("frozen vector failed")
	}
	if outs := f.SourceOutputTypes(3); len(outs) != 2 || outs[0] != wasm.I32 || outs[1] != wasm.I64 || f.SourceOutputs(3) != 2 {
		t.Fatal("frozen call outputs failed", outs)
	}
	if f.SourceOffset(4) != 1<<35 || f.SourceMemory(4) != 1 || f.SourceMemoryOffsetHigh(4) != 3 || f.SourceMemoryOffset(4) != (uint64(3)<<32|8) {
		t.Fatal("frozen aux memory failed")
	}
	if _, ok := f.Prompts[5]; !ok || f.SourceOp(5) != 0xe3 || f.SourceOutputs(5) != 1 {
		t.Fatal("remapped prompt source failed", f.Prompts)
	}
	var scratch ir.Source
	if got := f.ReadSource(2, &scratch); got.Wasm.Vector != vec || got.Wasm.Lane != 7 {
		t.Fatal("ReadSource vector failed", got)
	}
	if got := f.ReadSource(1, &scratch); got.Wasm.Bits != 0xdeadbeefcafebabe {
		t.Fatal("ReadSource bits64 failed", got)
	}
	if got := f.ReadSource(3, &scratch); len(got.Outputs) != 2 {
		t.Fatal("ReadSource outputs failed", got)
	}
	if f.SourceWasm(4).Memory != 1 {
		t.Fatal("SourceWasm aux failed")
	}
	// Idempotent second call and nil receiver.
	if err := f.FreezeCompactSources(context.Background()); err != nil {
		t.Fatal(err)
	}
	var nilFn *Function
	if err := nilFn.FreezeCompactSources(context.Background()); err != nil {
		t.Fatal(err)
	}
}
