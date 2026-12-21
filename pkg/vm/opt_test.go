package vm

import (
	"context"
	"errors"
	"testing"

	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func wasmULEB(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func wasmSection(id byte, payload ...byte) []byte {
	out := []byte{id}
	out = append(out, wasmULEB(uint32(len(payload)))...)
	return append(out, payload...)
}

func wasmFuncBody(locals []byte, body ...byte) []byte {
	var content []byte
	content = append(content, locals...)
	content = append(content, body...)
	content = append(content, 0x0b) // end
	return append(wasmULEB(uint32(len(content))), content...)
}

func buildOptTestWasm() []byte {
	// Module exercising Engine.Compile streaming SSA opt + inlining + native dual-view:
	// Types:
	//   0: (i32) -> (i32)
	//   1: () -> ()
	// Import:
	//   func 0: env.bump : type 0
	// Tag:
	//   tag 0: type 1
	// Global:
	//   global 0: immutable i32 = 7
	// Defined functions:
	//   def 0 (idx 1, "compute"): loop calling forward helper idx 4 (inlined) + LICM + strength red + dead-store elim
	//   def 1 (idx 2, "try_call"): try_table { local.set 1 = 10; call idx 5; local.set 1 = 20 } catch -> local.get 1 (must be 10)
	//   def 2 (idx 3, "try_tail"): try_table { return_call idx 5 } catch -> 999 (must NOT catch!)
	//   def 3 (idx 4): forward helper (i * 8) /u 4 + (i %u 16)
	//   def 4 (idx 5): if p0 != 0 { throw 0 } else { return 5 }
	//   def 5 (idx 6, "rec_host"): recursive function with inlined helper idx 4 calling host bump(0)
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	// Type section (1): 2 types
	out = append(out, wasmSection(1,
		2,
		0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32) -> (i32)
		0x60, 0, 0, // type 1: () -> ()
	)...)
	// Import section (2): env.bump func type 0
	out = append(out, wasmSection(2,
		1,
		3, 'e', 'n', 'v',
		4, 'b', 'u', 'm', 'p',
		0x00, 0x00,
	)...)
	// Function section (3): 6 functions all type 0
	out = append(out, wasmSection(3, 6, 0, 0, 0, 0, 0, 0)...)
	// Tag section (13): 1 tag, attribute 0, type 1 (must precede Global section 6)
	out = append(out, wasmSection(13, 1, 0x00, 0x01)...)
	// Global section (6): 1 immutable i32 = 7
	out = append(out, wasmSection(6, 1, 0x7f, 0x00, 0x41, 7, 0x0b)...)
	// Export section (7): compute(1), try_call(2), try_tail(3), rec_host(6)
	var exp []byte
	exp = append(exp, 4)
	for _, e := range []struct {
		name string
		idx  byte
	}{
		{"compute", 1},
		{"try_call", 2},
		{"try_tail", 3},
		{"rec_host", 6},
	} {
		exp = append(exp, byte(len(e.name)))
		exp = append(exp, e.name...)
		exp = append(exp, 0x00, e.idx)
	}
	out = append(out, wasmSection(7, exp...)...)

	// Code section (10): 6 function bodies
	b0 := wasmFuncBody([]byte{1, 3, 0x7f}, // 3 i32 locals: 1=i, 2=sum, 3=dead
		0x41, 0x7b, 0x21, 3, // local.set 3 = -5 (dead)
		0x03, 0x40, // loop void
		0x20, 1, 0x10, 4, // call idx 4 (forward helper)
		0x20, 0, 0x41, 3, 0x6c, // p0 * 3 (loop invariant)
		0x23, 0, 0x6a, // + global.get 0
		0x6a,                   // +
		0x20, 2, 0x6a, 0x21, 2, // sum += ...
		0x20, 1, 0x41, 1, 0x6a, 0x22, 1, // i = i + 1
		0x20, 0, 0x48, 0x0d, 0, // br_if 0 (i <s p0)
		0x0b,    // end loop
		0x20, 2, // return sum
	)
	b1 := wasmFuncBody([]byte{1, 1, 0x7f}, // 1 i32 local: 1
		0x02, 0x40, // block void
		0x1f, 0x40, 1, 0x00, 0, 0, // try_table void (catch tag 0 -> label 0)
		0x41, 10, 0x21, 1, // local.set 1 = 10
		0x20, 0, 0x10, 5, 0x1a, // call idx 5; drop
		0x41, 20, 0x21, 1, // local.set 1 = 20
		0x0b,          // end try_table
		0x20, 1, 0x0f, // return local.get 1
		0x0b,    // end block
		0x20, 1, // return local.get 1
	)
	b2 := wasmFuncBody([]byte{0},
		0x02, 0x40, // block void
		0x1f, 0x40, 1, 0x00, 0, 0, // try_table void (catch tag 0 -> label 0)
		0x20, 0, 0x12, 5, // return_call idx 5
		0x0b,       // end try_table
		0x0b,       // end block
		0x41, 0x37, // 55 (should not be reached when idx 5 throws)
	)
	b3 := wasmFuncBody([]byte{0},
		0x20, 0, 0x41, 8, 0x6c, // p0 * 8
		0x41, 4, 0x6e, // /u 4
		0x20, 0, 0x41, 16, 0x70, // p0 %u 16
		0x6a, // +
	)
	b4 := wasmFuncBody([]byte{0},
		0x20, 0, 0x04, 0x40, // if p0 != 0
		0x08, 0, // throw tag 0
		0x0b,
		0x41, 5, // 5
	)
	b5 := wasmFuncBody([]byte{0},
		0x20, 0, 0x45, // p0 == 0
		0x04, 0x7f, // if (result i32)
		0x41, 0, 0x10, 0, // call env.bump(0)
		0x05,             // else
		0x20, 0, 0x10, 4, // call idx 4 (inlined tiny leaf)
		0x20, 0, 0x41, 1, 0x6b, // p0 - 1
		0x10, 6, // recursive call idx 6
		0x6a, // +
		0x0b, // end if
	)
	var codePayload []byte
	codePayload = append(codePayload, 6)
	for _, b := range [][]byte{b0, b1, b2, b3, b4, b5} {
		codePayload = append(codePayload, b...)
	}
	out = append(out, wasmSection(10, codePayload...)...)
	return out
}

func TestOptDifferentialExceptionsTailCallsAndQuotas(t *testing.T) {
	if !native.Available {
		return
	}
	raw := buildOptTestWasm()

	makeInst := func(t *testing.T, backend string, maxCodeBytes uint64) (*Engine, *Store, *Instance, *CompiledModule) {
		t.Helper()
		cfg := DefaultEngineConfig()
		cfg.Backend = backend
		cfg.Profile = "core3"
		if maxCodeBytes != 0 {
			cfg.Native.MaxCodeBytes = maxCodeBytes
		}
		e, err := NewEngineWithConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		m, err := e.Compile(context.Background(), raw)
		if err != nil {
			e.Close()
			t.Fatal(err)
		}
		s, err := e.NewStore(DefaultStoreConfig())
		if err != nil {
			m.Close()
			e.Close()
			t.Fatal(err)
		}
		l := NewLinker(s)
		bump, err := s.NewFunction(FunctionType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}}, func(_ *Caller, args []Value) ([]Value, error) {
			return []Value{I32(uint32(bits(t, args[0])) + 100)}, nil
		})
		if err != nil {
			s.Close()
			m.Close()
			e.Close()
			t.Fatal(err)
		}
		if err := l.Define("env", "bump", bump); err != nil {
			s.Close()
			m.Close()
			e.Close()
			t.Fatal(err)
		}
		in := instantiate(t, l, m)
		return e, s, in, m
	}

	eInt, sInt, inInt, mInt := makeInst(t, "interpreter", 0)
	defer eInt.Close()
	defer sInt.Close()
	defer mInt.Close()

	eNat, sNat, inNat, mNat := makeInst(t, "native", 0)
	defer eNat.Close()
	defer sNat.Close()
	defer mNat.Close()

	// Verify Engine.Compile routed pure scalar def 0 ("compute") onto Direct
	// Typed-IR (bypassing slots OptFunctions/InlineFunctions) while keeping EH
	// and host-calling functions (def 1, 2, 5) on the canonical slots path.
	if !mNat.native.DirectIRPublished(0) {
		t.Fatal("expected def 0 (compute) to publish on Direct Typed-IR hot path")
	}
	for _, slotsIdx := range []int{1, 2, 4, 5} {
		if mNat.native.DirectIRPublished(slotsIdx) {
			t.Fatalf("expected def %d (EH/throw/host-call) to stay on slots path, not Direct-IR", slotsIdx)
		}
	}

	for _, tc := range []struct {
		name    string
		arg     uint32
		wantErr bool
	}{
		{"compute", 20, false},
		{"try_call", 0, false},
		{"try_call", 1, false},
		{"try_tail", 0, false},
		{"try_tail", 1, true}, // uncaught Wasm exception because return_call exits try_table!
		{"rec_host", 5, false},
	} {
		rInt, errInt := export(t, inInt, tc.name).Call(context.Background(), []Value{I32(tc.arg)}, CallOptions{})
		rNat, errNat := export(t, inNat, tc.name).Call(context.Background(), []Value{I32(tc.arg)}, CallOptions{})
		rMet, errMet := export(t, inNat, tc.name).Call(context.Background(), []Value{I32(tc.arg)}, CallOptions{Metered: true, Fuel: 1 << 20})
		if tc.wantErr {
			if errInt == nil || errNat == nil || errMet == nil {
				t.Fatalf("%s(%d): expected uncaught exception in all modes, got int=%v nat=%v met=%v", tc.name, tc.arg, errInt, errNat, errMet)
			}
			continue
		}
		if errInt != nil || errNat != nil || errMet != nil {
			t.Fatalf("%s(%d): unexpected error int=%v nat=%v met=%v", tc.name, tc.arg, errInt, errNat, errMet)
		}
		if bits(t, rInt.Values[0]) != bits(t, rNat.Values[0]) || bits(t, rInt.Values[0]) != bits(t, rMet.Values[0]) {
			t.Fatalf("%s(%d): mismatch int=%d nat=%d met=%d", tc.name, tc.arg, bits(t, rInt.Values[0]), bits(t, rNat.Values[0]), bits(t, rMet.Values[0]))
		}
		if tc.name == "try_call" && tc.arg == 1 && bits(t, rNat.Values[0]) != 10 {
			t.Fatalf("try_call(1) must observe local.set 1 = 10 before throw, got %d", bits(t, rNat.Values[0]))
		}
	}

	// Verify exact fuel accounting matches interpreter on native metered mode.
	rIntF, err := export(t, inInt, "compute").Call(context.Background(), []Value{I32(5)}, CallOptions{Metered: true, Fuel: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rNatF, err := export(t, inNat, "compute").Call(context.Background(), []Value{I32(5)}, CallOptions{Metered: true, Fuel: 10000})
	if err != nil {
		t.Fatal(err)
	}
	if rIntF.FuelRemaining != rNatF.FuelRemaining {
		t.Fatalf("metered fuel mismatch: int=%d nat=%d", rIntF.FuelRemaining, rNatF.FuelRemaining)
	}

	// Verify tight MaxCodeBytes fallback drops SSA inlining cleanly before failing.
	for _, budget := range []uint64{1 << 16, 1 << 14, 4096} {
		cfg := DefaultEngineConfig()
		cfg.Backend = "native"
		cfg.Profile = "core3"
		cfg.Native.MaxCodeBytes = budget
		eTight, err := NewEngineWithConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		cm, err := eTight.Compile(context.Background(), raw)
		if err != nil && !errors.Is(err, wasm.ErrLimit) {
			eTight.Close()
			t.Fatalf("budget %d unexpected err: %v", budget, err)
		}
		if cm != nil {
			cm.Close()
		}
		eTight.Close()
	}
}
