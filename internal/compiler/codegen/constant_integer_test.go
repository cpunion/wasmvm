package codegen

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Constant fusion alone does not prove strength reduction: generic IMUL also
// fuses the literal. Check the hot instruction, including i32 normalization.
func TestAMD64PowerOfTwoMultiplySelection(t *testing.T) {
	for _, tc := range []struct {
		op    uint32
		value uint64
		want  []byte
	}{
		{0x6c, 1, []byte{0x89, 0xc0}},
		{0x6c, 4, []byte{0xc1, 0xe0, 2}},
		{0x6c, 1 << 31, []byte{0xc1, 0xe0, 31}},
		{0x6c, (1 << 32) | 4, []byte{0xc1, 0xe0, 2}},
		{0x7e, 1 << 32, []byte{0x48, 0xc1, 0xe0, 32}},
		{0x7e, 1 << 63, []byte{0x48, 0xc1, 0xe0, 63}},
	} {
		t.Run(fmt.Sprintf("op=%x/value=%x", tc.op, tc.value), func(t *testing.T) {
			e := functionEmitter{a: &assembler{arch: "amd64"}, registers: map[slots.Slot]byte{0: 0}}
			if !e.canRegisterImmediate(tc.op, 0, 0, tc.value) || !e.registerImmediate(tc.op, 0, 0, tc.value) {
				t.Fatal("multiply not selected")
			}
			if !bytes.Equal(e.a.code, tc.want) {
				t.Fatalf("hot instruction %x, want %x", e.a.code, tc.want)
			}
		})
	}
}

