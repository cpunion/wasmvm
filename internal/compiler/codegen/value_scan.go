package codegen

import (
	"cmp"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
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
