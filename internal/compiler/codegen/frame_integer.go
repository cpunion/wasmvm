package codegen

import "github.com/cpunion/wasmvm/internal/compiler/slots"

// Nonresident operands remain in the validated, execution-owned VM frame.
// x86 can read them directly without moving both inputs through RAX/RCX;
// arm64 loads only nonresident operands into scratch x9/x10 and writes resident
// destinations directly without bouncing through x9.
func (e *functionEmitter) frameIntegerForm(op uint32, left, right slots.Slot) (byte, bool) {
	if !e.unmetered || left == slots.NoSlot {
		return 0, false
	}
	if e.a.arch == "arm64" {
		if !armIntegerSupported(op, right) {
			return 0, false
		}
		left, right = e.frameRead(left), e.frameRead(right)
		for _, s := range []slots.Slot{left, right} {
			if s == slots.NoSlot {
				continue
			}
			if _, ok := e.floatRegisters[s]; ok {
				return 0, false
			}
			if _, ok := e.vectorRegisters[s]; ok {
				return 0, false
			}
		}
		return 1, integerWide(op)
	}
	if e.a.arch != "amd64" || right == slots.NoSlot {
		return 0, false
	}
	wide := integerWide(op)
	kind := op - 0x67
	if wide {
		kind = op - 0x79
	}
	opcode := x86IntegerBinaryOpcode(kind)
	if opcode == 0 {
		return 0, false
	}
	left, right = e.frameRead(left), e.frameRead(right)
	// A cached FP/vector word cannot be read through its stale frame backing.
	for _, s := range []slots.Slot{left, right} {
		if _, ok := e.floatRegisters[s]; ok {
			return 0, false
		}
		if _, ok := e.vectorRegisters[s]; ok {
			return 0, false
		}
	}
	return opcode, wide
}

func armIntegerUnary(op uint32) bool {
	return op == 0x67 || op == 0x68 || op == 0x79 || op == 0x7a ||
		op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4
}

func armIntegerSupported(op uint32, right slots.Slot) bool {
	if op >= 0x45 && op <= 0x5a {
		return op == 0x45 || op == 0x50 || right != slots.NoSlot
	}
	if armIntegerUnary(op) {
		return true
	}
	if right == slots.NoSlot || op < 0x67 || op > 0x8a {
		return false
	}
	kind := op - 0x67
	if integerWide(op) {
		kind = op - 0x79
	}
	return kind >= 3 && kind <= 5 || kind >= 10 && kind <= 17
}

func (e *functionEmitter) frameInteger(op uint32, dst, left, right slots.Slot) bool {
	opcode, wide := e.frameIntegerForm(op, left, right)
	if opcode == 0 {
		return false
	}
	if _, ok := e.floatRegisters[dst]; ok {
		return false
	}
	if _, ok := e.vectorRegisters[dst]; ok {
		return false
	}
	if e.a.arch == "arm64" {
		return e.armFrameInteger(op, dst, left, right, wide)
	}
	left, right = e.frameRead(left), e.frameRead(right)
	l, lok := e.registers[left]
	r, rok := e.registers[right]
	kind := op - 0x67
	if wide {
		kind = op - 0x79
	}
	d, dok := e.registers[dst]
	accumulator := d
	if !dok {
		accumulator = 0
	}
	// Commutative forms put a resident input first. Subtraction must retain
	// the right operand when it aliases the destination, until it is consumed.
	if rok && kind != 4 && (!lok || accumulator == r && l != r) {
		left, right, l, r, lok, rok = right, left, r, l, rok, lok
	}
	if kind == 4 && rok && accumulator == r && (!lok || l != r) {
		accumulator = 0
	}
	if lok {
		if accumulator != l {
			e.registerMove(accumulator, l, wide)
		}

	} else {
		e.x86FrameRead(0x8b, accumulator, left, wide)
	}
	if rok {
		e.x86RegisterBinary(opcode, accumulator, r, wide)

	} else {
		if opcode != 0xaf {
			opcode += 2 // reg <- r/m direction, rather than r/m <- reg.
		}
		e.x86FrameRead(opcode, accumulator, right, wide)
	}
	if !dok || accumulator != d {
		e.slotStore(dst, 0, false)
	}
	e.mixedIntegers++
	return true
}

