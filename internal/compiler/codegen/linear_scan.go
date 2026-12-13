package codegen

import (
	"cmp"
	"slices"
	"sort"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// A residency interval includes every read and write of a slot. Unlike semantic
// liveness it never permits discarding an old frame word: leaving a location
// always stores that word, including values observable through a cold entry.
type registerInterval struct {
	slot        slots.Slot
	first, last int
	priority    uint64
}

type intervalQueue []registerInterval

func intervalBefore(a, b registerInterval) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.last != b.last {
		return a.last < b.last
	}
	return a.slot < b.slot
}

// Typed heap operations avoid interface boxes for compiler-owned intervals.
func (q *intervalQueue) push(v registerInterval) {
	*q = append(*q, v)
	for child := len(*q) - 1; child > 0; {
		parent := (child - 1) / 2
		if !intervalBefore((*q)[child], (*q)[parent]) {
			break
		}
		(*q)[parent], (*q)[child] = (*q)[child], (*q)[parent]
		child = parent
	}
}
func (q *intervalQueue) pop() registerInterval {
	a := *q
	v := a[0]
	a[0] = a[len(a)-1]
	a = a[:len(a)-1]
	for parent := 0; parent*2+1 < len(a); {
		child := parent*2 + 1
		if child+1 < len(a) && intervalBefore(a[child+1], a[child]) {
			child++
		}
		if !intervalBefore(a[child], a[parent]) {
			break
		}
		a[parent], a[child] = a[child], a[parent]
		parent = child
	}
	*q = a
	return v
}

type registerResident struct {
	interval registerInterval
	valid    bool
}

// Each bank shares the target inventory with the existing constrained-register
// lowering. Expiration and cost-based eviction split residency at block
// boundaries. Spilled intervals can reenter when a register becomes available.
type scanBank struct {
	pool            []byte
	resident        []registerResident
	pending         intervalQueue
	callPCs         []int
	calleeSavedMask uint32
	lastReg         []byte
	copyHint        []slots.Slot
	expiredReg      []byte
}

func (b *scanBank) spansCall(iv registerInterval) bool {
	if b.calleeSavedMask == 0 || len(b.callPCs) == 0 {
		return false
	}
	idx, _ := slices.BinarySearch(b.callPCs, iv.first)
	return idx < len(b.callPCs) && b.callPCs[idx] <= iv.last
}

func (b *scanBank) advance(block int, incoming []registerInterval) bool {
	changed := false
	if b.resident == nil {
		b.resident = make([]registerResident, len(b.pool))
	}
	var expiredSlots [32]slots.Slot
	expiredCount := 0
	for i, r := range b.resident {
		if r.valid && r.interval.last < block {
			if b.expiredReg != nil && int(r.interval.slot) < len(b.expiredReg) {
				b.expiredReg[r.interval.slot] = b.pool[i] + 1
				if expiredCount < len(expiredSlots) {
					expiredSlots[expiredCount] = r.interval.slot
					expiredCount++
				}
			}
			b.resident[i].valid = false
			changed = true
		}
	}
	for _, interval := range incoming {
		b.pending.push(interval)
	}
	for len(b.pending) != 0 {
		candidate := b.pending[0]
		if candidate.last < block {
			b.pending.pop()
			continue
		}
		var hint byte
		if b.lastReg != nil && int(candidate.slot) < len(b.lastReg) {
			hint = b.lastReg[candidate.slot]
		}
		if hint == 0 && b.copyHint != nil && b.expiredReg != nil && int(candidate.slot) < len(b.copyHint) {
			if src := b.copyHint[candidate.slot]; src != slots.NoSlot && int(src) < len(b.expiredReg) {
				hint = b.expiredReg[src]
			}
		}
		wantCS := b.spansCall(candidate)
		useCallClass := b.calleeSavedMask != 0 && len(b.callPCs) != 0
		free, freeHint, freeClass, worst := -1, -1, -1, -1
		for i, r := range b.resident {
			if !r.valid {
				if free < 0 {
					free = i
				}
				isCS := b.calleeSavedMask&(uint32(1)<<b.pool[i]) != 0
				matchesClass := !useCallClass || isCS == wantCS
				if matchesClass && freeClass < 0 {
					freeClass = i
				}
				if hint != 0 && b.pool[i]+1 == hint && matchesClass {
					freeHint = i
					break
				}
				if !useCallClass && hint == 0 {
					break
				}
				continue
			}
			if worst < 0 || intervalBefore(b.resident[worst].interval, r.interval) {
				worst = i
			}
		}
		if freeHint >= 0 {
			free = freeHint
		} else if freeClass >= 0 {
			free = freeClass
		}
		if free < 0 {
			if worst < 0 || !intervalBefore(candidate, b.resident[worst].interval) {
				break
			}
			free = worst
		}
		b.pending.pop()
		if b.resident[free].valid {
			b.pending.push(b.resident[free].interval)
		}
		b.resident[free] = registerResident{candidate, true}
		if b.lastReg != nil && int(candidate.slot) < len(b.lastReg) {
			b.lastReg[candidate.slot] = b.pool[free] + 1
		}
		changed = true
	}
	for i := 0; i < expiredCount; i++ {
		b.expiredReg[expiredSlots[i]] = 0
	}
	return changed
}

