// Package simd implements the pure fixed and relaxed SIMD operations. Memory
// instructions are handled by the memory subsystem at their checked boundary.
package simd

import (
	"encoding/binary"
	"math"

	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/numeric"
	"github.com/cpunion/wasmvm/internal/engine/value"
)

type Value = value.Value

func lane(v Value, width, index uint) uint64 {
	shift := index * width
	x := v.Lo
	if shift >= 64 {
		x = v.Hi
		shift -= 64
	}
	return (x >> shift) & (^uint64(0) >> (64 - width))
}
func signed(x uint64, width uint) int64 { return int64(x<<(64-width)) >> (64 - width) }
func put(v Value, width, index uint, x uint64) Value {
	shift := index * width
	mask := ^uint64(0) >> (64 - width)
	x &= mask
	if shift >= 64 {
		shift -= 64
		v.Hi = v.Hi&^(mask<<shift) | x<<shift
	} else {
		v.Lo = v.Lo&^(mask<<shift) | x<<shift
	}
	return v
}
func saturate(x int64, width uint, unsigned bool) uint64 {
	lower, upper := -(int64(1) << (width - 1)), (int64(1)<<(width-1))-1
	if unsigned {
		lower, upper = 0, (int64(1)<<width)-1
	}
	if x < lower {
		x = lower
	}
	if x > upper {
		x = upper
	}
	return uint64(x)
}

func clampI8(x int32) uint64 {
	if x < -128 {
		return 0x80
	}
	if x > 127 {
		return 0x7f
	}
	return uint64(uint8(x))
}
func clampU8(x int32) uint64 {
	if x < 0 {
		return 0
	}
	if x > 255 {
		return 255
	}
	return uint64(x)
}
func clampI16(x int32) uint64 {
	if x < -32768 {
		return 0x8000
	}
	if x > 32767 {
		return 0x7fff
	}
	return uint64(uint16(x))
}
func clampU16(x int32) uint64 {
	if x < 0 {
		return 0
	}
	if x > 65535 {
		return 65535
	}
	return uint64(x)
}

// Eval executes a validated nonmemory SIMD instruction. Operands use Wasm
// stack order, including scalar lane/shift inputs in Lo. Unknown and memory
// opcodes panic as caller bugs; no pure SIMD instruction traps.
// The instruction is borrowed from immutable compiled code for this call.
func Eval(in *module.Instr, a, b, c Value) (r Value) {
	op := in.Op & 0xffff
	if in.Op>>16 != 0xfd || !pureOpcode(op) {
		panic("simd: nonnumeric or unknown opcode")
	}
	switch {
	case op == 12:
		return Value{Lo: binary.LittleEndian.Uint64(in.Vector[:8]), Hi: binary.LittleEndian.Uint64(in.Vector[8:])}
	case op == 13:
		src := [4]uint64{a.Lo, a.Hi, b.Lo, b.Hi}
		var lo, hi uint64
		for i := uint(0); i < 8; i++ {
			n0 := in.Vector[i]
			lo |= ((src[n0>>3] >> ((n0 & 7) * 8)) & 0xff) << (i * 8)
			n1 := in.Vector[i+8]
			hi |= ((src[n1>>3] >> ((n1 & 7) * 8)) & 0xff) << (i * 8)
		}
		return Value{Lo: lo, Hi: hi}
	case op >= 21 && op <= 34:
		var width uint
		replace, signedExtract := false, false
		switch op {
		case 21, 22, 23:
			width = 8
			replace = op == 23
			signedExtract = op == 21
		case 24, 25, 26:
			width = 16
			replace = op == 26
			signedExtract = op == 24
		case 27, 28:
			width = 32
			replace = op == 28
		case 29, 30:
			width = 64
			replace = op == 30
		case 31, 32:
			width = 32
			replace = op == 32
		case 33, 34:
			width = 64
			replace = op == 34
		}
		if replace {
			return put(a, width, uint(in.Lane), b.Lo)
		}
		x := lane(a, width, uint(in.Lane))
		if signedExtract {
			x = uint64(uint32(signed(x, width)))
		}
		return Value{Lo: x}
	}
	return EvalPure(in.Op, a, b, c)
}

