package codegen

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestNativeFrameRegistersRequireUnmeteredLinkedBodies(t *testing.T) {
	f := leafFixture(0x6a, nil)
	for _, arch := range []string{"amd64", "arm64"} {
		for _, config := range []Config{
			{NativeCallLimits: true},
			{NativeCallLimits: true, NativeFrameRegisters: true, Unmetered: true, LinkedCallees: map[uint32]*slots.Function{7: f}},
			{NativeFrameRegisters: true},
			{NativeFrameRegisters: true, Unmetered: true},
			{NativeFrameRegisters: true, LinkedCallees: map[uint32]*slots.Function{7: f}},
			{NativeFunction: 1, Unmetered: true},
			{NativeFunction: 1<<32 + 1, Unmetered: true, NativeFrameRegisters: true, LinkedCallees: map[uint32]*slots.Function{7: f}},
		} {
			if _, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), config); !errors.Is(err, wasm.ErrInvalid) {
				t.Fatal(arch, config, err)
			}
		}
	}
}

func TestGuardedLoopPreservesLinkedCallState(t *testing.T) {
	f := coalescedValueLoopFixture(false)
	tail := slices.Clone(f.Code[len(f.Code)-4:])
	f.Code = f.Code[:len(f.Code)-4]
	source := uint32(len(f.Sources))
	f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: 0x6a}})
	// Keep independent live-in integers under pressure across the backedge.
	for range 24 {
		s := slots.Slot(len(f.Slots))
		f.Slots = append(f.Slots, wasm.I32)
		f.Args = append(f.Args, s)
		f.Code = append(f.Code, slots.Instruction{Op: 0x6a, Source: source, Dst: s, A: s, B: 1, C: slots.NoSlot})
	}
	f.LocalCount = uint32(len(f.Slots))
	tail[len(tail)-1].Count = uint32(len(f.Args))
	f.Code = append(f.Code, tail...)
	f.Edges[1].PC = uint32(len(f.Code) - 1)

	config := Config{Unmetered: true, MemoryMinimumPages: 1, NativeFrameRegisters: true, NativeFunction: 2, LinkedCallees: map[uint32]*slots.Function{}}
	for _, arch := range []string{"amd64", "arm64"} {
		compiled, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), config)
		if err != nil {
			t.Fatal(arch, err)
		}
		save := binary.LittleEndian.AppendUint32(nil, 0xa9be73fb)
		save = binary.LittleEndian.AppendUint32(save, 0xf9000bfa)
		if bytes.Contains(compiled.Entry.Code, save) != (arch == "arm64") {
			t.Fatal(arch, "unexpected call-state reservation")
		}
	}
	if !native.Available || runtime.GOARCH != "arm64" {
		return
	}
	compiled, run, ctx := configuredContext(t, f, config)
	pollCode, err := native.Publish(forcePrivateLoopPoll(t, compiled, runtime.GOARCH), []uint32{0}, DefaultLimits().MaxCodeBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pollCode.Close)
	poll, err := pollCode.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poll.Close)
	_, reference, ref := functionContext(t, f)
	memory, refMemory := bindMemory(t, ctx, 65536, 65536), bindMemory(t, ref, 65536, 65536)
	const viewBytes = nativeabi.CallHeaderBytes + nativeabi.CallFrameBytes
	metadata, err := native.NewMemory(viewBytes, viewBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(metadata.Close)
	data, err := metadata.Buffer()
	if err != nil {
		t.Fatal(err)
	}
	view := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(data))))
	for _, tc := range []struct {
		entry        *native.Lease
		address, top uint64
		budget       uint64
		want         native.Exit
	}{
		{run, 16, 0, 1000, native.Return},
		{poll, 65536 - 48, 1, uint64(len(f.Code) - 2), native.Poll},
		{run, 65536 - 47, 1, 1000, native.Trap},
	} {
		binary.LittleEndian.PutUint64(data, tc.top)
		binary.LittleEndian.PutUint64(data[8:], 1)
		for i := range f.Slots {
			v := value.Value{Lo: uint64(100 + i)}
			if i == 0 {
				v.Lo = tc.address
			} else if i == 1 {
				v.Lo = 0
			}
			writeSlot(t, ctx, 16, slots.Slot(i), v)
			writeSlot(t, ref, 16, slots.Slot(i), v)
		}
		state := native.State{Used: 16, Depth: tc.top + 1, Fuel: 42, Budget: tc.budget, Payload: [4]uint64{0, view, view}}
		oracle := state
		got, err := ctx.RunState(tc.entry, 0, &state)
		want, refErr := ref.RunState(reference, 0, &oracle)
		if err != nil || refErr != nil || got != tc.want || got != want {
			t.Fatal(got, want, tc.want, err, refErr)
		}
		if state.Used != 16 || state.Depth != tc.top+1 || state.Function != 1 || state.Fuel != 42 || binary.LittleEndian.Uint64(data) != tc.top {
			t.Fatal(got, "call state", state, binary.LittleEndian.Uint64(data))
		}
		if state.Continuation != oracle.Continuation || state.Payload[0] != oracle.Payload[0] || state.Source != oracle.Source {
			t.Fatal(got, "continuation and trap state", state, oracle)
		}
		for i := range f.Slots {
			if a, b := readSlot(t, ctx, 16, slots.Slot(i)), readSlot(t, ref, 16, slots.Slot(i)); a != b {
				t.Fatal(got, "slot", i, a, b)
			}
		}
		var actual, expected [48]byte
		offset := min(tc.address, 65536-48)
		if err := memory.Read(offset, actual[:]); err != nil {
			t.Fatal(err)
		}
		if err := refMemory.Read(offset, expected[:]); err != nil || actual != expected {
			t.Fatal(got, actual, expected, err)
		}
	}
}

