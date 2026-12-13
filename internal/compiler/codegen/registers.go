package codegen

import (
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

// Assign fixed registers to the most frequently referenced scalar slots. The
// assignment is identical at every CFG edge and continuation. This first local
// allocator needs neither edge shuffles nor speculative liveness assumptions.
// Operands, integer-core scratch, the frame base and context are excluded.
func (e *functionEmitter) prepareRegisters(plans ...map[int]memoryRegion) {
	var regions map[int]memoryRegion
	if len(plans) != 0 {
		regions = plans[0]
	}
	e.allocateRegisters(Config{}, regions)
}

var (
	amd64IntRegisterPool       = [...]byte{3, 12, 13, 14, 15, 9, 10, 11}
	amd64IntMemoryRegisterPool = [...]byte{3, 12, 13, 14, 15, 9}
	arm64IntRegisterPool       = [...]byte{19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 1, 2, 3, 4, 5, 6, 7, 8}
)

// Mutable slots and leaf expressions share the target inventory. Planned
// immutable constants and runtime metadata reserve disjoint ARM caller registers.
func (e *functionEmitter) integerRegisterPool() []byte {
	var base []byte
	if e.a.arch == "arm64" {
		if e.fastLeaf {
			if len(e.f.Slots) > 10 {
				// High-pressure loop leaves preserve x1..x8 for constants/runtime
				// metadata and unlock x26..x28 (full 21 GPRs), saving used regs on sp.
				n := 0
				if e.fastLeafPlanned {
					n += copy(e.intPoolBuf[n:], e.fastLeafSavedGPRs)
				} else {
					n += copy(e.intPoolBuf[n:], arm64FastLeafLargeIntPool[:10])
				}
				n += copy(e.intPoolBuf[n:], e.leafExtraRegs)
				n += copy(e.intPoolBuf[n:], arm64FastLeafLargeIntPool[10:])
				base = e.intPoolBuf[:n:n]
			} else {
				// Small leaves use caller-saved regs first for zero stack spills.
				n := copy(e.intPoolBuf[:], arm64FastLeafSmallIntPool[:8])
				n += copy(e.intPoolBuf[n:], e.leafExtraRegs)
				if e.fastLeafPlanned {
					n += copy(e.intPoolBuf[n:], e.fastLeafSavedGPRs)
				} else {
					n += copy(e.intPoolBuf[n:], arm64FastLeafSmallIntPool[8:])
				}
				base = e.intPoolBuf[:n:n]
			}
		} else {
			if e.calleeSavedPlanned {
				n := copy(e.intPoolBuf[:], e.calleeSavedGPRs)
				n += copy(e.intPoolBuf[n:], arm64IntRegisterPool[7:])
				if len(e.leafExtraRegs) != 0 {
					n += copy(e.intPoolBuf[n:], e.leafExtraRegs)
				}
				base = e.intPoolBuf[:n:n]
			} else if len(e.leafExtraRegs) != 0 {
				n := copy(e.intPoolBuf[:], arm64IntRegisterPool[:])
				n += copy(e.intPoolBuf[n:], e.leafExtraRegs)
				base = e.intPoolBuf[:n:n]
			} else {
				base = arm64IntRegisterPool[:len(arm64IntRegisterPool):len(arm64IntRegisterPool)]
			}
		}
	} else if e.usesMemory {
		if len(e.leafExtraRegs) != 0 {
			n := copy(e.intPoolBuf[:], amd64IntMemoryRegisterPool[:])
			n += copy(e.intPoolBuf[n:], e.leafExtraRegs)
			base = e.intPoolBuf[:n:n]
		} else {
			base = amd64IntMemoryRegisterPool[:len(amd64IntMemoryRegisterPool):len(amd64IntMemoryRegisterPool)]
		}
	} else {
		base = amd64IntRegisterPool[:len(amd64IntRegisterPool):len(amd64IntRegisterPool)]
	}
	if (!e.frameRegisters || e.leafCallRegisters) && len(e.constantRegisters) == 0 && len(e.runtimeRegisters) == 0 && len(e.heapCaches) == 0 {
		return base
	}
	var used [32]bool
	if e.frameRegisters && !e.leafCallRegisters && !(e.fastLeaf && len(e.f.Slots) > 10) {
		used[e.callReg(callUsed)], used[e.callReg(callDepth)] = true, true
		used[e.callReg(callTop)] = true
	}
	for _, r := range e.constantRegisters {
		used[r] = true
	}
	for _, r := range e.runtimeRegisters {
		used[r] = true
	}
	for _, cache := range e.heapCaches {
		used[cache.key], used[cache.address] = true, true
	}
	n := 0
	for _, r := range base {
		if !used[r] {
			e.intPoolBuf[n] = r
			n++
		}
	}
	return e.intPoolBuf[:n:n]
}

func (e *functionEmitter) spareCallerRegisters() []byte {
	var used [32]bool
	for _, r := range e.registers {
		used[r] = true
	}
	for _, r := range e.constantRegisters {
		used[r] = true
	}
	for _, r := range e.runtimeRegisters {
		used[r] = true
	}
	for _, cache := range e.heapCaches {
		used[cache.key], used[cache.address] = true, true
	}
	var free []byte
	for r := byte(1); r <= 8; r++ {
		if !used[r] {
			free = append(free, r)
		}
	}
	return free
}

func (e *functionEmitter) operandRegister(reg byte) byte {
	if e.a.arch == "arm64" {
		return reg + 9
	}
	return reg
}

func (e *functionEmitter) registerMove(dst, src byte, wide bool) {
	if dst == src && wide {
		return
	}
	if e.a.arch == "amd64" {
		rex := byte(0x40) | (src>>3)<<2 | dst>>3
		if wide {
			rex |= 8
		}
		if rex != 0x40 {
			e.a.bytes(rex)
		}
		e.a.bytes(0x89, 0xc0|(src&7)<<3|dst&7)
	} else {
		e.a.arm(wide, 0x2a0003e0|uint32(src)<<16|uint32(dst))
	}
}

func (e *functionEmitter) spillRegisters() {
	e.spillRegisterSlots(e.registerSlots)
}

func (e *functionEmitter) spillRegisterSlots(slots []slots.Slot) {
	registers, floats := e.registers, e.floatRegisters
	e.registers, e.floatRegisters = nil, nil
	// Stable order makes emitted code independent of Go map iteration order.
	for _, s := range slots {
		if r, ok := e.vectorRegisters[s]; ok {
			e.vectorMemory(s, r, true)
			continue
		}
		if r, ok := registers[s]; ok {
			e.frameRegister(s, r, false, true)
		} else {
			e.frameRegister(s, floats[s], true, true)
		}
	}
	e.registers, e.floatRegisters = registers, floats
}

// Common integer operations can name the allocated registers directly. The
// remaining instructions retain the tested constrained-register lowering.
func (e *functionEmitter) canRegisterInteger(op uint32, dst, left, right slots.Slot) bool {
	left, right = e.frameRead(left), e.frameRead(right)
	d, dok := e.registers[dst]
	l, lok := e.registers[left]
	r, rok := e.registers[right]
	if !dok || !lok {
		return false
	}
	if op >= 0x45 && op <= 0x5a {
		return rok || op == 0x45 || op == 0x50
	}
	if e.a.arch == "arm64" && armIntegerUnary(op) || e.a.arch == "amd64" && x86IntegerUnary(op) {
		return true
	}
	if !rok || op < 0x67 || op > 0x8a {
		return false
	}
	kind := op - 0x67
	if integerWide(op) {
		kind = op - 0x79
	}
	return (kind >= 3 && kind <= 5 || kind >= 10 && kind <= 17) && (e.a.arch == "arm64" || kind != 4 || d != r || d == l)
}

func (e *functionEmitter) armEmitUnary(op uint32, d, l byte, wide bool) {
	a := e.a
	switch op {
	case 0x67, 0x79:
		a.arm(wide, 0x5ac01000|uint32(l)<<5|uint32(d)) // clz
	case 0x68, 0x7a:
		a.arm(wide, 0x5ac00000|uint32(l)<<5|uint32(d)) // rbit
		a.arm(wide, 0x5ac01000|uint32(d)<<5|uint32(d)) // clz
	case 0xa7, 0xad:
		a.word(0x2a0003e0 | uint32(l)<<16 | uint32(d)) // mov wD, wL (zero-extends)
	case 0xac, 0xc4:
		a.word(0x93407c00 | uint32(l)<<5 | uint32(d)) // sxtw xD, wL
	case 0xc0:
		a.word(0x13001c00 | uint32(l)<<5 | uint32(d)) // sxtb wD, wL
	case 0xc1:
		a.word(0x13003c00 | uint32(l)<<5 | uint32(d)) // sxth wD, wL
	case 0xc2:
		a.word(0x93401c00 | uint32(l)<<5 | uint32(d)) // sxtb xD, wL
	case 0xc3:
		a.word(0x93403c00 | uint32(l)<<5 | uint32(d)) // sxth xD, wL
	}
}

func (e *functionEmitter) armEmitBinary(op uint32, d, l, r byte, wide bool) bool {
	kind := op - 0x67
	if wide {
		kind = op - 0x79
	}
	a := e.a
	var ins uint32
	switch kind {
	case 3:
		ins = 0x0b000000 // add
	case 4:
		ins = 0x4b000000 // sub
	case 5:
		ins = 0x1b007c00 // mul
	case 10:
		ins = 0x0a000000 // and
	case 11:
		ins = 0x2a000000 // orr
	case 12:
		ins = 0x4a000000 // eor
	case 13:
		ins = 0x1ac02000 // lslv
	case 14:
		ins = 0x1ac02800 // asrv
	case 15:
		ins = 0x1ac02400 // lsrv
	case 16: // rotl uses a scratch count; never destroys a cached operand.
		a.arm(wide, 0x4b0003ea|uint32(r)<<16)
		r = 10
		ins = 0x1ac02c00
	case 17:
		ins = 0x1ac02c00 // rorv
	default:
		return false
	}
	a.arm(wide, ins|uint32(r)<<16|uint32(l)<<5|uint32(d))
	return true
}

func (e *functionEmitter) registerInteger(op uint32, dst, left, right slots.Slot) bool {
	left, right = e.frameRead(left), e.frameRead(right)
	if !e.canRegisterInteger(op, dst, left, right) {
		return false
	}
	d, l, r := e.registers[dst], e.registers[left], e.registers[right]
	if op >= 0x45 && op <= 0x5a {
		e.registerCompare(d, l, r, op)
		return true
	}
	wide := integerWide(op)
	if e.a.arch == "arm64" {
		if armIntegerUnary(op) {
			if op == 0xad && e.isSlotZeroExt32(left) {
				if d != l {
					e.a.word(0xaa0003e0 | uint32(l)<<16 | uint32(d)) // mov xD, xL
				}
				return true
			}
			e.armEmitUnary(op, d, l, wide)
			return true
		}
		return e.armEmitBinary(op, d, l, r, wide)
	}
	if x86IntegerUnary(op) {
		e.x86EmitUnary(op, d, l)
		return true
	}
	kind := op - 0x67
	if wide {
		kind = op - 0x79
	}
	a := e.a
	// Commutative operations can start with either operand. Variable shifts
	// capture their count in CL before replacing an aliased destination.
	// Right-aliased subtraction retains the constrained-register fallback.
	if d == r && d != l && kind < 13 {
		l, r = r, l
	}
	if kind >= 13 && kind <= 17 {
		e.registerMove(1, r, false) // Variable shifts and rotates use CL.
		e.registerMove(d, l, wide)
		rex := byte(0x40) | d>>3
		if wide {
			rex |= 8
		}
		if rex != 0x40 {
			a.bytes(rex)
		}
		ext := [...]byte{4, 7, 5, 0, 1}[kind-13]
		a.bytes(0xd3, 0xc0|ext<<3|d&7)
		return true
	}
	opcode := x86IntegerBinaryOpcode(kind)
	if opcode == 0 {
		return false
	}
	// Every arithmetic/logical operation below writes its complete destination.
	// A 32-bit result already clears the upper half, so no self-copy is needed.
	if d != l {
		e.registerMove(d, l, wide)
	}
	e.x86RegisterBinary(opcode, d, r, wide)
	return true
}

func x86IntegerUnary(op uint32) bool {
	return op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4
}

func (e *functionEmitter) x86EmitUnary(op uint32, d, l byte) {
	a := e.a
	switch op {
	case 0xa7, 0xad:
		e.registerMove(d, l, false) // mov r32d, r32l (zero-extends to 64 bits)
	case 0xac, 0xc4:
		a.bytes(0x48|(d>>3)<<2|l>>3, 0x63, 0xc0|(d&7)<<3|l&7) // movsxd r64d, r32l
	case 0xc0, 0xc2:
		rex := byte(0x40) | (d>>3)<<2 | l>>3
		if op == 0xc2 {
			rex |= 8
		}
		if rex != 0x40 || l >= 4 {
			a.bytes(rex)
		}
		a.bytes(0x0f, 0xbe, 0xc0|(d&7)<<3|l&7) // movsx r{32,64}d, r8l
	case 0xc1, 0xc3:
		rex := byte(0x40) | (d>>3)<<2 | l>>3
		if op == 0xc3 {
			rex |= 8
		}
		if rex != 0x40 {
			a.bytes(rex)
		}
		a.bytes(0x0f, 0xbf, 0xc0|(d&7)<<3|l&7) // movsx r{32,64}d, r16l
	}
}

func x86IntegerBinaryOpcode(kind uint32) byte {
	switch kind {
	case 3:
		return 0x01
	case 4:
		return 0x29
	case 5:
		return 0xaf
	case 10:
		return 0x21
	case 11:
		return 0x09
	case 12:
		return 0x31
	}
	return 0
}

func (e *functionEmitter) x86RegisterBinary(opcode byte, d, r byte, wide bool) {
	src, dest := r, d
	if opcode == 0xaf {
		src, dest = d, r
	}
	rex := byte(0x40) | (src>>3)<<2 | dest>>3
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		e.a.bytes(rex)
	}
	if opcode == 0xaf {
		e.a.bytes(0x0f)
	}
	e.a.bytes(opcode, 0xc0|(src&7)<<3|dest&7)
}

