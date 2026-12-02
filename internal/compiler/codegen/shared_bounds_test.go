package codegen

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// The descriptor and its size cell have separate native owners, retained until
// the context has stopped. No Go address is written into either ABI record.
func bindSharedTestMemory(t *testing.T, ctx *native.Context, size, maximum uint64, missingBase ...bool) (*native.Memory, uint64) {
	t.Helper()
	m, err := native.NewSharedMemory(size, maximum)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if err := ctx.BindMemory(m); err != nil {
		t.Fatal(err)
	}
	base, length, _, err := m.SharedView()
	if err != nil {
		t.Fatal(err)
	}
	view, err := native.NewMemory(16, 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	buffer, err := view.Buffer()
	if err != nil {
		t.Fatal(err)
	}
	words := unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(buffer))), 2)
	words[0], words[1] = uint64(uintptr(length)), uint64(uintptr(base))
	if len(missingBase) != 0 && missingBase[0] {
		words[1] = 0
	}
	return m, uint64(uintptr(unsafe.Pointer(unsafe.SliceData(buffer))))
}

func TestSharedMemoryGuardsAllWidthsAndColdEntries(t *testing.T) {
	ops := []uint32{0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2f, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0xfd0000, 0xfd000b, 0xfd0054, 0xfd005b}
	for _, op := range ops {
		t.Run(fmt.Sprintf("%x", op), func(t *testing.T) {
			f := guardedMemoryFunction(t, op, 0, []uint32{0, 0, 0}, []uint32{0, 1, 2})
			for _, arch := range []string{"amd64", "arm64"} {
				cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1}
				compiled, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
				if err != nil || compiled.BoundsElided != 3 || compiled.MemoryGuards != 1 || !compiled.UsesRuntimeData {
					t.Fatal(arch, compiled, err)
				}
				// Mixed memories must not inherit memory zero's entry base.
				cfg.MemoryCount, cfg.SharedMemories = 2, []bool{true, true}
				for _, in := range f.Code {
					if isMemoryAccess(in.Op) {
						f.Sources[in.Source].Wasm.Memory = 1
						break
					}
				}
				mixed, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
				if err != nil || mixed.BoundsElided != 0 {
					t.Fatal("mixed memory base reused", arch, mixed, err)
				}
				for i := range f.Sources {
					f.Sources[i].Wasm.Memory = 0
				}
			}
			_, size := memoryAccess(op)
			compareGuardedExecution(t, f, []uint64{0, 1, 65536 - uint64(size) - 2, 65536 - uint64(size) - 1, 65536 - uint64(size), 0xffffffff, 1 << 32}, true)
		})
	}
}

func TestSharedDefaultMemoryValidatesEntryMinimumAndBase(t *testing.T) {
	if !native.Available {
		return
	}
	f, _ := memoryFunction(t, 0x28, 0, true)
	for _, kind := range []string{"short", "missing-base"} {
		t.Run(kind, func(t *testing.T) {
			cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1}
			_, lease, ctx := configuredContext(t, f, cfg)
			size := uint64(65536)
			if kind == "short" {
				size--
			}
			_, view := bindSharedTestMemory(t, ctx, size, 65536, kind == "missing-base")
			state := native.State{Used: 16, Depth: 1}
			state.Payload[2] = view
			if err := ctx.SetState(state); err != nil {
				t.Fatal(err)
			}
			if exit, err := ctx.Enter(lease, 0); err != nil || exit != native.BadState {
				t.Fatal("invalid shared binding admitted", kind, exit, err)
			}
		})
	}
}