func (e *functionEmitter) prepareSlotLinearScan(regions map[int]memoryRegion, maxCells int) {
	if !e.unmetered {
		return
	}
	// If every referenced slot already has a permanent register home in the
	// baseline plan, installRegisterPlans can never find an unallocated slot
	// (useful == false) and would discard the entire scan.
	if len(e.registerPriorities) != 0 {
		baseline := e.currentRegisterPlan()
		unallocated := false
		for s, w := range e.registerPriorities {
			if w != 0 {
				if kind, _ := registerLocation(baseline, slots.Slot(s)); kind == 0 {
					unallocated = true
					break
				}
			}
		}
		if !unallocated {
			return
		}
	}
	starts := make([]bool, len(e.f.Code))
	starts[0] = true
	for _, edge := range e.f.Edges {
		starts[edge.PC] = true
	}
	for pc, in := range e.f.Code {
		if pc%256 == 0 {
			starts[pc] = true
		}
		if !e.inlineRegisterOpcode(in) && pc+1 < len(starts) {
			starts[pc+1] = true
		}
	}
	for start, r := range regions {
		starts[start] = true
		if r.end+1 < len(starts) {
			starts[r.end+1] = true
		}
	}
	var blocks []int
	for pc, start := range starts {
		if start {
			blocks = append(blocks, pc)
		}
	}
	if len(blocks) < 2 || len(blocks) > maxCells {
		return
	}
	var cfg []registerCFGEdge
	for block := 0; block+1 < len(blocks); block++ {
		op := e.f.Code[blocks[block+1]-1].Op
		if op < slots.ControlBase && op != 8 && op != 10 && op != 0x12 && op != 0x13 && op != 0x15 {
			cfg = append(cfg, registerCFGEdge{block, block + 1})
		}
	}
	if len(cfg)+len(blocks) > maxCells {
		return
	}
	intervals := make([]registerInterval, len(e.f.Slots))
	for s := range intervals {
		intervals[s] = registerInterval{slot: slots.Slot(s), first: -1, last: -1}
		if len(e.registerPriorities) != 0 {
			intervals[s].priority = e.registerPriorities[s]
		}
	}
	// Repeated tuple/edge lists cannot multiply compilation work without bound.
	// Exhaustion retains the existing conservative function-wide allocator.
	work := uint64(len(e.f.Code)+len(e.f.Args)+len(e.f.Moves)+len(e.f.Edges)) * 8
	block := 0
	for pc, in := range e.f.Code {
		if block+1 < len(blocks) && pc == blocks[block+1] {
			block++
		}
		use := func(s slots.Slot) {
			if s == slots.NoSlot {
				return
			}
			v := &intervals[s]
			if v.first < 0 {
				v.first = block
			}
			v.last = block
		}
		use(in.A)
		use(in.B)
		use(in.C)
		use(in.Dst)
		if in.Op >= 0x20 && in.Op <= 0x22 {
			use(slots.Slot(e.f.SourceA(in.Source)))
		}
		if in.Op == 8 || in.Op == 10 || in.Op >= 0x10 && in.Op <= 0x15 || in.Op>>16 == 0xfb || in.Op >= 0xe0 && in.Op <= 0xe6 || in.Op == slots.ControlBase+uint32(ir.Return) || module.IsWideArithmetic(in.Op) {
			count := uint64(in.Count)
			if in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x14 || in.Op>>16 == 0xfb || in.Op >= 0xe0 && in.Op <= 0xe6 || module.IsWideArithmetic(in.Op) {
				count += uint64(e.f.SourceOutputs(in.Source))
			}
			if count > work {
				return
			}
			work -= count
			for _, s := range e.f.Args[uint64(in.Extra) : uint64(in.Extra)+count] {
				use(s)
			}
		} else if registerBranch(in.Op) {
			if uint64(in.Count) > work {
				return
			}
			work -= uint64(in.Count)
			if uint64(len(cfg))+uint64(len(blocks))+uint64(in.Count) > uint64(maxCells) {
				return
			}
			for _, edge := range e.f.Edges[in.Extra : in.Extra+in.Count] {
				cfg = append(cfg, registerCFGEdge{block, sort.SearchInts(blocks, int(edge.PC))})
				if uint64(edge.Count) > work {
					return
				}
				work -= uint64(edge.Count)
				for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
					use(m.Src)
					use(m.Dst)
				}
			}
		}
	}
	extendRegisterLoops(intervals, registerLoopComponents(len(blocks), cfg))
	var order []registerInterval
	for _, interval := range intervals {
		if interval.first >= 0 {
			order = append(order, interval)
		}
	}
	slices.SortFunc(order, func(a, b registerInterval) int {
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
	for i := range order {
		last := len(e.f.Code) - 1
		if order[i].last+1 < len(blocks) {
			last = blocks[order[i].last+1] - 1
		}
		order[i].first, order[i].last = blocks[order[i].first], last
	}
	e.installRegisterPlans(order, blocks, maxCells)
}

func (e *functionEmitter) buildCopyHints() []slots.Slot {
	n := len(e.f.Slots)
	if n == 0 || n > 1024 {
		return nil
	}
	hints := make([]slots.Slot, n)
	for i := range hints {
		hints[i] = slots.NoSlot
	}
	for _, m := range e.f.Moves {
		if m.Src != slots.NoSlot && m.Dst != slots.NoSlot && m.Src != m.Dst && int(m.Dst) < n && hints[m.Dst] == slots.NoSlot {
			hints[m.Dst] = m.Src
		}
	}
	for _, in := range e.f.Code {
		if in.Op == 0x20 && in.Dst != slots.NoSlot && int(in.Dst) < n && hints[in.Dst] == slots.NoSlot {
			src := slots.Slot(e.f.SourceA(in.Source))
			if src != in.Dst && int(src) < n {
				hints[in.Dst] = src
			}
		} else if (in.Op == 0x21 || in.Op == 0x22) && in.A != slots.NoSlot {
			dst := slots.Slot(e.f.SourceA(in.Source))
			if dst != in.A && int(dst) < n && hints[dst] == slots.NoSlot {
				hints[dst] = in.A
			}
		}
	}
	return hints
}

// Both conservative slot residency and SSA value ranges use this same bank,
// mapping, spill/reload and cold-entry implementation. Endpoints are code PCs.
func (e *functionEmitter) installRegisterPlans(order []registerInterval, blocks []int, maxCells int) {
	var callPCs []int
	var intCSMask, fpCSMask uint32
	if e.a.arch == "arm64" && e.unmetered && e.frameRegisters && (e.calleeSavedCalls || len(e.config.FastLeafCallees) != 0 || len(e.config.FastLeafIndirectSigs) != 0) {
		callPCs = e.nonInlinedCallPCs()
		if len(callPCs) != 0 {
			for r := byte(19); r <= 25; r++ {
				intCSMask |= uint32(1) << r
			}
			for r := byte(8); r <= 15; r++ {
				fpCSMask |= uint32(1) << r
			}
		}
	}
	copyHints := e.buildCopyHints()
	var intLast, intExp, fpLast, fpExp []byte
	if n := len(e.f.Slots); n > 0 && n <= 1024 {
		intLast, intExp = make([]byte, n), make([]byte, n)
		fpLast, fpExp = make([]byte, n), make([]byte, n)
	}
	integers := scanBank{pool: e.integerRegisterPool(), callPCs: callPCs, calleeSavedMask: intCSMask, lastReg: intLast, copyHint: copyHints, expiredReg: intExp}
	floats := scanBank{pool: e.floatRegisterPool(), callPCs: callPCs, calleeSavedMask: fpCSMask, lastReg: fpLast, copyHint: copyHints, expiredReg: fpExp}
	baseline := e.currentRegisterPlan()
	plans := make([]*registerPlan, len(e.f.Code))
	var previous *registerPlan
	position := 0
	useful := false
	// Bound materialized register-map cells independently of instruction count.
	// Large hostile CFGs retain conservative allocation instead of amplifying
	// the input into one map per register bank per instruction.
	remainingCells := maxCells
	var inInteger, inFloat []registerInterval
	for block, start := range blocks {
		inInteger, inFloat = inInteger[:0], inFloat[:0]
		for position < len(order) && order[position].first == start {
			interval := order[position]
			t := e.f.Slots[interval.slot]
			if t == wasm.F32 || t == wasm.F64 || t == wasm.V128 {
				inFloat = append(inFloat, interval)
			} else {
				inInteger = append(inInteger, interval)
			}
			position++
		}
		intChanged := integers.advance(start, inInteger)
		floatChanged := floats.advance(start, inFloat)
		var plan *registerPlan
		if previous != nil && (!intChanged && !floatChanged || sameBankPlan(e.f, previous, &integers, &floats, nil)) {
			plan = previous
		} else {
			plan = registerBankPlan(e.f, &integers, &floats, nil)
			if !useful {
				for _, slot := range plan.slots {
					kind, _ := registerLocation(baseline, slot)
					if kind == 0 {
						useful = true
						break
					}
				}
			}
			remainingCells -= len(plan.slots) + 1
			if remainingCells < 0 {
				return
			}
		}
		end := len(plans)
		if block+1 < len(blocks) {
			end = blocks[block+1]
		}
		for pc := start; pc < end; pc++ {
			plans[pc] = plan
		}
		previous = plan
	}
	if useful {
		e.allocationPlans, e.allocationStarts = plans, blocks
	}
}

func equalRegisterPlans(a, b *registerPlan) bool {
	if a == nil || b == nil {
		return a == b
	}
	equal := func(a, b map[slots.Slot]byte) bool {
		if len(a) != len(b) {
			return false
		}
		for s, r := range a {
			if other, ok := b[s]; !ok || r != other {
				return false
			}
		}
		return true
	}
	return equal(a.homes, b.homes) && equal(a.floats, b.floats) && equal(a.vectors, b.vectors)
}

type allocationEdge struct {
	label, target int
	from, to      *registerPlan
	hasTarget     bool
	targetPC      int
}

// All branch paths carry their actual source mapping. The destination label is
// after its fallthrough transition, so both paths arrive with the same words.
func (e *functionEmitter) targetPC(pcs []int, pc int) int {
	if e.allocationPlans == nil || e.currentRegisterPlan() == e.allocationPlans[pc] {
		return pcs[pc]
	}
	label := e.a.label()
	e.allocationEdges = append(e.allocationEdges, allocationEdge{
		label:     label,
		target:    pcs[pc],
		from:      e.currentRegisterPlan(),
		to:        e.allocationPlans[pc],
		hasTarget: true,
		targetPC:  pc,
	})
	return label
}

func (e *functionEmitter) emitAllocationEdges() {
	previous := e.currentRegisterPlan()
	for _, edge := range e.allocationEdges {
		e.a.mark(edge.label)
		e.useRegisterPlan(edge.from)
		if edge.hasTarget {
			e.transitionRegistersAt(edge.to, edge.targetPC)
		} else {
			e.transitionRegisters(edge.to)
		}
		e.a.branch(edge.target, false, 0)
	}
	e.useRegisterPlan(previous)
}

func (e *functionEmitter) emitContinuationDispatch(labels []int, resumable []bool) {
	if resumable != nil {
		count, last := 0, -1
		for pc, ok := range resumable {
			if ok {
				count++
				last = pc
			}
		}
		if count == 0 {
			e.a.branch(e.bad, false, 0)
			return
		}
		if count <= 4 {
			for pc, ok := range resumable {
				if !ok {
					continue
				}
				if pc == 0 {
					e.test(true)
				} else {
					e.constant(1, uint64(pc))
					e.compare(true)
				}
				e.branch(labels[pc], "eq")
			}
			e.a.branch(e.bad, false, 0)
			return
		}
		if last+1 < len(labels) {
			e.constant(1, uint64(last+1))
			e.compare(true)
			e.branch(e.bad, "hs")
			e.a.dispatch(labels[:last+1])
			return
		}
	}
	e.a.dispatch(labels)
}

// One entry transition per distinct plan serves every original PC in its
// block. The second shared dispatch retains arbitrary continuation identity
// without copying a complete spill/reload sequence for every instruction.
func (e *functionEmitter) emitAllocationEntries(pcs []int, resumable []bool) {
	if len(e.allocationEntries) == 0 {
		return
	}
	previous := e.currentRegisterPlan()
	dispatch := e.a.label()
	for _, entry := range e.allocationEntries {
		e.a.mark(entry.label)
		e.useRegisterPlan(entry.from)
		e.transitionRegisters(entry.to)
		e.contextLoad(0, nativeabi.ContinuationOffset)
		e.a.branch(dispatch, false, 0)
	}
	e.a.mark(dispatch)
	e.emitContinuationDispatch(pcs, resumable)
	e.useRegisterPlan(previous)
}