// Immediate shift selection is valid only along a proven constant fallthrough.
// The original slot PC keeps the generic instruction for independent entry.
func (e *functionEmitter) canRegisterImmediate(op uint32, dst, left slots.Slot, value uint64) bool {
	left = e.frameRead(left)
	d, dok := e.registers[dst]
	l, lok := e.registers[left]
	if !dok || !lok {
		return false
	}
	if op >= 0x46 && op <= 0x5a && op != 0x50 {
		_, ok := comparisonImmediate(e.a.arch, integerWide(op), value)
		return ok
	}
	if canRegisterDivRemImmediate(e.a.arch, op, value) {
		return true
	}
	if e.a.arch == "arm64" {
		_, ok := armRegisterImmediate(op, d, l, value)
		return ok
	}
	if _, ok := x86MultiplyShift(op, value); ok {
		return true
	}
	_, arithmetic := x86ImmediateGroup(op, value)
	return op >= 0x74 && op <= 0x78 || op >= 0x86 && op <= 0x8a || arithmetic
}

// Encode an ARM64 logical bitmask immediate (N:immr:imms in bits [22:10]).
func armLogicalImmediate(val uint64, wide bool) (uint32, bool) {
	size := uint(64)
	allOnes := ^uint64(0)
	if !wide {
		size = 32
		allOnes = 0xffffffff
		val &= allOnes
	}
	if val == 0 || val == allOnes {
		return 0, false
	}
	for size > 2 {
		half := size / 2
		mask := (uint64(1) << half) - 1
		if (val & mask) != ((val >> half) & mask) {
			break
		}
		size = half
		val &= mask
	}
	mask := ^uint64(0)
	if size < 64 {
		mask = (uint64(1) << size) - 1
	}
	var ones, rot uint
	if val&1 == 0 {
		tz := uint(bits.TrailingZeros64(val))
		shifted := val >> tz
		if shifted&(shifted+1) != 0 {
			return 0, false
		}
		ones = uint(bits.Len64(shifted))
		rot = (size - tz) % size
	} else {
		inv := (^val) & mask
		tz := uint(bits.TrailingZeros64(inv))
		shifted := inv >> tz
		if shifted&(shifted+1) != 0 {
			return 0, false
		}
		zeros := uint(bits.Len64(shifted))
		ones = size - zeros
		rot = (ones - tz) % size
	}
	var nBit, imms uint32
	if size == 64 {
		nBit = 1
		imms = uint32(ones - 1)
	} else {
		imms = uint32((^(size*2 - 1) & 0x3f) | (ones - 1))
	}
	return nBit<<22 | uint32(rot)<<16 | imms<<10, true
}

