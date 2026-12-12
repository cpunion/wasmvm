package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type deadTempEntry struct {
	slot     slots.Slot
	reg      byte // 13 or 11 on arm64
	usePC    int
	consumed bool
}

func (e *functionEmitter) hasDeadTemps() bool {
	return e.deadTempCount != 0
}

// readIntegerHome returns an integer slot's physical register from either the
// permanent register map or an active ARM64 dead-temp scratch register, marking
// any matching dead temp consumed.
func (e *functionEmitter) readIntegerHome(slot slots.Slot) (byte, bool) {
	slot = e.frameRead(slot)
	if r, ok := e.registers[slot]; ok {
		return r, true
	}
	return e.readDeadTempReg(slot)
}

func (e *functionEmitter) readDeadTempReg(slot slots.Slot) (byte, bool) {
	for i := 0; i < e.deadTempCount; i++ {
		if e.deadTemps[i].slot == slot {
			e.deadTemps[i].consumed = true
			return e.deadTemps[i].reg, true
		}
	}
	return 0, false
}

// killDeadTempSlot discards an active dead-temp entry when its slot is
// overwritten without needing a frame store.
func (e *functionEmitter) killDeadTempSlot(slot slots.Slot) {
	for i := 0; i < e.deadTempCount; i++ {
		if e.deadTemps[i].slot == slot {
			e.deadTempCount--
			e.deadTemps[i] = e.deadTemps[e.deadTempCount]
			e.deadTemps[e.deadTempCount] = deadTempEntry{}
			return
		}
	}
}

// retireDeadTemps drops consumed dead temps and defensively spills any
// remaining entry whose planned consumer PC has been reached or passed.
func (e *functionEmitter) retireDeadTemps(pc int) {
	out := 0
	for i := 0; i < e.deadTempCount; i++ {
		dt := e.deadTemps[i]
		if dt.consumed {
			continue
		}
		if dt.usePC <= pc {
			e.frameRegister(dt.slot, dt.reg, false, true)
			continue
		}
		e.deadTemps[out] = dt
		out++
	}
	for i := out; i < e.deadTempCount; i++ {
		e.deadTemps[i] = deadTempEntry{}
	}
	e.deadTempCount = out
}

// flushDeadTemps spills every unconsumed active dead temp to its canonical
// frame slot and clears the scratch table.
func (e *functionEmitter) flushDeadTemps() {
	n := e.deadTempCount
	if n == 0 {
		return
	}
	saved := e.deadTemps
	e.deadTempCount = 0
	e.deadTemps = [2]deadTempEntry{}
	for i := 0; i < n; i++ {
		if !saved[i].consumed {
			e.frameRegister(saved[i].slot, saved[i].reg, false, true)
		}
	}
}

// flushDeadTempReg spills any active dead temp occupying reg (e.g. x11 before
// an instruction that uses x11 as scratch) while preserving x13.
func (e *functionEmitter) flushDeadTempReg(reg byte) {
	out := 0
	for i := 0; i < e.deadTempCount; i++ {
		dt := e.deadTemps[i]
		if dt.reg == reg {
			if !dt.consumed {
				e.frameRegister(dt.slot, dt.reg, false, true)
			}
			continue
		}
		e.deadTemps[out] = dt
		out++
	}
	for i := out; i < e.deadTempCount; i++ {
		e.deadTemps[i] = deadTempEntry{}
	}
	e.deadTempCount = out
}

// flushDeadTempsAfter spills any unconsumed dead temp whose planned consumer is
// strictly after pc (used before a guarded memory op at pc so traps never see
// an unspilled unrelated temp).
func (e *functionEmitter) flushDeadTempsAfter(pc int) {
	out := 0
	for i := 0; i < e.deadTempCount; i++ {
		dt := e.deadTemps[i]
		if dt.usePC > pc {
			if !dt.consumed {
				e.frameRegister(dt.slot, dt.reg, false, true)
			}
			continue
		}
		e.deadTemps[out] = dt
		out++
	}
	for i := out; i < e.deadTempCount; i++ {
		e.deadTemps[i] = deadTempEntry{}
	}
	e.deadTempCount = out
}

