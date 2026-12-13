package codegen

import (
	"cmp"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func (e *functionEmitter) prepareLinearScan(regions map[int]memoryRegion, maxCells int) {
	if !e.unmetered {
		return
	}
	e.prepareSlotLinearScan(regions, maxCells)
	previousPlans, previousStarts := e.allocationPlans, e.allocationStarts
	// Uncongested banks already hold every slot. Keep their stable mappings
	// without constructing a full write-version CFG merely to reorder homes.
	// Exclude reclaimed call-clobbered extras when checking non-leaf congestion
	// so functions overflowing the core GPR bank still drop dead slots before calls.
	if len(e.f.Handlers) == 0 && len(e.f.Prompts) == 0 {
		integers, floats := len(e.integerRegisterPool()), len(e.floatRegisterPool())
		if len(e.leafExtraRegs) != 0 {
			for _, in := range e.f.Code {
				if in.Op >= 0x10 && in.Op <= 0x15 {
					integers -= len(e.leafExtraRegs)
					break
				}
			}
		}
		for _, typ := range e.f.Slots {
			if typ == wasm.F32 || typ == wasm.F64 || typ == wasm.V128 {
				floats--
			} else {
				integers--
			}
			if integers < 0 || floats < 0 {
				break
			}
		}
		if integers >= 0 && floats >= 0 {
			return
		}
	}
	starts := make([]bool, len(e.f.Code))
	starts[0] = true
	remaining := maxCells
	if len(e.f.Handlers)+len(e.f.Prompts) > remaining {
		return
	}
	for _, edge := range e.f.Edges {
		starts[edge.PC] = true
	}
	for _, handler := range e.f.Handlers {
		remaining -= len(handler.Catches)
		if remaining < 0 {
			return
		}
		for _, c := range handler.Catches {
			if uint64(c.PC) >= uint64(len(starts)) {
				return
			}
			starts[c.PC] = true
		}
	}
	for _, catches := range e.f.Prompts {
		remaining -= len(catches)
		if remaining < 0 {
			return
		}
		for _, c := range catches {
			if uint64(c.PC) >= uint64(len(starts)) {
				return
			}
			starts[c.PC] = true
		}
	}
	for pc, in := range e.f.Code {
		if pc%256 == 0 {
			starts[pc] = true
		}
		if !e.inlineRegisterOpcode(in) && pc+1 < len(starts) {
			starts[pc+1] = true
		}
	}
	for pc, region := range regions {
		starts[pc] = true
		if region.end+1 < len(starts) {
			starts[region.end+1] = true
		}
	}
	var blocks []int
	for pc, first := range starts {
		if first {
			blocks = append(blocks, pc)
		}
	}
	frequencies := e.instructionFrequencies()
	flow := buildValueFlowScratch(e.f, blocks, regions, frequencies, maxCells, e.scratch)
	if flow == nil {
		return
	}
	intervals := flow.intervalsScratch(e.scratch)
	// Ordinary cold mappings stay stable around cycles. The private emitter
	// may split the raw value ranges with explicit backedge transfers; arbitrary
	// checked continuations keep the existing stable SCC contract.
	cfg := make([]registerCFGEdge, len(flow.edges))
	for i, edge := range flow.edges {
		cfg[i] = registerCFGEdge{edge.from, edge.to}
	}
	loops := registerLoopComponents(len(flow.blocks), cfg)
	for i := range loops {
		loops[i].first, loops[i].last = flow.blocks[loops[i].first].first, flow.blocks[loops[i].last].end-1
	}
	order := append([]registerInterval(nil), intervals...)
	// Ordinary mappings keep the original block boundaries. Fine-grained value
	// endpoints would fragment cold dispatch and prevent instruction selection
	// even when no physical mapping changes. Private loops split explicitly.
	for i := range order {
		first, _ := slices.BinarySearch(blocks, order[i].first+1)
		last, _ := slices.BinarySearch(blocks, order[i].last+1)
		order[i].first = flow.blocks[first-1].first
		order[i].last = flow.blocks[last-1].end - 1
	}
	extendRegisterLoops(order, loops)
	order = mergeValueIntervals(order)
	sortValueIntervals(order)
	e.valueFlow, e.valueIntervals = flow, intervals
	e.installRegisterPlans(order, blocks, maxCells)
	if e.valueAllocationCost(e.allocationPlans, regions, frequencies) >= e.valueAllocationCost(previousPlans, regions, frequencies) {
		e.allocationPlans, e.allocationStarts = previousPlans, previousStarts
	}
	e.computeBlockLiveIn(e.allocationStarts, regions)
}

// computeBlockLiveIn runs a bounded backward liveness analysis over allocation
// blocks so transitionRegistersAt can skip dead non-reference spills and reloads.
func (e *functionEmitter) computeBlockLiveIn(starts []int, regions map[int]memoryRegion) {
	if !e.unmetered || !e.config.ResumablePCsOnly || len(starts) == 0 || len(starts) > 4096 || len(e.f.Handlers) != 0 || len(e.f.Prompts) != 0 {
		return
	}
	numSlots := len(e.f.Slots)
	if numSlots == 0 || numSlots > 512 {
		return
	}
	words := (numSlots + 63) / 64
	nb := len(starts)
	setBit := func(bits []uint64, s slots.Slot) {
		if s != slots.NoSlot && int(s) < numSlots {
			bits[int(s)/64] |= uint64(1) << (uint(s) & 63)
		}
	}
	clearBit := func(bits []uint64, s slots.Slot) {
		if s != slots.NoSlot && int(s) < numSlots {
			bits[int(s)/64] &^= uint64(1) << (uint(s) & 63)
		}
	}
	type blockEdge struct {
		to    int
		moves []slots.Move
	}
	edges := make([][]blockEdge, nb)
	useBuf := make([]uint64, nb*words)
	defBuf := make([]uint64, nb*words)
	region := memoryRegion{end: -1}
	for b, first := range starts {
		end := len(e.f.Code)
		if b+1 < nb {
			end = starts[b+1]
		}
		if first >= end {
			return
		}
		if reg, ok := regions[first]; ok {
			region = reg
		} else if first > region.end {
			region = memoryRegion{end: -1}
		}
		use := useBuf[b*words : (b+1)*words]
		def := defBuf[b*words : (b+1)*words]
		// Scan backward through block instructions to compute exact upward-exposed
		// uses and definite defs (before any outgoing branch edge moves).
		for pc := end - 1; pc >= first; pc-- {
			in := e.f.Code[pc]
			var r memoryRegion
			if pc <= region.end {
				r = region
			}
			// Clear definite writes first (backward order), then record reads.
			tuple := in.Op == 8 || in.Op == 10 || in.Op >= 0x10 && in.Op <= 0x15 || in.Op>>16 == 0xfb ||
				in.Op >= 0xe0 && in.Op <= 0xe6 || in.Op == slots.ControlBase+uint32(ir.Return) || module.IsWideArithmetic(in.Op)
			outputs := tuple && (in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x14 || in.Op>>16 == 0xfb || in.Op >= 0xe0 && in.Op <= 0xe6 || module.IsWideArithmetic(in.Op))
			if in.Op == 0x21 || in.Op == 0x22 {
				s := slots.Slot(e.f.Sources[in.Source].Wasm.A)
				clearBit(use, s)
				setBit(def, s)
			}
			if outputs {
				n := uint32(len(e.f.Sources[in.Source].Outputs))
				for _, s := range e.f.Args[in.Extra+in.Count : in.Extra+in.Count+n] {
					clearBit(use, s)
					setBit(def, s)
				}
			} else if in.Dst != slots.NoSlot {
				clearBit(use, in.Dst)
				setBit(def, in.Dst)
			}
			if tuple {
				for _, s := range e.f.Args[in.Extra : in.Extra+in.Count] {
					setBit(use, s)
				}
				if in.Op >= 0x10 && in.Op <= 0x15 {
					setBit(use, in.A)
					setBit(use, in.B)
					setBit(use, in.C)
				}
			} else {
				setBit(use, in.A)
				setBit(use, in.B)
				setBit(use, in.C)
			}
			if in.Op == 0x20 {
				setBit(use, slots.Slot(e.f.Sources[in.Source].Wasm.A))
			}
			if guard, ok := r.guards[pc]; ok {
				setBit(use, guard.address)
			}
			if addr, ok := r.addresses[pc]; ok {
				setBit(use, addr.local)
			}
		}
		last := e.f.Code[end-1]
		if last.Op >= slots.ControlBase {
			kind := ir.TermKind(last.Op - slots.ControlBase)
			switch kind {
			case ir.Return, ir.Trap:
			case ir.Jump, ir.If, ir.Table, ir.IfNull, ir.IfCast:
				for _, ed := range e.f.Edges[last.Extra : last.Extra+last.Count] {
					to, found := slices.BinarySearch(starts, int(ed.PC))
					if !found {
						return
					}
					edges[b] = append(edges[b], blockEdge{to: to, moves: e.f.Moves[ed.Start : ed.Start+ed.Count]})
				}
			default:
				return
			}
		} else if last.Op != 8 && last.Op != 10 && last.Op != 0x12 && last.Op != 0x13 && last.Op != 0x15 {
			if b+1 < nb {
				edges[b] = append(edges[b], blockEdge{to: b + 1})
			}
		}
	}
	liveBuf := make([]uint64, nb*words)
	liveIn := make([][]uint64, nb)
	for b := 0; b < nb; b++ {
		liveIn[b] = liveBuf[b*words : (b+1)*words]
		copy(liveIn[b], useBuf[b*words:(b+1)*words])
	}
	scratch := make([]uint64, words)
	outScratch := make([]uint64, words)
	for iter := 0; iter < 64; iter++ {
		changed := false
		for b := nb - 1; b >= 0; b-- {
			clear(outScratch)
			for _, ed := range edges[b] {
				if len(ed.moves) == 0 {
					toIn := liveIn[ed.to]
					for w := 0; w < words; w++ {
						outScratch[w] |= toIn[w]
					}
				} else {
					copy(scratch, liveIn[ed.to])
					for i := len(ed.moves) - 1; i >= 0; i-- {
						m := ed.moves[i]
						clearBit(scratch, m.Dst)
						setBit(scratch, m.Src)
					}
					for w := 0; w < words; w++ {
						outScratch[w] |= scratch[w]
					}
				}
			}
			use := useBuf[b*words : (b+1)*words]
			def := defBuf[b*words : (b+1)*words]
			in := liveIn[b]
			for w := 0; w < words; w++ {
				next := use[w] | (outScratch[w] &^ def[w])
				if next != in[w] {
					in[w] = next
					changed = true
				}
			}
		}
		if !changed {
			e.blockLiveIn = liveIn
			e.blockLiveWords = words
			return
		}
	}
}

func sortValueIntervals(intervals []registerInterval) {
	slices.SortFunc(intervals, func(a, b registerInterval) int {
		if n := cmp.Compare(a.first, b.first); n != 0 {
			return n
		}
		if intervalBefore(a, b) {
			return -1
		}
		if intervalBefore(b, a) {
			return 1
		}
		return 0
	})
}

func valuePlanTransitionCost(from, to *registerPlan) uint64 {
	if from == to {
		return 0
	}
	parallel := from != nil && to != nil && !from.shared && !to.shared
	var cost uint64
	if from != nil {
		for _, s := range from.slots {
			a, b := registerLocation(from, s)
			c, d := registerLocation(to, s)
			if a != c || b != d {
				cost++
			}
		}
	}
	if to != nil {
		for _, s := range to.slots {
			a, b := registerLocation(from, s)
			c, d := registerLocation(to, s)
			if a != c || b != d {
				if parallel && a == c && a != 0 {
					// Same-bank register-to-register move costs one op, not spill+reload.
					continue
				}
				cost++
			}
		}
	}
	return cost
}

func (e *functionEmitter) valuePlanAccessCost(pc int, plan *registerPlan, r memoryRegion) uint64 {
	if r.elided[pc] {
		return 0
	}
	op := e.valueFlow.ops[pc]
	var cost uint64
	for _, access := range e.valueFlow.accesses[op.first : op.first+op.count] {
		if access.guard {
			if _, ok := r.guards[pc]; !ok {
				continue
			}
		}
		kind, _ := registerLocation(plan, access.slot)
		if kind == 0 && access.slot != slots.NoSlot {
			cost++
		}
	}
	return cost
}
