package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

// combineMultiplyAdd selects an integer MADD along an uninterrupted path. It
// preserves the intermediate product as sum-addend, outside the result's
// dependency chain. This keeps every slot observable at later exits without a
// second multiply. Independent entries use the original instruction lowering.
// Constant operands can use the immutable pool directly; temporary constant
// slots are omitted only when overwritten before any subsequent observation.
func (e *functionEmitter) combineMultiplyAdd(pc int) (int, bool) {
	if !e.unmetered || e.a.arch != "arm64" || pc+1 >= e.codeLimit() {
		return 0, false
	}
	start := pc
	var prefix *slots.Instruction
	var pooled byte
	if in := &e.f.Code[pc]; in.Op == 0x41 || in.Op == 0x42 {
		var ok bool
		pooled, ok = e.literalRegister(*in)
		if !ok || pc+2 >= e.codeLimit() {
			return 0, false
		}
		prefix = in
		pc++
	}
	mul := e.f.Code[pc]
	if mul.Op != 0x6c && mul.Op != 0x7e {
		return 0, false
	}
	end := pc + 1
	constant := e.f.Code[end].Op == 0x41 || e.f.Code[end].Op == 0x42
	localGet := e.f.Code[end].Op == 0x20 && e.f.Code[end].Dst == slots.Slot(e.f.Sources[e.f.Code[end].Source].Wasm.A)
	if constant || localGet {
		if e.f.Code[end].Dst == mul.Dst {
			return 0, false
		}
		end++
	}
	if end >= e.codeLimit() || start/256 != end/256 {
		return 0, false
	}
	add := e.f.Code[end]
	isSub := add.Op == mul.Op-1
	if add.Op != mul.Op-2 && !isSub {
		return 0, false
	}
	var addend slots.Slot
	if isSub {
		// MSUB computes addend - l*r, so mul.Dst must be the subtrahend (add.B).
		if add.B != mul.Dst || add.A == mul.Dst {
			return 0, false
		}
		addend = add.A
	} else {
		addend = add.B
		if add.A != mul.Dst {
			if add.B != mul.Dst {
				return 0, false
			}
			addend = add.A
		}
		if addend == mul.Dst {
			return 0, false
		}
	}
	l, lok := e.registers[mul.A]
	r, rok := e.registers[mul.B]
	p, pok := e.registers[mul.Dst]
	c, cok := e.registers[addend]
	d, dok := e.registers[add.Dst]
	if !lok || !rok || !cok || !dok {
		return 0, false
	}
	if prefix != nil {
		if prefix.Dst != mul.A && prefix.Dst != mul.B {
			return 0, false
		}
		if prefix.Dst == mul.A {
			l = pooled
		}
		if prefix.Dst == mul.B {
			r = pooled
		}
	}
	result := add.Dst
	originalEnd := end
	if end+1 < e.codeLimit() && (end+1)/256 == pc/256 {
		next := e.f.Code[end+1]
		local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
		if reg, ok := e.registers[local]; ok && (next.Op == 0x21 || next.Op == 0x22) && next.A == add.Dst {
			result, d = local, reg
			end++
		}
	}

	wide := integerWide(mul.Op)
	keepProduct := mul.Dst != result && mul.Dst != add.Dst && !e.isDeadTemp(pc, mul.Dst, 1) && !e.overwrittenBeforeExit(originalEnd+1, mul.Dst)
	if keepProduct && !pok {
		return 0, false
	}
	if prefix != nil && prefix.Dst != mul.Dst && !e.isDeadTemp(start, prefix.Dst, 1) && !e.overwrittenBeforeExit(pc+1, prefix.Dst) {
		e.literal(*prefix)
	}
	if constant {
		in := e.f.Code[pc+1]
		cached, ok := e.literalRegister(in)
		if ok && in.Dst == addend {
			c = cached
		}
		// A pool operand remains available without writing its temporary slot.
		// Keep the slot only if its value can be observed after the combination.
		materialize := !ok || in.Dst != addend || in.Dst != add.Dst && !e.isDeadTemp(pc+1, in.Dst, 1) && !e.overwrittenBeforeExit(originalEnd+1, in.Dst)
		// The constant may replace a multiplicand's reusable slot. Save only
		// the clobbered inputs; x11/x13 are excluded from the register cache.
		if materialize && in.Dst == mul.A && l == e.registers[mul.A] {
			e.flushDeadTempReg(13)
			e.registerMove(13, l, wide)
			l = 13
		}
		if materialize && in.Dst == mul.B && r == e.registers[mul.B] {
			e.flushDeadTempReg(11)
			e.registerMove(11, r, wide)
			r = 11
		}
		if materialize {
			e.literal(in)
		}
	}
	// Name the result register directly to avoid extending its dependency chain.
	// Preserve an aliased addend only when the product must also remain live.
	if keepProduct && d == c {
		e.registerMove(10, c, wide)
		c = 10
	}
	if isSub {
		e.a.arm(wide, 0x1b008000|uint32(r)<<16|uint32(c)<<10|uint32(l)<<5|uint32(d)) // msub d, l, r, c
		if keepProduct {
			e.a.arm(wide, 0x4b000000|uint32(d)<<16|uint32(c)<<5|uint32(p)) // product = c - diff
		}
	} else {
		e.a.arm(wide, 0x1b000000|uint32(r)<<16|uint32(c)<<10|uint32(l)<<5|uint32(d)) // madd d, l, r, c
		if keepProduct {
			e.a.arm(wide, 0x4b000000|uint32(c)<<16|uint32(d)<<5|uint32(p)) // product = sum - addend
		}
	}
	if end != originalEnd {
		if !e.isDeadTemp(originalEnd, add.Dst, 1) && !e.overwrittenBeforeExit(end+1, add.Dst) {
			e.move(add.Dst, result)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, result)
		}
	}
	return end, true
}

