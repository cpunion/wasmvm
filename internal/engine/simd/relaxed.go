package simd

import "math"

// Choose a fixed permitted projection: strict swizzle/conversion/min/max/Q15,
// bit selection, separately rounded multiply/add, and signed byte products.
// Native lowering uses the same projection on both targets and every CPU mask.
func relaxed(op uint32, a, b, c Value) (r Value) {
	switch op {
	case 0x100:
		return EvalPure(0xfd0000|14, a, b, c)
	case 0x101, 0x102, 0x103, 0x104:
		return EvalPure(0xfd0000|[...]uint32{248, 249, 252, 253}[op-0x101], a, b, c)
	case 0x109, 0x10a, 0x10b, 0x10c:
		return EvalPure(0xfd0000|82, a, b, c)
	case 0x10d, 0x10e, 0x10f, 0x110:
		return EvalPure(0xfd0000|[...]uint32{232, 233, 244, 245}[op-0x10d], a, b, c)
	case 0x111:
		return EvalPure(0xfd0000|130, a, b, c)
	case 0x105, 0x106:
		p0 := float32(math.Float32frombits(uint32(a.Lo)) * math.Float32frombits(uint32(b.Lo)))
		p1 := float32(math.Float32frombits(uint32(a.Lo>>32)) * math.Float32frombits(uint32(b.Lo>>32)))
		p2 := float32(math.Float32frombits(uint32(a.Hi)) * math.Float32frombits(uint32(b.Hi)))
		p3 := float32(math.Float32frombits(uint32(a.Hi>>32)) * math.Float32frombits(uint32(b.Hi>>32)))
		if op == 0x106 {
			p0, p1, p2, p3 = -p0, -p1, -p2, -p3
		}
		r0 := f32Canon(float32(p0) + math.Float32frombits(uint32(c.Lo)))
		r1 := f32Canon(float32(p1) + math.Float32frombits(uint32(c.Lo>>32)))
		r2 := f32Canon(float32(p2) + math.Float32frombits(uint32(c.Hi)))
		r3 := f32Canon(float32(p3) + math.Float32frombits(uint32(c.Hi>>32)))
		return Value{Lo: uint64(r0) | uint64(r1)<<32, Hi: uint64(r2) | uint64(r3)<<32}
	case 0x107, 0x108:
		p0 := float64(math.Float64frombits(a.Lo) * math.Float64frombits(b.Lo))
		p1 := float64(math.Float64frombits(a.Hi) * math.Float64frombits(b.Hi))
		if op == 0x108 {
			p0, p1 = -p0, -p1
		}
		return Value{
			Lo: f64Canon(float64(p0) + math.Float64frombits(c.Lo)),
			Hi: f64Canon(float64(p1) + math.Float64frombits(c.Hi)),
		}
	case 0x112:
		var lo, hi uint64
		for i := uint(0); i < 4; i++ {
			s := i * 16
			lo |= uint64(uint16(int16(int8(a.Lo>>s))*int16(int8(b.Lo>>s))+int16(int8(a.Lo>>(s+8)))*int16(int8(b.Lo>>(s+8))))) << s
			hi |= uint64(uint16(int16(int8(a.Hi>>s))*int16(int8(b.Hi>>s))+int16(int8(a.Hi>>(s+8)))*int16(int8(b.Hi>>(s+8))))) << s
		}
		return Value{Lo: lo, Hi: hi}
	default: // 0x113
		dot := func(av, bv uint32, acc int32) uint64 {
			sum := int32(int8(av))*int32(int8(bv)) +
				int32(int8(av>>8))*int32(int8(bv>>8)) +
				int32(int8(av>>16))*int32(int8(bv>>16)) +
				int32(int8(av>>24))*int32(int8(bv>>24)) + acc
			return uint64(uint32(sum))
		}
		d0 := dot(uint32(a.Lo), uint32(b.Lo), int32(c.Lo))
		d1 := dot(uint32(a.Lo>>32), uint32(b.Lo>>32), int32(c.Lo>>32))
		d2 := dot(uint32(a.Hi), uint32(b.Hi), int32(c.Hi))
		d3 := dot(uint32(a.Hi>>32), uint32(b.Hi>>32), int32(c.Hi>>32))
		return Value{Lo: d0 | d1<<32, Hi: d2 | d3<<32}
	}
}
