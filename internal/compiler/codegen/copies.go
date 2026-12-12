package codegen

import "github.com/cpunion/wasmvm/internal/compiler/slots"

// Forward nontrapping copies/literals into one consuming scalar/vector operation. Retain values in
// their original slots, but remove copies from the arithmetic dependency chain.
// Every interior instruction keeps an independent cold continuation.
func (e *functionEmitter) combineScalarCopies(start int) (int, bool) {
	constantStart := e.f.Code[start].Op == 0xfd000c
	if !e.unmetered || e.f.Code[start].Op != 0x20 && !constantStart {
		return 0, false
	}
	aliases := map[slots.Slot]slots.Slot{}
	pc := start
	for ; pc < e.codeLimit() && pc-start <= 8 && pc/256 == start/256; pc++ {
		in := e.f.Code[pc]
		if in.Op == 0x20 {
			local := slots.Slot(e.f.Sources[in.Source].Wasm.A)
			for dst, source := range aliases {
				if source == in.Dst {
					delete(aliases, dst)
				}
			}
			aliases[in.Dst] = local
		} else if in.Op >= 0x41 && in.Op <= 0x44 || in.Op == 0xfd000c {
			delete(aliases, in.Dst)
			for dst, source := range aliases {
				if source == in.Dst {
					delete(aliases, dst)
				}
			}
		} else {
			break
		}
	}
	if pc >= e.codeLimit() || pc-start > 8 || pc/256 != start/256 {
		return 0, false
	}
	if e.a.arch == "arm64" {
		if pc > start {
			if _, ok := e.vectorAffinePlan(pc - 1); ok {
				return 0, false
			}
		}
		if _, _, _, ok := e.multiplyAddTail(pc); ok {
			return 0, false
		}
	}
	original, in := e.f.Code[pc], e.f.Code[pc]
	if source, ok := aliases[in.A]; ok {
		in.A = source
	}
	if source, ok := aliases[in.B]; ok {
		in.B = source
	}
	if in.A == original.A && in.B == original.B && !constantStart {
		return 0, false
	}
	end := pc
	if pc+1 < e.codeLimit() && (pc+1)/256 == start/256 {
		next := e.f.Code[pc+1]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == original.Dst && !(in.Op >= 0xfd0054 && in.Op <= 0xfd0057) {
			candidate := in
			candidate.Dst = slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if e.canRegisterScalar(candidate, pc) {
				in, end = candidate, pc+1
			}
		}
	}
	if !e.canRegisterScalar(in, pc) {
		return 0, false
	}
	previous := e.f.Code[pc-1]
	deferConstant := (previous.Op == 0x41 || previous.Op == 0x42 || previous.Op == 0xfd000c) && previous.Dst == in.B && in.A != previous.Dst
	canTrap := scalarCanTrap(in.Op) || isMemoryAccess(in.Op) && !e.provenPCs[pc] && !e.isGuardedMemoryAccess(in)
	for offset, copy := range e.f.Code[start:pc] {
		if deferConstant && start+offset == pc-1 {
			continue
		}
		if copy.Op == 0x20 {
			reads := int32(0)
			if original.A == copy.Dst {
				reads++
			}
			if original.B == copy.Dst {
				reads++
			}
			if original.C == copy.Dst {
				reads++
			}
			if !canTrap && copy.Dst != in.A && copy.Dst != in.B && copy.Dst != in.C &&
				(copy.Dst == in.Dst || copy.Dst == original.Dst || e.isDeadTemp(start+offset, copy.Dst, reads) || e.overwrittenBeforeExit(end+1, copy.Dst)) {
				continue
			}
			e.move(copy.Dst, slots.Slot(e.f.Sources[copy.Source].Wasm.A))
		} else {
			e.literal(copy)
		}
	}
	if !deferConstant {
		if lsEnd, ok := e.logicalShift(pc, in); ok {
			return lsEnd, true
		}
	}
	skip := end == pc && e.canSkipCompareResult(pc, in.Dst)
	e.skipCompareResult, e.skipCompareSlot = skip, in.Dst
	if deferConstant && (e.registerImmediate(in.Op, in.Dst, in.A, e.f.Sources[previous.Source].Wasm.Bits) || e.frameImmediate(in.Op, in.Dst, in.A, e.f.Sources[previous.Source].Wasm.Bits) || e.pooledVector(in, previous)) {
		e.skipCompareResult = false
		if previous.Dst != in.Dst && previous.Dst != original.Dst && (end == pc || e.f.Code[end].Dst != previous.Dst) && !e.isDeadTemp(pc-1, previous.Dst, 1) && !e.overwrittenBeforeExit(end+1, previous.Dst) {
			e.literal(previous)
		}
	} else {
		e.skipCompareResult = false
		if deferConstant {
			e.literal(previous)
		}
		if end, ok := e.forwardMemoryStoreLoad(pc, in); ok {
			return end, true
		}
		e.skipCompareResult, e.skipCompareSlot = skip, in.Dst
		e.registerScalar(in, pc)
		e.skipCompareResult = false
	}
	if end != pc {
		if !e.isDeadTemp(pc, original.Dst, 1) && !e.overwrittenBeforeExit(end+1, original.Dst) {
			e.move(original.Dst, in.Dst)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, in.Dst)
		}
	}
	return end, true
}