func (e *functionEmitter) tryAllocDeadTemp(defPC int, dst slots.Slot) (byte, bool) {
	if defPC < 0 || e.inColdEntry || e.a.arch != "arm64" || !e.unmetered ||
		(!e.frameRegisters && !e.guardedMemory) || e.valueFlow == nil ||
		e.deferredFrameSlots != nil || e.frameAliases != nil {
		return 0, false
	}
	if dst == slots.NoSlot || dst < slots.Slot(e.f.LocalCount) {
		return 0, false
	}
	typ := e.f.Slots[dst]
	if typ != wasm.I32 && typ != wasm.I64 {
		return 0, false
	}
	if _, ok := e.registers[dst]; ok {
		return 0, false
	}
	if _, ok := e.floatRegisters[dst]; ok {
		return 0, false
	}
	if _, ok := e.vectorRegisters[dst]; ok {
		return 0, false
	}
	if !e.isDeadTemp(defPC, dst, 1) {
		return 0, false
	}
	usePC, noX11, ok := e.deadTempConsumer(defPC, dst)
	if !ok {
		return 0, false
	}
	// Pick a scratch register not occupied by another still-live dead temp.
	var busy13, busy11 bool
	for i := 0; i < e.deadTempCount; i++ {
		dt := e.deadTemps[i]
		if dt.consumed || dt.slot == dst {
			continue
		}
		if dt.reg == 13 {
			busy13 = true
		} else if dt.reg == 11 {
			busy11 = true
		}
	}
	var reg byte
	if !busy13 {
		reg = 13
	} else if !busy11 && !noX11 {
		reg = 11
	} else {
		return 0, false
	}
	// Replace any consumed/same-slot entry in place before appending.
	e.killDeadTempSlot(dst)
	for i := 0; i < e.deadTempCount; i++ {
		if e.deadTemps[i].consumed && e.deadTemps[i].reg == reg {
			e.deadTemps[i] = deadTempEntry{slot: dst, reg: reg, usePC: usePC}
			return reg, true
		}
	}
	if e.deadTempCount >= len(e.deadTemps) {
		return 0, false
	}
	e.deadTemps[e.deadTempCount] = deadTempEntry{slot: dst, reg: reg, usePC: usePC}
	e.deadTempCount++
	return reg, true
}

func (e *functionEmitter) deadTempOpSafe(in slots.Instruction, allowGuardedMem bool) (safe, clobbersX11 bool) {
	op := in.Op
	switch {
	case op == 0x41 || op == 0x42 || op == 0x20 || op == 0x21 || op == 0x22:
		return true, false
	case op == 0x1b:
		return in.Dst != slots.NoSlot && e.f.Slots[in.Dst] != wasm.V128 && e.f.Slots[in.Dst] != wasm.F32 && e.f.Slots[in.Dst] != wasm.F64, true
	case op == 0x23 || op == 0x24:
		_, typ, ok := globalCell(e.f, in, e.config)
		return ok && typ != wasm.V128, true
	case op == 0xd1:
		return true, false
	case isInteger(op):
		return armIntegerSupported(op, in.B), false
	case allowGuardedMem && (isScalarIntegerLoad(op) || isScalarIntegerStore(op)):
		return e.isGuardedMemoryAccess(in), false
	default:
		return false, false
	}
}

// deadTempConsumer scans forward within the same straight-line bucket and
// allocation block to verify that dst is consumed once within 8 instructions
// without any intervening branch target, poll, trap, or clobbering op.
func (e *functionEmitter) deadTempConsumer(defPC int, dst slots.Slot) (usePC int, noX11 bool, ok bool) {
	limit := len(e.f.Code)
	if e.allocationLimit > 0 && e.allocationLimit < limit {
		limit = e.allocationLimit
	}
	bucketEnd := (defPC/256 + 1) * 256
	if bucketEnd < limit {
		limit = bucketEnd
	}
	if e.nativeRegionLimit > defPC && e.nativeRegionLimit < limit {
		limit = e.nativeRegionLimit
	}
	if defPC+9 < limit {
		limit = defPC + 9
	}
	for k := defPC + 1; k < limit; k++ {
		if k%256 == 0 || e.regionStarts[k] || e.elidedPCs[k] {
			return 0, false, false
		}
		if e.branchTargets != nil && k < len(e.branchTargets) && e.branchTargets[k] {
			return 0, false, false
		}
		if _, back := e.loopBackedges[k]; back {
			return 0, false, false
		}
		in := e.f.Code[k]
		reads := 0
		if in.A == dst {
			reads++
		}
		if in.B == dst {
			reads++
		}
		if in.C == dst {
			reads++
		}
		if reads > 1 {
			return 0, false, false
		}
		if reads == 1 {
			safe, clob11 := e.deadTempOpSafe(in, true)
			if !safe {
				return 0, false, false
			}
			// Do not hold a dead temp in x11 if the consumer itself uses x11
			// before reading the dead temp (e.g. select condition or global.set).
			if clob11 {
				noX11 = true
			}
			return k, noX11, true
		}
		if in.Dst == dst {
			return 0, false, false
		}
		safe, clob11 := e.deadTempOpSafe(in, false)
		if !safe {
			return 0, false, false
		}
		if clob11 {
			noX11 = true
		}
	}
	return 0, false, false
}
