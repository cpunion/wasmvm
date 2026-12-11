package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
)

// Reuse the bounded register-frequency hints for profitability only. Unknown
// flow keeps the previous small batch; generated quota/payload guards apply to
// every reservation size. Large straight-line sequences also amortize entry.
func (e *functionEmitter) prepareAllocationBatch(frequencies []uint64) {
	if !e.hasAllocations {
		return
	}
	e.allocationBatch = nativeabi.HeapAllocationSmallBatch
	var constructors uint32
	for pc, in := range e.f.Code {
		if _, ok := e.heapAllocationType(in); !ok {
			continue
		}
		constructors++
		if frequency(frequencies, pc) > 1 || constructors > nativeabi.HeapAllocationSmallBatch {
			e.allocationBatch = nativeabi.HeapAllocationBatch
			return
		}
	}
}

func (e *functionEmitter) heapAllocationType(in slots.Instruction) (module.TypeDef, bool) {
	if in.Op != 0xfb0000 && in.Op != 0xfb0001 {
		return module.TypeDef{}, false
	}
	source := e.f.Sources[in.Source].Wasm
	if source.Op != in.Op || uint64(source.A) >= uint64(len(e.allocationTypes)) {
		return module.TypeDef{}, false
	}
	t := e.allocationTypes[source.A]
	valid := t.Kind == module.StructKind && t.Descriptor == 0 && t.Describes == 0 && len(t.Fields) <= nativeabi.MaxNativeStructFields
	return t, valid && (in.Op == 0xfb0001 && in.Count == 0 || in.Op == 0xfb0000 && int(in.Count) == len(t.Fields))
}

func (e *functionEmitter) heapAllocation(in slots.Instruction, pc uint32) bool {
	t, ok := e.heapAllocationType(in)
	if !ok {
		return false
	}
	var payload uint32
	for _, f := range t.Fields {
		payload += uint32(f.HeapBytes())
	}
	slow, done := e.a.label(), e.a.label()
	header := e.runtimeBase(e.heapPair + 16)
	if e.a.arch == "arm64" {
		e.registerMove(11, header, true)
		e.allocateHeapARM64(payload, slow)
	} else {
		e.registerMove(1, header, true)
		e.allocateHeapAMD64(payload, slow)
	}
	e.constant(0, uint64(e.f.Sources[in.Source].Wasm.A)<<32|uint64(len(t.Fields)))
	if e.a.arch == "arm64" {
		e.a.word(0xa9017dc9) // stp x9, xzr, [x14, #16]
	} else {
		e.allocationDescriptor(16)
		e.constant(0, 0)
		e.allocationDescriptor(24)
	}
	// All guards precede publication. No exit or collection can occur while
	// fields are initialized; output slots may alias still-unread operands.
	offset := uint32(0)
	for i, field := range t.Fields {
		width := uint32(field.HeapBytes())
		vector := byte(0)
		reg := e.operandRegister(0)
		if in.Op == 0xfb0001 {
			if width == 16 {
				if e.a.arch == "arm64" {
					e.a.word(0x4f00e400) // movi v0.16b, #0
				} else {
					e.a.xvector(0xef, 0, 0) // pxor xmm0, xmm0
				}
			} else if e.a.arch == "arm64" {
				reg = 31 // xzr/wzr
			} else {
				e.constant(0, 0)
			}
		} else {
			slot := e.f.Args[in.Extra+uint32(i)]
			if width == 16 {
				vector = e.vectorOperand(slot, 0)
			} else if e.a.arch == "arm64" {
				if r, ok := e.registers[slot]; ok {
					reg = r
				} else {
					e.slotLoad(slot, 0, false, true)
				}
			} else {
				e.slotLoad(slot, 0, false, true)
			}
		}
		e.allocationField(width, offset, vector, reg)
		offset += width
	}
	if e.a.arch == "arm64" {
		if r, ok := e.registers[in.Dst]; ok {
			e.a.word(0xf94001c0 | uint32(r)) // ldr xR, [x14] (complete handle)
		} else {
			e.a.word(0xf94001c9) // ldr x9, [x14] (complete handle)
			e.slotStore(in.Dst, 0, false)
		}
		e.a.word(0xf9400169) // ldr x9, [x11]
		e.a.word(0x91000529) // add x9, x9, #1
		e.a.word(0xf9000169) // str x9, [x11]; commit last
	} else {
		e.a.bytes(0x48, 0x8b, 0x02) // mov rax, [rdx]
		e.slotStore(in.Dst, 0, false)
		e.a.bytes(0x48, 0xff, 0x01) // incq [rcx]
	}
	e.a.branch(done, false, 0)
	e.a.mark(slow)
	e.contextConst(nativeabi.SourceOffset, e.f.Sources[in.Source].Wasm.Offset)
	e.leave(nativeabi.RuntimeHelper, uint64(pc), uint64(pc+1))
	e.a.mark(done)
	return true
}

func (e *functionEmitter) allocationDescriptor(offset uint32) {
	if e.a.arch == "arm64" {
		e.a.word(0xf90001c9 | offset/8<<10)
	} else {
		e.a.bytes(0x48, 0x89, 0x42, byte(offset))
	}
}

