package codegen

import (
	"cmp"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Backward CFG edges provide bounded priority hints, not correctness proofs.
// Merge latches with the same header; cap overlapping/nested interval weights.
// Pathological shared edge lists fall back to uniform priorities.
func instructionFrequencies(f *slots.Function) []uint64 {
	return instructionFrequenciesScratch(f, nil)
}

func instructionFrequenciesScratch(f *slots.Function, scratch *Compiler) []uint64 {
	if len(f.Edges) == 0 {
		return nil
	}
	var ends []uint32
	if scratch != nil && cap(scratch.freqEnds) >= len(f.Code) {
		ends = scratch.freqEnds[:len(f.Code)]
		clear(ends)
	} else {
		ends = make([]uint32, len(f.Code))
		if scratch != nil {
			scratch.freqEnds = ends
		}
	}
	work := uint64(len(f.Code)+len(f.Edges)) * 4
	found := false
	for pc, in := range f.Code {
		if !registerBranch(in.Op) {
			continue
		}
		if uint64(in.Count) > work {
			return nil
		}
		work -= uint64(in.Count)
		for _, edge := range f.Edges[in.Extra : in.Extra+in.Count] {
			if edge.PC <= uint32(pc) {
				ends[edge.PC] = max(ends[edge.PC], uint32(pc+1))
				found = true
			}
		}
	}
	if !found {
		return nil
	}
	var delta []int32
	if scratch != nil && cap(scratch.freqDelta) >= len(f.Code)+1 {
		delta = scratch.freqDelta[:len(f.Code)+1]
		clear(delta)
	} else {
		delta = make([]int32, len(f.Code)+1)
		if scratch != nil {
			scratch.freqDelta = delta
		}
	}
	for start, end := range ends {
		if end != 0 {
			delta[start]++
			delta[end]--
		}
	}
	var frequencies []uint64
	if scratch != nil && cap(scratch.frequencies) >= len(f.Code) {
		frequencies = scratch.frequencies[:len(f.Code)]
	} else {
		frequencies = make([]uint64, len(f.Code))
		if scratch != nil {
			scratch.frequencies = frequencies
		}
	}
	depth := int32(0)
	for pc := range frequencies {
		depth += delta[pc]
		frequencies[pc] = uint64(1) << uint(min(depth, 3)*3)
	}
	return frequencies
}

func (e *functionEmitter) instructionFrequencies() []uint64 {
	if !e.frequenciesReady {
		e.frequencies = instructionFrequenciesScratch(e.f, e.scratch)
		e.frequenciesReady = true
	}
	return e.frequencies
}

func frequency(weights []uint64, pc int) uint64 {
	if weights == nil {
		return 1
	}
	return weights[pc]
}

func slotPriorities(f *slots.Function, regions map[int]memoryRegion, frequencies []uint64) []uint64 {
	weights := make([]uint64, len(f.Slots))
	collectSlotPriorities(f, regions, frequencies, 0, len(f.Code), true, func(s slots.Slot, w uint64) {
		if s != slots.NoSlot {
			weights[s] += w
		}
	})
	return weights
}

func collectSlotPriorities(f *slots.Function, regions map[int]memoryRegion, frequencies []uint64, start, end int, tuples bool, use func(slots.Slot, uint64)) {
	move := func(dst, src slots.Slot, w uint64) {
		if dst != slots.NoSlot && dst != src {
			use(dst, w)
			use(src, w)
		}
	}
	// Account for all tuples/moves once, including diagnostic-only entries.
	if tuples {
		for _, s := range f.Args {
			use(s, 1)
		}
		for _, m := range f.Moves {
			use(m.Src, 1)
			use(m.Dst, 1)
		}
	}
	work := uint64(end-start) * 8
	if tuples {
		work += uint64(len(f.Args)+len(f.Moves)+len(f.Edges)) * 8
	}
	region := memoryRegion{end: -1}
	for pc := start; pc < end; pc++ {
		in := f.Code[pc]
		if next, ok := regions[pc]; ok {
			region = next
		} else if pc > region.end {
			region = memoryRegion{end: -1}
		}
		if region.elided[pc] {
			continue
		}
		w := frequency(frequencies, pc)
		if guard, ok := region.guards[pc]; ok {
			use(guard.address, w)
		}
		if address, ok := region.addresses[pc]; ok {
			in.A = address.local
		}
		if in.Op >= 0x20 && in.Op <= 0x22 {
			local := slots.Slot(f.Sources[in.Source].Wasm.A)
			if in.Op == 0x20 {
				move(in.Dst, local, w)
			} else {
				move(local, in.A, w)
				if in.Dst != local {
					move(in.Dst, in.A, w)
				}
			}
			continue
		}
		use(in.A, w)
		use(in.B, w)
		use(in.C, w)
		use(in.Dst, w)
		if w == 1 {
			continue
		}
		if in.Op >= 0x10 && in.Op <= 0x15 || in.Op == slots.ControlBase+uint32(ir.Return) || module.IsWideArithmetic(in.Op) {
			count := uint64(in.Count)
			if in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x14 || module.IsWideArithmetic(in.Op) {
				count += uint64(len(f.Sources[in.Source].Outputs))
			}
			if count <= work {
				work -= count
				for _, s := range f.Args[uint64(in.Extra) : uint64(in.Extra)+count] {
					use(s, w-1)
				}
			}
		} else if in.Op >= slots.ControlBase+uint32(ir.Jump) && (in.Op <= slots.ControlBase+uint32(ir.Table) || in.Op == slots.ControlBase+uint32(ir.IfNull)) {
			if uint64(in.Count) > work {
				continue
			}
			work -= uint64(in.Count)
			for _, edge := range f.Edges[in.Extra : in.Extra+in.Count] {
				if uint64(edge.Count) > work {
					break
				}
				work -= uint64(edge.Count)
				for _, m := range f.Moves[edge.Start : edge.Start+edge.Count] {
					use(m.Src, w-1)
					use(m.Dst, w-1)
				}
			}
		}
	}
}

type registerCandidate struct {
	kind        byte
	key, weight uint64
}

func compareRegisterCandidates(a, b registerCandidate) int {
	if n := cmp.Compare(b.weight, a.weight); n != 0 {
		return n
	}
	if n := cmp.Compare(a.kind, b.kind); n != 0 {
		return n
	}
	return cmp.Compare(a.key, b.key)
}

// All immutable integer words compete with scalar homes before the inventory
// fills. Constants/metadata remain in ARM caller registers; FP/vector homes use
// their separate shared physical pool. Every class is stable at every cold PC.
func (e *functionEmitter) allocateRegisters(config Config, regions map[int]memoryRegion) {
	e.selectRegisters(config, regions)
	plan := e.currentRegisterPlan()
	e.useRegisterPlan(nil)
	e.transitionRegisters(plan)
}

func (e *functionEmitter) nonInlinedCallPCs() []int {
	var callPCs []int
	for pc, in := range e.f.Code {
		if in.Op != 0x10 && in.Op != 0x11 && in.Op != 0x14 {
			continue
		}
		if in.Op == 0x10 && e.config.DirectCallees != nil {
			if callee := e.config.DirectCallees[e.f.Sources[in.Source].Wasm.A]; callee != nil &&
				(CanExpandLeaf(callee, e.config.DirectCallees) || e.guardedMemory && CanExpandGuardedLeaf(callee, e.config.DirectCallees)) {
				continue
			}
		}
		callPCs = append(callPCs, pc)
	}
	return callPCs
}

func (e *functionEmitter) slotsCrossingCalls() []bool {
	if e.a.arch != "arm64" || !e.hasCalls || !e.unmetered || !e.frameRegisters {
		return nil
	}
	if !e.calleeSavedCalls && len(e.config.FastLeafCallees) == 0 && len(e.config.FastLeafIndirectSigs) == 0 {
		return nil
	}
	callPCs := e.nonInlinedCallPCs()
	if len(callPCs) == 0 {
		return nil
	}
	n := len(e.f.Slots)
	first := make([]int, n)
	last := make([]int, n)
	for i := range first {
		first[i] = -1
		last[i] = -1
	}
	touch := func(s slots.Slot, pc int) {
		if s == slots.NoSlot || int(s) >= n {
			return
		}
		if first[s] < 0 {
			first[s] = pc
		}
		if pc > last[s] {
			last[s] = pc
		}
	}
	type pcSpan struct{ lo, hi int }
	var callLoops []pcSpan
	for pc, in := range e.f.Code {
		touch(in.A, pc)
		touch(in.B, pc)
		touch(in.C, pc)
		touch(in.Dst, pc)
		if in.Op >= 0x20 && in.Op <= 0x22 {
			touch(slots.Slot(e.f.Sources[in.Source].Wasm.A), pc)
		}
		if in.Op == 8 || in.Op == 10 || in.Op >= 0x10 && in.Op <= 0x15 || in.Op>>16 == 0xfb || in.Op >= 0xe0 && in.Op <= 0xe6 || in.Op == slots.ControlBase+uint32(ir.Return) || module.IsWideArithmetic(in.Op) {
			count := uint64(in.Count)
			if in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x14 || in.Op>>16 == 0xfb || in.Op >= 0xe0 && in.Op <= 0xe6 || module.IsWideArithmetic(in.Op) {
				count += uint64(len(e.f.Sources[in.Source].Outputs))
			}
			if uint64(in.Extra)+count <= uint64(len(e.f.Args)) {
				for _, s := range e.f.Args[in.Extra : in.Extra+uint32(count)] {
					touch(s, pc)
				}
			}
		} else if registerBranch(in.Op) {
			for _, edge := range e.f.Edges[in.Extra : in.Extra+in.Count] {
				for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
					touch(m.Src, pc)
					touch(m.Dst, pc)
				}
				if int(edge.PC) <= pc {
					idx, _ := slices.BinarySearch(callPCs, int(edge.PC))
					if idx < len(callPCs) && callPCs[idx] <= pc {
						callLoops = append(callLoops, pcSpan{int(edge.PC), pc})
					}
				}
			}
		}
	}
	crosses := make([]bool, n)
	for s := 0; s < n; s++ {
		if first[s] < 0 {
			continue
		}
		if first[s] < last[s] {
			idx, _ := slices.BinarySearch(callPCs, first[s]+1)
			if idx < len(callPCs) && callPCs[idx] < last[s] {
				crosses[s] = true
				continue
			}
		}
		for _, loop := range callLoops {
			if first[s] <= loop.hi && last[s] >= loop.lo {
				crosses[s] = true
				break
			}
		}
	}
	return crosses
}

