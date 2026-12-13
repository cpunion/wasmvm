package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

func commutedImmediateOp(op uint32) (uint32, bool) {
	switch op {
	case 0x46, 0x47, 0x51, 0x52, 0x6a, 0x6c, 0x71, 0x72, 0x73, 0x7c, 0x7e, 0x83, 0x84, 0x85:
		return op, true
	case 0x48:
		return 0x4a, true
	case 0x4a:
		return 0x48, true
	case 0x49:
		return 0x4b, true
	case 0x4b:
		return 0x49, true
	case 0x4c:
		return 0x4e, true
	case 0x4e:
		return 0x4c, true
	case 0x4d:
		return 0x4f, true
	case 0x4f:
		return 0x4d, true
	case 0x53:
		return 0x55, true
	case 0x55:
		return 0x53, true
	case 0x54:
		return 0x56, true
	case 0x56:
		return 0x54, true
	case 0x57:
		return 0x59, true
	case 0x59:
		return 0x57, true
	case 0x58:
		return 0x5a, true
	case 0x5a:
		return 0x58, true
	}
	return 0, false
}

// Select a literal operand without materializing a dead temporary. Every
// interior instruction retains an independent generic continuation.
func (e *functionEmitter) combineIntegerConstant(pc int) (int, bool) {
	if !e.unmetered || pc+1 >= e.codeLimit() || pc/256 != (pc+1)/256 {
		return 0, false
	}
	constant, in := e.f.Code[pc], e.f.Code[pc+1]
	if constant.Op != 0x41 && constant.Op != 0x42 {
		return 0, false
	}
	op, left := in.Op, in.A
	if constant.Dst == in.A && constant.Dst != in.B && in.B != slots.NoSlot &&
		(in.Op == 0x6b || in.Op == 0x7d) && e.a.arch == "arm64" {
		bits := e.f.Sources[constant.Source].Wasm.Bits
		if (in.Op == 0x6b && uint32(bits) == 0) || (in.Op == 0x7d && bits == 0) {
			return e.combineARM64Negate(pc, constant, in)
		}
	}
	if constant.Dst == in.B && constant.Dst != in.A {
		// Right operand is the literal.
	} else if constant.Dst == in.A && constant.Dst != in.B && in.B != slots.NoSlot {
		swapped, ok := commutedImmediateOp(in.Op)
		if !ok {
			return 0, false
		}
		// Never reverse an asymmetric comparison when a following branch can
		// consume its CPU flags using the original unswapped opcode.
		if swapped != in.Op && pc+2 < len(e.f.Code) && e.f.Code[pc+2].Op == slots.ControlBase+uint32(ir.If) && e.f.Code[pc+2].A == in.Dst {
			return 0, false
		}
		op, left = swapped, in.B
	} else {
		return 0, false
	}
	bits := e.f.Sources[constant.Source].Wasm.Bits
	end, original := pc+1, in.Dst
	if pc+2 < e.codeLimit() && pc/256 == (pc+2)/256 {
		next := e.f.Code[pc+2]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == original {
			dst := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if e.canRegisterImmediate(op, dst, left, bits) || e.canFrameImmediate(op, dst, left, bits) {
				in.Dst, end = dst, pc+2
			}
		}
	}
	if !e.canRegisterImmediate(op, in.Dst, left, bits) && !e.canFrameImmediate(op, in.Dst, left, bits) {
		return 0, false
	}
	// ARM forwarding does not revive a literal overwritten by the original
	// arithmetic result. Keep amd64's existing placement while investigating
	// its observed hosted integer-loop regression.
	deadLiteral := end != pc+1 && e.f.Code[end].Dst == constant.Dst || e.isDeadTemp(pc, constant.Dst, 1) || e.overwrittenBeforeExit(end+1, constant.Dst)
	if (e.a.arch != "arm64" || constant.Dst != original) && constant.Dst != in.Dst && !deadLiteral {
		e.literal(constant)
	}
	// Only elide comparison result materialization when the condition code matches
	// the original instruction opcode expected by compareBranchFallthrough.
	skip := op == in.Op && end == pc+1 && e.canSkipCompareResult(pc+1, in.Dst)
	e.skipCompareResult, e.skipCompareSlot = skip, in.Dst
	savedPC := e.currentPC
	if end == pc+1 {
		e.currentPC = pc + 1
	} else {
		e.currentPC = -1
	}
	if !e.registerImmediate(op, in.Dst, left, bits) {
		e.frameImmediate(op, in.Dst, left, bits)
	}
	e.currentPC = savedPC
	e.skipCompareResult = false
	if end != pc+1 {
		if !e.isDeadTemp(pc+1, original, 1) && !e.overwrittenBeforeExit(end+1, original) {
			e.move(original, in.Dst)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, in.Dst)
		}
	}
	return end, true
}

