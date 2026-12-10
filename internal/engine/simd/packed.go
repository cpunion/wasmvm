package simd

import "math"

// Clear each lane's high bit before adding, so carries cannot cross lanes.
// Restore its contribution modulo the lane width with XOR. For subtraction,
// set the minuend's high bits first to prevent cross-lane borrows, then adjust.
func packedAdd(a, b Value, high uint64) Value {
	return Value{
		Lo: ((a.Lo &^ high) + (b.Lo &^ high)) ^ ((a.Lo ^ b.Lo) & high),
		Hi: ((a.Hi &^ high) + (b.Hi &^ high)) ^ ((a.Hi ^ b.Hi) & high),
	}
}

func packedSub(a, b Value, high uint64) Value {
	return Value{
		Lo: ((a.Lo | high) - (b.Lo &^ high)) ^ ((^a.Lo ^ b.Lo) & high),
		Hi: ((a.Hi | high) - (b.Hi &^ high)) ^ ((^a.Hi ^ b.Hi) & high),
	}
}

// Compute floor((x + y + 1) / 2) = (x | y) - ((x ^ y) >> 1) across all unsigned
// lanes simultaneously. Since (x | y) >= (x ^ y) >= ((x ^ y) >> 1) per lane,
// subtraction never borrows across lane boundaries.
func packedAvgU(a, b Value, lsb uint64) Value {
	return Value{
		Lo: (a.Lo | b.Lo) - (((a.Lo ^ b.Lo) &^ lsb) >> 1),
		Hi: (a.Hi | b.Hi) - (((a.Hi ^ b.Hi) &^ lsb) >> 1),
	}
}

func packedShl(a Value, width, shift uint) Value {
	if shift == 0 {
		return a
	}
	switch width {
	case 8:
		mask := uint64(byte(0xff<<shift)) * 0x0101010101010101
		return Value{Lo: (a.Lo << shift) & mask, Hi: (a.Hi << shift) & mask}
	case 16:
		mask := uint64(uint16(0xffff<<shift)) * 0x0001000100010001
		return Value{Lo: (a.Lo << shift) & mask, Hi: (a.Hi << shift) & mask}
	case 32:
		lo0 := uint64(uint32(a.Lo) << shift)
		lo1 := uint64(uint32(a.Lo>>32) << shift)
		hi0 := uint64(uint32(a.Hi) << shift)
		hi1 := uint64(uint32(a.Hi>>32) << shift)
		return Value{Lo: lo0 | lo1<<32, Hi: hi0 | hi1<<32}
	default:
		return Value{Lo: a.Lo << shift, Hi: a.Hi << shift}
	}
}

func packedShrU(a Value, width, shift uint) Value {
	if shift == 0 {
		return a
	}
	switch width {
	case 8:
		mask := uint64(byte(0xff>>shift)) * 0x0101010101010101
		return Value{Lo: (a.Lo >> shift) & mask, Hi: (a.Hi >> shift) & mask}
	case 16:
		mask := uint64(uint16(0xffff>>shift)) * 0x0001000100010001
		return Value{Lo: (a.Lo >> shift) & mask, Hi: (a.Hi >> shift) & mask}
	case 32:
		lo0 := uint64(uint32(a.Lo) >> shift)
		lo1 := uint64(uint32(a.Lo>>32) >> shift)
		hi0 := uint64(uint32(a.Hi) >> shift)
		hi1 := uint64(uint32(a.Hi>>32) >> shift)
		return Value{Lo: lo0 | lo1<<32, Hi: hi0 | hi1<<32}
	default:
		return Value{Lo: a.Lo >> shift, Hi: a.Hi >> shift}
	}
}

func packedShrS(a Value, width, shift uint) Value {
	if shift == 0 {
		return a
	}
	switch width {
	case 64:
		return Value{Lo: uint64(int64(a.Lo) >> shift), Hi: uint64(int64(a.Hi) >> shift)}
	case 32:
		lo0 := uint64(uint32(int32(a.Lo) >> shift))
		lo1 := uint64(uint32(int32(a.Lo>>32) >> shift))
		hi0 := uint64(uint32(int32(a.Hi) >> shift))
		hi1 := uint64(uint32(int32(a.Hi>>32) >> shift))
		return Value{Lo: lo0 | lo1<<32, Hi: hi0 | hi1<<32}
	case 16:
		mask := uint64(uint16(0xffff>>shift)) * 0x0001000100010001
		fill := uint64(uint16(0xffff << (16 - shift)))
		loSign := (a.Lo >> 15) & 0x0001000100010001
		hiSign := (a.Hi >> 15) & 0x0001000100010001
		return Value{
			Lo: ((a.Lo >> shift) & mask) | (loSign * fill),
			Hi: ((a.Hi >> shift) & mask) | (hiSign * fill),
		}
	default:
		mask := uint64(byte(0xff>>shift)) * 0x0101010101010101
		fill := uint64(byte(0xff << (8 - shift)))
		loSign := (a.Lo >> 7) & 0x0101010101010101
		hiSign := (a.Hi >> 7) & 0x0101010101010101
		return Value{
			Lo: ((a.Lo >> shift) & mask) | (loSign * fill),
			Hi: ((a.Hi >> shift) & mask) | (hiSign * fill),
		}
	}
}

