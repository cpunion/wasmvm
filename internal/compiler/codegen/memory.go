package codegen

import (
	"math"
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Private bases are stable during one entry; shared bases remain stable across
// growth. An entry length is a lower bound, never a current shared-size view.
// Every reentry refreshes the context and these registers.
// amd64 reserves r10/r11, arm64 x16/x17, outside the constrained scratch set.
func (e *functionEmitter) prepareMemory() {
	base, length := byte(10), byte(11)
	if e.a.arch == "arm64" {
		base, length = 16, 17
	}
	if e.sharedDefaultMemory {
		e.selectMemory(0)
		e.registerMove(e.operandRegister(0), base, true)
	} else {
		e.contextLoad(0, nativeabi.MemoryBaseOffset)
	}
	e.test(true)
	e.branch(e.badExit(), "eq")
	if e.sharedDefaultMemory {
		e.registerMove(e.operandRegister(0), length, true)
	} else {
		e.registerMove(base, e.operandRegister(0), true)
		e.contextLoad(0, nativeabi.MemorySizeOffset)
		e.registerMove(length, e.operandRegister(0), true)
	}
	if e.memoryMinimum != 0 {
		e.constant(1, e.memoryMinimum)
		e.compare(true)
		e.branch(e.badExit(), "lo")
	}
	e.contextLoad(0, nativeabi.ContinuationOffset)
}

func (e *functionEmitter) memoryInstruction(in slots.Instruction, proven bool) {
	e.memoryAt(in, proven, e.f.Sources[in.Source].Wasm.MemoryOffset(), memoryOperand{})
}

func (e *functionEmitter) memoryAt(in slots.Instruction, proven bool, offset uint64, operand memoryOperand) {
	if e.memoryViews && (!e.sharedDefaultMemory || in.Op == 0x3f) {
		index := e.f.Sources[in.Source].Wasm.Memory
		if in.Op == 0x3f {
			index = e.f.Sources[in.Source].Wasm.A
		}
		e.selectMemory(index)
	}
	if proven {
		e.boundsElided++
	}
	if in.Op == 0x3f {
		index := e.f.Sources[in.Source].Wasm.A
		oneByte := len(e.memoryPageSizes) != 0 && e.memoryPageSizes[index] == 1
		if oneByte && e.a.arch == "arm64" {
			e.registerMove(9, 17, true)
		} else if e.a.arch == "arm64" {
			e.a.word(0xd350fe29) // lsr x9, x17, #16
		} else {
			e.registerMove(0, 11, true)
			if !oneByte {
				e.a.bytes(0x48, 0xc1, 0xe8, 16)
			}
		}
		e.slotStore(in.Dst, 0, false)
		if !e.unmetered {
			e.constant(0, 0)
			e.slotStore(in.Dst, 0, true)
		}
		return
	}
	load, size := memoryAccess(in.Op)
	wide := e.f.Slots[in.A] == wasm.I64
	source := e.f.Sources[in.Source].Wasm
	guarded := e.guardedMemory && !proven && !wide && offset <= nativeabi.GuardedMemoryMaxOffset
	trap := 0
	if !proven && !guarded {
		trap = e.trapExit(wasm.TrapMemoryBounds, source.Offset)
	}
	// Keep the i32 path zero-extended. The i64 path checks carry from both
	// address+offset and the complete access end before comparing the length.
	vector := nativeVectorMemoryOpcode(in.Op)
	if e.unmetered && e.a.arch == "amd64" && (proven || guarded) && !wide && offset <= math.MaxInt32 {
		if operand.constant && uint64(operand.bits)+offset <= math.MaxInt32 {
			if guarded {
				e.beginGuardTrap(source.Offset)
			}
			e.memoryAMD64At(in, load, size, 4, uint32(uint64(operand.bits)+offset))
			if guarded {
				e.finishGuardTrap()
			}
			e.directMemoryOperands++
			return
		}
		if r, ok := e.registers[in.A]; ok && operand.canonical {
			if guarded {
				e.beginGuardTrap(source.Offset)
			}
			e.memoryAMD64At(in, load, size, r, uint32(offset))
			if guarded {
				e.finishGuardTrap()
			}
			e.directMemoryOperands++
			return
		}
		if guarded {
			e.slotLoad(in.A, 0, false, false)
			e.beginGuardTrap(source.Offset)
			e.memoryAMD64At(in, load, size, 0, uint32(offset))
			e.finishGuardTrap()
			return
		}
	}
	if e.a.arch == "arm64" && (proven || guarded) && !wide {
		if e.unmetered && operand.constant && (!vector || vectorDirectMemory(in.Op)) {
			total := uint64(operand.bits) + offset
			if total%uint64(size) == 0 && total/uint64(size) < 4096 {
				if guarded {
					e.beginGuardTrap(source.Offset)
				}
				if vector {
					e.vectorMemoryARM64(in, load, size, 16, 31, uint32(total)/size)
				} else {
					e.memoryARM64(in, load, size, 16, 31, uint32(total)/size)
				}
				if guarded {
					e.finishGuardTrap()
				}
				e.directMemoryOperands++
				return
			}
		}
		if r, ok := e.readIntegerHome(in.A); ok {
			if offset != 0 && offset%uint64(size) == 0 && offset/uint64(size) < 4096 && (!vector || vectorDirectMemory(in.Op)) &&
				(offset >= 4096 || e.hasSiblingMemoryBase(in.A)) {
				// Only materialize x9 = x16 + uxtw(wR) for small offsets when a
				// sibling access in the same straight-line run reuses the same
				// base register (so peepholeARM64 CSEs the add); single accesses
				// keep add x9, x16, #off off the dynamic address dependency chain.
				e.a.word(0x8b204209 | uint32(r)<<16)
				if guarded {
					e.beginGuardTrap(source.Offset)
				}
				if vector {
					e.vectorMemoryARM64(in, load, size, 9, 31, uint32(offset)/size)
				} else {
					e.memoryARM64(in, load, size, 9, 31, uint32(offset)/size)
				}
				if guarded {
					e.finishGuardTrap()
				}
				return
			}
			if offset < 4096 && (!vector || vectorDirectMemory(in.Op)) {
				// Offset the stable base first, keeping the dynamic address off
				// the addition dependency chain. UXTW still widens the i32 index.
				base := byte(16)
				if offset != 0 {
					e.a.word(0x91000209 | uint32(offset)<<10)
					base = 9
				}
				if guarded {
					e.beginGuardTrap(source.Offset)
				}
				if vector {
					e.vectorMemoryARM64(in, load, size, base, r, 0)
				} else {
					e.memoryARM64(in, load, size, base, r, 0)
				}
				if guarded {
					e.finishGuardTrap()
				}
				return
			}
			if offset < 1<<24 && (!vector || vectorDirectMemory(in.Op)) {
				e.a.word(0x91400209 | uint32(offset>>12)<<10)
				if lo := uint32(offset & 4095); lo != 0 {
					e.a.word(0x91000129 | lo<<10)
				}
				if guarded {
					e.beginGuardTrap(source.Offset)
				}
				if vector {
					e.vectorMemoryARM64(in, load, size, 9, r, 0)
				} else {
					e.memoryARM64(in, load, size, 9, r, 0)
				}
				if guarded {
					e.finishGuardTrap()
				}
				return
			}
			if vector || guarded {
				e.a.word(0x8b204209 | uint32(r)<<16)
				e.memoryOffsetARM64(offset)
				if guarded {
					e.beginGuardTrap(source.Offset)
				}
				if vector {
					e.vectorMemoryARM64(in, load, size, 9, 31, 0)
				} else {
					e.memoryARM64(in, load, size, 9, 31, 0)
				}
				if guarded {
					e.finishGuardTrap()
				}
				return
			}
		}
		if guarded {
			e.slotLoad(in.A, 0, false, false)
			if offset == 0 && (!vector || vectorDirectMemory(in.Op)) {
				e.beginGuardTrap(source.Offset)
				if vector {
					e.vectorMemoryARM64(in, load, size, 16, 9, 0)
				} else {
					e.memoryARM64(in, load, size, 16, 9, 0)
				}
				e.finishGuardTrap()
				return
			}
			if offset%uint64(size) == 0 && offset/uint64(size) < 4096 && (!vector || vectorDirectMemory(in.Op)) {
				e.a.word(0x8b090209) // add x9, x16, x9
				e.beginGuardTrap(source.Offset)
				if vector {
					e.vectorMemoryARM64(in, load, size, 9, 31, uint32(offset)/size)
				} else {
					e.memoryARM64(in, load, size, 9, 31, uint32(offset)/size)
				}
				e.finishGuardTrap()
				return
			}
			e.memoryOffsetARM64(offset)
			e.a.word(0x8b090209) // add x9, x16, x9
			e.beginGuardTrap(source.Offset)
			if vector {
				e.vectorMemoryARM64(in, load, size, 9, 31, 0)
			} else {
				e.memoryARM64(in, load, size, 9, 31, 0)
			}
			e.finishGuardTrap()
			return
		}
	}
	if e.a.arch == "arm64" && !proven && !wide && !(e.memoryViews && e.sharedDefaultMemory) && (!vector || vectorDirectMemory(in.Op)) {
		if r, ok := e.readIntegerHome(in.A); ok {
			if offset == 0 && size == 1 {
				e.a.word(0xeb20423f | uint32(r)<<16) // cmp x17, wR, uxtw
				e.a.branch(trap, true, 9)            // b.ls trap
				if vector {
					e.vectorMemoryARM64(in, load, size, 16, r, 0)
				} else {
					e.memoryARM64(in, load, size, 16, r, 0)
				}
				return
			}
			if end := offset + uint64(size); end < 4096 && !e.memoryViews && e.memoryMinimum >= end {
				// Compute the maximum valid index from the bound length off the
				// dynamic address critical path, then address with UXTW.
				e.a.word(0xd100022a | uint32(end)<<10) // sub x10, x17, #(offset+size)
				e.a.word(0xeb20415f | uint32(r)<<16)   // cmp x10, wR, uxtw
				e.a.branch(trap, true, 3)              // b.lo trap
				base := byte(16)
				if offset != 0 {
					e.a.word(0x91000209 | uint32(offset)<<10) // add x9, x16, #offset
					base = 9
				}
				if vector {
					e.vectorMemoryARM64(in, load, size, base, r, 0)
				} else {
					e.memoryARM64(in, load, size, base, r, 0)
				}
				return
			}
		}
	}
	e.slotLoad(in.A, 0, false, wide)
	if e.a.arch == "arm64" {
		if wide && offset != 0 {
			if offset < 4096 {
				e.a.word(0xb1000129 | uint32(offset)<<10) // ADDS x9, x9, #offset.
			} else {
				e.constant(1, offset)
				e.a.word(0xab0a0129) // ADDS x9, x9, x10.
			}
			e.a.branch(trap, true, 2) // Carry is a u65 address overflow.
		} else {
			e.memoryOffsetARM64(offset)
		}
		if !proven {
			ins := uint32(0x9100012a)
			if wide {
				ins = 0xb100012a // ADDS also checks the complete access end.
			}
			e.a.word(ins | size<<10)
			if wide {
				e.a.branch(trap, true, 2)
			}
			e.a.word(0xeb11015f) // cmp x10, x17
			if e.memoryViews && e.sharedDefaultMemory {
				slow, resume := e.a.label(), e.a.label()
				e.sharedSizeReloads = append(e.sharedSizeReloads, sharedSizeReload{slow, resume, trap})
				e.a.branch(slow, true, 8) // unsigned end > cached length
				e.a.mark(resume)
			} else {
				e.a.branch(trap, true, 8) // unsigned end > length
			}
		}
		e.a.word(0x8b090209) // add x9, x16, x9
		if vector {
			e.vectorMemoryARM64(in, load, size, 9, 31, 0)
		} else {
			e.memoryARM64(in, load, size, 9, 31, 0)
		}
	} else {
		if offset != 0 {
			if offset <= math.MaxInt32 {
				e.a.bytes(0x48, 0x05)
				e.a.word(uint32(offset))
			} else {
				e.constant(1, offset)
				e.a.bytes(0x48, 0x01, 0xc8)
			}
			if wide {
				e.a.branch(trap, true, 2)
			}
		}
		if !proven {
			if wide {
				e.registerMove(1, 0, true)
				e.a.bytes(0x48, 0x83, 0xc1, byte(size))
				e.a.branch(trap, true, 2)
			} else {
				e.a.bytes(0x48, 0x8d, 0x48, byte(size)) // lea rcx,[rax+size]
			}
			e.a.bytes(0x4c, 0x39, 0xd9) // cmp rcx,r11
			if e.memoryViews && e.sharedDefaultMemory {
				slow, resume := e.a.label(), e.a.label()
				e.sharedSizeReloads = append(e.sharedSizeReloads, sharedSizeReload{slow, resume, trap})
				e.a.branch(slow, true, 7)
				e.a.mark(resume)
			} else {
				e.a.branch(trap, true, 7)
			}
		}
		if vector {
			e.vectorMemoryAMD64(in, load, size)
		} else {
			e.memoryAMD64(in, load, size)
		}
	}
}

func (e *functionEmitter) memoryOffsetARM64(offset uint64) {
	if offset == 0 {
		return
	}
	if offset < 4096 {
		e.a.word(0x91000129 | uint32(offset)<<10)
	} else if offset < 1<<24 {
		e.a.word(0x91400129 | uint32(offset>>12)<<10)
		if lo := uint32(offset & 4095); lo != 0 {
			e.a.word(0x91000129 | lo<<10)
		}
	} else {
		e.constant(1, offset)
		e.a.word(0x8b0a0129)
	}
}

func (e *functionEmitter) memoryAddressARM64(ins uint32, r, base, index byte, scaledOffset uint32) {
	e.memoryAddressARM64Scaled(ins, r, base, index, scaledOffset, false)
}

func (e *functionEmitter) memoryAddressARM64Scaled(ins uint32, r, base, index byte, scaledOffset uint32, scaled bool) {
	e.markGuardTrap()
	if index != 31 {
		// Register offset with UXTW preserves Wasm i32 address wrapping.
		// When scaled is true, S=1 shifts the zero-extended index by log2(size).
		ext := uint32(0x4800)
		if scaled {
			ext = 0x5800
		}
		e.a.word(ins&^(1<<24) | 1<<21 | uint32(index)<<16 | ext | uint32(base)<<5 | uint32(r))
	} else {
		e.a.word(ins | scaledOffset<<10 | uint32(base)<<5 | uint32(r))
	}
}

func (e *functionEmitter) memoryARM64Indexed(in slots.Instruction, load bool, size uint32, index byte, offset uint32, scale byte) {
	base := byte(16)
	if offset != 0 {
		if offset < 4096 {
			e.a.word(0x91000209 | offset<<10) // add x9, x16, #offset
		} else {
			e.a.word(0x91400209 | (offset>>12)<<10) // add x9, x16, #(offset>>12), lsl #12
			if lo := offset & 4095; lo != 0 {
				e.a.word(0x91000129 | lo<<10) // add x9, x9, #lo
			}
		}
		base = 9
	}
	scaled := scale != 0
	if nativeVectorMemoryOpcode(in.Op) {
		e.vectorMemoryARM64Scaled(in, load, size, base, index, 0, scaled)
		return
	}
	e.memoryARM64Scaled(in, load, size, base, index, 0, scaled)
}

func (e *functionEmitter) memoryARM64(in slots.Instruction, load bool, size uint32, base, index byte, scaledOffset uint32) {
	e.memoryARM64Scaled(in, load, size, base, index, scaledOffset, false)
}

func (e *functionEmitter) memoryARM64Scaled(in slots.Instruction, load bool, size uint32, base, index byte, scaledOffset uint32, scaled bool) {
	slot := in.B
	if load {
		slot = in.Dst
	}
	if r, ok := e.floatRegisters[slot]; ok {
		ins := uint32(0xbd000000)
		if size == 8 {
			ins = 0xfd000000
		}
		if load {
			ins |= 1 << 22
		}
		e.memoryAddressARM64Scaled(ins, r, base, index, scaledOffset, scaled)
		return
	}
	var r byte
	var cached bool
	if load {
		r, cached = e.registers[slot]
		if !cached && e.a.arch == "arm64" {
			if reg, ok := e.tryAllocDeadTemp(e.currentPC, slot); ok {
				r, cached = reg, true
			}
		}
	} else {
		r, cached = e.readIntegerHome(slot)
	}
	if !cached {
		r = 10
		if !load {
			e.slotLoad(slot, 1, false, true)
		}
	}
	if load {
		ins := uint32(0x39400000) | uint32(bits.TrailingZeros32(size))<<30
		switch in.Op {
		case 0x2c:
			ins = 0x39c00000
		case 0x2e:
			ins = 0x79c00000
		case 0x30:
			ins = 0x39800000
		case 0x32:
			ins = 0x79800000
		case 0x34:
			ins = 0xb9800000
		}
		e.memoryAddressARM64Scaled(ins, r, base, index, scaledOffset, scaled)
		if !cached {
			e.slotStore(slot, 1, false)
		}
		if !e.unmetered {
			e.constant(0, 0)
			e.slotStore(slot, 0, true)
		}
	} else {
		ins := uint32(0x39000000) | uint32(bits.TrailingZeros32(size))<<30
		e.memoryAddressARM64Scaled(ins, r, base, index, scaledOffset, scaled)
	}
}

func (e *functionEmitter) memoryAMD64(in slots.Instruction, load bool, size uint32) {
	e.memoryAMD64At(in, load, size, 0, 0)
}

func (e *functionEmitter) memoryAMD64At(in slots.Instruction, load bool, size uint32, index byte, offset uint32) {
	e.memoryAMD64Indexed(in, load, size, index, offset, 0)
}

func (e *functionEmitter) memoryAMD64Indexed(in slots.Instruction, load bool, size uint32, index byte, offset uint32, scale byte) {
	if nativeVectorMemoryOpcode(in.Op) {
		e.vectorMemoryAMD64Indexed(in, load, size, index, offset, scale)
		return
	}
	slot := in.B
	if load {
		slot = in.Dst
	}
	if r, ok := e.floatRegisters[slot]; ok {
		prefix := byte(0xf3)
		if size == 8 {
			prefix = 0xf2
		}
		e.markGuardTrap()
		e.a.bytes(prefix)
		e.a.bytes(0x41 | (r>>3)<<2 | (index>>3)<<1)
		opcode := byte(0x11)
		if load {
			opcode = 0x10
		}
		e.a.bytes(0x0f, opcode)
		e.a.xscaledMemoryAddress(r, index, offset, scale)
		return
	}
	r, cached := e.registers[slot]
	if !cached {
		r = 1
		if !load {
			e.slotLoad(slot, 1, false, true)
		}
	}
	if load {
		signed := in.Op == 0x2c || in.Op == 0x2e || in.Op == 0x30 || in.Op == 0x32 || in.Op == 0x34
		wide := size == 8 || signed && in.Op >= 0x30
		e.markGuardTrap()
		rex := byte(0x41) | (r>>3)<<2 | (index>>3)<<1
		if wide {
			rex |= 8
		}
		if rex != 0x40 {
			e.a.bytes(rex)
		}
		if size < 4 {
			opcode := byte(0xb6)
			if size == 2 {
				opcode++
			}
			if signed {
				opcode += 8
			}
			e.a.bytes(0x0f, opcode)
		} else if signed {
			e.a.bytes(0x63)
		} else {
			e.a.bytes(0x8b)
		}
		e.a.xscaledMemoryAddress(r, index, offset, scale)
		if !cached {
			e.slotStore(slot, 1, false)
		}
		if !e.unmetered {
			e.constant(0, 0)
			e.slotStore(slot, 0, true)
		}
	} else {
		e.markGuardTrap()
		if size == 2 {
			e.a.bytes(0x66)
		}
		rex := byte(0x41) | (r>>3)<<2 | (index>>3)<<1
		if size == 8 {
			rex |= 8
		}
		if rex != 0x40 || size == 1 && r >= 4 {
			e.a.bytes(rex)
		}
		opcode := byte(0x89)
		if size == 1 {
			opcode = 0x88
		}
		e.a.bytes(opcode)
		e.a.xscaledMemoryAddress(r, index, offset, scale)
	}
}

// One width inventory drives both bounds proofs and target emission.
func memoryAccess(op uint32) (load bool, size uint32) {
	if nativeVectorMemoryOpcode(op) {
		sub := op & 0xffff
		if sub <= 11 {
			return sub != 11, [...]uint32{16, 8, 8, 8, 8, 8, 8, 1, 2, 4, 8, 16}[sub]
		}
		if sub <= 91 {
			return sub < 88, 1 << ((sub - 84) % 4)
		}
		return true, 4 << (sub - 92)
	}
	if op <= 0x35 {
		return true, [14]uint32{4, 8, 4, 8, 1, 1, 2, 2, 1, 1, 2, 2, 4, 4}[op-0x28]
	}
	return false, [9]uint32{4, 8, 4, 8, 1, 2, 1, 2, 4}[op-0x36]
}

func isMemoryAccess(op uint32) bool {
	return op >= 0x28 && op <= 0x3e || nativeVectorMemoryOpcode(op)
}

// Select an entry-stable native view using the same reserved registers as the
// default memory. No Go address is embedded; each helper/host reentry refreshes
// the descriptor, including aliases whose backing storage grew.
func (e *functionEmitter) selectMemory(index uint32) {
	offset, ok := nativeabi.MemoryPairOffset(e.memoryFunctions, e.memoryTables, e.memoryGlobals, e.memoryBindings, index)
	if !ok {
		panic(&wasm.Error{Kind: wasm.ErrLimit, Detail: "native memory descriptor offset"})
	}
	base, length := byte(10), byte(11)
	if e.a.arch == "arm64" {
		base, length = 16, 17
	}
	_, cachedLength := e.runtimeRegisters[offset]
	_, cachedBase := e.runtimeRegisters[offset+8]
	if !cachedLength || !cachedBase {
		e.contextLoad(2, nativeabi.RuntimeDataOffset)
	}
	e.runtimeLoad(0, offset)
	if e.nativeThreads && uint64(index) < uint64(len(e.sharedMemories)) && e.sharedMemories[index] {
		if e.a.arch == "arm64" {
			e.a.word(0xc8dffd31) // ldar x17, [x9]: observe the current shared size.
		} else {
			e.a.bytes(0x4c, 0x8b, 0x18) // mov r11, [rax]
		}
	} else {
		e.registerMove(length, e.operandRegister(0), true)
	}
	e.runtimeLoad(0, offset+8)
	e.registerMove(base, e.operandRegister(0), true)
}

// hasSiblingMemoryBase reports whether another nearby memory access in the
// same straight-line bucket shares baseSlot as its i32 address with an aligned
// non-zero offset (without overwriting baseSlot or clobbering x9 in between),
// making x9 = x16 + uxtw(wBase) CSE profitable over add x9, x16, #off.
func (e *functionEmitter) hasSiblingMemoryBase(baseSlot slots.Slot) bool {
	pc := e.currentPC
	if pc < 0 || e.inColdEntry || baseSlot == slots.NoSlot {
		return false
	}
	if _, resident := e.registers[e.frameRead(baseSlot)]; !resident {
		return false
	}
	// Check both backward (already materialized x9) and forward (will reuse x9).
	checkMatch := func(k int) bool {
		other := e.f.Code[k]
		if !isMemoryAccess(other.Op) || other.A != baseSlot {
			return false
		}
		_, sz := memoryAccess(other.Op)
		off := e.f.Sources[other.Source].Wasm.MemoryOffset()
		return off != 0 && off%uint64(sz) == 0 && off/uint64(sz) < 4096
	}
	clobbersX9OrBase := func(k int) bool {
		if k%256 == 0 || e.branchTargets != nil && k < len(e.branchTargets) && e.branchTargets[k] {
			return true
		}
		in := e.f.Code[k]
		if in.Op >= slots.ControlBase || in.Op >= 0x10 && in.Op <= 0x15 {
			return true
		}
		if in.Dst == baseSlot || (in.Op == 0x21 || in.Op == 0x22) && slots.Slot(e.f.Sources[in.Source].Wasm.A) == baseSlot {
			return true
		}
		// Another memory access with a different base or offset >= 4096 clobbers x9.
		if isMemoryAccess(in.Op) && in.A != baseSlot {
			return true
		}
		return false
	}
	bucketStart := (pc / 256) * 256
	for k := pc - 1; k >= max(bucketStart, pc-6); k-- {
		if clobbersX9OrBase(k) {
			break
		}
		if checkMatch(k) {
			return true
		}
	}
	bucketEnd := min(len(e.f.Code), bucketStart+256)
	for k := pc + 1; k < min(bucketEnd, pc+7); k++ {
		if clobbersX9OrBase(k) {
			break
		}
		if checkMatch(k) {
			return true
		}
	}
	return false
}

// combineGuardedConstantMemory folds i32.const C; guarded load/store into a
// single direct base-plus-immediate access ([x16, #total] / [r10 + total])
// when the constant temporary is dead after the memory operation.
func (e *functionEmitter) combineGuardedConstantMemory(pc int) (int, bool) {
	if !e.unmetered || !e.guardedMemory || (e.a.arch != "arm64" && e.a.arch != "amd64") ||
		pc+1 >= e.codeLimit() || pc/256 != (pc+1)/256 {
		return 0, false
	}
	constant, mem := e.f.Code[pc], e.f.Code[pc+1]
	if constant.Op != 0x41 || constant.Dst == slots.NoSlot || !e.isGuardedMemoryAccess(mem) ||
		mem.A != constant.Dst || e.elidedPCs[pc] || e.elidedPCs[pc+1] {
		return 0, false
	}
	load, size := memoryAccess(mem.Op)
	if !load && mem.B == constant.Dst {
		return 0, false
	}
	vector := nativeVectorMemoryOpcode(mem.Op)
	if vector && !vectorDirectMemory(mem.Op) {
		return 0, false
	}
	total := uint64(uint32(e.f.Sources[constant.Source].Wasm.Bits)) + e.f.Sources[mem.Source].Wasm.MemoryOffset()
	if e.a.arch == "arm64" {
		if total > nativeabi.GuardedMemoryMaxOffset || total%uint64(size) != 0 || total/uint64(size) >= 4096 {
			return 0, false
		}
	} else {
		if total > 0x7fffffff {
			return 0, false
		}
	}
	deadConst := load && constant.Dst == mem.Dst || e.isDeadTemp(pc, constant.Dst, 1) || e.overwrittenBeforeExit(pc+2, constant.Dst)
	if !deadConst {
		e.literal(constant)
	}
	savedPC := e.currentPC
	e.currentPC = pc + 1
	e.flushDeadTempsAfter(pc + 1)
	e.beginGuardTrap(e.f.Sources[mem.Source].Wasm.Offset)
	if e.a.arch == "arm64" {
		if vector {
			e.vectorMemoryARM64(mem, load, size, 16, 31, uint32(total)/size)
		} else {
			e.memoryARM64(mem, load, size, 16, 31, uint32(total)/size)
		}
	} else {
		e.memoryAMD64At(mem, load, size, 4, uint32(total))
	}
	e.finishGuardTrap()
	e.currentPC = savedPC
	e.directMemoryOperands++
	return pc + 1, true
}
