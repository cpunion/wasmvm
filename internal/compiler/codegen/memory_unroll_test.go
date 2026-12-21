package codegen

import (
	"bytes"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func unrollFixture(padding int, reversed, constant bool, limit uint32) *slots.Function {
	f := &slots.Function{LocalCount: 3, Slots: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32, wasm.I32}}
	add := func(op uint32, dst, a, b slots.Slot, bits uint64) {
		f.Code = append(f.Code, slots.Instruction{Op: op, Source: uint32(len(f.Sources)), Dst: dst, A: a, B: b, C: slots.NoSlot})
		f.Sources = append(f.Sources, ir.Source{Wasm: module.Instr{Op: op, Bits: bits, Offset: uint64(len(f.Sources)) + 100}})
	}
	add(0x20, 3, slots.NoSlot, slots.NoSlot, 0)
	add(0x41, 4, slots.NoSlot, slots.NoSlot, 255)
	add(0x71, 3, 3, 4, 0)
	add(0x28, 4, 3, slots.NoSlot, 0)
	add(0x41, 5, slots.NoSlot, slots.NoSlot, 1)
	add(0x6a, 4, 4, 5, 0)
	add(0x36, slots.NoSlot, 3, 4, 0)
	add(0x6a, 2, 2, 4, 0)
	add(0x6a, 0, 0, 5, 0)
	for range padding {
		add(1, slots.NoSlot, slots.NoSlot, slots.NoSlot, 0)
	}
	bound := slots.Slot(1)
	if constant {
		add(0x41, 5, slots.NoSlot, slots.NoSlot, uint64(limit))
		bound = 5
	}
	op := uint32(0x49)
	if reversed {
		op = 0x4f
	}
	add(op, 6, 0, bound, 0)
	add(slots.ControlBase+uint32(ir.If), slots.NoSlot, 6, slots.NoSlot, 0)
	f.Code[len(f.Code)-1].Count = 2
	f.Edges = []slots.Edge{{PC: 0}, {PC: uint32(len(f.Code))}}
	if reversed {
		f.Edges[0], f.Edges[1] = f.Edges[1], f.Edges[0]
	}
	add(slots.ControlBase+uint32(ir.Return), slots.NoSlot, slots.NoSlot, slots.NoSlot, 0)
	f.Code[len(f.Code)-1].Count = uint32(len(f.Slots))
	for i := range f.Slots {
		f.Args = append(f.Args, slots.Slot(i))
	}
	return f
}

func TestMemoryUnrollSelectionAndCodeBudget(t *testing.T) {
	for _, padding := range []int{0, 21, 22, 53, 54, 116, 117} {
		f := unrollFixture(padding, false, false, 0)
		for _, arch := range []string{"amd64", "arm64"} {
			config := Config{Unmetered: true, MemoryMinimumPages: 1}
			c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), config)
			copies := uint32(8)
			if len(f.Code)-1 > 32 {
				copies = 4
			}
			if len(f.Code)-1 > 64 {
				copies = 2
			}
			if err != nil || c.UnrolledLoops != 1 || c.UnrolledCopies != copies || copies*uint32(len(f.Code)-1) > 256 {
				t.Fatal(arch, padding, c, err)
			}
			limits := DefaultLimits()
			limits.MaxCodeBytes = uint64(len(c.Entry.Code))
			if _, err := CompileFunctionWithConfig(arch, f, limits, config); err != nil {
				t.Fatal(err)
			}
			limits.MaxCodeBytes--
			if c, err := CompileFunctionWithConfig(arch, f, limits, config); c != nil || err == nil {
				t.Fatal("unrolled code exceeded budget", c, err)
			}
		}
	}
}

