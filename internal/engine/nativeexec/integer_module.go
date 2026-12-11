package nativeexec

import (
	"context"
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// All linked targets belong to the same image. Imports and foreign targets
// exit to the shared driver before running; their next artifact has its own
// environment policy. Keep the entire image conservative, including cold and
// unreachable code. Floating-point, saturating SIMD (which writes FPSR.QC on
// ARM64), relaxed SIMD, and unknown/new operations retain the full transition.
func integerModule(ctx context.Context, m *slots.Module) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if m == nil {
		return false, nil
	}
	for _, f := range m.Functions {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if f == nil {
			return false, nil
		}
		for _, types := range [][]wasm.ValueType{f.Slots, f.Signature.Params, f.Signature.Results} {
			for i, typ := range types {
				if i%256 == 0 {
					if err := ctx.Err(); err != nil {
						return false, err
					}
				}
				if typ == wasm.F32 || typ == wasm.F64 {
					return false, nil
				}
			}
		}
		for i, in := range f.Code {
			if i%256 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			switch op := in.Op; {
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
				return false, nil
			}
		}
	}
	return true, ctx.Err()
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
