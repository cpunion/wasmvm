package codegen

import (
	"math"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

const (
	maxDirectIRBlocks = 4096
	maxDirectIRValues = 32768
	maxDirectIRLocals = 512
	maxDirectIRParams = 64
)

// DirectIRCalleeInfo summarizes one Direct-IR-closed module function for
// direct register-ABI calls without retaining its SSA graph.
type DirectIRCalleeInfo struct {
	Signature      module.FuncType
	CanonicalSlots uint32
	IsLeaf         bool
}

func isDirectIRScalar(t wasm.ValueType) bool {
	return t == wasm.I32 || t == wasm.I64 || t == wasm.F32 || t == wasm.F64
}

func directIRMaxIntArgs(arch string) int {
	if arch == "arm64" {
		return 8
	}
	return 4
}

func directIRMaxFPArgs(arch string) int {
	if arch == "arm64" {
		return 8
	}
	return 4
}

func directIRMaxIntResults(arch string) int {
	if arch == "arm64" {
		return 8
	}
	return 4
}

func directIRMaxFPResults(arch string) int {
	if arch == "arm64" {
		return 8
	}
	return 4
}

// DirectIRSignatureFitsCallABI reports whether sig's params and results fit in
// the Direct-IR native register calling convention for arch.
func DirectIRSignatureFitsCallABI(arch string, sig module.FuncType) bool {
	intP, fpP := 0, 0
	for _, t := range sig.Params {
		if !isDirectIRScalar(t) {
			return false
		}
		if t == wasm.F32 || t == wasm.F64 {
			fpP++
		} else {
			intP++
		}
	}
	if intP > directIRMaxIntArgs(arch) || fpP > directIRMaxFPArgs(arch) {
		return false
	}
	intR, fpR := 0, 0
	for _, t := range sig.Results {
		if !isDirectIRScalar(t) {
			return false
		}
		if t == wasm.F32 || t == wasm.F64 {
			fpR++
		} else {
			intR++
		}
	}
	return intR <= directIRMaxIntResults(arch) && fpR <= directIRMaxFPResults(arch)
}

// DirectIRFastLeafCompatible reports whether sig matches the ARM64 FastLeaf ABI
// (<= 8 integer params, <= 1 integer result, no floats).
func DirectIRFastLeafCompatible(arch string, sig module.FuncType) bool {
	if arch != "arm64" || len(sig.Params) > 8 || len(sig.Results) > 1 {
		return false
	}
	for _, t := range sig.Params {
		if t != wasm.I32 && t != wasm.I64 {
			return false
		}
	}
	for _, t := range sig.Results {
		if t != wasm.I32 && t != wasm.I64 {
			return false
		}
	}
	return true
}

func directIRGlobalOffset(index uint32, isSet bool, config Config) (uint32, wasm.ValueType, bool) {
	if uint64(index) >= uint64(len(config.Globals)) {
		return 0, 0, false
	}
	g := config.Globals[index]
	if !isDirectIRScalar(g.Value) || (isSet && !g.Mutable) {
		return 0, 0, false
	}
	off, ok := nativeabi.GlobalPointerOffset(config.FunctionCount, config.TableCount, index)
	return off, g.Value, ok
}

func directIROpAllowed(op uint32) bool {
	switch {
	case op == 0x01 || op == 0x1a || op == 0x1b || op == 0x1c: // nop, drop, select
		return true
	case op >= 0x20 && op <= 0x24: // local.get/set/tee, global.get/set
		return true
	case op >= 0x28 && op <= 0x3f: // scalar loads/stores, memory.size
		return true
	case op >= 0x41 && op <= 0xc4: // constants, int/float compares, ALU, conversions, reinterpret, sign-extend
		return true
	case op >= 0xfc0000 && op <= 0xfc0007: // trunc_sat
		return true
	}
	return false
}

// CanCompileDirectIRLocal checks whether f's own blocks, types, memory config,
// and operations are eligible for Direct Typed-IR -> Native compilation, and
// collects same-module direct call targets and indirect call type indices for
// module-level closure computation.
//
// Strictly fail-closed: any exception handler, continuation prompt, reference
// or V128 type, multi-memory, shared memory, custom page size, memory64,
// memory.grow, helper/GC/atomic/SIMD op, or unsupported terminator returns ok=false.
func CanCompileDirectIRLocal(arch string, f *ir.Function, config Config) (ok bool, directCallees []uint32, indirectTypes []uint32) {
	if (arch != "arm64" && arch != "amd64") || !config.Unmetered || !config.StickyCancel {
		return false, nil, nil
	}
	if f == nil || len(f.Blocks) == 0 || len(f.Blocks) > maxDirectIRBlocks ||
		len(f.Values) > maxDirectIRValues || len(f.Locals) > maxDirectIRLocals ||
		len(f.Signature.Params) > maxDirectIRParams || len(f.Signature.Results) > maxDirectIRParams {
		return false, nil, nil
	}
	if len(f.Handlers) != 0 || len(f.Prompts) != 0 {
		return false, nil, nil
	}
	if config.MemoryCount > 1 || (len(config.SharedMemories) != 0 && config.SharedMemories[0]) {
		return false, nil, nil
	}
	if len(config.MemoryPageSizes) != 0 && config.MemoryPageSizes[0] != 65536 {
		return false, nil, nil
	}
	for _, t := range f.Signature.Params {
		if !isDirectIRScalar(t) {
			return false, nil, nil
		}
	}
	for _, t := range f.Signature.Results {
		if !isDirectIRScalar(t) {
			return false, nil, nil
		}
	}
	for _, t := range f.Locals {
		if !isDirectIRScalar(t) {
			return false, nil, nil
		}
	}
	for _, t := range f.Values {
		if !isDirectIRScalar(t) {
			return false, nil, nil
		}
	}
	if !DirectIRSignatureFitsCallABI(arch, f.Signature) {
		return false, nil, nil
	}
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		if blk.Handler != 0 {
			return false, nil, nil
		}
		for _, op := range blk.Ops {
			if int(op.Source) >= len(f.Sources) {
				return false, nil, nil
			}
			w := f.Sources[op.Source].Wasm
			code := w.Op
			if code == 0x10 {
				if w.A < config.ScalarImports || w.A >= config.FunctionCount {
					return false, nil, nil
				}
				directCallees = append(directCallees, w.A)
				continue
			}
			if code == 0x11 {
				// Indirect call via table 0 only (private table checked by caller closure).
				if w.B != 0 || uint64(w.A) >= uint64(len(config.LinkedTypeLabels)) {
					return false, nil, nil
				}
				if len(op.Args) == 0 || f.Values[op.Args[len(op.Args)-1]] != wasm.I32 {
					return false, nil, nil
				}
				indirectTypes = append(indirectTypes, w.A)
				continue
			}
			if !directIROpAllowed(code) {
				return false, nil, nil
			}
			switch {
			case code == 0x20 || code == 0x21 || code == 0x22:
				if int(w.A) >= len(f.Locals) {
					return false, nil, nil
				}
			case code == 0x23 || code == 0x24:
				if _, _, valid := directIRGlobalOffset(w.A, code == 0x24, config); !valid {
					return false, nil, nil
				}
			case code >= 0x28 && code <= 0x3e:
				if w.Memory != 0 || len(op.Args) == 0 || f.Values[op.Args[0]] != wasm.I32 {
					return false, nil, nil
				}
				// Reject 64-bit memory offsets beyond 32-bit unsigned range.
				if w.MemoryOffsetHigh != 0 {
					return false, nil, nil
				}
			case code == 0x3f:
				if w.A != 0 || len(op.Results) != 1 || f.Values[op.Results[0]] != wasm.I32 {
					return false, nil, nil
				}
			}
		}
		term := blk.Term
		switch term.Kind {
		case ir.Jump, ir.If, ir.Table, ir.Return, ir.Trap:
		case ir.TailCall:
			if int(term.Source) >= len(f.Sources) {
				return false, nil, nil
			}
			w := f.Sources[term.Source].Wasm
			if w.Op != 0x12 || w.A < config.ScalarImports || w.A >= config.FunctionCount {
				return false, nil, nil
			}
			directCallees = append(directCallees, w.A)
		default:
			return false, nil, nil
		}
	}
	return true, directCallees, indirectTypes
}

