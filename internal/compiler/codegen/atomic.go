package codegen

import (
	"math"
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type provenAtomic struct {
	constant bool
	address  uint64
}

func isAtomicMemoryAccess(op uint32) bool {
	return op >= 0xfe0010 && op <= 0xfe004e
}

func (e *functionEmitter) canNativeAtomicMemory(in slots.Instruction) (width, group uint32, ok bool) {
	if !e.nativeThreads || !isAtomicMemoryAccess(in.Op) || in.A == slots.NoSlot {
		return 0, 0, false
	}
	sub := in.Op & 0xffff
	width = [...]uint32{4, 8, 1, 2, 1, 2, 4}[(sub-0x10)%7]
	group = (sub - 0x10) / 7
	source := e.f.Sources[in.Source].Wasm
	if source.Op != in.Op || group != 0 && in.B == slots.NoSlot || group == 8 && in.C == slots.NoSlot {
		return 0, 0, false
	}
	return width, group, true
}

// Wait/notify retain checked queue helpers. Other atomic effects use the same
// target memory contract as the host adapter, including mixed-size overlaps.
func (e *functionEmitter) atomicInstruction(in slots.Instruction, pc uint32) bool {
	return e.atomicInstructionAt(in, pc, false, provenAtomic{})
}

func (e *functionEmitter) atomicInstructionAt(in slots.Instruction, pc uint32, proven bool, info provenAtomic) bool {
	if !e.nativeThreads || in.Op>>16 != 0xfe {
		return false
	}
	sub := in.Op & 0xffff
	if sub == 3 {
		if e.a.arch == "arm64" {
			e.a.word(0xd5033bbf) // dmb ish
		} else {
			e.a.bytes(0x0f, 0xae, 0xf0) // mfence
		}
		return true
	}
	if sub > 3 && sub < 0x10 || sub > 0x4e || in.A == slots.NoSlot {
		return false
	}
	width, group := uint32(4), uint32(0)
	if sub >= 0x10 {
		width = [...]uint32{4, 8, 1, 2, 1, 2, 4}[(sub-0x10)%7]
		group = (sub - 0x10) / 7
	} else if sub == 2 {
		width = 8
	}
	source := e.f.Sources[in.Source].Wasm
	if source.Op != in.Op || (sub <= 2 || group != 0) && in.B == slots.NoSlot || (sub == 1 || sub == 2 || group == 8) && in.C == slots.NoSlot {
		return false
	}
	if e.memoryViews && !e.sharedDefaultMemory {
		e.selectMemory(source.Memory)
	}
	addrReg := byte(13)
	if proven && sub >= 0x10 {
		e.boundsElided++
		addrReg = e.atomicProvenAddress(in, source.MemoryOffset(), info)
	} else {
		bound := e.trapExit(wasm.TrapMemoryBounds, source.Offset)
		unaligned := e.trapExit(wasm.TrapAtomicUnaligned, source.Offset)
		e.atomicAddress(in, width, source.MemoryOffset(), bound, unaligned)
	}
	if sub <= 2 {
		e.atomicWaitNotify(in, sub, width, pc)
		return true
	}
	stored := false
	if e.a.arch == "arm64" {
		stored = e.atomicARM64(in, width, group, pc, addrReg)
	} else {
		e.atomicAMD64(in, width, group, pc)
	}
	if group != 1 && !stored {
		e.slotStore(in.Dst, 0, false)
		if !e.unmetered {
			e.constant(0, 0)
			e.slotStore(in.Dst, 0, true)
		}
	}
	return true
}

func (e *functionEmitter) atomicProvenAddress(in slots.Instruction, offset uint64, info provenAtomic) byte {
	if e.a.arch == "arm64" {
		if info.constant {
			if info.address == 0 {
				return 16
			}
			if info.address < 4096 {
				e.a.word(0x9100020d | uint32(info.address)<<10) // add x13, x16, #address
				return 13
			}
			e.constant(0, info.address)
			e.a.word(0x8b09020d) // add x13, x16, x9
			return 13
		}
		e.slotLoad(in.A, 0, false, false)
		e.memoryOffsetARM64(offset)
		e.a.word(0x8b09020d) // add x13, x16, x9
		return 13
	}
	if info.constant {
		if info.address == 0 {
			e.a.bytes(0x4c, 0x89, 0xd2) // mov rdx, r10
			return 0
		}
		if info.address <= math.MaxInt32 {
			e.a.bytes(0x49, 0x8d, 0x92) // lea rdx, [r10+disp32]
			e.a.word(uint32(info.address))
			return 0
		}
		e.constant(0, info.address)
		e.a.bytes(0x49, 0x8d, 0x14, 0x02) // lea rdx, [r10+rax]
		return 0
	}
	e.slotLoad(in.A, 0, false, false)
	if offset != 0 {
		if offset <= math.MaxInt32 {
			e.a.bytes(0x48, 0x05)
			e.a.word(uint32(offset))
		} else {
			e.constant(1, offset)
			e.a.bytes(0x48, 0x01, 0xc8)
		}
	}
	e.a.bytes(0x49, 0x8d, 0x14, 0x02) // lea rdx, [r10+rax]
	return 0
}

func (e *functionEmitter) atomicAddress(in slots.Instruction, width uint32, offset uint64, bound, unaligned int) {
	wide := e.f.Slots[in.A] == wasm.I64
	checkCarry := wide || offset > math.MaxUint32
	e.slotLoad(in.A, 0, false, wide)
	if e.a.arch == "arm64" {
		if offset != 0 {
			if checkCarry {
				if offset < 4096 {
					e.a.word(0xb1000129 | uint32(offset)<<10) // adds x9, x9, #offset
				} else {
					e.constant(1, offset)
					e.a.word(0xab0a0129)
				}
				e.a.branch(bound, true, 2)
			} else {
				e.memoryOffsetARM64(offset)
			}
		}
		if checkCarry {
			e.a.word(0xb100012a | width<<10) // adds x10, x9, #width
			e.a.branch(bound, true, 2)
		} else {
			e.a.word(0x9100012a | width<<10) // add x10, x9, #width
		}
		e.a.word(0xeb11015f) // cmp x10, x17
		if e.memoryViews && e.sharedDefaultMemory {
			slow, resume := e.a.label(), e.a.label()
			e.sharedSizeReloads = append(e.sharedSizeReloads, sharedSizeReload{slow, resume, bound})
			e.a.branch(slow, true, 8)
			e.a.mark(resume)
		} else {
			e.a.branch(bound, true, 8)
		}
		if width != 1 {
			e.a.word(0xf240013f | uint32(bits.TrailingZeros32(width)-1)<<10) // tst x9, #(width-1)
			e.branch(unaligned, "ne")
		}
		e.a.word(0x8b09020d) // add x13, x16, x9
		return
	}
	if offset != 0 {
		if offset <= math.MaxInt32 {
			e.a.bytes(0x48, 0x05)
			e.a.word(uint32(offset))
		} else {
			e.constant(1, offset)
			e.a.bytes(0x48, 0x01, 0xc8)
		}
		if checkCarry {
			e.a.branch(bound, true, 2)
		}
	}
	if checkCarry {
		e.registerMove(1, 0, true)
		e.a.bytes(0x48, 0x83, 0xc1, byte(width))
		e.a.branch(bound, true, 2)
	} else {
		e.a.bytes(0x48, 0x8d, 0x48, byte(width)) // lea rcx, [rax+width]
	}
	e.a.bytes(0x4c, 0x39, 0xd9) // cmp rcx, r11
	if e.memoryViews && e.sharedDefaultMemory {
		slow, resume := e.a.label(), e.a.label()
		e.sharedSizeReloads = append(e.sharedSizeReloads, sharedSizeReload{slow, resume, bound})
		e.a.branch(slow, true, 7)
		e.a.mark(resume)
	} else {
		e.a.branch(bound, true, 7)
	}
	if width != 1 {
		e.a.bytes(0xa8, byte(width-1)) // test al, width-1
		e.branch(unaligned, "ne")
	}
	e.a.bytes(0x49, 0x8d, 0x14, 0x02) // lea rdx, [r10+rax]
}

func (e *functionEmitter) emitSharedSizeReloads() {
	if len(e.sharedSizeReloads) == 0 {
		return
	}
	offset, ok := nativeabi.MemoryPairOffset(e.memoryFunctions, e.memoryTables, e.memoryGlobals, e.memoryBindings, 0)
	if !ok {
		panic(&wasm.Error{Kind: wasm.ErrLimit, Detail: "native memory descriptor offset"})
	}
	for _, stub := range e.sharedSizeReloads {
		e.a.mark(stub.label)
		if e.a.arch == "arm64" {
			if r, cached := e.runtimeRegisters[offset]; cached {
				e.a.word(0xc8dffc11 | uint32(r)<<5) // ldar x17, [r]
			} else {
				e.contextLoad(2, nativeabi.RuntimeDataOffset) // ldr x11, [x0, #RuntimeDataOffset]
				e.pointerLoad(2, 2, offset)                   // ldr x11, [x11, #offset]
				e.a.word(0xc8dffd71)                          // ldar x17, [x11]
			}
			e.a.word(0xeb11015f)            // cmp x10, x17
			e.a.branch(stub.bound, true, 8) // b.hi bound
			e.a.branch(stub.resume, false, 0)
		} else {
			if _, cached := e.runtimeRegisters[offset]; !cached {
				e.contextLoad(2, nativeabi.RuntimeDataOffset)
			}
			e.runtimeLoad(2, offset)
			e.a.bytes(0x4c, 0x8b, 0x1a) // mov r11, [rdx]
			e.a.bytes(0x4c, 0x39, 0xd9) // cmp rcx, r11
			e.a.branch(stub.bound, true, 7)
			e.a.branch(stub.resume, false, 0)
		}
	}
}

func (e *functionEmitter) atomicARM64(in slots.Instruction, width, group uint32, pc uint32, addrReg byte) bool {
	size := uint32(bits.TrailingZeros32(width)) << 30
	base := uint32(addrReg) << 5
	if group == 0 {
		if e.unmetered && in.Dst != slots.NoSlot {
			if dst, cached := e.registers[in.Dst]; cached {
				e.a.word(0x08dffc00 | size | base | uint32(dst)) // ldar[b/h] x/w<dst>, [addrReg]
				return true
			}
		}
		e.a.word(0x08dffc09 | size | base) // ldar[b/h] x/w9, [addrReg]
		return false
	}
	if group == 1 {
		if e.unmetered {
			if src, cached := e.registers[e.frameRead(in.B)]; cached {
				e.a.word(0x089ffc00 | size | base | uint32(src)) // stlr[b/h] x/w<src>, [addrReg]
				return true
			}
		}
		e.slotLoad(in.B, 1, false, width == 8)
		e.a.word(0x089ffc0a | size | base) // stlr[b/h] x/w10, [addrReg]
		return true
	}
	if e.arm64Features&ARM64LSE != 0 {
		return e.atomicLSE(in, width, group, addrReg)
	}
	e.slotLoad(in.B, 1, false, width == 8)
	if group == 8 {
		if width < 4 {
			e.a.word(0x5300014a | (width*8-1)<<10) // uxtb/uxth w10, w10
		}
		e.slotLoad(in.C, 2, false, width == 8)
	}
	loop := e.a.label()
	done := e.a.label()
	e.a.mark(loop)
	// Poll before the exclusive load; cancellation cannot retain a reservation.
	e.interrupt(pc)
	e.a.word(0x085ffc09 | size | base) // ldaxr[b/h] x/w9, [addrReg]
	if group == 8 {
		matched := e.a.label()
		e.compare(width == 8)
		e.branch(matched, "eq")
		e.a.word(0xd5033f5f) // clrex
		e.a.branch(done, false, 0)
		e.a.mark(matched)
		e.a.word(0x080ffc0b | size | base) // stlxr[b/h] w15, x/w11, [addrReg]
	} else {
		var op uint32
		switch group {
		case 2:
			op = 0x0b0a012e
		case 3:
			op = 0x4b0a012e
		case 4:
			op = 0x0a0a012e
		case 5:
			op = 0x2a0a012e
		case 6:
			op = 0x4a0a012e
		case 7:
			e.registerMove(14, 10, width == 8)
		}
		if group != 7 {
			e.a.arm(width == 8, op)
		}
		e.a.word(0x080ffc0e | size | base) // stlxr[b/h] w15, x/w14, [addrReg]
	}
	e.a.compareBranch(loop, 15, false, true)
	e.a.mark(done)
	return false
}

func (e *functionEmitter) atomicPrefix(width uint32, locked, high bool) {
	if locked {
		e.a.bytes(0xf0)
	}
	if width == 2 {
		e.a.bytes(0x66)
	}
	rex := byte(0x40)
	if width == 8 {
		rex |= 8
	}
	if high {
		rex |= 4
	}
	if rex != 0x40 {
		e.a.bytes(rex)
	}
}

func (e *functionEmitter) atomicLoadAMD64(width uint32) {
	switch width {
	case 1:
		e.a.bytes(0x0f, 0xb6, 0x02)
	case 2:
		e.a.bytes(0x0f, 0xb7, 0x02)
	case 4:
		e.a.bytes(0x8b, 0x02)
	case 8:
		e.a.bytes(0x48, 0x8b, 0x02)
	}
}

func (e *functionEmitter) atomicAMD64(in slots.Instruction, width, group uint32, pc uint32) {
	if group == 0 {
		e.atomicLoadAMD64(width)
		return
	}
	byteOp := width == 1
	if group == 1 || group == 7 {
		e.slotLoad(in.B, 0, false, width == 8)
		e.atomicPrefix(width, false, false)
		op := byte(0x87)
		if byteOp {
			op = 0x86
		}
		e.a.bytes(op, 0x02) // xchg [rdx], rax/eax/ax/al
	} else if group == 2 || group == 3 {
		e.slotLoad(in.B, 0, false, width == 8)
		if group == 3 {
			e.a.xop(width == 8, 0xf7, 0xd8) // neg eax/rax
		}
		e.atomicPrefix(width, true, false)
		op := byte(0xc1)
		if byteOp {
			op = 0xc0
		}
		e.a.bytes(0x0f, op, 0x02) // lock xadd [rdx], rax/eax/ax/al
	} else if group == 8 {
		e.slotLoad(in.B, 0, false, width == 8)
		e.slotLoad(in.C, 1, false, width == 8)
		e.atomicPrefix(width, true, false)
		op := byte(0xb1)
		if byteOp {
			op = 0xb0
		}
		e.a.bytes(0x0f, op, 0x0a) // lock cmpxchg [rdx], rcx/ecx/cx/cl
	} else {
		e.slotLoad(in.B, 1, false, width == 8)
		e.atomicLoadAMD64(width)
		loop := e.a.label()
		e.a.mark(loop)
		e.interrupt(pc)
		e.registerMove(8, 0, width == 8)
		rex := byte(0x41)
		if width == 8 {
			rex |= 8
		}
		op := [...]byte{0x21, 0x09, 0x31}[group-4]
		e.a.bytes(rex, op, 0xc8) // and/or/xor r8, rcx
		e.atomicPrefix(width, true, true)
		cas := byte(0xb1)
		if byteOp {
			cas = 0xb0
		}
		e.a.bytes(0x0f, cas, 0x02) // lock cmpxchg [rdx], r8[d/w/b]
		e.branch(loop, "ne")
	}
	if width == 1 {
		e.a.bytes(0x0f, 0xb6, 0xc0)
	} else if width == 2 {
		e.a.bytes(0x0f, 0xb7, 0xc0)
	} else if width == 4 {
		e.a.bytes(0x89, 0xc0)
	}
}

func (e *functionEmitter) atomicShared(in slots.Instruction) bool {
	index := e.f.Sources[in.Source].Wasm.Memory
	return uint64(index) < uint64(len(e.sharedMemories)) && e.sharedMemories[index]
}

func (e *functionEmitter) atomicWaitNotify(in slots.Instruction, sub, width, pc uint32) {
	source := e.f.Sources[in.Source].Wasm
	if sub != 0 && !e.atomicShared(in) {
		e.trap(wasm.TrapWaitUnshared, source.Offset)
		return
	}
	done, fallback := e.a.label(), e.a.label()
	if sub == 0 {
		e.constant(0, 0)
		if e.atomicShared(in) {
			e.slotLoad(in.B, 0, false, false)
			e.test(false)
			e.branch(done, "eq")
			offset, ok := nativeabi.MemoryPairOffset(e.memoryFunctions, e.memoryTables, e.memoryGlobals, e.memoryBindings, source.Memory)
			if !ok {
				panic(wasm.ErrLimit)
			}
			e.contextLoad(2, nativeabi.RuntimeDataOffset)
			e.runtimeLoad(0, offset)
			if e.a.arch == "arm64" {
				e.a.word(0x91000129 | nativeabi.SharedMemoryWaitersOffset<<10) // add x9, x9, #waiters
				e.a.word(0xc8dffd29)                                           // ldar x9, [x9]
			} else {
				e.a.bytes(0x48, 0x8b, 0x40, nativeabi.SharedMemoryWaitersOffset)
			}
			e.test(true)
			e.branch(fallback, "ne")
		}
	} else {
		if e.a.arch == "arm64" {
			e.a.word(0x08dffda9 | uint32(bits.TrailingZeros32(width))<<30)
		} else {
			e.atomicLoadAMD64(width)
		}
		e.slotLoad(in.B, 1, false, width == 8)
		e.compare(width == 8)
		mismatch := e.a.label()
		e.branch(mismatch, "ne")
		e.slotLoad(in.C, 0, false, true)
		e.test(true)
		e.branch(fallback, "ne")
		e.constant(0, 2)
		e.a.branch(done, false, 0)
		e.a.mark(mismatch)
		e.constant(0, 1)
	}
	e.a.mark(done)
	e.slotStore(in.Dst, 0, false)
	if !e.unmetered {
		e.constant(0, 0)
		e.slotStore(in.Dst, 0, true)
	}
	after := e.a.label()
	e.a.branch(after, false, 0)
	e.a.mark(fallback)
	e.contextConst(nativeabi.SourceOffset, source.Offset)
	e.leave(nativeabi.RuntimeHelper, uint64(pc), uint64(pc+1))
	e.a.mark(after)
}

func (e *functionEmitter) atomicLSE(in slots.Instruction, width, group uint32, addrReg byte) bool {
	size := uint32(bits.TrailingZeros32(width)) << 30
	base := uint32(addrReg) << 5
	if group == 8 {
		e.slotLoad(in.B, 1, false, width == 8)
		if width < 4 {
			e.a.word(0x5300014a | (width*8-1)<<10) // uxtb/uxth w10, w10
		}
		rc := byte(11)
		if e.unmetered {
			if r, cached := e.registers[e.frameRead(in.C)]; cached {
				rc = r
			}
		}
		if rc == 11 {
			e.slotLoad(in.C, 2, false, width == 8)
		}
		e.a.word(0x08eafc00 | size | base | uint32(rc)) // casal[b/h] x/w10, x/w<rc>, [addrReg]
		if e.unmetered && in.Dst != slots.NoSlot {
			if dst, cached := e.registers[in.Dst]; cached {
				e.registerMove(dst, 10, width == 8)
				return true
			}
		}
		e.registerMove(9, 10, width == 8)
		return false
	}
	rs := byte(10)
	if e.unmetered {
		if r, cached := e.registers[e.frameRead(in.B)]; cached {
			if group == 3 {
				e.a.arm(width == 8, 0x4b0003ea|uint32(r)<<16) // neg x/w10, x/w<r>
			} else if group == 4 {
				e.a.arm(width == 8, 0x2a2003ea|uint32(r)<<16) // mvn x/w10, x/w<r>
			} else {
				rs = r
			}
		} else {
			e.slotLoad(in.B, 1, false, width == 8)
			if group == 3 {
				e.a.arm(width == 8, 0x4b0a03ea) // neg x/w10, x/w10
			} else if group == 4 {
				e.a.arm(width == 8, 0x2a2a03ea) // mvn x/w10, x/w10
			}
		}
	} else {
		e.slotLoad(in.B, 1, false, width == 8)
		if group == 3 {
			e.a.arm(width == 8, 0x4b0a03ea) // neg x/w10, x/w10
		} else if group == 4 {
			e.a.arm(width == 8, 0x2a2a03ea) // mvn x/w10, x/w10
		}
	}
	// Rt must never be WZR/XZR (31): ARM64 encodes Rt=31 as ST*L without
	// Load-Acquire ordering, which would break WebAssembly sequential consistency.
	rt, stored := byte(9), false
	if e.unmetered && in.Dst != slots.NoSlot {
		if dst, cached := e.registers[in.Dst]; cached && dst != 31 {
			rt, stored = dst, true
		}
	}
	var op uint32
	switch group {
	case 2, 3:
		op = 0x38e00000 // ldaddal
	case 4:
		op = 0x38e01000 // ldclral
	case 5:
		op = 0x38e03000 // ldsetal
	case 6:
		op = 0x38e02000 // ldeoral
	case 7:
		op = 0x38e08000 // swpal
	}
	e.a.word(op | size | uint32(rs)<<16 | base | uint32(rt))
	return stored
}
