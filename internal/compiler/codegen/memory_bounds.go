package codegen

import (
	"math"
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type boundedValue struct {
	max      uint64
	constant bool
}
type memoryRegion struct {
	end       int
	proven    map[int]bool
	guards    map[int]memoryGuard
	guarded   uint32
	addresses map[int]memoryAddress
	elided    map[int]bool
	loop      *nativeLoop
	heap      *structLoop
	unroll    *memoryUnroll
	values    *loopValuePlans
	copies    *loopFrameCopies
	predicate *loopPredicate
	operands  map[int]memoryOperand
	cache     *loopMemoryValue
	globals   *loopGlobals
	scales    map[int]byte
	atomics   map[int]provenAtomic
}

func (e *functionEmitter) codeLimit() int {
	limit := len(e.f.Code)
	if e.regionLimit != 0 {
		limit = min(limit, e.regionLimit)
	}
	if e.nativeRegionLimit != 0 {
		limit = min(limit, e.nativeRegionLimit)
	}
	if e.frameCopyLimit != 0 {
		limit = min(limit, e.frameCopyLimit)
	}
	if e.allocationLimit != 0 {
		limit = min(limit, e.allocationLimit)
	}
	return limit
}

// A bounded local abstract interpretation, never a speculative loop invariant.
// Facts start unknown at every CFG entry, helper, growth and poll boundary. Each
// region has at most 256 instructions, so compiler work stays linear in input.
func (e *functionEmitter) memoryRegions() map[int]memoryRegion {
	if !e.unmetered || !e.usesMemory || e.memoryMinimum == 0 || e.memoryViews && !e.sharedDefaultMemory {
		return nil
	}
	hasMem := false
	for _, in := range e.f.Code {
		if isMemoryAccess(in.Op) || e.nativeThreads && isAtomicMemoryAccess(in.Op) {
			hasMem = true
			if e.f.Slots[in.A] == wasm.I64 || e.f.SourceMemoryOffsetHigh(in.Source) != 0 {
				return nil // Existing affine proofs are specifically modulo i32.
			}
		}
	}
	if !hasMem {
		return nil
	}
	starts := make([]bool, len(e.f.Code))
	starts[0] = true
	for _, edge := range e.f.Edges {
		starts[edge.PC] = true
	}
	for i, in := range e.f.Code {
		if i%256 == 0 {
			starts[i] = true
		}
		if !plainOpcode(in.Op) && i+1 < len(starts) {
			starts[i+1] = true
		}
	}
	regions := map[int]memoryRegion{}
	var boundsTab i32BoundsTable
	var operandVals []memoryOperand
	var operandGen []uint32
	var operandEpoch uint32
	for start := 0; start < len(e.f.Code); {
		end := start
		regionMem := false
		for end < len(e.f.Code) && (plainOpcode(e.f.Code[end].Op) || e.isRegionAtomic(e.f.Code[end])) && (end == start || !starts[end]) {
			op := e.f.Code[end].Op
			if isMemoryAccess(op) || e.nativeThreads && isAtomicMemoryAccess(op) {
				regionMem = true
			}
			end++
		}
		if !regionMem {
			if end == start {
				start++
			} else {
				start = end
			}
			continue
		}
		if boundsTab.gen == nil && len(e.f.Slots) != 0 {
			boundsTab.vals = make([]boundedValue, len(e.f.Slots))
			boundsTab.gen = make([]uint32, len(e.f.Slots))
		}
		boundsTab.reset()
		var proven map[int]bool
		var scales map[int]byte
		var atomics map[int]provenAtomic
		candidates := 0
		hasAdd := false
		for pc := start; pc < end; pc++ {
			in := e.f.Code[pc]
			src := e.f.SourceWasm(in.Source)
			a := boundsTab.get(in.A)
			if in.Op == 0x6a {
				hasAdd = true
			}
			if (e.a.arch == "amd64" || e.a.arch == "arm64") && (in.Op == 0x6c || in.Op == 0x74) && pc+1 < end &&
				isMemoryAccess(e.f.Code[pc+1].Op) && e.f.Code[pc+1].A == in.Dst {
				nextOp := e.f.Code[pc+1].Op
				load, size := memoryAccess(nextOp)
				b := boundsTab.get(in.B)
				if load && b.constant {
					shift := b.max & 31
					if in.Op == 0x6c {
						shift = 0
						if b.max != 0 && b.max&(b.max-1) == 0 {
							shift = uint64(bits.TrailingZeros64(b.max))
						}
					}
					validScale := shift >= 1 && shift <= 3
					if e.a.arch == "arm64" {
						validScale = shift >= 1 && shift == uint64(bits.TrailingZeros32(size)) &&
							(!nativeVectorMemoryOpcode(nextOp) || vectorDirectMemory(nextOp))
					}
					if validScale && a.max <= math.MaxUint32>>shift {
						if scales == nil {
							scales = map[int]byte{}
						}
						scales[pc] = byte(shift)
					}
				}
			}
			if isMemoryAccess(in.Op) {
				_, size := memoryAccess(in.Op)
				if a.max+uint64(src.B)+uint64(size) <= e.memoryMinimum {
					if proven == nil {
						proven = map[int]bool{}
					}
					proven[pc] = true
				} else {
					candidates++
				}
			} else if width, _, ok := e.canNativeAtomicMemory(in); ok {
				offset := uint64(src.B)
				if a.max+offset+uint64(width) <= e.memoryMinimum &&
					(width == 1 || a.constant && (a.max+offset)&(uint64(width)-1) == 0) {
					if proven == nil {
						proven = map[int]bool{}
					}
					proven[pc] = true
					if atomics == nil {
						atomics = map[int]provenAtomic{}
					}
					atomics[pc] = provenAtomic{constant: a.constant, address: a.max + offset}
				}
			}
			boundsTab.update(e.f, &e.f.Code[pc])
		}
		var guards map[int]memoryGuard
		var addresses map[int]memoryAddress
		var guarded uint32
		if candidates >= 3 {
			if proven == nil {
				proven = map[int]bool{}
			}
			guards, addresses, guarded = e.memoryGuards(start, end, proven)
		}
		r := memoryRegion{end: end - 1, proven: proven, guards: guards, guarded: guarded, addresses: addresses, scales: scales, atomics: atomics}
		if proof := e.memoryLoop(start, r); proof != nil {
			prev := e.f.Code[r.end]
			flags := prev.Op >= 0x45 && prev.Op <= 0x5a && prev.Dst == e.f.Code[r.end+1].A
			r.loop = &nativeLoop{yes: proof.yes, exit: proof.exit, flags: flags, memory: proof}
			r.proven, r.guards, r.addresses = proof.proven, nil, proof.addresses
			r.elided = e.deadAddressTemps(start, end, r)
			r.guarded = uint32(len(r.proven))
		} else {
			if e.guardedMemory && len(guards) != 0 {
				for pc := range addresses {
					delete(proven, pc)
				}
				r.guards, r.addresses, r.guarded = nil, nil, 0
			}
			if len(r.guards) != 0 {
				r.elided = e.deadAddressTemps(start, end, r)
			} else if hasAdd && len(r.proven) != 0 {
				e.foldProvenAddressBias(start, end, &r, &boundsTab)
			}
			r.unroll = e.memoryUnroll(start, r)
		}
		if len(r.proven) != 0 {
			if operandGen == nil && len(e.f.Slots) != 0 {
				operandVals = make([]memoryOperand, len(e.f.Slots))
				operandGen = make([]uint32, len(e.f.Slots))
			}
			operandEpoch++
			r.operands = e.memoryOperandFactsScratch(start, end, r, operandVals, operandGen, operandEpoch)
		}
		if len(proven) != 0 || r.loop != nil {
			regions[start] = r
		}
		start = end
	}
	return regions
}

// Only uninterrupted normal entry consumes these proofs. Every interior PC is
// emitted again on a cold path, with all bounds checks, until the next region.
// Thus direct resumption never inherits facts from instructions it did not run.
func (e *functionEmitter) emitMemoryRegion(start int, r memoryRegion, pcs []int, out *CompiledFunction) {
	out.GuardedAccesses += r.guarded
	if r.unroll != nil {
		e.emitMemoryUnroll(start, r, pcs, out)
		return
	}
	if r.loop != nil {
		e.emitNativeLoop(start, r, pcs, out)
		return
	}
	out.DeadScalarOps += uint32(len(r.elided))
	e.emitMemoryRegionRange(start, r.end, r, pcs, out)
}

func (e *functionEmitter) emitMemoryRegionRange(start, end int, r memoryRegion, pcs []int, out *CompiledFunction) {
	previousLimit := e.allocationLimit
	e.regionLimit = end + 1
	e.regionEnd = r.end + 1
	e.provenPCs = r.proven
	e.memoryOperands = r.operands
	e.memoryScales = r.scales
	e.guardPCs = r.guards
	e.addresses, e.elidedPCs = r.addresses, r.elided
	e.regionPredicate = r.predicate
	e.structLoop = r.heap
	e.vectorAliases = map[slots.Slot]slots.Slot{}
	defer func() {
		e.frameAliases, e.deferredFrameSlots = nil, nil
		e.frameCopyLimit = 0
		e.allocationLimit = previousLimit
		e.regionLimit = 0
		e.regionEnd = 0
		e.provenPCs = nil
		e.memoryOperands = nil
		e.memoryScales = nil
		e.guardPCs = nil
		e.vectorAliases = nil
		e.addresses = nil
		e.elidedPCs = nil
		e.regionPredicate = nil
		e.structLoop = nil
	}()
	var boundaries []int
	coalesced := e.coalescedRegisterSlots()
	for pc := start; pc <= end; pc++ {
		if r.copies != nil && r.copies.boundary[pc-r.copies.first] {
			boundaries = append(boundaries, pc)
		}
		if r.values != nil && pc > start && r.values.at(pc) != r.values.at(pc-1) {
			boundaries = append(boundaries, pc)
		}
		in := e.f.Code[pc]
		local := slots.NoSlot
		if in.Op == 0x21 || in.Op == 0x22 {
			local = slots.Slot(e.f.SourceA(in.Source))
		}
		// Selectors may extend copy reads or advance a following local write.
		// Split at every shared-home write. When an arithmetic/vector consumer
		// writes a coalesced destination without being a copy/literal/set, keep
		// pc reachable from preceding non-coalesced copies/literals (such as
		// pooledVector) while still placing a boundary at pc+1.
		if coalesced[in.Dst] || coalesced[local] {
			if coalesced[local] || in.Op == 0x20 || in.Op == 0x21 || in.Op == 0x22 ||
				(in.Op >= 0x41 && in.Op <= 0x44) || in.Op == 0xfd000c {
				boundaries = append(boundaries, pc, pc+1)
			} else {
				boundaries = append(boundaries, pc+1)
			}
			continue
		}
		if r.cache != nil && (pc == r.cache.load || pc == r.cache.store) {
			boundaries = append(boundaries, pc, pc+1)
		}
		_, guard := r.guards[pc]
		_, address := r.addresses[pc]
		// Every remapped access must reach memoryAt; earlier copy/vector
		// selection cannot consume it using the original address operand.
		if guard || address || r.elided[pc] || e.isRegionAtomic(in) || in.Op == 0x23 || in.Op == 0x24 {
			boundaries = append(boundaries, pc)
			if e.isRegionAtomic(in) || in.Op == 0x23 || in.Op == 0x24 {
				boundaries = append(boundaries, pc+1)
			}
		}
	}
	next := 0
	for pc := start; pc <= end; pc++ {
		if r.copies != nil {
			e.frameAliases = r.copies.aliases[pc-r.copies.first]
			e.deferredFrameSlots = r.copies.deferred
			e.frameCopyLimit = min(end+1, r.copies.next[pc-r.copies.first])
		}
		if r.values != nil {
			e.transitionRegisters(r.values.at(pc))
			e.allocationLimit = min(end+1, r.values.next[pc-r.values.first])
		}
		if guard, ok := r.guards[pc]; ok {
			cold := e.targetPC(pcs, pc)
			if pc == start {
				cold = e.a.label()
				e.memoryFallbacks = append(e.memoryFallbacks, memoryFallback{cold, pc, e.currentRegisterPlan()})
			}
			e.emitMemoryGuard(guard, cold)
			out.MemoryGuards++
		}
		for next < len(boundaries) && boundaries[next] <= pc {
			next++
		}
		e.regionLimit = end + 1
		if next < len(boundaries) {
			e.regionLimit = boundaries[next]
		}
		in := e.f.Code[pc]
		if r.elided[pc] {
			continue
		}
		if r.cache != nil && pc == r.cache.load {
			e.loadLoopMemoryValue(in, r.cache)
			continue
		}
		if r.cache != nil && pc == r.cache.store {
			e.memoryAt(in, true, e.f.SourceMemoryOffset(in.Source), r.operands[pc])
			e.storeLoopMemoryValue(in, r.cache)
			continue
		}
		if address, ok := r.addresses[pc]; ok {
			in.A = address.local
			e.memoryAt(in, true, address.offset, r.operands[pc])
			continue
		}
		if end, ok := e.reassociateVectorAdd(pc, start, end, r, out); ok {
			pc = end
			continue
		}
		if end, ok := e.combinePlain(pc, start, out); ok {
			pc = end
			continue
		}
		if isMemoryAccess(in.Op) {
			e.memoryAt(in, r.proven[pc], e.f.SourceMemoryOffset(in.Source), r.operands[pc])
			continue
		}
		if e.isRegionAtomic(in) {
			e.atomicInstructionAt(in, uint32(pc), r.proven[pc], r.atomics[pc])
			out.NativeAtomics++
			continue
		}
		if r.heap != nil && e.heapInstruction(in) {
			out.NativeHeap++
			continue
		}
		if in.Op == 0x23 || in.Op == 0x24 {
			if offset, _, ok := globalCell(e.f, in, e.config); ok {
				if g := r.globals.at(offset); g != nil {
					if in.Op == 0x23 {
						e.emitLoopGlobalGet(in, g)
					} else {
						e.emitLoopGlobalSet(in, g)
					}
					out.NativeGlobals++
					continue
				}
				if e.globalInstruction(in, e.config) {
					out.NativeGlobals++
					continue
				}
			}
		}
		if r.globals != nil {
			in.A = r.globals.forwardOperand(pc, in.A)
			in.B = r.globals.forwardOperand(pc, in.B)
			in.C = r.globals.forwardOperand(pc, in.C)
		}
		e.plain(in, r.proven[pc])
	}
}

func (e *functionEmitter) isRegionAtomic(in slots.Instruction) bool {
	_, _, ok := e.canNativeAtomicMemory(in)
	return ok
}

// A constant needs no physical slot when the consuming instruction encodes it
// and normal execution overwrites that slot before any observation or exit.
type deadImmediate struct {
	in       slots.Instruction
	end      int
	original slots.Slot
	value    uint64
}

func (e *functionEmitter) planDeadImmediate(pc int) (deadImmediate, bool) {
	constant := e.f.Code[pc]
	if (constant.Op != 0x41 && constant.Op != 0x42) || pc+1 >= e.codeLimit() {
		return deadImmediate{}, false
	}
	in := e.f.Code[pc+1]
	if in.B != constant.Dst || in.A == constant.Dst {
		return deadImmediate{}, false
	}
	end, dst := pc+1, in.Dst
	if pc+2 < e.codeLimit() {
		next := e.f.Code[pc+2]
		local := slots.Slot(e.f.SourceA(next.Source))
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == in.Dst {
			if _, ok := e.registers[local]; ok {
				end, dst = pc+2, local
			}
		}
	}
	if constant.Dst != dst && !e.overwrittenBeforeExit(end+1, constant.Dst) {
		return deadImmediate{}, false
	}
	forwarded := in
	forwarded.Dst = dst
	v := e.f.SourceBits(constant.Source)
	return deadImmediate{forwarded, end, in.Dst, v}, true
}

func (e *functionEmitter) combineDeadImmediate(pc int) (int, bool) {
	p, ok := e.planDeadImmediate(pc)
	if !ok {
		return 0, false
	}
	if !e.registerImmediate(p.in.Op, p.in.Dst, p.in.A, p.value) && !e.frameImmediate(p.in.Op, p.in.Dst, p.in.A, p.value) && !e.pooledInteger(p.in, p.value) {
		return 0, false
	}
	if p.in.Dst != p.original && !e.overwrittenBeforeExit(p.end+1, p.original) {
		e.move(p.original, p.in.Dst)
	}
	if p.end != pc+1 && !e.overwrittenBeforeExit(p.end+1, e.f.Code[p.end].Dst) {
		e.move(e.f.Code[p.end].Dst, p.in.Dst)
	}
	return p.end, true
}

type i32BoundsTable struct {
	vals  []boundedValue
	gen   []uint32
	epoch uint32
}

func (t *i32BoundsTable) reset() {
	t.epoch++
}

func (t *i32BoundsTable) get(s slots.Slot) boundedValue {
	if int(s) < len(t.gen) && t.gen[s] == t.epoch {
		return t.vals[s]
	}
	return boundedValue{max: math.MaxUint32}
}

func (t *i32BoundsTable) lookup(s slots.Slot) (boundedValue, bool) {
	if int(s) < len(t.gen) && t.gen[s] == t.epoch {
		return t.vals[s], true
	}
	return boundedValue{max: math.MaxUint32}, false
}

func (t *i32BoundsTable) set(s slots.Slot, v boundedValue) {
	if int(s) < len(t.gen) {
		t.gen[s] = t.epoch
		t.vals[s] = v
	}
}

func (t *i32BoundsTable) update(f *slots.Function, in *slots.Instruction) {
	src := f.SourceWasm(in.Source)
	var v boundedValue
	if in.Op == 0x20 {
		v = t.get(slots.Slot(src.A))
	} else {
		v = evalI32Bounds(in.Op, src, t.get(in.A), t.get(in.B))
	}
	if in.Op == 0x21 || in.Op == 0x22 {
		t.set(slots.Slot(src.A), v)
	}
	if in.Dst != slots.NoSlot {
		t.set(in.Dst, v)
	}
}

func evalI32Bounds(op uint32, src module.Instr, a, b boundedValue) boundedValue {
	v := boundedValue{max: math.MaxUint32}
	switch op {
	case 0x21, 0x22:
		v = a
	case 0x41:
		v = boundedValue{uint64(uint32(src.Bits)), true}
	case 0x6a:
		if a.max+b.max <= math.MaxUint32 {
			v = boundedValue{a.max + b.max, a.constant && b.constant}
		}
	case 0x6c:
		if a.max*b.max <= math.MaxUint32 {
			v = boundedValue{a.max * b.max, a.constant && b.constant}
		}
	case 0x71:
		if a.constant && b.constant {
			v = boundedValue{a.max & b.max, true}
		} else {
			v.max = min(a.max, b.max)
		}
	case 0x74:
		if b.constant {
			n := b.max & 31
			if a.max <= math.MaxUint32>>n {
				v = boundedValue{a.max << n, a.constant}
			}
		}
	case 0x76:
		if b.constant {
			v = boundedValue{a.max >> (b.max & 31), a.constant}
		}
	case 0x2d:
		v.max = 255
	case 0x2f:
		v.max = 65535
	case 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f:
		v.max = 1
	}
	return v
}

// Both memory proofs and guarded heap-cache hints use the same i32 transfer.
// The caller owns CFG/helper boundaries. Pass the existing instruction by
// address rather than creating an aggregate argument for each compiler step.
func updateI32Bounds(f *slots.Function, in *slots.Instruction, values map[slots.Slot]boundedValue) {
	src := f.SourceWasm(in.Source)
	var v boundedValue
	if in.Op == 0x20 {
		var ok bool
		if v, ok = values[slots.Slot(src.A)]; !ok {
			v = boundedValue{max: math.MaxUint32}
		}
	} else {
		a, ok := values[in.A]
		if !ok {
			a = boundedValue{max: math.MaxUint32}
		}
		b, ok := values[in.B]
		if !ok {
			b = boundedValue{max: math.MaxUint32}
		}
		v = evalI32Bounds(in.Op, src, a, b)
	}
	if in.Op == 0x21 || in.Op == 0x22 {
		values[slots.Slot(src.A)] = v
	}
	if in.Dst != slots.NoSlot {
		values[in.Dst] = v
	}
}

// foldProvenAddressBias folds proven non-wrapping i32 constant biases
// (addr = base + imm, 1 <= imm < 4096) into the immediate offset of proven
// memory accesses when the biased temporary is never observed elsewhere.
// On ARM64 this moves constant offsets onto add x9, x16, #imm (CSE'd across
// accesses by peepholeARM64); on AMD64 it folds directly into SIB displacement.
func (e *functionEmitter) foldProvenAddressBias(start, end int, r *memoryRegion, boundsTab *i32BoundsTable) {
	if len(r.proven) == 0 || (e.a.arch != "arm64" && e.a.arch != "amd64") {
		return
	}
	boundsTab.reset()
	for pc := start; pc < end; pc++ {
		in := e.f.Code[pc]
		if in.Op == 0x6a && pc > start && in.Dst != slots.NoSlot && in.Dst >= slots.Slot(e.f.LocalCount) && !r.elided[pc] {
			prev := e.f.Code[pc-1]
			if prev.Op == 0x41 && prev.Dst == in.B && in.A != in.B && prev.Dst >= slots.Slot(e.f.LocalCount) && !r.elided[pc-1] {
				imm := uint64(uint32(e.f.SourceBits(prev.Source)))
				a, hasA := boundsTab.lookup(in.A)
				if hasA && imm >= 1 && imm < 4096 && a.max+imm <= math.MaxUint32 {
					baseSlot, dst := in.A, in.Dst
					var memUses []int
					valid := true
					dstOverwritten := false
					baseOverwritten := false
					for k := pc + 1; k < end; k++ {
						if r.elided[k] {
							continue
						}
						other := e.f.Code[k]
						local := slots.Slot(e.f.SourceA(other.Source))
						rd, wr := scalarSlotUse(other, local, dst)
						if rd {
							if baseOverwritten || !isMemoryAccess(other.Op) || !r.proven[k] ||
								other.A != dst || other.B == dst || other.C == dst ||
								(nativeVectorMemoryOpcode(other.Op) && !vectorDirectMemory(other.Op)) ||
								e.f.SourceMemoryOffset(other.Source)+imm >= 4096 {
								valid = false
								break
							}
							if _, already := r.addresses[k]; already {
								valid = false
								break
							}
							memUses = append(memUses, k)
						}
						if wr {
							dstOverwritten = true
							break
						}
						if baseSlot != dst {
							if _, bwr := scalarSlotUse(other, local, baseSlot); bwr {
								baseOverwritten = true
							}
						}
					}
					if valid && len(memUses) != 0 && (dstOverwritten || e.tempDeadAfterRegion(dst, end)) {
						// Check whether the constant temp slot prev.Dst is also dead.
						constDead := prev.Dst == dst
						if !constDead {
							for k := pc + 1; k < end; k++ {
								if r.elided[k] {
									continue
								}
								other := e.f.Code[k]
								rd, wr := scalarSlotUse(other, slots.Slot(e.f.SourceA(other.Source)), prev.Dst)
								if rd {
									break
								}
								if wr {
									constDead = true
									break
								}
							}
							if !constDead {
								constDead = e.tempDeadAfterRegion(prev.Dst, end)
							}
						}
						if r.elided == nil {
							r.elided = map[int]bool{}
						}
						if r.addresses == nil {
							r.addresses = map[int]memoryAddress{}
						}
						r.elided[pc] = true
						if constDead {
							r.elided[pc-1] = true
						}
						for _, k := range memUses {
							r.addresses[k] = memoryAddress{
								local:  baseSlot,
								offset: e.f.SourceMemoryOffset(e.f.Code[k].Source) + imm,
							}
						}
						// pc was elided; do not overwrite values[dst] with the biased bound.
						continue
					}
				}
			}
		}
		boundsTab.update(e.f, &e.f.Code[pc])
	}
}

// tempDeadAfterRegion conservatively proves that a temporary slot (>= LocalCount)
// is never read before being overwritten or returning along every outgoing CFG
// edge from a region ending at end.
func (e *functionEmitter) tempDeadAfterRegion(slot slots.Slot, end int) bool {
	if slot < slots.Slot(e.f.LocalCount) || end >= len(e.f.Code) {
		return false
	}
	in := e.f.Code[end]
	if in.Op < slots.ControlBase {
		return false
	}
	kind := ir.TermKind(in.Op - slots.ControlBase)
	if kind == ir.Return {
		for _, a := range e.f.Args[in.Extra : in.Extra+in.Count] {
			if a == slot {
				return false
			}
		}
		return true
	}
	if kind == ir.Trap {
		return true
	}
	if kind != ir.If && kind != ir.Jump {
		return false
	}
	if kind == ir.If && in.A == slot {
		return false
	}
	for i := uint32(0); i < in.Count; i++ {
		edge := e.f.Edges[in.Extra+i]
		if edge.Count != 0 {
			return false
		}
		dead := false
		for k := int(edge.PC); k < len(e.f.Code) && k < int(edge.PC)+16; k++ {
			op := e.f.Code[k]
			if op.Op >= slots.ControlBase {
				tk := ir.TermKind(op.Op - slots.ControlBase)
				if tk == ir.Return {
					used := false
					for _, a := range e.f.Args[op.Extra : op.Extra+op.Count] {
						if a == slot {
							used = true
							break
						}
					}
					dead = !used
				} else if tk == ir.Trap {
					dead = true
				}
				break
			}
			if !plainOpcode(op.Op) {
				break
			}
			rd, wr := scalarSlotUse(op, slots.Slot(e.f.SourceA(op.Source)), slot)
			if rd {
				break
			}
			if wr {
				dead = true
				break
			}
		}
		if !dead {
			return false
		}
	}
	return true
}
