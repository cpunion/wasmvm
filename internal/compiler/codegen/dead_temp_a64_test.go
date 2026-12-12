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
	if runtime.GOARCH != "arm64" {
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