// Share immediate eligibility and encoding between standalone selection and
// constant-pair fusion. The latter must never discard a literal on a fallback.
func armRegisterImmediate(op uint32, dst, left byte, value uint64) (uint32, bool) {
	wide := integerWide(op)
	if !wide {
		value = uint64(uint32(value))
	}
	if (op == 0x6c || op == 0x7e) && value != 0 && value&(value-1) == 0 {
		shift := uint32(0x74)
		if wide {
			shift = 0x86
		}
		return armRegisterImmediate(shift, dst, left, uint64(bits.TrailingZeros64(value)))
	}
	ins, ok := uint32(0), false
	switch op {
	case 0x6a, 0x7c, 0x6b, 0x7d:
		neg := -value
		if !wide {
			neg = uint64(uint32(neg))
		}
		sub := op == 0x6b || op == 0x7d
		if value < 4096 {
			ins, ok = 0x11000000|uint32(value)<<10, true
		} else if value&4095 == 0 && value>>12 < 4096 {
			ins, ok = 0x11400000|uint32(value>>12)<<10, true
		} else if neg < 4096 {
			ins, ok, sub = 0x11000000|uint32(neg)<<10, true, !sub
		} else if neg&4095 == 0 && neg>>12 < 4096 {
			ins, ok, sub = 0x11400000|uint32(neg>>12)<<10, true, !sub
		}
		if ok && sub {
			ins |= 1 << 30
		}
	case 0x71, 0x83, 0x72, 0x84, 0x73, 0x85:
		if (op == 0x73 || op == 0x85) && (!wide && uint32(value) == ^uint32(0) || wide && value == ^uint64(0)) {
			// xor with -1 -> MVN d, l (ORN d, zr, l).
			word := uint32(0x2a2003e0) | uint32(left)<<16 | uint32(dst)
			if wide {
				word |= 1 << 31
			}
			return word, true
		}
		if imm, valid := armLogicalImmediate(value, wide); valid {
			base := uint32(0x12000000) // and
			if op == 0x72 || op == 0x84 {
				base = 0x32000000 // orr
			} else if op == 0x73 || op == 0x85 {
				base = 0x52000000 // eor
			}
			ins, ok = base|imm, true
		}
	case 0x6c, 0x7e:
		if value > 2 && (value-1)&(value-2) == 0 {
			ins, ok = 0x0b000000|uint32(left)<<16|uint32(bits.TrailingZeros64(value-1))<<10, true
		}
	}
	if ok {
		if wide {
			ins |= 1 << 31
		}
		return ins | uint32(left)<<5 | uint32(dst), true
	}
	if !(op >= 0x74 && op <= 0x78 || op >= 0x86 && op <= 0x8a) {
		return 0, false
	}
	first, width := uint32(0x74), uint32(32)
	if wide {
		first, width = 0x86, 64
	}
	kind, count := op-first, uint32(value)&(width-1)
	var word uint32
	if kind >= 3 {
		if kind == 3 {
			count = (width - count) & (width - 1)
		}
		word = 0x13800000 | uint32(left)<<16 | count<<10
	} else {
		immr, imms := count, width-1
		word = 0x53000000
		if kind == 0 {
			immr, imms = (width-count)&(width-1), width-1-count
		} else if kind == 1 {
			word = 0x13000000
		}
		word |= immr<<16 | imms<<10
	}
	if wide {
		word |= 1<<31 | 1<<22
	}
	return word | uint32(left)<<5 | uint32(dst), true
}

