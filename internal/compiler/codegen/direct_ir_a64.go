package codegen

import (
	"math"
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func (d *directEmitter) a64SubSP(bytes uint32) {
	if bytes == 0 {
		return
	}
	a := d.a
	if bytes <= 4095 {
		a.word(0xd10003ff | bytes<<10) // sub sp, sp, #bytes
	} else if bytes < 1<<24 {
		a.word(0xd14003ff | (bytes>>12)<<10)
		if lo := bytes & 4095; lo != 0 {
			a.word(0xd10003ff | lo<<10)
		}
	} else {
		a.aconst(9, uint64(bytes), true)
		a.word(0xcb2963ff) // sub sp, sp, x9, uxtx
	}
}

func (d *directEmitter) a64AddSP(bytes uint32) {
	if bytes == 0 {
		return
	}
	a := d.a
	if bytes <= 4095 {
		a.word(0x910003ff | bytes<<10) // add sp, sp, #bytes
	} else if bytes < 1<<24 {
		a.word(0x914003ff | (bytes>>12)<<10)
		if lo := bytes & 4095; lo != 0 {
			a.word(0x910003ff | lo<<10)
		}
	} else {
		a.aconst(9, uint64(bytes), true)
		a.word(0x8b2963ff) // add sp, sp, x9, uxtx
	}
}

func (d *directEmitter) a64AddImm64(dst, src byte, imm uint64) {
	a := d.a
	if imm == 0 {
		if dst != src {
			a.word(0xaa0003e0 | uint32(src)<<16 | uint32(dst))
		}
		return
	}
	if imm <= 4095 {
		a.word(0x91000000 | uint32(imm)<<10 | uint32(src)<<5 | uint32(dst))
		return
	}
	if imm < 1<<24 && imm&4095 == 0 {
		a.word(0x91400000 | uint32(imm>>12)<<10 | uint32(src)<<5 | uint32(dst))
		return
	}
	a.aconst(9, imm, true)
	a.word(0x8b090000 | uint32(src)<<5 | uint32(dst))
}

func (d *directEmitter) a64SubImm64(dst, src byte, imm uint64) {
	a := d.a
	if imm == 0 {
		if dst != src {
			a.word(0xaa0003e0 | uint32(src)<<16 | uint32(dst))
		}
		return
	}
	if imm <= 4095 {
		a.word(0xd1000000 | uint32(imm)<<10 | uint32(src)<<5 | uint32(dst))
		return
	}
	if imm < 1<<24 && imm&4095 == 0 {
		a.word(0xd1400000 | uint32(imm>>12)<<10 | uint32(src)<<5 | uint32(dst))
		return
	}
	a.aconst(9, imm, true)
	a.word(0xcb090000 | uint32(src)<<5 | uint32(dst))
}

// a64StackAddr resolves [sp, #off] for scale (4, 8, or 16). Uses x11 only for
// large stack frames (off/scale >= 4096), keeping x9 and x10 untouched.
func (d *directEmitter) a64StackAddr(off, scale uint32) (base uint32, imm uint32) {
	if off/scale < 4096 {
		return 31, off / scale
	}
	d.a.aconst(11, uint64(off), false)
	d.a.word(0x8b2b63eb) // add x11, sp, x11, uxtx
	return 11, 0
}

func (d *directEmitter) a64LoadSpill(reg byte, off uint32, isFloat, wide bool) {
	scale := uint32(4)
	if wide {
		scale = 8
	}
	base, imm := d.a64StackAddr(off, scale)
	var op uint32
	if isFloat {
		op = 0xbd400000
		if wide {
			op = 0xfd400000
		}
	} else {
		op = 0xb9400000
		if wide {
			op = 0xf9400000
		}
	}
	d.a.word(op | imm<<10 | base<<5 | uint32(reg))
}

func (d *directEmitter) a64StoreSpill(reg byte, off uint32, isFloat, wide bool) {
	scale := uint32(4)
	if wide {
		scale = 8
	}
	base, imm := d.a64StackAddr(off, scale)
	var op uint32
	if isFloat {
		op = 0xbd000000
		if wide {
			op = 0xfd000000
		}
	} else {
		op = 0xb9000000
		if wide {
			op = 0xf9000000
		}
	}
	d.a.word(op | imm<<10 | base<<5 | uint32(reg))
}

func (d *directEmitter) a64SaveRegs() []byte {
	regs := make([]byte, 0, len(d.plan.savedGPRs)+1)
	if d.plan.hasCalls {
		regs = append(regs, 30)
	}
	regs = append(regs, d.plan.savedGPRs...)
	return regs
}

func (d *directEmitter) emitPrologueARM64() {
	a := d.a
	d.a64SubSP(d.plan.totalStack)
	regs := d.a64SaveRegs()
	off := d.plan.gprSaveOff
	for i := 0; i < len(regs); i += 2 {
		if i+1 < len(regs) && off <= 504 {
			a.word(0xa90003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i]))
			off += 16
		} else {
			d.a64StoreSpill(regs[i], off, false, true)
			off += 8
			if i+1 < len(regs) {
				d.a64StoreSpill(regs[i+1], off, false, true)
				off += 8
			}
		}
	}
	foff := d.plan.fprSaveOff
	for i := 0; i < len(d.plan.savedFPRs); i += 2 {
		if i+1 < len(d.plan.savedFPRs) && foff <= 1008 {
			a.word(0xad0003e0 | (foff/16)<<15 | uint32(d.plan.savedFPRs[i+1])<<10 | uint32(d.plan.savedFPRs[i]))
			foff += 32
		} else {
			base, imm := d.a64StackAddr(foff, 16)
			a.word(0x3d800000 | imm<<10 | base<<5 | uint32(d.plan.savedFPRs[i]))
			foff += 16
			if i+1 < len(d.plan.savedFPRs) {
				base2, imm2 := d.a64StackAddr(foff, 16)
				a.word(0x3d800000 | imm2<<10 | base2<<5 | uint32(d.plan.savedFPRs[i+1]))
				foff += 16
			}
		}
	}
}

func (d *directEmitter) emitEpilogueARM64(ret bool) {
	a := d.a
	foff := d.plan.fprSaveOff
	for i := 0; i < len(d.plan.savedFPRs); i += 2 {
		if i+1 < len(d.plan.savedFPRs) && foff <= 1008 {
			a.word(0xad4003e0 | (foff/16)<<15 | uint32(d.plan.savedFPRs[i+1])<<10 | uint32(d.plan.savedFPRs[i]))
			foff += 32
		} else {
			base, imm := d.a64StackAddr(foff, 16)
			a.word(0x3dc00000 | imm<<10 | base<<5 | uint32(d.plan.savedFPRs[i]))
			foff += 16
			if i+1 < len(d.plan.savedFPRs) {
				base2, imm2 := d.a64StackAddr(foff, 16)
				a.word(0x3dc00000 | imm2<<10 | base2<<5 | uint32(d.plan.savedFPRs[i+1]))
				foff += 16
			}
		}
	}
	regs := d.a64SaveRegs()
	off := d.plan.gprSaveOff
	for i := 0; i < len(regs); i += 2 {
		if i+1 < len(regs) && off <= 504 {
			a.word(0xa94003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i]))
			off += 16
		} else {
			d.a64LoadSpill(regs[i], off, false, true)
			off += 8
			if i+1 < len(regs) {
				d.a64LoadSpill(regs[i+1], off, false, true)
				off += 8
			}
		}
	}
	d.a64AddSP(d.plan.totalStack)
	if ret {
		a.word(0xd65f03c0) // ret
	}
}

func (d *directEmitter) a64LoadArenaParam(i int) {
	loc := d.plan.paramRegs[i]
	off := uint32(i) * 16
	base := uint32(12)
	if off/8 >= 4096 {
		d.a.aconst(11, uint64(off), false)
		d.a.word(0x8b0b018b) // add x11, x12, x11
		base, off = 11, 0
	}
	if loc.isFloat {
		if loc.isWide {
			d.a.word(0xfd400000 | (off/8)<<10 | base<<5 | uint32(loc.reg))
		} else {
			d.a.word(0xbd400000 | (off/4)<<10 | base<<5 | uint32(loc.reg))
		}
	} else {
		if loc.isWide {
			d.a.word(0xf9400000 | (off/8)<<10 | base<<5 | uint32(loc.reg))
		} else {
			d.a.word(0xb9400000 | (off/4)<<10 | base<<5 | uint32(loc.reg))
		}
	}
}

func (d *directEmitter) a64StoreArenaResult(slotIdx uint32, reg byte, isFloat, wide bool) {
	off := slotIdx * 16
	base := uint32(12)
	if off/8 >= 4096 {
		d.a.aconst(11, uint64(off), false)
		d.a.word(0x8b0b018b) // add x11, x12, x11
		base, off = 11, 0
	}
	if isFloat {
		if wide {
			d.a.word(0xfd000000 | (off/8)<<10 | base<<5 | uint32(reg))
		} else {
			d.a.word(0xf900001f | (off/8)<<10 | base<<5) // zero full 64-bit lo word first
			d.a.word(0xbd000000 | (off/4)<<10 | base<<5 | uint32(reg))
		}
		d.a.word(0xf900001f | ((off+8)/8)<<10 | base<<5) // str xzr, [base, #off+8]
		return
	}
	if !wide {
		d.a.word(0x2a0003e0 | uint32(reg)<<16 | uint32(reg)) // canonicalize i32 high bits
	}
	if off <= 504 {
		d.a.word(0xa9007c00 | (off/8)<<15 | base<<5 | uint32(reg)) // stp xReg, xzr, [base, #off]
	} else {
		d.a.word(0xf9000000 | (off/8)<<10 | base<<5 | uint32(reg))
		d.a.word(0xf900001f | ((off+8)/8)<<10 | base<<5)
	}
}