// EvalPure executes a validated pure SIMD instruction that carries no static
// immediate (neither v128.const, shuffle, lane index, nor memory operand).
func EvalPure(fullOp uint32, a, b, c Value) (r Value) {
	op := fullOp & 0xffff
	if fullOp>>16 != 0xfd || !pureOpcode(op) {
		panic("simd: nonnumeric or unknown opcode")
	}
	switch op {
	case 14: // i8x16.swizzle
		src := [2]uint64{a.Lo, a.Hi}
		var lo, hi uint64
		for i := uint(0); i < 8; i++ {
			s := i * 8
			if n := (b.Lo >> s) & 0xff; n < 16 {
				lo |= ((src[n>>3] >> ((n & 7) * 8)) & 0xff) << s
			}
			if n := (b.Hi >> s) & 0xff; n < 16 {
				hi |= ((src[n>>3] >> ((n & 7) * 8)) & 0xff) << s
			}
		}
		return Value{Lo: lo, Hi: hi}
	case 15:
		x := uint64(byte(a.Lo)) * 0x0101010101010101
		return Value{Lo: x, Hi: x}
	case 16:
		x := uint64(uint16(a.Lo)) * 0x0001000100010001
		return Value{Lo: x, Hi: x}
	case 17, 19:
		x := uint64(uint32(a.Lo))
		x |= x << 32
		return Value{Lo: x, Hi: x}
	case 18, 20:
		return Value{Lo: a.Lo, Hi: a.Lo}
	case 77:
		return Value{Lo: ^a.Lo, Hi: ^a.Hi}
	case 78:
		return Value{Lo: a.Lo & b.Lo, Hi: a.Hi & b.Hi}
	case 79:
		return Value{Lo: a.Lo &^ b.Lo, Hi: a.Hi &^ b.Hi}
	case 80:
		return Value{Lo: a.Lo | b.Lo, Hi: a.Hi | b.Hi}
	case 81:
		return Value{Lo: a.Lo ^ b.Lo, Hi: a.Hi ^ b.Hi}
	case 82:
		return Value{Lo: a.Lo&c.Lo | b.Lo&^c.Lo, Hi: a.Hi&c.Hi | b.Hi&^c.Hi}
	case 83:
		if a.Lo|a.Hi != 0 {
			return Value{Lo: 1}
		}
		return r
	case 98: // i8x16.popcnt
		return Value{Lo: popcountBytes(a.Lo), Hi: popcountBytes(a.Hi)}
	case 97: // i8x16.neg
		return packedSub(Value{}, a, 0x8080808080808080)
	case 110: // i8x16.add
		return packedAdd(a, b, 0x8080808080808080)
	case 113: // i8x16.sub
		return packedSub(a, b, 0x8080808080808080)
	case 123: // i8x16.avgr_u
		return packedAvgU(a, b, 0x0101010101010101)
	case 129: // i16x8.neg
		return packedSub(Value{}, a, 0x8000800080008000)
	case 142: // i16x8.add
		return packedAdd(a, b, 0x8000800080008000)
	case 145: // i16x8.sub
		return packedSub(a, b, 0x8000800080008000)
	case 155: // i16x8.avgr_u
		return packedAvgU(a, b, 0x0001000100010001)
	case 161: // i32x4.neg
		return packedSub(Value{}, a, 0x8000000080000000)
	case 174: // i32x4.add
		return packedAdd(a, b, 0x8000000080000000)
	case 177: // i32x4.sub
		return packedSub(a, b, 0x8000000080000000)
	case 181: // i32x4.mul
		r0 := uint64(uint32(a.Lo) * uint32(b.Lo))
		r1 := uint64(uint32(a.Lo>>32) * uint32(b.Lo>>32))
		r2 := uint64(uint32(a.Hi) * uint32(b.Hi))
		r3 := uint64(uint32(a.Hi>>32) * uint32(b.Hi>>32))
		return Value{Lo: r0 | r1<<32, Hi: r2 | r3<<32}
	case 186: // i32x4.dot_i16x8_s
		d0 := uint64(uint32(int32(int16(a.Lo))*int32(int16(b.Lo)) + int32(int16(a.Lo>>16))*int32(int16(b.Lo>>16))))
		d1 := uint64(uint32(int32(int16(a.Lo>>32))*int32(int16(b.Lo>>32)) + int32(int16(a.Lo>>48))*int32(int16(b.Lo>>48))))
		d2 := uint64(uint32(int32(int16(a.Hi))*int32(int16(b.Hi)) + int32(int16(a.Hi>>16))*int32(int16(b.Hi>>16))))
		d3 := uint64(uint32(int32(int16(a.Hi>>32))*int32(int16(b.Hi>>32)) + int32(int16(a.Hi>>48))*int32(int16(b.Hi>>48))))
		return Value{Lo: d0 | d1<<32, Hi: d2 | d3<<32}
	case 193: // i64x2.neg
		return Value{Lo: -a.Lo, Hi: -a.Hi}
	case 206: // i64x2.add
		return Value{Lo: a.Lo + b.Lo, Hi: a.Hi + b.Hi}
	case 209: // i64x2.sub
		return Value{Lo: a.Lo - b.Lo, Hi: a.Hi - b.Hi}
	case 213: // i64x2.mul
		return Value{Lo: a.Lo * b.Lo, Hi: a.Hi * b.Hi}
	case 224: // f32x4.abs
		return Value{Lo: a.Lo & 0x7fffffff7fffffff, Hi: a.Hi & 0x7fffffff7fffffff}
	case 225: // f32x4.neg
		return Value{Lo: a.Lo ^ 0x8000000080000000, Hi: a.Hi ^ 0x8000000080000000}
	case 228: // f32x4.add
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) + math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) + math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) + math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) + math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 229: // f32x4.sub
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) - math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) - math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) - math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) - math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 230: // f32x4.mul
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) * math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) * math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) * math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) * math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 231: // f32x4.div
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) / math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) / math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) / math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) / math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 236: // f64x2.abs
		return Value{Lo: a.Lo & 0x7fffffffffffffff, Hi: a.Hi & 0x7fffffffffffffff}
	case 237: // f64x2.neg
		return Value{Lo: a.Lo ^ 0x8000000000000000, Hi: a.Hi ^ 0x8000000000000000}
	case 240: // f64x2.add
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) + math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) + math.Float64frombits(b.Hi)),
		}
	case 241: // f64x2.sub
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) - math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) - math.Float64frombits(b.Hi)),
		}
	case 242: // f64x2.mul
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) * math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) * math.Float64frombits(b.Hi)),
		}
	case 243: // f64x2.div
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) / math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) / math.Float64frombits(b.Hi)),
		}
	}
	if op >= 0x100 {
		return relaxed(op, a, b, c)
	}
	switch {
	case op >= 65 && op <= 76:
		return floatCompare(op, a, b)
	case op >= 35 && op <= 64 || op >= 214 && op <= 219:
		return intCompare(op, a, b)
	case op == 94 || op == 95 || op >= 248 && op <= 255:
		return convert(op, a)
	case op >= 103 && op <= 106 || op == 116 || op == 117 || op == 122 || op == 148 || op >= 224 && op <= 247:
		return floating(op, a, b)
	case op >= 124 && op <= 127:
		return extAddPairwise(op, a)
	case op >= 96 && op <= 223:
		return integerOp(op, a, b)
	}
	panic("simd: nonnumeric or unknown opcode")
}

func floatCompare(op uint32, a, b Value) Value {
	if op < 71 {
		kind := op - 65
		a0, a1 := math.Float32frombits(uint32(a.Lo)), math.Float32frombits(uint32(a.Lo>>32))
		a2, a3 := math.Float32frombits(uint32(a.Hi)), math.Float32frombits(uint32(a.Hi>>32))
		b0, b1 := math.Float32frombits(uint32(b.Lo)), math.Float32frombits(uint32(b.Lo>>32))
		b2, b3 := math.Float32frombits(uint32(b.Hi)), math.Float32frombits(uint32(b.Hi>>32))
		var m0, m1, m2, m3 bool
		switch kind {
		case 0:
			m0, m1, m2, m3 = a0 == b0, a1 == b1, a2 == b2, a3 == b3
		case 1:
			m0, m1, m2, m3 = a0 != b0, a1 != b1, a2 != b2, a3 != b3
		case 2:
			m0, m1, m2, m3 = a0 < b0, a1 < b1, a2 < b2, a3 < b3
		case 3:
			m0, m1, m2, m3 = a0 > b0, a1 > b1, a2 > b2, a3 > b3
		case 4:
			m0, m1, m2, m3 = a0 <= b0, a1 <= b1, a2 <= b2, a3 <= b3
		case 5:
			m0, m1, m2, m3 = a0 >= b0, a1 >= b1, a2 >= b2, a3 >= b3
		}
		var lo, hi uint64
		if m0 {
			lo |= 0xffffffff
		}
		if m1 {
			lo |= 0xffffffff00000000
		}
		if m2 {
			hi |= 0xffffffff
		}
		if m3 {
			hi |= 0xffffffff00000000
		}
		return Value{Lo: lo, Hi: hi}
	}
	kind := op - 71
	a0, a1 := math.Float64frombits(a.Lo), math.Float64frombits(a.Hi)
	b0, b1 := math.Float64frombits(b.Lo), math.Float64frombits(b.Hi)
	var m0, m1 bool
	switch kind {
	case 0:
		m0, m1 = a0 == b0, a1 == b1
	case 1:
		m0, m1 = a0 != b0, a1 != b1
	case 2:
		m0, m1 = a0 < b0, a1 < b1
	case 3:
		m0, m1 = a0 > b0, a1 > b1
	case 4:
		m0, m1 = a0 <= b0, a1 <= b1
	case 5:
		m0, m1 = a0 >= b0, a1 >= b1
	}
	var lo, hi uint64
	if m0 {
		lo = ^uint64(0)
	}
	if m1 {
		hi = ^uint64(0)
	}
	return Value{Lo: lo, Hi: hi}
}