func (e *functionEmitter) registerImmediate(op uint32, dst, left slots.Slot, value uint64) bool {
	left = e.frameRead(left)
	d, dok := e.registers[dst]
	l, lok := e.registers[left]
	if !dok || !lok {
		return false
	}
	if op >= 0x46 && op <= 0x5a && op != 0x50 {
		if !e.registerCompareImmediateFlags(l, op, value) {
			return false
		}
		e.emitCompareResult(d, op)
		return true
	}
	if canRegisterDivRemImmediate(e.a.arch, op, value) {
		e.emitRegisterDivRemImmediate(op, d, l, value)
		return true
	}
	if e.a.arch == "arm64" {
		word, ok := armRegisterImmediate(op, d, l, value)
		if ok {
			e.a.word(word)
		}
		return ok
	}
	if count, ok := x86MultiplyShift(op, value); ok {
		shift := uint32(0x74)
		if integerWide(op) {
			shift = 0x86
		}
		return e.registerImmediate(shift, dst, left, count)
	}
	if e.x86ArithmeticImmediate(op, d, l, value) {
		return true
	}
	wide := integerWide(op)
	if !wide {
		value = uint64(uint32(value))
	}
	if !(op >= 0x74 && op <= 0x78 || op >= 0x86 && op <= 0x8a) {
		return false
	}
	first, width := uint32(0x74), uint32(32)
	if wide {
		first, width = 0x86, 64
	}
	kind, count := op-first, uint32(value)&(width-1)
	if d != l || count == 0 {
		// A zero-count shift may retain high bits; the copy canonicalizes i32.
		e.registerMove(d, l, wide)
	}
	if count == 0 {
		return true
	}
	rex := byte(0x40) | d>>3
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		e.a.bytes(rex)
	}
	ext := [...]byte{4, 7, 5, 0, 1}[kind]
	e.a.bytes(0xc1, 0xc0|ext<<3|d&7, byte(count))
	return true
}

