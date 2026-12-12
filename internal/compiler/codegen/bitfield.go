package codegen

import (
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

// Select UBFIZ for (x & lowMask) << shift, also recognizing multiplication
// by a power of two. The discarded mask result must be overwritten before any
// observation. Original PCs retain independent, unfused continuation entries.
func (e *functionEmitter) combineMaskShift(pc int) (int, bool) {
	if !e.unmetered || e.a.arch != "arm64" || pc+3 >= e.codeLimit() || pc/256 != (pc+3)/256 {
		return 0, false
	}
	if end, ok := e.combineShiftMask(pc); ok {
		return end, true
	}
	if end, ok := e.combineSignedBitfield(pc); ok {
		return end, true
	}
	mask, and, amount, shift := e.f.Code[pc], e.f.Code[pc+1], e.f.Code[pc+2], e.f.Code[pc+3]
	if (mask.Op != 0x41 && mask.Op != 0x42) || amount.Op != mask.Op {
		return 0, false
	}
	wide := mask.Op == 0x42
	andOp, shiftOp, mulOp, width := uint32(0x71), uint32(0x74), uint32(0x6c), uint32(32)
	if wide {
		andOp, shiftOp, mulOp, width = 0x83, 0x86, 0x7e, 64
	}
	if and.Op != andOp || shift.Op != shiftOp && shift.Op != mulOp ||
		and.B != mask.Dst || and.A == mask.Dst || shift.A != and.Dst || shift.B != amount.Dst || amount.Dst == and.Dst {
		return 0, false
	}
	v, n := e.f.Sources[mask.Source].Wasm.Bits, e.f.Sources[amount.Source].Wasm.Bits
	if !wide {
		v, n = uint64(uint32(v)), uint64(uint32(n))
	}
	if v == 0 || v&(v+1) != 0 {
		return 0, false
	}
	if shift.Op == mulOp {
		if n == 0 || n&(n-1) != 0 {
			return 0, false
		}
		n = uint64(bits.TrailingZeros64(n))
	}
	n &= uint64(width - 1)
	end, dst := pc+3, shift.Dst
	if end+1 < e.codeLimit() && (end+1)/256 == pc/256 {
		next := e.f.Code[end+1]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == shift.Dst {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if _, ok := e.registers[local]; ok {
				end++
				dst = local
			}
		}
	}
	l, lok := e.registers[and.A]
	d, dok := e.registers[dst]
	if !lok || !dok {
		return 0, false
	}
	// A final assignment can overwrite a temporary as well as a following
	// instruction. Do not materialize any value superseded within the group.
	overwrites := func(start int, slot slots.Slot) bool {
		for _, in := range e.f.Code[start : end+1] {
			if in.Dst == slot || (in.Op == 0x21 || in.Op == 0x22) && slots.Slot(e.f.Sources[in.Source].Wasm.A) == slot {
				return true
			}
		}
		return e.overwrittenBeforeExit(end+1, slot)
	}
	if !overwrites(pc+3, and.Dst) && !e.isDeadTemp(pc+1, and.Dst, 1) {
		return 0, false
	}
	length := min(uint32(bits.Len64(v)), width-uint32(n))
	word := uint32(0x53000000) | ((width-uint32(n))&(width-1))<<16 | (length-1)<<10
	if wide {
		word |= 1<<31 | 1<<22
	}
	e.a.word(word | uint32(l)<<5 | uint32(d))
	if !overwrites(pc+1, mask.Dst) && !e.isDeadTemp(pc, mask.Dst, 1) {
		e.literal(mask)
	}
	if !overwrites(pc+3, amount.Dst) && !e.isDeadTemp(pc+2, amount.Dst, 1) {
		e.literal(amount)
	}
	if end != pc+3 {
		if !e.isDeadTemp(pc+3, shift.Dst, 1) && !e.overwrittenBeforeExit(end+1, shift.Dst) {
			e.move(shift.Dst, dst)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, dst)
		}
	}
	return end, true
}

