package nativeexec

import (
	"context"

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// All linked targets belong to the same image. Imports and foreign targets
// exit to the shared driver before running; their next artifact has its own
// environment policy. Keep the entire image conservative, including cold and
// unreachable code. Floating-point, saturating SIMD (which writes FPSR.QC on
// ARM64), relaxed SIMD, and unknown/new operations retain the full transition.
// integerFunction reports whether a single function body contains only integer
// types and strictly non-FP, non-saturating opcodes, plus whether it executes
// any indirect call (0x11/0x13/0x14/0x15) that could reach arbitrary targets.
func integerFunction(ctx context.Context, f *slots.Function) (intOnly, hasIndirect bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if f == nil {
		return false, false, nil
	}
	for _, types := range [][]wasm.ValueType{f.Slots, f.Signature.Params, f.Signature.Results} {
		for i, typ := range types {
			if i%256 == 0 {
				if err := ctx.Err(); err != nil {
					return false, false, err
				}
			}
			if typ == wasm.F32 || typ == wasm.F64 {
				return false, false, nil
			}
		}
	}
	for i, in := range f.Code {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return false, false, err
			}
		}
		switch op := in.Op; {
		case op == 0x11 || op == 0x13 || op == 0x14 || op == 0x15:
			hasIndirect = true
		case op <= 5, op == 8 || op == 10, op >= 0x0b && op <= 0x15,
			op >= 0x1a && op <= 0x1c, op >= 0x20 && op <= 0x29,
			op >= 0x2c && op <= 0x37, op >= 0x3a && op <= 0x42,
			op >= 0x45 && op <= 0x5a, op >= 0x67 && op <= 0x8a,
			op == 0xa7 || op == 0xac || op == 0xad, op >= 0xc0 && op <= 0xc4,
			op >= 0xd0 && op <= 0xd6,
			op >= 0xfb0000 && op <= 0xfb001e,
			op >= 0xfc0008 && op <= 0xfc0011,
			integerVectorOpcode(op),
			op >= 0xfe0000 && op <= 0xfe0003, op >= 0xfe0010 && op <= 0xfe004e,
			op >= slots.ControlBase && op <= slots.ControlBase+uint32(ir.IfNull):
		default:
			return false, false, nil
		}
	}
	return true, hasIndirect, nil
}

// integerFunctions computes whole-module and per-function conservative
// integer-only classification. In a linked module, a function is integer-only
// only if neither it nor any transitively reachable linked callee can touch
// FP/saturating-SIMD state; indirect calls are treated conservatively whenever
// any function in the module uses FP.
func integerFunctions(ctx context.Context, m *slots.Module, first uint32, linked bool) (bool, []bool, error) {
	return integerFunctionsWithIR(ctx, m, nil, first, linked)
}