func (e *functionEmitter) registerCompare(dst, left, right byte, op uint32) {
	e.registerCompareFlags(left, right, op)
	e.emitCompareResult(dst, op)
}

func (e *functionEmitter) emitCompareResult(dst byte, op uint32) {
	if e.skipCompareResult {
		e.skippedCompare = pollCompare{active: true, slot: e.skipCompareSlot, op: op}
		return
	}
	a := e.a
	if a.arch == "arm64" {
		cc := uint32(armIntegerCondition(op))
		a.word(0x1a9f07e0 | ((cc ^ 1) << 12) | uint32(dst))
		return
	}
	cc := x86IntegerCondition(op)
	// REX selects low byte registers, including r12b-r15b, rather than AH-DH.
	a.bytes(0x40|dst>>3, 0x0f, 0x90+cc, 0xc0|dst&7)
	a.bytes(0x40|(dst>>3)<<2|dst>>3, 0x0f, 0xb6, 0xc0|(dst&7)<<3|dst&7)
}

func (e *functionEmitter) registerCompareFlags(left, right byte, op uint32) {
	if op == 0x45 || op == 0x50 {
		e.registerCompareImmediateFlags(left, op, 0)
		return
	}
	a := e.a
	wide := integerWide(op)
	if a.arch == "arm64" {
		a.arm(wide, 0x6b00001f|uint32(right)<<16|uint32(left)<<5)
		return
	}
	rex := byte(0x40) | left>>3 | (right>>3)<<2
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		a.bytes(rex)
	}
	a.bytes(0x39, 0xc0|(right&7)<<3|left&7)
}