func (d *directEmitter) a64EnsureLimits() {
	a := d.a
	have := a.label()
	a.word(0xf9400009 | uint32(nativeabi.ResultLoOffset/8)<<10) // ldr x9, [x0, #ResultLo]
	a.compareBranch(have, 9, true, true)
	a.word(0xf9400009 | uint32(nativeabi.MaxDepthOffset/8)<<10) // ldr x9, [x0, #MaxDepth]
	a.word(0xf9000009 | uint32(nativeabi.ResultLoOffset/8)<<10) // str x9, [x0, #ResultLo]
	a.word(0xf9400009 | uint32(nativeabi.CapacityOffset/8)<<10) // ldr x9, [x0, #Capacity]
	a.word(0xf9000009 | uint32(nativeabi.ResultHiOffset/8)<<10) // str x9, [x0, #ResultHi]
	a.mark(have)
}

func (d *directEmitter) emitEntriesARM64() {
	a := d.a
	a.mark(d.start)
	retPC, retSlots := d.canonicalReturnInfo()
	intRets := directIRIntRetRegs("arm64")
	fpRets := directIRFPRetRegs("arm64")

	// 1. Ordinary C-ABI entry (offset 0 of body, wrapped by nativeabi.Wrap).
	a.word(0xf9400009) // ldr x9, [x0, #VersionOffset]
	a.word(0xf100013f | uint32(nativeabi.ABIVersion)<<10)
	a.branch(d.bad, true, 1) // b.ne bad
	a.word(0xf9400009 | uint32(nativeabi.ContinuationOffset/8)<<10)
	a.compareBranch(d.bad, 9, true, true) // Continuation must be 0
	a.word(0xf9400009 | uint32((nativeabi.PayloadOffset+24)/8)<<10)
	a.compareBranch(d.bad, 9, true, true) // Payload[3] (metered) must be 0
	a.word(0xf940000a | uint32(nativeabi.ArenaOffset/8)<<10)
	a.compareBranch(d.bad, 10, true, false) // Arena != 0
	a.word(0xf9400009 | uint32(nativeabi.UsedOffset/8)<<10)
	a.word(0xf2400d3f) // tst x9, #15
	a.branch(d.bad, true, 1)
	minBytes := d.frameArenaMinBytes()
	a.aconst(11, minBytes, true)
	a.word(0xab0b012b)       // adds x11, x9, x11
	a.branch(d.bad, true, 2) // b.cs bad (overflow)
	a.word(0xf940000d | uint32(nativeabi.CapacityOffset/8)<<10)
	a.word(0xeb0d017f)       // cmp x11, x13
	a.branch(d.bad, true, 8) // b.hi bad
	a.word(0x8b09014c)       // add x12, x10, x9
	a.word(0xf9400009 | uint32(nativeabi.DepthOffset/8)<<10)
	a.compareBranch(d.bad, 9, true, false) // Depth >= 1
	a.word(0xf940000a | uint32(nativeabi.MaxDepthOffset/8)<<10)
	a.word(0xeb0a013f)       // cmp x9, x10
	a.branch(d.bad, true, 8) // b.hi bad

	if d.plan.usesMemory || d.config.PinMemoryBase {
		a.word(0xf9400010 | uint32(nativeabi.MemoryBaseOffset/8)<<10) // ldr x16, [x0, #MemoryBase]
		a.compareBranch(d.bad, 16, true, false)
		if d.plan.usesMemory && (d.plan.usesMemoryLength || d.config.MemoryMinimumPages != 0) {
			a.word(0xf9400011 | uint32(nativeabi.MemorySizeOffset/8)<<10) // ldr x17, [x0, #MemorySize]
			if d.config.MemoryMinimumPages != 0 {
				a.aconst(9, uint64(d.config.MemoryMinimumPages)*65536, true)
				a.word(0xeb09023f)       // cmp x17, x9
				a.branch(d.bad, true, 3) // b.lo bad
			}
		}
	}
	if d.plan.usesGlobals || d.plan.usesIndirect || d.config.LinkedCallees != nil {
		a.word(0xf9400009 | uint32(nativeabi.RuntimeDataOffset/8)<<10)
		a.compareBranch(d.bad, 9, true, false)
	}
	if d.plan.hasCalls || d.plan.hasTailCall {
		d.a64EnsureLimits()
		a.word(0xf940001b | uint32(nativeabi.DepthOffset/8)<<10) // ldr x27, [x0, #Depth]
		a.word(0xf940001c | uint32(nativeabi.UsedOffset/8)<<10)  // ldr x28, [x0, #Used]
		d.a64AddImm64(28, 28, uint64(d.config.DirectIRCanonicalSlots)*16)
	}

	for i := range d.f.Signature.Params {
		d.a64LoadArenaParam(i)
	}
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.directEntry})
	a.word(0x94000000) // bl directEntry
	iR, fR := 0, 0
	for i, typ := range d.f.Signature.Results {
		if typ == wasm.F32 || typ == wasm.F64 {
			d.a64StoreArenaResult(uint32(retSlots[i]), fpRets[fR], true, typ == wasm.F64)
			fR++
		} else {
			d.a64StoreArenaResult(uint32(retSlots[i]), intRets[iR], false, typ == wasm.I64)
			iR++
		}
	}
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(retPC))
	d.fe.contextConst(nativeabi.ContinuationOffset, uint64(retPC))
	a.word(0x52800000 | uint32(nativeabi.Return)<<5) // mov w0, #Return
	a.branch(d.exit, false, 0)

	// 2. LinkedEntry adapter for slots callers (via CallRelocations / LinkedDispatchTable).
	a.mark(d.linkedEntry)
	if d.plan.usesMemory {
		if !d.config.PinMemoryBase {
			a.word(0xf9400010 | uint32(nativeabi.MemoryBaseOffset/8)<<10)
		}
		if d.plan.usesMemoryLength {
			a.word(0xf9400011 | uint32(nativeabi.MemorySizeOffset/8)<<10)
		}
	}
	if d.plan.hasCalls || d.plan.hasTailCall {
		d.a64EnsureLimits()
		if !d.config.NativeFrameRegisters {
			a.word(0xf940001b | uint32(nativeabi.DepthOffset/8)<<10)
			a.word(0xf940001c | uint32(nativeabi.UsedOffset/8)<<10)
		}
		d.a64AddImm64(28, 28, uint64(d.config.DirectIRCanonicalSlots)*16)
	}
	for i := range d.f.Signature.Params {
		d.a64LoadArenaParam(i)
	}
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.directEntry})
	a.word(0x94000000) // bl directEntry

	fastScalarReturn := d.config.NativeFrameRegisters &&
		(len(d.f.Signature.Results) == 0 ||
			(len(d.f.Signature.Results) == 1 && (d.f.Signature.Results[0] == wasm.I32 || d.f.Signature.Results[0] == wasm.I64)))
	fallback := a.label()
	if !fastScalarReturn {
		iR, fR = 0, 0
		for i, typ := range d.f.Signature.Results {
			if typ == wasm.F32 || typ == wasm.F64 {
				d.a64StoreArenaResult(uint32(retSlots[i]), fpRets[fR], true, typ == wasm.F64)
				fR++
			} else {
				d.a64StoreArenaResult(uint32(retSlots[i]), intRets[iR], false, typ == wasm.I64)
				iR++
			}
		}
	}
	d.fe.callLoad(2, d.fe.callContext(), uint32(nativeabi.CallViewOffset))
	d.fe.callBranchZero(2, fallback, false)
	if d.config.NativeFrameRegisters {
		d.fe.callBranchZero(callTop, fallback, false)
	} else {
		d.fe.callTopLoad(0)
		d.fe.callBranchZero(0, fallback, false)
	}
	d.fe.callMeta(true, true) // x14 = parent CallRecord
	if fastScalarReturn {
		if len(d.f.Signature.Results) == 1 {
			d.fe.registerMove(d.fe.callReg(1), intRets[0], true) // mov x10, x1
		}
		if d.config.NativeFunction == 0 {
			d.fe.callMemory(0, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
			d.fe.callStore(0, d.fe.callContext(), uint32(nativeabi.FunctionOffset))
		}
		if d.config.PinMemoryBase && !d.plan.usesMemory {
			// x16 was never touched (PinMemoryBase excluded x16 from pool).
		}
		a.word(0xa9400000 | (d.fe.callRecordOffset(nativeabi.CallUsedOffset)/8)<<15 | 30<<10 | uint32(d.fe.callReg(3))<<5 | uint32(d.fe.callReg(callUsed))) // ldp x28, x30, [x14, #48]
		d.fe.callAdvance(callDepth, -1)
		d.fe.callAdvance(callTop, -1)
		a.word(0xd65f03c0) // ret
	} else {
		// Copy results from child frame [x12] into parent frame [x15] using
		// caller's destination slot list immediately preceding CallResumeOffset.
		d.fe.callLoad(4, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallUsedOffset))
		d.fe.callLoad(0, d.fe.callContext(), uint32(nativeabi.ArenaOffset))
		d.fe.callAdd(4, 4, 0) // x15 = parentFrame
		if nRes := uint32(len(d.f.Signature.Results)); nRes != 0 {
			d.fe.callDestinations(nRes) // x13 = destSlotList
			for i := uint32(0); i < nRes; i++ {
				a.word(0xb9400009 | i<<10 | 13<<5) // ldr w9, [x13, #i*4]
				a.word(0x8b0911e9)                 // add x9, x15, x9, lsl #4
				srcOff := uint32(retSlots[i]) * 16
				srcBase := uint32(12)
				if srcOff/8 >= 4096 {
					a.aconst(10, uint64(srcOff), false)
					a.word(0x8b0a018a)
					srcBase, srcOff = 10, 0
				}
				a.word(0xf940000a | (srcOff/8)<<10 | srcBase<<5) // ldr x10, [srcBase, #srcOff]
				a.word(0xa9007d2a)                               // stp x10, xzr, [x9]
			}
		}
		if d.config.NativeFunction == 0 {
			d.fe.callMemory(0, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
			d.fe.callStore(0, d.fe.callContext(), uint32(nativeabi.FunctionOffset))
		}
		if d.config.PinMemoryBase {
			a.word(0xf9400010 | uint32(nativeabi.MemoryBaseOffset/8)<<10)
		}
		if d.config.NativeFrameRegisters {
			a.word(0xa9400000 | (d.fe.callRecordOffset(nativeabi.CallUsedOffset)/8)<<15 | 30<<10 | uint32(d.fe.callReg(3))<<5 | uint32(d.fe.callReg(callUsed)))
			d.fe.callAdvance(callDepth, -1)
			d.fe.callAdvance(callTop, -1)
			a.word(0xd65f03c0) // ret
		} else {
			d.fe.callPopState()
			d.fe.callLoad(2, d.fe.callContext(), uint32(nativeabi.CallViewOffset))
			d.fe.callTopLoad(0)
			d.fe.callAdvance(0, -1)
			d.fe.callStore(0, d.fe.callReg(2), nativeabi.CallTopOffset)
			d.fe.callLoad(0, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallResumeOffset))
			d.fe.callJump(0)
		}
	}
	a.mark(fallback)
	if fastScalarReturn && len(d.f.Signature.Results) == 1 {
		d.a64StoreArenaResult(uint32(retSlots[0]), intRets[0], false, d.f.Signature.Results[0] == wasm.I64)
	}
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(retPC))
	d.fe.contextConst(nativeabi.ContinuationOffset, uint64(retPC))
	a.word(0x52800000 | uint32(nativeabi.Return)<<5)
	a.branch(d.exit, false, 0)

	// 3. DirectCallEntry (register ABI, falls straight through into Block 0).
	a.mark(d.directEntry)
	d.emitPrologueARM64()
	if d.plan.usesMemory {
		if !d.config.PinMemoryBase {
			a.word(0xf9400010 | uint32(nativeabi.MemoryBaseOffset/8)<<10) // ldr x16, [x0, #MemoryBase]
		}
		if d.plan.usesMemoryLength {
			a.word(0xf9400011 | uint32(nativeabi.MemorySizeOffset/8)<<10) // ldr x17, [x0, #MemorySize]
		}
	}
	if !d.plan.hasLocalFallback {
		// Move incoming ABI param registers to Block 0's leading local.get homes.
		blk0 := &d.f.Blocks[0]
		var dsts, srcs []valLoc
		for _, op := range blk0.Ops {
			w := d.f.Sources[op.Source].Wasm
			if w.Op != 0x20 {
				break
			}
			dst := d.plan.locs[op.Results[0]]
			if dst.kind == locNone {
				continue
			}
			dsts = append(dsts, dst)
			srcs = append(srcs, d.plan.paramRegs[w.A])
		}
		if len(dsts) != 0 {
			d.emitParallelLocMoves(dsts, srcs)
		}
	} else {
		for i, pLoc := range d.plan.paramRegs {
			d.a64StoreSpill(pLoc.reg, d.plan.localBytesOff+uint32(i)*8, pLoc.isFloat, pLoc.isWide)
		}
		for i := len(d.f.Signature.Params); i < len(d.f.Locals); i++ {
			off := d.plan.localBytesOff + uint32(i)*8
			base, imm := d.a64StackAddr(off, 8)
			a.word(0xf900001f | imm<<10 | base<<5) // str xzr, [sp, #off]
		}
	}
	d.emitPinnedInitARM64()
}

