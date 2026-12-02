package codegen

import (
	"encoding/binary"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

func vectorIntegerAddSize(op uint32) (uint32, bool) {
	switch op {
	case 0xfd006e:
		return 0, true
	case 0xfd008e:
		return 1, true
	case 0xfd00ae:
		return 2, true
	case 0xfd00ce:
		return 3, true
	default:
		return 0, false
	}
}

// Reassociate (x + C) + y -> x + (C + y) for modular integer vector addition.
// Two's-complement lane addition is strictly associative and commutative for all
// bit patterns; grouping the constant C with y takes one 2-cycle vector add off
// the loop-carried dependency chain of x, and allows the constant to be read
// directly from the vector constant pool even when intervening instructions
// reuse C's temporary slot (e.g. `v128.const -> s6; add x, s6 -> s7; splat i -> s6; add s7, s6 -> s8`).
func (e *functionEmitter) reassociateVectorAdd(pc, start, end int, r memoryRegion, out *CompiledFunction) (int, bool) {
	if !e.unmetered || e.a.arch != "arm64" {
		return 0, false
	}
	constIn := e.f.Code[pc]
	if constIn.Op != 0xfd000c || constIn.Dst == slots.NoSlot {
		return 0, false
	}
	cSlot := constIn.Dst
	addPC := pc + 1
	if addPC > end || addPC/256 != pc/256 || r.elided[addPC] {
		return 0, false
	}
	if _, g := r.guards[addPC]; g {
		return 0, false
	}
	in0 := e.f.Code[addPC]
	size, ok := vectorIntegerAddSize(in0.Op)
	if !ok || in0.Dst == slots.NoSlot || in0.A == in0.B {
		return 0, false
	}
	var x slots.Slot
	if in0.B == cSlot {
		x = in0.A
	} else if in0.A == cSlot {
		x = in0.B
	} else {
		return 0, false
	}
	t1 := in0.Dst
	maxPC := min(end, addPC+6)
	mid := -1
	cSlotOverwritten := false
	for k := addPC + 1; k <= maxPC && k/256 == pc/256; k++ {
		if _, g := r.guards[k]; g {
			return 0, false
		}
		if _, a := r.addresses[k]; a {
			return 0, false
		}
		if r.cache != nil && (k == r.cache.load || k == r.cache.store) {
			return 0, false
		}
		if r.elided[k] {
			continue
		}
		in := e.f.Code[k]
		if e.isRegionAtomic(in) {
			return 0, false
		}
		if in.Op == in0.Op && (in.A == t1 || in.B == t1) && in.A != in.B {
			mid = k
			break
		}
		if !plainOpcode(in.Op) || scalarCanTrap(in.Op) || isMemoryAccess(in.Op) {
			return 0, false
		}
		local := slots.NoSlot
		if in.Op == 0x20 || in.Op == 0x21 || in.Op == 0x22 {
			local = slots.Slot(e.f.Sources[in.Source].Wasm.A)
		}
		// Intervening instructions must not read or write t1, or overwrite x.
		if r0, w0 := scalarSlotUse(in, local, t1); r0 || w0 {
			return 0, false
		}
		if _, wX := scalarSlotUse(in, local, x); wX {
			return 0, false
		}
		rC, wC := scalarSlotUse(in, local, cSlot)
		if rC && !cSlotOverwritten {
			return 0, false
		}
		if wC {
			cSlotOverwritten = true
		}
	}
	if mid < 0 {
		return 0, false
	}
	if r.values != nil {
		basePlan := r.values.at(pc)
		for k := pc + 1; k <= mid; k++ {
			if r.values.at(k) != basePlan {
				return 0, false
			}
		}
	}
	in2 := e.f.Code[mid]
	if t1 != in2.Dst && !e.overwrittenBeforeExit(mid+1, t1) {
		return 0, false
	}
	y := in2.B
	if y == t1 {
		y = in2.A
	}
	if !cSlotOverwritten && y == cSlot {
		return 0, false
	}
	savedLimit := e.regionLimit
	savedAliases := e.frameAliases
	savedCopyLimit := e.frameCopyLimit
	for k := addPC + 1; k < mid; k++ {
		if r.elided[k] {
			continue
		}
		if r.copies != nil {
			e.frameAliases = r.copies.aliases[k-r.copies.first]
			e.frameCopyLimit = min(mid, r.copies.next[k-r.copies.first])
		}
		e.regionLimit = mid
		if nextEnd, combined := e.combinePlain(k, start, out); combined {
			k = nextEnd
			continue
		}
		e.plain(e.f.Code[k], r.proven[k])
	}
	e.regionLimit = savedLimit
	e.frameAliases = savedAliases
	e.frameCopyLimit = savedCopyLimit
	raw := e.f.Sources[constIn.Source].Wasm.Vector
	bits := [2]uint64{binary.LittleEndian.Uint64(raw[:8]), binary.LittleEndian.Uint64(raw[8:])}
	cr := e.vectorConstantOperand(bits, 0)
	yr := e.vectorOperand(y, 1)
	e.vectorBinary(2, cr, yr, size, 14) // v2 = C + y (off x's critical path)
	xr := e.vectorOperand(x, 0)
	d := e.vectorDestination(in2.Dst)
	e.vectorBinary(d, xr, 2, size, 14) // d = x + v2
	e.vectorStore(in2.Dst, d)
	if !cSlotOverwritten && cSlot != in2.Dst && !e.overwrittenBeforeExit(mid+1, cSlot) {
		e.literal(constIn)
	}
	return mid, true
}
