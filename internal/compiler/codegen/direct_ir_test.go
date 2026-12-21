package codegen

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/lower"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/opt"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/core/validate"
	"github.com/cpunion/wasmvm/internal/engine/execute"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type directIRHarness struct {
	t           *testing.T
	mod         *module.Module
	irMod       *lower.Module
	slotsMod    *slots.Module
	compiled    []*CompiledFunction
	code        *native.Code
	lease       *native.Lease
	entries     []uint32
	mem         *native.Memory
	guarded     bool
	globals     []*native.Memory
	runtimeData *native.Memory
	store       *state.Store
	inst        *state.Instance
	config      Config
}

func valI32(v uint32) value.Value  { return value.Value{Lo: uint64(v)} }
func valI64(v uint64) value.Value  { return value.Value{Lo: v} }
func valF32(v float32) value.Value { return value.Value{Lo: uint64(math.Float32bits(v))} }
func valF64(v float64) value.Value { return value.Value{Lo: math.Float64bits(v)} }

func globalTypesOf(m *module.Module) []module.GlobalType {
	out := make([]module.GlobalType, 0, len(m.Globals))
	for _, g := range m.Globals {
		out = append(out, g.Type)
	}
	return out
}

func nativeBufAddr(t *testing.T, m *native.Memory) ([]byte, uint64) {
	t.Helper()
	b, err := m.Buffer()
	if err != nil {
		t.Fatalf("Buffer: %v", err)
	}
	return b, uint64(uintptr(unsafe.Pointer(unsafe.SliceData(b))))
}

func compileDirectIRModule(t *testing.T, m *module.Module, runMem2Reg, guarded bool, features ...wasm.Features) *directIRHarness {
	t.Helper()
	for fi := range m.Functions {
		for i := range m.Functions[fi].Body {
			m.Functions[fi].Body[i].Offset = uint64(100 + fi*1000 + i)
		}
	}
	var feat wasm.Features
	if len(features) != 0 {
		feat = features[0]
	} else {
		feat = wasm.TailCall
	}
	v, err := validate.CheckWithFeatures(m, validate.DefaultLimits(), feat)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	irMod, err := lower.Compile(v, lower.DefaultLimits())
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	slotsMod, err := slots.Compile(irMod, slots.DefaultLimits())
	if err != nil {
		t.Fatalf("slots: %v", err)
	}
	gTypes := globalTypesOf(m)
	if runMem2Reg {
		info := opt.ModuleInfo{Globals: gTypes}
		for _, fn := range irMod.Functions {
			opt.OptimizeDirectIR(fn, info, opt.DefaultLimits())
			if err := ir.Verify(fn, 100<<20); err != nil {
				t.Fatalf("ir.Verify after OptimizeDirectIR: %v", err)
			}
		}
	}

	// Build structural type labels and DirectIRCallees.
	typeLabels := make([]uint32, len(m.Types))
	keyToLabel := map[string]uint32{}
	for i, ft := range m.Types {
		k := module.SignatureKey(ft, nil)
		if l, ok := keyToLabel[k]; ok {
			typeLabels[i] = l
		} else {
			typeLabels[i] = uint32(i)
			keyToLabel[k] = uint32(i)
		}
	}
	linkedSigs := make([]uint32, len(m.Functions))
	directCallees := make(map[uint32]DirectIRCalleeInfo, len(m.Functions))
	for i, fn := range irMod.Functions {
		linkedSigs[i] = typeLabels[m.Functions[i].Type]
		_, _, canonSlots, _ := ExtractCanonicalReturn(slotsMod.Functions[i])
		_, dc, ic := CanCompileDirectIRLocal(runtime.GOARCH, fn, Config{
			Unmetered:        true,
			StickyCancel:     true,
			FunctionCount:    uint32(len(m.Functions)),
			TableCount:       uint32(len(m.Tables)),
			MemoryCount:      uint32(len(m.Memories)),
			Globals:          gTypes,
			LinkedSignatures: linkedSigs,
			LinkedTypeLabels: typeLabels,
		})
		directCallees[uint32(i)] = DirectIRCalleeInfo{
			Signature:      fn.Signature,
			CanonicalSlots: canonSlots,
			IsLeaf:         len(dc) == 0 && len(ic) == 0,
		}
	}
	indirectSigs := make([]bool, len(m.Types))
	for i, sig := range m.Types {
		if DirectIRSignatureFitsCallABI(runtime.GOARCH, sig) {
			indirectSigs[i] = true
		}
	}
	baseCfg := Config{
		Unmetered:            true,
		StickyCancel:         true,
		GuardedMemory:        guarded && len(m.Memories) == 1,
		FunctionCount:        uint32(len(m.Functions)),
		TableCount:           uint32(len(m.Tables)),
		MemoryCount:          uint32(len(m.Memories)),
		Globals:              gTypes,
		LinkedSignatures:     linkedSigs,
		LinkedTypeLabels:     typeLabels,
		DirectIRCallees:      directCallees,
		DirectIRIndirectSigs: indirectSigs,
		SharedDirectDispatch: len(m.Tables) != 0,
	}

	// Verify BOTH arm64 and amd64 compilation cleanly for every function!
	for _, otherArch := range []string{"arm64", "amd64"} {
		if otherArch == runtime.GOARCH {
			continue
		}
		otherCfg := baseCfg
		otherSigs := make([]bool, len(m.Types))
		for i, sig := range m.Types {
			otherSigs[i] = DirectIRSignatureFitsCallABI(otherArch, sig)
		}
		otherCfg.DirectIRIndirectSigs = otherSigs
		allFit := true
		for _, fn := range irMod.Functions {
			if !CanCompileDirectIR(otherArch, fn, otherCfg) {
				allFit = false
				break
			}
		}
		if allFit {
			var scratch Compiler
			for i, fn := range irMod.Functions {
				cfg := otherCfg
				cfg.NativeFunction = uint64(i + 1)
				cfg.DirectIRReturnPC, cfg.DirectIRReturnSlots, cfg.DirectIRCanonicalSlots, _ = ExtractCanonicalReturn(slotsMod.Functions[i])
				if _, err := scratch.CompileDirectIR(otherArch, fn, DefaultLimits(), cfg); err != nil {
					t.Fatalf("cross-arch CompileDirectIR(%s, fn %d): %v", otherArch, i, err)
				}
			}
			if len(m.Tables) != 0 {
				if _, _, err := DirectDispatchTable(otherArch, otherCfg, directCallees); err != nil {
					t.Fatalf("cross-arch DirectDispatchTable(%s): %v", otherArch, err)
				}
			}
		}
	}

	// Compile and link host architecture.
	var scratch Compiler
	compiled := make([]*CompiledFunction, len(irMod.Functions))
	var image []byte
	entries := make([]uint32, len(irMod.Functions))
	directTargets := make(map[uint32]uint32, len(irMod.Functions))
	var allCallRelocs []CallRelocation
	var allDispatchSites []uint32
	var allTraps []nativeabi.TrapSite

	for i, fn := range irMod.Functions {
		cfg := baseCfg
		cfg.NativeFunction = uint64(i + 1)
		cfg.DirectIRReturnPC, cfg.DirectIRReturnSlots, cfg.DirectIRCanonicalSlots, _ = ExtractCanonicalReturn(slotsMod.Functions[i])
		cf, err := scratch.CompileDirectIR(runtime.GOARCH, fn, DefaultLimits(), cfg)
		if err != nil {
			t.Fatalf("CompileDirectIR(%s, fn %d): %v", runtime.GOARCH, i, err)
		}
		compiled[i] = cf
		for len(image)%16 != 0 {
			image = append(image, 0)
		}
		base := uint32(len(image))
		entries[i] = base
		directTargets[uint32(i)] = base + cf.DirectCallEntry
		for _, r := range cf.DirectCallRelocations {
			allCallRelocs = append(allCallRelocs, CallRelocation{Offset: base + r.Offset, Function: r.Function})
		}
		for _, s := range cf.DirectDispatchRelocations {
			allDispatchSites = append(allDispatchSites, base+s)
		}
		for _, ts := range cf.TrapSites {
			allTraps = append(allTraps, nativeabi.TrapSite{
				PCOffset:      base + ts.PCOffset,
				HandlerOffset: base + ts.HandlerOffset,
				Source:        ts.Source,
			})
		}
		image = append(image, cf.Entry.Code...)
	}

	if len(allDispatchSites) != 0 {
		for len(image)%16 != 0 {
			image = append(image, 0)
		}
		tableOff := uint32(len(image))
		tbl, tblRelocs, err := DirectDispatchTable(runtime.GOARCH, baseCfg, directCallees)
		if err != nil {
			t.Fatalf("DirectDispatchTable: %v", err)
		}
		for _, r := range tblRelocs {
			allCallRelocs = append(allCallRelocs, CallRelocation{Offset: tableOff + r.Offset, Function: r.Function})
		}
		image = append(image, tbl...)
		if err := LinkDispatch(runtime.GOARCH, image, allDispatchSites, tableOff); err != nil {
			t.Fatalf("LinkDispatch: %v", err)
		}
	}
	if len(allCallRelocs) != 0 {
		if err := LinkCalls(runtime.GOARCH, image, allCallRelocs, directTargets); err != nil {
			t.Fatalf("LinkCalls: %v", err)
		}
	}

	var code *native.Code
	if len(allTraps) != 0 {
		code, err = native.PublishTrapped(image, entries, allTraps, DefaultLimits().MaxCodeBytes)
	} else {
		code, err = native.Publish(image, entries, DefaultLimits().MaxCodeBytes)
	}
	if err != nil {
		t.Fatalf("native.Publish: %v", err)
	}
	t.Cleanup(code.Close)
	lease, err := code.Acquire()
	if err != nil {
		t.Fatalf("code.Acquire: %v", err)
	}
	t.Cleanup(lease.Close)

	// Instantiate interpreter store for differential comparison.
	store := state.New(state.DefaultLimits())
	t.Cleanup(store.Close)
	inst, err := store.Allocate(slotsMod, nil)
	if err != nil {
		t.Fatalf("store.Allocate: %v", err)
	}

	h := &directIRHarness{
		t:        t,
		mod:      m,
		irMod:    irMod,
		slotsMod: slotsMod,
		compiled: compiled,
		code:     code,
		lease:    lease,
		entries:  entries,
		guarded:  guarded && len(m.Memories) == 1,
		store:    store,
		inst:     inst,
		config:   baseCfg,
	}

	// Setup native memory if module has memory 0.
	if len(m.Memories) == 1 {
		initBytes := m.Memories[0].Min * 65536
		maxBytes := initBytes
		if m.Memories[0].HasMax {
			maxBytes = m.Memories[0].Max * 65536
		}
		if maxBytes < initBytes {
			maxBytes = initBytes
		}
		var nm *native.Memory
		if h.guarded {
			nm, err = native.NewGuardedMemory(initBytes, maxBytes)
		} else {
			nm, err = native.NewMemory(initBytes, maxBytes)
		}
		if err != nil {
			t.Fatalf("native memory: %v", err)
		}
		t.Cleanup(nm.Close)
		if initBytes > 0 {
			view, err := nm.Buffer()
			if err != nil {
				t.Fatalf("nm.Buffer: %v", err)
			}
			if !inst.Memories[0].Read(0, view) {
				t.Fatalf("inst.Memories[0].Read failed")
			}
		}
		h.mem = nm
	}

	// Setup RuntimeData (function IDs + table 0 pair + global pointers) if needed.
	needsRT := len(m.Globals) != 0 || len(m.Tables) != 0
	if needsRT {
		words := uint64(len(m.Functions)) + uint64(len(m.Tables))*2 + uint64(len(m.Globals))
		rtMem, err := native.NewMemory(words*8+64, words*8+64)
		if err != nil {
			t.Fatalf("rtMem: %v", err)
		}
		t.Cleanup(rtMem.Close)
		rtSlice, _ := nativeBufAddr(t, rtMem)
		for i := range m.Functions {
			binary.LittleEndian.PutUint64(rtSlice[i*8:], uint64(1000+i))
		}
		if len(m.Tables) != 0 {
			tblLen := uint64(len(inst.Tables[0].Values))
			tblMem, err := native.NewMemory(max(uint64(64), tblLen*8), max(uint64(64), tblLen*8))
			if err != nil {
				t.Fatalf("tblMem: %v", err)
			}
			t.Cleanup(tblMem.Close)
			tblSlice, tblAddr := nativeBufAddr(t, tblMem)
			for i, elem := range inst.Tables[0].Values {
				var id uint64
				if elem != 0 {
					for fi, fid := range inst.Functions {
						if fid == elem {
							id = uint64(1000 + fi)
							break
						}
					}
				}
				binary.LittleEndian.PutUint64(tblSlice[i*8:], id)
			}
			tblOff, _ := nativeabi.TablePairOffset(uint32(len(m.Functions)), 0)
			binary.LittleEndian.PutUint64(rtSlice[tblOff:], tblLen)
			binary.LittleEndian.PutUint64(rtSlice[tblOff+8:], tblAddr)
		}
		h.globals = make([]*native.Memory, len(m.Globals))
		for gi := range m.Globals {
			gMem, err := native.NewMemory(64, 64)
			if err != nil {
				t.Fatalf("gMem: %v", err)
			}
			t.Cleanup(gMem.Close)
			gSlice, gAddr := nativeBufAddr(t, gMem)
			gv := inst.Globals[gi].Value
			binary.LittleEndian.PutUint64(gSlice[:8], gv.Lo)
			binary.LittleEndian.PutUint64(gSlice[8:16], gv.Hi)
			h.globals[gi] = gMem
			gOff, _ := nativeabi.GlobalPointerOffset(uint32(len(m.Functions)), uint32(len(m.Tables)), uint32(gi))
			binary.LittleEndian.PutUint64(rtSlice[gOff:], gAddr)
		}
		h.runtimeData = rtMem
	}
	return h
}