func (d *directEmitter) emitPinnedInitARM64() {
	a := d.a
	if d.plan.pinLimitsReady {
		a.word(0xa9400000 | uint32(nativeabi.ResultLoOffset/8)<<15 | uint32(d.plan.pinMaxSlots)<<10 | uint32(d.plan.pinMaxDepth)) // ldp xMaxDepth, xMaxSlots, [x0, #ResultLo]
	}
	if d.plan.pinIndirectReady {
		count := uint32(len(d.config.LinkedSignatures))
		first := d.config.FunctionCount - count
		tableOff, valid := nativeabi.TablePairOffset(d.config.FunctionCount, 0)
		if !valid {
			panic("codegen: invalid direct IR table 0 offset")
		}
		a.word(0xf940000b | uint32(nativeabi.RuntimeDataOffset/8)<<10) // ldr x11, [x0, #RuntimeData]
		if tableOff%8 == 0 && tableOff <= 504 {
			a.word(0xa9400160 | (tableOff/8)<<15 | uint32(d.plan.pinTableBase)<<10 | uint32(d.plan.pinTableLen)) // ldp xLen, xBase, [x11, #tableOff]
		} else {
			a.aconst(9, uint64(tableOff), false)
			a.word(0x8b090169) // add x9, x11, x9
			a.word(0xa9400120 | uint32(d.plan.pinTableBase)<<10 | uint32(d.plan.pinTableLen))
		}
		if firstOff := first * 8; firstOff/8 < 4096 {
			a.word(0xf9400160 | (firstOff/8)<<10 | uint32(d.plan.pinRTFirst)) // ldr xFirst, [x11, #first*8]
		} else {
			a.aconst(9, uint64(firstOff), false)
			a.word(0xf8696960 | uint32(d.plan.pinRTFirst)) // ldr xFirst, [x11, x9]
		}
		if d.plan.pinRTBaseReady {
			d.a64AddImm64(d.plan.pinRTBase, 11, uint64(first)*8)
		}
		lbl := a.label()
		a.mark(lbl)
		d.dispatchRelocs = append(d.dispatchRelocs, lbl)
		a.word(0x1000000a) // adr x10, .
		a.word(0x5280000e) // movz w14, #0
		a.word(0x72a0000e) // movk w14, #0, lsl #16
		a.word(0x8b0e014a) // add x10, x10, x14
		d.fe.registerMove(d.plan.pinDispatch, 10, true)
	}
	if len(d.plan.pinnedGlobals) != 0 {
		a.word(0xf940000b | uint32(nativeabi.RuntimeDataOffset/8)<<10) // ldr x11, [x0, #RuntimeData]
		for _, pg := range d.plan.pinnedGlobals {
			off, typ, ok := directIRGlobalOffset(pg.index, pg.mutable, d.config)
			if !ok {
				panic("codegen: invalid direct IR pinned global")
			}
			cellReg := byte(9)
			if !pg.byValue {
				cellReg = pg.reg
			}
			if off/8 < 4096 {
				a.word(0xf9400160 | (off/8)<<10 | uint32(cellReg))
			} else {
				a.aconst(10, uint64(off), false)
				a.word(0xf86a6960 | uint32(cellReg))
			}
			if pg.byValue {
				if pg.isFloat {
					d.fe.globalRegisterMemory(pg.reg, cellReg, false, typ)
				} else if pg.wide {
					a.word(0xf9400000 | uint32(cellReg)<<5 | uint32(pg.reg))
				} else {
					a.word(0xb9400000 | uint32(cellReg)<<5 | uint32(pg.reg))
				}
			}
		}
	}
	for _, pc := range d.plan.pinnedConsts {
		if pc.isFloat {
			d.emitFloatConstARM64(valLoc{kind: locReg, isFloat: true, isWide: pc.isWide, reg: pc.reg}, pc.bits, pc.isWide)
		} else {
			a.aconst(uint32(pc.reg), pc.bits, pc.isWide)
		}
	}
}

func (d *directEmitter) emitFlushPinnedGlobalsARM64() {
	a := d.a
	loadedRT := false
	for _, pg := range d.plan.pinnedGlobals {
		if !pg.byValue || !pg.mutable {
			continue
		}
		off, typ, ok := directIRGlobalOffset(pg.index, true, d.config)
		if !ok {
			panic("codegen: invalid direct IR pinned global flush")
		}
		if !loadedRT {
			a.word(0xf940000b | uint32(nativeabi.RuntimeDataOffset/8)<<10) // ldr x11, [x0, #RuntimeData]
			loadedRT = true
		}
		if off/8 < 4096 {
			a.word(0xf940016a | (off/8)<<10) // ldr x10, [x11, #off]
		} else {
			a.aconst(9, uint64(off), false)
			a.word(0xf869696a) // ldr x10, [x11, x9]
		}
		if pg.isFloat {
			d.fe.globalRegisterMemory(pg.reg, 10, true, typ)
		} else {
			sReg := pg.reg
			if !pg.wide {
				a.word(0x2a0003e9 | uint32(sReg)<<16) // zero-extend i32 into x9
				sReg = 9
			}
			a.word(0xf9000140 | uint32(sReg)) // str xS, [x10]
		}
	}
}

func (d *directEmitter) emitStickyPollARM64() {
	d.a.word(0xf9400009 | uint32(nativeabi.ControlOffset/8)<<10) // ldr x9, [x0, #Control]
	d.a.compareBranch(d.poll, 9, true, true)                     // cbnz x9, poll
}