// The same eligibility result is used before deleting a literal and while
// emitting the comparison. ARM64 returns its complete CMP/CMN immediate opcode
// word (excluding wide bit and Rn); x86 returns the sign-extended imm32 value.
func comparisonImmediate(arch string, wide bool, value uint64) (uint64, bool) {
	if !wide {
		value = uint64(uint32(value))
	}
	if arch == "arm64" {
		if value < 4096 {
			return 0x7100001f | value<<10, true
		}
		if value&4095 == 0 && value>>12 < 4096 {
			return 0x7140001f | value>>12<<10, true
		}
		neg := -value
		if !wide {
			neg = uint64(uint32(neg))
		}
		if neg < 4096 {
			return 0x3100001f | neg<<10, true
		}
		if neg&4095 == 0 && neg>>12 < 4096 {
			return 0x3140001f | neg>>12<<10, true
		}
		return 0, false
	}
	return value, !wide || uint64(int64(int32(value))) == value
}

func (e *functionEmitter) registerCompareImmediateFlags(left byte, op uint32, value uint64) bool {
	wide := integerWide(op)
	bits, ok := comparisonImmediate(e.a.arch, wide, value)
	if !ok {
		return false
	}
	if e.a.arch == "arm64" {
		e.a.arm(wide, uint32(bits)|uint32(left)<<5)
		return true
	}
	rex := byte(0x40) | left>>3
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		e.a.bytes(rex)
	}
	if int32(bits) == int32(int8(bits)) {
		e.a.bytes(0x83, 0xf8|left&7, byte(bits))
	} else {
		e.a.bytes(0x81, 0xf8|left&7)
		e.a.word(uint32(bits))
	}
	return true
}

func x86IntegerCondition(op uint32) byte {
	index := op - 0x45
	if integerWide(op) {
		index = op - 0x50
	}
	return [...]byte{4, 4, 5, 12, 2, 15, 7, 14, 6, 13, 3}[index]
}

func armIntegerCondition(op uint32) byte {
	index := op - 0x45
	if integerWide(op) {
		index = op - 0x50
	}
	return [...]byte{0, 0, 1, 11, 3, 12, 8, 13, 9, 10, 2}[index]
}

// Modular multiplication by a single set bit is an immediate shift. Select
// it before generic IMUL, including constants outside sign-extended imm32.
func x86MultiplyShift(op uint32, value uint64) (uint64, bool) {
	if op != 0x6c && op != 0x7e {
		return 0, false
	}
	if !integerWide(op) {
		value = uint64(uint32(value))
	}
	if value == 0 || value&(value-1) != 0 {
		return 0, false
	}
	return uint64(bits.TrailingZeros64(value)), true
}

func isDivRemOp(op uint32) bool {
	return op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82
}

