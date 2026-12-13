package decode

import (
	"errors"
	"testing"

	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func buildIndexedFixture(customName string, customPayload, data0, data1 []byte) []byte {
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	sec := func(id byte, body []byte) {
		out = append(out, id, byte(len(body)))
		out = append(out, body...)
	}
	// Custom section
	var custom []byte
	custom = append(custom, byte(len(customName)))
	custom = append(custom, customName...)
	custom = append(custom, customPayload...)
	sec(0, custom)
	// Type section: () -> i32
	sec(1, []byte{1, 0x60, 0, 1, 0x7f})
	// Function section: 1 func of type 0
	sec(3, []byte{1, 0})
	// Memory section: 1 memory min 1
	sec(5, []byte{1, 0, 1})
	// Code section: i32.const 42; end
	body := []byte{0, 0x41, 42, 0x0b}
	sec(10, append([]byte{1, byte(len(body))}, body...))
	// Data section: two passive segments
	if data0 != nil || data1 != nil {
		var dsec []byte
		count := byte(0)
		if data0 != nil {
			count++
		}
		if data1 != nil {
			count++
		}
		dsec = append(dsec, count)
		if data0 != nil {
			dsec = append(dsec, 1, byte(len(data0)))
			dsec = append(dsec, data0...)
		}
		if data1 != nil {
			dsec = append(dsec, 1, byte(len(data1)))
			dsec = append(dsec, data1...)
		}
		sec(11, dsec)
	}
	return out
}

func TestDecodeIndexedWithFeaturesAndStream(t *testing.T) {
	raw := buildIndexedFixture("debug_info", make([]byte, 64), []byte{}, []byte("hi"))
	m, err := DecodeIndexedWithFeatures(raw, DefaultLimits(), wasm.Core3Features)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Custom) != 0 {
		t.Fatalf("expected custom sections dropped in indexed mode, got %d", len(m.Custom))
	}
	if len(m.Functions) != 1 || len(m.Functions[0].Body) != 0 || !m.Functions[0].HasBody() || m.Functions[0].InstrCount() != 2 {
		t.Fatalf("unexpected indexed function: %+v", m.Functions[0])
	}
	if len(m.Data) != 2 || len(m.Data[0].Bytes) != 0 || string(m.Data[1].Bytes) != "hi" {
		t.Fatalf("unexpected repacked data segments: %+v", m.Data)
	}
	var ops []uint32
	if err := DecodeBodyStream(m, &m.Functions[0], wasm.Core3Features, func(_ int, in module.Instr) error {
		ops = append(ops, in.Op)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 || ops[0] != 0x41 || ops[1] != 0x0b {
		t.Fatalf("unexpected streamed ops: %v", ops)
	}
	stopErr := errors.New("stop early")
	if err := DecodeBodyStream(m, &m.Functions[0], wasm.Core3Features, func(_ int, _ module.Instr) error {
		return stopErr
	}); !errors.Is(err, stopErr) {
		t.Fatalf("expected early stop error, got %v", err)
	}
	// Invalid UTF-8 custom section name must still fail in indexed mode.
	badCustom := buildIndexedFixture("\xff", []byte{1}, nil, nil)
	if _, err := DecodeIndexedWithFeatures(badCustom, DefaultLimits(), 0); !errors.Is(err, wasm.ErrMalformed) {
		t.Fatalf("expected malformed custom section error, got %v", err)
	}
	// All-empty data segments repack cleanly without aliasing.
	emptyData := buildIndexedFixture("x", []byte{1, 2, 3, 4}, []byte{}, nil)
	m2, err := DecodeIndexedWithFeatures(emptyData, DefaultLimits(), 0)
	if err != nil || len(m2.Data) != 1 || m2.Data[0].Bytes == nil || len(m2.Data[0].Bytes) != 0 {
		t.Fatalf("unexpected empty data segment repack: %v %+v", err, m2)
	}
	// Large data segment (>= 3/4 of module) skips redundant repack.
	largeData := buildIndexedFixture("a", nil, make([]byte, 90), nil)
	m3, err := DecodeIndexedWithFeatures(largeData, DefaultLimits(), 0)
	if err != nil || len(m3.Data) != 1 || len(m3.Data[0].Bytes) != 90 {
		t.Fatalf("unexpected large data segment result: %v", err)
	}
	// Materialized Body path in DecodeBodyStream.
	mat := &module.Function{Body: module.Expr{{Op: 0x01}, {Op: 0x0b}}}
	if !mat.HasBody() || mat.InstrCount() != 2 {
		t.Fatal("materialized function helpers failed")
	}
	seen := 0
	if err := DecodeBodyStream(m, mat, 0, func(_ int, _ module.Instr) error { seen++; return nil }); err != nil || seen != 2 {
		t.Fatalf("materialized stream failed: seen=%d err=%v", seen, err)
	}
	if err := DecodeBodyStream(m, mat, 0, func(_ int, _ module.Instr) error { return stopErr }); !errors.Is(err, stopErr) {
		t.Fatalf("materialized early stop failed: %v", err)
	}
	// Corrupt RawBody triggers ErrMalformed recovery in DecodeBodyStream.
	corrupt := &module.Function{RawBody: []byte{0xff}, RawOffset: 100}
	if err := DecodeBodyStream(m, corrupt, 0, func(_ int, _ module.Instr) error { return nil }); !errors.Is(err, wasm.ErrMalformed) {
		t.Fatalf("expected malformed raw body error, got %v", err)
	}
}