func TestMemoryUnrollColdEntriesRemaindersAndWrap(t *testing.T) {
	if !native.Available {
		return
	}
	for _, reversed := range []bool{false, true} {
		for _, constant := range []bool{false, true} {
			padding := 0
			if reversed {
				padding = 54
			}
			f := unrollFixture(padding, reversed, constant, 17)
			c, lease, ctx := configuredContext(t, f, Config{Unmetered: true, MemoryMinimumPages: 1})
			_, refLease, ref := functionContext(t, f, true)
			if c.UnrolledLoops != 1 {
				t.Fatal("unroll not exercised")
			}
			memory, refMemory := bindMemory(t, ctx, 65536, 65536), bindMemory(t, ref, 65536, 65536)
			initial, gotBytes, wantBytes := make([]byte, 65536), make([]byte, 65536), make([]byte, 65536)
			for i := range initial {
				initial[i] = byte(i*193 + 127)
			}
			for pc := range f.Code {
				for _, input := range [][3]uint64{{0, 0, 0}, {0, 1, 100}, {0, 2, 255}, {0, 3, 0}, {0, 4, 0}, {0, 5, 0}, {0, 7, 0}, {0, 8, 0}, {0, 9, 0}, {0, 15, 0}, {0, 16, 0}, {0, 17, 0}, {3, 8, 9}, {7, 3, 3}, {0xffffffff, 4, 200}, {1<<32 | 2, 1<<32 | 5, 0xffffffff}} {
					memory.Write(0, initial)
					refMemory.Write(0, initial)
					for s := range f.Slots {
						bits := uint64(s*17 + 5)
						if s < 2 {
							bits = input[s]
						} else if s == 3 {
							bits = input[2]
						}
						writeSlot(t, ctx, 16, slots.Slot(s), value.Value{Lo: bits})
						writeSlot(t, ref, 16, slots.Slot(s), value.Value{Lo: bits})
					}
					state := native.State{Used: 16, Depth: 1, Continuation: uint64(pc)}
					ctx.SetState(state)
					ref.SetState(state)
					got, err := ctx.Enter(lease, 0)
					want, refErr := ref.Enter(refLease, 0)
					gs, _ := ctx.State()
					ws, _ := ref.State()
					if err != nil || refErr != nil || got != want || gs != ws {
						t.Fatal("unroll state/trap", reversed, constant, pc, input, got, want, gs, ws, err, refErr)
					}
					for s := range f.Slots {
						if got, want := readSlot(t, ctx, 16, slots.Slot(s)), readSlot(t, ref, 16, slots.Slot(s)); got != want {
							t.Fatal("unroll frame", reversed, constant, pc, input, s, got, want)
						}
					}
					memory.Read(0, gotBytes)
					refMemory.Read(0, wantBytes)
					if !bytes.Equal(gotBytes, wantBytes) {
						t.Fatal("unroll memory effects", reversed, constant, pc, input)
					}
				}
			}
		}
	}
}

func TestMemoryUnrollRejectsUnprovedGroups(t *testing.T) {
	for _, kind := range []string{"metered", "minimum", "indexed-shared", "shared-helper", "long", "step", "limit-write", "predicate", "edge-move", "unproven-load", "mask", "trap", "invariant-address", "dependent-address", "subword-load", "subword-store"} {
		f := unrollFixture(0, false, false, 0)
		config := Config{Unmetered: true, MemoryMinimumPages: 1}
		switch kind {
		case "metered":
			config.Unmetered = false
		case "minimum":
			config.MemoryMinimumPages = 0
		case "indexed-shared":
			config.NativeThreads, config.MemoryCount, config.SharedMemories = true, 2, []bool{true, true}
			f.Sources[3].Wasm.Memory, f.Sources[6].Wasm.Memory = 1, 1
		case "shared-helper":
			config.MemoryCount, config.SharedMemories = 1, []bool{true}
		case "long":
			f = unrollFixture(118, false, false, 0)
		case "step":
			f.Sources[4].Wasm.Bits = 2
		case "limit-write":
			f.Code[7].Dst = 1
		case "predicate":
			f.Code[len(f.Code)-3].Op = 0x47
		case "edge-move":
			f.Edges[0].Count = 1
			f.Moves = []slots.Move{{Dst: 0, Src: 0}}
		case "unproven-load":
			f.Sources[3].Wasm.B = 65536
		case "mask":
			f.Sources[1].Wasm.Bits = 0xffffffff
		case "trap":
			f.Code[7].Op = 0x6d
		case "invariant-address":
			f.Code[0].Op, f.Sources[0].Wasm.Op = 0x41, 0x41
		case "dependent-address":
			f.Code[6].A = 4
		case "subword-load":
			f = unrollFixture(40, false, false, 0)
			f.Code[3].Op, f.Sources[3].Wasm.Op = 0x2d, 0x2d
		case "subword-store":
			f = unrollFixture(40, false, false, 0)
			f.Code[6].Op, f.Sources[6].Wasm.Op = 0x3a, 0x3a
		}
		for _, arch := range []string{"amd64", "arm64"} {
			c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), config)
			if err != nil || c.UnrolledLoops != 0 {
				t.Fatal(kind, arch, c, err)
			}
		}
	}
}

