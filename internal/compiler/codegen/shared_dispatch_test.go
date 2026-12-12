package codegen

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestSharedDispatchTableAndAddressRelocations(t *testing.T) {
	callee := leafFixture(0x6a, nil)
	config := Config{FunctionCount: 8, LinkedSignatures: []uint32{31, 47},
		LinkedCallees: map[uint32]*slots.Function{6: callee, 7: callee}}
	for _, arch := range []string{"amd64", "arm64"} {
		stride := int(DispatchRowBytes(arch))
		branchOff := dispatchBranchOffset(arch)
		table, calls, err := LinkedDispatchTable(arch, config)
		if err != nil || len(table) != 2*stride || len(calls) != 2 {
			t.Fatal(arch, len(table), calls, err)
		}
		for i, signature := range config.LinkedSignatures {
			row := table[i*stride:]
			if binary.LittleEndian.Uint32(row) != uint32(len(callee.Slots)) || binary.LittleEndian.Uint32(row[4:]) != 6+uint32(i) || binary.LittleEndian.Uint32(row[8:]) != signature || calls[i].Offset != uint32(i*stride)+branchOff {
				t.Fatal("invalid shared row", arch, i, row, calls)
			}
		}
		if err := LinkCalls(arch, table, calls, map[uint32]uint32{6: 0, 7: uint32(stride)}); err != nil {
			t.Fatal(arch, err)
		}
		a := &assembler{arch: arch}
		e := &functionEmitter{a: a}
		e.sharedDispatchAddress()
		width := len(a.code)
		// Exercise arm64's former +/-1 MiB local ADR range and an unaligned
		// publication base: the result depends only on the image-relative delta.
		const target = (2 << 20) + 64
		image := make([]byte, target+len(table))
		copy(image, a.code)
		copy(image[target:], table)
		if err := LinkDispatch(arch, image, []uint32{0}, target); err != nil {
			t.Fatal(arch, err)
		}
		var delta uint32
		if arch == "amd64" {
			delta = binary.LittleEndian.Uint32(image[3:]) + 7
		} else {
			delta = (binary.LittleEndian.Uint32(image[4:])>>5)&0xffff | ((binary.LittleEndian.Uint32(image[8:])>>5)&0xffff)<<16
		}
		if delta != target {
			t.Fatal(arch, delta)
		}
		for _, bad := range []struct {
			site, target uint32
		}{{0, 0}, {0, uint32(len(image))}, {uint32(len(image) - 4), uint32(len(image) - 1)}, {1, 64}} {
			copy(image, a.code)
			if err := LinkDispatch(arch, image, []uint32{bad.site}, bad.target); !errors.Is(err, wasm.ErrInvalid) {
				t.Fatal(arch, bad, err)
			}
		}
		for b := range width {
			copy(image, a.code)
			image[b] ^= 1
			before := append([]byte(nil), image...)
			// AMD64's displacement is rewritten, rather than a template opcode.
			if arch == "amd64" && b >= 3 {
				continue
			}
			if err := LinkDispatch(arch, image, []uint32{0}, target); !errors.Is(err, wasm.ErrInvalid) || !bytes.Equal(image, before) {
				t.Fatal("malformed template changed image", arch, b, err)
			}
		}
		copy(image, a.code)
		before := append([]byte(nil), image...)
		if err := LinkDispatch(arch, image, []uint32{0, 32}, target); !errors.Is(err, wasm.ErrInvalid) || !bytes.Equal(image, before) {
			t.Fatal("partial address link", arch, err)
		}
		if err := LinkDispatch("unsupported", image, []uint32{0}, target); !errors.Is(err, wasm.ErrUnsupported) {
			t.Fatal(err)
		}
	}
	for _, config := range []Config{{}, {FunctionCount: 1, LinkedSignatures: []uint32{1, 2}}, {FunctionCount: 1, LinkedSignatures: []uint32{1}}} {
		if _, _, err := LinkedDispatchTable("arm64", config); !errors.Is(err, wasm.ErrInvalid) {
			t.Fatal(config, err)
		}
	}
	if _, _, err := LinkedDispatchTable("unsupported", config); !errors.Is(err, wasm.ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestLinkedIndirectCodegenVariants(t *testing.T) {
	callee := leafFixture(0x6a, nil)
	for _, op := range []uint32{0x11, 0x14} {
		f := &slots.Function{
			Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			LocalCount: 3,
			Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32},
			Args:       []slots.Slot{0, 1, 2, 3, 4},
			Code: []slots.Instruction{
				{Op: op, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 0, Count: 3, Source: 0},
				{Op: 0x6a, Dst: 4, A: 3, B: 1, C: slots.NoSlot, Source: 1},
				{Op: slots.ControlBase + uint32(ir.Return), Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 4, Count: 1, Source: 2},
			},
			Sources: []ir.Source{
				{Wasm: module.Instr{Op: op, A: 0, B: 0}, Outputs: []wasm.ValueType{wasm.I32}},
				{Wasm: module.Instr{Op: 0x6a}},
				{Wasm: module.Instr{Op: 0x0f}},
			},
		}
		if op == 0x14 {
			f.Slots[2] = wasm.FuncRef
		}
		for _, arch := range []string{"amd64", "arm64"} {
			for _, tc := range []struct {
				fnCount, first, sig uint32
				shared, nativeID    bool
			}{
				{fnCount: 2, first: 0, sig: 7, shared: true, nativeID: true},
				{fnCount: 8, first: 6, sig: 5000, shared: false, nativeID: false},
				{fnCount: 4100, first: 4098, sig: 12, shared: true, nativeID: true},
			} {
				cfg := Config{
					Unmetered:            true,
					NativeAllocations:    true,
					NativeFrameRegisters: true,
					NativeCallLimits:     tc.nativeID,
					SharedDispatch:       tc.shared,
					FunctionCount:        tc.fnCount,
					TableCount:           1,
					LinkedCallees:        map[uint32]*slots.Function{tc.first: callee, tc.first + 1: callee},
					LinkedSignatures:     []uint32{tc.sig, tc.sig},
					LinkedTypeLabels:     []uint32{tc.sig},
				}
				if tc.nativeID {
					cfg.NativeFunction = 1
				}
				body, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
				if err != nil {
					t.Fatal(op, arch, tc, err)
				}
				if tc.shared && len(body.DispatchRelocations) != 1 {
					t.Fatal(op, arch, tc, "expected dispatch relocation", body.DispatchRelocations)
				}
			}
		}
	}
}