func (d *directEmitter) copyLocARM64(dst, src valLoc) {
	a := d.a
	if dst.isFloat {
		switch {
		case dst.kind == locReg && src.kind == locReg:
			d.fe.floatMove(dst.reg, src.reg, dst.isWide)
		case dst.kind == locReg && src.kind == locSpill:
			d.a64LoadSpill(dst.reg, src.spillOff, true, dst.isWide)
		case dst.kind == locSpill && src.kind == locReg:
			d.a64StoreSpill(src.reg, dst.spillOff, true, dst.isWide)
		case dst.kind == locSpill && src.kind == locSpill:
			d.a64LoadSpill(0, src.spillOff, true, dst.isWide)
			d.a64StoreSpill(0, dst.spillOff, true, dst.isWide)
		}
		return
	}
	switch {
	case dst.kind == locReg && src.kind == locReg:
		d.fe.registerMove(dst.reg, src.reg, dst.isWide)
	case dst.kind == locReg && src.kind == locConst:
		val := src.constVal
		if !dst.isWide {
			val = uint64(uint32(val))
		}
		a.aconst(uint32(dst.reg), val, dst.isWide)
	case dst.kind == locReg && src.kind == locSpill:
		d.a64LoadSpill(dst.reg, src.spillOff, false, dst.isWide)
	case dst.kind == locSpill && src.kind == locReg:
		d.a64StoreSpill(src.reg, dst.spillOff, false, dst.isWide)
	case dst.kind == locSpill && src.kind == locConst:
		val := src.constVal
		if !dst.isWide {
			val = uint64(uint32(val))
		}
		a.aconst(9, val, dst.isWide)
		d.a64StoreSpill(9, dst.spillOff, false, dst.isWide)
	case dst.kind == locSpill && src.kind == locSpill:
		d.a64LoadSpill(9, src.spillOff, false, dst.isWide)
		d.a64StoreSpill(9, dst.spillOff, false, dst.isWide)
	}
}

func (d *directEmitter) a64LoadIntReg(v ir.Value, scratch byte, wide bool) byte {
	loc := d.valLocation(v)
	switch loc.kind {
	case locReg:
		return loc.reg
	case locSpill:
		d.a64LoadSpill(scratch, loc.spillOff, false, wide)
		return scratch
	case locConst:
		val := loc.constVal
		if !wide {
			val = uint64(uint32(val))
		}
		d.a.aconst(uint32(scratch), val, wide)
		return scratch
	default:
		d.a.aconst(uint32(scratch), 0, wide)
		return scratch
	}
}

func (d *directEmitter) a64LoadFloatReg(v ir.Value, scratch byte, wide bool) byte {
	loc := d.valLocation(v)
	switch loc.kind {
	case locReg:
		return loc.reg
	case locSpill:
		d.a64LoadSpill(scratch, loc.spillOff, true, wide)
		return scratch
	default:
		d.a.word(0x9e6703e0 | uint32(scratch)) // fmov dScratch, xzr
		return scratch
	}
}

func (d *directEmitter) a64DestIntReg(dst valLoc, scratch byte) (reg byte, spilled bool) {
	if dst.kind == locReg {
		return dst.reg, false
	}
	return scratch, true
}

func (d *directEmitter) a64CommitInt(dst valLoc, reg byte, spilled bool) {
	if spilled && dst.kind == locSpill {
		d.a64StoreSpill(reg, dst.spillOff, false, dst.isWide)
	}
}

func (d *directEmitter) a64DestFloatReg(dst valLoc, scratch byte) (reg byte, spilled bool) {
	if dst.kind == locReg {
		return dst.reg, false
	}
	return scratch, true
}

func (d *directEmitter) a64CommitFloat(dst valLoc, reg byte, spilled bool) {
	if spilled && dst.kind == locSpill {
		d.a64StoreSpill(reg, dst.spillOff, true, dst.isWide)
	}
}

func (d *directEmitter) emitFloatConstARM64(dst valLoc, bits uint64, wide bool) {
	dReg, spilled := d.a64DestFloatReg(dst, 0)
	if bits == 0 {
		ins := uint32(0x1e2703e0) // fmov sD, wzr
		if wide {
			ins = 0x9e6703e0 // fmov dD, xzr
		}
		d.a.word(ins | uint32(dReg))
	} else if imm, ok := floatImmediate(bits, wide); ok {
		ins := uint32(0x1e201000) | uint32(imm)<<13 | uint32(dReg)
		if wide {
			ins |= 1 << 22
		}
		d.a.word(ins)
	} else {
		d.a.aconst(9, bits, wide)
		d.fe.floatFromInteger(dReg, 9, wide)
	}
	d.a64CommitFloat(dst, dReg, spilled)
}

func (d *directEmitter) emitIntegerOpARM64(bi, oi int, code uint32, wasmOff uint64, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	wide := integerWide(code)
	dReg, spilled := d.a64DestIntReg(dst, 9)

	// 1. MADD / MSUB fold.
	if mf, ok := d.plan.maddFolds[opKey(bi, oi)]; ok && mf.active {
		aReg := d.a64LoadIntReg(mf.mulA, 9, wide)
		bReg := d.a64LoadIntReg(mf.mulB, 10, wide)
		accReg := d.a64LoadIntReg(mf.acc, 11, wide)
		ins := uint32(0x1b000000)
		if mf.isSub {
			ins = 0x1b008000
		}
		d.a.arm(wide, ins|uint32(bReg)<<16|uint32(accReg)<<10|uint32(aReg)<<5|uint32(dReg))
		d.a64CommitInt(dst, dReg, spilled)
		return
	}

	// 2. BIC fold: a & ~b.
	if bf, ok := d.plan.bicFolds[opKey(bi, oi)]; ok && bf.active {
		aReg := d.a64LoadIntReg(bf.a, 9, wide)
		bReg := d.a64LoadIntReg(bf.notB, 10, wide)
		d.a.arm(wide, 0x0a200000|uint32(bReg)<<16|uint32(aReg)<<5|uint32(dReg))
		d.a64CommitInt(dst, dReg, spilled)
		return
	}

	// 3. Shifted-operand ALU fold (including ROR/ROTL and commuted LHS shifts).
	if sf, ok := d.plan.shiftFolds[opKey(bi, oi)]; ok && sf.active {
		lhsVal := op.Args[0]
		if sf.swapped {
			lhsVal = op.Args[1]
		}
		lReg := d.a64LoadIntReg(lhsVal, 9, wide)
		rReg := d.a64LoadIntReg(sf.src, 10, wide)
		var base uint32
		switch code {
		case 0x6a, 0x7c:
			base = 0x0b000000
		case 0x6b, 0x7d:
			base = 0x4b000000
		case 0x71, 0x83:
			base = 0x0a000000
		case 0x72, 0x84:
			base = 0x2a000000
		case 0x73, 0x85:
			base = 0x4a000000
		}
		d.a.arm(wide, base|uint32(sf.shift)<<22|uint32(rReg)<<16|uint32(sf.amount)<<10|uint32(lReg)<<5|uint32(dReg))
		d.a64CommitInt(dst, dReg, spilled)
		return
	}

	// 3. Unary integer ops.
	if len(op.Args) == 1 {
		if code == 0x45 || code == 0x50 {
			lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
			d.fe.registerCompare(dReg, lReg, 0, code)
			d.a64CommitInt(dst, dReg, spilled)
			return
		}
		if code == 0x69 || code == 0x7b {
			// popcnt: integerARM64Core expects operand in x9 (i32 zero-extended).
			lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
			d.fe.registerMove(9, lReg, wide)
			integerARM64Core(d.a, code, wide, 0, 0)
			d.fe.registerMove(dReg, 9, wide)
			d.a64CommitInt(dst, dReg, spilled)
			return
		}
		lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
		d.fe.armEmitUnary(code, dReg, lReg, wide)
		d.a64CommitInt(dst, dReg, spilled)
		return
	}

	// 4. Binary integer ops with immediate constant folding.
	aLoc := d.valLocation(op.Args[0])
	bLoc := d.valLocation(op.Args[1])
	if bLoc.kind == locConst || (d.plan.isConst[op.Args[1]] && d.plan.canFoldConstIntoOp(code, true, d.plan.constVal[op.Args[1]])) {
		cVal := d.plan.constVal[op.Args[1]]
		if code >= 0x46 && code <= 0x5a && code != 0x50 {
			if _, ok := comparisonImmediate("arm64", wide, cVal); ok {
				lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
				d.fe.registerCompareImmediateFlags(lReg, code, cVal)
				d.fe.emitCompareResult(dReg, code)
				d.a64CommitInt(dst, dReg, spilled)
				return
			}
		} else if canRegisterDivRemImmediate("arm64", code, cVal) {
			lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
			d.fe.emitRegisterDivRemImmediate(code, dReg, lReg, cVal)
			d.a64CommitInt(dst, dReg, spilled)
			return
		} else if word, ok := armRegisterImmediate(code, dReg, 1, cVal); ok {
			_ = word
			lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
			w, _ := armRegisterImmediate(code, dReg, lReg, cVal)
			d.a.word(w)
			d.a64CommitInt(dst, dReg, spilled)
			return
		}
	}
	if aLoc.kind == locConst || (d.plan.isConst[op.Args[0]] && d.plan.canFoldConstIntoOp(code, false, d.plan.constVal[op.Args[0]])) {
		cVal := d.plan.constVal[op.Args[0]]
		if (code == 0x6b && uint32(cVal) == 0) || (code == 0x7d && cVal == 0) {
			rReg := d.a64LoadIntReg(op.Args[1], 9, wide)
			d.a.arm(wide, 0x4b0003e0|uint32(rReg)<<16|uint32(dReg)) // neg d, r
			d.a64CommitInt(dst, dReg, spilled)
			return
		}
		if swapped, ok := commutedImmediateOp(code); ok {
			if swapped >= 0x46 && swapped <= 0x5a && swapped != 0x50 {
				if _, ok := comparisonImmediate("arm64", wide, cVal); ok {
					rReg := d.a64LoadIntReg(op.Args[1], 9, wide)
					d.fe.registerCompareImmediateFlags(rReg, swapped, cVal)
					d.fe.emitCompareResult(dReg, swapped)
					d.a64CommitInt(dst, dReg, spilled)
					return
				}
			} else if _, ok := armRegisterImmediate(swapped, dReg, 1, cVal); ok {
				rReg := d.a64LoadIntReg(op.Args[1], 9, wide)
				w, _ := armRegisterImmediate(swapped, dReg, rReg, cVal)
				d.a.word(w)
				d.a64CommitInt(dst, dReg, spilled)
				return
			}
		}
	}

	// 5. General binary register ops.
	if code >= 0x46 && code <= 0x5a {
		lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
		rReg := d.a64LoadIntReg(op.Args[1], 10, wide)
		d.fe.registerCompare(dReg, lReg, rReg, code)
		d.a64CommitInt(dst, dReg, spilled)
		return
	}
	if isDivRemOp(code) {
		lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
		rReg := d.a64LoadIntReg(op.Args[1], 10, wide)
		if lReg != 9 {
			if rReg == 9 {
				d.fe.registerMove(10, rReg, wide)
				rReg = 10
			}
			d.fe.registerMove(9, lReg, wide)
		}
		if rReg != 10 {
			d.fe.registerMove(10, rReg, wide)
		}
		zero := d.trapStub(wasm.TrapIntegerDivideByZero, wasmOff)
		ovf := d.trapStub(wasm.TrapIntegerOverflow, wasmOff)
		integerARM64Core(d.a, code, wide, zero, ovf)
		d.fe.registerMove(dReg, 9, wide)
		d.a64CommitInt(dst, dReg, spilled)
		return
	}
	lReg := d.a64LoadIntReg(op.Args[0], 9, wide)
	rReg := d.a64LoadIntReg(op.Args[1], 10, wide)
	d.fe.armEmitBinary(code, dReg, lReg, rReg, wide)
	d.a64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) emitFloatOpARM64(code uint32, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	switch code {
	case 0xbc, 0xbd: // i32/i64.reinterpret_f32/f64
		wide := code == 0xbd
		sReg := d.a64LoadFloatReg(op.Args[0], 0, wide)
		dReg, spilled := d.a64DestIntReg(dst, 9)
		d.fe.floatToInteger(dReg, sReg, wide)
		d.a64CommitInt(dst, dReg, spilled)
		return
	case 0xbe, 0xbf: // f32/f64.reinterpret_i32/i64
		wide := code == 0xbf
		sReg := d.a64LoadIntReg(op.Args[0], 9, wide)
		dReg, spilled := d.a64DestFloatReg(dst, 0)
		d.fe.floatFromInteger(dReg, sReg, wide)
		d.a64CommitFloat(dst, dReg, spilled)
		return
	}
	wide := code >= 0x61 && code <= 0x66 || code >= 0x99 && code <= 0xa6
	norm := code
	if norm >= 0x99 {
		norm -= 14
	} else if norm >= 0x61 && norm <= 0x66 {
		norm -= 6
	}
	if norm >= 0x5b && norm <= 0x60 {
		lReg := d.a64LoadFloatReg(op.Args[0], 0, wide)
		rReg := d.a64LoadFloatReg(op.Args[1], 1, wide)
		dReg, spilled := d.a64DestIntReg(dst, 9)
		ins := uint32(0x1e202000)
		if wide {
			ins |= 1 << 22
		}
		d.a.word(ins | uint32(rReg)<<16 | uint32(lReg)<<5)
		conds := [...]uint32{0, 1, 4, 12, 9, 10}
		d.a.word(0x1a9f07e0 | (conds[norm-0x5b]^1)<<12 | uint32(dReg))
		d.a64CommitInt(dst, dReg, spilled)
		return
	}
	if norm == 0x98 { // copysign
		lReg := d.a64LoadFloatReg(op.Args[0], 0, wide)
		rReg := d.a64LoadFloatReg(op.Args[1], 1, wide)
		d.fe.floatToInteger(9, lReg, wide)
		d.fe.floatToInteger(10, rReg, wide)
		d.fe.floatSign(0x98, wide)
		dReg, spilled := d.a64DestFloatReg(dst, 0)
		d.fe.floatFromInteger(dReg, 9, wide)
		d.a64CommitFloat(dst, dReg, spilled)
		return
	}
	lReg := d.a64LoadFloatReg(op.Args[0], 0, wide)
	var rReg byte
	if norm >= 0x92 {
		rReg = d.a64LoadFloatReg(op.Args[1], 1, wide)
	}
	dReg, spilled := d.a64DestFloatReg(dst, 0)
	ins := [...]uint32{0x1e20c000, 0x1e214000, 0x1e24c000, 0x1e254000,
		0x1e25c000, 0x1e244000, 0x1e21c000, 0x1e202800, 0x1e203800,
		0x1e200800, 0x1e201800, 0x1e205800, 0x1e204800}[norm-0x8b]
	if wide {
		ins |= 1 << 22
	}
	if norm >= 0x92 {
		ins |= uint32(rReg) << 16
	}
	d.a.word(ins | uint32(lReg)<<5 | uint32(dReg))
	d.a64CommitFloat(dst, dReg, spilled)
}

