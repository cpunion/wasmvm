package codegen

import (
	"encoding/binary"
	"runtime"
	"testing"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestPeepholeARM64FrameStoreLoadForwarding(t *testing.T) {
	a := assembler{arch: "arm64", longBranches: true, compactBranches: true, peephole: true}
	// add w9, w20, w21 -> str x9, [x12, #64] -> ldr w9, [x12, #64] (eliminated) ->
	// ldr x10, [x12, #64] (rewritten to mov x10, x9) -> ldr x10, [x12, #64] (eliminated) -> ret
	a.word(0x0b150289) // add w9, w20, w21 (32-bit, zero-extends x9)
	a.word(0xf9002189) // str x9, [x12, #64]
	a.word(0xb9404189) // ldr w9, [x12, #64] -> should be removed
	a.word(0xf940218a) // ldr x10, [x12, #64] -> should become mov x10, x9
	a.word(0xf940218a) // ldr x10, [x12, #64] -> should be removed
	a.word(0xd65f03c0) // ret

	code, err := a.finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 16 {
		t.Fatalf("expected 4 instructions (16 bytes), got %d bytes", len(code))
	}
	if got := binary.LittleEndian.Uint32(code[8:]); got != (0xaa0003e0 | 9<<16 | 10) {
		t.Fatalf("expected mov x10, x9 (%#x), got %#x", uint32(0xaa0003e0|9<<16|10), got)
	}
}

func TestPeepholeARM64RespectsBarriersAndClobbers(t *testing.T) {
	a := assembler{arch: "arm64", longBranches: true, compactBranches: true, peephole: true}
	barrier := a.label()
	a.word(0xf9002189) // str x9, [x12, #64]
	a.word(0x52800029) // mov w9, #1 (clobbers x9)
	a.word(0xb9404189) // ldr w9, [x12, #64] -> MUST NOT be removed
	a.mark(barrier)
	a.word(0xb9404189) // ldr w9, [x12, #64] at label -> MUST NOT be removed
	a.word(0xd65f03c0) // ret

	code, err := a.finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 20 {
		t.Fatalf("expected all 5 instructions preserved (20 bytes), got %d bytes", len(code))
	}
	if got := binary.LittleEndian.Uint32(code[8:]); got != 0xb9404189 {
		t.Fatalf("expected clobbered ldr preserved, got %#x", got)
	}
	if got := binary.LittleEndian.Uint32(code[12:]); got != 0xb9404189 {
		t.Fatalf("expected label-barrier ldr preserved, got %#x", got)
	}
}

func TestPolledBackedgeCompareSkipsCsetAndPreservesPollState(t *testing.T) {
	if !native.Available || runtime.GOARCH != "arm64" {
		return
	}
	// Tight loop with a non-trivial memory read so it does not use memoryLoop,
	// exercising compareBranchFallthrough + polled backedge skipped cset.
	sig := module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}
	body := module.Expr{
		{Op: 0x03, Block: -64}, // loop
		{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x22, A: 0},
		{Op: 0x41, Bits: 0}, {Op: 0x4a}, // i32.gt_s
		{Op: 0x0d, A: 0}, // br_if 0
		{Op: 0x0b},
		{Op: 0x20, A: 0}, {Op: 0x0b},
	}
	m := functionFixture(sig, 0, body)
	f := functionModule(t, m).Functions[0]
	compiled, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), Config{Unmetered: true})
	if err != nil {
		t.Fatal(err)
	}
	code, err := native.Publish(compiled.Entry.Code, []uint32{0}, DefaultLimits().MaxCodeBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx, err := native.NewContext(uint64(len(f.Slots))*16, uint64(len(f.Slots))*16, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Close()
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 100})
	if _, exit, err := ctx.Run(lease, 0, native.State{Depth: 1}); err != nil || exit != native.Return {
		t.Fatalf("unexpected result: exit=%v err=%v", exit, err)
	}
	if got := readSlot(t, ctx, 0, 0); got.Lo != 0 {
		t.Fatalf("got %d want 0", got.Lo)
	}
	// Also test cancellation poll mid-loop: must exit with Poll cleanly.
	_ = ir.Source{}
	ctx.Cancel()
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 100})
	if _, exit, err := ctx.Run(lease, 0, native.State{Depth: 1}); err != nil || exit != native.Poll {
		t.Fatalf("expected Poll after Cancel, got exit=%v err=%v", exit, err)
	}
}

func TestHighPressureLeafExtraRegisters(t *testing.T) {
	if !native.GuardPagesSupported() || runtime.GOARCH != "arm64" {
		return
	}
	// Leaf function with 24 locals (> 18) and guarded memory loads.
	sig := module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}
	var body module.Expr
	for i := uint32(1); i < 24; i++ {
		body = append(body,
			module.Instr{Op: 0x20, A: 0},
			module.Instr{Op: 0x28, B: i * 4},
			module.Instr{Op: 0x21, A: i},
		)
	}
	body = append(body, module.Instr{Op: 0x20, A: 1})
	for i := uint32(2); i < 24; i++ {
		body = append(body, module.Instr{Op: 0x20, A: i}, module.Instr{Op: 0x6a})
	}
	body = append(body, module.Instr{Op: 0x0b})
	m := functionFixture(sig, 23, body)
	m.Memories = []module.Limits{{Min: 1, Max: 1, HasMax: true}}
	f := functionModule(t, m).Functions[0]
	compiled, err := CompileFunctionWithConfig("arm64", f, DefaultLimits(), Config{
		Unmetered:            true,
		GuardedMemory:        true,
		MemoryCount:          1,
		MemoryMinimumPages:   1,
		LinkedCallees:        map[uint32]*slots.Function{},
		NativeFrameRegisters: true,
		NativeFunction:       1,
		NativeCallLimits:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, err := native.PublishTrapped(compiled.Entry.Code, []uint32{0}, compiled.TrapSites, DefaultLimits().MaxCodeBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	mem, err := native.NewGuardedMemory(65536, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	raw := make([]byte, 128)
	var want uint32
	for i := uint32(1); i < 24; i++ {
		binary.LittleEndian.PutUint32(raw[i*4:], i*7)
		want += i * 7
	}
	if err := mem.Write(0, raw); err != nil {
		t.Fatal(err)
	}
	ctx, err := native.NewContext(uint64(len(f.Slots))*16, uint64(len(f.Slots))*16, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Close()
	if err := ctx.BindMemory(mem); err != nil {
		t.Fatal(err)
	}
	const viewBytes = nativeabi.CallHeaderBytes + nativeabi.CallFrameBytes
	metadata, err := native.NewMemory(viewBytes, viewBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer metadata.Close()
	data, err := metadata.Buffer()
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint64(data[8:], 1)
	view := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(data))))
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 0})
	st, exit, err := ctx.Run(lease, 0, native.State{Depth: 1, Function: 1, Payload: [4]uint64{0, view, view}})
	if err != nil || exit != native.Return {
		t.Fatalf("exit=%v err=%v", exit, err)
	}
	retPC := st.Payload[0]
	retSlot := f.Args[f.Code[retPC].Extra]
	if got := readSlot(t, ctx, 0, retSlot); uint32(got.Lo) != want {
		t.Fatalf("got %d want %d", uint32(got.Lo), want)
	}
	// Verify guarded trap still works when x17 is reclaimed for guest locals.
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 65536})
	_, exit, err = ctx.Run(lease, 0, native.State{Depth: 1, Function: 1, Payload: [4]uint64{0, view, view}})
	if err != nil || exit != native.Trap {
		t.Fatalf("expected Trap for OOB guarded load, got exit=%v err=%v", exit, err)
	}
}
