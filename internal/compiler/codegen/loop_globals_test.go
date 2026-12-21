package codegen

import (
	"encoding/binary"
	"math"
	"runtime"
	"testing"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/lower"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestLoopGlobalsAllNumericTypesPollAndColdPCs(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	kinds := []struct {
		name string
		typ  wasm.ValueType
		init module.Instr
		step []module.Instr
		want func(uint32) (uint64, uint64)
	}{
		{
			name: "i32",
			typ:  wasm.I32,
			init: module.Instr{Op: 0x41, Bits: 7},
			step: []module.Instr{{Op: 0x41, Bits: 3}, {Op: 0x6a}},
			want: func(n uint32) (uint64, uint64) { return uint64(7 + 3*n), 0 },
		},
		{
			name: "i64",
			typ:  wasm.I64,
			init: module.Instr{Op: 0x42, Bits: 11},
			step: []module.Instr{{Op: 0x42, Bits: 5}, {Op: 0x7c}},
			want: func(n uint32) (uint64, uint64) { return 11 + 5*uint64(n), 0 },
		},
		{
			name: "f32",
			typ:  wasm.F32,
			init: module.Instr{Op: 0x43, Bits: uint64(math.Float32bits(2.0))},
			step: []module.Instr{{Op: 0x43, Bits: uint64(math.Float32bits(3.0))}, {Op: 0x92}},
			want: func(n uint32) (uint64, uint64) { return uint64(math.Float32bits(2.0 + 3.0*float32(n))), 0 },
		},
		{
			name: "f64",
			typ:  wasm.F64,
			init: module.Instr{Op: 0x44, Bits: math.Float64bits(4.0)},
			step: []module.Instr{{Op: 0x44, Bits: math.Float64bits(2.5)}, {Op: 0xa0}},
			want: func(n uint32) (uint64, uint64) { return math.Float64bits(4.0 + 2.5*float64(n)), 0 },
		},
		{
			name: "v128",
			typ:  wasm.V128,
			init: module.Instr{Op: 0xfd000c, Vector: [16]byte{1, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4, 0, 0, 0}},
			step: []module.Instr{
				{Op: 0xfd000c, Vector: [16]byte{1, 0, 0, 0, 3, 0, 0, 0, 5, 0, 0, 0, 7, 0, 0, 0}},
				{Op: 0xfd00ae},
			},
			want: func(n uint32) (uint64, uint64) {
				var b [16]byte
				binary.LittleEndian.PutUint32(b[0:4], 1+1*n)
				binary.LittleEndian.PutUint32(b[4:8], 2+3*n)
				binary.LittleEndian.PutUint32(b[8:12], 3+5*n)
				binary.LittleEndian.PutUint32(b[12:16], 4+7*n)
				return binary.LittleEndian.Uint64(b[:8]), binary.LittleEndian.Uint64(b[8:])
			},
		},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			body := module.Expr{
				{Op: 3, Block: -64}, // loop
				{Op: 0x23, A: 0},    // global.get 0
			}
			body = append(body, tc.step...)
			body = append(body,
				module.Instr{Op: 0x24, A: 0},    // global.set 0
				module.Instr{Op: 0x20, A: 1},    // local.get $i
				module.Instr{Op: 0x41, Bits: 1}, // i32.const 1
				module.Instr{Op: 0x6a},          // i32.add
				module.Instr{Op: 0x22, A: 1},    // local.tee $i
				module.Instr{Op: 0x20, A: 0},    // local.get $n
				module.Instr{Op: 0x49},          // i32.lt_u
				module.Instr{Op: 0x0d, A: 0},    // br_if 0
				module.Instr{Op: 0x0b},          // end loop
				module.Instr{Op: 0x0b},          // end func
			)
			m := &module.Module{
				Types:     []module.FuncType{{Params: []wasm.ValueType{wasm.I32}}},
				Globals:   []module.Global{{Type: module.GlobalType{Value: tc.typ, Mutable: true}, Init: module.Expr{tc.init, {Op: 0x0b}}}},
				Functions: []module.Function{{Type: 0, Locals: []module.Local{{Count: 1, Type: wasm.I32}}, Body: body}},
			}
			checked, err := validate.CheckWithFeatures(m, validate.DefaultLimits(), wasm.Core3Features)
			if err != nil {
				t.Fatal(err)
			}
			im, err := lower.Compile(checked, lower.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			sm, err := slots.Compile(im, slots.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{Unmetered: true, Globals: []module.GlobalType{{Value: tc.typ, Mutable: true}}, FunctionCount: 1}
			for _, arch := range []string{"arm64", "amd64"} {
				cf, err := CompileFunctionWithConfig(arch, sm.Functions[0], DefaultLimits(), cfg)
				if err != nil {
					t.Fatal(arch, err)
				}
				if cf.NativeLoops != 1 || cf.UnrolledLoops != 1 || len(cf.PrivatePollOffsets) != 2 {
					t.Fatalf("%s/%s: expected 1 unrolled native loop and 2 private polls, got loops=%d unroll=%d polls=%d", tc.name, arch, cf.NativeLoops, cf.UnrolledLoops, len(cf.PrivatePollOffsets))
				}
			}
			compiled, err := CompileFunctionWithConfig(runtime.GOARCH, sm.Functions[0], DefaultLimits(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			// Run both normal execution and forced private poll exit to verify
			// modified globals are flushed to memory on every exit and poll.
			for _, forcePoll := range []bool{false, true} {
				raw := compiled.Entry.Code
				if forcePoll {
					raw = forcePrivateLoopPoll(t, compiled, runtime.GOARCH)
				}
				code, err := native.Publish(raw, []uint32{0}, DefaultLimits().MaxCodeBytes)
				if err != nil {
					t.Fatal(err)
				}
				lease, err := code.Acquire()
				if err != nil {
					code.Close()
					t.Fatal(err)
				}
				ctx, err := native.NewContext(4096, 4096, 16)
				if err != nil {
					lease.Close()
					code.Close()
					t.Fatal(err)
				}
				// Runtime data layout: 1 function word, 1 global pointer word, 2 global cell words, 4 heap words.
				rtMem, err := native.NewMemory(64, 64)
				if err != nil {
					t.Fatal(err)
				}
				rtBuf, err := rtMem.Buffer()
				if err != nil {
					t.Fatal(err)
				}
				rtWords := unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(rtBuf))), 8)
				rtAddr := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(rtWords))))
				rtWords[1] = rtAddr + 16 // global 0 cell at word 2..3
				initLo, initHi := tc.want(0)
				rtWords[2], rtWords[3] = initLo, initHi

				arena, err := ctx.ResizeArena(4096, 4096)
				if err != nil {
					t.Fatal(err)
				}
				arenaWords := unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(arena))), len(arena)/8)
				const iterations = 17
				arenaWords[0] = iterations // param 0 ($n)
				arenaWords[2] = 0          // local 1 ($i)

				st := native.State{Used: 0, Depth: 1, Continuation: 0, Budget: 64}
				st.Payload[2] = rtAddr
				exit, err := ctx.RunState(lease, 0, &st)
				if err != nil {
					t.Fatal(err)
				}
				if forcePoll {
					if exit != native.Poll {
						t.Fatalf("expected Poll, got %v", exit)
					}
					pollSteps := compiled.UnrolledCopies
					if pollSteps == 0 {
						pollSteps = 1
					}
					wantLo, wantHi := tc.want(pollSteps)
					if rtWords[2] != wantLo || rtWords[3] != wantHi {
						t.Fatalf("poll did not flush global: got (%x, %x) want (%x, %x)", rtWords[2], rtWords[3], wantLo, wantHi)
					}
				} else {
					if exit != native.Return {
						t.Fatalf("expected Return, got %v", exit)
					}
					wantLo, wantHi := tc.want(iterations)
					if rtWords[2] != wantLo || rtWords[3] != wantHi {
						t.Fatalf("exit did not flush global: got (%x, %x) want (%x, %x)", rtWords[2], rtWords[3], wantLo, wantHi)
					}
				}
				rtMem.Close()
				ctx.Close()
				lease.Close()
				code.Close()
			}
		})
	}
}