func TestNativeFrameStateIsExcludedFromGuestAllocation(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, memory := range []bool{false, true} {
			e := functionEmitter{a: &assembler{arch: arch}, usesMemory: memory}
			ordinary := slices.Clone(e.integerRegisterPool())
			e.frameRegisters = true
			reserved := []byte{e.callReg(callUsed), e.callReg(callDepth), e.callReg(callTop)}
			want := slices.DeleteFunc(ordinary, func(r byte) bool { return slices.Contains(reserved, r) })
			if got := e.integerRegisterPool(); !slices.Equal(got, want) {
				t.Fatal(arch, memory, got, want)
			}
			for _, r := range e.spareCallerRegisters() {
				if slices.Contains(reserved, r) {
					t.Fatal("frame state overlaps leaf scratch", arch, r)
				}
			}
		}
	}
}

func TestLeafCallRegistersPreserveCallStateOnLinkedCallsAndExits(t *testing.T) {
	// Build a 20-slot leaf callee (no calls) that touches all 20 slots so ARM64
	// allocates x26..x28 via leafCallRegisters, and a caller that invokes it via
	// linkedCall and verifies both scalar and multi-value returns plus traps.
	buildLeaf := func(results int, trapOnZero bool) *slots.Function {
		f := &slots.Function{
			Signature: module.FuncType{
				Params:  []wasm.ValueType{wasm.I32, wasm.I32},
				Results: make([]wasm.ValueType, results),
			},
			LocalCount: 20,
			Slots:      make([]wasm.ValueType, 20),
		}
		for i := range f.Slots {
			f.Slots[i] = wasm.I32
		}
		for i := range results {
			f.Signature.Results[i] = wasm.I32
		}
		addSrc := uint32(0)
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: 0x6a, Offset: 100}})
		divSrc := uint32(1)
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: 0x6d, Offset: 101}})
		constSrc := uint32(2)
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: 0x41, Bits: 1, Offset: 102}})
		retSrc := uint32(3)
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Offset: 103}})
		if trapOnZero {
			f.Code = append(f.Code, slots.Instruction{Op: 0x6d, Source: divSrc, Dst: 2, A: 0, B: 1, C: slots.NoSlot})
		}
		for i := slots.Slot(2); i < 20; i++ {
			f.Code = append(f.Code,
				slots.Instruction{Op: 0x41, Source: constSrc, Dst: i, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
				slots.Instruction{Op: 0x6a, Source: addSrc, Dst: i, A: i, B: i - 1, C: slots.NoSlot},
			)
		}
		for i := slots.Slot(2); i < 20; i++ {
			f.Code = append(f.Code, slots.Instruction{Op: 0x6a, Source: addSrc, Dst: 0, A: 0, B: i, C: slots.NoSlot})
		}
		for i := range results {
			f.Args = append(f.Args, slots.Slot(i))
		}
		f.Code = append(f.Code, slots.Instruction{
			Op:     slots.ControlBase + uint32(ir.Return),
			Source: retSrc,
			Dst:    slots.NoSlot,
			A:      slots.NoSlot,
			B:      slots.NoSlot,
			C:      slots.NoSlot,
			Count:  uint32(results),
		})
		return f
	}
	for _, results := range []int{0, 1, 2} {
		for _, trapOnZero := range []bool{false, true} {
			callee := buildLeaf(results, trapOnZero)
			caller := &slots.Function{
				Signature: module.FuncType{
					Params:  []wasm.ValueType{wasm.I32, wasm.I32},
					Results: callee.Signature.Results,
				},
				LocalCount: 4,
				Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32},
				Sources: []ir.Source{
					{Wasm: module.Instr{Op: 0x10, A: 1, Offset: 200}, Outputs: callee.Signature.Results},
					{Wasm: module.Instr{Offset: 201}},
				},
				Args: []slots.Slot{0, 1},
			}
			for i := range results {
				caller.Args = append(caller.Args, slots.Slot(2+i))
			}
			retExtra := uint32(len(caller.Args))
			for i := range results {
				caller.Args = append(caller.Args, slots.Slot(2+i))
			}
			caller.Code = []slots.Instruction{
				{Op: 0x10, Source: 0, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 0, Count: 2},
				{Op: slots.ControlBase + uint32(ir.Return), Source: 1, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: retExtra, Count: uint32(results)},
			}
			linked := map[uint32]*slots.Function{0: caller, 1: callee}
			cfgCaller := Config{Unmetered: true, NativeFrameRegisters: true, NativeFunction: 1, NativeCallLimits: true, LinkedCallees: linked}
			cfgCallee := Config{Unmetered: true, NativeFrameRegisters: true, NativeFunction: 2, NativeCallLimits: true, LinkedCallees: linked}
			c0, err := CompileFunctionWithConfig("arm64", caller, DefaultLimits(), cfgCaller)
			if err != nil {
				t.Fatal(results, trapOnZero, err)
			}
			c1, err := CompileFunctionWithConfig("arm64", callee, DefaultLimits(), cfgCallee)
			if err != nil {
				t.Fatal(results, trapOnZero, err)
			}
			save := binary.LittleEndian.AppendUint32(nil, 0xa9be73fb)
			save = binary.LittleEndian.AppendUint32(save, 0xf9000bfa)
			if !bytes.Contains(c1.Entry.Code, save) {
				t.Fatal("arm64 leaf function did not save call registers", results, trapOnZero)
			}
			if !native.Available || runtime.GOARCH != "arm64" {
				continue
			}
			// Link caller and callee into one code buffer and execute via native.Context.
			pad := (len(c0.Entry.Code) + 15) &^ 15
			buf := make([]byte, pad+len(c1.Entry.Code))
			copy(buf, c0.Entry.Code)
			copy(buf[pad:], c1.Entry.Code)
			if err := LinkCalls("arm64", buf, c0.CallRelocations, map[uint32]uint32{1: uint32(pad) + c1.LinkedEntry}); err != nil {
				t.Fatal(err)
			}
			code, err := native.Publish(buf, []uint32{0, uint32(pad)}, DefaultLimits().MaxCodeBytes)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(code.Close)
			lease, err := code.Acquire()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lease.Close)
			ctx, err := native.NewContext(65536, 65536, 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ctx.Close)
			const viewBytes = nativeabi.CallHeaderBytes + 4*nativeabi.CallFrameBytes
			meta, err := native.NewMemory(viewBytes, viewBytes)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(meta.Close)
			mdata, err := meta.Buffer()
			if err != nil {
				t.Fatal(err)
			}
			view := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(mdata))))
			binary.LittleEndian.PutUint64(mdata[0:], 0)
			binary.LittleEndian.PutUint64(mdata[8:], 4)
			binary.LittleEndian.PutUint64(mdata[16:], 65536)
			binary.LittleEndian.PutUint64(mdata[24:], 16)
			binary.LittleEndian.PutUint64(mdata[32:], 0)

			arg1 := uint64(5)
			wantExit := native.Return
			if trapOnZero {
				arg1 = 0
				wantExit = native.Trap
			}
			writeSlot(t, ctx, 16, 0, value.Value{Lo: 10})
			writeSlot(t, ctx, 16, 1, value.Value{Lo: arg1})
			st := native.State{Used: 16, Depth: 1, Payload: [4]uint64{0, view, view}}
			gotExit, err := ctx.RunState(lease, 0, &st)
			if err != nil || gotExit != wantExit {
				t.Fatalf("results=%d trap=%v exit=%v want=%v err=%v state=%+v", results, trapOnZero, gotExit, wantExit, err, st)
			}
			if !trapOnZero {
				if st.Used != 16 || st.Depth != 1 || binary.LittleEndian.Uint64(mdata[0:]) != 0 {
					t.Fatalf("call state corrupted: state=%+v top=%d", st, binary.LittleEndian.Uint64(mdata[0:]))
				}
				if results >= 1 {
					// sum_{i=2..19} (arg1 + i - 1) + 10 = 10 + 18*5 + (1+..+18) = 10 + 90 + 171 = 271
					if got := readSlot(t, ctx, 16, 2).Lo; got != 271 {
						t.Fatalf("results=%d got r0=%d want 271", results, got)
					}
				}
				if results >= 2 {
					if got := readSlot(t, ctx, 16, 3).Lo; got != 5 {
						t.Fatalf("results=%d got r1=%d want 5", results, got)
					}
				}
			} else {
				// Trap inside callee: Used advanced by 4*16=64 -> 80, Depth=2, top=1, Function=1.
				if st.Used != 80 || st.Depth != 2 || st.Function != 1 || binary.LittleEndian.Uint64(mdata[0:]) != 1 {
					t.Fatalf("trap call state corrupted: state=%+v top=%d", st, binary.LittleEndian.Uint64(mdata[0:]))
				}
			}
		}
	}
}

