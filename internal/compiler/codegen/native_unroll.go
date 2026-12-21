package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type nativeLoopUnroll struct {
	cursor     slots.Slot
	bound      slots.Slot
	boundConst uint32
	stride     uint32
	copies     int
	isNe       bool
}

// Prove a positive-stride i32 counted loop inside an already-planned nativeLoop.
// Because registers, hoisted literals, and struct/memory proofs are already
// live at the header, unrolling inside emitNativeLoop avoids register spills
// across unrolled iterations while reducing backedge polls and branches.
func (e *functionEmitter) planNativeLoopUnroll(start int, r memoryRegion, predicate *loopPredicate) *nativeLoopUnroll {
	if predicate == nil || r.loop == nil || r.loop.always || start%256 == 0 {
		return nil
	}
	if r.loop.memory == nil && len(r.proven) != 0 {
		return nil
	}
	end := r.end + 1
	length := end - start + 1
	if length < 4 || length > 48 || start/256 != end/256 {
		return nil
	}
	copies := 8
	for copies > 1 && length*copies > 192 {
		copies /= 2
	}
	if copies < 2 {
		return nil
	}
	cmp := predicate.in
	left, right := cmp.A, cmp.B
	isNe := false
	if r.loop.yes {
		switch cmp.Op {
		case 0x49: // cursor < bound
		case 0x4b: // bound > cursor
			left, right = right, left
		case 0x47: // cursor != bound
			isNe = true
		default:
			return nil
		}
	} else {
		switch cmp.Op {
		case 0x4f: // !(cursor >= bound) -> cursor < bound
		case 0x4d: // !(bound <= cursor) -> cursor < bound
			left, right = right, left
		case 0x46: // !(cursor == bound) -> cursor != bound
			isNe = true
		default:
			return nil
		}
	}
	type affine struct {
		local slots.Slot
		bias  uint32
		valid bool
	}
	values := map[slots.Slot]affine{}
	mutations := map[slots.Slot]int{}
	get := func(s slots.Slot) affine {
		if v, ok := values[s]; ok {
			return v
		}
		if s < slots.Slot(e.f.LocalCount) && e.f.Slots[s] == wasm.I32 {
			return affine{local: s, valid: true}
		}
		return affine{}
	}
	write := func(s slots.Slot, v affine) {
		if s == slots.NoSlot {
			return
		}
		if e.f.Slots[s] != wasm.I32 {
			v = affine{}
		}
		if s < slots.Slot(e.f.LocalCount) && get(s) != v {
			mutations[s]++
		}
		values[s] = v
	}
	hasVector := false
	for pc := start; pc < r.end; pc++ {
		in := e.f.Code[pc]
		if in.Op>>16 == 0xfd {
			hasVector = true
		}
		src := e.f.SourceWasm(in.Source)
		a, b, v := get(in.A), get(in.B), affine{}
		switch in.Op {
		case 0x20:
			v = get(slots.Slot(src.A))
		case 0x21, 0x22:
			v = a
			write(slots.Slot(src.A), v)
		case 0x41:
			v = affine{slots.NoSlot, uint32(src.Bits), true}
		case 0x6a:
			if a.valid && b.valid && (a.local == slots.NoSlot || b.local == slots.NoSlot) {
				v = affine{a.local, a.bias + b.bias, true}
				if v.local == slots.NoSlot {
					v.local = b.local
				}
			}
		case 0x6b:
			if a.valid && b.valid && b.local == slots.NoSlot {
				v = affine{a.local, a.bias - b.bias, true}
			}
		}
		write(in.Dst, v)
	}
	if r.heap == nil && !hasVector && (r.globals == nil || length > 24) && (r.loop.memory == nil || length > 24) {
		return nil
	}
	curVal, bndVal := get(left), get(right)
	if isNe && (!curVal.valid || curVal.local == slots.NoSlot || curVal.bias == 0) {
		// Equality is symmetric: allow bound != cursor.
		curVal, bndVal = bndVal, curVal
	}
	if !curVal.valid || curVal.local == slots.NoSlot || curVal.bias == 0 || curVal.bias > 64 ||
		mutations[curVal.local] != 1 || get(curVal.local) != curVal {
		return nil
	}
	if !bndVal.valid || (bndVal.local != slots.NoSlot && (bndVal.bias != 0 || mutations[bndVal.local] != 0)) {
		return nil
	}
	if r.loop.memory != nil {
		// Proven memory-loop bounds cover all iterations strictly below the
		// verified guard limit; require an exact cursor/stride/bound match.
		ml := r.loop.memory
		if isNe || curVal.local != ml.cursor || curVal.bias != ml.stride {
			return nil
		}
		if bndVal.local == slots.NoSlot {
			if ml.hasLimitSlot || bndVal.bias != ml.limit {
				return nil
			}
		} else if !ml.hasLimitSlot || bndVal.local != ml.limitSlot {
			return nil
		}
	}
	if isNe && curVal.bias != 1 {
		return nil
	}
	if !isNe && bndVal.local == slots.NoSlot {
		for copies > 1 && uint64(bndVal.bias) < uint64(copies)*uint64(curVal.bias) {
			copies /= 2
		}
		if copies < 2 {
			return nil
		}
	}
	if uint64(copies)*uint64(curVal.bias) >= 1<<32 {
		return nil
	}
	if r.copies != nil {
		if r.copies.deferred[curVal.local] || (bndVal.local != slots.NoSlot && r.copies.deferred[bndVal.local]) {
			return nil
		}
	}
	return &nativeLoopUnroll{
		cursor:     curVal.local,
		bound:      bndVal.local,
		boundConst: bndVal.bias,
		stride:     curVal.bias,
		copies:     copies,
		isNe:       isNe,
	}
}

func (e *functionEmitter) emitNativeLoopUnrollCheck(u *nativeLoopUnroll, target int, branchIfEnough bool) {
	need := uint32(u.copies) * u.stride
	if !u.isNe {
		e.emitCountedUnrollCheck(u.cursor, u.bound, u.boundConst, need, target, branchIfEnough)
		return
	}
	if u.bound == slots.NoSlot {
		e.constant(0, uint64(u.boundConst))
	} else {
		e.slotLoad(u.bound, 0, false, false)
	}
	e.slotLoad(u.cursor, 1, false, false)
	if e.a.arch == "arm64" {
		e.a.word(0x4b0a0129) // sub w9, w9, w10 (mod 2^32 distance to bound)
	} else {
		e.a.bytes(0x29, 0xc8) // sub eax, ecx
	}
	e.constant(1, uint64(need))
	e.compare(false)
	if branchIfEnough {
		e.branch(target, "hs")
	} else {
		e.branch(target, "lo")
	}
}
