package codegen

import "github.com/cpunion/wasmvm/internal/compiler/slots"

// Combine a logical operation and constant shift/rotate. x86 names the final
// result directly. AArch64 distributes the shift over AND/OR/XOR and can shift
// the second logical operand in the same instruction.
// The original intermediate may disappear only when overwritten before an exit.
func (e *functionEmitter) logicalShift(pc int, in slots.Instruction) (int, bool) {
	if !e.unmetered || pc+2 >= e.codeLimit() || pc/256 != (pc+2)/256 {
		return 0, false
	}
	wide, first, literal := integerWide(in.Op), uint32(0x71), uint32(0x41)
	if wide {
		first, literal = 0x83, 0x42
	}
	if in.Op < first || in.Op > first+2 {
		return 0, false
	}
	constant, shift := e.f.Code[pc+1], e.f.Code[pc+2]
	if constant.Op != literal || shift.Op < first+3 || shift.Op > first+7 ||
		shift.A != e.f.Code[pc].Dst || shift.B != constant.Dst || constant.Dst == e.f.Code[pc].Dst {
		return 0, false
	}
	end := pc + 2
	dstSlot := shift.Dst
	if pc+3 < e.codeLimit() && pc/256 == (pc+3)/256 {
		next := e.f.Code[pc+3]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == shift.Dst {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if _, ok := e.registers[local]; ok {
				dstSlot, end = local, pc+3
			}
		}
	}
	if shift.Dst != e.f.Code[pc].Dst && !e.isDeadTemp(pc, e.f.Code[pc].Dst, 1) && !e.overwrittenBeforeExit(end+1, e.f.Code[pc].Dst) {
		return 0, false
	}
	l, lok := e.registers[in.A]
	r, rok := e.registers[in.B]
	d, dok := e.registers[dstSlot]
	if !lok || !rok || !dok {
		return 0, false
	}
	width := uint32(32)
	if wide {
		width = 64
	}
	count := uint32(e.f.Sources[constant.Source].Wasm.Bits) & (width - 1)
	deadConst := constant.Dst == dstSlot || constant.Dst == shift.Dst || (end == pc+3 && constant.Dst == e.f.Code[end].Dst) || e.isDeadTemp(pc+1, constant.Dst, 1) || e.overwrittenBeforeExit(end+1, constant.Dst)
	if e.a.arch == "amd64" {
		e.registerInteger(in.Op, dstSlot, in.A, in.B)
		if count != 0 {
			e.registerImmediate(shift.Op, dstSlot, dstSlot, uint64(count))
		}
		if !deadConst {
			e.literal(constant)
		}
		if end == pc+3 {
			if !e.isDeadTemp(pc+2, shift.Dst, 1) && !e.overwrittenBeforeExit(end+1, shift.Dst) {
				e.move(shift.Dst, dstSlot)
			}
			if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
				e.move(e.f.Code[end].Dst, dstSlot)
			}
		}
		return end, true
	}
	kind := shift.Op - first - 3
	mode := [...]uint32{0, 2, 1, 3, 3}[kind] // LSL, ASR, LSR, ROR, ROR
	if kind == 3 {
		count = (width - count) & (width - 1)
	}
	// x13 is excluded from slot and constant allocation. Neither instruction
	// changes NZCV, and all operands are consumed before restoring constants.
	word := uint32(0x53000000)
	if mode == 3 {
		word = 0x13800000 | uint32(r)<<16 | count<<10
	} else {
		immr, imms := count, width-1
		if mode == 0 {
			immr, imms = (width-count)&(width-1), width-1-count
		} else if mode == 2 {
			word = 0x13000000
		}
		word |= immr<<16 | imms<<10
	}
	if wide {
		word |= 1<<31 | 1<<22
	}
	e.a.word(word | uint32(r)<<5 | 13)
	logical := [...]uint32{0x0a000000, 0x2a000000, 0x4a000000}[in.Op-first]
	e.a.arm(wide, logical|mode<<22|uint32(l)<<16|count<<10|13<<5|uint32(d))
	if !deadConst {
		e.literal(constant)
	}
	if end == pc+3 {
		if !e.isDeadTemp(pc+2, shift.Dst, 1) && !e.overwrittenBeforeExit(end+1, shift.Dst) {
			e.move(shift.Dst, dstSlot)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, dstSlot)
		}
	}
	return end, true
}