// x11 is the header, x13 payload and x14 descriptor. All are outside the guest
// register inventory. x15 may be reused by large-frame operand addressing.
func (e *functionEmitter) allocateHeapARM64(payload uint32, slow int) {
	e.a.compareBranch(slow, 11, true, false)
	ldp := func(rt, rt2 byte, offset int) {
		e.a.word(0xa9400160 | uint32(offset/8)<<15 | uint32(rt2)<<10 | uint32(rt))
	}
	store := func(src byte, offset int) { e.a.word(0xf9000160 | uint32(offset/8)<<10 | uint32(src)) }
	ldp(9, 10, nativeabi.HeapAllocationCursor) // x9 = Cursor, x10 = Capacity
	e.compare(true)
	e.branch(slow, "hs")
	ldp(13, 10, nativeabi.HeapAllocationUsed) // x13 = Used, x10 = Limit
	e.a.word(0xb10001ae | payload<<10)        // adds x14, x13, #payload
	e.a.branch(slow, true, 2)
	e.a.word(0xeb0a01df) // cmp x14, x10
	e.a.branch(slow, true, 8)
	ldp(15, 10, nativeabi.HeapAllocationBudget) // x15 = Budget, x10 = Descriptors
	e.a.word(0xf10001ef | (payload+64)<<10)     // subs x15, x15, #(payload+64)
	e.a.branch(slow, true, 3)
	store(14, nativeabi.HeapAllocationUsed)
	store(15, nativeabi.HeapAllocationBudget)
	ldp(15, 14, nativeabi.HeapAllocationHandles) // x15 = Handles, x14 = Base
	e.a.word(0xf86979ef)                         // ldr x15, [x15, x9, lsl #3]
	if payload == 0 {
		e.a.aconst(13, 0, false)
	} else {
		e.a.word(0x8b0d01cd) // add x13, x14, x13
	}
	e.registerMove(14, 15, false)
	e.a.word(0x8b0e154e) // add x14, x10, x14, lsl #5
	e.a.word(0xa90035cf) // stp x15, x13, [x14]
}

// rcx is the header, r8 payload and rdx descriptor. Loading an operand into
// rax (including FP bits) never clobbers these three scratch registers.
func (e *functionEmitter) allocateHeapAMD64(payload uint32, slow int) {
	e.a.bytes(0x48, 0x85, 0xc9)
	e.branch(slow, "eq")
	e.a.bytes(0x48, 0x8b, 0x01)
	e.a.bytes(0x48, 0x3b, 0x41, nativeabi.HeapAllocationCapacity)
	e.branch(slow, "hs")
	e.a.bytes(0x4c, 0x8b, 0x41, nativeabi.HeapAllocationUsed)
	e.a.bytes(0x49, 0x81, 0xc0)
	e.a.word(payload)
	e.a.branch(slow, true, 2)
	e.a.bytes(0x4c, 0x3b, 0x41, nativeabi.HeapAllocationLimit)
	e.a.branch(slow, true, 7)
	e.a.bytes(0x48, 0x81, 0x79, nativeabi.HeapAllocationBudget)
	e.a.word(payload + 64)
	e.a.branch(slow, true, 2)
	e.a.bytes(0x4c, 0x89, 0x41, nativeabi.HeapAllocationUsed)
	e.a.bytes(0x48, 0x81, 0x69, nativeabi.HeapAllocationBudget)
	e.a.word(payload + 64)
	e.a.bytes(0x48, 0x8b, 0x01)
	e.a.bytes(0x48, 0x8b, 0x51, nativeabi.HeapAllocationHandles)
	e.a.bytes(0x48, 0x8b, 0x04, 0xc2) // mov rax, [rdx+rax*8]
	e.a.bytes(0x48, 0x8b, 0x51, nativeabi.HeapAllocationDescriptors)
	e.registerMove(8, 0, false)
	e.a.bytes(0x49, 0xc1, 0xe0, 5, 0x4c, 0x01, 0xc2)
	e.a.bytes(0x48, 0x89, 0x02)
	if payload == 0 {
		e.a.bytes(0x45, 0x31, 0xc0)
	} else {
		e.a.bytes(0x4c, 0x8b, 0x41, nativeabi.HeapAllocationUsed)
		e.a.bytes(0x49, 0x81, 0xe8)
		e.a.word(payload)
		e.a.bytes(0x4c, 0x03, 0x41, nativeabi.HeapAllocationBase)
	}
	e.a.bytes(0x4c, 0x89, 0x42, 8)
}

func (e *functionEmitter) allocationField(width, offset uint32, vector, reg byte) {
	if e.a.arch == "arm64" {
		if width == 16 {
			if offset%16 == 0 && offset/16 < 4096 {
				e.a.word(0x3d8001a0 | (offset/16)<<10 | uint32(vector)) // str q, [x13, #offset]
				return
			}
			if offset <= 255 {
				e.a.word(0x3c8001a0 | offset<<12 | uint32(vector)) // stur q, [x13, #offset]
				return
			}
			e.a.word(0x910001af | offset<<10) // add x15, x13, #offset
			e.a.word(0x3d8001e0 | uint32(vector))
			return
		}
		if offset%width == 0 && offset/width < 4096 || offset <= 255 {
			e.heapStore(width, 13, offset, reg)
			return
		}
		e.a.word(0x910001af | offset<<10) // add x15, x13, #offset
		e.heapStore(width, 15, 0, reg)
		return
	}
	if width == 16 {
		e.a.bytes(0xf3, 0x41|(vector>>3)<<2, 0x0f, 0x7f, 0x80|(vector&7)<<3)
	} else {
		if width == 2 {
			e.a.bytes(0x66)
		}
		rex := byte(0x41)
		if width == 8 {
			rex |= 8
		}
		op := byte(0x89)
		if width == 1 {
			op = 0x88
		}
		e.a.bytes(rex, op, 0x80)
	}
	e.a.word(offset)
}