func (d *directEmitter) emitConversionOpARM64(code uint32, wasmOff uint64, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	if code == 0xb6 || code == 0xbb {
		wide := code == 0xbb
		sReg := d.a64LoadFloatReg(op.Args[0], 0, !wide)
		dReg, spilled := d.a64DestFloatReg(dst, 0)
		ins := uint32(0x1e624000)
		if wide {
			ins = 0x1e22c000
		}
		d.a.word(ins | uint32(sReg)<<5 | uint32(dReg))
		d.a64CommitFloat(dst, dReg, spilled)
		return
	}
	if code >= 0xb2 && code <= 0xba {
		wide := code >= 0xb7
		variant := code - 0xb2
		if wide {
			variant = code - 0xb7
		}
		intWide := variant >= 2
		sReg := d.a64LoadIntReg(op.Args[0], 9, intWide)
		dReg, spilled := d.a64DestFloatReg(dst, 0)
		ins := uint32(0x1e220000) | uint32(sReg)<<5 | uint32(dReg)
		if intWide {
			ins |= 1 << 31
		}
		if variant&1 != 0 {
			ins |= 1 << 16
		}
		if wide {
			ins |= 1 << 22
		}
		d.a.word(ins)
		d.a64CommitFloat(dst, dReg, spilled)
		return
	}
	variant, saturating := code-0xa8, false
	if code >= 0xfc0000 {
		variant, saturating = code-0xfc0000, true
	} else if code >= 0xae {
		variant = code - 0xae + 4
	}
	floatWide, intWide, unsigned := variant&2 != 0, variant&4 != 0, variant&1 != 0
	sReg := d.a64LoadFloatReg(op.Args[0], 0, floatWide)
	dReg, spilled := d.a64DestIntReg(dst, 9)
	d.fe.truncateFloat(floatWide, intWide, unsigned, saturating, wasmOff, dReg, sReg)
	d.a64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) a64EmitCompareFlags(cmpOp ir.Operation) (code uint32, isFloat bool) {
	code = d.f.Sources[cmpOp.Source].Wasm.Op
	if code >= 0x5b && code <= 0x66 {
		wide := code >= 0x61
		lReg := d.a64LoadFloatReg(cmpOp.Args[0], 0, wide)
		rReg := d.a64LoadFloatReg(cmpOp.Args[1], 1, wide)
		ins := uint32(0x1e202000)
		if wide {
			ins |= 1 << 22
		}
		d.a.word(ins | uint32(rReg)<<16 | uint32(lReg)<<5)
		return code, true
	}
	wide := integerWide(code)
	if code == 0x45 || code == 0x50 {
		lReg := d.a64LoadIntReg(cmpOp.Args[0], 9, wide)
		d.fe.registerCompareImmediateFlags(lReg, code, 0)
		return code, false
	}
	if d.plan.isConst[cmpOp.Args[1]] {
		if _, ok := comparisonImmediate("arm64", wide, d.plan.constVal[cmpOp.Args[1]]); ok {
			lReg := d.a64LoadIntReg(cmpOp.Args[0], 9, wide)
			d.fe.registerCompareImmediateFlags(lReg, code, d.plan.constVal[cmpOp.Args[1]])
			return code, false
		}
	}
	if d.plan.isConst[cmpOp.Args[0]] {
		if swapped, ok := commutedImmediateOp(code); ok {
			if _, ok := comparisonImmediate("arm64", wide, d.plan.constVal[cmpOp.Args[0]]); ok {
				rReg := d.a64LoadIntReg(cmpOp.Args[1], 9, wide)
				d.fe.registerCompareImmediateFlags(rReg, swapped, d.plan.constVal[cmpOp.Args[0]])
				return swapped, false
			}
		}
	}
	lReg := d.a64LoadIntReg(cmpOp.Args[0], 9, wide)
	rReg := d.a64LoadIntReg(cmpOp.Args[1], 10, wide)
	d.fe.registerCompareFlags(lReg, rReg, code)
	return code, false
}

