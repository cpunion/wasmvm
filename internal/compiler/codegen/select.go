package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Select bits without an unpredictable branch or floating-point arithmetic.
// Read every operand before writing the destination so aliases remain valid.
func (e *functionEmitter) scalarSelect(in slots.Instruction) {
	if e.unmetered && e.f.Slots[in.Dst] != wasm.F32 && e.f.Slots[in.Dst] != wasm.F64 {
		e.flushDeadTempReg(11)
		left := e.selectOperand(in.A, 0)
		right := e.selectOperand(in.B, 1)
		condition := e.selectOperand(in.C, 2)
		dst, cached := e.registers[in.Dst]
		if !cached {
			if reg, ok := e.tryAllocDeadTemp(e.currentPC, in.Dst); ok {
				dst, cached = reg, true
			} else {
				dst = e.operandRegister(0)
			}
		}
		e.selectCondition(condition)
		e.selectBits(dst, left, right)
		if !cached {
			e.slotStore(in.Dst, 0, false)
		}
		return
	}
	e.slotLoad(in.A, 0, false, true)
	e.slotLoad(in.B, 1, false, true)
	e.slotLoad(in.C, 2, false, false)
	left, right, condition := e.operandRegister(0), e.operandRegister(1), e.operandRegister(2)
	e.selectCondition(condition)
	e.selectBits(left, left, right)
	if !e.unmetered {
		// The precise tier preserves both input words, including noncanonical
		// test/continuation state. These loads leave the condition flags intact.
		e.slotLoad(in.A, 1, true, true)
		e.slotLoad(in.B, 2, true, true)
		e.selectBits(right, right, condition)
	}
	e.slotStore(in.Dst, 0, false)
	if !e.unmetered {
		e.slotStore(in.Dst, 1, true)
	}
}

func (e *functionEmitter) selectOperand(slot slots.Slot, scratch byte) byte {
	slot = e.frameRead(slot)
	if r, ok := e.readIntegerHome(slot); ok {
		return r
	}
	e.slotLoad(slot, scratch, false, true)
	return e.operandRegister(scratch)
}

func (e *functionEmitter) selectCondition(condition byte) {
	if e.a.arch == "arm64" {
		e.a.arm(false, 0x7100001f|uint32(condition)<<5) // cmp wCondition, #0.
	} else {
		if rex := byte(0x40) | condition>>3<<2 | condition>>3; rex != 0x40 {
			e.a.bytes(rex)
		}
		e.a.bytes(0x85, 0xc0|(condition&7)<<3|(condition&7))
	}
}

// Select left on NE and right on EQ, preserving flags for a second word.
func (e *functionEmitter) selectBits(dst, left, right byte) {
	if dst == left && dst == right {
		return
	}
	if e.a.arch == "arm64" {
		e.a.arm(true, 0x1a800000|uint32(right)<<16|1<<12|uint32(left)<<5|uint32(dst))
		return
	}
	cc, source := byte(4), right
	if dst == right && dst != left {
		cc, source = 5, left
	} else {
		e.registerMove(dst, left, true)
	}
	e.a.bytes(0x48|dst>>3<<2|source>>3, 0x0f, 0x40|cc, 0xc0|(dst&7)<<3|(source&7))
}

// selectBitsCond selects left when cmpOp's condition holds in the CPU flags,
// and right otherwise, without materializing an intermediate boolean.
func (e *functionEmitter) selectBitsCond(dst, left, right byte, cmpOp uint32) {
	if dst == left && dst == right {
		return
	}
	if e.a.arch == "arm64" {
		cc := uint32(armIntegerCondition(cmpOp))
		e.a.arm(true, 0x1a800000|uint32(right)<<16|cc<<12|uint32(left)<<5|uint32(dst))
		return
	}
	cc := x86IntegerCondition(cmpOp)
	if dst == right && dst != left {
		e.a.bytes(0x48|dst>>3<<2|left>>3, 0x0f, 0x40|cc, 0xc0|(dst&7)<<3|(left&7))
		return
	}
	e.registerMove(dst, left, true)
	e.a.bytes(0x48|dst>>3<<2|right>>3, 0x0f, 0x40|(cc^1), 0xc0|(dst&7)<<3|(right&7))
}