func intCompare(op uint32, a, b Value) Value {
	if op >= 214 {
		kind := op - 214
		var m0, m1 bool
		switch kind {
		case 0:
			m0, m1 = a.Lo == b.Lo, a.Hi == b.Hi
		case 1:
			m0, m1 = a.Lo != b.Lo, a.Hi != b.Hi
		case 2:
			m0, m1 = int64(a.Lo) < int64(b.Lo), int64(a.Hi) < int64(b.Hi)
		case 3:
			m0, m1 = int64(a.Lo) > int64(b.Lo), int64(a.Hi) > int64(b.Hi)
		case 4:
			m0, m1 = int64(a.Lo) <= int64(b.Lo), int64(a.Hi) <= int64(b.Hi)
		case 5:
			m0, m1 = int64(a.Lo) >= int64(b.Lo), int64(a.Hi) >= int64(b.Hi)
		}
		var lo, hi uint64
		if m0 {
			lo = ^uint64(0)
		}
		if m1 {
			hi = ^uint64(0)
		}
		return Value{Lo: lo, Hi: hi}
	}
	width := uint(8) << ((op - 35) / 10)
	kind := (op - 35) % 10
	var lo, hi uint64
	switch width {
	case 32:
		a0, a1, a2, a3 := uint32(a.Lo), uint32(a.Lo>>32), uint32(a.Hi), uint32(a.Hi>>32)
		b0, b1, b2, b3 := uint32(b.Lo), uint32(b.Lo>>32), uint32(b.Hi), uint32(b.Hi>>32)
		var m0, m1, m2, m3 bool
		switch kind {
		case 0:
			m0, m1, m2, m3 = a0 == b0, a1 == b1, a2 == b2, a3 == b3
		case 1:
			m0, m1, m2, m3 = a0 != b0, a1 != b1, a2 != b2, a3 != b3
		case 2:
			m0, m1, m2, m3 = int32(a0) < int32(b0), int32(a1) < int32(b1), int32(a2) < int32(b2), int32(a3) < int32(b3)
		case 3:
			m0, m1, m2, m3 = a0 < b0, a1 < b1, a2 < b2, a3 < b3
		case 4:
			m0, m1, m2, m3 = int32(a0) > int32(b0), int32(a1) > int32(b1), int32(a2) > int32(b2), int32(a3) > int32(b3)
		case 5:
			m0, m1, m2, m3 = a0 > b0, a1 > b1, a2 > b2, a3 > b3
		case 6:
			m0, m1, m2, m3 = int32(a0) <= int32(b0), int32(a1) <= int32(b1), int32(a2) <= int32(b2), int32(a3) <= int32(b3)
		case 7:
			m0, m1, m2, m3 = a0 <= b0, a1 <= b1, a2 <= b2, a3 <= b3
		case 8:
			m0, m1, m2, m3 = int32(a0) >= int32(b0), int32(a1) >= int32(b1), int32(a2) >= int32(b2), int32(a3) >= int32(b3)
		case 9:
			m0, m1, m2, m3 = a0 >= b0, a1 >= b1, a2 >= b2, a3 >= b3
		}
		if m0 {
			lo |= 0xffffffff
		}
		if m1 {
			lo |= 0xffffffff00000000
		}
		if m2 {
			hi |= 0xffffffff
		}
		if m3 {
			hi |= 0xffffffff00000000
		}
		return Value{Lo: lo, Hi: hi}
	case 16:
		for s := uint(0); s < 64; s += 16 {
			x0, y0 := uint16(a.Lo>>s), uint16(b.Lo>>s)
			x1, y1 := uint16(a.Hi>>s), uint16(b.Hi>>s)
			var m0, m1 bool
			switch kind {
			case 0:
				m0, m1 = x0 == y0, x1 == y1
			case 1:
				m0, m1 = x0 != y0, x1 != y1
			case 2:
				m0, m1 = int16(x0) < int16(y0), int16(x1) < int16(y1)
			case 3:
				m0, m1 = x0 < y0, x1 < y1
			case 4:
				m0, m1 = int16(x0) > int16(y0), int16(x1) > int16(y1)
			case 5:
				m0, m1 = x0 > y0, x1 > y1
			case 6:
				m0, m1 = int16(x0) <= int16(y0), int16(x1) <= int16(y1)
			case 7:
				m0, m1 = x0 <= y0, x1 <= y1
			case 8:
				m0, m1 = int16(x0) >= int16(y0), int16(x1) >= int16(y1)
			case 9:
				m0, m1 = x0 >= y0, x1 >= y1
			}
			if m0 {
				lo |= 0xffff << s
			}
			if m1 {
				hi |= 0xffff << s
			}
		}
		return Value{Lo: lo, Hi: hi}
	default:
		for s := uint(0); s < 64; s += 8 {
			x0, y0 := uint8(a.Lo>>s), uint8(b.Lo>>s)
			x1, y1 := uint8(a.Hi>>s), uint8(b.Hi>>s)
			var m0, m1 bool
			switch kind {
			case 0:
				m0, m1 = x0 == y0, x1 == y1
			case 1:
				m0, m1 = x0 != y0, x1 != y1
			case 2:
				m0, m1 = int8(x0) < int8(y0), int8(x1) < int8(y1)
			case 3:
				m0, m1 = x0 < y0, x1 < y1
			case 4:
				m0, m1 = int8(x0) > int8(y0), int8(x1) > int8(y1)
			case 5:
				m0, m1 = x0 > y0, x1 > y1
			case 6:
				m0, m1 = int8(x0) <= int8(y0), int8(x1) <= int8(y1)
			case 7:
				m0, m1 = x0 <= y0, x1 <= y1
			case 8:
				m0, m1 = int8(x0) >= int8(y0), int8(x1) >= int8(y1)
			case 9:
				m0, m1 = x0 >= y0, x1 >= y1
			}
			if m0 {
				lo |= 0xff << s
			}
			if m1 {
				hi |= 0xff << s
			}
		}
		return Value{Lo: lo, Hi: hi}
	}
}