func (d *directEmitter) emitSelectARM64(bi, oi int, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	if dst.isFloat {
		if d.plan.fusedSelect[opKey(bi, oi)] {
			cmpOp := d.f.Blocks[bi].Ops[oi-1]
			cmpCode, isFloatCmp := d.a64EmitCompareFlags(cmpOp)
			lReg := d.a64LoadFloatReg(op.Args[0], 0, dst.isWide)
			rReg := d.a64LoadFloatReg(op.Args[1], 1, dst.isWide)
			dReg, spilled := d.a64DestFloatReg(dst, 0)
			var cc byte
			if isFloatCmp {
				norm := cmpCode
				if norm >= 0x61 {
					norm -= 6
				}
				cc = [...]byte{0, 1, 4, 12, 9, 10}[norm-0x5b]
			} else {
				cc = armIntegerCondition(cmpCode)
			}
			ins := uint32(0x1e200c00) | uint32(rReg)<<16 | uint32(cc)<<12 | uint32(lReg)<<5 | uint32(dReg) // fcsel d, l, r, cc
			if dst.isWide {
				ins |= 1 << 22
			}
			d.a.word(ins)
			d.a64CommitFloat(dst, dReg, spilled)
			return
		}
		lReg := d.a64LoadFloatReg(op.Args[0], 0, dst.isWide)
		rReg := d.a64LoadFloatReg(op.Args[1], 1, dst.isWide)
		cReg := d.a64LoadIntReg(op.Args[2], 9, false)
		d.fe.selectCondition(cReg)
		dReg, spilled := d.a64DestFloatReg(dst, 0)
		ins := uint32(0x1e200c00) | uint32(rReg)<<16 | 1<<12 | uint32(lReg)<<5 | uint32(dReg) // fcsel d, l, r, ne
		if dst.isWide {
			ins |= 1 << 22
		}
		d.a.word(ins)
		d.a64CommitFloat(dst, dReg, spilled)
		return
	}
	dReg, spilled := d.a64DestIntReg(dst, 9)
	if d.plan.fusedSelect[opKey(bi, oi)] {
		cmpOp := d.f.Blocks[bi].Ops[oi-1]
		cmpCode, _ := d.a64EmitCompareFlags(cmpOp)
		// Load select operands without touching NZCV flags (aconst/ldr preserve NZCV).
		lReg := d.a64LoadIntReg(op.Args[0], 9, dst.isWide)
		rReg := d.a64LoadIntReg(op.Args[1], 10, dst.isWide)
		d.fe.selectBitsCond(dReg, lReg, rReg, cmpCode)
		d.a64CommitInt(dst, dReg, spilled)
		return
	}
	lReg := d.a64LoadIntReg(op.Args[0], 9, dst.isWide)
	rReg := d.a64LoadIntReg(op.Args[1], 10, dst.isWide)
	cReg := d.a64LoadIntReg(op.Args[2], 11, false)
	d.fe.selectCondition(cReg)
	d.fe.selectBits(dReg, lReg, rReg)
	d.a64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) emitGlobalARM64(code, idx uint32, op ir.Operation) {
	off, typ, ok := directIRGlobalOffset(idx, code == 0x24, d.config)
	if !ok {
		panic("codegen: invalid direct IR global")
	}
	isFloat := typ == wasm.F32 || typ == wasm.F64
	wide := typ == wasm.I64 || typ == wasm.F64
	if valReg, pinned := d.plan.pinGlobalVal[idx]; pinned {
		if code == 0x23 {
			dst := d.plan.locs[op.Results[0]]
			if dst.kind == locNone {
				return
			}
			d.copyLocARM64(dst, valLoc{kind: locReg, isFloat: isFloat, isWide: wide, reg: valReg})
		} else {
			d.copyLocARM64(valLoc{kind: locReg, isFloat: isFloat, isWide: wide, reg: valReg}, d.valLocation(op.Args[0]))
		}
		return
	}
	a := d.a
	cellReg, hasCell := d.plan.pinGlobalCell[idx]
	if !hasCell {
		cellReg = 11
		a.word(0xf940000b | uint32(nativeabi.RuntimeDataOffset/8)<<10) // ldr x11, [x0, #RuntimeData]
		if off/8 < 4096 {
			a.word(0xf940016b | (off/8)<<10) // ldr x11, [x11, #off]
		} else {
			a.aconst(9, uint64(off), false)
			a.word(0xf869696b) // ldr x11, [x11, x9]
		}
	}
	if code == 0x23 {
		dst := d.plan.locs[op.Results[0]]
		if dst.kind == locNone {
			return
		}
		if isFloat {
			dReg, spilled := d.a64DestFloatReg(dst, 0)
			d.fe.globalRegisterMemory(dReg, cellReg, false, typ)
			d.a64CommitFloat(dst, dReg, spilled)
		} else {
			dReg, spilled := d.a64DestIntReg(dst, 9)
			if wide {
				a.word(0xf9400000 | uint32(cellReg)<<5 | uint32(dReg))
			} else {
				a.word(0xb9400000 | uint32(cellReg)<<5 | uint32(dReg))
			}
			d.a64CommitInt(dst, dReg, spilled)
		}
		return
	}
	if isFloat {
		sReg := d.a64LoadFloatReg(op.Args[0], 0, wide)
		d.fe.globalRegisterMemory(sReg, cellReg, true, typ)
	} else {
		sReg := d.a64LoadIntReg(op.Args[0], 9, wide)
		if !wide {
			a.word(0x2a0003e9 | uint32(sReg)<<16) // zero-extend i32 into x9 before 64-bit cell store
			sReg = 9
		}
		a.word(0xf9000000 | uint32(cellReg)<<5 | uint32(sReg)) // str xS, [cellReg]
	}
}

func (d *directEmitter) a64MemOp(code uint32, load bool, size uint32, reg, base, index byte, scaledOff uint32, scaledIndex bool) {
	isFloat := code == 0x2a || code == 0x2b || code == 0x38 || code == 0x39
	var ins uint32
	if isFloat {
		ins = 0xbd000000
		if size == 8 {
			ins = 0xfd000000
		}
		if load {
			ins |= 1 << 22
		}
	} else if load {
		ins = uint32(0x39400000) | uint32(bits.TrailingZeros32(size))<<30
		switch code {
		case 0x2c:
			ins = 0x39c00000 // ldrsb wD
		case 0x2e:
			ins = 0x79c00000 // ldrsh wD
		case 0x30:
			ins = 0x39800000 // ldrsb xD
		case 0x32:
			ins = 0x79800000 // ldrsh xD
		case 0x34:
			ins = 0xb9800000 // ldrsw xD
		}
	} else {
		ins = uint32(0x39000000) | uint32(bits.TrailingZeros32(size))<<30
	}
	d.markGuard()
	if index != 31 {
		// UXTW zero-extends wIndex, preserving Wasm32 wraparound semantics;
		// S=1 (0x5800) scales by log2(size) for proven non-wrapping indices.
		opt := uint32(0x4800)
		if scaledIndex {
			opt = 0x5800
		}
		d.a.word(ins&^(1<<24) | 1<<21 | uint32(index)<<16 | opt | uint32(base)<<5 | uint32(reg))
	} else {
		d.a.word(ins | scaledOff<<10 | uint32(base)<<5 | uint32(reg))
	}
}

func (d *directEmitter) emitMemoryARM64(bi, oi int, code uint32, memOff, wasmOff uint64, op ir.Operation) {
	load, size := memoryAccess(code)
	isFloat := code == 0x2a || code == 0x2b || code == 0x38 || code == 0x39
	valWide := size == 8 || code == 0x29 || (code >= 0x30 && code <= 0x35) || code == 0x37 || (code >= 0x3c && code <= 0x3e)

	var dst valLoc
	var dataReg byte
	var dataSpilled bool
	if load {
		dst = d.plan.locs[op.Results[0]]
		if isFloat {
			dataReg, dataSpilled = d.a64DestFloatReg(dst, 0)
		} else {
			dataReg, dataSpilled = d.a64DestIntReg(dst, 10)
		}
	} else {
		if isFloat {
			dataReg = d.a64LoadFloatReg(op.Args[1], 0, size == 8)
		} else if d.plan.isConst[op.Args[1]] && d.plan.constVal[op.Args[1]] == 0 {
			dataReg = 31 // wzr / xzr zero store!
		} else {
			dataReg = d.a64LoadIntReg(op.Args[1], 10, valWide)
		}
	}

	guarded := d.plan.guardedMemory && memOff <= nativeabi.GuardedMemoryMaxOffset
	if guarded {
		if ms, ok := d.plan.memScaleFolds[opKey(bi, oi)]; ok && ms.active {
			idxReg := d.a64LoadIntReg(ms.idx, 11, false)
			totalOff := memOff + ms.extraOff
			if totalOff == 0 {
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 16, idxReg, 0, true)
				d.finishGuard()
			} else if totalOff < 4096 {
				d.a.word(0x91000209 | uint32(totalOff)<<10) // add x9, x16, #totalOff (CSE'd by peepholeARM64!)
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, idxReg, 0, true)
				d.finishGuard()
			} else {
				d.a64AddImm64(9, 16, totalOff)
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, idxReg, 0, true)
				d.finishGuard()
			}
		} else if addrLoc := d.valLocation(op.Args[0]); addrLoc.kind == locConst {
			total := uint64(uint32(addrLoc.constVal)) + memOff
			if total%uint64(size) == 0 && total/uint64(size) < 4096 {
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 16, 31, uint32(total)/size, false)
				d.finishGuard()
			} else {
				d.a.aconst(9, total, true)
				d.a.word(0x8b090209) // add x9, x16, x9
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, 31, 0, false)
				d.finishGuard()
			}
		} else {
			// Load spilled address into x11 so x9 is free for base+offset and x10 is free for dataReg.
			idxReg := d.a64LoadIntReg(op.Args[0], 11, false)
			if memOff == 0 {
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 16, idxReg, 0, false)
				d.finishGuard()
			} else if d.plan.siblingMemBase[opKey(bi, oi)] && memOff%uint64(size) == 0 && memOff/uint64(size) < 4096 {
				d.a.word(0x8b204209 | uint32(idxReg)<<16) // add x9, x16, wIdx, uxtw (CSE'd by peepholeARM64!)
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, 31, uint32(memOff)/size, false)
				d.finishGuard()
			} else if memOff < 4096 {
				d.a.word(0x91000209 | uint32(memOff)<<10) // add x9, x16, #memOff
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, idxReg, 0, false)
				d.finishGuard()
			} else if memOff < 1<<24 {
				d.a.word(0x91400209 | uint32(memOff>>12)<<10)
				if lo := uint32(memOff & 4095); lo != 0 {
					d.a.word(0x91000129 | lo<<10)
				}
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, idxReg, 0, false)
				d.finishGuard()
			} else {
				d.a.word(0x8b204209 | uint32(idxReg)<<16) // add x9, x16, wIdx, uxtw
				d.fe.memoryOffsetARM64(memOff)
				d.beginGuard(wasmOff)
				d.a64MemOp(code, load, size, dataReg, 9, 31, 0, false)
				d.finishGuard()
			}
		}
	} else {
		trap := d.trapStub(wasm.TrapMemoryBounds, wasmOff)
		idxReg := d.a64LoadIntReg(op.Args[0], 9, false)
		d.fe.registerMove(9, idxReg, false) // zero-extend i32 into x9
		d.fe.memoryOffsetARM64(memOff)
		d.a.word(0x9100012b | size<<10) // add x11, x9, #size
		d.a.word(0xeb11017f)            // cmp x11, x17
		d.a.branch(trap, true, 8)       // b.hi trap
		d.a.word(0x8b090209)            // add x9, x16, x9
		d.a64MemOp(code, load, size, dataReg, 9, 31, 0, false)
	}
	if load && dst.kind != locNone {
		if isFloat {
			d.a64CommitFloat(dst, dataReg, dataSpilled)
		} else {
			d.a64CommitInt(dst, dataReg, dataSpilled)
		}
	}
}