func TestMemoryUnrollCancellation(t *testing.T) {
	if !native.Available {
		return
	}
	for _, test := range []struct {
		name    string
		padding int
	}{{"eight", 0}, {"four", 22}, {"two", 54}} {
		t.Run(test.name, func(t *testing.T) {
			f := unrollFixture(test.padding, false, false, 0)
			c, lease, ctx := configuredContext(t, f, Config{Unmetered: true, MemoryMinimumPages: 1})
			if c.UnrolledLoops != 1 {
				t.Fatal("cancellation fixture not unrolled")
			}
			bindMemory(t, ctx, 65536, 65536)
			writeSlot(t, ctx, 16, 1, value.Value{Lo: 0xffffffff})
			ctx.SetState(native.State{Used: 16, Depth: 1})
			done := make(chan native.Exit, 1)
			go func() {
				exit, err := ctx.Enter(lease, 0)
				if err != nil {
					t.Error(err)
				}
				done <- exit
			}()
			defer ctx.Cancel()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := ctx.State(); err == native.ErrBusy {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("unrolled loop did not start")
				}
				runtime.Gosched()
			}
			ctx.Cancel()
			select {
			case exit := <-done:
				state, err := ctx.State()
				if err != nil || exit != native.Poll || state.Continuation >= uint64(len(f.Code)) {
					t.Fatal("unrolled loop lost original cancellation PC", exit, state, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("unrolled loop missed cancellation")
			}
		})
	}
}

func TestMemoryUnrollVectorSubwordSplatFixture(t *testing.T) {
	raw, err := os.ReadFile("../../../benchmarks/native/runtime-fixtures/simd-memory-widen.wasm")
	if err != nil {
		t.Fatal(err)
	}
	d, err := decode.Decode(raw, decode.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	f := functionModule(t, d).Functions[0]
	for _, arch := range []string{"amd64", "arm64"} {
		c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), Config{Unmetered: true, MemoryMinimumPages: 1})
		if err != nil || c.UnrolledLoops != 1 || c.UnrolledCopies < 4 {
			t.Fatal("simd-memory-widen was not unrolled", arch, c.UnrolledLoops, c.UnrolledCopies, err)
		}
	}
	if !native.Available {
		return
	}
	_, lease, ctx := configuredContext(t, f, Config{Unmetered: true, MemoryMinimumPages: 1})
	_, refLease, ref := configuredContext(t, f, Config{Unmetered: true})
	mem, refMem := bindMemory(t, ctx, 65536, 65536), bindMemory(t, ref, 65536, 65536)
	initial := make([]byte, 65536)
	for i := range initial {
		initial[i] = byte(i*13 + 7)
	}
	mem.Write(0, initial)
	refMem.Write(0, initial)
	for _, tc := range []struct{ seed, iters uint64 }{{1, 1}, {7, 7}, {13, 8}, {29, 33}, {99, 257}} {
		for s := range f.Slots {
			writeSlot(t, ctx, 16, slots.Slot(s), value.Value{})
			writeSlot(t, ref, 16, slots.Slot(s), value.Value{})
		}
		writeSlot(t, ctx, 16, 0, value.Value{Lo: tc.seed})
		writeSlot(t, ref, 16, 0, value.Value{Lo: tc.seed})
		writeSlot(t, ctx, 16, 1, value.Value{Lo: tc.iters})
		writeSlot(t, ref, 16, 1, value.Value{Lo: tc.iters})
		state := native.State{Used: 16, Depth: 1}
		gs, ge, err := ctx.Run(lease, 0, state)
		ws, we, refErr := ref.Run(refLease, 0, state)
		if err != nil || refErr != nil || ge != we || gs != ws {
			t.Fatal(tc, ge, we, gs, ws, err, refErr)
		}
		ret := f.Code[gs.Payload[0]]
		if a, b := readSlot(t, ctx, 16, slots.Slot(f.Args[ret.Extra])), readSlot(t, ref, 16, slots.Slot(f.Args[ret.Extra])); a != b {
			t.Fatal("simd-memory-widen unrolled mismatch", tc, a, b)
		}
	}
}