func convert(op uint32, a Value) (r Value) {
	switch op {
	case 94: // f32x4.demote_f64x2_zero
		r0 := f32Canon(float32(math.Float64frombits(a.Lo)))
		r1 := f32Canon(float32(math.Float64frombits(a.Hi)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32}
	case 95: // f64x2.promote_low_f32x4
		r0 := f64Canon(float64(math.Float32frombits(uint32(a.Lo))))
		r1 := f64Canon(float64(math.Float32frombits(uint32(a.Lo >> 32))))
		return Value{Lo: r0, Hi: r1}
	case 250: // f32x4.convert_i32x4_s
		r0 := math.Float32bits(float32(int32(a.Lo)))
		r1 := math.Float32bits(float32(int32(a.Lo >> 32)))
		r2 := math.Float32bits(float32(int32(a.Hi)))
		r3 := math.Float32bits(float32(int32(a.Hi >> 32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 251: // f32x4.convert_i32x4_u
		r0 := math.Float32bits(float32(uint32(a.Lo)))
		r1 := math.Float32bits(float32(uint32(a.Lo >> 32)))
		r2 := math.Float32bits(float32(uint32(a.Hi)))
		r3 := math.Float32bits(float32(uint32(a.Hi >> 32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 254: // f64x2.convert_low_i32x4_s
		return Value{Lo: math.Float64bits(float64(int32(a.Lo))), Hi: math.Float64bits(float64(int32(a.Lo >> 32)))}
	case 255: // f64x2.convert_low_i32x4_u
		return Value{Lo: math.Float64bits(float64(uint32(a.Lo))), Hi: math.Float64bits(float64(uint32(a.Lo >> 32)))}
	case 248, 249: // i32x4.trunc_sat_f32x4_s/u
		scalar := uint32(0xfc0000) + op - 248
		r0, _ := numeric.Eval(scalar, uint64(uint32(a.Lo)), 0)
		r1, _ := numeric.Eval(scalar, uint64(uint32(a.Lo>>32)), 0)
		r2, _ := numeric.Eval(scalar, uint64(uint32(a.Hi)), 0)
		r3, _ := numeric.Eval(scalar, uint64(uint32(a.Hi>>32)), 0)
		return Value{Lo: r0 | r1<<32, Hi: r2 | r3<<32}
	default: // 252, 253: i32x4.trunc_sat_f64x2_s/u_zero
		scalar := uint32(0xfc0002) + op - 252
		r0, _ := numeric.Eval(scalar, a.Lo, 0)
		r1, _ := numeric.Eval(scalar, a.Hi, 0)
		return Value{Lo: r0 | r1<<32}
	}
}

func extAddPairwise(op uint32, a Value) Value {
	switch op {
	case 124: // i16x8.extadd_pairwise_i8x16_s
		var lo, hi uint64
		for i := uint(0); i < 4; i++ {
			s := i * 16
			lo |= uint64(uint16(int16(int8(a.Lo>>s))+int16(int8(a.Lo>>(s+8))))) << s
			hi |= uint64(uint16(int16(int8(a.Hi>>s))+int16(int8(a.Hi>>(s+8))))) << s
		}
		return Value{Lo: lo, Hi: hi}
	case 125: // i16x8.extadd_pairwise_i8x16_u
		var lo, hi uint64
		for i := uint(0); i < 4; i++ {
			s := i * 16
			lo |= uint64(uint16(uint8(a.Lo>>s))+uint16(uint8(a.Lo>>(s+8)))) << s
			hi |= uint64(uint16(uint8(a.Hi>>s))+uint16(uint8(a.Hi>>(s+8)))) << s
		}
		return Value{Lo: lo, Hi: hi}
	case 126: // i32x4.extadd_pairwise_i16x8_s
		r0 := uint64(uint32(int32(int16(a.Lo)) + int32(int16(a.Lo>>16))))
		r1 := uint64(uint32(int32(int16(a.Lo>>32)) + int32(int16(a.Lo>>48))))
		r2 := uint64(uint32(int32(int16(a.Hi)) + int32(int16(a.Hi>>16))))
		r3 := uint64(uint32(int32(int16(a.Hi>>32)) + int32(int16(a.Hi>>48))))
		return Value{Lo: r0 | r1<<32, Hi: r2 | r3<<32}
	default: // 127: i32x4.extadd_pairwise_i16x8_u
		r0 := uint64(uint32(uint16(a.Lo)) + uint32(uint16(a.Lo>>16)))
		r1 := uint64(uint32(uint16(a.Lo>>32)) + uint32(uint16(a.Lo>>48)))
		r2 := uint64(uint32(uint16(a.Hi)) + uint32(uint16(a.Hi>>16)))
		r3 := uint64(uint32(uint16(a.Hi>>32)) + uint32(uint16(a.Hi>>48)))
		return Value{Lo: r0 | r1<<32, Hi: r2 | r3<<32}
	}
}

func integerOp(op uint32, a, b Value) (r Value) {
	width := uint(8) << ((op - 96) / 32)
	kind := (op - 96) % 32
	switch kind {
	case 11:
		return packedShl(a, width, uint(b.Lo&(uint64(width)-1)))
	case 12:
		return packedShrS(a, width, uint(b.Lo&(uint64(width)-1)))
	case 13:
		return packedShrU(a, width, uint(b.Lo&(uint64(width)-1)))
	case 26:
		if width != 32 {
			panic("simd: invalid dot opcode")
		}
		d0 := uint64(uint32(int32(int16(a.Lo))*int32(int16(b.Lo)) + int32(int16(a.Lo>>16))*int32(int16(b.Lo>>16))))
		d1 := uint64(uint32(int32(int16(a.Lo>>32))*int32(int16(b.Lo>>32)) + int32(int16(a.Lo>>48))*int32(int16(b.Lo>>48))))
		d2 := uint64(uint32(int32(int16(a.Hi))*int32(int16(b.Hi)) + int32(int16(a.Hi>>16))*int32(int16(b.Hi>>16))))
		d3 := uint64(uint32(int32(int16(a.Hi>>32))*int32(int16(b.Hi>>32)) + int32(int16(a.Hi>>48))*int32(int16(b.Hi>>48))))
		return Value{Lo: d0 | d1<<32, Hi: d2 | d3<<32}
	case 21:
		switch width {
		case 16:
			var lo, hi uint64
			for s := uint(0); s < 64; s += 16 {
				lo |= uint64(uint16(a.Lo>>s)*uint16(b.Lo>>s)) << s
				hi |= uint64(uint16(a.Hi>>s)*uint16(b.Hi>>s)) << s
			}
			return Value{Lo: lo, Hi: hi}
		case 32:
			r0 := uint64(uint32(a.Lo) * uint32(b.Lo))
			r1 := uint64(uint32(a.Lo>>32) * uint32(b.Lo>>32))
			r2 := uint64(uint32(a.Hi) * uint32(b.Hi))
			r3 := uint64(uint32(a.Hi>>32) * uint32(b.Hi>>32))
			return Value{Lo: r0 | r1<<32, Hi: r2 | r3<<32}
		case 64:
			return Value{Lo: a.Lo * b.Lo, Hi: a.Hi * b.Hi}
		}
		panic("simd: invalid integer opcode")
	case 3:
		switch width {
		case 64:
			if a.Lo != 0 && a.Hi != 0 {
				return Value{Lo: 1}
			}
			return r
		case 32:
			if uint32(a.Lo) != 0 && uint32(a.Lo>>32) != 0 && uint32(a.Hi) != 0 && uint32(a.Hi>>32) != 0 {
				return Value{Lo: 1}
			}
			return r
		case 16:
			for s := uint(0); s < 64; s += 16 {
				if uint16(a.Lo>>s) == 0 || uint16(a.Hi>>s) == 0 {
					return r
				}
			}
			return Value{Lo: 1}
		default:
			if ((a.Lo-0x0101010101010101) & ^a.Lo & 0x8080808080808080) != 0 ||
				((a.Hi-0x0101010101010101) & ^a.Hi & 0x8080808080808080) != 0 {
				return r
			}
			return Value{Lo: 1}
		}
	case 4:
		var m uint64
		switch width {
		case 64:
			m = (a.Lo >> 63) | ((a.Hi >> 63) << 1)
		case 32:
			m = ((a.Lo >> 31) & 1) | (((a.Lo >> 63) & 1) << 1) | (((a.Hi >> 31) & 1) << 2) | (((a.Hi >> 63) & 1) << 3)
		case 16:
			for i := uint(0); i < 4; i++ {
				m |= ((a.Lo >> (i*16 + 15)) & 1) << i
				m |= ((a.Hi >> (i*16 + 15)) & 1) << (i + 4)
			}
		default:
			for i := uint(0); i < 8; i++ {
				m |= ((a.Lo >> (i*8 + 7)) & 1) << i
				m |= ((a.Hi >> (i*8 + 7)) & 1) << (i + 8)
			}
		}
		return Value{Lo: m}
	case 5, 6:
		if width > 16 {
			panic("simd: invalid narrow opcode")
		}
		unsigned := kind == 6
		var lo, hi uint64
		if width == 8 {
			if unsigned {
				for i := uint(0); i < 4; i++ {
					lo |= clampU8(int32(int16(a.Lo>>(i*16)))) << (i * 8)
					lo |= clampU8(int32(int16(a.Hi>>(i*16)))) << ((i + 4) * 8)
					hi |= clampU8(int32(int16(b.Lo>>(i*16)))) << (i * 8)
					hi |= clampU8(int32(int16(b.Hi>>(i*16)))) << ((i + 4) * 8)
				}
			} else {
				for i := uint(0); i < 4; i++ {
					lo |= clampI8(int32(int16(a.Lo>>(i*16)))) << (i * 8)
					lo |= clampI8(int32(int16(a.Hi>>(i*16)))) << ((i + 4) * 8)
					hi |= clampI8(int32(int16(b.Lo>>(i*16)))) << (i * 8)
					hi |= clampI8(int32(int16(b.Hi>>(i*16)))) << ((i + 4) * 8)
				}
			}
			return Value{Lo: lo, Hi: hi}
		}
		if unsigned {
			lo = clampU16(int32(a.Lo)) | clampU16(int32(a.Lo>>32))<<16 | clampU16(int32(a.Hi))<<32 | clampU16(int32(a.Hi>>32))<<48
			hi = clampU16(int32(b.Lo)) | clampU16(int32(b.Lo>>32))<<16 | clampU16(int32(b.Hi))<<32 | clampU16(int32(b.Hi>>32))<<48
		} else {
			lo = clampI16(int32(a.Lo)) | clampI16(int32(a.Lo>>32))<<16 | clampI16(int32(a.Hi))<<32 | clampI16(int32(a.Hi>>32))<<48
			hi = clampI16(int32(b.Lo)) | clampI16(int32(b.Lo>>32))<<16 | clampI16(int32(b.Hi))<<32 | clampI16(int32(b.Hi>>32))<<48
		}
		return Value{Lo: lo, Hi: hi}
	case 7, 8, 9, 10, 28, 29, 30, 31:
		if width == 8 {
			panic("simd: invalid extend opcode")
		}
		kindBase := uint32(7)
		multiply := kind >= 28
		if multiply {
			kindBase = 28
		}
		high, unsigned := (kind-kindBase)%2 == 1, (kind-kindBase) >= 2
		av, bv := a.Lo, b.Lo
		if high {
			av, bv = a.Hi, b.Hi
		}
		switch width {
		case 16:
			var lo, hi uint64
			if unsigned {
				for i := uint(0); i < 4; i++ {
					x0, x1 := uint16(uint8(av>>(i*8))), uint16(uint8(av>>((i+4)*8)))
					if multiply {
						x0 *= uint16(uint8(bv >> (i * 8)))
						x1 *= uint16(uint8(bv >> ((i + 4) * 8)))
					}
					lo |= uint64(x0) << (i * 16)
					hi |= uint64(x1) << (i * 16)
				}
			} else {
				for i := uint(0); i < 4; i++ {
					x0, x1 := int16(int8(av>>(i*8))), int16(int8(av>>((i+4)*8)))
					if multiply {
						x0 *= int16(int8(bv >> (i * 8)))
						x1 *= int16(int8(bv >> ((i + 4) * 8)))
					}
					lo |= uint64(uint16(x0)) << (i * 16)
					hi |= uint64(uint16(x1)) << (i * 16)
				}
			}
			return Value{Lo: lo, Hi: hi}
		case 32:
			if unsigned {
				x0, x1, x2, x3 := uint32(uint16(av)), uint32(uint16(av>>16)), uint32(uint16(av>>32)), uint32(uint16(av>>48))
				if multiply {
					x0 *= uint32(uint16(bv))
					x1 *= uint32(uint16(bv >> 16))
					x2 *= uint32(uint16(bv >> 32))
					x3 *= uint32(uint16(bv >> 48))
				}
				return Value{Lo: uint64(x0) | uint64(x1)<<32, Hi: uint64(x2) | uint64(x3)<<32}
			}
			x0, x1, x2, x3 := int32(int16(av)), int32(int16(av>>16)), int32(int16(av>>32)), int32(int16(av>>48))
			if multiply {
				x0 *= int32(int16(bv))
				x1 *= int32(int16(bv >> 16))
				x2 *= int32(int16(bv >> 32))
				x3 *= int32(int16(bv >> 48))
			}
			return Value{Lo: uint64(uint32(x0)) | uint64(uint32(x1))<<32, Hi: uint64(uint32(x2)) | uint64(uint32(x3))<<32}
		default: // 64
			if unsigned {
				x0, x1 := uint64(uint32(av)), uint64(uint32(av>>32))
				if multiply {
					x0 *= uint64(uint32(bv))
					x1 *= uint64(uint32(bv >> 32))
				}
				return Value{Lo: x0, Hi: x1}
			}
			x0, x1 := int64(int32(av)), int64(int32(av>>32))
			if multiply {
				x0 *= int64(int32(bv))
				x1 *= int64(int32(bv >> 32))
			}
			return Value{Lo: uint64(x0), Hi: uint64(x1)}
		}
	case 0: // abs
		switch width {
		case 64:
			lo, hi := int64(a.Lo), int64(a.Hi)
			if lo < 0 {
				lo = -lo
			}
			if hi < 0 {
				hi = -hi
			}
			return Value{Lo: uint64(lo), Hi: uint64(hi)}
		case 32:
			a0, a1, a2, a3 := int32(a.Lo), int32(a.Lo>>32), int32(a.Hi), int32(a.Hi>>32)
			if a0 < 0 {
				a0 = -a0
			}
			if a1 < 0 {
				a1 = -a1
			}
			if a2 < 0 {
				a2 = -a2
			}
			if a3 < 0 {
				a3 = -a3
			}
			return Value{Lo: uint64(uint32(a0)) | uint64(uint32(a1))<<32, Hi: uint64(uint32(a2)) | uint64(uint32(a3))<<32}
		case 16:
			var lo, hi uint64
			for s := uint(0); s < 64; s += 16 {
				x0, x1 := int16(a.Lo>>s), int16(a.Hi>>s)
				if x0 < 0 {
					x0 = -x0
				}
				if x1 < 0 {
					x1 = -x1
				}
				lo |= uint64(uint16(x0)) << s
				hi |= uint64(uint16(x1)) << s
			}
			return Value{Lo: lo, Hi: hi}
		default:
			var lo, hi uint64
			for s := uint(0); s < 64; s += 8 {
				x0, x1 := int8(a.Lo>>s), int8(a.Hi>>s)
				if x0 < 0 {
					x0 = -x0
				}
				if x1 < 0 {
					x1 = -x1
				}
				lo |= uint64(uint8(x0)) << s
				hi |= uint64(uint8(x1)) << s
			}
			return Value{Lo: lo, Hi: hi}
		}
	case 2: // i16x8.q15mulr_sat_s
		var lo, hi uint64
		for s := uint(0); s < 64; s += 16 {
			lo |= clampI16((int32(int16(a.Lo>>s))*int32(int16(b.Lo>>s))+0x4000)>>15) << s
			hi |= clampI16((int32(int16(a.Hi>>s))*int32(int16(b.Hi>>s))+0x4000)>>15) << s
		}
		return Value{Lo: lo, Hi: hi}
	case 15, 16, 18, 19: // saturating add/sub (i8x16 / i16x8)
		var lo, hi uint64
		if width == 8 {
			switch kind {
			case 15:
				for s := uint(0); s < 64; s += 8 {
					lo |= clampI8(int32(int8(a.Lo>>s))+int32(int8(b.Lo>>s))) << s
					hi |= clampI8(int32(int8(a.Hi>>s))+int32(int8(b.Hi>>s))) << s
				}
			case 16:
				for s := uint(0); s < 64; s += 8 {
					lo |= clampU8(int32(uint8(a.Lo>>s))+int32(uint8(b.Lo>>s))) << s
					hi |= clampU8(int32(uint8(a.Hi>>s))+int32(uint8(b.Hi>>s))) << s
				}
			case 18:
				for s := uint(0); s < 64; s += 8 {
					lo |= clampI8(int32(int8(a.Lo>>s))-int32(int8(b.Lo>>s))) << s
					hi |= clampI8(int32(int8(a.Hi>>s))-int32(int8(b.Hi>>s))) << s
				}
			case 19:
				for s := uint(0); s < 64; s += 8 {
					lo |= clampU8(int32(uint8(a.Lo>>s))-int32(uint8(b.Lo>>s))) << s
					hi |= clampU8(int32(uint8(a.Hi>>s))-int32(uint8(b.Hi>>s))) << s
				}
			}
			return Value{Lo: lo, Hi: hi}
		}
		switch kind {
		case 15:
			for s := uint(0); s < 64; s += 16 {
				lo |= clampI16(int32(int16(a.Lo>>s))+int32(int16(b.Lo>>s))) << s
				hi |= clampI16(int32(int16(a.Hi>>s))+int32(int16(b.Hi>>s))) << s
			}
		case 16:
			for s := uint(0); s < 64; s += 16 {
				lo |= clampU16(int32(uint16(a.Lo>>s))+int32(uint16(b.Lo>>s))) << s
				hi |= clampU16(int32(uint16(a.Hi>>s))+int32(uint16(b.Hi>>s))) << s
			}
		case 18:
			for s := uint(0); s < 64; s += 16 {
				lo |= clampI16(int32(int16(a.Lo>>s))-int32(int16(b.Lo>>s))) << s
				hi |= clampI16(int32(int16(a.Hi>>s))-int32(int16(b.Hi>>s))) << s
			}
		case 19:
			for s := uint(0); s < 64; s += 16 {
				lo |= clampU16(int32(uint16(a.Lo>>s))-int32(uint16(b.Lo>>s))) << s
				hi |= clampU16(int32(uint16(a.Hi>>s))-int32(uint16(b.Hi>>s))) << s
			}
		}
		return Value{Lo: lo, Hi: hi}
	case 22, 23, 24, 25: // min_s, min_u, max_s, max_u
		var lo, hi uint64
		switch width {
		case 32:
			a0, a1, a2, a3 := uint32(a.Lo), uint32(a.Lo>>32), uint32(a.Hi), uint32(a.Hi>>32)
			b0, b1, b2, b3 := uint32(b.Lo), uint32(b.Lo>>32), uint32(b.Hi), uint32(b.Hi>>32)
			switch kind {
			case 22:
				a0, a1, a2, a3 = uint32(min(int32(a0), int32(b0))), uint32(min(int32(a1), int32(b1))), uint32(min(int32(a2), int32(b2))), uint32(min(int32(a3), int32(b3)))
			case 23:
				a0, a1, a2, a3 = min(a0, b0), min(a1, b1), min(a2, b2), min(a3, b3)
			case 24:
				a0, a1, a2, a3 = uint32(max(int32(a0), int32(b0))), uint32(max(int32(a1), int32(b1))), uint32(max(int32(a2), int32(b2))), uint32(max(int32(a3), int32(b3)))
			case 25:
				a0, a1, a2, a3 = max(a0, b0), max(a1, b1), max(a2, b2), max(a3, b3)
			}
			return Value{Lo: uint64(a0) | uint64(a1)<<32, Hi: uint64(a2) | uint64(a3)<<32}
		case 16:
			switch kind {
			case 22:
				for s := uint(0); s < 64; s += 16 {
					lo |= uint64(uint16(min(int16(a.Lo>>s), int16(b.Lo>>s)))) << s
					hi |= uint64(uint16(min(int16(a.Hi>>s), int16(b.Hi>>s)))) << s
				}
			case 23:
				for s := uint(0); s < 64; s += 16 {
					lo |= uint64(min(uint16(a.Lo>>s), uint16(b.Lo>>s))) << s
					hi |= uint64(min(uint16(a.Hi>>s), uint16(b.Hi>>s))) << s
				}
			case 24:
				for s := uint(0); s < 64; s += 16 {
					lo |= uint64(uint16(max(int16(a.Lo>>s), int16(b.Lo>>s)))) << s
					hi |= uint64(uint16(max(int16(a.Hi>>s), int16(b.Hi>>s)))) << s
				}
			case 25:
				for s := uint(0); s < 64; s += 16 {
					lo |= uint64(max(uint16(a.Lo>>s), uint16(b.Lo>>s))) << s
					hi |= uint64(max(uint16(a.Hi>>s), uint16(b.Hi>>s))) << s
				}
			}
			return Value{Lo: lo, Hi: hi}
		default:
			switch kind {
			case 22:
				for s := uint(0); s < 64; s += 8 {
					lo |= uint64(uint8(min(int8(a.Lo>>s), int8(b.Lo>>s)))) << s
					hi |= uint64(uint8(min(int8(a.Hi>>s), int8(b.Hi>>s)))) << s
				}
			case 23:
				for s := uint(0); s < 64; s += 8 {
					lo |= uint64(min(uint8(a.Lo>>s), uint8(b.Lo>>s))) << s
					hi |= uint64(min(uint8(a.Hi>>s), uint8(b.Hi>>s))) << s
				}
			case 24:
				for s := uint(0); s < 64; s += 8 {
					lo |= uint64(uint8(max(int8(a.Lo>>s), int8(b.Lo>>s)))) << s
					hi |= uint64(uint8(max(int8(a.Hi>>s), int8(b.Hi>>s)))) << s
				}
			case 25:
				for s := uint(0); s < 64; s += 8 {
					lo |= uint64(max(uint8(a.Lo>>s), uint8(b.Lo>>s))) << s
					hi |= uint64(max(uint8(a.Hi>>s), uint8(b.Hi>>s))) << s
				}
			}
			return Value{Lo: lo, Hi: hi}
		}
	}
	panic("simd: invalid integer opcode")
}

func pureOpcode(op uint32) bool {
	if op >= 0x100 && op <= 0x113 {
		return true
	}
	if op < 12 || op > 255 || op >= 84 && op <= 93 {
		return false
	}
	// Core 2.0's reserved SIMD holes; the same pinned binary grammar is checked
	// by the decoder. This guard keeps internal dispatch mistakes visible.
	if op < 128 {
		return true
	}
	mask := uint64(0xf7e27f9bfbffffff)
	if op >= 192 {
		mask = 0xffffbffbffe27f9b
	}
	return mask&(uint64(1)<<(op%64)) != 0
}

func floating(op uint32, a, b Value) Value {
	switch op {
	case 224: // f32x4.abs
		return Value{Lo: a.Lo & 0x7fffffff7fffffff, Hi: a.Hi & 0x7fffffff7fffffff}
	case 225: // f32x4.neg
		return Value{Lo: a.Lo ^ 0x8000000080000000, Hi: a.Hi ^ 0x8000000080000000}
	case 236: // f64x2.abs
		return Value{Lo: a.Lo & 0x7fffffffffffffff, Hi: a.Hi & 0x7fffffffffffffff}
	case 237: // f64x2.neg
		return Value{Lo: a.Lo ^ 0x8000000000000000, Hi: a.Hi ^ 0x8000000000000000}
	case 228: // f32x4.add
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) + math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) + math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) + math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) + math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 229: // f32x4.sub
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) - math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) - math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) - math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) - math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 230: // f32x4.mul
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) * math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) * math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) * math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) * math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 231: // f32x4.div
		r0 := f32Canon(math.Float32frombits(uint32(a.Lo)) / math.Float32frombits(uint32(b.Lo)))
		r1 := f32Canon(math.Float32frombits(uint32(a.Lo>>32)) / math.Float32frombits(uint32(b.Lo>>32)))
		r2 := f32Canon(math.Float32frombits(uint32(a.Hi)) / math.Float32frombits(uint32(b.Hi)))
		r3 := f32Canon(math.Float32frombits(uint32(a.Hi>>32)) / math.Float32frombits(uint32(b.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 232: // f32x4.min
		r0 := f32Min(uint32(a.Lo), uint32(b.Lo))
		r1 := f32Min(uint32(a.Lo>>32), uint32(b.Lo>>32))
		r2 := f32Min(uint32(a.Hi), uint32(b.Hi))
		r3 := f32Min(uint32(a.Hi>>32), uint32(b.Hi>>32))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 233: // f32x4.max
		r0 := f32Max(uint32(a.Lo), uint32(b.Lo))
		r1 := f32Max(uint32(a.Lo>>32), uint32(b.Lo>>32))
		r2 := f32Max(uint32(a.Hi), uint32(b.Hi))
		r3 := f32Max(uint32(a.Hi>>32), uint32(b.Hi>>32))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 234: // f32x4.pmin
		r0, r1, r2, r3 := uint32(a.Lo), uint32(a.Lo>>32), uint32(a.Hi), uint32(a.Hi>>32)
		b0, b1, b2, b3 := uint32(b.Lo), uint32(b.Lo>>32), uint32(b.Hi), uint32(b.Hi>>32)
		if math.Float32frombits(b0) < math.Float32frombits(r0) {
			r0 = b0
		}
		if math.Float32frombits(b1) < math.Float32frombits(r1) {
			r1 = b1
		}
		if math.Float32frombits(b2) < math.Float32frombits(r2) {
			r2 = b2
		}
		if math.Float32frombits(b3) < math.Float32frombits(r3) {
			r3 = b3
		}
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 235: // f32x4.pmax
		r0, r1, r2, r3 := uint32(a.Lo), uint32(a.Lo>>32), uint32(a.Hi), uint32(a.Hi>>32)
		b0, b1, b2, b3 := uint32(b.Lo), uint32(b.Lo>>32), uint32(b.Hi), uint32(b.Hi>>32)
		if math.Float32frombits(r0) < math.Float32frombits(b0) {
			r0 = b0
		}
		if math.Float32frombits(r1) < math.Float32frombits(b1) {
			r1 = b1
		}
		if math.Float32frombits(r2) < math.Float32frombits(b2) {
			r2 = b2
		}
		if math.Float32frombits(r3) < math.Float32frombits(b3) {
			r3 = b3
		}
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 227: // f32x4.sqrt
		r0 := f32Canon(float32(math.Sqrt(float64(math.Float32frombits(uint32(a.Lo))))))
		r1 := f32Canon(float32(math.Sqrt(float64(math.Float32frombits(uint32(a.Lo >> 32))))))
		r2 := f32Canon(float32(math.Sqrt(float64(math.Float32frombits(uint32(a.Hi))))))
		r3 := f32Canon(float32(math.Sqrt(float64(math.Float32frombits(uint32(a.Hi >> 32))))))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 103: // f32x4.ceil
		r0 := f32Canon(float32(math.Ceil(float64(math.Float32frombits(uint32(a.Lo))))))
		r1 := f32Canon(float32(math.Ceil(float64(math.Float32frombits(uint32(a.Lo >> 32))))))
		r2 := f32Canon(float32(math.Ceil(float64(math.Float32frombits(uint32(a.Hi))))))
		r3 := f32Canon(float32(math.Ceil(float64(math.Float32frombits(uint32(a.Hi >> 32))))))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 104: // f32x4.floor
		r0 := f32Canon(float32(math.Floor(float64(math.Float32frombits(uint32(a.Lo))))))
		r1 := f32Canon(float32(math.Floor(float64(math.Float32frombits(uint32(a.Lo >> 32))))))
		r2 := f32Canon(float32(math.Floor(float64(math.Float32frombits(uint32(a.Hi))))))
		r3 := f32Canon(float32(math.Floor(float64(math.Float32frombits(uint32(a.Hi >> 32))))))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 105: // f32x4.trunc
		r0 := f32Canon(float32(math.Trunc(float64(math.Float32frombits(uint32(a.Lo))))))
		r1 := f32Canon(float32(math.Trunc(float64(math.Float32frombits(uint32(a.Lo >> 32))))))
		r2 := f32Canon(float32(math.Trunc(float64(math.Float32frombits(uint32(a.Hi))))))
		r3 := f32Canon(float32(math.Trunc(float64(math.Float32frombits(uint32(a.Hi >> 32))))))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 106: // f32x4.nearest
		r0 := f32Canon(float32(math.RoundToEven(float64(math.Float32frombits(uint32(a.Lo))))))
		r1 := f32Canon(float32(math.RoundToEven(float64(math.Float32frombits(uint32(a.Lo >> 32))))))
		r2 := f32Canon(float32(math.RoundToEven(float64(math.Float32frombits(uint32(a.Hi))))))
		r3 := f32Canon(float32(math.RoundToEven(float64(math.Float32frombits(uint32(a.Hi >> 32))))))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 240: // f64x2.add
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) + math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) + math.Float64frombits(b.Hi)),
		}
	case 241: // f64x2.sub
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) - math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) - math.Float64frombits(b.Hi)),
		}
	case 242: // f64x2.mul
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) * math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) * math.Float64frombits(b.Hi)),
		}
	case 243: // f64x2.div
		return Value{
			Lo: f64Canon(math.Float64frombits(a.Lo) / math.Float64frombits(b.Lo)),
			Hi: f64Canon(math.Float64frombits(a.Hi) / math.Float64frombits(b.Hi)),
		}
	case 244: // f64x2.min
		return Value{Lo: f64Min(a.Lo, b.Lo), Hi: f64Min(a.Hi, b.Hi)}
	case 245: // f64x2.max
		return Value{Lo: f64Max(a.Lo, b.Lo), Hi: f64Max(a.Hi, b.Hi)}
	case 246: // f64x2.pmin
		r0, r1 := a.Lo, a.Hi
		if math.Float64frombits(b.Lo) < math.Float64frombits(r0) {
			r0 = b.Lo
		}
		if math.Float64frombits(b.Hi) < math.Float64frombits(r1) {
			r1 = b.Hi
		}
		return Value{Lo: r0, Hi: r1}
	case 247: // f64x2.pmax
		r0, r1 := a.Lo, a.Hi
		if math.Float64frombits(r0) < math.Float64frombits(b.Lo) {
			r0 = b.Lo
		}
		if math.Float64frombits(r1) < math.Float64frombits(b.Hi) {
			r1 = b.Hi
		}
		return Value{Lo: r0, Hi: r1}
	case 239: // f64x2.sqrt
		return Value{
			Lo: f64Canon(math.Sqrt(math.Float64frombits(a.Lo))),
			Hi: f64Canon(math.Sqrt(math.Float64frombits(a.Hi))),
		}
	case 116: // f64x2.ceil
		return Value{
			Lo: f64Canon(math.Ceil(math.Float64frombits(a.Lo))),
			Hi: f64Canon(math.Ceil(math.Float64frombits(a.Hi))),
		}
	case 117: // f64x2.floor
		return Value{
			Lo: f64Canon(math.Floor(math.Float64frombits(a.Lo))),
			Hi: f64Canon(math.Floor(math.Float64frombits(a.Hi))),
		}
	case 122: // f64x2.trunc
		return Value{
			Lo: f64Canon(math.Trunc(math.Float64frombits(a.Lo))),
			Hi: f64Canon(math.Trunc(math.Float64frombits(a.Hi))),
		}
	case 148: // f64x2.nearest
		return Value{
			Lo: f64Canon(math.RoundToEven(math.Float64frombits(a.Lo))),
			Hi: f64Canon(math.RoundToEven(math.Float64frombits(a.Hi))),
		}
	default:
		panic("simd: invalid float opcode")
	}
}