func (e *functionEmitter) selectRegisters(config Config, regions map[int]memoryRegion) {
	frequencies := e.instructionFrequencies()
	e.heapCaches = nil
	e.prepareAllocationBatch(frequencies)
	weights := slotPriorities(e.f, regions, frequencies)
	e.immediateRegisterCosts(weights, frequencies, regions)
	e.tempRegisterCosts(weights, frequencies, regions)
	e.registerPriorities = weights
	var candidates []registerCandidate
	for s, w := range weights {
		if w != 0 {
			candidates = append(candidates, registerCandidate{0, uint64(s), w})
		}
	}
	if e.a.arch == "arm64" {
		for offset, w := range e.runtimePriorities(config, frequencies) {
			candidates = append(candidates, registerCandidate{1, uint64(offset), w})
		}
		for bits, w := range e.constantPriorities(config, frequencies) {
			candidates = append(candidates, registerCandidate{2, bits, w})
		}
		for class, w := range e.heapCachePrioritiesARM64(frequencies) {
			candidates = append(candidates, registerCandidate{3, class, w})
		}
	}
	for class, weight := range e.heapCachePrioritiesAMD64(config, frequencies) {
		candidates = append(candidates, registerCandidate{3, class, weight})
	}
	slices.SortFunc(candidates, compareRegisterCandidates)
	available := e.integerRegisterPool()
	floatAvailable := e.floatRegisterPool()
	crossesCall := e.slotsCrossingCalls()
	remainingCallerOnly := 0
	freeCallerLow := 0
	if crossesCall != nil {
		for _, c := range candidates {
			if c.kind == 1 || c.kind == 2 {
				remainingCallerOnly++
			} else if c.kind == 3 {
				remainingCallerOnly += 2
			}
		}
		for _, r := range available {
			if r >= 1 && r <= 8 {
				freeCallerLow++
			}
		}
	}
	integers, floats, vectors := map[slots.Slot]byte{}, map[slots.Slot]byte{}, map[slots.Slot]byte{}
	e.constantRegisters, e.runtimeRegisters = map[uint64]byte{}, map[uint32]byte{}
	var used [32]bool
	var floatUsed [32]bool
	for _, candidate := range candidates {
		if candidate.kind == 3 {
			if crossesCall != nil {
				remainingCallerOnly = max(0, remainingCallerOnly-2)
			}
			prev := len(e.heapCaches)
			e.selectHeapCache(candidate.key, available, &used)
			if crossesCall != nil && len(e.heapCaches) > prev {
				freeCallerLow = max(0, freeCallerLow-2)
			}
			continue
		}
		if candidate.kind == 0 {
			s := slots.Slot(candidate.key)
			t := e.f.Slots[s]
			if t == wasm.F32 || t == wasm.F64 || t == wasm.V128 {
				r, ok := byte(0), false
				if crossesCall != nil {
					wantCS := crossesCall[s]
					for _, candR := range floatAvailable {
						if !floatUsed[candR] && isARM64CalleeSavedFPR(candR) == wantCS {
							r, ok = candR, true
							break
						}
					}
				}
				if !ok {
					for _, candR := range floatAvailable {
						if !floatUsed[candR] {
							r, ok = candR, true
							break
						}
					}
				}
				if !ok {
					continue
				}
				floatUsed[r] = true
				if t == wasm.V128 {
					vectors[s] = r
				} else {
					floats[s] = r
				}
				e.registerSlots = append(e.registerSlots, s)
				continue
			}
		}
		if crossesCall != nil && (candidate.kind == 1 || candidate.kind == 2) {
			remainingCallerOnly = max(0, remainingCallerOnly-1)
		}
		reg, ok := byte(0), false
		if candidate.kind == 0 && crossesCall != nil && !crossesCall[slots.Slot(candidate.key)] {
			// Non-call-crossing slots prefer reclaimed scratch regs (x14/x15/x17),
			// then surplus x1..x8, leaving x19..x25 open for call-spanning values.
			for _, r := range available {
				if !used[r] && (r == 14 || r == 15 || r == 17) {
					reg, ok = r, true
					break
				}
			}
			if !ok && freeCallerLow > remainingCallerOnly {
				for _, r := range available {
					if !used[r] && r >= 1 && r <= 8 {
						reg, ok = r, true
						break
					}
				}
			}
		}
		if !ok {
			for _, r := range available {
				if !used[r] && (candidate.kind == 0 || r >= 1 && r <= 8) {
					reg, ok = r, true
					break
				}
			}
		}
		if !ok {
			continue
		}
		used[reg] = true
		if crossesCall != nil && reg >= 1 && reg <= 8 {
			freeCallerLow = max(0, freeCallerLow-1)
		}
		switch candidate.kind {
		case 0:
			s := slots.Slot(candidate.key)
			integers[s] = reg
			e.registerSlots = append(e.registerSlots, s)
		case 1:
			e.runtimeRegisters[uint32(candidate.key)] = reg
		case 2:
			e.constantRegisters[candidate.key] = reg
		}
	}
	e.registers, e.floatRegisters, e.vectorRegisters = integers, floats, vectors
	e.registerPlan = nil
}