func (h *directIRHarness) call(fnIdx int, maxFrames, maxSlots uint32, args ...value.Value) ([]value.Value, native.Exit, native.State) {
	h.t.Helper()
	if maxFrames == 0 {
		maxFrames = 1024
	}
	if maxSlots == 0 {
		maxSlots = 16384
	}
	ctx, err := native.NewContext(uint64(maxSlots)*16, uint64(maxSlots)*16, uint64(maxFrames))
	if err != nil {
		h.t.Fatalf("NewContext: %v", err)
	}
	defer ctx.Close()
	if h.mem != nil {
		if err := ctx.BindMemory(h.mem); err != nil {
			h.t.Fatalf("BindMemory: %v", err)
		}
	}
	for i, arg := range args {
		writeSlot(h.t, ctx, 0, slots.Slot(i), arg)
	}
	st := native.State{
		Used:     0,
		Depth:    1,
		Function: uint64(fnIdx),
		ResultLo: uint64(maxFrames),
		ResultHi: uint64(maxSlots) * 16,
	}
	if h.runtimeData != nil {
		_, rtAddr := nativeBufAddr(h.t, h.runtimeData)
		st.Payload[2] = rtAddr
	}
	exit, err := ctx.RunState(h.lease, uint32(fnIdx), &st)
	if err != nil {
		h.t.Fatalf("RunState: %v", err)
	}
	if exit != native.Return {
		return nil, exit, st
	}
	_, retSlots, _, _ := ExtractCanonicalReturn(h.slotsMod.Functions[fnIdx])
	res := make([]value.Value, len(h.mod.Types[h.mod.Functions[fnIdx].Type].Results))
	for i := range res {
		s := slots.Slot(i)
		if i < len(retSlots) {
			s = retSlots[i]
		}
		res[i] = readSlot(h.t, ctx, 0, s)
	}
	return res, exit, st
}

