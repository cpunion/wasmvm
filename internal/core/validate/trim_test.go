package validate

import (
	"testing"

	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestValidateIndexedAndTrimAfterLowering(t *testing.T) {
	// Minimal valid module: (func (result i32) (i32.const 7))
	raw := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x05, 0x01, 0x60, 0x00, 0x01, 0x7f,
		0x03, 0x02, 0x01, 0x00,
		0x0a, 0x06, 0x01, 0x04, 0x00, 0x41, 0x07, 0x0b,
	}
	m, err := decode.DecodeIndexedWithFeatures(raw, decode.DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatal(err)
	}
	v, err := CheckWithFeatures(m, DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatal(err)
	}
	if v.Features() != wasm.Core3Features {
		t.Fatalf("unexpected features: %v", v.Features())
	}
	var seen int
	if err := v.WalkFunction(0, func(_ int, _ module.Instr, _, _ []wasm.ValueType) error {
		seen++
		return nil
	}); err != nil || seen != 2 {
		t.Fatalf("WalkFunction over indexed body failed: seen=%d err=%v", seen, err)
	}
	v.TrimAfterLowering()
	if v.Definition() != m || v.TypeHierarchy() == nil {
		t.Fatal("TrimAfterLowering cleared retained fields")
	}
	if _, ok := v.FunctionInfo(0); ok {
		t.Fatal("TrimAfterLowering did not clear functions slice")
	}
	var nilMod *Module
	nilMod.TrimAfterLowering()
}
