package nativeexec

import (
	"testing"

	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestBuildFastLeafIndirectSigs(t *testing.T) {
	if got := buildFastLeafIndirectSigs(nil, nil, 0, nil, nil); got != nil {
		t.Fatalf("expected nil for empty inputs, got %v", got)
	}
	types := []module.FuncType{
		{Params: []wasm.ValueType{wasm.I32, wasm.I64}, Results: []wasm.ValueType{wasm.I32}},
		{Params: []wasm.ValueType{wasm.F64}, Results: []wasm.ValueType{wasm.I32}},
		{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.F32}},
		{Params: make([]wasm.ValueType, 9), Results: []wasm.ValueType{wasm.I32}},
		{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
	}
	for i := range types[3].Params {
		types[3].Params[i] = wasm.I32
	}
	keys := []uint32{0, 1, 2, 3, 4}
	// Defined functions start at index 1 (importedFunctions=1):
	// fn 1 -> sig 0 (fast), fn 2 -> sig 1 (fast), fn 3 -> sig 2 (fast),
	// fn 4 -> sig 3 (fast), fn 5 -> sig 4 (fast), fn 6 -> sig 4 (not fast).
	linkedSigs := []uint32{0, 1, 2, 3, 4, 4}
	fastActual := map[uint32]bool{1: true, 2: true, 3: true, 4: true, 5: true}
	sigs := buildFastLeafIndirectSigs(linkedSignaturesOr(linkedSigs), keys, 1, fastActual, types)
	if len(sigs) != 5 || !sigs[0] || sigs[1] || sigs[2] || sigs[3] || sigs[4] {
		t.Fatalf("unexpected fastLeafIndirectSigs: %v", sigs)
	}
}

func linkedSignaturesOr(s []uint32) []uint32 { return s }