func TestMemoryGrowBoundedFastFailure(t *testing.T) {
	if !native.Available {
		t.Skip("native platform unavailable")
	}
	// (memory 1 4) (func (param i32) (result i32) local.get 0 memory.grow)
	m := &module.Module{
		Types:    []module.FuncType{{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}},
		Memories: []module.Limits{{Min: 1, Max: 4, HasMax: true}},
		Functions: []module.Function{{
			Type: 0,
			Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x40, A: 0}, {Op: 0x0b}},
		}},
	}
	checked, err := validate.Check(m, validate.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	im, err := lower.Compile(checked, lower.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	sm, err := slots.Compile(im, slots.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Unmetered: true, MemoryMinimumPages: 1, MemoryHasMax: true, MemoryMaximumPages: 4, MemoryCount: 1}
	for _, arch := range []string{"arm64", "amd64"} {
		if _, err := CompileFunctionWithConfig(arch, sm.Functions[0], DefaultLimits(), cfg); err != nil {
			t.Fatal(arch, err)
		}
	}
	compiled, err := CompileFunctionWithConfig(runtime.GOARCH, sm.Functions[0], DefaultLimits(), cfg)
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
	mem, err := native.NewMemory(65536, 4*65536)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	ctx, err := native.NewContext(4096, 4096, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Close()
	if err := ctx.BindMemory(mem); err != nil {
		t.Fatal(err)
	}
	arena, err := ctx.ResizeArena(4096, 4096)
	if err != nil {
		t.Fatal(err)
	}
	arenaWords := unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(arena))), len(arena)/8)

	// Delta = 4 exceeds declared max (1 + 4 > 4): fast-path returns -1 without GrowMemory exit.
	arenaWords[0] = 4
	st := native.State{Used: 0, Depth: 1, Continuation: 0, Budget: 64}
	exit, err := ctx.RunState(lease, 0, &st)
	if err != nil || exit != native.Return {
		t.Fatalf("exceeding max expected inline Return, got exit=%v err=%v", exit, err)
	}
	retIn := sm.Functions[0].Code[st.Payload[0]]
	retSlot := sm.Functions[0].Args[retIn.Extra]
	if arenaWords[retSlot*2] != 0xffffffff {
		t.Fatalf("exceeding max expected 0xffffffff in slot %d, got %#x (words=%#x)", retSlot, arenaWords[retSlot*2], arenaWords[:4])
	}

	// Delta = 3 fits declared max (1 + 3 <= 4): must exit with GrowMemory so host enforces quota.
	arenaWords[0] = 3
	st = native.State{Used: 0, Depth: 1, Continuation: 0, Budget: 64}
	exit, err = ctx.RunState(lease, 0, &st)
	if err != nil || exit != native.GrowMemory {
		t.Fatalf("within max expected GrowMemory exit, got exit=%v err=%v", exit, err)
	}
}