// Count independently in bit pairs, nibbles, then bytes. Each intermediate
// count fits its group, so shifts and additions cannot mix adjacent bytes.
func popcountBytes(x uint64) uint64 {
	x -= (x >> 1) & 0x5555555555555555
	x = (x & 0x3333333333333333) + ((x >> 2) & 0x3333333333333333)
	return (x + (x >> 4)) & 0x0f0f0f0f0f0f0f0f
}

func f32Canon(x float32) uint32 {
	b := math.Float32bits(x)
	if b&0x7fffffff > 0x7f800000 {
		return 0x7fc00000
	}
	return b
}

func f64Canon(x float64) uint64 {
	b := math.Float64bits(x)
	if b&0x7fffffffffffffff > 0x7ff0000000000000 {
		return 0x7ff8000000000000
	}
	return b
}

func f32Min(ab, bb uint32) uint32 {
	a, b := math.Float32frombits(ab), math.Float32frombits(bb)
	if a != a || b != b {
		return 0x7fc00000
	}
	if a < b {
		return ab
	}
	if b < a {
		return bb
	}
	return ab | bb
}

func f32Max(ab, bb uint32) uint32 {
	a, b := math.Float32frombits(ab), math.Float32frombits(bb)
	if a != a || b != b {
		return 0x7fc00000
	}
	if a > b {
		return ab
	}
	if b > a {
		return bb
	}
	return ab & bb
}

func f64Min(ab, bb uint64) uint64 {
	a, b := math.Float64frombits(ab), math.Float64frombits(bb)
	if a != a || b != b {
		return 0x7ff8000000000000
	}
	if a < b {
		return ab
	}
	if b < a {
		return bb
	}
	return ab | bb
}

func f64Max(ab, bb uint64) uint64 {
	a, b := math.Float64frombits(ab), math.Float64frombits(bb)
	if a != a || b != b {
		return 0x7ff8000000000000
	}
	if a > b {
		return ab
	}
	if b > a {
		return bb
	}
	return ab & bb
}

func truncSatF32S(bits uint32) uint32 {
	f := math.Float32frombits(bits)
	if f >= 2147483648.0 {
		return 0x7fffffff
	}
	if f <= -2147483648.0 {
		return 0x80000000
	}
	if f != f {
		return 0
	}
	return uint32(int32(f))
}

func truncSatF32U(bits uint32) uint32 {
	f := math.Float32frombits(bits)
	if f >= 4294967296.0 {
		return 0xffffffff
	}
	if !(f > 0) {
		return 0
	}
	return uint32(f)
}

func truncSatF64S(bits uint64) uint32 {
	f := math.Float64frombits(bits)
	if f >= 2147483648.0 {
		return 0x7fffffff
	}
	if f <= -2147483648.0 {
		return 0x80000000
	}
	if f != f {
		return 0
	}
	return uint32(int32(f))
}

func truncSatF64U(bits uint64) uint32 {
	f := math.Float64frombits(bits)
	if f >= 4294967296.0 {
		return 0xffffffff
	}
	if !(f > 0) {
		return 0
	}
	return uint32(f)
}

// Unpack 4 bytes from the low 32 bits of x into 4 zero-extended 16-bit lanes.
func extendU8ToU16Word(x uint32) uint64 {
	u := uint64(x)
	u = (u | u<<16) & 0x0000ffff0000ffff
	return (u | u<<8) & 0x00ff00ff00ff00ff
}

// Unpack 4 signed bytes from the low 32 bits of x into 4 sign-extended 16-bit lanes.
func extendI8ToI16Word(x uint32) uint64 {
	u := extendU8ToU16Word(x)
	return u | (((u & 0x0080008000800080) >> 7) * 0xff00)
}

// Per-lane equality mask (all-ones per equal lane, 0 otherwise) without cross-lane carries.
func packedEqMask8(a, b uint64) uint64 {
	d := a ^ b
	nz := (((d & 0x7f7f7f7f7f7f7f7f) + 0x7f7f7f7f7f7f7f7f) | d) & 0x8080808080808080
	return ^((nz >> 7) * 0xff)
}

func packedEqMask16(a, b uint64) uint64 {
	d := a ^ b
	nz := (((d & 0x7fff7fff7fff7fff) + 0x7fff7fff7fff7fff) | d) & 0x8000800080008000
	return ^((nz >> 15) * 0xffff)
}

// Per-lane unsigned less-than high bit: bit (W-1) of each lane is 1 iff lane(a) < lane(b).
func packedLtBit(a, b, high uint64) uint64 {
	lowGe := (a | high) - (b &^ high)
	return ((^a & b) | (^(a ^ b) & ^lowGe)) & high
}

func packedLtMask8(a, b uint64) uint64 {
	return (packedLtBit(a, b, 0x8080808080808080) >> 7) * 0xff
}

func packedLtMask16(a, b uint64) uint64 {
	return (packedLtBit(a, b, 0x8000800080008000) >> 15) * 0xffff
}

// Sum adjacent signed byte pairs into 16-bit lanes without cross-lane borrows.
func extAddPairwiseI8SWord(x uint64) uint64 {
	b := x ^ 0x8080808080808080
	sum := (b & 0x00ff00ff00ff00ff) + ((b >> 8) & 0x00ff00ff00ff00ff)
	return ((sum | 0x8000800080008000) - 0x0100010001000100) ^ 0x8000800080008000
}

func extAddPairwiseI8UWord(x uint64) uint64 {
	return (x & 0x00ff00ff00ff00ff) + ((x >> 8) & 0x00ff00ff00ff00ff)
}