// combineCompareSelect fuses [const;] integer-compare; select [; local.set/tee]
// directly into cmp + csel/cmovcc without materializing the boolean condition.
func (e *functionEmitter) combineCompareSelect(pc int) (int, bool) {
	if !e.unmetered || e.deferredFrameSlots != nil || pc+1 >= e.codeLimit() {
		return 0, false
	}
	in := e.f.Code[pc]
	var hasLit bool
	var lit slots.Instruction
	var litBits uint64
	cmpPC := pc
	if in.Op == 0x41 || in.Op == 0x42 {
		if pc+2 >= e.codeLimit() || pc/256 != (pc+2)/256 {
			return 0, false
		}
		hasLit = true
		lit = in
		litBits = e.f.Sources[lit.Source].Wasm.Bits
		cmpPC = pc + 1
	}
	selPC := cmpPC + 1
	if selPC >= e.codeLimit() || pc/256 != selPC/256 {
		return 0, false
	}
	if e.elidedPCs[pc] || e.elidedPCs[cmpPC] || e.elidedPCs[selPC] {
		return 0, false
	}
	cmp, sel := e.f.Code[cmpPC], e.f.Code[selPC]
	if cmp.Op < 0x45 || cmp.Op > 0x5a || cmp.Dst == slots.NoSlot {
		return 0, false
	}
	unary := cmp.Op == 0x45 || cmp.Op == 0x50
	if hasLit {
		if unary || lit.Dst != cmp.B || lit.Dst == cmp.A {
			return 0, false
		}
		if _, ok := comparisonImmediate(e.a.arch, integerWide(cmp.Op), litBits); !ok {
			return 0, false
		}
	}
	if (sel.Op != 0x1b && sel.Op != 0x1c) || sel.C != cmp.Dst || sel.Dst == slots.NoSlot {
		return 0, false
	}
	dstType := e.f.Slots[sel.Dst]
	if dstType == wasm.F32 || dstType == wasm.F64 || dstType == wasm.V128 {
		return 0, false
	}
	if cmp.Dst == sel.A || cmp.Dst == sel.B {
		return 0, false
	}
	if hasLit && (lit.Dst == sel.A || lit.Dst == sel.B) {
		return 0, false
	}
	dstSlot := sel.Dst
	end := selPC
	if e.frameAliases == nil && selPC+1 < e.codeLimit() && pc/256 == (selPC+1)/256 && !e.elidedPCs[selPC+1] {
		next := e.f.Code[selPC+1]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == sel.Dst {
			localDst := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			selDead := sel.Dst == localDst || e.isDeadTemp(selPC, sel.Dst, 1) || e.overwrittenBeforeExit(selPC+2, sel.Dst)
			teeDead := next.Op == 0x21 || next.Dst == slots.NoSlot || next.Dst == localDst || e.isDeadTemp(selPC+1, next.Dst, 0) || e.overwrittenBeforeExit(selPC+2, next.Dst)
			if selDead && teeDead {
				dstSlot = localDst
				end = selPC + 1
			}
		}
	}
	cmpDead := cmp.Dst == sel.Dst || cmp.Dst == dstSlot || e.isDeadTemp(cmpPC, cmp.Dst, 1) || e.overwrittenBeforeExit(end+1, cmp.Dst)
	if !cmpDead {
		return 0, false
	}
	if hasLit {
		litDead := lit.Dst == cmp.Dst || lit.Dst == sel.Dst || lit.Dst == dstSlot || e.isDeadTemp(pc, lit.Dst, 1) || e.overwrittenBeforeExit(end+1, lit.Dst)
		if !litDead {
			return 0, false
		}
	}
	// Emit comparison flags first so scratch registers are completely free for
	// loading select operands (slotLoad preserves CPU flags on arm64 and amd64).
	e.flushDeadTempReg(11)
	cmpWide := integerWide(cmp.Op)
	cmpA := e.frameRead(cmp.A)
	leftCmp, ok := e.readIntegerHome(cmpA)
	if !ok {
		e.slotLoad(cmpA, 0, false, cmpWide)
		leftCmp = e.operandRegister(0)
	}
	if hasLit {
		e.registerCompareImmediateFlags(leftCmp, cmp.Op, litBits)
	} else if unary {
		e.registerCompareImmediateFlags(leftCmp, cmp.Op, 0)
	} else {
		cmpB := e.frameRead(cmp.B)
		rightCmp, ok := e.readIntegerHome(cmpB)
		if !ok {
			e.slotLoad(cmpB, 1, false, cmpWide)
			rightCmp = e.operandRegister(1)
		}
		e.registerCompareFlags(leftCmp, rightCmp, cmp.Op)
	}
	left := e.selectOperand(sel.A, 0)
	right := e.selectOperand(sel.B, 1)
	dst, cached := e.registers[dstSlot]
	if !cached {
		if end == selPC {
			if reg, ok := e.tryAllocDeadTemp(selPC, dstSlot); ok {
				dst, cached = reg, true
			}
		}
		if !cached {
			dst = e.operandRegister(0)
		}
	}
	e.selectBitsCond(dst, left, right, cmp.Op)
	if !cached {
		e.slotStore(dstSlot, 0, false)
	}
	return end, true
}