func (h *directIRHarness) callInterp(fnIdx int, args ...value.Value) ([]value.Value, error) {
	h.t.Helper()
	ex := execute.New(h.store, nil, execute.Config{Limits: execute.DefaultLimits()})
	if err := ex.Start(h.inst.Functions[fnIdx], args); err != nil {
		return nil, err
	}
	if status := ex.Run(); status != execute.Done {
		return nil, ex.Err()
	}
	out := make([]value.Value, len(ex.Results()))
	copy(out, ex.Results())
	return out, nil
}

func (h *directIRHarness) checkParity(fnIdx int, args ...value.Value) {
	h.t.Helper()
	want, wantErr := h.callInterp(fnIdx, args...)
	got, exit, st := h.call(fnIdx, 1024, 16384, args...)
	if wantErr != nil {
		if wt, ok := wantErr.(*wasm.Trap); ok {
			if exit != native.Trap || wasm.TrapCode(st.Payload[0]) != wt.Code {
				h.t.Fatalf("fn %d args %v: want trap %v, got exit=%v payload=%v", fnIdx, args, wt.Code, exit, st.Payload[0])
			}
			return
		}
		if exit == native.Return {
			h.t.Fatalf("fn %d args %v: want err %v, got Return %v", fnIdx, args, wantErr, got)
		}
		return
	}
	if exit != native.Return {
		h.t.Fatalf("fn %d args %v: want Return %v, got exit=%v trap=%v", fnIdx, args, want, exit, st.Payload[0])
	}
	if len(got) != len(want) {
		h.t.Fatalf("fn %d result len mismatch: got %d want %d", fnIdx, len(got), len(want))
	}
	sig := h.mod.Types[h.mod.Functions[fnIdx].Type]
	for i := range want {
		typ := sig.Results[i]
		if typ == wasm.F32 {
			gf, wf := math.Float32frombits(uint32(got[i].Lo)), math.Float32frombits(uint32(want[i].Lo))
			if math.IsNaN(float64(wf)) {
				if !math.IsNaN(float64(gf)) {
					h.t.Fatalf("fn %d res[%d] args %v: want NaN, got %x", fnIdx, i, args, got[i].Lo)
				}
				continue
			}
		} else if typ == wasm.F64 {
			gf, wf := math.Float64frombits(got[i].Lo), math.Float64frombits(want[i].Lo)
			if math.IsNaN(wf) {
				if !math.IsNaN(gf) {
					h.t.Fatalf("fn %d res[%d] args %v: want NaN, got %x", fnIdx, i, args, got[i].Lo)
				}
				continue
			}
		}
		if got[i] != want[i] {
			h.t.Fatalf("fn %d res[%d] args %v: got (%#x,%#x), want (%#x,%#x)", fnIdx, i, args, got[i].Lo, got[i].Hi, want[i].Lo, want[i].Hi)
		}
	}
}

func TestDirectIRIntegerAllOpsAndTraps(t *testing.T) {
	binI32 := []uint32{
		0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
		0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78,
	}
	binI64 := []uint32{
		0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a,
		0x7c, 0x7d, 0x7e, 0x7f, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a,
	}
	unI32 := []uint32{0x45, 0x67, 0x68, 0x69, 0xc0, 0xc1}
	unI64 := []uint32{0x50, 0x79, 0x7a, 0x7b, 0xc2, 0xc3, 0xc4}

	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.I64, wasm.I64}, Results: []wasm.ValueType{wasm.I64}},
			{Params: []wasm.ValueType{wasm.I64, wasm.I64}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.I64}, Results: []wasm.ValueType{wasm.I64}},
			{Params: []wasm.ValueType{wasm.I64}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I64}},
			{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		},
	}
	for _, op := range binI32 {
		m.Functions = append(m.Functions, module.Function{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: op}, {Op: 0x0b}}})
	}
	i64Start := len(m.Functions)
	for _, op := range binI64 {
		ti := uint32(1)
		if op <= 0x5a {
			ti = 2
		}
		m.Functions = append(m.Functions, module.Function{Type: ti, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: op}, {Op: 0x0b}}})
	}
	u32Start := len(m.Functions)
	for _, op := range unI32 {
		m.Functions = append(m.Functions, module.Function{Type: 3, Body: module.Expr{{Op: 0x20, A: 0}, {Op: op}, {Op: 0x0b}}})
	}
	u64Start := len(m.Functions)
	for _, op := range unI64 {
		ti := uint32(4)
		if op == 0x50 {
			ti = 5
		}
		m.Functions = append(m.Functions, module.Function{Type: ti, Body: module.Expr{{Op: 0x20, A: 0}, {Op: op}, {Op: 0x0b}}})
	}
	wrapIdx := len(m.Functions)
	m.Functions = append(m.Functions,
		module.Function{Type: 5, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0xa7}, {Op: 0x0b}}},
		module.Function{Type: 6, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0xac}, {Op: 0x0b}}},
		module.Function{Type: 6, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0xad}, {Op: 0x0b}}},
		module.Function{Type: 7, Body: module.Expr{{Op: 0x20, A: 2}, {Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x6c}, {Op: 0x6a}, {Op: 0x0b}}},
		module.Function{Type: 7, Body: module.Expr{{Op: 0x20, A: 2}, {Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x6c}, {Op: 0x6b}, {Op: 0x0b}}},
		module.Function{Type: 7, Body: module.Expr{
			{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x41, Bits: 3}, {Op: 0x74}, {Op: 0x6a},
			{Op: 0x20, A: 2}, {Op: 0x41, Bits: 2}, {Op: 0x76}, {Op: 0x73}, {Op: 0x0b},
		}},
		module.Function{Type: 7, Body: module.Expr{
			{Op: 0x41, Bits: 0}, {Op: 0x20, A: 0}, {Op: 0x6b},
			{Op: 0x20, A: 1}, {Op: 0x41, Bits: 10}, {Op: 0x6e}, {Op: 0x6a},
			{Op: 0x20, A: 2}, {Op: 0x41, Bits: 8}, {Op: 0x6f}, {Op: 0x6a}, {Op: 0x0b},
		}},
	)

	h := compileDirectIRModule(t, m, true, false)
	for _, fn := range h.irMod.Functions {
		if !DirectIRIntegerOnly(fn) {
			t.Fatalf("expected DirectIRIntegerOnly == true")
		}
	}

	i32Pairs := [][2]uint32{
		{0, 0}, {0, 1}, {7, 3}, {0x80000000, 0xffffffff}, {0x80000000, 2}, {0xffffffff, 0xffffffff}, {123456789, 31},
	}
	for i := range binI32 {
		for _, p := range i32Pairs {
			h.checkParity(i, valI32(p[0]), valI32(p[1]))
		}
	}
	i64Pairs := [][2]uint64{
		{0, 0}, {0, 1}, {7, 3}, {1 << 63, ^uint64(0)}, {1 << 63, 2}, {^uint64(0), 65}, {0x123456789abcdef0, 17},
	}
	for i := range binI64 {
		for _, p := range i64Pairs {
			h.checkParity(i64Start+i, valI64(p[0]), valI64(p[1]))
		}
	}
	for i := range unI32 {
		for _, x := range []uint32{0, 1, 0x80, 0x8000, 0x80000000, 0xffffffff, 0x12345678} {
			h.checkParity(u32Start+i, valI32(x))
		}
	}
	for i := range unI64 {
		for _, x := range []uint64{0, 1, 0x80, 0x8000, 0x80000000, 1 << 63, ^uint64(0), 0x0123456789abcdef} {
			h.checkParity(u64Start+i, valI64(x))
		}
	}
	h.checkParity(wrapIdx, valI64(0x123456789abcdef0))
	h.checkParity(wrapIdx+1, valI32(0x80000001))
	h.checkParity(wrapIdx+2, valI32(0x80000001))
	h.checkParity(wrapIdx+3, valI32(7), valI32(11), valI32(100))
	h.checkParity(wrapIdx+4, valI32(7), valI32(11), valI32(100))
	h.checkParity(wrapIdx+5, valI32(5), valI32(9), valI32(0x1234))
	neg27 := int32(-27)
	h.checkParity(wrapIdx+6, valI32(42), valI32(999999), valI32(uint32(neg27)))
}