func TestSharedMemoryLoopFramesAndEffectsAtEveryEntry(t *testing.T) {
	for _, unroll := range []bool{false, true} {
		f := memoryLoopFixture(4, false, false)
		inputs := [][3]uint64{{0, 0, 0}, {65535, 0, 0}, {0xffffffff, 0, 0}}
		if unroll {
			f = unrollFixture(0, false, false, 0)
			inputs = [][3]uint64{{0, 17, 0}, {1, 17, 0}, {0xffffffff, 17, 0}}
		}
		cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1}
		for _, arch := range []string{"amd64", "arm64"} {
			c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
			if err != nil || unroll && c.UnrolledLoops != 1 || !unroll && c.LoopGuards != 1 {
				t.Fatal("shared loop was not exercised", arch, unroll, c, err)
			}
		}
		if !native.Available {
			continue
		}
		_, lease, ctx := configuredContext(t, f, cfg)
		cfg.MemoryMinimumPages = 0
		_, refLease, ref := configuredContext(t, f, cfg)
		mem, view := bindSharedTestMemory(t, ctx, 65536, 65536)
		refMem, refView := bindSharedTestMemory(t, ref, 65536, 65536)
		initial, got, want := make([]byte, 65536), make([]byte, 65536), make([]byte, 65536)
		for pc := range f.Code {
			for _, input := range inputs {
				if err := mem.Write(0, initial); err != nil {
					t.Fatal(err)
				}
				if err := refMem.Write(0, initial); err != nil {
					t.Fatal(err)
				}
				for slot := range f.Slots {
					bits := uint64(0)
					if slot < 3 {
						bits = input[slot]
					}
					writeSlot(t, ctx, 16, slots.Slot(slot), value.Value{Lo: bits})
					writeSlot(t, ref, 16, slots.Slot(slot), value.Value{Lo: bits})
				}
				state := native.State{Used: 16, Depth: 1, Continuation: uint64(pc)}
				state.Payload[2] = view
				gs, ge, err := ctx.Run(lease, 0, state)
				if err != nil {
					t.Fatal(err)
				}
				state.Payload[2] = refView
				ws, we, err := ref.Run(refLease, 0, state)
				gs.Payload[2], ws.Payload[2] = 0, 0
				if err != nil || ge != we || gs != ws {
					t.Fatal("shared loop snapshot", unroll, pc, input, ge, we, gs, ws, err)
				}
				for slot := range f.Slots {
					if readSlot(t, ctx, 16, slots.Slot(slot)) != readSlot(t, ref, 16, slots.Slot(slot)) {
						t.Fatal("shared loop frame", unroll, pc, input, slot)
					}
				}
				if err := mem.Read(0, got); err != nil {
					t.Fatal(err)
				}
				if err := refMem.Read(0, want); err != nil || !bytes.Equal(got, want) {
					t.Fatal("shared loop effects", unroll, pc, input, err)
				}
			}
		}
	}
}

func TestSharedGrowthIsObservedWithinOneNativeEntry(t *testing.T) {
	if !native.Available {
		return
	}
	m := functionFixture(module.FuncType{Results: []wasm.ValueType{wasm.I32}}, 0, module.Expr{
		{Op: 0x41}, {Op: 0x41, Bits: 1}, {Op: 0xfe0017, A: 2},
		{Op: 3, Block: -64}, {Op: 0x3f}, {Op: 0x41, Bits: 1}, {Op: 0x46}, {Op: 0xd}, {Op: 0xb},
		{Op: 0x41, Bits: 65536}, {Op: 0x28, A: 2}, {Op: 0xb},
	})
	m.Memories = []module.Limits{{Min: 1, Max: 2, HasMax: true, Shared: true}}
	f := functionModule(t, m, wasm.Threads).Functions[0]
	cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1}
	_, lease, ctx := configuredContext(t, f, cfg)
	memory, view := bindSharedTestMemory(t, ctx, 65536, 131072)
	base, _, _, err := memory.SharedView()
	if err != nil {
		t.Fatal(err)
	}
	state := native.State{Used: 16, Depth: 1}
	state.Payload[2] = view
	if err := ctx.SetState(state); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var exit native.Exit
	var entryErr error
	go func() { exit, entryErr = ctx.Enter(lease, 0); close(done) }()
	defer func() {
		ctx.Cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("shared-growth native entry did not stop")
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadUint32((*uint32)(base)) == 0 {
		select {
		case <-done:
			t.Fatal("entry returned before growth", exit, entryErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("native entry did not publish its atomic marker")
		}
		runtime.Gosched()
	}
	if err := memory.Grow(131072); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("memory.size retained a stale shared length")
	}
	if entryErr != nil || exit != native.Return {
		t.Fatal("new-page access retained a stale shared length", exit, entryErr)
	}
	s, _ := ctx.State()
	ret := f.Code[s.Payload[0]]
	if got := readSlot(t, ctx, 16, slots.Slot(f.Args[ret.Extra])); got.Lo != 0 || got.Hi != 0 {
		t.Fatal("newly grown page was not zeroed", got)
	}
}