// combineARM64Negate lowers (0 - x) directly to ARM64 NEG (SUB dst, zr, x)
// without materializing the zero literal.
func (e *functionEmitter) combineARM64Negate(pc int, constant, in slots.Instruction) (int, bool) {
	wide := in.Op == 0x7d
	right := e.frameRead(in.B)
	for _, s := range []slots.Slot{right, in.Dst} {
		if _, ok := e.floatRegisters[s]; ok {
			return 0, false
		}
		if _, ok := e.vectorRegisters[s]; ok {
			return 0, false
		}
	}
	end, original := pc+1, in.Dst
	dstSlot := in.Dst
	if pc+2 < e.codeLimit() && pc/256 == (pc+2)/256 {
		next := e.f.Code[pc+2]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == original {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if _, ok := e.floatRegisters[local]; !ok {
				if _, ok := e.vectorRegisters[local]; !ok {
					dstSlot, end = local, pc+2
				}
			}
		}
	}
	deadLiteral := end != pc+1 && e.f.Code[end].Dst == constant.Dst || e.isDeadTemp(pc, constant.Dst, 1) || e.overwrittenBeforeExit(end+1, constant.Dst)
	if constant.Dst != original && constant.Dst != dstSlot && !deadLiteral {
		e.literal(constant)
	}
	r, rok := e.readIntegerHome(right)
	if !rok {
		e.slotLoad(right, 0, false, wide)
		r = 9
	}
	d, dok := e.registers[dstSlot]
	out := d
	skipStore := dok
	if !dok {
		if end == pc+1 {
			if reg, ok := e.tryAllocDeadTemp(pc+1, dstSlot); ok {
				out = reg
				skipStore = true
			} else {
				e.killDeadTempSlot(dstSlot)
				out = 9
			}
		} else {
			e.killDeadTempSlot(dstSlot)
			out = 9
		}
	}
	// NEG dst, r == SUB dst, zr, r: 0x4b0003e0 | (r<<16) | dst.
	e.a.arm(wide, 0x4b0003e0|uint32(r)<<16|uint32(out))
	if !skipStore {
		e.frameRegister(dstSlot, 9, false, true)
	}
	if end != pc+1 {
		if !e.isDeadTemp(pc+1, original, 1) && !e.overwrittenBeforeExit(end+1, original) {
			e.move(original, dstSlot)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, dstSlot)
		}
	}
	return end, true
}

func x86ImmediateGroup(op uint32, bits uint64) (byte, bool) {
	wide, first := integerWide(op), uint32(0x6a)
	if wide {
		first = 0x7c
		if uint64(int64(int32(bits))) != bits {
			return 0, false
		}
	}
	switch op - first {
	case 0: // add
		return 0, true
	case 1: // sub
		return 5, true
	case 2: // mul
		return 8, true
	case 7: // and
		return 4, true
	case 8: // or
		return 1, true
	case 9: // xor
		return 6, true
	}
	return 0, false
}

func (e *functionEmitter) x86ArithmeticImmediate(op uint32, dst, left byte, bits uint64) bool {
	ext, ok := x86ImmediateGroup(op, bits)
	if !ok {
		return false
	}
	wide := integerWide(op)
	switch ext {
	case 8: // mul: the immediate form has a separate source and destination.
		rex := byte(0x40) | (dst>>3)<<2 | left>>3
		if wide {
			rex |= 8
		}
		if rex != 0x40 {
			e.a.bytes(rex)
		}
		e.a.bytes(0x69, 0xc0|(dst&7)<<3|left&7)
		e.a.word(uint32(bits))
		return true
	}
	if dst != left {
		e.registerMove(dst, left, wide)
	}
	rex := byte(0x40) | dst>>3
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		e.a.bytes(rex)
	}
	if int32(bits) >= -128 && int32(bits) <= 127 {
		e.a.bytes(0x83, 0xc0|ext<<3|dst&7, byte(bits))
	} else {
		e.a.bytes(0x81, 0xc0|ext<<3|dst&7)
		e.a.word(uint32(bits))
	}
	return true
}