func integerFunctionsWithIR(ctx context.Context, m *slots.Module, directIRs []DirectIRInput, first uint32, linked bool) (bool, []bool, error) {
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	if m == nil {
		return false, nil, nil
	}
	n := len(m.Functions)
	perFunc := make([]bool, n)
	hasIndirect := make([]bool, n)
	allInt := true
	for i, f := range m.Functions {
		ok, ind, err := integerFunction(ctx, f)
		if err != nil {
			return false, nil, err
		}
		if ok && directIRs != nil && i < len(directIRs) && directIRs[i].IR != nil {
			ok = codegen.DirectIRIntegerOnly(directIRs[i].IR)
		}
		if ok && i < len(m.OptFunctions) && m.OptFunctions[i] != nil {
			ok2, ind2, err := integerFunction(ctx, m.OptFunctions[i])
			if err != nil {
				return false, nil, err
			}
			ok = ok && ok2
			ind = ind || ind2
		}
		if ok && i < len(m.InlineFunctions) && m.InlineFunctions[i] != nil && m.InlineFunctions[i].Code != nil {
			ok3, ind3, err := integerFunction(ctx, m.InlineFunctions[i].Code)
			if err != nil {
				return false, nil, err
			}
			ok = ok && ok3
			ind = ind || ind3
		}
		perFunc[i] = ok
		hasIndirect[i] = ind
		if !ok {
			allInt = false
		}
	}
	if allInt || !linked {
		return allInt, perFunc, ctx.Err()
	}
	// Build reverse direct-call edges across canonical, opt, and SSA-inlined
	// variants and propagate non-integer taint backward.
	rev := make([][]int, n)
	var queue []int
	scanDirectCalls := func(caller int, fn *slots.Function) {
		if fn == nil {
			return
		}
		for _, in := range fn.Code {
			if in.Op == 0x10 || in.Op == 0x12 {
				target, _ := fn.SourceIndices(in.Source)
				if target >= first && int(target-first) < n {
					tIdx := int(target - first)
					rev[tIdx] = append(rev[tIdx], caller)
				}
			}
		}
	}
	for i, f := range m.Functions {
		if hasIndirect[i] {
			perFunc[i] = false
		}
		if !perFunc[i] {
			queue = append(queue, i)
			continue
		}
		scanDirectCalls(i, f)
		if i < len(m.OptFunctions) {
			scanDirectCalls(i, m.OptFunctions[i])
		}
		if i < len(m.InlineFunctions) && m.InlineFunctions[i] != nil {
			scanDirectCalls(i, m.InlineFunctions[i].Code)
		}
	}
	for len(queue) != 0 {
		cur := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, caller := range rev[cur] {
			if perFunc[caller] {
				perFunc[caller] = false
				queue = append(queue, caller)
			}
		}
	}
	return false, perFunc, ctx.Err()
}

func integerModule(ctx context.Context, m *slots.Module) (bool, error) {
	allInt, _, err := integerFunctions(ctx, m, 0, false)
	return allInt, err
}

// integerVectorOpcode reports whether op is a strictly non-FP, non-saturating
// integer SIMD opcode that neither reads FPCR/MXCSR nor modifies FPSR (including
// ARM64 FPSR.QC) or MXCSR.
func integerVectorOpcode(op uint32) bool {
	if op>>16 != 0xfd {
		return false
	}
	sub := op & 0xffff
	switch {
	case sub <= 18: // v128.load*, v128.store, v128.const, i8x16.shuffle/swizzle, i{8x16..64x2}.splat
		return true
	case sub >= 21 && sub <= 30: // i{8x16..64x2}.extract_lane/replace_lane
		return true
	case sub >= 35 && sub <= 64: // i{8x16,16x8,32x4} integer comparisons
		return true
	case sub >= 77 && sub <= 93: // v128 bitwise/bitselect/any_true, lane load/store, load32/64_zero
		return true
	case sub >= 214 && sub <= 219: // i64x2 integer comparisons
		return true
	case sub >= 96 && sub <= 223:
		size, kind := (sub-96)/32, (sub-96)%32
		switch kind {
		case 0, 1, 3, 4, 11, 12, 13, 14, 17: // abs, neg, all_true, bitmask, shl, shr_s, shr_u, add, sub
			return true
		case 2: // i8x16.popcnt (98); exclude i16x8.q15mulr_sat_s (130, SQRDMULH sets FPSR.QC)
			return size == 0
		case 7, 8, 9, 10: // extend_{low,high}_{s,u} for i16x8/i32x4/i64x2
			return size >= 1
		case 21: // mul for i16x8/i32x4/i64x2
			return size >= 1
		case 22, 23, 24, 25: // min/max for i8x16/i16x8/i32x4
			return size < 3
		case 26: // i32x4.dot_i16x8_s (186)
			return size == 2
		case 27: // i8x16/i16x8.avgr_u (123, 155)
			return size < 2
		case 28, 29, 30, 31: // extadd_pairwise (124..127), extmul (156..159, 188..191, 220..223)
			return true
		}
	}
	return false
}