func divRemKind(op uint32) (wide, signed, rem bool) {
	wide = integerWide(op)
	kind := op - 0x6d
	if wide {
		kind = op - 0x7f
	}
	return wide, kind == 0 || kind == 2, kind >= 2
}

// u32DivMagic returns a 32-bit unsigned magic multiplier and shift such that
// (uint64(x)*uint64(magic))>>(32+shift) == x/d for every uint32 x.
func u32DivMagic(d uint32) (uint32, uint32, bool) {
	if d < 3 || d&(d-1) == 0 {
		return 0, 0, false
	}
	s := uint32(bits.Len32(d) - 1)
	twoPow := uint64(1) << (32 + s)
	m := (twoPow + uint64(d) - 1) / uint64(d)
	if m >= 1<<32 {
		return 0, 0, false
	}
	// Because error q*e + r*m is monotonically non-decreasing in q and r,
	// checking the largest x with x%d == d-1 and MaxUint32 is exact for all uint32.
	xa := ((uint64(1)<<32)/uint64(d))*uint64(d) - 1
	const xb = uint64(0xffffffff)
	if (xa*m)>>(32+s) != xa/uint64(d) || (xb*m)>>(32+s) != xb/uint64(d) {
		return 0, 0, false
	}
	return uint32(m), s, true
}

func canRegisterDivRemImmediate(arch string, op uint32, value uint64) bool {
	if !isDivRemOp(op) {
		return false
	}
	wide, signed, rem := divRemKind(op)
	width := uint32(32)
	negOne := uint64(0xffffffff)
	if wide {
		width = 64
		negOne = ^uint64(0)
	} else {
		value = uint64(uint32(value))
	}
	if value == 0 || signed && !rem && value == negOne {
		return false
	}
	if arch == "arm64" {
		return true
	}
	if arch != "amd64" {
		return false
	}
	if value == 1 || signed && rem && value == negOne {
		return true
	}
	if value&(value-1) == 0 {
		k := uint32(bits.TrailingZeros64(value))
		if !signed {
			return true
		}
		if k < width-1 {
			return !rem || k <= 31
		}
	}
	return false
}

