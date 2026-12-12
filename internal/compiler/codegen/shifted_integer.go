package codegen

import "github.com/cpunion/wasmvm/internal/compiler/slots"

// Select a shifted second operand after a constant shift. A live intermediate
// is computed after the consumer, outside its dependency chain, only if the
// original source survives. Independent PCs retain the original sequence.
func (e *functionEmitter) combineShiftedInteger(pc int) (int, bool) {
	if !e.unmetered || e.a.arch != "arm64" || pc+2 >= e.codeLimit() || pc/256 != (pc+2)/256 {
		return 0, false
	}
	constant, shift, in := e.f.Code[pc], e.f.Code[pc+1], e.f.Code[pc+2]
	wide := constant.Op == 0x42
	literal, first, add := uint32(0x41), uint32(0x74), uint32(0x6a)
	width := uint32(32)
	if wide {
		literal, first, add, width = 0x42, 0x86, 0x7c, 64
	}
	if constant.Op != literal || shift.Op < first || shift.Op > first+4 || shift.B != constant.Dst || shift.A == constant.Dst {
		return 0, false
	}
	word := uint32(0)
	switch in.Op - add {
	case 0:
		word = 0x0b000000
	case 1:
		word = 0x4b000000
	case 7:
		word = 0x0a000000
	case 8:
		word = 0x2a000000
	case 9:
		word = 0x4a000000
	default:
		return 0, false
	}
	left := in.A
	if in.B != shift.Dst {
		if in.A != shift.Dst || in.Op == add+1 {
			return 0, false
		}
		left = in.B
	}
	if left == shift.Dst {
		return 0, false
	}
	keepShift := shift.Dst != in.Dst && !e.isDeadTemp(pc+1, shift.Dst, 1) && !e.overwrittenBeforeExit(pc+3, shift.Dst)
	l, lok := e.registers[left]
	r, rok := e.registers[shift.A]
	d, dok := e.registers[in.Dst]
	if !lok || !rok || !dok {
		return 0, false
	}
	intermediate, resident := e.registers[shift.Dst]
	if keepShift && (!resident || d == r) {
		return 0, false
	}
	kind := shift.Op - first
	mode := [...]uint32{0, 2, 1, 3, 3}[kind]
	if mode == 3 && (in.Op == add || in.Op == add+1) {
		return 0, false // ADD/SUB have no rotated-register form.
	}
	count := uint32(e.f.Sources[constant.Source].Wasm.Bits) & (width - 1)
	if kind == 3 {
		count = (width - count) & (width - 1)
	}
	if left == constant.Dst || constant.Dst != shift.Dst && constant.Dst != in.Dst && !e.isDeadTemp(pc, constant.Dst, 1) && !e.overwrittenBeforeExit(pc+3, constant.Dst) {
		e.literal(constant)
	}
	e.a.arm(wide, word|mode<<22|uint32(r)<<16|count<<10|uint32(l)<<5|uint32(d))
	if keepShift {
		// Reuse the ordinary immediate encoder and preserve every word exposed
		// by a later trap, poll or cold continuation. No extra scratch move.
		instruction, _ := armRegisterImmediate(shift.Op, intermediate, r, e.f.Sources[constant.Source].Wasm.Bits)
		e.a.word(instruction)
	}
	return pc + 2, true
}

// combineExtendedInteger fuses i64.extend_i32_{s,u} followed by i64.{add,sub}
// into a single ARM64 extended-register ADD/SUB xD, xA, wB, {sxtw|uxtw}.
func (e *functionEmitter) combineExtendedInteger(pc int) (int, bool) {
	if !e.unmetered || e.a.arch != "arm64" || pc+1 >= e.codeLimit() || pc/256 != (pc+1)/256 {
		return 0, false
	}
	ext, in := e.f.Code[pc], e.f.Code[pc+1]
	if (ext.Op != 0xac && ext.Op != 0xad) || (in.Op != 0x7c && in.Op != 0x7d) {
		return 0, false
	}
	left := in.A
	if in.B != ext.Dst {
		if in.Op != 0x7c || in.A != ext.Dst {
			return 0, false
		}
		left = in.B
	}
	if left == ext.Dst {
		return 0, false
	}
	end, dst := pc+1, in.Dst
	if pc+2 < e.codeLimit() && pc/256 == (pc+2)/256 {
		next := e.f.Code[pc+2]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == in.Dst {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if _, ok := e.registers[local]; ok {
				dst, end = local, pc+2
			}
		}
	}
	if ext.Dst != in.Dst && ext.Dst != dst && !e.isDeadTemp(pc, ext.Dst, 1) && !e.overwrittenBeforeExit(end+1, ext.Dst) {
		return 0, false
	}
	l, lok := e.registers[left]
	r, rok := e.registers[ext.A]
	d, dok := e.registers[dst]
	if !lok || !rok || !dok {
		return 0, false
	}
	ins := uint32(0x8b204000) // add xD, xL, wR, uxtw
	if in.Op == 0x7d {
		ins = 0xcb204000 // sub xD, xL, wR, uxtw
	}
	if ext.Op == 0xac {
		ins |= 1 << 15 // sxtw
	}
	e.a.word(ins | uint32(r)<<16 | uint32(l)<<5 | uint32(d))
	if end != pc+1 {
		if !e.isDeadTemp(pc+1, in.Dst, 1) && !e.overwrittenBeforeExit(end+1, in.Dst) {
			e.move(in.Dst, dst)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, dst)
		}
	}
	return end, true
}
