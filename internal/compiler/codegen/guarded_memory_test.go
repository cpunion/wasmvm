package codegen

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"testing"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func TestGuardedMemoryConfigValidation(t *testing.T) {
	f, _ := memoryFunction(t, 0x28, 0)
	arch := runtime.GOARCH
	if arch != "arm64" && arch != "amd64" {
		arch = "amd64"
	}
	for _, cfg := range []Config{
		{GuardedMemory: true}, // metered
		{Unmetered: true, GuardedMemory: true, MemoryCount: 2},               // multi-memory
		{Unmetered: true, GuardedMemory: true, MemoryPageSizes: []uint64{1}}, // custom 1-byte page
		{Unmetered: true, GuardedMemory: true, SharedMemories: []bool{true}}, // shared memory
	} {
		if _, err := CompileFunctionWithConfig(arch, f, DefaultLimits(), cfg); !errors.Is(err, wasm.ErrInvalid) {
			t.Fatalf("config %+v: got %v, want ErrInvalid", cfg, err)
		}
	}
}

func TestGuardedMemoryScalarFloatVectorAndOffsets(t *testing.T) {
	if !native.GuardPagesSupported() {
		t.Skip("guard pages unsupported")
	}
	mem, err := native.NewGuardedMemory(65536, 2*65536)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	buf := make([]byte, 65536)
	for i := range buf {
		buf[i] = byte(i*37 + 13)
	}
	if err := mem.Write(0, buf); err != nil {
		t.Fatal(err)
	}

	// Test representative scalar, float, large-offset (<16 MiB), huge-offset (>16 MiB <= max),
	// and >GuardedMemoryMaxOffset (software fallback) ops across both ARM64 and AMD64.
	type memCase struct {
		name      string
		op        uint32
		offset    uint32
		wantTraps bool
	}
	cases := []memCase{
		{"i32.load_0", 0x28, 0, true},
		{"i32.load_12", 0x28, 12, true},
		{"i32.load_8192", 0x28, 8192, true},
		{"i32.load_0x10670", 0x28, 0x10670, true},
		{"i32.load_0x2000000", 0x28, 0x2000000, true},
		{"i32.load_gt_max", 0x28, uint32(nativeabi.GuardedMemoryMaxOffset + 16), false},
		{"i64.load_0", 0x29, 0, true},
		{"f32.load_4", 0x2a, 4, true},
		{"f64.load_8", 0x2b, 8, true},
		{"i32.load8_s_3", 0x2c, 3, true},
		{"i32.load16_u_6", 0x2f, 6, true},
		{"i32.store_0", 0x36, 0, true},
		{"i64.store_8", 0x37, 8, true},
		{"f32.store_4", 0x38, 4, true},
		{"f64.store_8", 0x39, 8, true},
		{"i32.store8_1", 0x3a, 1, true},
		{"i32.store16_2", 0x3b, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, pc := memoryFunction(t, tc.op, tc.offset)
			srcOffset := f.Sources[f.Code[pc].Source].Wasm.Offset
			compiled, err := CompileFunctionWithConfig(runtime.GOARCH, f, DefaultLimits(), Config{
				Unmetered:     true,
				GuardedMemory: true,
				MemoryCount:   1,
				X86Features:   X86Features(native.CPUFeatures()),
				ARM64Features: ARM64Features(native.ARM64CPUFeatures()),
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantTraps && len(compiled.TrapSites) == 0 {
				t.Fatalf("expected hardware trap sites for %s", tc.name)
			}
			if !tc.wantTraps && len(compiled.TrapSites) != 0 {
				t.Fatalf("expected software fallback (0 trap sites) for %s, got %d", tc.name, len(compiled.TrapSites))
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
			ctx, err := native.NewContext(uint64(len(f.Slots))*16, uint64(len(f.Slots))*16, 4)
			if err != nil {
				t.Fatal(err)
			}
			defer ctx.Close()
			if err := ctx.BindMemory(mem); err != nil {
				t.Fatal(err)
			}

			load, width := memoryAccess(tc.op)
			// Test out-of-bounds addresses including boundary straddle and u32 max.
			oobAddrs := []uint32{65536, 0xffffffff}
			if tc.offset < 65536 {
				if width > 1 && uint64(tc.offset)+uint64(width) <= 65536 {
					oobAddrs = append(oobAddrs, 65536-tc.offset-width+1)
				}
				oobAddrs = append(oobAddrs, 65536-tc.offset)
			} else {
				oobAddrs = append(oobAddrs, 0)
			}
			for _, addr := range oobAddrs {
				var before [16]byte
				if err := mem.Read(65536-16, before[:]); err != nil {
					t.Fatal(err)
				}
				args := []value.Value{{Lo: uint64(addr)}}
				if !load {
					args = append(args, value.Value{Lo: 0xfeedfacecafebeef})
				}
				for i, v := range args {
					writeSlot(t, ctx, 0, slots.Slot(i), v)
				}
				st, exit, err := ctx.Run(lease, 0, native.State{Depth: 1})
				if err != nil || exit != native.Trap || wasm.TrapCode(st.Payload[0]) != wasm.TrapMemoryBounds || st.Source != srcOffset {
					t.Fatalf("addr=%#x: exit=%v err=%v trap=%v src=%d want=%d", addr, exit, err, st.Payload[0], st.Source, srcOffset)
				}
				if !load {
					var after [16]byte
					if err := mem.Read(65536-16, after[:]); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(before[:], after[:]) {
						t.Fatalf("straddling store at %#x+%#x mutated tail bytes", addr, tc.offset)
					}
				}
			}

			// Test in-bounds execution when offset fits inside page 0.
			if uint64(tc.offset)+uint64(width) <= 65536 {
				addr := uint32(16)
				if uint64(addr)+uint64(tc.offset)+uint64(width) > 65536 {
					addr = 0
				}
				if load {
					writeSlot(t, ctx, 0, 0, value.Value{Lo: uint64(addr)})
					_, exit, err := ctx.Run(lease, 0, native.State{Depth: 1})
					if err != nil || exit != native.Return {
						t.Fatalf("in-bounds load failed: exit=%v err=%v", exit, err)
					}
				} else {
					writeSlot(t, ctx, 0, 0, value.Value{Lo: uint64(addr)})
					writeSlot(t, ctx, 0, 1, value.Value{Lo: 0x0102030405060708})
					_, exit, err := ctx.Run(lease, 0, native.State{Depth: 1})
					if err != nil || exit != native.Return {
						t.Fatalf("in-bounds store failed: exit=%v err=%v", exit, err)
					}
					var got [8]byte
					if err := mem.Read(uint64(addr)+uint64(tc.offset), got[:width]); err != nil {
						t.Fatal(err)
					}
					mask := uint64(1)<<(width*8) - 1
					if width == 8 {
						mask = ^uint64(0)
					}
					if binary.LittleEndian.Uint64(got[:])&mask != 0x0102030405060708&mask {
						t.Fatalf("stored bytes mismatch: got %x", got[:width])
					}
				}
			}
		})
	}
}

func TestGuardedMemoryVectorLoadsAndStores(t *testing.T) {
	if !native.GuardPagesSupported() {
		t.Skip("guard pages unsupported")
	}
	mem, err := native.NewGuardedMemory(65536, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()

	// Cover v128.load, v128.store, load8x8_s, load32_splat, load32_lane, store32_lane, load64_zero.
	vecOps := []uint32{0xfd0000, 0xfd0001, 0xfd0009, 0xfd000b, 0xfd0056, 0xfd005a, 0xfd005d}
	for _, op := range vecOps {
		load, width := memoryAccess(op)
		sig := module.FuncType{Params: []wasm.ValueType{wasm.I32}}
		body := module.Expr{{Op: 0x20}}
		if load {
			sig.Results = []wasm.ValueType{wasm.V128}
			if op >= 0xfd0054 && op <= 0xfd0057 {
				sig.Params = append(sig.Params, wasm.V128)
				body = append(body, module.Instr{Op: 0x20, A: 1})
			}
		} else {
			sig.Params = append(sig.Params, wasm.V128)
			body = append(body, module.Instr{Op: 0x20, A: 1})
		}
		body = append(body, module.Instr{Op: op, B: 0, Lane: 1}, module.Instr{Op: 0xb})
		m := functionFixture(sig, 0, body)
		m.Memories = []module.Limits{{Min: 1, Max: 1, HasMax: true}}
		f := functionModule(t, m).Functions[0]
		compiled, err := CompileFunctionWithConfig(runtime.GOARCH, f, DefaultLimits(), Config{
			Unmetered:     true,
			GuardedMemory: true,
			MemoryCount:   1,
			X86Features:   X86Features(native.CPUFeatures()),
			ARM64Features: ARM64Features(native.ARM64CPUFeatures()),
		})
		if err != nil {
			t.Fatalf("op %#x: %v", op, err)
		}
		if len(compiled.TrapSites) == 0 {
			t.Fatalf("op %#x: expected trap sites", op)
		}
		code, err := native.PublishTrapped(compiled.Entry.Code, []uint32{0}, compiled.TrapSites, DefaultLimits().MaxCodeBytes)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := code.Acquire()
		if err != nil {
			code.Close()
			t.Fatal(err)
		}
		ctx, err := native.NewContext(uint64(len(f.Slots))*16, uint64(len(f.Slots))*16, 4)
		if err != nil {
			lease.Close()
			code.Close()
			t.Fatal(err)
		}
		if err := ctx.BindMemory(mem); err != nil {
			t.Fatal(err)
		}
		// In-bounds at 0 succeeds.
		writeSlot(t, ctx, 0, 0, value.Value{Lo: 0})
		if len(sig.Params) > 1 {
			writeSlot(t, ctx, 0, 1, value.Value{Lo: 0x1122334455667788, Hi: 0x99aabbccddeeff00})
		}
		if _, exit, err := ctx.Run(lease, 0, native.State{Depth: 1}); err != nil || exit != native.Return {
			t.Fatalf("op %#x in-bounds: exit=%v err=%v", op, exit, err)
		}
		// Straddling / OOB at 65536 - width + 1 traps.
		oob := uint64(65536 - width + 1)
		writeSlot(t, ctx, 0, 0, value.Value{Lo: oob})
		st, exit, err := ctx.Run(lease, 0, native.State{Depth: 1})
		if err != nil || exit != native.Trap || wasm.TrapCode(st.Payload[0]) != wasm.TrapMemoryBounds {
			t.Fatalf("op %#x oob %d: exit=%v err=%v payload=%d", op, oob, exit, err, st.Payload[0])
		}
		ctx.Close()
		lease.Close()
		code.Close()
	}
}

func TestGuardedLeafInlineLoadAndHardwareTrap(t *testing.T) {
	if !native.GuardPagesSupported() {
		t.Skip("guard pages unsupported")
	}
	arch := runtime.GOARCH
	// Helper: ((a ^ b) & 0xff) << 1 -> i32.load16_u offset=0x100
	sig := module.FuncType{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}}
	calleeMod := functionFixture(sig, 0, module.Expr{
		{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x73},
		{Op: 0x41, Bits: 0xff}, {Op: 0x71},
		{Op: 0x41, Bits: 1}, {Op: 0x74},
		{Op: 0x2f, A: 1, B: 0x100},
		{Op: 0x0b},
	})
	calleeMod.Memories = []module.Limits{{Min: 1, Max: 1, HasMax: true}}
	callee := functionModule(t, calleeMod).Functions[0]
	if !CanExpandGuardedLeaf(callee, nil) || CanExpandLeaf(callee, nil) {
		t.Fatalf("expected guarded-only leaf candidate: pure=%v guarded=%v", CanExpandLeaf(callee, nil), CanExpandGuardedLeaf(callee, nil))
	}
	// Also test an OOB-capable helper: i32.load(a + 0)
	oobCalleeMod := functionFixture(sig, 0, module.Expr{
		{Op: 0x20, A: 0}, {Op: 0x28, A: 2, B: 0}, {Op: 0x0b},
	})
	oobCalleeMod.Memories = []module.Limits{{Min: 1, Max: 1, HasMax: true}}
	oobCallee := functionModule(t, oobCalleeMod).Functions[0]

	callerMod := &module.Module{
		Types: []module.FuncType{sig},
		Functions: []module.Function{
			{Type: 0, Body: module.Expr{
				{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x10, A: 1},
				{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x10, A: 2},
				{Op: 0x6a}, {Op: 0x41, Bits: 0}, {Op: 0x28, A: 2, B: 0},
				{Op: 0x6a}, {Op: 0x0b},
			}},
			{Type: 0, Body: calleeMod.Functions[0].Body},
			{Type: 0, Body: oobCalleeMod.Functions[0].Body},
		},
		Memories: []module.Limits{{Min: 1, Max: 1, HasMax: true}},
	}
	caller := functionModule(t, callerMod).Functions[0]
	compiled, err := CompileFunctionWithConfig(arch, caller, DefaultLimits(), Config{
		Unmetered:          true,
		GuardedMemory:      true,
		MemoryCount:        1,
		MemoryMinimumPages: 1,
		DirectCallees:      map[uint32]*slots.Function{1: callee, 2: oobCallee},
	})
	if err != nil {
		t.Fatal(err)
	}
	if compiled.InlinedCalls != 2 || len(compiled.TrapSites) < 3 {
		t.Fatalf("expected 2 guarded leaf inlines with trap sites: inlined=%d traps=%d", compiled.InlinedCalls, len(compiled.TrapSites))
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
	raw := make([]byte, 512)
	binary.LittleEndian.PutUint32(raw[0:], 1000)
	binary.LittleEndian.PutUint32(raw[4:], 250)
	binary.LittleEndian.PutUint16(raw[0x100+(4^3)*2:], 777)
	if err := mem.Write(0, raw); err != nil {
		t.Fatal(err)
	}
	ctx, err := native.NewContext(uint64(len(caller.Slots))*16, uint64(len(caller.Slots))*16, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Close()
	if err := ctx.BindMemory(mem); err != nil {
		t.Fatal(err)
	}
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 4})
	writeSlot(t, ctx, 0, 1, value.Value{Lo: 3})
	st, exit, err := ctx.Run(lease, 0, native.State{Depth: 1})
	if err != nil || exit != native.Return {
		t.Fatalf("in-bounds exit=%v err=%v", exit, err)
	}
	retSlot := caller.Args[caller.Code[st.Payload[0]].Extra]
	if got := readSlot(t, ctx, 0, retSlot); uint32(got.Lo) != 1000+250+777 {
		t.Fatalf("got %d want %d", uint32(got.Lo), 1000+250+777)
	}
	// Out-of-bounds inside the second inlined helper must hardware-trap cleanly.
	writeSlot(t, ctx, 0, 0, value.Value{Lo: 65536})
	writeSlot(t, ctx, 0, 1, value.Value{Lo: 3})
	st, exit, err = ctx.Run(lease, 0, native.State{Depth: 1})
	if err != nil || exit != native.Trap || wasm.TrapCode(st.Payload[0]) != wasm.TrapMemoryBounds {
		t.Fatalf("expected TrapMemoryBounds from inlined guarded load, got exit=%v payload=%d err=%v", exit, st.Payload[0], err)
	}
}