func TestARM64ConstWordsMatchesAconstAndOmitOffsets(t *testing.T) {
	cases := []uint64{
		0, 1, 0xffff, 0x10000, 0x12340000, 0x12345678, 0xffff0000, 0xffffffff,
		0x00000001_00000000, 0xffffffff_00000000, 0xffffffff_12345678, 0xffffffff_ffffffff,
		0x12345678_9abcdef0, 0xffff1234_ffff5678, 0x00001234_00005678,
	}
	for _, v := range cases {
		probe := assembler{arch: "arm64"}
		probe.aconst(1, v, v > math.MaxUint32)
		if got, want := arm64ConstWords(v), uint64(len(probe.code)/4); got != want {
			t.Fatalf("arm64ConstWords(%#x) = %d, want %d", v, got, want)
		}
	}
	f := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		LocalCount: 1,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32},
		Args:       []slots.Slot{1},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x41, Bits: 7}},
			{Wasm: module.Instr{Op: 0x6a}},
			{Wasm: module.Instr{Op: 0x0f}},
		},
		Code: []slots.Instruction{
			{Op: 0x41, Source: 0, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6a, Source: 1, Dst: 1, A: 0, B: 1, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 2, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 0, Count: 1},
		},
	}
	var c Compiler
	for _, arch := range []string{"amd64", "arm64"} {
		withOff, err := c.CompileFunction(arch, f, DefaultLimits(), Config{Unmetered: true})
		if err != nil || len(withOff.Offsets) != len(f.Code) {
			t.Fatalf("%s with offsets: err=%v offsets=%d", arch, err, len(withOff.Offsets))
		}
		noOff, err := c.CompileFunction(arch, f, DefaultLimits(), Config{Unmetered: true, OmitOffsets: true})
		if err != nil || len(noOff.Offsets) != 0 {
			t.Fatalf("%s omit offsets: err=%v offsets=%d", arch, err, len(noOff.Offsets))
		}
		if !slices.Equal(withOff.Entry.Code, noOff.Entry.Code) {
			t.Fatalf("%s OmitOffsets changed emitted machine code", arch)
		}
	}
}