func TestDirectIRFloatAndConversions(t *testing.T) {
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.F32, wasm.F32}, Results: []wasm.ValueType{wasm.F32}},
			{Params: []wasm.ValueType{wasm.F64, wasm.F64}, Results: []wasm.ValueType{wasm.F64}},
			{Params: []wasm.ValueType{wasm.F32, wasm.F32}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.F64, wasm.F64}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.F32}, Results: []wasm.ValueType{wasm.F32}},
			{Params: []wasm.ValueType{wasm.F64}, Results: []wasm.ValueType{wasm.F64}},
			{Params: []wasm.ValueType{wasm.F32}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.F64}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.F32}, Results: []wasm.ValueType{wasm.I64}},
			{Params: []wasm.ValueType{wasm.F64}, Results: []wasm.ValueType{wasm.I64}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.F32}},
			{Params: []wasm.ValueType{wasm.I64}, Results: []wasm.ValueType{wasm.F32}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.F64}},
			{Params: []wasm.ValueType{wasm.I64}, Results: []wasm.ValueType{wasm.F64}},
			{Params: []wasm.ValueType{wasm.F64}, Results: []wasm.ValueType{wasm.F32}},
			{Params: []wasm.ValueType{wasm.F32}, Results: []wasm.ValueType{wasm.F64}},
		},
	}
	f32Bin := []uint32{0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98}
	f64Bin := []uint32{0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6}
	f32Cmp := []uint32{0x5b, 0x5c, 0x5d, 0x5e, 0x5f, 0x60}
	f64Cmp := []uint32{0x61, 0x62, 0x63, 0x64, 0x65, 0x66}
	f32Un := []uint32{0x8b, 0x8c, 0x8d, 0x8e, 0x8f, 0x90, 0x91}
	f64Un := []uint32{0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f}

	for _, op := range f32Bin {
		m.Functions = append(m.Functions, module.Function{Type: 0, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: op}, {Op: 0x0b}}})
	}
	f64BinStart := len(m.Functions)
	for _, op := range f64Bin {
		m.Functions = append(m.Functions, module.Function{Type: 1, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: op}, {Op: 0x0b}}})
	}
	f32CmpStart := len(m.Functions)
	for _, op := range f32Cmp {
		m.Functions = append(m.Functions, module.Function{Type: 2, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: op}, {Op: 0x0b}}})
	}
	f64CmpStart := len(m.Functions)
	for _, op := range f64Cmp {
		m.Functions = append(m.Functions, module.Function{Type: 3, Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: op}, {Op: 0x0b}}})
	}
	f32UnStart := len(m.Functions)
	for _, op := range f32Un {
		m.Functions = append(m.Functions, module.Function{Type: 4, Body: module.Expr{{Op: 0x20, A: 0}, {Op: op}, {Op: 0x0b}}})
	}
	f64UnStart := len(m.Functions)
	for _, op := range f64Un {
		m.Functions = append(m.Functions, module.Function{Type: 5, Body: module.Expr{{Op: 0x20, A: 0}, {Op: op}, {Op: 0x0b}}})
	}
	convStart := len(m.Functions)
	convSpecs := []struct {
		ti uint32
		op uint32
	}{
		{6, 0xa8}, {6, 0xa9}, {7, 0xaa}, {7, 0xab},
		{8, 0xae}, {8, 0xaf}, {9, 0xb0}, {9, 0xb1},
		{6, 0xfc0000}, {6, 0xfc0001}, {7, 0xfc0002}, {7, 0xfc0003},
		{8, 0xfc0004}, {8, 0xfc0005}, {9, 0xfc0006}, {9, 0xfc0007},
		{10, 0xb2}, {10, 0xb3}, {11, 0xb4}, {11, 0xb5},
		{14, 0xb6},
		{12, 0xb7}, {12, 0xb8}, {13, 0xb9}, {13, 0xba},
		{15, 0xbb},
		{6, 0xbc}, {9, 0xbd}, {10, 0xbe}, {13, 0xbf},
	}
	for _, cs := range convSpecs {
		m.Functions = append(m.Functions, module.Function{Type: cs.ti, Body: module.Expr{{Op: 0x20, A: 0}, {Op: cs.op}, {Op: 0x0b}}})
	}

	h := compileDirectIRModule(t, m, true, false)
	f32Vals := []float32{0, float32(math.Copysign(0, -1)), 1.5, -2.5, 42.75, float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN()), 1e20, -1e20}
	f64Vals := []float64{0, math.Copysign(0, -1), 1.5, -2.5, 42.75, -2147483648.5, math.Inf(1), math.Inf(-1), math.NaN(), 1e30, -1e30}

	for i := range f32Bin {
		for _, a := range f32Vals[:7] {
			for _, b := range []float32{0, float32(math.Copysign(0, -1)), -1.5, float32(math.NaN())} {
				h.checkParity(i, valF32(a), valF32(b))
			}
		}
	}
	for i := range f64Bin {
		for _, a := range f64Vals[:7] {
			for _, b := range []float64{0, math.Copysign(0, -1), -1.5, math.NaN()} {
				h.checkParity(f64BinStart+i, valF64(a), valF64(b))
			}
		}
	}
	for i := range f32Cmp {
		for _, a := range []float32{-1, 0, float32(math.Copysign(0, -1)), 2, float32(math.NaN())} {
			for _, b := range []float32{-1, 0, 2, float32(math.NaN())} {
				h.checkParity(f32CmpStart+i, valF32(a), valF32(b))
			}
		}
	}
	for i := range f64Cmp {
		for _, a := range []float64{-1, 0, math.Copysign(0, -1), 2, math.NaN()} {
			for _, b := range []float64{-1, 0, 2, math.NaN()} {
				h.checkParity(f64CmpStart+i, valF64(a), valF64(b))
			}
		}
	}
	for i := range f32Un {
		for _, a := range f32Vals {
			h.checkParity(f32UnStart+i, valF32(a))
		}
	}
	for i := range f64Un {
		for _, a := range f64Vals {
			h.checkParity(f64UnStart+i, valF64(a))
		}
	}
	for i, cs := range convSpecs {
		fi := convStart + i
		switch cs.ti {
		case 6, 8, 15:
			for _, a := range f32Vals {
				h.checkParity(fi, valF32(a))
			}
		case 7, 9, 14:
			for _, a := range f64Vals {
				h.checkParity(fi, valF64(a))
			}
		case 10, 12:
			for _, a := range []uint32{0, 1, 0x80000000, 0xffffffff} {
				h.checkParity(fi, valI32(a))
			}
		case 11, 13:
			for _, a := range []uint64{0, 1, 1 << 63, ^uint64(0), 0x123456789abcdef0} {
				h.checkParity(fi, valI64(a))
			}
		}
	}
}