func TestFoldProvenAddressBiasAndCountedUnrollParity(t *testing.T) {
	fixtures := []struct {
		name       string
		path       string
		wantUnroll uint32
	}{
		{"narrow-unaligned", "../../../benchmarks/native/memory-fixtures/narrow-unaligned.wasm", 1},
		{"float64-unaligned", "../../../benchmarks/native/memory-fixtures/float64-unaligned.wasm", 1},
		{"memory-load-store", "../../../benchmarks/embedded/fixtures/memory-load-store.wasm", 2},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			raw, err := os.ReadFile(fx.path)
			if err != nil {
				t.Fatal(err)
			}
			d, err := decode.Decode(raw, decode.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			f := functionModule(t, d).Functions[0]
			for _, arch := range []string{"amd64", "arm64"} {
				c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), Config{Unmetered: true, MemoryMinimumPages: 1})
				if err != nil {
					t.Fatalf("%s/%s: %v", fx.name, arch, err)
				}
				if c.UnrolledLoops < fx.wantUnroll {
					t.Fatalf("%s/%s: expected at least %d unrolled loops, got %d", fx.name, arch, fx.wantUnroll, c.UnrolledLoops)
				}
			}
			if !native.Available {
				return
			}
			_, lease, ctx := configuredContext(t, f, Config{Unmetered: true, MemoryMinimumPages: 1})
			_, refLease, ref := configuredContext(t, f, Config{Unmetered: true})
			bindMemory(t, ctx, 65536, 65536)
			bindMemory(t, ref, 65536, 65536)
			for _, tc := range []struct{ seed, iters uint64 }{{0, 1}, {1, 2}, {7, 3}, {13, 4}, {29, 7}, {41, 8}, {53, 9}, {99, 17}, {305419896, 257}} {
				for s := range f.Slots {
					writeSlot(t, ctx, 16, slots.Slot(s), value.Value{})
					writeSlot(t, ref, 16, slots.Slot(s), value.Value{})
				}
				writeSlot(t, ctx, 16, 0, value.Value{Lo: tc.seed})
				writeSlot(t, ref, 16, 0, value.Value{Lo: tc.seed})
				writeSlot(t, ctx, 16, 1, value.Value{Lo: tc.iters})
				writeSlot(t, ref, 16, 1, value.Value{Lo: tc.iters})
				st := native.State{Used: 16, Depth: 1}
				gs, ge, err := ctx.Run(lease, 0, st)
				ws, we, refErr := ref.Run(refLease, 0, st)
				if err != nil || refErr != nil || ge != we || gs != ws {
					t.Fatalf("%s %+v: got (%v,%+v,%v) want (%v,%+v,%v)", fx.name, tc, ge, gs, err, we, ws, refErr)
				}
				ret := f.Code[gs.Payload[0]]
				if a, b := readSlot(t, ctx, 16, slots.Slot(f.Args[ret.Extra])), readSlot(t, ref, 16, slots.Slot(f.Args[ret.Extra])); a != b {
					t.Fatalf("%s %+v: result mismatch got=%+v want=%+v", fx.name, tc, a, b)
				}
			}
		})
	}

	// Verify foldProvenAddressBias and tempDeadAfterRegion edge cases (Return, Trap,
	// Jump, non-dead read, and wrapping overflow rejection) across both arches.
	fRet := &slots.Function{
		Signature:  module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		LocalCount: 1,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32},
		Args:       []slots.Slot{2},
		Sources: []ir.Source{
			{Wasm: module.Instr{Op: 0x41, Bits: 255}},
			{Wasm: module.Instr{Op: 0x71}},
			{Wasm: module.Instr{Op: 0x41, Bits: 3}},
			{Wasm: module.Instr{Op: 0x6a}},
			{Wasm: module.Instr{Op: 0x28, B: 0}},
			{Wasm: module.Instr{Op: 0x0f}},
		},
		Code: []slots.Instruction{
			{Op: 0x41, Source: 0, Dst: 1, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x71, Source: 1, Dst: 1, A: 0, B: 1, C: slots.NoSlot},
			{Op: 0x41, Source: 2, Dst: 2, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot},
			{Op: 0x6a, Source: 3, Dst: 1, A: 1, B: 2, C: slots.NoSlot},
			{Op: 0x28, Source: 4, Dst: 2, A: 1, B: slots.NoSlot, C: slots.NoSlot},
			{Op: slots.ControlBase + uint32(ir.Return), Source: 5, Dst: slots.NoSlot, A: slots.NoSlot, B: slots.NoSlot, C: slots.NoSlot, Extra: 0, Count: 1},
		},
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if _, err := CompileFunctionWithConfig(arch, fRet, DefaultLimits(), Config{Unmetered: true, MemoryMinimumPages: 1}); err != nil {
			t.Fatalf("fRet/%s: %v", arch, err)
		}
	}
	// Trap terminator marks temp dead; returning temp or reading temp on edge rejects.
	eTrap := functionEmitter{f: &slots.Function{
		LocalCount: 1,
		Slots:      []wasm.ValueType{wasm.I32, wasm.I32},
		Args:       []slots.Slot{1},
		Sources:    []ir.Source{{}},
		Code: []slots.Instruction{
			{Op: slots.ControlBase + uint32(ir.Trap)},
			{Op: slots.ControlBase + uint32(ir.Return), Extra: 0, Count: 1},
			{Op: slots.ControlBase + uint32(ir.Jump), Extra: 0, Count: 1},
			{Op: 0x6a, Dst: 0, A: 1, B: 0},
		},
		Edges: []slots.Edge{{PC: 3, Count: 0}},
	}}
	if !eTrap.tempDeadAfterRegion(1, 0) {
		t.Fatal("expected Trap terminator to mark temp dead")
	}
	if eTrap.tempDeadAfterRegion(1, 1) {
		t.Fatal("expected Return using temp to reject")
	}
	if eTrap.tempDeadAfterRegion(1, 2) {
		t.Fatal("expected Jump edge reading temp to reject")
	}
	if eTrap.tempDeadAfterRegion(0, 0) {
		t.Fatal("expected local slot (< LocalCount) to reject")
	}
}