func TestSharedAtomicColdSizeReloadAcrossGrowthAndTraps(t *testing.T) {
	// Function: param $addr i32, param $wait i32 -> result i32
	// Signals host via atomic store at 0, optionally spins until host sets word at 4
	// (after growing shared memory), then runs a dynamic i32.atomic.rmw.add at $addr.
	m := functionFixture(module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}}, 0, module.Expr{
		{Op: 0x41, Bits: 0}, {Op: 0x41, Bits: 1}, {Op: 0xfe0017, A: 2}, // atomic.store(0, 1)
		{Op: 0x20, A: 1}, {Op: 0x04, Block: -64}, // if $wait
		{Op: 0x03, Block: -64},                                                  // loop
		{Op: 0x41, Bits: 4}, {Op: 0xfe0010, A: 2}, {Op: 0x45}, {Op: 0x0d, A: 0}, // while atomic.load(4) == 0
		{Op: 0x0b},
		{Op: 0x0b},
		{Op: 0x20, A: 0}, {Op: 0x41, Bits: 7}, {Op: 0xfe001e, A: 2}, // i32.atomic.rmw.add($addr, 7)
		{Op: 0x0b},
	})
	m.Memories = []module.Limits{{Min: 1, Max: 2, HasMax: true, Shared: true}}
	f := functionModule(t, m, wasm.Threads).Functions[0]
	cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1, ARM64Features: ARM64LSE}
	for _, arch := range []string{"amd64", "arm64"} {
		c, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
		if err != nil || c.NativeAtomics != 3 || c.BoundsElided < 2 {
			t.Fatal(arch, c, err)
		}
	}
	if !native.Available {
		return
	}
	cfg.ARM64Features = ARM64Features(native.ARM64CPUFeatures())
	for _, tc := range []struct {
		name     string
		addr     uint64
		grow     bool
		wantTrap wasm.TrapCode
	}{
		{"grown-valid", 65536, true, wasm.NoTrap},
		{"grown-unaligned", 65537, true, wasm.TrapAtomicUnaligned},
		{"grown-oob", 131072, true, wasm.TrapMemoryBounds},
		{"ungrown-oob-before-unaligned", 65537, false, wasm.TrapMemoryBounds},
		{"ungrown-unaligned", 2, false, wasm.TrapAtomicUnaligned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, lease, ctx := configuredContext(t, f, cfg)
			memory, view := bindSharedTestMemory(t, ctx, 65536, 131072)
			base, _, _, err := memory.SharedView()
			if err != nil {
				t.Fatal(err)
			}
			writeSlot(t, ctx, 16, 0, value.Value{Lo: tc.addr})
			waitFlag := uint64(0)
			if tc.grow {
				waitFlag = 1
			}
			writeSlot(t, ctx, 16, 1, value.Value{Lo: waitFlag})
			state := native.State{Used: 16, Depth: 1}
			state.Payload[2] = view
			if err := ctx.SetState(state); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var exit native.Exit
			var entryErr error
			go func() { exit, entryErr = ctx.Enter(lease, 0); close(done) }()
			defer func() {
				ctx.Cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("atomic growth entry did not stop")
				}
			}()
			if tc.grow {
				deadline := time.Now().Add(5 * time.Second)
				for atomic.LoadUint32((*uint32)(base)) == 0 {
					select {
					case <-done:
						t.Fatal("returned before growth", exit, entryErr)
					default:
					}
					if time.Now().After(deadline) {
						t.Fatal("did not observe atomic signal")
					}
					runtime.Gosched()
				}
				if err := memory.Grow(131072); err != nil {
					t.Fatal(err)
				}
				atomic.StoreUint32((*uint32)(unsafe.Add(base, 4)), 1)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("atomic entry timed out")
			}
			if entryErr != nil {
				t.Fatal(entryErr)
			}
			s, _ := ctx.State()
			if tc.wantTrap != wasm.NoTrap {
				if exit != native.Trap || wasm.TrapCode(s.Payload[0]) != tc.wantTrap {
					t.Fatal("wrong trap", exit, wasm.TrapCode(s.Payload[0]), tc.wantTrap)
				}
				return
			}
			if exit != native.Return {
				t.Fatal("expected return after growth", exit, s)
			}
			if got := atomic.LoadUint32((*uint32)(unsafe.Add(base, uintptr(tc.addr)))); got != 7 {
				t.Fatal("atomic rmw on grown page did not write", got)
			}
		})
	}
}