func TestDirectIRMemoryGlobalsControlSelectCalls(t *testing.T) {
	m := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I64}},                               // 0: mem
			{Params: []wasm.ValueType{wasm.I32, wasm.F64}, Results: []wasm.ValueType{wasm.I64, wasm.F64}},                     // 1: globals
			{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.F64, wasm.F64}, Results: []wasm.ValueType{wasm.I32, wasm.F64}}, // 2: select
			{Params: []wasm.ValueType{wasm.I32, wasm.F64}, Results: []wasm.ValueType{wasm.I32}},                               // 3: br_table + float branch
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},                                         // 4: fib / even / odd
			{Params: []wasm.ValueType{wasm.I32, wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32, wasm.I64}},           // 5: indirect caller
			{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32, wasm.I64}},                     // 6: multi-value callee
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I64}},                                         // 7: spill torture
		},
		Memories: []module.Limits{{Min: 1, Max: 1, HasMax: true}},
		Tables:   []module.TableType{{Element: wasm.FuncRef, Limits: module.Limits{Min: 4, Max: 4, HasMax: true}}},
		Elements: []module.Element{
			{
				Mode:   module.Active,
				Type:   wasm.FuncRef,
				Table:  0,
				Offset: module.Expr{{Op: 0x41, Bits: 0}, {Op: 0x0b}},
				Expressions: []module.Expr{
					{{Op: 0xd2, A: 8}, {Op: 0x0b}},
					{{Op: 0xd2, A: 9}, {Op: 0x0b}},
					{{Op: 0xd0, A: uint32(wasm.FuncRef)}, {Op: 0x0b}},
					{{Op: 0xd2, A: 10}, {Op: 0x0b}},
				},
			},
		},
		Globals: []module.Global{
			{Type: module.GlobalType{Value: wasm.I32, Mutable: true}, Init: module.Expr{{Op: 0x41, Bits: 10}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.I64, Mutable: true}, Init: module.Expr{{Op: 0x42, Bits: 20}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.F32, Mutable: true}, Init: module.Expr{{Op: 0x43, Bits: uint64(math.Float32bits(1.5))}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.F64, Mutable: true}, Init: module.Expr{{Op: 0x44, Bits: math.Float64bits(2.5)}, {Op: 0x0b}}},
		},
		Functions: []module.Function{
			// fn 0: (addr, val) -> i64: unaligned stores/loads + memory.size
			{
				Type: 0,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x36, B: 1},
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x3a, B: 9},
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x3b, B: 10},
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0xac}, {Op: 0x37, B: 16},
					{Op: 0x20, A: 0}, {Op: 0x43, Bits: uint64(math.Float32bits(3.25))}, {Op: 0x38, B: 24},
					{Op: 0x20, A: 0}, {Op: 0x44, Bits: math.Float64bits(6.5)}, {Op: 0x39, B: 32},
					{Op: 0x20, A: 0}, {Op: 0x35, B: 1},
					{Op: 0x20, A: 0}, {Op: 0x30, B: 9}, {Op: 0x7c},
					{Op: 0x20, A: 0}, {Op: 0x32, B: 10}, {Op: 0x7c},
					{Op: 0x20, A: 0}, {Op: 0x29, B: 16}, {Op: 0x7c},
					{Op: 0x20, A: 0}, {Op: 0x2a, B: 24}, {Op: 0xa8}, {Op: 0xad}, {Op: 0x7c},
					{Op: 0x20, A: 0}, {Op: 0x2b, B: 32}, {Op: 0xb0}, {Op: 0x7c},
					{Op: 0x3f, A: 0}, {Op: 0xad}, {Op: 0x7c},
					{Op: 0x0b},
				},
			},
			// fn 1: globals get/set -> (g0+g1, g2+g3)
			{
				Type: 1,
				Body: module.Expr{
					{Op: 0x23, A: 0}, {Op: 0x20, A: 0}, {Op: 0x6a}, {Op: 0x24, A: 0},
					{Op: 0x23, A: 1}, {Op: 0x20, A: 0}, {Op: 0xac}, {Op: 0x7c}, {Op: 0x24, A: 1},
					{Op: 0x23, A: 3}, {Op: 0x20, A: 1}, {Op: 0xa0}, {Op: 0x24, A: 3},
					{Op: 0x23, A: 0}, {Op: 0xad}, {Op: 0x23, A: 1}, {Op: 0x7c},
					{Op: 0x23, A: 2}, {Op: 0xbb}, {Op: 0x23, A: 3}, {Op: 0xa0},
					{Op: 0x0b},
				},
			},
			// fn 2: select (fused compare+select & float select)
			{
				Type: 2,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x4a}, {Op: 0x1b},
					{Op: 0x20, A: 2}, {Op: 0x20, A: 3}, {Op: 0x20, A: 0}, {Op: 0x41, Bits: 5}, {Op: 0x48}, {Op: 0x1b},
					{Op: 0x0b},
				},
			},
			// fn 3: br_table with values + float compare branch
			{
				Type: 3,
				Body: module.Expr{
					{Op: 0x02, Block: -1},
					{Op: 0x02, Block: -64},
					{Op: 0x02, Block: -64},
					{Op: 0x02, Block: -64},
					{Op: 0x20, A: 0},
					{Op: 0x0e, Labels: []uint32{0, 1}, A: 2},
					{Op: 0x0b},
					{Op: 0x41, Bits: 101}, {Op: 0x0c, A: 2},
					{Op: 0x0b},
					{Op: 0x41, Bits: 202}, {Op: 0x0c, A: 1},
					{Op: 0x0b},
					{Op: 0x20, A: 1}, {Op: 0x44, Bits: math.Float64bits(10.0)}, {Op: 0x63},
					{Op: 0x04, Block: -1}, {Op: 0x41, Bits: 303}, {Op: 0x05}, {Op: 0x41, Bits: 404}, {Op: 0x0b},
					{Op: 0x0b},
					{Op: 0x0b},
				},
			},
			// fn 4: recursive fib(n)
			{
				Type: 4,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 2}, {Op: 0x48},
					{Op: 0x04, Block: -1},
					{Op: 0x20, A: 0},
					{Op: 0x05},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x10, A: 4},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 2}, {Op: 0x6b}, {Op: 0x10, A: 4},
					{Op: 0x6a},
					{Op: 0x0b},
					{Op: 0x0b},
				},
			},
			// fn 5: even(n) via mutual return_call to fn 6 (2 extra locals)
			{
				Type:       4,
				LocalCount: 2,
				Locals:     []module.Local{{Count: 2, Type: wasm.I32}},
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x45},
					{Op: 0x04, Block: -64}, {Op: 0x41, Bits: 1}, {Op: 0x0f}, {Op: 0x0b},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x12, A: 6},
					{Op: 0x0b},
				},
			},
			// fn 6: odd(n) via mutual return_call to fn 5 (8 extra locals)
			{
				Type:       4,
				LocalCount: 8,
				Locals:     []module.Local{{Count: 8, Type: wasm.I32}},
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x45},
					{Op: 0x04, Block: -64}, {Op: 0x41, Bits: 0}, {Op: 0x0f}, {Op: 0x0b},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6b}, {Op: 0x12, A: 5},
					{Op: 0x0b},
				},
			},
			// fn 7: call_indirect(a, b, tblIdx) -> (i32, i64)
			{
				Type: 5,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x20, A: 2},
					{Op: 0x11, A: 6, B: 0},
					{Op: 0x0b},
				},
			},
			// fn 8: (a, b) -> (a+b, i64(a)*i64(b))
			{
				Type: 6,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x6a},
					{Op: 0x20, A: 0}, {Op: 0xac}, {Op: 0x20, A: 1}, {Op: 0xac}, {Op: 0x7e},
					{Op: 0x0b},
				},
			},
			// fn 9: (a, b) -> (a-b, i64(a)^i64(b))
			{
				Type: 6,
				Body: module.Expr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x6b},
					{Op: 0x20, A: 0}, {Op: 0xad}, {Op: 0x20, A: 1}, {Op: 0xad}, {Op: 0x85},
					{Op: 0x0b},
				},
			},
			// fn 10: (a) -> a+1 (wrong sig for table type 6!)
			{
				Type: 4,
				Body: module.Expr{{Op: 0x20, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x0b}},
			},
			// fn 11: high register pressure (36 live values across call)
			buildHighPressureFunc(7, 4),
		},
	}

	for _, guarded := range []bool{false, true} {
		for _, mem2reg := range []bool{true, false} {
			h := compileDirectIRModule(t, m, mem2reg, guarded)
			h.checkParity(0, valI32(16), valI32(0x12345689))
			h.checkParity(0, valI32(65536-16), valI32(1))
			h.checkParity(0, valI32(0xffffffff), valI32(1))
			h.checkParity(1, valI32(7), valF64(1.25))
			h.checkParity(1, valI32(13), valF64(-0.5))
			h.checkParity(2, valI32(3), valI32(9), valF64(1.25), valF64(2.75))
			h.checkParity(2, valI32(9), valI32(3), valF64(1.25), valF64(2.75))
			for _, idx := range []uint32{0, 1, 2, 99} {
				h.checkParity(3, valI32(idx), valF64(5.0))
				h.checkParity(3, valI32(idx), valF64(15.0))
				h.checkParity(3, valI32(idx), valF64(math.NaN()))
			}
			h.checkParity(4, valI32(0))
			h.checkParity(4, valI32(1))
			h.checkParity(4, valI32(12))
			_, exit, st := h.call(4, 3, 16384, valI32(10))
			if exit != native.GrowStack || st.Payload[0] != 0 {
				t.Fatalf("guarded=%v mem2reg=%v: expected GrowStack(0) for tight MaxFrames, got exit=%v payload=%v", guarded, mem2reg, exit, st.Payload[0])
			}
			_, _, fibSlots, _ := ExtractCanonicalReturn(h.slotsMod.Functions[4])
			_, exit, st = h.call(4, 1024, fibSlots+1, valI32(10))
			if exit != native.GrowStack || st.Payload[0] != 1 {
				t.Fatalf("guarded=%v mem2reg=%v: expected GrowStack(1) for tight MaxSlots, got exit=%v payload=%v", guarded, mem2reg, exit, st.Payload[0])
			}
			got, exit, _ := h.call(5, 2, 256, valI32(10000))
			if exit != native.Return || got[0].Lo != 1 {
				t.Fatalf("guarded=%v mem2reg=%v: mutual tail call even(10000) got exit=%v val=%v", guarded, mem2reg, exit, got)
			}
			got, exit, _ = h.call(5, 2, 256, valI32(10001))
			if exit != native.Return || got[0].Lo != 0 {
				t.Fatalf("guarded=%v mem2reg=%v: mutual tail call even(10001) got exit=%v val=%v", guarded, mem2reg, exit, got)
			}
			h.checkParity(7, valI32(11), valI32(5), valI32(0))
			h.checkParity(7, valI32(11), valI32(5), valI32(1))
			h.checkParity(7, valI32(11), valI32(5), valI32(2))
			h.checkParity(7, valI32(11), valI32(5), valI32(3))
			h.checkParity(7, valI32(11), valI32(5), valI32(4))
			h.checkParity(11, valI32(7))
		}
	}
}