// CanCompileDirectIR reports whether f is completely eligible for Direct-IR
// compilation under config (including resolved DirectIRCallees and
// DirectIRIndirectSigs).
func CanCompileDirectIR(arch string, f *ir.Function, config Config) bool {
	ok, directCallees, indirectTypes := CanCompileDirectIRLocal(arch, f, config)
	if !ok {
		return false
	}
	hasCalls := len(directCallees) != 0 || len(indirectTypes) != 0
	if hasCalls && !DirectIRSignatureFitsCallABI(arch, f.Signature) {
		return false
	}
	for _, callee := range directCallees {
		info, exists := config.DirectIRCallees[callee]
		if !exists || !DirectIRSignatureFitsCallABI(arch, info.Signature) {
			return false
		}
	}
	if len(indirectTypes) != 0 {
		if !config.SharedDirectDispatch || len(config.LinkedSignatures) == 0 || len(config.LinkedTypeLabels) == 0 {
			return false
		}
		for _, typeIdx := range indirectTypes {
			if int(typeIdx) >= len(config.DirectIRIndirectSigs) || !config.DirectIRIndirectSigs[typeIdx] {
				return false
			}
		}
	}
	return true
}

// DirectIRIntegerOnly conservatively proves that f uses only integer types and
// strictly non-FP operations (safe for native.PublishIntegerCode*).
func DirectIRIntegerOnly(f *ir.Function) bool {
	if f == nil {
		return false
	}
	for _, ts := range [][]wasm.ValueType{f.Signature.Params, f.Signature.Results, f.Locals, f.Values} {
		for _, t := range ts {
			if t != wasm.I32 && t != wasm.I64 {
				return false
			}
		}
	}
	for bi := range f.Blocks {
		for _, op := range f.Blocks[bi].Ops {
			code := f.Sources[op.Source].Wasm.Op
			switch {
			case code == 0x01 || code == 0x10 || code == 0x11 || code == 0x1a || code == 0x1b || code == 0x1c:
			case code >= 0x20 && code <= 0x24:
			case code == 0x28 || code == 0x29 || (code >= 0x2c && code <= 0x37) || (code >= 0x3a && code <= 0x3f):
			case code == 0x41 || code == 0x42:
			case code >= 0x45 && code <= 0x5a:
			case code >= 0x67 && code <= 0x8a:
			case code == 0xa7 || code == 0xac || code == 0xad || (code >= 0xc0 && code <= 0xc4):
			default:
				return false
			}
		}
	}
	return true
}