func (e *functionEmitter) canRegisterScalar(in slots.Instruction, pc int) bool {
	if nativeVectorOpcode(in.Op) {
		return true
	}
	if isMemoryAccess(in.Op) {
		if e.provenPCs[pc] {
			return true
		}
		return e.a.arch == "arm64" && !(in.Op >= 0xfd0054 && in.Op <= 0xfd0057)
	}
	if isInteger(in.Op) {
		if e.canRegisterInteger(in.Op, in.Dst, in.A, in.B) {
			return true
		}
		opcode, _ := e.frameIntegerForm(in.Op, in.A, in.B)
		return opcode != 0
	}
	if isFloat(in.Op) {
		return e.canRegisterFloat(in) || e.canReinterpretRegister(in)
	}
	return e.canRegisterConversion(in)
}

func (e *functionEmitter) registerScalar(in slots.Instruction, pc int) {
	if nativeVectorOpcode(in.Op) {
		e.vectorInstruction(in)
	} else if isMemoryAccess(in.Op) {
		e.memoryAt(in, e.provenPCs[pc], e.f.Sources[in.Source].Wasm.MemoryOffset(), e.memoryOperands[pc])
	} else if isInteger(in.Op) {
		e.integer(in)
	} else if isFloat(in.Op) {
		e.floating(in)
	} else {
		e.conversion(in)
	}
}

// Redirect a result into its following local destination, retaining its temporary
// with an off-chain copy. The original local instruction keeps a cold entry.
func (e *functionEmitter) forwardScalarResult(pc int) bool {
	if !e.unmetered || pc+1 >= e.codeLimit() || (pc+1)%256 == 0 {
		return false
	}
	in, next := e.f.Code[pc], e.f.Code[pc+1]
	if (next.Op != 0x21 && next.Op != 0x22) || next.A != in.Dst {
		return false
	}
	dst := slots.Slot(e.f.Sources[next.Source].Wasm.A)
	if dst == in.Dst {
		return false
	}
	if in.Op == 0x41 || in.Op == 0x42 {
		forwarded := in
		forwarded.Dst = dst
		savedPC := e.currentPC
		e.currentPC = -1
		e.literal(forwarded)
		e.currentPC = savedPC
		if !e.isDeadTemp(pc, in.Dst, 1) && !e.overwrittenBeforeExit(pc+2, in.Dst) {
			e.move(in.Dst, dst)
		}
		if !e.isDeadTemp(pc+1, next.Dst, 0) && !e.overwrittenBeforeExit(pc+2, next.Dst) {
			e.move(next.Dst, dst)
		}
		return true
	}
	if in.Op >= 0xfd0054 && in.Op <= 0xfd0057 {
		return false
	}
	forwarded := in
	forwarded.Dst = dst
	if !e.canRegisterScalar(forwarded, pc) {
		return false
	}
	if isMemoryAccess(in.Op) {
		e.flushDeadTempsAfter(pc)
	} else if !isInteger(in.Op) {
		e.flushDeadTemps()
	}
	savedPC := e.currentPC
	e.currentPC = -1
	e.registerScalar(forwarded, pc)
	e.currentPC = savedPC
	if !e.isDeadTemp(pc, in.Dst, 1) && !e.overwrittenBeforeExit(pc+2, in.Dst) {
		e.move(in.Dst, dst)
	}
	if !e.isDeadTemp(pc+1, next.Dst, 0) && !e.overwrittenBeforeExit(pc+2, next.Dst) {
		e.move(next.Dst, dst)
	}
	return true
}

// These operations can exit before producing their result. Copies needed by
// a trap frame must remain materialized ahead of them.
func scalarCanTrap(op uint32) bool {
	return op == 0xfb001d || op == 0xfb001e || op == 0xd4 || op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82 || op >= 0xa8 && op <= 0xab || op >= 0xae && op <= 0xb1
}
