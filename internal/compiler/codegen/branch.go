package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

func (e *functionEmitter) branchZero(slot slots.Slot, label int) {
	e.branchCondition(slot, label, false)
}

// Use only the low i32 condition bits, directly in the allocated register.
func (e *functionEmitter) branchCondition(slot slots.Slot, label int, nonzero bool) {
	r, ok := e.registers[slot]
	if !ok {
		e.slotLoad(slot, 0, false, false)
		r = e.operandRegister(0)
	}
	if e.a.arch == "arm64" {
		e.a.compareBranch(label, r, false, nonzero)
	} else {
		if rex := byte(0x40) | (r>>3)<<2 | r>>3; rex != 0x40 {
			e.a.bytes(rex)
		}
		e.a.bytes(0x85, 0xc0|(r&7)<<3|(r&7))
		cc := byte(4)
		if nonzero {
			cc = 5
		}
		e.a.branch(label, true, cc)
	}
}

// Prefer a direct conditional edge and let the other arm fall through. Edges
// with copies keep their complete parallel-move plan on the selected path.
func (e *functionEmitter) conditionalEdges(in slots.Instruction, pcs []int, next int) {
	e.conditionalEdgesUsing(in, pcs, next, e.branchCondition)
}

func (e *functionEmitter) nullConditionalEdges(in slots.Instruction, pcs []int, next int) {
	e.conditionalEdgesUsing(in, pcs, next, func(slot slots.Slot, label int, null bool) {
		r, cached := e.registers[slot]
		if !cached {
			e.slotLoad(slot, 0, false, true)
			r = e.operandRegister(0)
		}
		if e.a.arch == "arm64" {
			e.a.compareBranch(label, r, true, !null)
		} else {
			e.a.bytes(0x48|(r>>3)<<2|r>>3, 0x85, 0xc0|(r&7)<<3|(r&7))
			cc := byte(5)
			if null {
				cc = 4
			}
			e.a.branch(label, true, cc)
		}
	})
}

func (e *functionEmitter) conditionalEdgesUsing(in slots.Instruction, pcs []int, next int, branch func(slots.Slot, int, bool)) {
	yes, no := e.f.Edges[in.Extra], e.f.Edges[in.Extra+1]
	if yes.Count == 0 && (int(no.PC) == next || no.Count != 0 || int(yes.PC) != next) {
		branch(in.A, e.targetPC(pcs, int(yes.PC)), true)
		e.edge(in.Extra+1, pcs, next)
	} else if no.Count == 0 {
		branch(in.A, e.targetPC(pcs, int(no.PC)), false)
		e.edge(in.Extra, pcs, next)
	} else {
		other := e.a.label()
		branch(in.A, other, false)
		e.edge(in.Extra, pcs, -1)
		e.a.mark(other)
		e.edge(in.Extra+1, pcs, next)
	}
}

// Only normal fallthrough consumes the predecessor's integer comparison flags.
// AArch64's interrupt load/CBNZ sequence preserves NZCV; AMD64 fuses non-polled
// acyclic branches directly (CMP+JCC macro-fusion) while keeping polled edges
// on the canonical boolean path.
func (e *functionEmitter) compareBranchFallthrough(pc int, pcs []int) bool {
	if !e.unmetered || (e.a.arch != "arm64" && e.a.arch != "amd64") || pc == 0 {
		return false
	}
	in, previous := e.f.Code[pc], e.f.Code[pc-1]
	if in.Op != slots.ControlBase+uint32(ir.If) || in.A != previous.Dst || previous.Op < 0x45 || previous.Op > 0x5a {
		return false
	}
	polled := pc%256 == 0 || e.needsControlPoll(pc)
	if e.a.arch == "amd64" && polled {
		return false
	}
	var cc byte
	if e.a.arch == "arm64" {
		cc = armIntegerCondition(previous.Op)
	} else {
		cc = x86IntegerCondition(previous.Op)
	}
	skipped := e.skippedCompare
	e.skippedCompare = pollCompare{}
	if polled {
		e.interruptWithCompare(uint32(pc), skipped)
	}
	e.conditionalEdgesUsing(in, pcs, pc+1, func(_ slots.Slot, label int, nonzero bool) {
		condition := cc
		if !nonzero {
			condition ^= 1
		}
		e.a.branch(label, true, condition)
	})
	return true
}