func TestFastLeafNeverSavesLoopCallRegisters(t *testing.T) {
	// FastLeaf functions with >10 slots already save/restore x26..x28 in their
	// own prologue/epilogue and use x26..x28 as ordinary guest registers.
	// usesLoopCallRegisters must return false so guarded memory loops inside a
	// FastLeaf never emit saveLoopCallRegisters/restoreLoopCallRegisters (which
	// would shift sp relative to x12 and clobber updated guest values on exit).
	plan := &registerPlan{homes: map[slots.Slot]byte{0: 26, 1: 27, 2: 28}}
	eFast := functionEmitter{a: &assembler{arch: "arm64"}, frameRegisters: true, fastLeaf: true}
	if eFast.usesLoopCallRegisters(plan) {
		t.Fatal("usesLoopCallRegisters returned true for fastLeaf")
	}
	eOrd := functionEmitter{a: &assembler{arch: "arm64"}, frameRegisters: true, fastLeaf: false}
	if !eOrd.usesLoopCallRegisters(plan) {
		t.Fatal("usesLoopCallRegisters returned false for non-fastLeaf")
	}

	// Regression fixture: sha256-clang.wasm fn 1 (28 slots, 2 proven memory loops)
	// compiled as an ARM64 FastLeaf must not emit stp x27,x28,[sp,#-32]! (0xa9be73fb)
	// or ldp x27,x28,[sp],#32 (0xa8c273fb).
	raw, err := os.ReadFile("../../../benchmarks/applications/fixtures/sha256-clang.wasm")
	if err != nil {
		t.Fatal(err)
	}
	d, err := decode.Decode(raw, decode.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	m := functionModule(t, d)
	fn1 := m.Functions[1]
	cfg := Config{
		Unmetered:            true,
		NativeFrameRegisters: true,
		NativeCallLimits:     true,
		NativeFunction:       2,
		GuardedMemory:        true,
		ResumablePCsOnly:     true,
		StickyCancel:         true,
		PinMemoryBase:        true,
		EmitFastLeaf:         true,
		CalleeSavedCalls:     true,
		OmitOffsets:          true,
		SharedDispatch:       true,
		FunctionCount:        2,
		MemoryCount:          1,
		MemoryMinimumPages:   2,
		MemoryPageSizes:      []uint64{65536},
		SharedMemories:       []bool{false},
		LinkedCallees:        map[uint32]*slots.Function{0: m.Functions[0], 1: fn1},
	}
	cf, err := CompileFunctionWithConfig("arm64", fn1, DefaultLimits(), cfg)
	if err != nil {
		t.Fatalf("compile sha256-clang fn1: %v", err)
	}
	if !cf.HasFastLeaf {
		t.Fatal("expected sha256-clang fn1 to compile as FastLeaf")
	}
	for off := 0; off+4 <= len(cf.Entry.Code); off += 4 {
		w := binary.LittleEndian.Uint32(cf.Entry.Code[off:])
		if w == 0xa9be73fb || w == 0xa8c273fb {
			t.Fatalf("FastLeaf emitted loop call-register save/restore word %#08x at +%d", w, off)
		}
	}
}