func TestConstantIntegerAliasesAndEntries(t *testing.T) {
	for _, wide := range []bool{false, true} {
		for _, operation := range []uint32{0, 1, 2, 7, 8, 9, 10, 11, 12, 13, 14} {
			for _, bits := range []uint64{0, 1, 2, 4, 8, 127, 128, 0x80000000, 0xffffffff, 1 << 32, 1 << 63, (1 << 32) | 4, ^uint64(0), ^uint64(128)} {
				for dst := slots.Slot(0); dst < 3; dst++ {
					t.Run(fmt.Sprintf("wide=%v/op=%d/bits=%x/dst=%d", wide, operation, bits, dst), func(t *testing.T) {
						typ, literal, first, constant := wasm.I32, uint32(0x41), uint32(0x6a), bits
						if wide {
							typ, literal, first = wasm.I64, 0x42, 0x7c
						} else {
							constant = uint64(uint32(bits))
						}
						f := &slots.Function{Slots: []wasm.ValueType{typ, typ, typ}, Sources: []ir.Source{{Wasm: module.Instr{Bits: constant}}, {}}, Code: []slots.Instruction{
							{Op: literal, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
							{Op: first + operation, Dst: dst, A: 0, B: 1, C: slots.NoSlot},
							{Op: slots.ControlBase + uint32(ir.Return), Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
						}}
						// Alternate live constants and dead temporaries; returning
						// every backing slot checks both optimized and fallback paths.
						if dst == 2 {
							f.Code = append(f.Code[:2], slots.Instruction{Op: literal, Source: 1, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot}, f.Code[2])
						}
						compiled, err := CompileUnmeteredFunction("amd64", f, DefaultLimits())
						fused := !wide || operation >= 10 || uint64(int64(int32(bits))) == bits
						if wide && operation == 2 && (bits == 1<<31 || bits == 1<<32 || bits == 1<<63) {
							fused = true
						}
						if err != nil {
							t.Fatal(err)
						}
						if (compiled.FusedIntegers == 1) != fused {
							t.Fatalf("fused=%d, expected=%v", compiled.FusedIntegers, fused)
						}
						if native.Available {
							checkLinearIntegerEntries(t, f)
						}
					})
				}
			}
		}
	}
}

func TestIntegerConstantPollBoundary(t *testing.T) {
	f := &slots.Function{Slots: []wasm.ValueType{wasm.I32, wasm.I32}, Sources: []ir.Source{{Wasm: module.Instr{Bits: 8}}}}
	for range 255 {
		f.Code = append(f.Code, slots.Instruction{Op: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot})
	}
	f.Code = append(f.Code,
		slots.Instruction{Op: 0x41, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		slots.Instruction{Op: 0x6c, Dst: 0, A: 0, B: 1, C: slots.NoSlot},
		slots.Instruction{Op: slots.ControlBase + uint32(ir.Return), Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot})
	for _, arch := range []string{"amd64", "arm64"} {
		for _, compile := range []func(string, *slots.Function, Limits) (*CompiledFunction, error){CompileFunction, CompileUnmeteredFunction} {
			c, err := compile(arch, f, DefaultLimits())
			if err != nil || c.FusedIntegers != 0 {
				t.Fatal(c, err)
			}
		}
	}
}

func TestConstantIntegerLocalForwarding(t *testing.T) {
	if !native.Available {
		return
	}
	for _, wide := range []bool{false, true} {
		for _, operation := range []uint32{0, 1, 2, 7, 9, 13} {
			for local := uint32(0); local < 4; local++ {
				for _, prefix := range []bool{false, true} {
					for _, dead := range []bool{false, true} {
						t.Run(fmt.Sprintf("wide=%v/op=%d/local=%d/prefix=%v/dead=%v", wide, operation, local, prefix, dead), func(t *testing.T) {
							typ, literal, first := wasm.I32, uint32(0x41), uint32(0x6a)
							if wide {
								typ, literal, first = wasm.I64, 0x42, 0x7c
							}
							f := &slots.Function{LocalCount: 4, Slots: []wasm.ValueType{typ, typ, typ, typ, typ}, Sources: []ir.Source{
								{Wasm: module.Instr{Bits: 0x12345678}}, {Wasm: module.Instr{A: local}}, {}, {},
							}, Code: []slots.Instruction{
								{Op: literal, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
								{Op: first + operation, Dst: 2, A: 0, B: 1, C: slots.NoSlot},
								{Op: 0x22, Source: 1, Dst: 4, A: 2, B: slots.NoSlot, C: slots.NoSlot},
							}}
							if prefix {
								f.Code[1].A = 2
								f.Code = append([]slots.Instruction{{Op: 0x20, Source: 3, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot}}, f.Code...)
							}
							if dead {
								f.Code = append(f.Code, slots.Instruction{Op: literal, Source: 2, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot})
							}
							f.Code = append(f.Code, slots.Instruction{Op: slots.ControlBase + uint32(ir.Return), Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot})
							checkLinearIntegerEntries(t, f)
						})
					}
				}
			}
		}
	}
}

func TestARMConstantIntegerSelectionAndColdAliases(t *testing.T) {
	for _, wide := range []bool{false, true} {
		for _, tc := range []struct {
			kind  uint32
			bits  uint64
			fused bool
		}{
			{0, 4095, true}, {0, 4096, true}, {0, 4097, false}, {0, ^uint64(0), true}, {1, 127, true}, {1, ^uint64(0), true},
			{2, 4, true}, {2, 9, true}, {2, 7, false},
			{7, 1, true}, {7, 8191, true}, {7, 0x1555, false}, {8, 127, true}, {8, 0x1555, false}, {9, 128, true}, {9, 0x1555, false},
			{10, 0, true}, {11, 66, true}, {12, 127, true}, {13, 1 << 63, true}, {14, ^uint64(0), true},
		} {
			typ, literal, first, constant := wasm.I32, uint32(0x41), uint32(0x6a), tc.bits
			if wide {
				typ, literal, first = wasm.I64, 0x42, 0x7c
			} else {
				constant = uint64(uint32(constant))
			}
			for _, left := range []slots.Slot{0, 1} {
				f := &slots.Function{Slots: []wasm.ValueType{typ, typ, typ}, Sources: []ir.Source{{Wasm: module.Instr{Bits: constant}}}, Code: []slots.Instruction{
					{Op: literal, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
					{Op: first + tc.kind, Dst: 1, A: left, B: 1, C: slots.NoSlot},
					{Op: slots.ControlBase + uint32(ir.Return), Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
				}}
				for _, fast := range []bool{false, true} {
					c, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), Config{Unmetered: fast})
					if err != nil || (c.FusedIntegers == 1) != (tc.fused && fast && left == 0) {
						t.Fatal(wide, tc, left, fast, c, err)
					}
				}
				if native.Available {
					checkLinearIntegerEntries(t, f)
				}
				if left == 0 && tc.fused {
					for _, registers := range []map[slots.Slot]byte{{0: 19}, {1: 20}, {}} {
						e := functionEmitter{a: &assembler{arch: "arm64"}, f: f, unmetered: true, registers: registers}
						if _, ok := e.combineIntegerConstant(0); !ok || len(e.a.code) == 0 {
							t.Fatal("arm64 spilled immediate did not fuse", registers, e.a.code)
						}
					}
					e := functionEmitter{a: &assembler{arch: "arm64"}, f: f, unmetered: true, floatRegisters: map[slots.Slot]byte{0: 8}}
					if _, ok := e.combineIntegerConstant(0); ok || len(e.a.code) != 0 {
						t.Fatal("float-cached fallback emitted a partial pair", e.a.code)
					}
				}
			}
		}
	}
}

func TestConstantIntegerForwardedLocalPreservesResults(t *testing.T) {
	for _, wide := range []bool{false, true} {
		typ, literal, add := wasm.I32, uint32(0x41), uint32(0x6a)
		if wide {
			typ, literal, add = wasm.I64, 0x42, 0x7c
		}
		for _, local := range []uint32{0, 2} {
			for _, tee := range []bool{false, true} {
				assignment := uint32(0x21)
				dst := slots.NoSlot
				if tee {
					assignment, dst = 0x22, 2
				}
				f := &slots.Function{LocalCount: 3, Slots: []wasm.ValueType{typ, typ, typ}, Sources: []ir.Source{{Wasm: module.Instr{Bits: 1}}, {Wasm: module.Instr{A: local}}}, Code: []slots.Instruction{
					{Op: literal, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
					{Op: add, Dst: 1, A: 0, B: 1, C: slots.NoSlot},
					{Op: assignment, Source: 1, Dst: dst, A: 1, B: slots.NoSlot, C: slots.NoSlot},
					{Op: slots.ControlBase + uint32(ir.Return), Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
				}}
				if native.Available {
					checkLinearIntegerEntries(t, f)
				}
				for _, arch := range []string{"amd64", "arm64"} {
					registers := map[slots.Slot]byte{0: 3, 1: 12, 2: 13}
					if arch == "arm64" {
						registers = map[slots.Slot]byte{0: 19, 1: 20, 2: 21}
					}
					e := functionEmitter{a: &assembler{arch: arch}, f: f, unmetered: true, registers: registers}
					end, ok := e.combineIntegerConstant(0)
					if !ok || end != 2 {
						t.Fatal("missing local fusion", arch, wide, local, tee, end, ok)
					}
					if arch == "arm64" && local == 0 && !tee {
						if len(e.a.code) != 8 {
							t.Fatal("overwritten literal materialized", arch, wide, e.a.code)
						}
					}
				}
			}
		}
	}
}