// A temporary is dead only if normal fallthrough overwrites it before any
// reader, poll, trap or helper exit. Entry at another PC makes no assumption
// about its value. The 256-instruction poll interval bounds this scan.
func (e *functionEmitter) overwrittenBeforeExit(pc int, slot slots.Slot) bool {
	return e.overwrittenBeforeExitDepth(pc, slot, 2)
}

func (e *functionEmitter) overwrittenBeforeExitDepth(pc int, slot slots.Slot, depth int) bool {
	limit := e.codeLimit()
	if e.regionEnd != 0 {
		// Selection stops at remapped accesses; observation scans may cross
		// proven accesses, but a later guard can expose the complete frame.
		limit = e.regionEnd
		if e.allocationLimit != 0 {
			limit = min(limit, e.allocationLimit)
		}
		if e.frameCopyLimit != 0 {
			limit = min(limit, e.frameCopyLimit)
		}
	}
	for ; pc < limit && pc%256 != 0; pc++ {
		if _, guard := e.guardPCs[pc]; guard {
			return false
		}
		if e.elidedPCs[pc] {
			p := e.regionPredicate
			// Recoverable definitions retain their logical read/write order.
			// Their original words are restored before any observation, so
			// earlier dead intermediates need not be kept physically alive.
			if p == nil || pc != e.regionEnd-1 && (p.literal == nil || pc != e.regionEnd-2) {
				continue
			}
		}
		in := e.f.Code[pc]
		op := in.Op
		if op >= slots.ControlBase && depth > 0 && !e.needsControlPoll(pc) {
			kind := ir.TermKind(op - slots.ControlBase)
			if kind == ir.Jump {
				edge := e.f.Edges[in.Extra]
				if edge.PC > uint32(pc) && int(edge.PC) < limit && edge.PC/256 == uint32(pc)/256 &&
					(e.allocationPlans == nil || e.allocationPlans[edge.PC] == e.allocationPlans[pc]) {
					for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
						if e.frameRead(m.Src) == slot {
							return false
						}
						if m.Dst == slot {
							return true
						}
					}
					pc = int(edge.PC) - 1
					continue
				}
			} else if kind == ir.If && e.frameRead(in.A) != slot {
				allOverwritten := true
				for i := uint32(0); i < 2; i++ {
					edge := e.f.Edges[in.Extra+i]
					if edge.PC <= uint32(pc) || int(edge.PC) >= limit || edge.PC/256 != uint32(pc)/256 ||
						e.allocationPlans != nil && e.allocationPlans[edge.PC] != e.allocationPlans[pc] {
						allOverwritten = false
						break
					}
					killed := false
					for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
						if e.frameRead(m.Src) == slot {
							return false
						}
						if m.Dst == slot {
							killed = true
						}
					}
					if !killed && !e.overwrittenBeforeExitDepth(int(edge.PC), slot, depth-1) {
						allOverwritten = false
						break
					}
				}
				return allOverwritten
			}
		}
		guardedField := e.structLoop != nil && e.isLoopStructAccess(in, e.structLoop)
		guardedMem := e.isGuardedMemoryAccess(in)
		if !guardedField && !guardedMem && (!plainOpcode(op) || scalarCanTrap(op) || isMemoryAccess(op) && !e.provenPCs[pc]) {
			return false
		}
		local := slots.Slot(e.f.Sources[in.Source].Wasm.A)
		address := in.A
		if remap, ok := e.addresses[pc]; ok {
			address = remap.local
		}
		in.A = address
		in.A, in.B, in.C = e.frameRead(in.A), e.frameRead(in.B), e.frameRead(in.C)
		if op == 0x20 {
			local = e.frameRead(local)
		}
		read, write := scalarSlotUse(in, local, slot)
		if read {
			return false
		}
		if write {
			return true
		}
	}
	if e.loopDeadOnBackedge != nil && pc == e.regionEnd && e.regionEnd != 0 {
		return e.loopDeadOnBackedge[slot]
	}
	return false
}