func TestSharedAtomicProvenFastPathAndThreadsRMWFixture(t *testing.T) {
	raw, err := os.ReadFile("../../../benchmarks/modern/threads-atomic-rmw.wasm")
	if err != nil {
		t.Fatal(err)
	}
	d, err := decode.DecodeWithFeatures(raw, decode.DefaultLimits(), wasm.Threads)
	if err != nil {
		t.Fatal(err)
	}
	f := functionModule(t, d, wasm.Threads).Functions[0]
	cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1, ARM64Features: ARM64LSE}
	for _, arch := range []string{"amd64", "arm64"} {
		compiled, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg)
		if err != nil {
			t.Fatal(arch, err)
		}
		if compiled.NativeAtomics != 1 || compiled.BoundsElided < 3 {
			t.Fatal("expected proven atomic fast path", arch, compiled.NativeAtomics, compiled.BoundsElided)
		}
		if arch == "arm64" {
			// Verify ldaddal directly targets [x16] with Rt != 31 (preserving Acquire-Release).
			foundDirect := false
			for i := 0; i+4 <= len(compiled.Entry.Code); i += 4 {
				w := binary.LittleEndian.Uint32(compiled.Entry.Code[i:])
				if w&0xffe0ffe0 == 0xb8e00200 && w&31 != 31 {
					foundDirect = true
					break
				}
			}
			if !foundDirect {
				t.Fatal("missing direct arm64 ldaddal [x16] with non-WZR Rt")
			}
		}
	}
	if !native.Available {
		return
	}
	cfg.ARM64Features = ARM64Features(native.ARM64CPUFeatures())
	_, lease, ctx := configuredContext(t, f, cfg)
	mem, view := bindSharedTestMemory(t, ctx, 65536, 65536)
	for _, tc := range []struct {
		seed, iters uint64
	}{{0, 100}, {42, 1000}, {0xfffffffe, 10}} {
		for s := range f.Slots {
			writeSlot(t, ctx, 16, slots.Slot(s), value.Value{})
		}
		writeSlot(t, ctx, 16, 0, value.Value{Lo: tc.seed})
		writeSlot(t, ctx, 16, 1, value.Value{Lo: tc.iters})
		state := native.State{Used: 16, Depth: 1}
		state.Payload[2] = view
		gs, exit, err := ctx.Run(lease, 0, state)
		if err != nil || exit != native.Return {
			t.Fatal(tc, exit, err)
		}
		ret := f.Code[gs.Payload[0]]
		want := uint64(uint32(tc.seed + tc.iters))
		if got := readSlot(t, ctx, 16, slots.Slot(f.Args[ret.Extra])); got.Lo != want {
			t.Fatal("threads-atomic-rmw result mismatch", tc, got.Lo, want)
		}
		var buf [4]byte
		if err := mem.Read(0, buf[:]); err != nil || uint64(binary.LittleEndian.Uint32(buf[:])) != want {
			t.Fatal("threads-atomic-rmw memory mismatch", tc, buf, err)
		}
	}
	// Verify constant unaligned and constant OOB atomics are NOT proven and still trap.
	for _, tc := range []struct {
		name     string
		addr     uint64
		wantTrap wasm.TrapCode
	}{
		{"const-unaligned", 2, wasm.TrapAtomicUnaligned},
		{"const-oob", 65536, wasm.TrapMemoryBounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := functionFixture(module.FuncType{Results: []wasm.ValueType{wasm.I32}}, 0, module.Expr{
				{Op: 0x41, Bits: tc.addr}, {Op: 0x41, Bits: 1}, {Op: 0xfe001e, A: 2}, {Op: 0x0b},
			})
			m.Memories = []module.Limits{{Min: 1, Max: 1, HasMax: true, Shared: true}}
			fn := functionModule(t, m, wasm.Threads).Functions[0]
			c, lease, ctx := configuredContext(t, fn, cfg)
			if c.BoundsElided != 0 {
				t.Fatal("invalid constant atomic must not be proven", tc.name, c.BoundsElided)
			}
			_, view := bindSharedTestMemory(t, ctx, 65536, 65536)
			state := native.State{Used: 16, Depth: 1}
			state.Payload[2] = view
			gs, exit, err := ctx.Run(lease, 0, state)
			if err != nil || exit != native.Trap || wasm.TrapCode(gs.Payload[0]) != tc.wantTrap {
				t.Fatal(tc.name, exit, wasm.TrapCode(gs.Payload[0]), err)
			}
		})
	}
	// Verify constant non-zero aligned offsets (64, 8192) and dynamic 1-byte proven atomics.
	for _, tc := range []struct {
		name string
		expr module.Expr
		want uint32
	}{
		{"const-offset-64", module.Expr{{Op: 0x41, Bits: 64}, {Op: 0x41, Bits: 5}, {Op: 0xfe001e, A: 2}, {Op: 0x1a}, {Op: 0x41, Bits: 64}, {Op: 0xfe0010, A: 2}, {Op: 0x0b}}, 5},
		{"const-offset-8192", module.Expr{{Op: 0x41, Bits: 8192}, {Op: 0x41, Bits: 9}, {Op: 0xfe001e, A: 2}, {Op: 0x1a}, {Op: 0x41, Bits: 8192}, {Op: 0xfe0010, A: 2}, {Op: 0x0b}}, 9},
		{"dynamic-byte", module.Expr{{Op: 0x41, Bits: 13}, {Op: 0x41, Bits: 255}, {Op: 0x71}, {Op: 0x41, Bits: 11}, {Op: 0xfe0020, A: 0}, {Op: 0x1a}, {Op: 0x41, Bits: 13}, {Op: 0xfe0012, A: 0}, {Op: 0x0b}}, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := functionFixture(module.FuncType{Results: []wasm.ValueType{wasm.I32}}, 0, tc.expr)
			m.Memories = []module.Limits{{Min: 1, Max: 1, HasMax: true, Shared: true}}
			fn := functionModule(t, m, wasm.Threads).Functions[0]
			c, lease, ctx := configuredContext(t, fn, cfg)
			if c.BoundsElided < 2 {
				t.Fatal("expected proven atomic fast path", tc.name, c.BoundsElided)
			}
			_, view := bindSharedTestMemory(t, ctx, 65536, 65536)
			state := native.State{Used: 16, Depth: 1}
			state.Payload[2] = view
			gs, exit, err := ctx.Run(lease, 0, state)
			if err != nil || exit != native.Return {
				t.Fatal(tc.name, exit, err)
			}
			ret := fn.Code[gs.Payload[0]]
			if got := readSlot(t, ctx, 16, slots.Slot(fn.Args[ret.Extra])); got.Lo != uint64(tc.want) {
				t.Fatal(tc.name, got.Lo, tc.want)
			}
		})
	}
}

