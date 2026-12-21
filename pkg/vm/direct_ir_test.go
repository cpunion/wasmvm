package vm

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cpunion/wasmvm/internal/platform/native"
)

func TestDirectIREndToEndParityFuelQuotasAndFallbacks(t *testing.T) {
	if !native.Available {
		t.Skip("native backend unavailable")
	}
	ctx := context.Background()
	natCfg := DefaultEngineConfig()
	natCfg.Backend = "native"
	natEng, err := NewEngineWithConfig(natCfg)
	if err != nil {
		t.Fatalf("native engine: %v", err)
	}
	defer natEng.Close()

	intCfg := DefaultEngineConfig()
	intCfg.Backend = "interpreter"
	intEng, err := NewEngineWithConfig(intCfg)
	if err != nil {
		t.Fatalf("interpreter engine: %v", err)
	}
	defer intEng.Close()

	// 1. Differential parity on real applications & micro benchmarks (including
	//    sha256-clang, sha256-rust, indirect-calls, globals, floats, unaligned memory)
	//    across unmetered Direct-IR, interpreter, metered Tier-1 fuel, and fuel exhaustion!
	type fixtureCase struct {
		rel          string
		seed         uint32
		iter         uint32
		expectDirect bool
	}
	fixtures := []fixtureCase{
		{"benchmarks/applications/fixtures/sha256-clang.wasm", 305419896, 4, true},
		{"benchmarks/applications/fixtures/sha256-rust.wasm", 305419896, 4, false}, // fn 0 is Direct-IR, fn 1 has bulk memory
		{"benchmarks/embedded/fixtures/integer-mix.wasm", 305419896, 257, true},
		{"benchmarks/embedded/fixtures/function-calls.wasm", 305419896, 257, true},
		{"benchmarks/embedded/fixtures/memory-load-store.wasm", 305419896, 257, true},
		{"benchmarks/native/runtime-fixtures/indirect-calls.wasm", 305419896, 257, true},
		{"benchmarks/native/runtime-fixtures/nested-calls.wasm", 305419896, 64, true},
		{"benchmarks/native/memory-fixtures/dependent-address.wasm", 305419896, 257, true},
		{"benchmarks/native/memory-fixtures/float64-unaligned.wasm", 305419896, 257, true},
		{"benchmarks/native/memory-fixtures/narrow-unaligned.wasm", 305419896, 257, true},
		{"benchmarks/native/global-fixtures/i32.wasm", 305419896, 257, true},
		{"benchmarks/native/global-fixtures/i64.wasm", 305419896, 257, true},
		{"benchmarks/native/global-fixtures/f32.wasm", 305419896, 257, true},
		{"benchmarks/native/global-fixtures/f64.wasm", 305419896, 257, true},
		{"benchmarks/native/float-fixtures/minmax-f64.wasm", 305419896, 257, true},
		{"benchmarks/native/float-fixtures/rounding-f64.wasm", 305419896, 257, true},
		{"benchmarks/native/float-fixtures/convert-signed-f64.wasm", 305419896, 257, true},
		{"benchmarks/native/memory-fixtures/growth-first-call.wasm", 305419896, 64, false}, // memory.grow fails closed to slots
		{"benchmarks/native/runtime-fixtures/globals-tables.wasm", 305419896, 64, false},   // table.set fails closed for table0Pure
	}
	for _, fc := range fixtures {
		raw, err := os.ReadFile(filepath.Join("..", "..", fc.rel))
		if err != nil {
			t.Fatalf("read %s: %v", fc.rel, err)
		}
		nMod, err := natEng.Compile(ctx, raw)
		if err != nil {
			t.Fatalf("native compile %s: %v", fc.rel, err)
		}
		iMod, err := intEng.Compile(ctx, raw)
		if err != nil {
			nMod.Close()
			t.Fatalf("interp compile %s: %v", fc.rel, err)
		}
		if fc.expectDirect && !nMod.native.DirectIRPublished(0) {
			t.Fatalf("%s: expected fn 0 to publish on Direct Typed-IR", fc.rel)
		}
		if nMod.native.DirectIRPublished(-1) || nMod.native.DirectIRPublished(999999) {
			t.Fatalf("%s: out-of-bounds DirectIRPublished must return false", fc.rel)
		}

		nStore, err := natEng.NewStore(DefaultStoreConfig())
		if err != nil {
			t.Fatal(err)
		}
		iStore, err := intEng.NewStore(DefaultStoreConfig())
		if err != nil {
			t.Fatal(err)
		}
		nInst := instantiate(t, NewLinker(nStore), nMod)
		iInst := instantiate(t, NewLinker(iStore), iMod)
		args := []Value{I32(fc.seed), I32(fc.iter)}

		nRes, nErr := export(t, nInst, "run").Call(ctx, args, CallOptions{})
		iRes, iErr := export(t, iInst, "run").Call(ctx, args, CallOptions{})
		if nErr != nil || iErr != nil {
			t.Fatalf("%s call err: native=%v interp=%v", fc.rel, nErr, iErr)
		}
		if bits(t, nRes.Values[0]) != bits(t, iRes.Values[0]) {
			t.Fatalf("%s mismatch: native=%d interp=%d", fc.rel, bits(t, nRes.Values[0]), bits(t, iRes.Values[0]))
		}
		// Lazy metered Tier-1 fuel parity & tight exhaustion.
		mRes, mErr := export(t, nInst, "run").Call(ctx, args, CallOptions{Metered: true, Fuel: 50_000_000})
		if mErr != nil || bits(t, mRes.Values[0]) != bits(t, iRes.Values[0]) {
			t.Fatalf("%s metered mismatch: res=%v err=%v want=%d", fc.rel, mRes, mErr, bits(t, iRes.Values[0]))
		}
		if _, eErr := export(t, nInst, "run").Call(ctx, args, CallOptions{Metered: true, Fuel: 5}); eErr == nil {
			t.Fatalf("%s expected fuel exhaustion with fuel=5", fc.rel)
		}
		nStore.Close()
		iStore.Close()
		nMod.Close()
		iMod.Close()
	}

	// 2. Tight MaxFrames=1 & huge custom MaxFrames on indirect-calls.wasm.
	indRaw, err := os.ReadFile(filepath.Join("..", "..", "benchmarks/native/runtime-fixtures/indirect-calls.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	indMod, err := natEng.Compile(ctx, indRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer indMod.Close()
	tightCfg := DefaultStoreConfig()
	tightCfg.Execution.MaxFrames = 1
	tightStore, err := natEng.NewStore(tightCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tightStore.Close()
	tightInst := instantiate(t, NewLinker(tightStore), indMod)
	if _, err := export(t, tightInst, "run").Call(ctx, []Value{I32(1), I32(4)}, CallOptions{}); err == nil {
		t.Fatal("expected ErrLimit when MaxFrames=1 and indirect call is taken")
	}

	hugeCfg := DefaultStoreConfig()
	hugeCfg.Execution.MaxFrames = 1 << 20
	hugeStore, err := natEng.NewStore(hugeCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer hugeStore.Close()
	hugeInst := instantiate(t, NewLinker(hugeStore), indMod)
	if res, err := export(t, hugeInst, "run").Call(ctx, []Value{I32(305419896), I32(32)}, CallOptions{}); err != nil || len(res.Values) != 1 {
		t.Fatalf("huge MaxFrames failed: res=%v err=%v", res, err)
	}

	// 3. Imported table 0 & exported table 0 fail-closed tests for StaticTable0 / computeDirectIRClosure.
	impTblWasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	impTblWasm = append(impTblWasm, wasmSection(1, 1, 0x60, 1, 0x7f, 1, 0x7f)...)
	impTblWasm = append(impTblWasm, wasmSection(2, 1, 3, 'e', 'n', 'v', 1, 't', 0x01, 0x70, 0x00, 0x02)...) // import env.t table funcref min=2
	impTblWasm = append(impTblWasm, wasmSection(3, 1, 0)...)
	impTblWasm = append(impTblWasm, wasmSection(7, 1, 1, 'f', 0x00, 0)...)
	impCode := append([]byte{1}, wasmFuncBody([]byte{0}, 0x20, 0, 0x20, 0, 0x11, 0, 0)...)
	impTblWasm = append(impTblWasm, wasmSection(10, impCode...)...)
	impTblMod, err := natEng.Compile(ctx, impTblWasm)
	if err != nil {
		t.Fatalf("imported table compile: %v", err)
	}
	if impTblMod.native.DirectIRPublished(0) {
		t.Fatal("expected imported-table call_indirect to stay on slots path")
	}
	impTblMod.Close()

	expTblWasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	expTblWasm = append(expTblWasm, wasmSection(1, 1, 0x60, 1, 0x7f, 1, 0x7f)...)
	expTblWasm = append(expTblWasm, wasmSection(3, 2, 0, 0)...)
	expTblWasm = append(expTblWasm, wasmSection(4, 1, 0x70, 0x00, 0x02)...) // table 0 funcref min=2
	expTblWasm = append(expTblWasm, wasmSection(7, 2, 1, 't', 0x01, 0, 1, 'f', 0x00, 1)...)
	expTblWasm = append(expTblWasm, wasmSection(9, 1, 0x00, 0x41, 0x00, 0x0b, 1, 0x00)...) // elem (0) func 0
	b0 := wasmFuncBody([]byte{0}, 0x20, 0, 0x41, 1, 0x6a)
	b1 := wasmFuncBody([]byte{0}, 0x20, 0, 0x41, 0, 0x11, 0, 0)
	codeSec := append([]byte{2}, b0...)
	codeSec = append(codeSec, b1...)
	expTblWasm = append(expTblWasm, wasmSection(10, codeSec...)...)
	expTblMod, err := natEng.Compile(ctx, expTblWasm)
	if err != nil {
		t.Fatalf("exported table compile: %v", err)
	}
	if expTblMod.native.DirectIRPublished(1) {
		t.Fatal("expected exported-table call_indirect to fail closed to slots path")
	}
	expTblMod.Close()
}