// emitRegisterDivRemImmediate lowers non-trapping constant integer division and
// remainder directly into register instructions without zero/overflow traps.
// Callers must verify canRegisterDivRemImmediate first. On arm64 scratch x10/x11
// are used (preserving l even when l == 9); on amd64 scratch rax/rcx are used.
func (e *functionEmitter) emitRegisterDivRemImmediate(op uint32, d, l byte, value uint64) {
	wide, signed, rem := divRemKind(op)
	width := uint32(32)
	negOne := uint64(0xffffffff)
	if wide {
		width = 64
		negOne = ^uint64(0)
	} else {
		value = uint64(uint32(value))
	}
	a := e.a
	if value == 1 {
		if rem {
			if a.arch == "arm64" {
				a.arm(wide, 0x52800000|uint32(d))
			} else {
				a.xconst(d, 0)
			}
		} else {
			e.registerMove(d, l, wide)
		}
		return
	}
	if signed && rem && value == negOne {
		if a.arch == "arm64" {
			a.arm(wide, 0x52800000|uint32(d))
		} else {
			a.xconst(d, 0)
		}
		return
	}
	if a.arch == "arm64" {
		if value&(value-1) == 0 {
			k := uint32(bits.TrailingZeros64(value))
			if !signed {
				if !rem {
					shiftOp := uint32(0x76)
					if wide {
						shiftOp = 0x88
					}
					w, _ := armRegisterImmediate(shiftOp, d, l, uint64(k))
					a.word(w)
				} else {
					andOp := uint32(0x71)
					if wide {
						andOp = 0x83
					}
					w, _ := armRegisterImmediate(andOp, d, l, value-1)
					a.word(w)
				}
				return
			}
			if k < width-1 {
				sarOp, andOp := uint32(0x75), uint32(0x71)
				if wide {
					sarOp, andOp = 0x87, 0x83
				}
				if k == 1 {
					if !rem {
						a.arm(wide, 0x0b400000|uint32(l)<<16|(width-1)<<10|uint32(l)<<5|uint32(d))
						w, _ := armRegisterImmediate(sarOp, d, d, 1)
						a.word(w)
					} else {
						a.arm(wide, 0x0b400000|uint32(l)<<16|(width-1)<<10|uint32(l)<<5|10)
						w, _ := armRegisterImmediate(andOp, 10, 10, ^uint64(1))
						a.word(w)
						a.arm(wide, 0x4b000000|10<<16|uint32(l)<<5|uint32(d))
					}
					return
				}
				w1, _ := armRegisterImmediate(sarOp, 10, l, uint64(width-1))
				a.word(w1)
				a.arm(wide, 0x0b400000|10<<16|(width-k)<<10|uint32(l)<<5|10)
				if !rem {
					w2, _ := armRegisterImmediate(sarOp, d, 10, uint64(k))
					a.word(w2)
				} else {
					mask := ^((uint64(1) << k) - 1)
					w2, _ := armRegisterImmediate(andOp, 10, 10, mask)
					a.word(w2)
					a.arm(wide, 0x4b000000|10<<16|uint32(l)<<5|uint32(d))
				}
				return
			}
		}
		if !wide && !signed {
			if magic, shift, ok := u32DivMagic(uint32(value)); ok {
				a.aconst(10, uint64(magic), false)
				a.word(0x9ba07c00 | uint32(l)<<16 | 10<<5 | 10) // umull x10, w10, wL
				if !rem {
					a.word(0xd340fc00 | (32+shift)<<16 | 10<<5 | uint32(d)) // lsr xD, x10, #(32+shift)
				} else {
					a.word(0xd340fc00 | (32+shift)<<16 | 10<<5 | 10) // lsr x10, x10, #(32+shift)
					a.aconst(11, value, false)
					a.word(0x1b008000 | 11<<16 | uint32(l)<<10 | 10<<5 | uint32(d)) // msub wD, w10, w11, wL
				}
				return
			}
		}
		a.aconst(10, value, wide)
		divIns := uint32(0x1ac00800) // udiv
		if signed {
			divIns = 0x1ac00c00 // sdiv
		}
		if !rem {
			a.arm(wide, divIns|10<<16|uint32(l)<<5|uint32(d))
		} else {
			a.arm(wide, divIns|10<<16|uint32(l)<<5|11)
			a.arm(wide, 0x1b008000|10<<16|uint32(l)<<10|11<<5|uint32(d)) // msub d, 11, 10, l
		}
		return
	}
	// amd64 power-of-two strength reduction.
	k := uint32(bits.TrailingZeros64(value))
	if !signed {
		if !rem {
			if d != l {
				e.registerMove(d, l, wide)
			}
			rex := byte(0x40) | d>>3
			if wide {
				rex |= 8
			}
			if rex != 0x40 {
				a.bytes(rex)
			}
			a.bytes(0xc1, 0xe8|d&7, byte(k)) // shr d, k
			return
		}
		if !wide || value-1 <= 0x7fffffff {
			andOp := uint32(0x71)
			if wide {
				andOp = 0x83
			}
			e.x86ArithmeticImmediate(andOp, d, l, value-1)
			return
		}
		if k == 32 {
			e.registerMove(d, l, false) // mov r32d, r32l zero-extends low 32 bits
			return
		}
		a.xconst(0, value-1)
		if d != l {
			e.registerMove(d, l, true)
		}
		e.x86RegisterBinary(0x21, d, 0, true) // and d, rax
		return
	}
	// amd64 signed power-of-two (1 <= k < width-1).
	e.registerMove(0, l, wide) // eax/rax = l
	e.registerMove(1, 0, wide) // ecx/rcx = l
	if k == 1 {
		a.xop(wide, 0xc1, 0xe9, byte(width-1)) // shr ecx/rcx, width-1
	} else {
		a.xop(wide, 0xc1, 0xf9, byte(width-1)) // sar ecx/rcx, width-1
		a.xop(wide, 0xc1, 0xe9, byte(width-k)) // shr ecx/rcx, width-k
	}
	a.xop(wide, 0x01, 0xc8) // add eax/rax, ecx/rcx
	if !rem {
		if k == 1 {
			a.xop(wide, 0xd1, 0xf8) // sar eax/rax, 1
		} else {
			a.xop(wide, 0xc1, 0xf8, byte(k)) // sar eax/rax, k
		}
		e.registerMove(d, 0, wide)
		return
	}
	if k <= 7 {
		a.xop(wide, 0x83, 0xe0, byte(-int8(1<<k))) // and eax/rax, -(1<<k)
	} else {
		a.xop(wide, 0x81, 0xe0)
		a.word(uint32(-int32(1 << k)))
	}
	if d != l {
		e.registerMove(d, l, wide)
	}
	e.x86RegisterBinary(0x29, d, 0, wide) // sub d, eax/rax
}