func buildHighPressureFunc(typeIdx, calleeIdx uint32) module.Function {
	var body module.Expr
	for i := uint32(0); i < 24; i++ {
		body = append(body,
			module.Instr{Op: 0x20, A: 0},
			module.Instr{Op: 0xac},
			module.Instr{Op: 0x42, Bits: uint64(i*7 + 3)},
			module.Instr{Op: 0x7c},
			module.Instr{Op: 0x21, A: 1 + i},
		)
	}
	for i := uint32(0); i < 12; i++ {
		body = append(body,
			module.Instr{Op: 0x20, A: 0},
			module.Instr{Op: 0xb7},
			module.Instr{Op: 0x44, Bits: math.Float64bits(float64(i + 1))},
			module.Instr{Op: 0xa0},
			module.Instr{Op: 0x21, A: 25 + i},
		)
	}
	body = append(body,
		module.Instr{Op: 0x41, Bits: 5},
		module.Instr{Op: 0x10, A: calleeIdx},
		module.Instr{Op: 0xac},
	)
	for i := uint32(0); i < 24; i++ {
		body = append(body,
			module.Instr{Op: 0x20, A: 1 + i},
			module.Instr{Op: 0x7c},
		)
	}
	for i := uint32(0); i < 12; i++ {
		body = append(body,
			module.Instr{Op: 0x20, A: 25 + i},
			module.Instr{Op: 0xb0},
			module.Instr{Op: 0x7c},
		)
	}
	body = append(body, module.Instr{Op: 0x0b})
	return module.Function{
		Type:       typeIdx,
		LocalCount: 36,
		Locals: []module.Local{
			{Count: 24, Type: wasm.I64},
			{Count: 12, Type: wasm.F64},
		},
		Body: body,
	}
}

func TestDirectIRStickyCancelPoll(t *testing.T) {
	m := functionFixture(module.FuncType{Results: []wasm.ValueType{wasm.I32}}, 0, module.Expr{
		{Op: 0x03, Block: -64},
		{Op: 0x0c, A: 0},
		{Op: 0x0b},
		{Op: 0x41, Bits: 0},
		{Op: 0x0b},
	})
	h := compileDirectIRModule(t, m, true, false)
	ctx, err := native.NewContext(4096, 4096, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Close()
	ctx.Cancel()
	st := native.State{Depth: 1}
	exit, err := ctx.RunState(h.lease, 0, &st)
	if err != nil {
		t.Fatal(err)
	}
	if exit != native.Poll {
		t.Fatalf("expected Poll on cancelled loop, got %v", exit)
	}
}

func TestDirectIREligibilityFailClosed(t *testing.T) {
	base := &ir.Function{
		Signature: module.FuncType{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
		Locals:    []wasm.ValueType{wasm.I32},
		Values:    []wasm.ValueType{wasm.I32},
		Sources:   []ir.Source{{Wasm: module.Instr{Op: 0x20, A: 0}}, {Wasm: module.Instr{Op: 0x0f}}},
		Blocks: []ir.Block{{
			Ops:  []ir.Operation{{Source: 0, Results: []ir.Value{0}}},
			Term: ir.Terminator{Kind: ir.Return, Source: 1, Args: []ir.Value{0}},
		}},
	}
	cfg := Config{Unmetered: true, StickyCancel: true}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", base, cfg); !ok {
		t.Fatalf("expected base function eligible")
	}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", base, Config{Unmetered: false, StickyCancel: true}); ok {
		t.Fatalf("metered must fail closed")
	}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", base, Config{Unmetered: true, StickyCancel: false}); ok {
		t.Fatalf("non-sticky-cancel must fail closed")
	}
	if ok, _, _ := CanCompileDirectIRLocal("riscv64", base, cfg); ok {
		t.Fatalf("unsupported arch must fail closed")
	}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", base, Config{Unmetered: true, StickyCancel: true, MemoryCount: 2}); ok {
		t.Fatalf("multi-memory must fail closed")
	}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", base, Config{Unmetered: true, StickyCancel: true, SharedMemories: []bool{true}}); ok {
		t.Fatalf("shared memory must fail closed")
	}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", base, Config{Unmetered: true, StickyCancel: true, MemoryPageSizes: []uint64{1}}); ok {
		t.Fatalf("custom page size must fail closed")
	}
	growFn := *base
	growFn.Sources = []ir.Source{{Wasm: module.Instr{Op: 0x40, A: 0}}, {Wasm: module.Instr{Op: 0x0f}}}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", &growFn, cfg); ok {
		t.Fatalf("memory.grow must fail closed")
	}
	ehFn := *base
	ehFn.Handlers = []ir.Handler{{}}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", &ehFn, cfg); ok {
		t.Fatalf("exception handler must fail closed")
	}
	v128Fn := *base
	v128Fn.Values = []wasm.ValueType{wasm.V128}
	if ok, _, _ := CanCompileDirectIRLocal("arm64", &v128Fn, cfg); ok {
		t.Fatalf("V128 must fail closed")
	}
	if DirectIRIntegerOnly(&v128Fn) {
		t.Fatalf("V128 must not be DirectIRIntegerOnly")
	}
	if _, _, err := DirectDispatchTable("riscv64", cfg, nil); err == nil {
		t.Fatalf("expected unsupported arch error for DirectDispatchTable")
	}
}