// ExtractCanonicalReturn extracts the canonical Return PC, result slots, and
// total slot count from a canonical slots.Function so Direct-IR's OrdinaryEntry
// writes results into the exact slots expected by execute.returnFrame.
func ExtractCanonicalReturn(f *slots.Function) (retPC uint32, retSlots []slots.Slot, canonSlots uint32, hasReturn bool) {
	if f == nil {
		return 0, nil, 0, false
	}
	canonSlots = uint32(len(f.Slots))
	for pc, in := range f.Code {
		if in.Op == slots.ControlBase+uint32(ir.Return) {
			if uint64(in.Extra)+uint64(in.Count) <= uint64(len(f.Args)) {
				retSlots = f.Args[in.Extra : in.Extra+in.Count]
				return uint32(pc), retSlots, canonSlots, true
			}
		}
	}
	return 0, nil, canonSlots, false
}

// DirectDispatchRowBytes returns the byte stride of one Direct-IR indirect
// dispatch table row on arch (16 bytes on both arm64 and amd64:
// [u32 sig][u32 slotBytes][branch to DirectCallEntry]).
func DirectDispatchRowBytes(arch string) uint64 {
	return 16
}

// DirectDispatchTable emits 16-byte indirect dispatch rows
// [u32 sig, u32 slotBytes, jump DirectCallEntry] for Direct-IR-closed defined
// functions on arm64 and amd64.
func DirectDispatchTable(arch string, config Config, targets map[uint32]DirectIRCalleeInfo) ([]byte, []CallRelocation, error) {
	if arch != "arm64" && arch != "amd64" {
		return nil, nil, wasm.ErrUnsupported
	}
	count := uint32(len(config.LinkedSignatures))
	rowBytes := DirectDispatchRowBytes(arch)
	if count == 0 || count > config.FunctionCount || uint64(count)*rowBytes > math.MaxUint32 {
		return nil, nil, wasm.ErrInvalid
	}
	first := config.FunctionCount - count
	a := &assembler{arch: arch}
	var relocs []CallRelocation
	for i, sig := range config.LinkedSignatures {
		fnIdx := first + uint32(i)
		info, ok := targets[fnIdx]
		if ok && uint64(info.CanonicalSlots)*16 > math.MaxUint32 {
			return nil, nil, wasm.ErrLimit
		}
		if arch == "arm64" {
			if ok {
				a.word(sig)
				a.word(info.CanonicalSlots * 16)
				pos := uint32(len(a.code))
				a.word(0x14000000) // b target.DirectCallEntry
				a.word(0xd503201f) // nop
				relocs = append(relocs, CallRelocation{Offset: pos, Function: fnIdx})
			} else {
				a.word(^uint32(0))
				a.word(0)
				a.word(0xd4200000) // brk #0
				a.word(0xd503201f) // nop
			}
		} else {
			// amd64 16-byte row: [u32 sig][u32 slotBytes][5B jmp rel32][3B nop]
			if ok {
				a.word(sig)
				a.word(info.CanonicalSlots * 16)
				pos := uint32(len(a.code))
				a.bytes(0xe9, 0, 0, 0, 0) // jmp rel32
				a.bytes(0x90, 0x90, 0x90)
				relocs = append(relocs, CallRelocation{Offset: pos, Function: fnIdx})
			} else {
				a.word(^uint32(0))
				a.word(0)
				a.bytes(0x0f, 0x0b, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90) // ud2 + nops
			}
		}
	}
	return a.code, relocs, nil
}