func TestSharedOrdinaryColdSizeReloadAcrossGrowthAndFixture(t *testing.T) {
	// Function: param $addr i32, param $wait i32 -> result i32
	// Signals host via atomic store at 0, optionally spins until host sets word at 4
	// (after growing shared memory), then runs an ordinary i32.store + i32.load at $addr.
	m := functionFixture(module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}}, 0, module.Expr{
		{Op: 0x41, Bits: 0}, {Op: 0x41, Bits: 1}, {Op: 0xfe0017, A: 2}, // atomic.store(0, 1)
		{Op: 0x20, A: 1}, {Op: 0x04, Block: -64}, // if $wait
		{Op: 0x03, Block: -64},                                                  // loop
		{Op: 0x41, Bits: 4}, {Op: 0xfe0010, A: 2}, {Op: 0x45}, {Op: 0x0d, A: 0}, // while atomic.load(4) == 0
		{Op: 0x0b},
		{Op: 0x0b},
		{Op: 0x20, A: 0}, {Op: 0x41, Bits: 42}, {Op: 0x36, A: 2}, // i32.store($addr, 42)
		{Op: 0x20, A: 0}, {Op: 0x28, A: 2}, // i32.load($addr)
		{Op: 0x0b},
	})
	m.Memories = []module.Limits{{Min: 1, Max: 2, HasMax: true, Shared: true}}
	f := functionModule(t, m, wasm.Threads).Functions[0]
	cfg := Config{Unmetered: true, NativeThreads: true, SharedMemories: []bool{true}, MemoryCount: 1, MemoryMinimumPages: 1}
	for _, arch := range []string{"amd64", "arm64"} {
		if _, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg); err != nil {
			t.Fatal(arch, err)
		}
	}
	// Verify threads-shared-memory.wasm uses ARM64 direct constant memory operands on shared memory.
	if raw, err := os.ReadFile("../../../benchmarks/modern/threads-shared-memory.wasm"); err == nil {
		d, err := decode.DecodeWithFeatures(raw, decode.DefaultLimits(), wasm.Threads)
		if err != nil {
			t.Fatal(err)
		}
		sf := functionModule(t, d, wasm.Threads).Functions[0]
		sc, err := CompileFunctionWithConfig("arm64", sf, DefaultLimits(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if sc.DirectMemoryOperands < 2 || sc.BoundsElided < 2 {
			t.Fatal("expected ARM64 direct constant shared memory operands", sc.DirectMemoryOperands, sc.BoundsElided)
		}
	}
	if !native.Available {
		return
	}
	for _, tc := range []struct {
		name     string
		addr     uint64
		grow     bool
		wantTrap wasm.TrapCode
	}{
		{"grown-valid", 65536, true, wasm.NoTrap},
		{"grown-oob", 131072, true, wasm.TrapMemoryBounds},
		{"ungrown-oob", 65536, false, wasm.TrapMemoryBounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, lease, ctx := configuredContext(t, f, cfg)
			memory, view := bindSharedTestMemory(t, ctx, 65536, 131072)
			base, _, _, err := memory.SharedView()
			if err != nil {
				t.Fatal(err)
			}
			writeSlot(t, ctx, 16, 0, value.Value{Lo: tc.addr})
			waitFlag := uint64(0)
			if tc.grow {
				waitFlag = 1
			}
			writeSlot(t, ctx, 16, 1, value.Value{Lo: waitFlag})
			state := native.State{Used: 16, Depth: 1}
			state.Payload[2] = view
			if err := ctx.SetState(state); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var exit native.Exit
			var entryErr error
			go func() { exit, entryErr = ctx.Enter(lease, 0); close(done) }()
			defer func() {
				ctx.Cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("ordinary shared growth entry did not stop")
				}
			}()
			if tc.grow {
				deadline := time.Now().Add(5 * time.Second)
				for atomic.LoadUint32((*uint32)(base)) == 0 {
					select {
					case <-done:
						t.Fatal("returned before growth", exit, entryErr)
					default:
					}
					if time.Now().After(deadline) {
						t.Fatal("did not observe atomic signal")
					}
					runtime.Gosched()
				}
				if err := memory.Grow(131072); err != nil {
					t.Fatal(err)
				}
				atomic.StoreUint32((*uint32)(unsafe.Add(base, 4)), 1)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("ordinary shared entry timed out")
			}
			if entryErr != nil {
				t.Fatal(entryErr)
			}
			s, _ := ctx.State()
			if tc.wantTrap != wasm.NoTrap {
				if exit != native.Trap || wasm.TrapCode(s.Payload[0]) != tc.wantTrap {
					t.Fatal("wrong trap", exit, wasm.TrapCode(s.Payload[0]), tc.wantTrap)
				}
				return
			}
			if exit != native.Return {
				t.Fatal("expected return after growth", exit, s)
			}
			ret := f.Code[s.Payload[0]]
			if got := readSlot(t, ctx, 16, slots.Slot(f.Args[ret.Extra])); got.Lo != 42 {
				t.Fatal("ordinary load on grown page returned wrong value", got.Lo)
			}
		})
	}
}