func (d *directEmitter) emitMemorySizeARM64(dstVal ir.Value) {
	dst := d.plan.locs[dstVal]
	if dst.kind == locNone {
		return
	}
	dReg, spilled := d.a64DestIntReg(dst, 9)
	d.a.word(0xd350fe20 | uint32(dReg)) // lsr xD, x17, #16
	d.a64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) emitIfBranchARM64(bi int, condVal ir.Value, targetLabel int, nonzero bool) {
	if d.plan.fusedIfCond[bi] {
		blk := &d.f.Blocks[bi]
		cmpOp := blk.Ops[len(blk.Ops)-1]
		code := d.f.Sources[cmpOp.Source].Wasm.Op
		if code == 0x45 || code == 0x50 {
			lReg := d.a64LoadIntReg(cmpOp.Args[0], 9, code == 0x50)
			// eqz is nonzero iff lReg == 0!
			d.a.compareBranch(targetLabel, lReg, code == 0x50, !nonzero)
			return
		}
		cmpCode, isFloat := d.a64EmitCompareFlags(cmpOp)
		var cc byte
		if isFloat {
			norm := cmpCode
			if norm >= 0x61 {
				norm -= 6
			}
			cc = [...]byte{0, 1, 4, 12, 9, 10}[norm-0x5b]
		} else {
			cc = armIntegerCondition(cmpCode)
		}
		if !nonzero {
			cc ^= 1
		}
		d.a.branch(targetLabel, true, cc)
		return
	}
	cReg := d.a64LoadIntReg(condVal, 9, false)
	d.a.compareBranch(targetLabel, cReg, false, nonzero)
}

func (d *directEmitter) emitTableDispatchARM64(idxVal ir.Value, targets []int) {
	cReg := d.a64LoadIntReg(idxVal, 9, false)
	d.fe.registerMove(9, cReg, false) // zero-extend into x9
	last := uint64(len(targets) - 1)
	d.a.aconst(10, last, false)
	d.a.word(0x6b0a013f) // cmp w9, w10
	d.a.word(0x1a8a3129) // csel w9, w9, w10, lo (unsigned < last -> w9, else last)
	d.a.dispatch(targets)
}

func (d *directEmitter) a64MoveCallArgs(args []ir.Value, sigParams []wasm.ValueType) {
	intArgs := directIRIntArgRegs("arm64")
	fpArgs := directIRFPArgRegs("arm64")
	var dsts, srcs []valLoc
	iA, fA := 0, 0
	for i, arg := range args {
		typ := sigParams[i]
		src := d.valLocation(arg)
		var dst valLoc
		if typ == wasm.F32 || typ == wasm.F64 {
			dst = valLoc{kind: locReg, isFloat: true, isWide: typ == wasm.F64, reg: fpArgs[fA]}
			fA++
		} else {
			dst = valLoc{kind: locReg, isWide: typ == wasm.I64, reg: intArgs[iA]}
			iA++
		}
		dsts = append(dsts, dst)
		srcs = append(srcs, src)
	}
	if len(dsts) != 0 {
		d.emitParallelLocMoves(dsts, srcs)
	}
}

func (d *directEmitter) a64MoveCallResults(results []ir.Value, sigResults []wasm.ValueType) {
	intRets := directIRIntRetRegs("arm64")
	fpRets := directIRFPRetRegs("arm64")
	var dsts, srcs []valLoc
	iR, fR := 0, 0
	for i, res := range results {
		typ := sigResults[i]
		var src valLoc
		if typ == wasm.F32 || typ == wasm.F64 {
			src = valLoc{kind: locReg, isFloat: true, isWide: typ == wasm.F64, reg: fpRets[fR]}
			fR++
		} else {
			src = valLoc{kind: locReg, isWide: typ == wasm.I64, reg: intRets[iR]}
			iR++
		}
		dst := d.plan.locs[res]
		if dst.kind == locNone {
			continue
		}
		dsts = append(dsts, dst)
		srcs = append(srcs, src)
	}
	if len(dsts) != 0 {
		d.emitParallelLocMoves(dsts, srcs)
	}
}

func (d *directEmitter) a64ReloadMemoryAfterCall() {
	if !d.plan.usesMemory {
		return
	}
	if !d.config.PinMemoryBase {
		d.a.word(0xf9400010 | uint32(nativeabi.MemoryBaseOffset/8)<<10) // ldr x16, [x0, #MemoryBase]
	}
	if d.plan.usesMemoryLength {
		d.a.word(0xf9400011 | uint32(nativeabi.MemorySizeOffset/8)<<10) // ldr x17, [x0, #MemorySize]
	}
}

func (d *directEmitter) emitDirectCallARM64(target uint32, op ir.Operation, tail bool) {
	a := d.a
	info := d.config.DirectIRCallees[target]
	calleeBytes := uint64(info.CanonicalSlots) * 16
	if tail {
		selfBytes := uint64(d.config.DirectIRCanonicalSlots) * 16
		if calleeBytes > selfBytes {
			delta := calleeBytes - selfBytes
			d.a64AddImm64(10, 28, delta)
			a.word(0xf940000b | uint32(nativeabi.ResultHiOffset/8)<<10) // ldr x11, [x0, #ResultHi]
			a.word(0xeb0b015f)                                          // cmp x10, x11
			a.branch(d.slotOvf, true, 8)                                // b.hi slotOvf
			a.word(0xaa0a03fc)                                          // mov x28, x10
		} else if selfBytes > calleeBytes {
			d.a64SubImm64(28, 28, selfBytes-calleeBytes)
		}
		d.a64MoveCallArgs(op.Args, info.Signature.Params)
		d.emitEpilogueARM64(false)
		lbl := a.label()
		a.mark(lbl)
		a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.start})
		a.word(0x14000000) // b target.DirectCallEntry
		d.directRelocs = append(d.directRelocs, linkedRelocation{label: lbl, target: target})
		return
	}

	// Non-tail direct call: check logical depth + slot quotas before call
	// (omitted for leaf calls when selectUnmeteredEntry prechecked depth+1 & leaf slots).
	if info.IsLeaf && d.config.DirectIRLeafQuotaPrechecked {
		d.hasPrecheckedLeafCalls = true
		if info.CanonicalSlots > d.maxLeafInlineSlots {
			d.maxLeafInlineSlots = info.CanonicalSlots
		}
	} else {
		var maxDepthReg, maxSlotsReg byte
		if d.plan.pinLimitsReady {
			maxDepthReg, maxSlotsReg = d.plan.pinMaxDepth, d.plan.pinMaxSlots
		} else {
			a.word(0xa9402c0a | uint32(nativeabi.ResultLoOffset/8)<<15) // ldp x10, x11, [x0, #ResultLo]
			maxDepthReg, maxSlotsReg = 10, 11
		}
		a.word(0xeb00037f | uint32(maxDepthReg)<<16) // cmp x27, xMaxDepth
		a.branch(d.overflow, true, 2)                // b.hs overflow (depth+1 > maxDepth iff depth >= maxDepth)
		d.a64AddImm64(9, 28, calleeBytes)
		a.word(0xeb00013f | uint32(maxSlotsReg)<<16) // cmp x9, xMaxSlots
		a.branch(d.slotOvf, true, 8)                 // b.hi slotOvf

		if !info.IsLeaf {
			if !d.config.DirectIRNoTailCalls {
				d.a64StoreSpill(28, d.plan.usedSaveOff, false, true)
			}
			a.word(0x9100077b) // add x27, x27, #1
			a.word(0xaa0903fc) // mov x28, x9
		}
	}
	d.a64MoveCallArgs(op.Args, info.Signature.Params)
	lbl := a.label()
	a.mark(lbl)
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.start})
	a.word(0x94000000) // bl target.DirectCallEntry
	d.directRelocs = append(d.directRelocs, linkedRelocation{label: lbl, target: target})
	if !info.IsLeaf {
		a.word(0xd100077b) // sub x27, x27, #1
		if d.config.DirectIRNoTailCalls {
			d.a64SubImm64(28, 28, calleeBytes)
		} else {
			d.a64LoadSpill(28, d.plan.usedSaveOff, false, true)
		}
	}
	d.a64ReloadMemoryAfterCall()
	d.a64MoveCallResults(op.Results, info.Signature.Results)
}