// canSkipCompareResult reports whether an ARM64 comparison immediately feeds a
// compareBranchFallthrough whose destination slot is unread on both edges and
// overwritten before any exit on both targets. Polled branches materialize the
// boolean only inside the cold poll exit using the preserved NZCV flags.
func (e *functionEmitter) canSkipCompareResult(cmpPC int, dst slots.Slot) bool {
	if !e.unmetered || (e.a.arch != "arm64" && e.a.arch != "amd64") || e.regionEnd != 0 || dst == slots.NoSlot || cmpPC+1 >= e.codeLimit() {
		return false
	}
	ifPC := cmpPC + 1
	in := e.f.Code[cmpPC]
	next := e.f.Code[ifPC]
	if in.Op < 0x45 || in.Op > 0x5a || next.Op != slots.ControlBase+uint32(ir.If) || next.A != dst {
		return false
	}
	if ifPC%256 == 0 {
		return false
	}
	if e.a.arch == "amd64" && e.needsControlPoll(ifPC) {
		// AMD64 interrupt poll (cmpq $0, Control) clobbers EFLAGS.
		return false
	}
	if e.allocationPlans != nil && e.allocationPlans[ifPC] != e.allocationPlans[cmpPC] {
		return false
	}
	if e.isDeadTemp(cmpPC, dst, 1) {
		return true
	}
	limit := e.codeLimit()
	for i := uint32(0); i < 2; i++ {
		edge := e.f.Edges[next.Extra+i]
		if int(edge.PC) >= limit || edge.PC/256 != uint32(ifPC)/256 {
			return false
		}
		if e.allocationPlans != nil && e.allocationPlans[edge.PC] != e.allocationPlans[ifPC] {
			return false
		}
		killed := false
		for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
			if e.frameRead(m.Src) == dst {
				return false
			}
			if m.Dst == dst {
				killed = true
			}
		}
		if !killed && !e.overwrittenBeforeExitDepth(int(edge.PC), dst, 1) {
			return false
		}
	}
	return true
}

// Operand reads precede destination writes, including local aliases. Both
// ordinary fallthrough and proven unrolled continuations use this contract.
func scalarSlotUse(in slots.Instruction, local, slot slots.Slot) (read, write bool) {
	read = in.A == slot || in.B == slot || in.C == slot || in.Op == 0x20 && local == slot
	write = in.Dst == slot || (in.Op == 0x21 || in.Op == 0x22) && local == slot
	return
}

// Recognize the complete pattern without emitting code. Copy forwarding uses
// the same selection so a shorter group cannot hide a multiply-add candidate.
func (e *functionEmitter) multiplyAddTail(pc int) (int, slots.Slot, bool, bool) {
	if pc+1 >= e.codeLimit() {
		return 0, slots.NoSlot, false, false
	}
	mul := e.f.Code[pc]
	if mul.Op != 0x6c && mul.Op != 0x7e {
		return 0, slots.NoSlot, false, false
	}
	end := pc + 1
	constant := e.f.Code[end].Op == 0x41 || e.f.Code[end].Op == 0x42
	localGet := e.f.Code[end].Op == 0x20 && e.f.Code[end].Dst == slots.Slot(e.f.Sources[e.f.Code[end].Source].Wasm.A)
	if constant || localGet {
		if e.f.Code[end].Dst == mul.Dst {
			return 0, slots.NoSlot, false, false
		}
		end++
	}
	if end >= e.codeLimit() || pc/256 != end/256 {
		return 0, slots.NoSlot, false, false
	}
	add := e.f.Code[end]
	if add.Op != mul.Op-2 {
		return 0, slots.NoSlot, false, false
	}
	addend := add.B
	if add.A != mul.Dst {
		if add.B != mul.Dst {
			return 0, slots.NoSlot, false, false
		}
		addend = add.A
	}
	if addend == mul.Dst {
		return 0, slots.NoSlot, false, false
	}
	return end, addend, constant, true
}