func (e *functionEmitter) armFrameInteger(op uint32, dst, left, right slots.Slot, wide bool) bool {
	left, right = e.frameRead(left), e.frameRead(right)
	l, lok := e.readIntegerHome(left)
	if !lok {
		loadWide := wide
		if op == 0xa7 {
			loadWide = false
		}
		e.slotLoad(left, 0, false, loadWide)
		l = 9
	}
	var r byte
	unary := op == 0x45 || op == 0x50 || armIntegerUnary(op)
	if !unary {
		var rok bool
		r, rok = e.readIntegerHome(right)
		if !rok {
			e.slotLoad(right, 1, false, wide)
			r = 10
		}
	}
	d, dok := e.registers[dst]
	out := d
	skipStore := dok
	if !dok {
		if !e.skipCompareResult {
			if reg, ok := e.tryAllocDeadTemp(e.currentPC, dst); ok {
				out = reg
				skipStore = true
			} else {
				e.killDeadTempSlot(dst)
				out = 9
			}
		} else {
			e.killDeadTempSlot(dst)
			out = 9
		}
	}
	if op >= 0x45 && op <= 0x5a {
		e.registerCompare(out, l, r, op)
	} else if armIntegerUnary(op) {
		if op == 0xad && e.isSlotZeroExt32(left) {
			if out != l {
				e.a.word(0xaa0003e0 | uint32(l)<<16 | uint32(out)) // mov xD, xL
			}
		} else {
			e.armEmitUnary(op, out, l, wide)
		}
	} else {
		e.armEmitBinary(op, out, l, r, wide)
	}
	if !skipStore && dst != slots.NoSlot && !e.skipCompareResult {
		e.frameRegister(dst, 9, false, true)
	}
	e.mixedIntegers++
	return true
}

func (e *functionEmitter) canFrameImmediate(op uint32, dst, left slots.Slot, value uint64) bool {
	if !e.unmetered || e.a.arch != "arm64" || left == slots.NoSlot || dst == slots.NoSlot {
		return false
	}
	left = e.frameRead(left)
	for _, s := range []slots.Slot{left, dst} {
		if _, ok := e.floatRegisters[s]; ok {
			return false
		}
		if _, ok := e.vectorRegisters[s]; ok {
			return false
		}
	}
	if op >= 0x46 && op <= 0x5a && op != 0x50 {
		_, ok := comparisonImmediate("arm64", integerWide(op), value)
		return ok
	}
	if canRegisterDivRemImmediate("arm64", op, value) {
		return true
	}
	_, ok := armRegisterImmediate(op, 9, 9, value)
	return ok
}

func (e *functionEmitter) frameImmediate(op uint32, dst, left slots.Slot, value uint64) bool {
	if !e.canFrameImmediate(op, dst, left, value) {
		return false
	}
	left = e.frameRead(left)
	compare := op >= 0x46 && op <= 0x5a && op != 0x50
	divRem := !compare && canRegisterDivRemImmediate("arm64", op, value)
	if divRem {
		e.flushDeadTempReg(11)
	}
	l, lok := e.readIntegerHome(left)
	if !lok {
		e.slotLoad(left, 0, false, integerWide(op))
		l = 9
	}
	d, dok := e.registers[dst]
	out := d
	skipStore := dok
	if !dok {
		if !e.skipCompareResult && !divRem {
			if reg, ok := e.tryAllocDeadTemp(e.currentPC, dst); ok {
				out = reg
				skipStore = true
			} else {
				e.killDeadTempSlot(dst)
				out = 9
			}
		} else {
			e.killDeadTempSlot(dst)
			out = 9
		}
	}
	if compare {
		e.registerCompareImmediateFlags(l, op, value)
		e.emitCompareResult(out, op)
	} else if divRem {
		e.emitRegisterDivRemImmediate(op, out, l, value)
	} else {
		word, _ := armRegisterImmediate(op, out, l, value)
		e.a.word(word)
	}
	if !skipStore && !e.skipCompareResult {
		e.frameRegister(dst, 9, false, true)
	}
	e.mixedIntegers++
	return true
}

func (e *functionEmitter) x86FrameRead(opcode, reg byte, slot slots.Slot, wide bool) {
	rex := byte(0x40) | (reg>>3)<<2
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		e.a.bytes(rex)
	}
	if opcode == 0xaf {
		e.a.bytes(0x0f)
	}
	e.a.bytes(opcode, 0x86|(reg&7)<<3)
	e.a.word(uint32(slot) * 16)
}