// Select ARM64 UBFX for (x >> shift) & lowMask.
func (e *functionEmitter) combineShiftMask(pc int) (int, bool) {
	amount, shift, mask, and := e.f.Code[pc], e.f.Code[pc+1], e.f.Code[pc+2], e.f.Code[pc+3]
	if (amount.Op != 0x41 && amount.Op != 0x42) || mask.Op != amount.Op {
		return 0, false
	}
	wide := amount.Op == 0x42
	shrU, shrS, andOp, width := uint32(0x76), uint32(0x75), uint32(0x71), uint32(32)
	if wide {
		shrU, shrS, andOp, width = 0x88, 0x87, 0x83, 64
	}
	if (shift.Op != shrU && shift.Op != shrS) || and.Op != andOp ||
		shift.B != amount.Dst || shift.A == amount.Dst ||
		and.A != shift.Dst || and.B != mask.Dst || mask.Dst == shift.Dst {
		return 0, false
	}
	n, v := e.f.Sources[amount.Source].Wasm.Bits, e.f.Sources[mask.Source].Wasm.Bits
	if !wide {
		n, v = uint64(uint32(n)), uint64(uint32(v))
	}
	if v == 0 || v&(v+1) != 0 {
		return 0, false
	}
	n &= uint64(width - 1)
	maskLen := uint32(bits.Len64(v))
	if shift.Op == shrS && uint32(n)+maskLen > width {
		return 0, false
	}
	effectiveLen := min(maskLen, width-uint32(n))
	if effectiveLen == 0 {
		return 0, false
	}
	end, dst := pc+3, and.Dst
	if end+1 < e.codeLimit() && (end+1)/256 == pc/256 {
		next := e.f.Code[end+1]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == and.Dst {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if _, ok := e.registers[local]; ok {
				end++
				dst = local
			}
		}
	}
	l, lok := e.registers[shift.A]
	d, dok := e.registers[dst]
	if !lok || !dok {
		return 0, false
	}
	overwrites := func(start int, slot slots.Slot) bool {
		for _, in := range e.f.Code[start : end+1] {
			if in.Dst == slot || (in.Op == 0x21 || in.Op == 0x22) && slots.Slot(e.f.Sources[in.Source].Wasm.A) == slot {
				return true
			}
		}
		return e.overwrittenBeforeExit(end+1, slot)
	}
	if !overwrites(pc+3, shift.Dst) && !e.isDeadTemp(pc+1, shift.Dst, 1) {
		return 0, false
	}
	word := uint32(0x53000000) | uint32(n)<<16 | (uint32(n)+effectiveLen-1)<<10
	if wide {
		word |= 1<<31 | 1<<22
	}
	e.a.word(word | uint32(l)<<5 | uint32(d))
	if !overwrites(pc+1, amount.Dst) && !e.isDeadTemp(pc, amount.Dst, 1) {
		e.literal(amount)
	}
	if !overwrites(pc+3, mask.Dst) && !e.isDeadTemp(pc+2, mask.Dst, 1) {
		e.literal(mask)
	}
	if end != pc+3 {
		if !e.isDeadTemp(pc+3, and.Dst, 1) && !e.overwrittenBeforeExit(end+1, and.Dst) {
			e.move(and.Dst, dst)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, dst)
		}
	}
	return end, true
}

// combineSignedBitfield selects ARM64 SBFX/SXTB/SXTH for (x << L) >>_s R
// when 0 < L <= R < width.
func (e *functionEmitter) combineSignedBitfield(pc int) (int, bool) {
	c1, shl, c2, shr := e.f.Code[pc], e.f.Code[pc+1], e.f.Code[pc+2], e.f.Code[pc+3]
	if (c1.Op != 0x41 && c1.Op != 0x42) || c2.Op != c1.Op {
		return 0, false
	}
	wide := c1.Op == 0x42
	shlOp, shrOp, width := uint32(0x74), uint32(0x75), uint32(32)
	if wide {
		shlOp, shrOp, width = 0x86, 0x87, 64
	}
	if shl.Op != shlOp || shr.Op != shrOp ||
		shl.B != c1.Dst || shl.A == c1.Dst ||
		shr.A != shl.Dst || shr.B != c2.Dst || c2.Dst == shl.Dst {
		return 0, false
	}
	leftShift := uint32(e.f.Sources[c1.Source].Wasm.Bits) & (width - 1)
	rightShift := uint32(e.f.Sources[c2.Source].Wasm.Bits) & (width - 1)
	if leftShift == 0 || leftShift > rightShift || rightShift >= width {
		return 0, false
	}
	end, dst := pc+3, shr.Dst
	if end+1 < e.codeLimit() && (end+1)/256 == pc/256 {
		next := e.f.Code[end+1]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == shr.Dst {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			if _, ok := e.registers[local]; ok {
				end++
				dst = local
			}
		}
	}
	l, lok := e.registers[shl.A]
	d, dok := e.registers[dst]
	if !lok || !dok {
		return 0, false
	}
	overwrites := func(start int, slot slots.Slot) bool {
		for _, in := range e.f.Code[start : end+1] {
			if in.Dst == slot || (in.Op == 0x21 || in.Op == 0x22) && slots.Slot(e.f.Sources[in.Source].Wasm.A) == slot {
				return true
			}
		}
		return e.overwrittenBeforeExit(end+1, slot)
	}
	if !overwrites(pc+3, shl.Dst) && !e.isDeadTemp(pc+1, shl.Dst, 1) {
		return 0, false
	}
	immr := rightShift - leftShift
	imms := width - 1 - leftShift
	word := uint32(0x13000000) | immr<<16 | imms<<10
	if wide {
		word |= 1<<31 | 1<<22
	}
	e.a.word(word | uint32(l)<<5 | uint32(d))
	if !overwrites(pc+1, c1.Dst) && !e.isDeadTemp(pc, c1.Dst, 1) {
		e.literal(c1)
	}
	if !overwrites(pc+3, c2.Dst) && !e.isDeadTemp(pc+2, c2.Dst, 1) {
		e.literal(c2)
	}
	if end != pc+3 {
		if !e.isDeadTemp(pc+3, shr.Dst, 1) && !e.overwrittenBeforeExit(end+1, shr.Dst) {
			e.move(shr.Dst, dst)
		}
		if !e.isDeadTemp(end, e.f.Code[end].Dst, 0) && !e.overwrittenBeforeExit(end+1, e.f.Code[end].Dst) {
			e.move(e.f.Code[end].Dst, dst)
		}
	}
	return end, true
}
