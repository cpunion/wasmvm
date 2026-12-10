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
		var lo, hi uint64
		for i := uint(0); i < 64; i += 16 {
			lo |= uint64(uint16(int16(a.Lo>>i)>>shift)) << i
			hi |= uint64(uint16(int16(a.Hi>>i)>>shift)) << i
		}
		return Value{Lo: lo, Hi: hi}
	default:
		var lo, hi uint64
		for i := uint(0); i < 64; i += 8 {
			lo |= uint64(uint8(int8(a.Lo>>i)>>shift)) << i
			hi |= uint64(uint8(int8(a.Hi>>i)>>shift)) << i
		}
		return Value{Lo: lo, Hi: hi}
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
