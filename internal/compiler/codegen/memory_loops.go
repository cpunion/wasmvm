package codegen

import (
	"math"
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type loopSpan struct {
	base   slots.Slot
	cursor bool
	ind    slots.Slot
	stride uint32
	bias   uint32
	extent uint64
}
type memoryLoop struct {
	cursor        slots.Slot
	limitSlot     slots.Slot
	hasLimitSlot  bool
	zeroBound     bool
	limit, stride uint32
	yes           bool
	exit          int
	spans         []loopSpan
	proven        map[int]bool
	addresses     map[int]memoryAddress
}
type loopBackedge struct {
	header        int
	exitLabel     int
	yes           bool
	always        bool
	flags         bool
	exit          int
	registers     *registerPlan
	branch        *registerPlan
	restoreMemory bool
	snapshot      *frameSnapshot
	aliases       map[slots.Slot]slots.Slot
}

// Up to two entry-value locals plus a constant bias, modulo i32.
// Recycled temporaries carry values, never hidden local anchors.
type loopValue struct {
	base, base2 slots.Slot
	bias        uint32
	valid       bool
}

func (e *functionEmitter) memoryLoop(start int, r memoryRegion) *memoryLoop {
	end := r.end + 1
	if end >= len(e.f.Code) || start/256 != end/256 || end-start < 3 {
		return nil
	}
	branch := e.f.Code[end]
	if branch.Op != slots.ControlBase+uint32(ir.If) || branch.Count != 2 {
		return nil
	}
	yes, no := e.f.Edges[branch.Extra], e.f.Edges[branch.Extra+1]
	outside := func(pc uint32) bool { return int(pc) < start || int(pc) > end }
	backYes := int(yes.PC) == start && outside(no.PC)
	backNo := int(no.PC) == start && outside(yes.PC)
	if yes.Count != 0 || no.Count != 0 || !(backYes || backNo) {
		return nil
	}
	values := map[slots.Slot]loopValue{}
	mutations := map[slots.Slot]int{}
	get := func(s slots.Slot) loopValue {
		if v, ok := values[s]; ok {
			return v
		}
		if s < slots.Slot(e.f.LocalCount) && e.f.Slots[s] == wasm.I32 {
			return loopValue{base: s, base2: slots.NoSlot, valid: true}
		}
		return loopValue{base: slots.NoSlot, base2: slots.NoSlot}
	}
	write := func(s slots.Slot, v loopValue) {
		if s == slots.NoSlot {
			return
		}
		if e.f.Slots[s] != wasm.I32 {
			v = loopValue{base: slots.NoSlot, base2: slots.NoSlot}
		}
		if s < slots.Slot(e.f.LocalCount) && get(s) != v {
			mutations[s]++
		}
		values[s] = v
	}
	type memSite struct {
		pc        int
		addr      loopValue
		memOffset uint32
		size      uint32
		hasAnchor bool
		anchor    loopValue
		remap     memoryAddress
	}
	var memSites []memSite
	var lastA, lastB loopValue
	for pc := start; pc < end; pc++ {
		in := e.f.Code[pc]
		if !plainOpcode(in.Op) || scalarCanTrap(in.Op) {
			return nil
		}
		src := e.f.SourceWasm(in.Source)
		a, b := get(in.A), get(in.B)
		if pc == end-1 {
			lastA, lastB = a, b
		}
		v := loopValue{base: slots.NoSlot, base2: slots.NoSlot}
		if isMemoryAccess(in.Op) {
			if !a.valid {
				return nil
			}
			_, size := memoryAccess(in.Op)
			if uint64(src.B)+uint64(size) > 1<<32 {
				return nil
			}
			site := memSite{pc: pc, addr: a, memOffset: src.B, size: size}
			if remap, ok := r.addresses[pc]; ok {
				site.hasAnchor, site.anchor, site.remap = true, get(remap.local), remap
			}
			memSites = append(memSites, site)
		}
		switch in.Op {
		case 0x20:
			v = get(slots.Slot(src.A))
		case 0x21, 0x22:
			v = a
			write(slots.Slot(src.A), v)
		case 0x41:
			v = loopValue{base: slots.NoSlot, base2: slots.NoSlot, bias: uint32(src.Bits), valid: true}
		case 0x6a:
			if a.valid && b.valid {
				if a.base == slots.NoSlot && a.base2 == slots.NoSlot {
					v = loopValue{base: b.base, base2: b.base2, bias: a.bias + b.bias, valid: true}
				} else if b.base == slots.NoSlot && b.base2 == slots.NoSlot {
					v = loopValue{base: a.base, base2: a.base2, bias: a.bias + b.bias, valid: true}
				} else if a.base != slots.NoSlot && a.base2 == slots.NoSlot && b.base != slots.NoSlot && b.base2 == slots.NoSlot && a.base != b.base {
					v = loopValue{base: a.base, base2: b.base, bias: a.bias + b.bias, valid: true}
				}
			}
		case 0x6b:
			if a.valid && b.valid && b.base == slots.NoSlot && b.base2 == slots.NoSlot {
				v = a
				v.bias -= b.bias
			}
		}
		write(in.Dst, v)
	}
	if len(memSites) == 0 {
		return nil
	}
	needsProof := len(r.guards) > 0
	if !needsProof {
		for _, site := range memSites {
			if !r.proven[site.pc] {
				needsProof = true
				break
			}
		}
	}
	if !needsProof {
		return nil
	}
	indStride := map[slots.Slot]uint32{}
	for s := slots.Slot(0); s < slots.Slot(e.f.LocalCount); s++ {
		if mutations[s] == 1 && e.f.Slots[s] == wasm.I32 {
			u := get(s)
			if u.valid && u.base == s && u.base2 == slots.NoSlot && u.bias != 0 {
				indStride[s] = u.bias
			}
		}
	}
	isUpdatedInd := func(v loopValue) (slots.Slot, uint32, bool) {
		if !v.valid || v.base == slots.NoSlot || v.base2 != slots.NoSlot {
			return slots.NoSlot, 0, false
		}
		st := indStride[v.base]
		if st == 0 || v.bias != st {
			return slots.NoSlot, 0, false
		}
		return v.base, st, true
	}
	var cursor, limitSlot slots.Slot = slots.NoSlot, slots.NoSlot
	var hasLimitSlot, zeroBound bool
	var limit, stride uint32
	matched := false
	// Form A: direct count-to-zero (br_if 0 (cursor != 0)) or (i32.eqz cursor).
	if backYes {
		if c, st, ok := isUpdatedInd(get(branch.A)); ok && st != 1<<31 {
			cursor, stride, zeroBound, matched = c, st, true, true
		}
	}
	if !matched {
		cmp := e.f.Code[end-1]
		if cmp.Dst == branch.A {
			if cmp.Op == 0x45 && backNo {
				if c, st, ok := isUpdatedInd(lastA); ok && st != 1<<31 {
					cursor, stride, zeroBound, matched = c, st, true, true
				}
			} else if cmp.Op == 0x46 || cmp.Op == 0x47 || cmp.Op == 0x49 || cmp.Op == 0x4b || cmp.Op == 0x4d || cmp.Op == 0x4f {
				op := cmp.Op
				va, vb := lastA, lastB
				c, st, ok := isUpdatedInd(va)
				other := vb
				if !ok {
					c, st, ok = isUpdatedInd(vb)
					other = va
					switch op {
					case 0x4b: // limit > cursor => cursor < limit
						op = 0x49
					case 0x4d: // limit <= cursor => cursor >= limit
						op = 0x4f
					case 0x49, 0x4f:
						ok = false
					}
				}
				if ok && other.valid && other.base2 == slots.NoSlot {
					if other.base == slots.NoSlot {
						// Constant limit.
						if other.bias == 0 && (backYes && op == 0x47 || backNo && op == 0x46) && st != 1<<31 {
							cursor, stride, zeroBound, matched = c, st, true, true
						} else if other.bias >= 2 && (backYes && (op == 0x47 || op == 0x49) || backNo && (op == 0x46 || op == 0x4f)) {
							cursor, stride, limit, matched = c, st, other.bias, true
						}
					} else if other.bias == 0 && mutations[other.base] == 0 && (backYes && (op == 0x47 || op == 0x49) || backNo && (op == 0x46 || op == 0x4f)) {
						// Loop-invariant dynamic local limit.
						cursor, stride, limitSlot, hasLimitSlot, matched = c, st, other.base, true, true
					}
				}
			}
		}
	}
	if !matched {
		return nil
	}
	// Short dynamic or countdown loops (1-3 memory sites) are commonly low-trip
	// scalar cleanup tails where entry guards and register transitions cost more
	// than the checked accesses they replace.
	if (hasLimitSlot || zeroBound && stride > 1<<31) && len(memSites) < 4 {
		return nil
	}
	type group struct {
		invBase slots.Slot
		ind     slots.Slot
		stride  uint32
		first   int64
		last    int64
	}
	var groups []group
	proven := map[int]bool{}
	addresses := map[int]memoryAddress{}
	type siteMatch struct {
		site    memSite
		group   int
		invBase slots.Slot
		ind     slots.Slot
	}
	matches := make([]siteMatch, 0, len(memSites))
	for _, site := range memSites {
		b1, b2 := site.addr.base, site.addr.base2
		var invBase, ind slots.Slot = slots.NoSlot, slots.NoSlot
		var spStride uint32
		classify := func(s slots.Slot) (isInv, isPosInd bool, st uint32) {
			if s == slots.NoSlot {
				return true, false, 0
			}
			if mutations[s] == 0 {
				return true, false, 0
			}
			if sSt := indStride[s]; sSt != 0 {
				return false, true, sSt
			}
			return false, false, 0
		}
		inv1, ind1, st1 := classify(b1)
		inv2, ind2, st2 := classify(b2)
		switch {
		case ind1 && inv2:
			invBase, ind, spStride = b2, b1, st1
		case ind2 && inv1:
			invBase, ind, spStride = b1, b2, st2
		case inv1 && inv2 && (b1 == slots.NoSlot || b2 == slots.NoSlot):
			if b1 != slots.NoSlot {
				invBase = b1
			} else {
				invBase = b2
			}
		default:
			return nil
		}
		first := int64(int32(site.addr.bias))
		last := first + int64(site.memOffset) + int64(site.size)
		index := -1
		for i := range groups {
			g := &groups[i]
			if g.invBase != invBase || g.ind != ind {
				continue
			}
			lo, hi := min(g.first, first), max(g.last, last)
			if first-g.first <= 4096 && g.first-first <= 4096 && uint64(hi-lo) <= 1<<32 {
				g.first, g.last = lo, hi
				index = i
				break
			}
		}
		if index < 0 {
			if len(groups) >= 16 {
				return nil
			}
			index = len(groups)
			groups = append(groups, group{invBase: invBase, ind: ind, stride: spStride, first: first, last: last})
		}
		matches = append(matches, siteMatch{site: site, group: index, invBase: invBase, ind: ind})
		proven[site.pc] = true
	}
	for _, m := range matches {
		site := m.site
		if !site.hasAnchor || !site.anchor.valid {
			continue
		}
		// Count-up-to-zero cursors start negative and rely on i32 wraparound
		// when adding a positive bias; remapping to the raw cursor local
		// would expand the span across the wrap boundary and fail the guard.
		if zeroBound && m.ind == cursor && stride < 1<<31 {
			continue
		}
		a1, a2 := site.anchor.base, site.anchor.base2
		same := (a1 == m.invBase && a2 == m.ind) || (a1 == m.ind && a2 == m.invBase)
		if same {
			g := &groups[m.group]
			ab := int64(int32(site.anchor.bias))
			lo := min(g.first, ab)
			hi := max(g.last, ab+int64(site.remap.offset)+int64(site.size))
			if g.first-lo <= 4096 && uint64(hi-lo) <= 1<<32 {
				g.first, g.last = lo, hi
				addresses[site.pc] = site.remap
			}
		}
	}
	spans := make([]loopSpan, 0, len(groups))
	for _, g := range groups {
		if uint64(g.last-g.first) > 1<<32 {
			return nil
		}
		spans = append(spans, loopSpan{
			base:   g.invBase,
			cursor: g.ind != slots.NoSlot,
			ind:    g.ind,
			stride: g.stride,
			bias:   uint32(g.first),
			extent: uint64(g.last - g.first),
		})
	}
	exit := int(no.PC)
	if backNo {
		exit = int(yes.PC)
	}
	return &memoryLoop{
		cursor:       cursor,
		limitSlot:    limitSlot,
		hasLimitSlot: hasLimitSlot,
		zeroBound:    zeroBound,
		limit:        limit,
		stride:       stride,
		yes:          backYes,
		exit:         exit,
		spans:        spans,
		proven:       proven,
		addresses:    addresses,
	}
}

func (e *functionEmitter) emitNativeLoop(start int, r memoryRegion, pcs []int, out *CompiledFunction) {
	loop := r.loop
	if r.heap != nil {
		e.guardStructLoop(r.heap, start)
		out.GuardedStructLoops++
	}
	if proof := loop.memory; proof != nil {
		cold := e.a.label()
		e.memoryFallbacks = append(e.memoryFallbacks, memoryFallback{cold, start, e.currentRegisterPlan()})
		e.emitLoopProgress(*proof, cold)
		for i, span := range proof.spans {
			// Guards alter only scratch registers. A canceled guard resumes the fully
			// checked entry with unchanged canonical slots, including every raw bit.
			if i%16 == 0 {
				e.interrupt(uint32(start))
			}
			e.emitLoopSpan(*proof, span, cold)
		}
		out.MemoryGuards += uint32(len(proof.spans))
		out.LoopGuards++
	}
	out.NativeLoops++
	previous := e.currentRegisterPlan()
	plan := e.loopRegisterPlan(start, r)
	savedCallRegs := e.usesLoopCallRegisters(plan)
	if savedCallRegs {
		e.saveLoopCallRegisters()
	}
	if plan != nil {
		e.transitionRegisters(plan)
		out.RegisterRegions++
	}
	// Remember a borrowed length even when later coalescing or a value split
	// removes its owner. An unused R11 still contains that old cached word.
	restoreMemory := e.loopBorrowedMemoryLength()
	values := e.loopValueVersions(start, r)
	registerValues := values
	if r.heap != nil {
		// Preserve fixed heap operand homes, including across the store/load
		// selector and adjacent fused arithmetic. The value graph can still
		// prove that the branch predicate needs no hot frame write.
		registerValues = nil
	}
	coalesced, entry, merges := e.coalesceLoopRegisters(registerValues, (r.end-start+1)*128)
	if coalesced != nil {
		e.transitionRegisters(entry)
		e.useRegisterPlan(coalesced)
		out.CoalescedSlotGroups += merges
	}
	warm := e.hoistLoopLiterals(registerValues, r, out)
	warm.guards, warm.loop = nil, nil
	// The range planner still needs the original loop eligibility marker.
	candidate := warm
	candidate.loop = loop
	var plans *loopValuePlans
	if r.heap == nil {
		plans = e.loopValuePlans(start, candidate, previous)
	}
	restoreMemory = restoreMemory || e.loopBorrowedMemoryLength()
	if plans != nil {
		warm.values = plans
		if plans.usesCallRegs && !savedCallRegs {
			e.saveLoopCallRegisters()
			savedCallRegs = true
		}
		e.transitionRegisters(plans.at(start))
		out.ValueLoops++
		for _, p := range plans.plans {
			if e.a.arch == "amd64" {
				for _, reg := range p.homes {
					restoreMemory = restoreMemory || reg == 11 && e.usesMemory
				}
			}
		}
	}
	warm.copies = e.planLoopFrameCopies(registerValues, warm, (r.end-start+1)*128)
	if warm.copies != nil {
		out.DeferredFrameCopies += uint32(len(warm.copies.final))
	}
	predicate := e.planLoopPredicate(values, r)
	if predicate != nil {
		e.deferPredicateLiteral(predicate, values, warm)
		elided := make(map[int]bool, len(warm.elided)+1)
		for pc, skip := range warm.elided {
			elided[pc] = skip
		}
		elided[r.end] = true
		if predicate.literal != nil {
			elided[r.end-1] = true
			out.DeferredPredicateLiterals++
		}
		warm.elided = elided
		out.DeferredPredicates++
	}
	warm.predicate = predicate
	candidate = warm
	candidate.loop = loop
	warm.cache = e.planLoopMemoryValue(start, candidate)
	if warm.cache != nil {
		e.initializeLoopMemoryValue(warm.cache)
		e.forwardedMemory++
		restoreMemory = restoreMemory || e.a.arch == "amd64" && warm.cache.register == 11
	} else {
		warm.globals = e.planLoopGlobals(start, candidate)
		if warm.globals != nil {
			e.initializeLoopGlobals(warm.globals)
		}
	}
	scaled := e.planLoopScaledMemory(start, warm)
	if scaled != nil && !equalRegisterPlans(previous, e.currentRegisterPlan()) {
		scaled = nil
	}
	if scaled != nil {
		if start%256 == 0 {
			e.interrupt(uint32(start))
		}
		e.guardLoopScaledMemory(scaled, start)
		out.LoopGuards++
	}
	var snapshot *frameSnapshot
	var finalAliases map[slots.Slot]slots.Slot
	if predicate != nil || warm.copies != nil || savedCallRegs || warm.globals != nil {
		snapshot = &frameSnapshot{predicate: predicate, savedCallRegs: savedCallRegs, globals: warm.globals}
	}
	if warm.copies != nil {
		snapshot.copies = warm.copies.final
		finalAliases = warm.copies.aliases[len(warm.copies.aliases)-1]
	}
	header := e.a.label()
	exitLabel := 0
	if scaled == nil && plans == nil && warm.cache == nil && coalesced == nil {
		unrollCand := warm
		unrollCand.loop = loop
		if u := e.planNativeLoopUnroll(start, unrollCand, predicate); u != nil {
			exitLabel = e.a.label()
			var deadOnBackedge map[slots.Slot]bool
			if values != nil {
				shared := e.coalescedRegisterSlots()
				for s, versions := range values.bySlot {
					if len(versions) < 2 || shared[s] || values.versions[versions[0]].last >= values.versions[versions[0]].first {
						continue
					}
					if warm.copies != nil && warm.copies.deferred[s] {
						continue
					}
					for _, idx := range versions[1:] {
						if !warm.elided[values.versions[idx].first/2] {
							if deadOnBackedge == nil {
								deadOnBackedge = map[slots.Slot]bool{}
							}
							deadOnBackedge[s] = true
							break
						}
					}
				}
			}
			e.emitNativeLoopUnrollCheck(u, header, false)
			unrollHeader := e.a.label()
			e.a.markLoopHeader(unrollHeader)
			e.loopCallRegsSaved = savedCallRegs
			for i := 0; i < u.copies; i++ {
				if i+1 < u.copies {
					e.loopDeadOnBackedge = deadOnBackedge
				} else {
					e.loopDeadOnBackedge = nil
				}
				e.emitMemoryRegionRange(start, r.end, warm, pcs, out)
			}
			e.loopCallRegsSaved = false
			e.loopDeadOnBackedge = nil
			e.frameAliases = finalAliases
			e.pollSnapshot = snapshot
			poll := e.a.label()
			e.a.mark(poll)
			e.privatePollLabels = append(e.privatePollLabels, poll)
			e.interrupt(uint32(r.end + 1))
			e.pollSnapshot = nil
			e.emitNativeLoopUnrollCheck(u, unrollHeader, true)
			e.predicateFlags(predicate)
			cc := x86IntegerCondition(predicate.in.Op)
			if e.a.arch == "arm64" {
				cc = armIntegerCondition(predicate.in.Op)
			}
			if !loop.yes {
				cc ^= 1
			}
			e.a.branch(header, true, cc)
			e.a.branch(exitLabel, false, 0)
			e.frameAliases = nil
			out.UnrolledLoops++
			out.UnrolledCopies += uint32(u.copies)
		}
	}
	e.a.markLoopHeader(header)
	if start%256 == 0 {
		e.interrupt(uint32(start))
	}
	e.loopCallRegsSaved = savedCallRegs
	if scaled == nil {
		e.emitMemoryRegionRange(start, r.end, warm, pcs, out)
	} else {
		_, size := memoryAccess(scaled.load.Op)
		offset := uint32(e.f.SourceMemoryOffset(scaled.load.Source))
		if e.a.arch == "arm64" {
			e.memoryARM64Indexed(scaled.load, true, size, e.registers[scaled.input], offset, scaled.scale)
		} else {
			e.memoryAMD64Indexed(scaled.load, true, size, e.registers[scaled.input], offset, scaled.scale)
		}
		e.boundsElided++
		e.directMemoryOperands++
		out.FusedIntegers++
		e.emitMemoryRegionRange(start+6, r.end, warm, pcs, out)
	}
	e.loopCallRegsSaved = false
	if e.loopBackedges == nil {
		e.loopBackedges = map[int]loopBackedge{}
	}
	edge := loopBackedge{header: header, exitLabel: exitLabel, yes: loop.yes, always: loop.always, flags: loop.flags, exit: loop.exit, restoreMemory: restoreMemory, snapshot: snapshot, aliases: finalAliases}
	if plans != nil {
		edge.branch = plans.at(r.end + 1)
		if !equalRegisterPlans(edge.branch, plans.at(start)) {
			edge.header = e.a.label()
			e.allocationEdges = append(e.allocationEdges, allocationEdge{label: edge.header, target: header, from: edge.branch, to: plans.at(start)})
		}
	}
	if plan != nil || coalesced != nil || plans != nil {
		edge.registers = previous
	}
	e.loopBackedges[r.end+1] = edge
}

// Equality exits must be reached before the cursor wraps. Nondivisible strides
// and all other progress failures take the original checked loop, not a trap.
func (e *functionEmitter) emitLoopProgress(loop memoryLoop, cold int) {
	e.slotLoad(loop.cursor, 0, false, false)
	if loop.zeroBound {
		e.test(false)
		e.branch(cold, "eq")
		if loop.stride < 1<<31 {
			if loop.stride == 1 {
				return
			}
			// Count UP to 0: remaining = uint32(-cursor), check remaining % stride == 0.
			if e.a.arch == "arm64" {
				e.a.word(0x4b0903ea) // neg w10, w9
			} else {
				e.a.bytes(0x89, 0xc1, 0xf7, 0xd9) // mov ecx, eax; neg ecx
			}
			e.emitLoopModZero(loop.stride, cold)
			return
		}
		// Count DOWN to 0: k = uint32(-stride), check cursor % k == 0.
		k := uint32(-int32(loop.stride))
		if k == 1 {
			return
		}
		if e.a.arch == "arm64" {
			e.registerMove(10, 9, false)
		} else {
			e.a.bytes(0x89, 0xc1) // mov ecx, eax
		}
		e.emitLoopModZero(k, cold)
		return
	}
	if loop.hasLimitSlot {
		e.slotLoad(loop.limitSlot, 1, false, false)
	} else {
		e.constant(1, uint64(loop.limit))
	}
	e.compare(false)
	e.branch(cold, "hs")
	if loop.stride == 1 {
		return
	}
	if e.a.arch == "arm64" {
		e.a.word(0x4b09014a) // sub w10, w10, w9
	} else {
		e.a.bytes(0x29, 0xc1) // sub ecx, eax
	}
	e.emitLoopModZero(loop.stride, cold)
}

// Check reg 1 (w10 / ecx) % divisor == 0, branching to cold on nonzero remainder.
func (e *functionEmitter) emitLoopModZero(divisor uint32, cold int) {
	if divisor&(divisor-1) == 0 {
		if e.a.arch == "arm64" {
			e.constant(2, uint64(divisor-1))
			e.a.word(0x6a0b014b) // ands w11, w10, w11
		} else {
			e.a.bytes(0xf7, 0xc1) // test ecx, imm32
			e.a.word(divisor - 1)
		}
	} else if e.a.arch == "arm64" {
		e.constant(2, uint64(divisor))
		e.a.word(0x1ac00800 | 11<<16 | 10<<5 | 9)         // udiv w9, w10, w11
		e.a.word(0x1b008000 | 11<<16 | 10<<10 | 9<<5 | 9) // msub w9, w9, w11, w10
		e.a.word(0x7100013f)                              // cmp w9, #0
	} else {
		e.a.bytes(0x89, 0xc8) // mov eax, ecx
		e.constant(1, uint64(divisor))
		e.a.bytes(0x31, 0xd2, 0xf7, 0xf1, 0x85, 0xd2) // xor edx,edx; div ecx; test edx,edx
	}
	e.branch(cold, "ne")
}

// The initial address wraps exactly once as an i32 operand. Its whole future
// span and nonwrapping memarg are then checked with widened arithmetic. Reading
// basis locals at the entry creates no dependency on interior temporary slots.
func (e *functionEmitter) emitLoopSpan(loop memoryLoop, span loopSpan, cold int) {
	spanInd, spanStride := span.ind, span.stride
	if span.cursor && spanStride == 0 {
		spanInd, spanStride = loop.cursor, loop.stride
	}
	moving := span.cursor && spanStride != 0
	cStep := loop.stride
	if moving {
		// Compute delta64 = uint64(trips - 1) * uint64(spanStride) in reg 1 (x10 / rcx).
		e.slotLoad(loop.cursor, 0, false, false)
		if loop.zeroBound {
			if loop.stride < 1<<31 {
				if e.a.arch == "arm64" {
					e.a.word(0x4b0903ea) // neg w10, w9
				} else {
					e.a.bytes(0x89, 0xc1, 0xf7, 0xd9) // mov ecx, eax; neg ecx
				}
			} else {
				cStep = uint32(-int32(loop.stride))
				if e.a.arch == "arm64" {
					e.registerMove(10, 9, false)
				} else {
					e.a.bytes(0x89, 0xc1) // mov ecx, eax
				}
			}
		} else {
			if loop.hasLimitSlot {
				e.slotLoad(loop.limitSlot, 1, false, false)
			} else {
				e.constant(1, uint64(loop.limit))
			}
			if e.a.arch == "arm64" {
				e.a.word(0x4b09014a) // sub w10, w10, w9
			} else {
				e.a.bytes(0x29, 0xc1) // sub ecx, eax
			}
		}
		// reg 1 now holds dist32 = trips * cStep (nonzero, divisible by cStep).
		// Subtract cStep to obtain lastDist32 = (trips - 1) * cStep.
		e.constant(2, uint64(cStep))
		if e.a.arch == "arm64" {
			e.a.word(0x4b0b014a) // sub w10, w10, w11
		} else {
			e.a.bytes(0x29, 0xd1) // sub ecx, edx
		}
		if spanStride != cStep {
			// tripsMinus1 = lastDist32 / cStep
			if cStep > 1 {
				if cStep&(cStep-1) == 0 {
					shift := uint32(bits.TrailingZeros32(cStep))
					if e.a.arch == "arm64" {
						e.a.word(0x53007d4a | shift<<16) // lsr w10, w10, #shift
					} else {
						e.a.bytes(0xc1, 0xe9, byte(shift)) // shr ecx, shift
					}
				} else if e.a.arch == "arm64" {
					e.constant(2, uint64(cStep))
					e.a.word(0x1acb094a) // udiv w10, w10, w11
				} else {
					e.a.bytes(0x89, 0xc8, 0x31, 0xd2) // mov eax, ecx; xor edx, edx
					e.constant(1, uint64(cStep))
					e.a.bytes(0xf7, 0xf1, 0x89, 0xc1) // div ecx; mov ecx, eax
				}
			}
			// delta64 = uint64(tripsMinus1) * uint64(spanStride)
			if spanStride > 1 {
				if spanStride&(spanStride-1) == 0 {
					shift := uint32(bits.TrailingZeros32(spanStride))
					if e.a.arch == "arm64" {
						e.a.word(0xd340014a | (64-shift)<<16 | (63-shift)<<10) // lsl x10, x10, #shift
					} else {
						e.a.bytes(0x48, 0xc1, 0xe1, byte(shift)) // shl rcx, shift
					}
				} else {
					e.constant(2, uint64(spanStride))
					if e.a.arch == "arm64" {
						e.a.word(0x9bab7d4a) // umull x10, w10, w11
					} else {
						e.a.bytes(0x48, 0x0f, 0xaf, 0xca) // imul rcx, rdx
					}
				}
			}
		}
	}
	if span.base == slots.NoSlot {
		e.constant(0, 0)
	} else {
		e.slotLoad(span.base, 0, false, false)
	}
	if moving {
		e.slotLoad(spanInd, 2, false, false)
		if e.a.arch == "arm64" {
			e.a.word(0x0b0b0129) // add w9, w9, w11
		} else {
			e.a.bytes(0x01, 0xd0) // add eax, edx
		}
	}
	if span.bias != 0 {
		e.constant(2, uint64(span.bias))
		if e.a.arch == "arm64" {
			e.a.word(0x0b0b0129) // add w9, w9, w11
		} else {
			e.a.bytes(0x01, 0xd0) // add eax, edx
		}
	}
	hi := byte(8)
	if e.a.arch == "amd64" {
		hi = 7
	}
	if moving {
		if e.a.arch == "arm64" {
			e.a.word(0xab0a0129)      // adds x9, x9, x10
			e.a.branch(cold, true, 2) // b.cs cold (64-bit overflow)
		} else {
			e.a.bytes(0x48, 0x01, 0xc8) // add rax, rcx
			e.a.branch(cold, true, 2)   // jc cold
		}
		if spanStride != cStep {
			// Ensure start0 + delta64 <= 2^32 before adding span.extent so
			// the next addition cannot overflow 64-bit arithmetic.
			e.constant(1, 1<<32)
			e.compare(true)
			e.a.branch(cold, true, hi)
		}
	}
	if e.a.arch == "arm64" {
		e.memoryOffsetARM64(span.extent)
	} else {
		if span.extent <= math.MaxInt32 {
			e.a.bytes(0x48, 0x05)
			e.a.word(uint32(span.extent))
		} else {
			e.constant(1, span.extent)
			e.a.bytes(0x48, 0x01, 0xc8)
		}
	}
	e.constant(1, 1<<32)
	e.compare(true)
	e.a.branch(cold, true, hi)
	if e.a.arch == "arm64" {
		e.a.word(0xeb11013f) // cmp x9, x17
	} else {
		e.a.bytes(0x4c, 0x39, 0xd8) // cmp rax, r11
	}
	e.a.branch(cold, true, hi)
}