func (d *directEmitter) emitIndirectCallARM64(typeIdx uint32, wasmOff uint64, op ir.Operation) {
	a := d.a
	count := uint32(len(d.config.LinkedSignatures))
	first := d.config.FunctionCount - count
	tableOff, valid := nativeabi.TablePairOffset(d.config.FunctionCount, 0)
	if !valid {
		panic("codegen: invalid direct IR table 0 offset")
	}
	boundsTrap := d.trapStub(wasm.TrapTableBounds, wasmOff)
	uninitTrap := d.trapStub(wasm.TrapUninitializedElement, wasmOff)
	typeTrap := d.trapStub(wasm.TrapIndirectCallType, wasmOff)

	// Load table index (last op arg).
	idxVal := op.Args[len(op.Args)-1]
	idxReg := d.a64LoadIntReg(idxVal, 9, false)

	if d.plan.pinIndirectReady {
		// Compare xTableLen against zero-extended wIdx; trap if xTableLen <= uxtw(wIdx).
		a.word(0xeb20401f | uint32(idxReg)<<16 | uint32(d.plan.pinTableLen)<<5)  // subs xzr, xTableLen, wIdx, uxtw
		a.branch(boundsTrap, true, 9)                                            // b.ls boundsTrap
		a.word(0xf8605809 | uint32(idxReg)<<16 | uint32(d.plan.pinTableBase)<<5) // ldr x9, [xTableBase, wIdx, uxtw #3]
		a.compareBranch(uninitTrap, 9, true, false)
		a.word(0xcb00012e | uint32(d.plan.pinRTFirst)<<16) // sub x14, x9, xRTFirst
		if count <= 4095 {
			a.word(0xf10001df | count<<10) // cmp x14, #count
		} else {
			a.aconst(10, uint64(count), true)
			a.word(0xeb0a01df) // cmp x14, x10
		}
		a.branch(typeTrap, true, 2) // b.hs typeTrap
		if !d.config.DirectIRContiguousFuncIDs {
			if d.plan.pinRTBaseReady {
				a.word(0xf86e780a | uint32(d.plan.pinRTBase)<<5) // ldr x10, [xRTBase, x14, lsl #3]
			} else {
				a.word(0xf940000b | uint32(nativeabi.RuntimeDataOffset/8)<<10)
				if first != 0 {
					d.a64AddImm64(10, 14, uint64(first))
					a.word(0xf86a796a)
				} else {
					a.word(0xf86e796a)
				}
			}
			a.word(0xeb09015f)          // cmp x10, x9
			a.branch(typeTrap, true, 1) // b.ne typeTrap
		}
		// 16-byte rows: rowPtr (x14) = xDispatch + x14<<4.
		a.word(0x8b0e100e | uint32(d.plan.pinDispatch)<<5) // add x14, xDispatch, x14, lsl #4
	} else {
		d.fe.registerMove(9, idxReg, false)
		// Load RuntimeData into x11.
		a.word(0xf940000b | uint32(nativeabi.RuntimeDataOffset/8)<<10) // ldr x11, [x0, #RuntimeData]
		if tableOff%8 == 0 && tableOff <= 504 {
			a.word(0xa940396a | (tableOff/8)<<15) // ldp x10, x14, [x11, #tableOff]
		} else {
			a.aconst(14, uint64(tableOff), false)
			a.word(0x8b0e016e) // add x14, x11, x14
			a.word(0xa94039ca) // ldp x10, x14, [x14]
		}
		a.word(0xeb0a013f)            // cmp x9, x10
		a.branch(boundsTrap, true, 2) // b.hs boundsTrap
		a.word(0xf86979c9)            // ldr x9, [x14, x9, lsl #3] (funcref)
		a.compareBranch(uninitTrap, 9, true, false)

		if firstOff := first * 8; firstOff/8 < 4096 {
			a.word(0xf940016a | (firstOff/8)<<10) // ldr x10, [x11, #first*8]
		} else {
			a.aconst(10, uint64(firstOff), false)
			a.word(0xf86a696a) // ldr x10, [x11, x10]
		}
		a.word(0xcb0a012e) // sub x14, x9, x10 (delta in x14)
		if count <= 4095 {
			a.word(0xf10001df | count<<10)
		} else {
			a.aconst(10, uint64(count), true)
			a.word(0xeb0a01df)
		}
		a.branch(typeTrap, true, 2) // b.hs typeTrap
		if first != 0 {
			d.a64AddImm64(10, 14, uint64(first))
			a.word(0xf86a796a) // ldr x10, [x11, x10, lsl #3]
		} else {
			a.word(0xf86e796a) // ldr x10, [x11, x14, lsl #3]
		}
		a.word(0xeb09015f)          // cmp x10, x9
		a.branch(typeTrap, true, 1) // b.ne typeTrap

		a.word(0xaa0e03eb) // mov x11, x14
		lbl := a.label()
		a.mark(lbl)
		d.dispatchRelocs = append(d.dispatchRelocs, lbl)
		a.word(0x1000000a) // adr x10, .
		a.word(0x5280000e) // movz w14, #0
		a.word(0x72a0000e) // movk w14, #0, lsl #16
		a.word(0x8b0e014a) // add x10, x10, x14
		a.word(0x8b0b114e) // add x14, x10, x11, lsl #4
	}

	allLeaf := int(typeIdx) < len(d.config.DirectIRIndirectAllLeaf) && d.config.DirectIRIndirectAllLeaf[typeIdx]
	precheckedLeaf := allLeaf && d.config.DirectIRLeafQuotaPrechecked
	if precheckedLeaf {
		a.word(0xb94001c9) // ldr w9, [x14] (sig only)
	} else {
		// Single 64-bit load fetches BOTH sig (low 32 bits, w9) and slotBytes (high 32 bits, x9>>32)!
		a.word(0xf94001c9) // ldr x9, [x14]
	}
	typeLabel := d.config.LinkedTypeLabels[typeIdx]
	if typeLabel <= 4095 {
		a.word(0x7100013f | typeLabel<<10) // cmp w9, #typeLabel
	} else {
		a.aconst(10, uint64(typeLabel), false)
		a.word(0x6b0a013f) // cmp w9, w10
	}
	a.branch(typeTrap, true, 1) // b.ne typeTrap

	if precheckedLeaf {
		d.hasPrecheckedLeafCalls = true
		for i, sig := range d.config.LinkedSignatures {
			if sig == typeLabel {
				fnIdx := first + uint32(i)
				if info, ok := d.config.DirectIRCallees[fnIdx]; ok && info.CanonicalSlots > d.maxLeafInlineSlots {
					d.maxLeafInlineSlots = info.CanonicalSlots
				}
			}
		}
	} else {
		var maxDepthReg, maxSlotsReg byte
		if d.plan.pinLimitsReady {
			maxDepthReg, maxSlotsReg = d.plan.pinMaxDepth, d.plan.pinMaxSlots
		} else {
			a.word(0xa9402c0a | uint32(nativeabi.ResultLoOffset/8)<<15) // ldp x10, x11, [x0, #ResultLo]
			maxDepthReg, maxSlotsReg = 10, 11
		}
		a.word(0xeb00037f | uint32(maxDepthReg)<<16) // cmp x27, xMaxDepth
		a.branch(d.overflow, true, 2)                // b.hs overflow
		a.word(0x8b498389)                           // add x9, x28, x9, lsr #32 (used + calleeSlotBytes)
		a.word(0xeb00013f | uint32(maxSlotsReg)<<16) // cmp x9, xMaxSlots
		a.branch(d.slotOvf, true, 8)                 // b.hi slotOvf

		if !allLeaf {
			d.a64StoreSpill(28, d.plan.usedSaveOff, false, true)
			a.word(0x9100077b) // add x27, x27, #1
			a.word(0xaa0903fc) // mov x28, x9
		}
	}
	a.word(0x910021ce) // add x14, x14, #8

	// Move call args (op.Args[:len-1]) according to their IR value types.
	callArgs := op.Args[:len(op.Args)-1]
	argTypes := make([]wasm.ValueType, len(callArgs))
	for i, arg := range callArgs {
		argTypes[i] = d.f.Values[arg]
	}
	resTypes := make([]wasm.ValueType, len(op.Results))
	for i, res := range op.Results {
		resTypes[i] = d.f.Values[res]
	}
	d.a64MoveCallArgs(callArgs, argTypes)
	a.word(0xd63f01c0) // blr x14
	if !allLeaf {
		a.word(0xd100077b) // sub x27, x27, #1
		d.a64LoadSpill(28, d.plan.usedSaveOff, false, true)
	}
	d.a64ReloadMemoryAfterCall()
	d.a64MoveCallResults(op.Results, resTypes)
}

func (d *directEmitter) a64UnwindToWrap() {
	// nativeabi.Wrap saved 208 bytes below x29 (x19..x28 + q8..q15).
	d.a.word(0xd10343bf) // sub sp, x29, #208
}

func (d *directEmitter) emitTrapReturnARM64(code wasm.TrapCode, source uint64) {
	d.emitFlushPinnedGlobals()
	d.a64UnwindToWrap()
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.SourceOffset, source)
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(code))
	d.a.word(0x52800000 | uint32(nativeabi.Trap)<<5)
	d.a.branch(d.exit, false, 0)
}

func (d *directEmitter) emitGuardTrapReturnARM64() {
	d.emitFlushPinnedGlobals()
	d.a64UnwindToWrap()
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(wasm.TrapMemoryBounds))
	d.a.word(0x52800000 | uint32(nativeabi.Trap)<<5)
	d.a.branch(d.exit, false, 0)
}

func (d *directEmitter) emitAbortReturnARM64(status nativeabi.Exit, payload uint64, fence bool) {
	if fence {
		d.a.word(0xd50339bf) // dmb ishld
	}
	d.emitFlushPinnedGlobals()
	d.a64UnwindToWrap()
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, payload)
	d.a.word(0x52800000 | uint32(status)<<5)
	d.a.branch(d.exit, false, 0)
}

func (d *directEmitter) emitBadReturnARM64() {
	d.a64UnwindToWrap()
	d.a.word(0x52800000 | uint32(nativeabi.BadState)<<5)
	d.a.branch(d.exit, false, 0)
}

var _ = math.MaxInt32
