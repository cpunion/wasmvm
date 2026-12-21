package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type memoryOperand struct {
	bits                uint32
	canonical, constant bool
}

// Entry slots may retain arbitrary upper Lo bits. Only definitions executed in
// this bounded region establish a zero-extended i32 index or exact constant.
// Interior cold entries retain the original checked address calculation.
func (e *functionEmitter) memoryOperandFacts(start, end int, r memoryRegion) map[int]memoryOperand {
	return e.memoryOperandFactsScratch(start, end, r, make([]memoryOperand, len(e.f.Slots)), make([]uint32, len(e.f.Slots)), 1)
}

func (e *functionEmitter) memoryOperandFactsScratch(start, end int, r memoryRegion, vals []memoryOperand, gen []uint32, epoch uint32) map[int]memoryOperand {
	if (e.a.arch != "amd64" && e.a.arch != "arm64") || len(r.proven) == 0 {
		return nil
	}
	get := func(s slots.Slot) memoryOperand {
		if int(s) < len(gen) && gen[s] == epoch {
			return vals[s]
		}
		return memoryOperand{}
	}
	set := func(s slots.Slot, v memoryOperand) {
		if int(s) < len(gen) {
			gen[s] = epoch
			vals[s] = v
		}
	}
	var operands map[int]memoryOperand
	for pc := start; pc < end; pc++ {
		if r.elided[pc] {
			continue
		}
		in := e.f.Code[pc]
		src := e.f.SourceWasm(in.Source)
		a, b, v := get(in.A), get(in.B), memoryOperand{}
		if r.proven[pc] && isMemoryAccess(in.Op) {
			address := in.A
			if remap, ok := r.addresses[pc]; ok {
				address = remap.local
			}
			operand := get(address)
			if address != slots.NoSlot && e.f.Slots[address] == wasm.I32 && operand.canonical {
				if operands == nil {
					operands = map[int]memoryOperand{}
				}
				operands[pc] = operand
			}
		}
		switch in.Op {
		case 0x20:
			v = get(slots.Slot(src.A))
		case 0x21, 0x22:
			v = a
			set(slots.Slot(src.A), v)
		case 0x41:
			v = memoryOperand{uint32(src.Bits), true, true}
		case 0x1b, 0x1c:
			v.canonical = a.canonical && b.canonical
			v.constant = a.constant && b.constant && a.bits == b.bits
			v.bits = a.bits
		default:
			if in.Dst != slots.NoSlot && e.f.Slots[in.Dst] == wasm.I32 {
				v.canonical = isInteger(in.Op) || isFloat(in.Op) || isConversion(in.Op)
				if isMemoryAccess(in.Op) {
					load, _ := memoryAccess(in.Op)
					v.canonical = load
				}
			}
		}
		if in.Dst != slots.NoSlot {
			set(in.Dst, v)
		}
	}
	return operands
}

// R10 is the stable memory base. Index 4 denotes no index, since RSP is never
// allocated to a guest value. All other indexes use the ordinary SIB form.
func (a *assembler) xmemoryAddress(reg, index byte, offset uint32) {
	a.xscaledMemoryAddress(reg, index, offset, 0)
}

func (a *assembler) xscaledMemoryAddress(reg, index byte, offset uint32, scale byte) {
	mode := byte(0)
	if offset != 0 {
		mode = 0x40
		if offset >= 128 {
			mode = 0x80
		}
	}
	if index == 4 {
		a.bytes(mode | (reg&7)<<3 | 2)
	} else {
		a.bytes(mode|(reg&7)<<3|4, scale<<6|(index&7)<<3|2)
	}
	if mode == 0x40 {
		a.bytes(byte(offset))
	} else if mode == 0x80 {
		a.word(offset)
	}
}

// Fold a proven nonwrapping i32 scale into the load's address generator. Only
// the normal bounded path can consume the three instructions; independent PCs
// retain their original checked bodies. Every unobserved temporary must already
// be overwritten before the next effect, trap, poll or region exit.
func (e *functionEmitter) combineScaledMemory(pc int) (int, bool) {
	if !e.unmetered || (e.a.arch != "amd64" && e.a.arch != "arm64") || e.f.Code[pc].Op != 0x41 || pc+2 >= e.codeLimit() {
		return 0, false
	}
	scale := e.memoryScales[pc+1]
	if scale == 0 {
		return 0, false
	}
	p, ok := e.planDeadImmediate(pc)
	if !ok || p.end != pc+1 {
		return 0, false
	}
	load := e.f.Code[pc+2]
	proven := e.provenPCs[pc+2]
	guarded := !proven && e.isGuardedMemoryAccess(load)
	if !isMemoryAccess(load.Op) || load.A != p.original || (!proven && !guarded) || e.elidedPCs[pc+1] || e.elidedPCs[pc+2] {
		return 0, false
	}
	isLoad, size := memoryAccess(load.Op)
	if !isLoad {
		return 0, false
	}
	if _, remapped := e.addresses[pc+2]; remapped {
		return 0, false
	}
	offset := e.f.SourceMemoryOffset(load.Source)
	maxOffset := uint64(0x7fffffff)
	if e.a.arch == "arm64" {
		maxOffset = 1<<24 - 1
	}
	if offset > maxOffset || p.original != load.Dst && !e.isDeadTemp(pc+1, p.original, 1) && !e.overwrittenBeforeExit(pc+3, p.original) {
		return 0, false
	}
	// The range proof came from a normal i32 definition. Use a narrow scratch
	// copy when no home is resident; incoming raw frame upper bits never become
	// part of the 64-bit effective address.
	index, resident := e.registers[e.frameRead(p.in.A)]
	if !resident {
		if e.a.arch == "arm64" {
			e.slotLoad(p.in.A, 2, false, false)
			index = 11
		} else {
			e.slotLoad(p.in.A, 0, false, false)
			index = 0
		}
	}
	if guarded {
		e.beginGuardTrap(e.f.SourceOffset(load.Source))
	}
	if e.a.arch == "arm64" {
		e.memoryARM64Indexed(load, true, size, index, uint32(offset), scale)
	} else {
		e.memoryAMD64Indexed(load, true, size, index, uint32(offset), scale)
	}
	if guarded {
		e.finishGuardTrap()
	}
	if proven {
		e.boundsElided++
	}
	e.directMemoryOperands++
	return pc + 2, true
}