// combineARM64CompareBranch fuses unpolled straight-line ARM64 zero/bitmask
// tests directly into CBZ/CBNZ or TST+B.EQ/B.NE without materializing dead
// intermediate results:
//   - i32.eqz/i64.eqz; If -> CBZ/CBNZ
//   - const mask; i32.and/i64.and; [eqz;] If -> TST #imm + B.EQ/B.NE
func (e *functionEmitter) combineARM64CompareBranch(pc int, pcs []int) (int, bool) {
	if !e.unmetered || e.a.arch != "arm64" || e.regionEnd != 0 || e.deferredFrameSlots != nil || pc+1 >= e.codeLimit() {
		return 0, false
	}
	in := e.f.Code[pc]
	// Pattern 1: i32.eqz/i64.eqz; If -> CBZ/CBNZ (1 instruction).
	if (in.Op == 0x45 || in.Op == 0x50) && in.Dst != slots.NoSlot {
		ifPC := pc + 1
		next := e.f.Code[ifPC]
		if next.Op == slots.ControlBase+uint32(ir.If) && next.A == in.Dst &&
			ifPC%256 != 0 && !e.needsControlPoll(ifPC) &&
			(e.allocationPlans == nil || e.allocationPlans[ifPC] == e.allocationPlans[pc]) &&
			e.canSkipCompareResult(pc, in.Dst) {
			wide := in.Op == 0x50
			src := e.frameRead(in.A)
			r, ok := e.readIntegerHome(src)
			if !ok {
				e.slotLoad(src, 0, false, wide)
				r = e.operandRegister(0)
			}
			e.flushDeadTemps()
			e.conditionalEdgesUsing(next, pcs, ifPC+1, func(_ slots.Slot, label int, nonzero bool) {
				// eqz result is nonzero iff src == 0.
				e.a.compareBranch(label, r, wide, !nonzero)
			})
			return ifPC, true
		}
	}
	// Pattern 2: const mask; i32.and/i64.and; [i32.eqz/i64.eqz;] If -> TST #imm + B.EQ/B.NE.
	if (in.Op == 0x41 || in.Op == 0x42) && pc+2 < e.codeLimit() && pc/256 == (pc+2)/256 {
		andPC := pc + 1
		andIn := e.f.Code[andPC]
		wide := in.Op == 0x42
		if (wide && andIn.Op != 0x83) || (!wide && andIn.Op != 0x71) || andIn.Dst == slots.NoSlot {
			return 0, false
		}
		var operand slots.Slot
		if in.Dst == andIn.B && in.Dst != andIn.A {
			operand = andIn.A
		} else if in.Dst == andIn.A && in.Dst != andIn.B {
			operand = andIn.B
		} else {
			return 0, false
		}
		maskBits := e.f.Sources[in.Source].Wasm.Bits
		imm, valid := armLogicalImmediate(maskBits, wide)
		if !valid {
			return 0, false
		}
		ifPC := andPC + 1
		invert := false
		var eqzDst slots.Slot = slots.NoSlot
		if ifPC < e.codeLimit() && (e.f.Code[ifPC].Op == 0x45 && !wide || e.f.Code[ifPC].Op == 0x50 && wide) &&
			e.f.Code[ifPC].A == andIn.Dst && ifPC+1 < e.codeLimit() && pc/256 == (ifPC+1)/256 {
			eqzDst = e.f.Code[ifPC].Dst
			ifPC++
			invert = true
		}
		if ifPC >= e.codeLimit() || ifPC%256 == 0 {
			return 0, false
		}
		ifIn := e.f.Code[ifPC]
		condSlot := andIn.Dst
		if invert {
			condSlot = eqzDst
		}
		if ifIn.Op != slots.ControlBase+uint32(ir.If) || ifIn.A != condSlot || e.needsControlPoll(ifPC) {
			return 0, false
		}
		if e.allocationPlans != nil {
			plan := e.allocationPlans[pc]
			for k := pc + 1; k <= ifPC; k++ {
				if e.allocationPlans[k] != plan {
					return 0, false
				}
			}
		}
		// Ensure all intermediate temps (const, and, optional eqz) are dead after ifIn.
		if !e.isDeadTemp(pc, in.Dst, 1) || !e.isDeadTemp(andPC, andIn.Dst, 1) {
			return 0, false
		}
		if invert && !e.isDeadTemp(andPC+1, eqzDst, 1) {
			return 0, false
		}
		// Verify no target edge reads any elided intermediate slot.
		for i := uint32(0); i < 2; i++ {
			edge := e.f.Edges[ifIn.Extra+i]
			for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
				src := e.frameRead(m.Src)
				if src == in.Dst || src == andIn.Dst || (invert && src == eqzDst) {
					return 0, false
				}
			}
		}
		opSlot := e.frameRead(operand)
		r, ok := e.readIntegerHome(opSlot)
		if !ok {
			e.slotLoad(opSlot, 0, false, wide)
			r = e.operandRegister(0)
		}
		e.flushDeadTemps()
		// Emit TST (ANDS zr, r, #imm): 0x7200001f (32-bit) / 0xf200001f (64-bit).
		e.a.arm(wide, 0x7200001f|imm|uint32(r)<<5)
		e.conditionalEdgesUsing(ifIn, pcs, ifPC+1, func(_ slots.Slot, label int, nonzero bool) {
			// Without eqz: nonzero means (r & mask) != 0 -> B.NE (cc=1), else B.EQ (cc=0).
			wantNZ := nonzero != invert
			cc := byte(0) // EQ
			if wantNZ {
				cc = 1 // NE
			}
			e.a.branch(label, true, cc)
		})
		return ifPC, true
	}
	return 0, false
}
