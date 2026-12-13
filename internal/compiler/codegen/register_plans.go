package codegen

import (
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Immutable mappings describe each native program point, including late exits.
// All value classes reach their canonical frame slots at driver boundaries.
// Immutable constants and runtime metadata retain function-wide registers.
type registerPlan struct {
	homes   map[slots.Slot]byte
	floats  map[slots.Slot]byte
	vectors map[slots.Slot]byte
	slots   []slots.Slot
	shared  bool
}

func (e *functionEmitter) currentRegisterPlan() *registerPlan {
	if e.registerPlan == nil && (len(e.registers) != 0 || len(e.registerSlots) != 0) {
		e.registerPlan = &registerPlan{homes: e.registers, floats: e.floatRegisters, vectors: e.vectorRegisters, slots: e.registerSlots}
	}
	return e.registerPlan
}
func (e *functionEmitter) useRegisterPlan(plan *registerPlan) {
	e.registerPlan = plan
	if plan == nil {
		e.registers = nil
		e.floatRegisters, e.vectorRegisters = nil, nil
		e.registerSlots = nil
		return
	}
	e.registers, e.registerSlots = plan.homes, plan.slots
	e.floatRegisters, e.vectorRegisters = plan.floats, plan.vectors
}

// Spill all displaced words before loading any new home. Equal homes keep
// their complete current value; no transition clobbers a still-needed source.
func registerLocation(p *registerPlan, s slots.Slot) (byte, byte) {
	if p != nil {
		if r, ok := p.homes[s]; ok {
			return 1, r
		}
		if r, ok := p.floats[s]; ok {
			return 2, r
		}
		if r, ok := p.vectors[s]; ok {
			return 3, r
		}
	}
	return 0, 0
}

func (e *functionEmitter) transitionRegisters(next *registerPlan) {
	e.transitionRegistersAt(next, -1)
}

func (e *functionEmitter) allocationBlockEnd(pc int) int {
	if len(e.allocationStarts) == 0 {
		return len(e.f.Code)
	}
	i, _ := slices.BinarySearch(e.allocationStarts, pc+1)
	if i < len(e.allocationStarts) {
		return e.allocationStarts[i]
	}
	return len(e.f.Code)
}

func (e *functionEmitter) overwrittenAtTarget(targetPC int, slot slots.Slot) bool {
	if !e.unmetered || targetPC < 0 || targetPC >= len(e.f.Code) || targetPC%256 == 0 || slot == slots.NoSlot || e.regionStarts[targetPC] {
		return false
	}
	limit := e.allocationBlockEnd(targetPC)
	if capLimit := targetPC + 32; capLimit < limit {
		limit = capLimit
	}
	scan := functionEmitter{
		a:               e.a,
		f:               e.f,
		unmetered:       e.unmetered,
		guardedMemory:   e.guardedMemory,
		allocationPlans: e.allocationPlans,
		allocationLimit: limit,
		pollCache:       e.ensurePollCache(),
	}
	return scan.overwrittenBeforeExit(targetPC, slot)
}

func (e *functionEmitter) deadAtTarget(targetPC int, slot slots.Slot) bool {
	if targetPC < 0 || slot == slots.NoSlot {
		return false
	}
	if e.blockLiveIn != nil && e.unmetered && targetPC%256 != 0 && int(slot) < len(e.f.Slots) && !e.f.Slots[slot].IsReference() &&
		(e.valueFlow == nil || !e.valueFlow.remapped[slot]) {
		if blk, found := slices.BinarySearch(e.allocationStarts, targetPC); found && blk < len(e.blockLiveIn) {
			if w := int(slot) / 64; w < e.blockLiveWords && e.blockLiveIn[blk][w]&(uint64(1)<<(uint(slot)&63)) == 0 {
				return true
			}
		}
	}
	return e.overwrittenAtTarget(targetPC, slot)
}

func (e *functionEmitter) transitionRegistersAt(next *registerPlan, targetPC int) {
	previous := e.currentRegisterPlan()
	if previous == next {
		return
	}
	clear(e.vectorAliases)
	e.registers, e.floatRegisters, e.vectorRegisters = nil, nil, nil
	parallel := previous != nil && next != nil && !previous.shared && !next.shared
	var intDsts, intSrcs [24]byte
	intMoves := 0
	var fpDsts, fpSrcs [32]byte
	fpMoves := 0
	if previous != nil {
		for _, s := range previous.slots {
			kind, r := registerLocation(previous, s)
			nextKind, nextReg := registerLocation(next, s)
			if kind == nextKind && r == nextReg {
				continue
			}
			if e.deadAtTarget(targetPC, s) {
				continue
			}
			if parallel && kind == nextKind && kind != 0 {
				if kind == 1 && intMoves < len(intDsts) {
					intDsts[intMoves], intSrcs[intMoves] = nextReg, r
					intMoves++
					continue
				}
				if (kind == 2 || kind == 3) && fpMoves < len(fpDsts) {
					fpDsts[fpMoves], fpSrcs[fpMoves] = nextReg, r
					fpMoves++
					continue
				}
			}
			switch kind {
			case 1:
				e.frameRegister(s, r, false, true)
			case 2:
				e.frameRegister(s, r, true, true)
			case 3:
				e.vectorMemory(s, r, true)
			}
		}
	}
	if intMoves != 0 {
		e.emitParallelMoves(intDsts[:intMoves], intSrcs[:intMoves], e.operandRegister(0))
	}
	if fpMoves != 0 {
		e.emitParallelFloatMoves(fpDsts[:fpMoves], fpSrcs[:fpMoves], 0)
	}
	if next != nil {
		for _, s := range next.slots {
			kind, r := registerLocation(next, s)
			oldKind, oldReg := registerLocation(previous, s)
			if kind == oldKind && r == oldReg {
				continue
			}
			if parallel && kind == oldKind && oldKind != 0 {
				// Already transferred via register-to-register parallel move (or skipped as dead).
				continue
			}
			if e.deadAtTarget(targetPC, s) {
				continue
			}
			switch kind {
			case 1:
				e.frameRegister(s, r, false, false)
			case 2:
				e.frameRegister(s, r, true, false)
			case 3:
				e.vectorMemory(s, r, false)
			}
		}
	}
	e.useRegisterPlan(next)
}

// Bounded loop-local priorities reuse the ordinary slot-use model. Keeping
// common homes avoids register permutations; only genuinely displaced homes
// cross the canonical frame. Compilation work scales with the region, not
// with the number of unused slots or the whole function for each loop.
func (e *functionEmitter) loopRegisterPlan(start int, r memoryRegion) *registerPlan {
	old := e.currentRegisterPlan()
	if old == nil || r.loop == nil && r.unroll == nil {
		return nil
	}
	extra := e.loopAuxiliaryRegisters(start, r)
	extra = append(extra, e.loopCallRegisters(start, r)...)
	var proof *memoryLoop
	if r.loop != nil {
		proof = r.loop.memory
	}
	if proof == nil && len(extra) == 0 {
		return nil
	}
	weights := map[slots.Slot]uint64{}
	collectSlotPriorities(e.f, map[int]memoryRegion{start: r}, nil, start, r.end+2, false, func(s slots.Slot, w uint64) {
		if s != slots.NoSlot && e.f.Slots[s] != wasm.F32 && e.f.Slots[s] != wasm.F64 && e.f.Slots[s] != wasm.V128 {
			weights[s] += w
		}
	})
	candidates := make([]registerCandidate, 0, len(weights))
	for s, w := range weights {
		if w != 0 {
			candidates = append(candidates, registerCandidate{key: uint64(s), weight: w})
		}
	}
	slices.SortFunc(candidates, compareRegisterCandidates)
	pool := append(e.integerRegisterPool(), extra...)
	if len(candidates) > len(pool) {
		candidates = candidates[:len(pool)]
	}
	selected := map[slots.Slot]bool{}
	var before, after uint64
	for s, w := range weights {
		if _, ok := old.homes[s]; ok {
			before += w
		}
	}
	for _, c := range candidates {
		selected[slots.Slot(c.key)] = true
		after += c.weight
	}
	if after <= before {
		return nil
	}
	homes := map[slots.Slot]byte{}
	var used [32]bool
	for _, c := range candidates {
		s := slots.Slot(c.key)
		if reg, ok := old.homes[s]; ok {
			homes[s] = reg
			used[reg] = true
		}
	}
	for _, c := range candidates {
		s := slots.Slot(c.key)
		if _, ok := homes[s]; ok {
			continue
		}
		for _, reg := range pool {
			if !used[reg] {
				homes[s] = reg
				used[reg] = true
				break
			}
		}
	}
	// Spare homes retain other function values for free when possible.
	for _, s := range old.slots {
		if reg, ok := old.homes[s]; ok && !used[reg] {
			homes[s] = reg
			used[reg] = true
		}
	}
	var transfers uint64
	for s, reg := range old.homes {
		other, ok := homes[s]
		if !ok || other != reg {
			transfers++
		}
	}
	for s, reg := range homes {
		other, ok := old.homes[s]
		if !ok || other != reg {
			transfers++
		}
	}
	iterations := uint64(1)
	if r.unroll != nil {
		iterations = uint64(r.unroll.copies)
	} else if proof != nil {
		iterations = uint64(proof.limit) / uint64(proof.stride)
	}
	if iterations*(after-before) <= 2*transfers {
		return nil
	}
	plan := &registerPlan{homes: homes, floats: old.floats, vectors: old.vectors}
	for _, s := range old.slots {
		if _, ok := old.homes[s]; !ok {
			plan.slots = append(plan.slots, s)
		}
	}
	for _, c := range candidates {
		plan.slots = append(plan.slots, slots.Slot(c.key))
	}
	for _, s := range old.slots {
		if _, ok := homes[s]; ok && !selected[s] {
			plan.slots = append(plan.slots, s)
		}
	}
	return plan
}
