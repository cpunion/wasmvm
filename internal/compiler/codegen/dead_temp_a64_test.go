package codegen

import (
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestARM64PeepholeDeadStoreEliminationAndTrapSafety(t *testing.T) {
	// Sequence 1: straight-line overwrite of [x12, #16] without intervening trap
	// deletes the first store, and redundant store of the same register is removed.
	a := assembler{arch: "arm64", peephole: true, compactBranches: true, labels: make([]int, 1, 8)}
	a.word(0xf9000981) // str x1, [x12, #16]  (dead: overwritten below)
	a.word(0xaa0203e3) // mov x3, x2
	a.word(0xf9000983) // str x3, [x12, #16]  (live overwrite)
	a.word(0xf9000983) // str x3, [x12, #16]  (redundant same-value store)
	a.word(0xd65f03c0) // ret
	code, err := a.finish()
	if err != nil {
		t.Fatal(err)
	}
	stores := 0
	for i := 0; i+4 <= len(code); i += 4 {
		w := binary.LittleEndian.Uint32(code[i:])
		if w&0xffc003e0 == 0xf9000180 {
			stores++
		}
	}
	if stores != 1 {
		t.Fatalf("expected 1 frame store after dead/redundant elimination, got %d (code=%d B)", stores, len(code))
	}

	// Sequence 2: a nonBranchLabel (guard trap PC) between two stores to the
	// same frame slot must preserve the earlier store so trap handlers see it.
	b := assembler{arch: "arm64", peephole: true, compactBranches: true, labels: make([]int, 1, 8)}
	b.word(0xf9000981) // str x1, [x12, #16]  (must survive: precedes trap site)
	trapLbl := b.label()
	b.markNonBranch(trapLbl)
	b.word(0xb9400209) // ldr w9, [x16]       (trapping memory load)
	b.word(0xf9000982) // str x2, [x12, #16]
	b.word(0xd65f03c0) // ret
	code2, err := b.finish()
	if err != nil {
		t.Fatal(err)
	}
	stores2 := 0
	for i := 0; i+4 <= len(code2); i += 4 {
		w := binary.LittleEndian.Uint32(code2[i:])
		if w&0xffc003e0 == 0xf9000180 {
			stores2++
		}
	}
	if stores2 != 2 {
		t.Fatalf("expected both frame stores preserved across trap label, got %d", stores2)
	}
}

func TestARM64DeadTempScratchAllocationAndSemantics(t *testing.T) {
	// Build a high-pressure function (>24 locals plus recycled expression temps)
	// mixing ALU, constant rotate, and select so dead-temp scratch registers
	// (x13/x11) and tempRegisterCosts are exercised end-to-end.
	const numLocals = 24
	const t0 = slots.Slot(numLocals)
	const t1 = slots.Slot(numLocals + 1)
	const t2 = slots.Slot(numLocals + 2)
	const t3 = slots.Slot(numLocals + 3)

	slotTypes := make([]wasm.ValueType, numLocals+4)
	for i := range slotTypes {
		slotTypes[i] = wasm.I32
	}
	sources := []ir.Source{
		{Wasm: module.Instr{Op: 0x6a}},           // 0: i32.add
		{Wasm: module.Instr{Op: 0x73}},           // 1: i32.xor
		{Wasm: module.Instr{Op: 0x41, Bits: 16}}, // 2: i32.const 16
		{Wasm: module.Instr{Op: 0x78}},           // 3: i32.rotr
		{Wasm: module.Instr{Op: 0x1b}},           // 4: select
		{Wasm: module.Instr{Op: 0x21, A: 0}},     // 5: local.set 0
		{Wasm: module.Instr{Op: 0x0f}},           // 6: return
	}
	var code []slots.Instruction
	// Saturate the ARM64 integer register pool with 24 active locals.
	for i := slots.Slot(0); i < numLocals; i++ {
		next := (i + 1) % numLocals
		code = append(code, slots.Instruction{Op: 0x6a, Source: 0, Dst: i, A: i, B: next, C: slots.NoSlot})
	}
	// Pattern 1: two simultaneous in-flight dead temps (t0 in x13, t1 in x11)
	// consumed by add, then fused with const rotate.
	code = append(code,
		slots.Instruction{Op: 0x6a, Source: 0, Dst: t0, A: 0, B: 1, C: slots.NoSlot},
		slots.Instruction{Op: 0x73, Source: 1, Dst: t1, A: 2, B: 3, C: slots.NoSlot},
		slots.Instruction{Op: 0x6a, Source: 0, Dst: t2, A: t0, B: t1, C: slots.NoSlot},
		slots.Instruction{Op: 0x41, Source: 2, Dst: t3, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
		slots.Instruction{Op: 0x78, Source: 3, Dst: t0, A: t2, B: t3, C: slots.NoSlot},
		// Pattern 2: dead temp across select (flushes x11, keeps x13).
		slots.Instruction{Op: 0x1b, Source: 4, Dst: t1, A: t0, B: 4, C: 5},
		slots.Instruction{Op: 0x21, Source: 5, Dst: slots.NoSlot, A: t1, B: slots.NoSlot, C: slots.NoSlot},
		slots.Instruction{Op: slots.ControlBase + uint32(ir.Return), Source: 6, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 0, Count: 1},
	)
	f := &slots.Function{
		LocalCount: numLocals,
		Slots:      slotTypes,
		Sources:    sources,
		Code:       code,
		Args:       []slots.Slot{0},
	}
	cfg := Config{
		Unmetered:     true,
		GuardedMemory: true,
		MemoryCount:   1,
	}
	compiled, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled.Entry.Code) == 0 {
		t.Fatal("empty compiled code")
	}
	if runtime.GOARCH != "arm64" || !native.Available {
		return
	}
	compiledRun, lease, ctx := configuredContext(t, f, cfg)
	args := make([]value.Value, numLocals)
	want := make([]uint32, numLocals)
	for i := 0; i < numLocals; i++ {
		want[i] = uint32(i*7 + 3)
		args[i].Lo = uint64(want[i])
	}
	out, exit, _ := runFunction(t, compiledRun, lease, ctx, args, 0, false, 0)
	if exit != native.Return {
		t.Fatalf("expected Return, got %v", exit)
	}
	for i := 0; i < numLocals; i++ {
		want[i] += want[(i+1)%numLocals]
	}
	v0 := want[0] + want[1]
	v1 := want[2] ^ want[3]
	v2 := v0 + v1
	v3 := (v2 >> 16) | (v2 << 16)
	var sel uint32
	if want[5] != 0 {
		sel = v3
	} else {
		sel = want[4]
	}
	if uint32(out[0].Lo) != sel {
		t.Fatalf("mismatch: got=%#x want=%#x", uint32(out[0].Lo), sel)
	}
}

func TestARM64Stage3CSEBitfieldExtendedAndZeroExt(t *testing.T) {
	// 1. Peephole CSE of repeated add x9, x16, w20, uxtw and add x9, x16, #12.
	a := assembler{arch: "arm64", peephole: true, compactBranches: true, labels: make([]int, 1, 8)}
	a.word(0x8b204209 | 20<<16) // add x9, x16, w20, uxtw
	a.word(0xb9400521)          // ldr w1, [x9, #4]
	a.word(0x8b204209 | 20<<16) // redundant add x9, x16, w20, uxtw (must be deleted)
	a.word(0xb9400922)          // ldr w2, [x9, #8]
	a.word(0x91000209 | 12<<10) // add x9, x16, #12
	a.word(0x91000209 | 12<<10) // redundant add x9, x16, #12 (must be deleted)
	a.word(0xd65f03c0)          // ret
	code, err := a.finish()
	if err != nil {
		t.Fatal(err)
	}
	uxtwAdds, immAdds := 0, 0
	for i := 0; i+4 <= len(code); i += 4 {
		w := binary.LittleEndian.Uint32(code[i:])
		if w&0xffe0ffff == 0x8b204209 {
			uxtwAdds++
		}
		if w&0xffc003ff == 0x91000209 {
			immAdds++
		}
	}
	if uxtwAdds != 1 || immAdds != 1 {
		t.Fatalf("expected 1 uxtw add and 1 imm add after CSE, got uxtw=%d imm=%d", uxtwAdds, immAdds)
	}

	// 2. Signed bitfield extract ((x << 16) >>_s 24), extended-register i64.add/sub
	// with i64.extend_i32_{s,u}, commuted left-hand constant, guarded constant load,
	// and cross-block zeroExt32 elision.
	f := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I64}, Results: []wasm.ValueType{wasm.I64}},
		LocalCount: 4,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I64, wasm.I32, wasm.I64, wasm.I32, wasm.I32, wasm.I32, wasm.I64},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x41, Bits: 16}}, // 0: const 16
			{Wasm: module.Instr{Op: 0x74}},           // 1: i32.shl
			{Wasm: module.Instr{Op: 0x41, Bits: 24}}, // 2: const 24
			{Wasm: module.Instr{Op: 0x75}},           // 3: i32.shr_s
			{Wasm: module.Instr{Op: 0x21, A: 2}},     // 4: local.set 2
			{Wasm: module.Instr{Op: 0xac}},           // 5: i64.extend_i32_s
			{Wasm: module.Instr{Op: 0x7c}},           // 6: i64.add
			{Wasm: module.Instr{Op: 0x21, A: 3}},     // 7: local.set 3
			{Wasm: module.Instr{Op: 0x41, Bits: 5}},  // 8: const 5
			{Wasm: module.Instr{Op: 0x6a}},           // 9: i32.add (left-hand const!)
			{Wasm: module.Instr{Op: 0xad}},           // 10: i64.extend_i32_u (slotZeroExt32!)
			{Wasm: module.Instr{Op: 0x7d}},           // 11: i64.sub
			{Wasm: module.Instr{Op: 0x41, Bits: 64}}, // 12: const 64 (addr)
			{Wasm: module.Instr{Op: 0x28, B: 0}},     // 13: i32.load offset=0
			{Wasm: module.Instr{Op: 0xad}},           // 14: i64.extend_i32_u
			{Wasm: module.Instr{Op: 0x7c}},           // 15: i64.add
			{Wasm: module.Instr{Op: 0x0f}},           // 16: return
		},
		Code: []slots.Instruction{
			{Op: 0x41, Source: 0, Dst: 4, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x74, Source: 1, Dst: 5, A: 0, B: 4, C: slots.NoSlot},
			{Op: 0x41, Source: 2, Dst: 6, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x75, Source: 3, Dst: 5, A: 5, B: 6, C: slots.NoSlot},
			{Op: 0x21, Source: 4, Dst: slots.NoSlot, A: 5, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0xac, Source: 5, Dst: 7, A: 2, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x7c, Source: 6, Dst: 7, A: 1, B: 7, C: slots.NoSlot},
			{Op: 0x21, Source: 7, Dst: slots.NoSlot, A: 7, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x41, Source: 8, Dst: 4, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6a, Source: 9, Dst: 5, A: 4, B: 2, C: slots.NoSlot},
			{Op: 0xad, Source: 10, Dst: 7, A: 5, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x7d, Source: 11, Dst: 3, A: 3, B: 7, C: slots.NoSlot},
			{Op: 0x41, Source: 12, Dst: 4, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x28, Source: 13, Dst: 5, A: 4, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0xad, Source: 14, Dst: 7, A: 5, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x7c, Source: 15, Dst: 3, A: 3, B: 7, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 16, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 0, Count: 1},
		},
		Args: []slots.Slot{3},
	}
	cfg := Config{
		Unmetered:     true,
		GuardedMemory: true,
		MemoryCount:   1,
	}
	for _, arch := range []string{"arm64", "amd64"} {
		c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
		if err != nil {
			t.Fatal(arch, err)
		}
		if arch == "arm64" && (c.FusedIntegers < 3 || c.DirectMemoryOperands < 1) {
			t.Fatalf("expected fused SBFX/ext/const and guarded const mem on arm64, got fused=%d direct=%d", c.FusedIntegers, c.DirectMemoryOperands)
		}
	}
	if !native.Available {
		return
	}
	compiled, lease, ctx := configuredContext(t, f, cfg)
	mem := bindMemory(t, ctx, 65536, 65536)
	var memWord [4]byte
	binary.LittleEndian.PutUint32(memWord[:], 0xdeadbeef)
	if err := mem.Write(64, memWord[:]); err != nil {
		t.Fatal(err)
	}
	in0 := uint32(0x1234fe56)
	in1 := uint64(0x100000000)
	out, exit, _ := runFunction(t, compiled, lease, ctx, []value.Value{{Lo: uint64(in0)}, {Lo: in1}}, 0, false, 0, mem)
	if exit != native.Return {
		t.Fatalf("expected Return, got %v", exit)
	}
	sbfx := int32(in0<<16) >> 24
	got := out[0].Lo
	want := uint64(int64(in1)+int64(sbfx)) - uint64(uint32(5+sbfx)) + uint64(0xdeadbeef)
	if got != want {
		t.Fatalf("mismatch: got=%#x want=%#x", got, want)
	}
}
