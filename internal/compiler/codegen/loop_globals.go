package codegen

import (
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type loopGlobal struct {
	index                   uint32
	offset                  uint32
	typ                     wasm.ValueType
	reg                     byte
	written                 bool
	homeSlot                slots.Slot
	getPC                   int
	setPC                   int
	getSlot                 slots.Slot
	forwardToPC             int
	getSlotDeadAfterForward bool
}

type loopGlobals struct {
	byOffset map[uint32]*loopGlobal
	list     []*loopGlobal
}

func (g *loopGlobals) at(offset uint32) *loopGlobal {
	if g == nil {
		return nil
	}
	return g.byOffset[offset]
}

func (g *loopGlobals) forwardOperand(pc int, s slots.Slot) slots.Slot {
	if g == nil || s == slots.NoSlot {
		return s
	}
	for _, entry := range g.list {
		if entry.getSlot != slots.NoSlot && s == entry.getSlot && pc > entry.getPC && pc <= entry.forwardToPC {
			return entry.homeSlot
		}
	}
	return s
}

func (e *functionEmitter) isLoopGlobal(in slots.Instruction) bool {
	_, _, ok := globalCell(e.f, in, e.config)
	return ok
}

// Keep loop-local mutable numeric globals in registers across a proven
// nontrapping backedge. Wasm globals are strictly per-store and unshared.
// Limiting to at most one mutable global index per loop guarantees absence of
// cross-index aliasing even for imported globals bound to the same host cell.
// Modified globals are flushed to their cells on every exit and cold poll.
func (e *functionEmitter) planLoopGlobals(start int, r memoryRegion) *loopGlobals {
	if !e.unmetered || r.loop == nil || r.loop.memory != nil || r.heap != nil || r.values != nil || start%256 == 0 {
		return nil
	}
	var mutableSeen map[uint32]*loopGlobal
	getCount, setCount := 0, 0
	for pc := start; pc <= r.end; pc++ {
		if r.elided[pc] {
			continue
		}
		in := e.f.Code[pc]
		if in.Op != 0x23 && in.Op != 0x24 {
			continue
		}
		offset, typ, ok := globalCell(e.f, in, e.config)
		if !ok {
			return nil
		}
		if e.runtimeGlobalValues[offset] {
			continue
		}
		index := e.f.SourceA(in.Source)
		if !e.config.Globals[index].Mutable {
			continue
		}
		if typ != wasm.I32 && typ != wasm.I64 && typ != wasm.F32 && typ != wasm.F64 && typ != wasm.V128 {
			return nil
		}
		if mutableSeen == nil {
			mutableSeen = map[uint32]*loopGlobal{}
		}
		entry, exists := mutableSeen[index]
		if !exists {
			if len(mutableSeen) != 0 {
				// Multiple distinct mutable global indices could alias if imported.
				return nil
			}
			entry = &loopGlobal{index: index, offset: offset, typ: typ, homeSlot: slots.NoSlot, getPC: -1, setPC: -1, getSlot: slots.NoSlot, forwardToPC: -1}
			mutableSeen[index] = entry
		}
		if in.Op == 0x23 {
			getCount++
			if entry.getPC < 0 {
				entry.getPC = pc
			}
		} else {
			setCount++
			entry.written = true
			if entry.setPC < 0 {
				entry.setPC = pc
			}
		}
	}
	if len(mutableSeen) == 0 {
		return nil
	}
	var intUsed, floatUsed [32]bool
	plan := e.currentRegisterPlan()
	if plan != nil {
		for _, reg := range plan.homes {
			intUsed[reg] = true
		}
		for _, reg := range plan.floats {
			floatUsed[reg] = true
		}
		for _, reg := range plan.vectors {
			floatUsed[reg] = true
		}
	}
	for _, reg := range e.constantRegisters {
		intUsed[reg] = true
	}
	for _, reg := range e.runtimeRegisters {
		intUsed[reg] = true
	}
	for _, entry := range e.heapCaches {
		intUsed[entry.key], intUsed[entry.address] = true, true
	}
	for _, reg := range e.vectorConstants {
		floatUsed[reg] = true
	}
	intPool := e.integerRegisterPool()
	floatPool := e.floatRegisterPool()
	out := &loopGlobals{byOffset: make(map[uint32]*loopGlobal, len(mutableSeen))}
	indices := make([]uint32, 0, len(mutableSeen))
	for index := range mutableSeen {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	for _, index := range indices {
		entry := mutableSeen[index]
		if getCount == 1 && setCount == 1 && entry.getPC >= 0 && entry.setPC > entry.getPC {
			if reg, home, fwdSlot, fwdTo, deadAfter, ok := e.loopGlobalHome(start, r, entry, plan); ok {
				entry.reg = reg
				entry.homeSlot = home
				entry.getSlot = fwdSlot
				entry.forwardToPC = fwdTo
				entry.getSlotDeadAfterForward = deadAfter
				out.byOffset[entry.offset] = entry
				out.list = append(out.list, entry)
				continue
			}
			// On a single get/set integer global whose slot cannot share the
			// home register, wrapping the update in two extra serial copies can
			// be slower than hardware integer store-to-load forwarding.
			if entry.typ == wasm.I32 || entry.typ == wasm.I64 {
				return nil
			}
		}
		var reg byte
		allocated := false
		if entry.typ == wasm.I32 || entry.typ == wasm.I64 {
			for _, r := range intPool {
				if !intUsed[r] {
					intUsed[r] = true
					reg, allocated = r, true
					break
				}
			}
		} else {
			for _, r := range floatPool {
				if !floatUsed[r] {
					floatUsed[r] = true
					reg, allocated = r, true
					break
				}
			}
		}
		if !allocated {
			return nil
		}
		entry.reg = reg
		out.byOffset[entry.offset] = entry
		out.list = append(out.list, entry)
	}
	return out
}

// Reuse the global.set input's unique register home across the backedge when
// that temporary slot is neither read/written before global.get nor modified
// after global.set. When global.get writes a distinct slot, forward reads of
// that slot to the shared home before the home is overwritten, keeping the
// loop-carried dependency free of redundant register-to-register copies while
// preserving every frame word on exit and poll.
func (e *functionEmitter) loopGlobalHome(start int, r memoryRegion, entry *loopGlobal, plan *registerPlan) (byte, slots.Slot, slots.Slot, int, bool, bool) {
	if plan == nil || r.copies != nil {
		return 0, slots.NoSlot, slots.NoSlot, -1, false, false
	}
	setSlot := e.f.Code[entry.setPC].A
	getSlot := e.f.Code[entry.getPC].Dst
	if setSlot == slots.NoSlot || setSlot < slots.Slot(e.f.LocalCount) {
		return 0, slots.NoSlot, slots.NoSlot, -1, false, false
	}
	kind, reg := registerLocation(plan, setSlot)
	if kind == 0 {
		return 0, slots.NoSlot, slots.NoSlot, -1, false, false
	}
	if entry.typ == wasm.I32 || entry.typ == wasm.I64 {
		if kind != 1 {
			return 0, slots.NoSlot, slots.NoSlot, -1, false, false
		}
	} else if entry.typ == wasm.F32 || entry.typ == wasm.F64 {
		if kind != 2 {
			return 0, slots.NoSlot, slots.NoSlot, -1, false, false
		}
	} else if entry.typ == wasm.V128 {
		if kind != 3 {
			return 0, slots.NoSlot, slots.NoSlot, -1, false, false
		}
	}
	// Require a unique physical home (no coalesced alias sharing reg).
	count := 0
	for _, s := range plan.slots {
		k, hr := registerLocation(plan, s)
		if k == kind && hr == reg {
			count++
		}
	}
	if count != 1 {
		return 0, slots.NoSlot, slots.NoSlot, -1, false, false
	}
	// Ensure setSlot is unread/unwritten before getPC and unwritten after setPC,
	// and check canonical 32-bit writes for i32.
	probe := *e
	probe.regionLimit, probe.regionEnd = r.end+1, r.end+1
	probe.provenPCs, probe.guardPCs, probe.elidedPCs = r.proven, r.guards, r.elided
	probe.regionPredicate, probe.addresses = r.predicate, r.addresses
	canonical := true
	firstHomeWrite := -1
	for pc := start; pc <= r.end; pc++ {
		if r.elided[pc] {
			if e.f.Code[pc].Dst == setSlot && (r.predicate == nil || pc != r.end) {
				return 0, slots.NoSlot, slots.NoSlot, -1, false, false
			}
			continue
		}
		if pc > entry.setPC {
			if p, ok := probe.planDeadImmediate(pc); ok && p.end == pc+2 && p.end <= r.end && p.original == setSlot && (p.in.Op == 0x6a || p.in.Op == 0x6b || p.in.Op == 0x7c || p.in.Op == 0x7d) && p.in.Dst != setSlot && probe.canRegisterImmediate(p.in.Op, p.in.Dst, p.in.A, p.value) {
				predicateOverwrites := r.predicate != nil && r.predicate.in.Dst == setSlot
				if predicateOverwrites {
					for q := p.end + 1; q < r.end; q++ {
						if r.elided[q] {
							continue
						}
						qin := e.f.Code[q]
						if rd, _ := loopSlotUse(qin, slots.Slot(e.f.SourceA(qin.Source)), setSlot); rd {
							predicateOverwrites = false
							break
						}
					}
				}
				overwritten := predicateOverwrites || probe.overwrittenBeforeExit(p.end+1, setSlot)
				safe := p.original != setSlot || overwritten
				safe = safe && (p.end == pc+1 || e.f.Code[p.end].Dst != setSlot || overwritten)
				for q := pc; q <= p.end; q++ {
					safe = safe && !r.elided[q]
				}
				if safe {
					pc = p.end
					continue
				}
			}
		}
		in := e.f.Code[pc]
		read, write := loopSlotUse(in, slots.Slot(e.f.SourceA(in.Source)), setSlot)
		if pc < entry.getPC && (read || write) {
			return 0, slots.NoSlot, slots.NoSlot, -1, false, false
		}
		if pc > entry.setPC && write {
			return 0, slots.NoSlot, slots.NoSlot, -1, false, false
		}
		if pc > entry.getPC && pc < entry.setPC && write {
			if firstHomeWrite < 0 {
				firstHomeWrite = pc
			}
			if entry.typ == wasm.I32 {
				op := in.Op
				canonical = canonical && (op >= 0x45 && op <= 0x5a || op >= 0x67 && op <= 0x78 || op == 0x41 && e.f.SourceBits(in.Source) <= 0xffffffff)
			}
		}
		if pc == entry.getPC && setSlot != getSlot && (read || write) {
			return 0, slots.NoSlot, slots.NoSlot, -1, false, false
		}
	}
	if !canonical {
		return 0, slots.NoSlot, slots.NoSlot, -1, false, false
	}
	fwdSlot, fwdTo := slots.NoSlot, -1
	deadAfter := false
	if getSlot != slots.NoSlot && getSlot != setSlot && firstHomeWrite > entry.getPC {
		// Verify getSlot is not overwritten before firstHomeWrite and setSlot is
		// not read before firstHomeWrite, so setSlot holds the exact value of
		// getSlot at every instruction in (getPC, firstHomeWrite].
		safe := true
		for pc := entry.getPC + 1; pc < firstHomeWrite; pc++ {
			if r.elided[pc] {
				continue
			}
			in := e.f.Code[pc]
			local := slots.Slot(e.f.SourceA(in.Source))
			if _, w := loopSlotUse(in, local, getSlot); w {
				safe = false
				break
			}
			if rHome, wHome := loopSlotUse(in, local, setSlot); rHome || wHome {
				safe = false
				break
			}
		}
		if safe {
			fwdSlot = getSlot
			fwdTo = firstHomeWrite
			deadAfter = true
			for pc := firstHomeWrite + 1; pc <= r.end; pc++ {
				if r.elided[pc] {
					continue
				}
				in := e.f.Code[pc]
				if rd, _ := loopSlotUse(in, slots.Slot(e.f.SourceA(in.Source)), getSlot); rd {
					deadAfter = false
					break
				}
			}
		}
	}
	return reg, setSlot, fwdSlot, fwdTo, deadAfter, true
}

func loopSlotUse(in slots.Instruction, local, target slots.Slot) (read, write bool) {
	if in.Op == 0x20 {
		return local == target, in.Dst == target
	}
	if in.Op == 0x21 || in.Op == 0x22 {
		return in.A == target, local == target || in.Dst == target
	}
	read = in.A == target || in.B == target || in.C == target
	write = in.Dst == target
	return read, write
}

func (e *functionEmitter) loadLoopGlobalCell(g *loopGlobal) {
	base := e.runtimeBase(g.offset)
	if g.typ == wasm.V128 {
		if e.a.arch == "arm64" {
			e.a.word(0x3dc00000 | uint32(base)<<5 | uint32(g.reg))
		} else {
			e.a.bytes(0xf3)
			if g.reg >= 8 {
				e.a.bytes(0x44)
			}
			e.a.bytes(0x0f, 0x6f, (g.reg&7)<<3|base)
		}
		return
	}
	e.globalRegisterMemory(g.reg, base, false, g.typ)
}

func (e *functionEmitter) flushLoopGlobals(globals *loopGlobals) {
	if globals == nil {
		return
	}
	for _, g := range globals.list {
		if !g.written {
			continue
		}
		base := e.runtimeBase(g.offset)
		if g.typ == wasm.V128 {
			if e.a.arch == "arm64" {
				e.a.word(0x3d800000 | uint32(base)<<5 | uint32(g.reg))
			} else {
				e.a.bytes(0xf3)
				if g.reg >= 8 {
					e.a.bytes(0x44)
				}
				e.a.bytes(0x0f, 0x7f, (g.reg&7)<<3|base)
			}
			continue
		}
		e.globalRegisterMemory(g.reg, base, true, g.typ)
	}
}

func (e *functionEmitter) initializeLoopGlobals(globals *loopGlobals) {
	for _, g := range globals.list {
		e.loadLoopGlobalCell(g)
	}
}

func (e *functionEmitter) emitLoopGlobalGet(in slots.Instruction, g *loopGlobal) {
	if g.getSlotDeadAfterForward && in.Dst == g.getSlot && e.loopDeadOnBackedge != nil && e.loopDeadOnBackedge[in.Dst] {
		return
	}
	if g.typ == wasm.V128 {
		e.vectorStore(in.Dst, g.reg)
		return
	}
	if g.typ == wasm.F32 || g.typ == wasm.F64 {
		wide := g.typ == wasm.F64
		if r, ok := e.floatRegisters[in.Dst]; ok {
			e.floatMove(r, g.reg, wide)
			return
		}
		e.floatToInteger(e.operandRegister(0), g.reg, wide)
		e.slotStore(in.Dst, 0, false)
		return
	}
	wide := g.typ == wasm.I64
	if r, ok := e.registers[in.Dst]; ok {
		if r != g.reg {
			e.registerMove(r, g.reg, wide)
		}
		return
	}
	e.registerMove(e.operandRegister(0), g.reg, wide)
	e.slotStore(in.Dst, 0, false)
}

func (e *functionEmitter) emitLoopGlobalSet(in slots.Instruction, g *loopGlobal) {
	src := e.frameRead(in.A)
	if g.typ == wasm.V128 {
		r := e.vectorOperand(src, 0)
		e.vectorMove(g.reg, r)
		return
	}
	if g.typ == wasm.F32 || g.typ == wasm.F64 {
		wide := g.typ == wasm.F64
		if r, ok := e.floatRegisters[src]; ok {
			e.floatMove(g.reg, r, wide)
			return
		}
		e.slotLoad(src, 0, false, wide)
		e.floatFromInteger(g.reg, e.operandRegister(0), wide)
		return
	}
	wide := g.typ == wasm.I64
	if r, ok := e.registers[src]; ok {
		if r != g.reg {
			e.registerMove(g.reg, r, wide)
		}
		return
	}
	e.slotLoad(src, 0, false, wide)
	e.registerMove(g.reg, e.operandRegister(0), wide)
}
