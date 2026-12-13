package codegen

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestLinkCallsAndDispatchChunksAcrossBoundaries(t *testing.T) {
	const shift = 4
	const chunkSize = 1 << shift // 16 bytes so multi-byte relocations straddle chunks

	// AMD64 call relocation straddling chunk 0 -> chunk 1 (offset 13..18).
	c0 := make([]byte, chunkSize)
	c1 := make([]byte, chunkSize)
	c0[13] = 0xe9
	chunks := [][]byte{c0, c1}
	if err := LinkCallsChunks("amd64", chunks, shift, 32, []CallRelocation{{Offset: 13, Function: 1}}, map[uint32]uint32{1: 24}); err != nil {
		t.Fatal(err)
	}
	var got [4]byte
	got[0], got[1], got[2], got[3] = c0[14], c0[15], c1[0], c1[1]
	if binary.LittleEndian.Uint32(got[:]) != uint32(24-13-5) {
		t.Fatalf("amd64 cross-chunk call delta mismatch: %x", got)
	}

	// AMD64 dispatch relocation straddling chunk 0 -> chunk 1 (offset 11..18).
	d0 := make([]byte, chunkSize)
	d1 := make([]byte, chunkSize)
	d0[11], d0[12], d0[13] = 0x48, 0x8d, 0x0d
	if err := LinkDispatchChunks("amd64", [][]byte{d0, d1}, shift, 32, []uint32{11}, 24); err != nil {
		t.Fatal(err)
	}
	got[0], got[1], got[2], got[3] = d0[14], d0[15], d1[0], d1[1]
	if binary.LittleEndian.Uint32(got[:]) != uint32(24-11-7) {
		t.Fatalf("amd64 cross-chunk dispatch delta mismatch: %x", got)
	}

	// ARM64 call & dispatch relocations across chunks.
	a0 := make([]byte, chunkSize)
	a1 := make([]byte, chunkSize)
	binary.LittleEndian.PutUint32(a0[12:], 37<<26) // bl
	if err := LinkCallsChunks("arm64", [][]byte{a0, a1}, shift, 32, []CallRelocation{{Offset: 12, Function: 2}}, map[uint32]uint32{2: 28}); err != nil {
		t.Fatal(err)
	}
	if w := binary.LittleEndian.Uint32(a0[12:]); w != (37<<26)|4 {
		t.Fatalf("arm64 chunk call mismatch: %#x", w)
	}
	ad0 := make([]byte, chunkSize)
	ad1 := make([]byte, chunkSize)
	binary.LittleEndian.PutUint32(ad0[8:], 0x1000000a)
	binary.LittleEndian.PutUint32(ad0[12:], 0x5280000e)
	binary.LittleEndian.PutUint32(ad1[0:], 0x72a0000e)
	binary.LittleEndian.PutUint32(ad1[4:], 0x8b0e014a)
	if err := LinkDispatchChunks("arm64", [][]byte{ad0, ad1}, shift, 32, []uint32{8}, 28); err != nil {
		t.Fatal(err)
	}
	if w := binary.LittleEndian.Uint32(ad0[12:]); w != 0x5280000e|(20<<5) {
		t.Fatalf("arm64 chunk dispatch mismatch: %#x", w)
	}

	// Error checks for both architectures and unsupported arch.
	if err := LinkCallsChunks("riscv64", chunks, shift, 32, []CallRelocation{{Offset: 0, Function: 1}}, map[uint32]uint32{1: 4}); !errors.Is(err, wasm.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}
	if err := LinkCallsChunks("amd64", chunks, shift, 32, []CallRelocation{{Offset: 0, Function: 99}}, map[uint32]uint32{}); !errors.Is(err, wasm.ErrInvalid) {
		t.Fatalf("expected ErrInvalid missing target, got %v", err)
	}
	if err := LinkCallsChunks("arm64", [][]byte{make([]byte, 16)}, shift, 16, []CallRelocation{{Offset: 2, Function: 1}}, map[uint32]uint32{1: 4}); !errors.Is(err, wasm.ErrInvalid) {
		t.Fatalf("expected ErrInvalid unaligned arm64, got %v", err)
	}
	if err := LinkDispatchChunks("riscv64", chunks, shift, 32, []uint32{0}, 16); !errors.Is(err, wasm.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported dispatch, got %v", err)
	}
	if err := LinkDispatchChunks("amd64", chunks, shift, 32, []uint32{24}, 16); !errors.Is(err, wasm.ErrInvalid) {
		t.Fatalf("expected ErrInvalid backward dispatch, got %v", err)
	}
	if err := LinkDispatchChunks("arm64", [][]byte{make([]byte, 32)}, shift, 32, []uint32{0}, 16); !errors.Is(err, wasm.ErrInvalid) {
		t.Fatalf("expected ErrInvalid bad arm64 template, got %v", err)
	}
}

func TestSparseContinuationDispatchAndOmitOffsets(t *testing.T) {
	// Function with only 1 resumable PC (pc=0) and 6 instructions -> exercises sparse dispatch + OmitOffsets.
	f := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.FuncRef},
		LocalCount: 1,
		Args:       []slots.Slot{1},
		Code: []slots.Instruction{
			{Op: 0x20, Dst: 1, Source: 0},
			{Op: 0x41, Dst: 1, Source: 1},
			{Op: slots.ControlBase + uint32(ir.Return), Extra: 0, Count: 1, Source: 2},
		},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x20, A: 0}},
			{Wasm: module.Instr{Op: 0x41, Bits: 7}},
			{Wasm: module.Instr{Op: 0x0b}},
		},
	}
	for _, arch := range []string{"arm64", "amd64"} {
		out, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), Config{
			Unmetered:        true,
			OmitOffsets:      true,
			ResumablePCsOnly: true,
		})
		if err != nil {
			t.Fatal(arch, err)
		}
		if len(out.ReferenceSlots) != 0 || len(out.PrivatePollOffsets) != 0 || len(out.Offsets) != 0 {
			t.Fatalf("%s OmitOffsets retained metadata: refs=%d polls=%d offs=%d", arch, len(out.ReferenceSlots), len(out.PrivatePollOffsets), len(out.Offsets))
		}
	}
}