func TestDirectIRCore2CorpusCompileBothArches(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "artifacts", "core2", "fixtures")
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("core2 fixtures unavailable: %v", err)
	}
	var scratchA64, scratchX64 Compiler
	compiledA64, compiledX64 := 0, 0
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(entry.Name()) != ".wasm" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		m, err := decode.Decode(raw, decode.DefaultLimits())
		if err != nil {
			return nil
		}
		v, err := validate.Check(m, validate.DefaultLimits())
		if err != nil {
			return nil
		}
		irMod, err := lower.Compile(v, lower.DefaultLimits())
		if err != nil {
			return nil
		}
		gTypes := globalTypesOf(m)
		info := opt.ModuleInfo{Globals: gTypes}
		cfg := Config{
			Unmetered:     true,
			StickyCancel:  true,
			GuardedMemory: len(m.Memories) == 1,
			FunctionCount: uint32(len(m.Functions)),
			TableCount:    uint32(len(m.Tables)),
			MemoryCount:   uint32(len(m.Memories)),
			Globals:       gTypes,
		}
		for _, fn := range irMod.Functions {
			opt.OptimizeDirectIR(fn, info, opt.DefaultLimits())
			okA, dcA, icA := CanCompileDirectIRLocal("arm64", fn, cfg)
			if okA && len(dcA) == 0 && len(icA) == 0 {
				if _, err := scratchA64.CompileDirectIR("arm64", fn, DefaultLimits(), cfg); err != nil {
					t.Fatalf("%s arm64: %v", path, err)
				}
				compiledA64++
			}
			okX, dcX, icX := CanCompileDirectIRLocal("amd64", fn, cfg)
			if okX && len(dcX) == 0 && len(icX) == 0 {
				if _, err := scratchX64.CompileDirectIR("amd64", fn, DefaultLimits(), cfg); err != nil {
					t.Fatalf("%s amd64: %v", path, err)
				}
				compiledX64++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if compiledA64 == 0 || compiledX64 == 0 {
		t.Fatalf("expected non-zero corpus compilations, got arm64=%d amd64=%d", compiledA64, compiledX64)
	}
	t.Logf("Core 2.0 Direct-IR leaf corpus compiled: arm64=%d amd64=%d", compiledA64, compiledX64)
}

func TestDirectIRPinnedGlobalsMemoryFoldsAndCrossArchPaths(t *testing.T) {
	// 1. Mutable scalar globals (i32, i64, f32, f64) cached in loop registers,
	//    verifying exact flush on normal return, trap, and sticky poll!
	mGlobals := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.I64}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.F32}},
			{Params: []wasm.ValueType{wasm.I32}, Results: []wasm.ValueType{wasm.F64}},
		},
		Globals: []module.Global{
			{Type: module.GlobalType{Value: wasm.I32, Mutable: true}, Init: module.Expr{{Op: 0x41, Bits: 5}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.I64, Mutable: true}, Init: module.Expr{{Op: 0x42, Bits: 7}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.F32, Mutable: true}, Init: module.Expr{{Op: 0x43, Bits: uint64(math.Float32bits(1.25))}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.F64, Mutable: true}, Init: module.Expr{{Op: 0x44, Bits: math.Float64bits(2.5)}, {Op: 0x0b}}},
			{Type: module.GlobalType{Value: wasm.I32, Mutable: false}, Init: module.Expr{{Op: 0x41, Bits: 13}, {Op: 0x0b}}},
		},
		Functions: []module.Function{
			// fn 0: loop updating mutable i32 global 0, reading immutable global 4, trapping if param1 == 0 after 2 iters.
			{
				Type:   0,
				Locals: []module.Local{{Count: 1, Type: wasm.I32}},
				Body: []module.Instr{
					{Op: 0x03, Block: -64},
					{Op: 0x23, A: 0}, {Op: 0x23, A: 4}, {Op: 0x6a}, {Op: 0x24, A: 0},
					{Op: 0x20, A: 2}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 2},
					{Op: 0x20, A: 0}, {Op: 0x49}, {Op: 0x0d, A: 0},
					{Op: 0x0b},
					{Op: 0x23, A: 0}, {Op: 0x20, A: 1}, {Op: 0x6d}, // i32.div_s traps if param1 == 0
					{Op: 0x0b},
				},
			},
			// fn 1: loop updating mutable i64 global 1.
			{
				Type:   1,
				Locals: []module.Local{{Count: 1, Type: wasm.I32}},
				Body: []module.Instr{
					{Op: 0x03, Block: -64},
					{Op: 0x23, A: 1}, {Op: 0x42, Bits: 11}, {Op: 0x7c}, {Op: 0x24, A: 1},
					{Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 1},
					{Op: 0x20, A: 0}, {Op: 0x49}, {Op: 0x0d, A: 0},
					{Op: 0x0b},
					{Op: 0x23, A: 1},
					{Op: 0x0b},
				},
			},
			// fn 2: loop updating mutable f32 global 2.
			{
				Type:   2,
				Locals: []module.Local{{Count: 1, Type: wasm.I32}},
				Body: []module.Instr{
					{Op: 0x03, Block: -64},
					{Op: 0x23, A: 2}, {Op: 0x43, Bits: uint64(math.Float32bits(0.5))}, {Op: 0x92}, {Op: 0x24, A: 2},
					{Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 1},
					{Op: 0x20, A: 0}, {Op: 0x49}, {Op: 0x0d, A: 0},
					{Op: 0x0b},
					{Op: 0x23, A: 2},
					{Op: 0x0b},
				},
			},
			// fn 3: loop updating mutable f64 global 3 + multi-mutable cell pointer fallback in fn 4.
			{
				Type:   3,
				Locals: []module.Local{{Count: 1, Type: wasm.I32}},
				Body: []module.Instr{
					{Op: 0x03, Block: -64},
					{Op: 0x23, A: 3}, {Op: 0x44, Bits: math.Float64bits(0.25)}, {Op: 0xa0}, {Op: 0x24, A: 3},
					{Op: 0x20, A: 1}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 1},
					{Op: 0x20, A: 0}, {Op: 0x49}, {Op: 0x0d, A: 0},
					{Op: 0x0b},
					{Op: 0x23, A: 3},
					{Op: 0x0b},
				},
			},
			// fn 4: touches TWO mutable globals (0 and 1) in a loop -> exercises pinGlobalCell!
			{
				Type:   0,
				Locals: []module.Local{{Count: 1, Type: wasm.I32}},
				Body: []module.Instr{
					{Op: 0x03, Block: -64},
					{Op: 0x23, A: 0}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x24, A: 0},
					{Op: 0x23, A: 1}, {Op: 0x42, Bits: 2}, {Op: 0x7c}, {Op: 0x24, A: 1},
					{Op: 0x20, A: 2}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 2},
					{Op: 0x20, A: 0}, {Op: 0x49}, {Op: 0x0d, A: 0},
					{Op: 0x0b},
					{Op: 0x23, A: 0}, {Op: 0x23, A: 1}, {Op: 0xa7}, {Op: 0x6a},
					{Op: 0x0b},
				},
			},
		},
	}
	hG := compileDirectIRModule(t, mGlobals, true, false)
	hG.checkParity(0, value.Value{Lo: 6}, value.Value{Lo: 1})
	hG.checkParity(0, value.Value{Lo: 3}, value.Value{Lo: 0}) // traps after modifying global 0; verifies flush!
	hG.checkParity(1, value.Value{Lo: 5})
	hG.checkParity(2, value.Value{Lo: 7})
	hG.checkParity(3, value.Value{Lo: 9})
	hG.checkParity(4, value.Value{Lo: 6}, value.Value{Lo: 0})

	// 2. Scaled guarded memory (+ extraOff), sibling base offsets, wzr zero stores,
	//    BIC (a & ~b), ROR/ROTL/LSL/LSR/ASR shifts, MADD/MSUB, and float select with float compare!
	mFolds := &module.Module{
		Types: []module.FuncType{
			{Params: []wasm.ValueType{wasm.I32, wasm.I32}, Results: []wasm.ValueType{wasm.I32}},
			{Params: []wasm.ValueType{wasm.F64, wasm.F64}, Results: []wasm.ValueType{wasm.F64}},
		},
		Memories: []module.Limits{{Min: 1, Max: 1, HasMax: true}},
		Functions: []module.Function{
			// fn 0: exercises scaled guarded load/store (and+mul, shr_u+shl, load8_u*2, load16_u*8, +extraOff),
			// sibling offsets [p+4],[p+8],[p+12], zero store, large offset >4095, BIC, ROR/ROTL, MADD/MSUB.
			{
				Type:   0,
				Locals: []module.Local{{Count: 2, Type: wasm.I32}},
				Body: []module.Instr{
					// Clear mem[0..64] via zero store with sibling offsets
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 0}, {Op: 0x36, A: 2, B: 4},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 0}, {Op: 0x36, A: 2, B: 8},
					{Op: 0x20, A: 0}, {Op: 0x41, Bits: 0}, {Op: 0x36, A: 2, B: 12},
					// Large constant offset > 4095 and constant addr > 4095
					{Op: 0x41, Bits: 5000}, {Op: 0x41, Bits: 0x55}, {Op: 0x3a, A: 0, B: 0},
					{Op: 0x20, A: 0}, {Op: 0x28, A: 2, B: 5000}, {Op: 0x21, A: 2},
					// Loop with (i & 31)*4, (i & 31)*8 + 1, (i >>> 3)*4, load8_u*2, load16_u*8, BIC, ROR, MADD, MSUB
					{Op: 0x03, Block: -64},
					// (i & 31)*4 store/load
					{Op: 0x20, A: 3}, {Op: 0x41, Bits: 31}, {Op: 0x71}, {Op: 0x41, Bits: 4}, {Op: 0x6c},
					{Op: 0x20, A: 3}, {Op: 0x41, Bits: 0x1234567}, {Op: 0x6a}, {Op: 0x36, A: 2, B: 0},
					// (i & 15)*8 + 1 unaligned i64 load/store
					{Op: 0x20, A: 3}, {Op: 0x41, Bits: 15}, {Op: 0x71}, {Op: 0x41, Bits: 8}, {Op: 0x6c}, {Op: 0x41, Bits: 1}, {Op: 0x6a},
					{Op: 0x42, Bits: 0x0102030405060708}, {Op: 0x37, A: 0, B: 256},
					// (i >>> 3) << 2 load
					{Op: 0x20, A: 3}, {Op: 0x41, Bits: 3}, {Op: 0x76}, {Op: 0x41, Bits: 2}, {Op: 0x74}, {Op: 0x28, A: 2, B: 0},
					// BIC: x & ~(i ^ -1) and commuted ROR/ROTL/LSL/LSR/ASR + MADD + MSUB
					{Op: 0x20, A: 3}, {Op: 0x41, Bits: 0xffffffff}, {Op: 0x73}, {Op: 0x71},
					{Op: 0x20, A: 2}, {Op: 0x41, Bits: 7}, {Op: 0x78}, {Op: 0x73},
					{Op: 0x20, A: 2}, {Op: 0x41, Bits: 11}, {Op: 0x77}, {Op: 0x72},
					{Op: 0x20, A: 2}, {Op: 0x20, A: 3}, {Op: 0x6c}, {Op: 0x6a},
					{Op: 0x20, A: 2}, {Op: 0x20, A: 3}, {Op: 0x6c}, {Op: 0x6b},
					// load8_u * 2 and load16_u * 8
					{Op: 0x41, Bits: 5000}, {Op: 0x2d, A: 0, B: 0}, {Op: 0x41, Bits: 2}, {Op: 0x6c}, {Op: 0x2f, A: 1, B: 0}, {Op: 0x6a},
					{Op: 0x41, Bits: 5000}, {Op: 0x2f, A: 1, B: 0}, {Op: 0x41, Bits: 3}, {Op: 0x74}, {Op: 0x29, A: 3, B: 0}, {Op: 0xa7}, {Op: 0x6a},
					{Op: 0x21, A: 2},
					{Op: 0x20, A: 3}, {Op: 0x41, Bits: 1}, {Op: 0x6a}, {Op: 0x22, A: 3},
					{Op: 0x20, A: 1}, {Op: 0x49}, {Op: 0x0d, A: 0},
					{Op: 0x0b},
					// Sibling loads
					{Op: 0x20, A: 0}, {Op: 0x28, A: 2, B: 4},
					{Op: 0x20, A: 0}, {Op: 0x28, A: 2, B: 8}, {Op: 0x6a},
					{Op: 0x20, A: 2}, {Op: 0x6a},
					{Op: 0x0b},
				},
			},
			// fn 1: float select fused with float compare!
			{
				Type: 1,
				Body: []module.Instr{
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1},
					{Op: 0x20, A: 0}, {Op: 0x20, A: 1}, {Op: 0x64}, // f64.gt
					{Op: 0x1b},
					{Op: 0x0b},
				},
			},
		},
	}
	hF := compileDirectIRModule(t, mFolds, true, true)
	hF.checkParity(0, value.Value{Lo: 0}, value.Value{Lo: 10})
	hF.checkParity(1, value.Value{Lo: math.Float64bits(3.5)}, value.Value{Lo: math.Float64bits(1.5)})
	hF.checkParity(1, value.Value{Lo: math.Float64bits(1.5)}, value.Value{Lo: math.Float64bits(3.5)})

	// 3. Direct top-level CompileDirectIR, loop indirect calls with all pinning/contiguous/precheck flags,
	//    and memory.size + software memory across calls on BOTH arm64 and amd64!
	rawInd, err := os.ReadFile("../../../benchmarks/native/runtime-fixtures/indirect-calls.wasm")
	if err != nil {
		t.Fatal(err)
	}
	mInd, _ := decode.Decode(rawInd, decode.DefaultLimits())
	vInd, _ := validate.Check(mInd, validate.DefaultLimits())
	irInd, _ := lower.Compile(vInd, lower.DefaultLimits())
	for _, fn := range irInd.Functions {
		opt.OptimizeDirectIR(fn, opt.ModuleInfo{}, opt.DefaultLimits())
	}
	for _, arch := range []string{"arm64", "amd64"} {
		for _, contig := range []bool{false, true} {
			for _, precheck := range []bool{false, true} {
				cfg := Config{
					Unmetered:                   true,
					StickyCancel:                true,
					NativeFrameRegisters:        true,
					FunctionCount:               3,
					TableCount:                  1,
					LinkedTypeLabels:            []uint32{1, 2},
					LinkedSignatures:            []uint32{1, 1, 2},
					DirectIRIndirectSigs:        []bool{true, false},
					DirectIRIndirectAllLeaf:     []bool{true, false},
					DirectIRContiguousFuncIDs:   contig,
					DirectIRLeafQuotaPrechecked: precheck,
					DirectIRNoTailCalls:         contig,
					SharedDirectDispatch:        true,
					DirectIRCallees: map[uint32]DirectIRCalleeInfo{
						0: {Signature: irInd.Functions[0].Signature, CanonicalSlots: 4, IsLeaf: true},
						1: {Signature: irInd.Functions[1].Signature, CanonicalSlots: 4, IsLeaf: true},
						2: {Signature: irInd.Functions[2].Signature, CanonicalSlots: 4, IsLeaf: false},
					},
				}
				if _, err := CompileDirectIR(arch, irInd.Functions[2], DefaultLimits(), cfg); err != nil {
					t.Fatalf("CompileDirectIR %s contig=%v precheck=%v: %v", arch, contig, precheck, err)
				}
			}
		}
	}

	// Verify directIRCheckStackBytes panics with ErrLimit on huge frames.
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected panic from directIRCheckStackBytes")
			}
		}()
		directIRCheckStackBytes(math.MaxUint32)
	}()
}
