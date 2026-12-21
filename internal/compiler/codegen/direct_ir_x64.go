package codegen

import (
	"math"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func (d *directEmitter) x64RspDisp(regField byte, off uint32) {
	a := d.a
	if off == 0 {
		a.bytes((regField&7)<<3|4, 0x24)
	} else if off <= 127 {
		a.bytes(0x40|(regField&7)<<3|4, 0x24, byte(off))
	} else {
		a.bytes(0x80|(regField&7)<<3|4, 0x24)
		a.word(off)
	}
}

func (d *directEmitter) x64LoadSpill(reg byte, off uint32, isFloat, wide bool) {
	a := d.a
	if isFloat {
		prefix := byte(0xf3)
		if wide {
			prefix = 0xf2
		}
		a.bytes(prefix)
		if reg >= 8 {
			a.bytes(0x44)
		}
		a.bytes(0x0f, 0x10)
		d.x64RspDisp(reg, off)
		return
	}
	rex := byte(0x40) | (reg>>3)<<2
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		a.bytes(rex)
	}
	a.bytes(0x8b)
	d.x64RspDisp(reg, off)
}

func (d *directEmitter) x64StoreSpill(reg byte, off uint32, isFloat, wide bool) {
	a := d.a
	if isFloat {
		prefix := byte(0xf3)
		if wide {
			prefix = 0xf2
		}
		a.bytes(prefix)
		if reg >= 8 {
			a.bytes(0x44)
		}
		a.bytes(0x0f, 0x11)
		d.x64RspDisp(reg, off)
		return
	}
	rex := byte(0x40) | (reg>>3)<<2
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		a.bytes(rex)
	}
	a.bytes(0x89)
	d.x64RspDisp(reg, off)
}

func (d *directEmitter) x64LoadRdi(reg byte, off uintptr) {
	a := d.a
	a.bytes(0x48|(reg>>3)<<2, 0x8b, 0x87|(reg&7)<<3)
	a.word(uint32(off))
}

func (d *directEmitter) x64StoreRdi(reg byte, off uintptr) {
	a := d.a
	a.bytes(0x48|(reg>>3)<<2, 0x89, 0x87|(reg&7)<<3)
	a.word(uint32(off))
}

func (d *directEmitter) emitPrologueAMD64() {
	a := d.a
	if d.plan.totalStack != 0 {
		if d.plan.totalStack <= 127 {
			a.bytes(0x48, 0x83, 0xec, byte(d.plan.totalStack))
		} else {
			a.bytes(0x48, 0x81, 0xec)
			a.word(d.plan.totalStack)
		}
	}
	off := d.plan.gprSaveOff
	for _, r := range d.plan.savedGPRs {
		d.x64StoreSpill(r, off, false, true)
		off += 8
	}
}

func (d *directEmitter) emitEpilogueAMD64(ret bool) {
	a := d.a
	off := d.plan.gprSaveOff
	for _, r := range d.plan.savedGPRs {
		d.x64LoadSpill(r, off, false, true)
		off += 8
	}
	if d.plan.totalStack != 0 {
		if d.plan.totalStack <= 127 {
			a.bytes(0x48, 0x83, 0xc4, byte(d.plan.totalStack))
		} else {
			a.bytes(0x48, 0x81, 0xc4)
			a.word(d.plan.totalStack)
		}
	}
	if ret {
		a.bytes(0xc3) // ret
	}
}

func (d *directEmitter) x64LoadArenaParam(i int) {
	a := d.a
	loc := d.plan.paramRegs[i]
	off := uint32(i) * 16
	if loc.isFloat {
		prefix := byte(0xf3)
		if loc.isWide {
			prefix = 0xf2
		}
		a.bytes(prefix)
		if loc.reg >= 8 {
			a.bytes(0x44)
		}
		a.bytes(0x0f, 0x10, 0x86|(loc.reg&7)<<3)
		a.word(off)
		return
	}
	rex := byte(0x40) | (loc.reg>>3)<<2
	if loc.isWide {
		rex |= 8
	}
	if rex != 0x40 {
		a.bytes(rex)
	}
	a.bytes(0x8b, 0x86|(loc.reg&7)<<3)
	a.word(off)
}

func (d *directEmitter) x64StoreArenaResult(slotIdx uint32, reg byte, isFloat, wide bool) {
	a := d.a
	off := slotIdx * 16
	if isFloat {
		if !wide {
			// Zero full 64-bit low word first so upper 32 bits are canonical zero.
			a.bytes(0x48, 0xc7, 0x86)
			a.word(off)
			a.word(0)
		}
		prefix := byte(0xf3)
		if wide {
			prefix = 0xf2
		}
		a.bytes(prefix)
		if reg >= 8 {
			a.bytes(0x44)
		}
		a.bytes(0x0f, 0x11, 0x86|(reg&7)<<3)
		a.word(off)
	} else {
		if !wide {
			// Canonicalize i32 zero-extension before 64-bit store.
			d.fe.registerMove(reg, reg, false)
		}
		a.bytes(0x48|(reg>>3)<<2, 0x89, 0x86|(reg&7)<<3)
		a.word(off)
	}
	// Zero high word [rsi + off + 8].
	a.bytes(0x48, 0xc7, 0x86)
	a.word(off + 8)
	a.word(0)
}

func (d *directEmitter) x64EnsureLimits() {
	a := d.a
	have := a.label()
	d.x64LoadRdi(0, nativeabi.ResultLoOffset)
	a.bytes(0x48, 0x85, 0xc0) // test rax, rax
	a.branch(have, true, 5)   // jne have
	d.x64LoadRdi(0, nativeabi.MaxDepthOffset)
	d.x64StoreRdi(0, nativeabi.ResultLoOffset)
	d.x64LoadRdi(0, nativeabi.CapacityOffset)
	d.x64StoreRdi(0, nativeabi.ResultHiOffset)
	a.mark(have)
}

func (d *directEmitter) emitEntriesAMD64() {
	a := d.a
	a.mark(d.start)
	retPC, retSlots := d.canonicalReturnInfo()
	intRets := directIRIntRetRegs("amd64")
	fpRets := directIRFPRetRegs("amd64")

	// 1. Ordinary C-ABI entry (offset 0 of body).
	d.x64LoadRdi(0, 0) // VersionOffset == 0
	a.bytes(0x48, 0x83, 0xf8, byte(nativeabi.ABIVersion))
	a.branch(d.bad, true, 5) // jne bad
	d.x64LoadRdi(0, nativeabi.ContinuationOffset)
	a.bytes(0x48, 0x85, 0xc0)
	a.branch(d.bad, true, 5) // jne bad
	d.x64LoadRdi(0, nativeabi.PayloadOffset+24)
	a.bytes(0x48, 0x85, 0xc0)
	a.branch(d.bad, true, 5)               // jne bad (must be unmetered)
	d.x64LoadRdi(6, nativeabi.ArenaOffset) // rsi = Arena
	a.bytes(0x48, 0x85, 0xf6)
	a.branch(d.bad, true, 4)              // je bad
	d.x64LoadRdi(0, nativeabi.UsedOffset) // rax = Used
	a.bytes(0x48, 0xa9, 15, 0, 0, 0)      // test rax, 15
	a.branch(d.bad, true, 5)              // jne bad
	a.bytes(0x48, 0x89, 0xc1)             // mov rcx, rax
	a.xconst(2, d.frameArenaMinBytes())
	a.bytes(0x48, 0x01, 0xd1) // add rcx, rdx
	a.branch(d.bad, true, 2)  // jb bad (carry = overflow)
	d.x64LoadRdi(2, nativeabi.CapacityOffset)
	a.bytes(0x48, 0x39, 0xd1) // cmp rcx, rdx
	a.branch(d.bad, true, 7)  // ja bad
	a.bytes(0x48, 0x01, 0xc6) // add rsi, rax (rsi = Arena + Used)
	d.x64LoadRdi(0, nativeabi.DepthOffset)
	a.bytes(0x48, 0x85, 0xc0)
	a.branch(d.bad, true, 4) // je bad
	d.x64LoadRdi(1, nativeabi.MaxDepthOffset)
	a.bytes(0x48, 0x39, 0xc8) // cmp rax, rcx
	a.branch(d.bad, true, 7)  // ja bad

	if d.plan.usesMemory {
		d.x64LoadRdi(10, nativeabi.MemoryBaseOffset) // r10 = MemoryBase
		a.bytes(0x4d, 0x85, 0xd2)                    // test r10, r10
		a.branch(d.bad, true, 4)
		if d.plan.usesMemoryLength || d.config.MemoryMinimumPages != 0 {
			d.x64LoadRdi(11, nativeabi.MemorySizeOffset) // r11 = MemorySize
			if d.config.MemoryMinimumPages != 0 {
				a.xconst(0, uint64(d.config.MemoryMinimumPages)*65536)
				a.bytes(0x49, 0x39, 0xc3) // cmp r11, rax
				a.branch(d.bad, true, 2)  // jb bad
			}
		}
	}
	if d.plan.usesGlobals || d.plan.usesIndirect || d.config.LinkedCallees != nil {
		d.x64LoadRdi(0, nativeabi.RuntimeDataOffset)
		a.bytes(0x48, 0x85, 0xc0)
		a.branch(d.bad, true, 4)
	}
	if d.plan.hasCalls || d.plan.hasTailCall {
		d.x64EnsureLimits()
		// RootMapOffset = curDepth, BudgetOffset = curUsed (Used + selfCanonicalSlots*16).
		d.x64LoadRdi(0, nativeabi.DepthOffset)
		d.x64StoreRdi(0, nativeabi.RootMapOffset)
		d.x64LoadRdi(0, nativeabi.UsedOffset)
		if selfBytes := uint64(d.config.DirectIRCanonicalSlots) * 16; selfBytes != 0 {
			a.xconst(1, selfBytes)
			a.bytes(0x48, 0x01, 0xc8) // add rax, rcx
		}
		d.x64StoreRdi(0, nativeabi.BudgetOffset)
	}

	for i := range d.f.Signature.Params {
		d.x64LoadArenaParam(i)
	}
	a.bytes(0xe8) // call directEntry
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.directEntry})
	a.word(0)

	iR, fR := 0, 0
	for i, typ := range d.f.Signature.Results {
		if typ == wasm.F32 || typ == wasm.F64 {
			d.x64StoreArenaResult(uint32(retSlots[i]), fpRets[fR], true, typ == wasm.F64)
			fR++
		} else {
			d.x64StoreArenaResult(uint32(retSlots[i]), intRets[iR], false, typ == wasm.I64)
			iR++
		}
	}
	if d.plan.hasCalls || d.plan.hasTailCall {
		a.xconst(0, 0)
		d.x64StoreRdi(0, nativeabi.RootMapOffset)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(retPC))
	d.fe.contextConst(nativeabi.ContinuationOffset, uint64(retPC))
	a.bytes(0xb8)
	a.word(uint32(nativeabi.Return))
	a.branch(d.exit, false, 0)

	// 2. LinkedEntry adapter for slots callers on AMD64 (jmp target.LinkedEntry).
	a.mark(d.linkedEntry)
	if d.plan.usesMemory {
		d.x64LoadRdi(10, nativeabi.MemoryBaseOffset)
		if d.plan.usesMemoryLength {
			d.x64LoadRdi(11, nativeabi.MemorySizeOffset)
		}
	}
	if d.plan.hasCalls || d.plan.hasTailCall {
		d.x64EnsureLimits()
		if d.config.NativeFrameRegisters {
			// r14 = callDepth, r15 = callUsed in slots's NativeFrameRegisters convention.
			d.x64StoreRdi(14, nativeabi.RootMapOffset)
			a.bytes(0x4c, 0x89, 0xf8) // mov rax, r15
		} else {
			d.x64LoadRdi(0, nativeabi.DepthOffset)
			d.x64StoreRdi(0, nativeabi.RootMapOffset)
			d.x64LoadRdi(0, nativeabi.UsedOffset)
		}
		if selfBytes := uint64(d.config.DirectIRCanonicalSlots) * 16; selfBytes != 0 {
			a.xconst(1, selfBytes)
			a.bytes(0x48, 0x01, 0xc8)
		}
		d.x64StoreRdi(0, nativeabi.BudgetOffset)
	}
	for i := range d.f.Signature.Params {
		d.x64LoadArenaParam(i)
	}
	a.bytes(0xe8) // call directEntry
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.directEntry})
	a.word(0)

	// Store all results into child frame [rsi + retSlots[i]*16].
	iR, fR = 0, 0
	for i, typ := range d.f.Signature.Results {
		if typ == wasm.F32 || typ == wasm.F64 {
			d.x64StoreArenaResult(uint32(retSlots[i]), fpRets[fR], true, typ == wasm.F64)
			fR++
		} else {
			d.x64StoreArenaResult(uint32(retSlots[i]), intRets[iR], false, typ == wasm.I64)
			iR++
		}
	}
	if d.plan.hasCalls || d.plan.hasTailCall {
		a.xconst(0, 0)
		d.x64StoreRdi(0, nativeabi.RootMapOffset)
	}

	fallback := a.label()
	d.fe.callLoad(2, d.fe.callContext(), uint32(nativeabi.CallViewOffset))
	d.fe.callBranchZero(2, fallback, false)
	if d.config.NativeFrameRegisters {
		d.fe.callBranchZero(callTop, fallback, false)
	} else {
		d.fe.callTopLoad(0)
		d.fe.callBranchZero(0, fallback, false)
	}
	d.fe.callMeta(true, true) // r8 = parent CallRecord
	d.fe.callLoad(4, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallUsedOffset))
	d.fe.callLoad(0, d.fe.callContext(), uint32(nativeabi.ArenaOffset))
	d.fe.callAdd(4, 4, 0) // r9 = parentFrame
	if nRes := uint32(len(d.f.Signature.Results)); nRes != 0 {
		// Copy results to parent frame via destination slot list before CallResumeOffset.
		d.fe.callDestinations(nRes) // rbx (callReg(7)) = destList (note: rbx is caller-saved in slots return!).
		// Actually preserve rbx on stack? No, slots caller reloads everything at resume!
		for i := uint32(0); i < nRes; i++ {
			// mov eax, [rbx + i*4]; shl rax, 4; add rax, r9
			a.bytes(0x8b, 0x83)
			a.word(i * 4)
			a.bytes(0x48, 0xc1, 0xe0, 4)
			a.bytes(0x4c, 0x01, 0xc8) // add rax, r9
			// Load 64-bit lo word from [rsi + retSlots[i]*16] into rcx, store [rax], zero [rax+8].
			a.bytes(0x48, 0x8b, 0x8e)
			a.word(uint32(retSlots[i]) * 16)
			a.bytes(0x48, 0x89, 0x08)                // mov [rax], rcx
			a.bytes(0x48, 0xc7, 0x40, 8, 0, 0, 0, 0) // mov qword [rax+8], 0
		}
		// If single integer result, rcx (callReg(1)) already holds the low word!
	}
	if d.config.NativeFunction == 0 {
		d.fe.callMemory(0, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
		d.fe.callStore(0, d.fe.callContext(), uint32(nativeabi.FunctionOffset))
	}
	d.fe.callPopState()
	if d.config.NativeFrameRegisters {
		d.fe.callAdvance(callTop, -1)
	} else {
		d.fe.callLoad(2, d.fe.callContext(), uint32(nativeabi.CallViewOffset))
		d.fe.callTopLoad(0)
		d.fe.callAdvance(0, -1)
		d.fe.callStore(0, d.fe.callReg(2), nativeabi.CallTopOffset)
	}
	d.fe.callLoad(0, d.fe.callReg(3), d.fe.callRecordOffset(nativeabi.CallResumeOffset))
	d.fe.callJump(0)

	a.mark(fallback)
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(retPC))
	d.fe.contextConst(nativeabi.ContinuationOffset, uint64(retPC))
	a.bytes(0xb8)
	a.word(uint32(nativeabi.Return))
	a.branch(d.exit, false, 0)

	// 3. DirectCallEntry (register ABI, falls straight through into Block 0).
	a.mark(d.directEntry)
	d.emitPrologueAMD64()
	if d.plan.usesMemory {
		d.x64LoadRdi(10, nativeabi.MemoryBaseOffset)
		if d.plan.usesMemoryLength {
			d.x64LoadRdi(11, nativeabi.MemorySizeOffset)
		}
	}
	if !d.plan.hasLocalFallback {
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
			d.x64StoreSpill(pLoc.reg, d.plan.localBytesOff+uint32(i)*8, pLoc.isFloat, pLoc.isWide)
		}
		if len(d.f.Locals) > len(d.f.Signature.Params) {
			a.xconst(0, 0)
			for i := len(d.f.Signature.Params); i < len(d.f.Locals); i++ {
				d.x64StoreSpill(0, d.plan.localBytesOff+uint32(i)*8, false, true)
			}
		}
	}
	d.emitPinnedInitAMD64()
}

func (d *directEmitter) emitPinnedInitAMD64() {
	a := d.a
	if len(d.plan.pinnedGlobals) != 0 {
		d.x64LoadRdi(2, nativeabi.RuntimeDataOffset) // rdx = RuntimeData
		for _, pg := range d.plan.pinnedGlobals {
			off, typ, ok := directIRGlobalOffset(pg.index, pg.mutable, d.config)
			if !ok {
				panic("codegen: invalid direct IR pinned global")
			}
			cellReg := byte(0)
			if !pg.byValue {
				cellReg = pg.reg
			}
			a.bytes(0x48|(cellReg>>3)<<2, 0x8b, 0x82|(cellReg&7)<<3) // mov cellReg, [rdx + off]
			a.word(off)
			if pg.byValue {
				if pg.isFloat {
					d.fe.globalRegisterMemory(pg.reg, cellReg, false, typ)
				} else if pg.wide {
					d.fe.globalRegisterMemory(pg.reg, cellReg, false, typ)
				} else {
					if pg.reg >= 8 {
						a.bytes(0x44)
					}
					a.bytes(0x8b, (pg.reg&7)<<3|0) // mov r32d, [rax]
				}
			}
		}
	}
	for _, pc := range d.plan.pinnedConsts {
		if pc.isFloat {
			d.emitFloatConstAMD64(valLoc{kind: locReg, isFloat: true, isWide: pc.isWide, reg: pc.reg}, pc.bits, pc.isWide)
		} else {
			a.xconst(pc.reg, pc.bits)
		}
	}
}

func (d *directEmitter) emitFlushPinnedGlobalsAMD64() {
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
			d.x64LoadRdi(2, nativeabi.RuntimeDataOffset) // rdx = RuntimeData
			loadedRT = true
		}
		a.bytes(0x48, 0x8b, 0x8a) // mov rcx, [rdx + off]
		a.word(off)
		if pg.isFloat {
			d.fe.globalRegisterMemory(pg.reg, 1, true, typ)
		} else {
			sReg := pg.reg
			if !pg.wide {
				d.fe.registerMove(0, sReg, false)
				sReg = 0
			}
			d.fe.globalRegisterMemory(sReg, 1, true, wasm.I64)
		}
	}
}

func (d *directEmitter) emitStickyPollAMD64() {
	d.a.bytes(0x48, 0x83, 0xbf) // cmp qword [rdi + ControlOffset], 0
	d.a.word(uint32(nativeabi.ControlOffset))
	d.a.bytes(0)
	d.a.branch(d.poll, true, 5) // jne poll
}

func (d *directEmitter) copyLocAMD64(dst, src valLoc) {
	a := d.a
	if dst.isFloat {
		switch {
		case dst.kind == locReg && src.kind == locReg:
			d.fe.floatMove(dst.reg, src.reg, dst.isWide)
		case dst.kind == locReg && src.kind == locSpill:
			d.x64LoadSpill(dst.reg, src.spillOff, true, dst.isWide)
		case dst.kind == locSpill && src.kind == locReg:
			d.x64StoreSpill(src.reg, dst.spillOff, true, dst.isWide)
		case dst.kind == locSpill && src.kind == locSpill:
			d.x64LoadSpill(0, src.spillOff, true, dst.isWide)
			d.x64StoreSpill(0, dst.spillOff, true, dst.isWide)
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
		a.xconst(dst.reg, val)
	case dst.kind == locReg && src.kind == locSpill:
		d.x64LoadSpill(dst.reg, src.spillOff, false, dst.isWide)
	case dst.kind == locSpill && src.kind == locReg:
		d.x64StoreSpill(src.reg, dst.spillOff, false, dst.isWide)
	case dst.kind == locSpill && src.kind == locConst:
		val := src.constVal
		if !dst.isWide {
			val = uint64(uint32(val))
		}
		a.xconst(0, val)
		d.x64StoreSpill(0, dst.spillOff, false, dst.isWide)
	case dst.kind == locSpill && src.kind == locSpill:
		d.x64LoadSpill(0, src.spillOff, false, dst.isWide)
		d.x64StoreSpill(0, dst.spillOff, false, dst.isWide)
	}
}

func (d *directEmitter) x64LoadIntReg(v ir.Value, scratch byte, wide bool) byte {
	loc := d.valLocation(v)
	switch loc.kind {
	case locReg:
		return loc.reg
	case locSpill:
		d.x64LoadSpill(scratch, loc.spillOff, false, wide)
		return scratch
	case locConst:
		val := loc.constVal
		if !wide {
			val = uint64(uint32(val))
		}
		d.a.xconst(scratch, val)
		return scratch
	default:
		d.a.xconst(scratch, 0)
		return scratch
	}
}

func (d *directEmitter) x64LoadFloatReg(v ir.Value, scratch byte, wide bool) byte {
	loc := d.valLocation(v)
	switch loc.kind {
	case locReg:
		return loc.reg
	case locSpill:
		d.x64LoadSpill(scratch, loc.spillOff, true, wide)
		return scratch
	default:
		if scratch >= 8 {
			d.a.bytes(0x45)
		}
		d.a.bytes(0x0f, 0x57, 0xc0|(scratch&7)<<3|(scratch&7)) // xorps xmmScratch, xmmScratch
		return scratch
	}
}

func (d *directEmitter) x64DestIntReg(dst valLoc, scratch byte) (reg byte, spilled bool) {
	if dst.kind == locReg {
		return dst.reg, false
	}
	return scratch, true
}

func (d *directEmitter) x64CommitInt(dst valLoc, reg byte, spilled bool) {
	if spilled && dst.kind == locSpill {
		d.x64StoreSpill(reg, dst.spillOff, false, dst.isWide)
	}
}

func (d *directEmitter) x64DestFloatReg(dst valLoc, scratch byte) (reg byte, spilled bool) {
	if dst.kind == locReg {
		return dst.reg, false
	}
	return scratch, true
}

func (d *directEmitter) x64CommitFloat(dst valLoc, reg byte, spilled bool) {
	if spilled && dst.kind == locSpill {
		d.x64StoreSpill(reg, dst.spillOff, true, dst.isWide)
	}
}

func (d *directEmitter) emitFloatConstAMD64(dst valLoc, bits uint64, wide bool) {
	dReg, spilled := d.x64DestFloatReg(dst, 0)
	if bits == 0 {
		if dReg >= 8 {
			d.a.bytes(0x45)
		}
		d.a.bytes(0x0f, 0x57, 0xc0|(dReg&7)<<3|(dReg&7)) // xorps
	} else {
		v := bits
		if !wide {
			v = uint64(uint32(v))
		}
		d.a.xconst(0, v)
		d.a.xfloatMove(wide, true, dReg, 0)
	}
	d.x64CommitFloat(dst, dReg, spilled)
}

func (d *directEmitter) x64EmitImmediateShift(op uint32, dReg, lReg byte, count uint64, wide bool) {
	first, width := uint32(0x74), uint32(32)
	if wide {
		first, width = 0x86, 64
	}
	kind, amt := op-first, uint32(count)&(width-1)
	if dReg != lReg || amt == 0 {
		d.fe.registerMove(dReg, lReg, wide)
	}
	if amt == 0 {
		return
	}
	rex := byte(0x40) | dReg>>3
	if wide {
		rex |= 8
	}
	if rex != 0x40 {
		d.a.bytes(rex)
	}
	ext := [...]byte{4, 7, 5, 0, 1}[kind]
	d.a.bytes(0xc1, 0xc0|ext<<3|dReg&7, byte(amt))
}

func (d *directEmitter) emitIntegerOpAMD64(bi, oi int, code uint32, wasmOff uint64, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	wide := integerWide(code)
	dReg, spilled := d.x64DestIntReg(dst, 0)

	// 1. Unary integer ops.
	if len(op.Args) == 1 {
		if code == 0x45 || code == 0x50 {
			lReg := d.x64LoadIntReg(op.Args[0], 0, wide)
			d.fe.registerCompare(dReg, lReg, 0, code)
			d.x64CommitInt(dst, dReg, spilled)
			return
		}
		if x86IntegerUnary(code) {
			lReg := d.x64LoadIntReg(op.Args[0], 0, wide)
			d.fe.x86EmitUnary(code, dReg, lReg)
			d.x64CommitInt(dst, dReg, spilled)
			return
		}
		// clz, ctz, popcnt via integerAMD64Core (operand in eax/rax).
		lReg := d.x64LoadIntReg(op.Args[0], 0, wide)
		d.fe.registerMove(0, lReg, wide)
		isPopcnt := code == 0x69 || code == 0x7b
		if isPopcnt {
			d.a.bytes(0x41, 0x50) // push r8 (xpopcount clobbers r8!)
		}
		integerAMD64Core(d.a, code, wide, 0, 0)
		if isPopcnt {
			d.a.bytes(0x41, 0x58) // pop r8
		}
		d.fe.registerMove(dReg, 0, wide)
		d.x64CommitInt(dst, dReg, spilled)
		return
	}

	// 2. Immediate constant folding.
	tryImm := func(immOp uint32, lhsVal ir.Value, cVal uint64) bool {
		if immOp >= 0x46 && immOp <= 0x5a && immOp != 0x50 {
			if _, ok := comparisonImmediate("amd64", wide, cVal); ok {
				lReg := d.x64LoadIntReg(lhsVal, 0, wide)
				d.fe.registerCompareImmediateFlags(lReg, immOp, cVal)
				d.fe.emitCompareResult(dReg, immOp)
				d.x64CommitInt(dst, dReg, spilled)
				return true
			}
			return false
		}
		if canRegisterDivRemImmediate("amd64", immOp, cVal) && dst.kind == locReg && d.valLocation(lhsVal).kind == locReg {
			lReg := d.x64LoadIntReg(lhsVal, 0, wide)
			d.fe.emitRegisterDivRemImmediate(immOp, dReg, lReg, cVal)
			d.x64CommitInt(dst, dReg, spilled)
			return true
		}
		if shiftAmt, ok := x86MultiplyShift(immOp, cVal); ok {
			lReg := d.x64LoadIntReg(lhsVal, 0, wide)
			shiftOp := uint32(0x74)
			if wide {
				shiftOp = 0x86
			}
			d.x64EmitImmediateShift(shiftOp, dReg, lReg, shiftAmt, wide)
			d.x64CommitInt(dst, dReg, spilled)
			return true
		}
		if _, ok := x86ImmediateGroup(immOp, cVal); ok {
			lReg := d.x64LoadIntReg(lhsVal, 0, wide)
			if d.fe.x86ArithmeticImmediate(immOp, dReg, lReg, cVal) {
				d.x64CommitInt(dst, dReg, spilled)
				return true
			}
		}
		if (immOp >= 0x74 && immOp <= 0x78) || (immOp >= 0x86 && immOp <= 0x8a) {
			lReg := d.x64LoadIntReg(lhsVal, 0, wide)
			d.x64EmitImmediateShift(immOp, dReg, lReg, cVal, wide)
			d.x64CommitInt(dst, dReg, spilled)
			return true
		}
		return false
	}

	if d.valLocation(op.Args[1]).kind == locConst || (d.plan.isConst[op.Args[1]] && d.plan.canFoldConstIntoOp(code, true, d.plan.constVal[op.Args[1]])) {
		if tryImm(code, op.Args[0], d.plan.constVal[op.Args[1]]) {
			return
		}
	}
	if d.valLocation(op.Args[0]).kind == locConst || (d.plan.isConst[op.Args[0]] && d.plan.canFoldConstIntoOp(code, false, d.plan.constVal[op.Args[0]])) {
		if swapped, ok := commutedImmediateOp(code); ok {
			if tryImm(swapped, op.Args[1], d.plan.constVal[op.Args[0]]) {
				return
			}
		}
	}

	// 3. General binary integer ops.
	if code >= 0x46 && code <= 0x5a {
		lReg := d.x64LoadIntReg(op.Args[0], 0, wide)
		rReg := d.x64LoadIntReg(op.Args[1], 1, wide)
		d.fe.registerCompare(dReg, lReg, rReg, code)
		d.x64CommitInt(dst, dReg, spilled)
		return
	}
	if isDivRemOp(code) {
		lReg := d.x64LoadIntReg(op.Args[0], 0, wide)
		rReg := d.x64LoadIntReg(op.Args[1], 1, wide)
		if lReg != 0 {
			if rReg == 0 {
				d.fe.registerMove(1, rReg, wide)
				rReg = 1
			}
			d.fe.registerMove(0, lReg, wide)
		}
		if rReg != 1 {
			d.fe.registerMove(1, rReg, wide)
		}
		zero := d.trapStub(wasm.TrapIntegerDivideByZero, wasmOff)
		ovf := d.trapStub(wasm.TrapIntegerOverflow, wasmOff)
		integerAMD64Core(d.a, code, wide, zero, ovf)
		d.fe.registerMove(dReg, 0, wide)
		d.x64CommitInt(dst, dReg, spilled)
		return
	}

	kind := code - 0x67
	if wide {
		kind = code - 0x79
	}
	lReg := d.x64LoadIntReg(op.Args[0], 0, wide)
	rReg := d.x64LoadIntReg(op.Args[1], 1, wide)
	if kind >= 13 && kind <= 17 {
		// Variable shift/rotate: count in CL (reg 1).
		if rReg != 1 {
			d.fe.registerMove(1, rReg, false)
		}
		if dReg != lReg {
			d.fe.registerMove(dReg, lReg, wide)
		}
		rex := byte(0x40) | dReg>>3
		if wide {
			rex |= 8
		}
		if rex != 0x40 {
			d.a.bytes(rex)
		}
		ext := [...]byte{4, 7, 5, 0, 1}[kind-13]
		d.a.bytes(0xd3, 0xc0|ext<<3|dReg&7)
		d.x64CommitInt(dst, dReg, spilled)
		return
	}
	opcode := x86IntegerBinaryOpcode(kind)
	if dReg == rReg && dReg != lReg {
		if kind == 4 {
			// Non-commutative subtraction with dReg == rReg: compute via rax.
			d.fe.registerMove(0, lReg, wide)
			d.fe.x86RegisterBinary(opcode, 0, rReg, wide)
			d.fe.registerMove(dReg, 0, wide)
			d.x64CommitInt(dst, dReg, spilled)
			return
		}
		lReg, rReg = rReg, lReg
	}
	if dReg != lReg {
		d.fe.registerMove(dReg, lReg, wide)
	}
	d.fe.x86RegisterBinary(opcode, dReg, rReg, wide)
	d.x64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) emitFloatOpAMD64(code uint32, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	switch code {
	case 0xbc, 0xbd:
		wide := code == 0xbd
		sReg := d.x64LoadFloatReg(op.Args[0], 0, wide)
		dReg, spilled := d.x64DestIntReg(dst, 0)
		d.fe.floatToInteger(dReg, sReg, wide)
		d.x64CommitInt(dst, dReg, spilled)
		return
	case 0xbe, 0xbf:
		wide := code == 0xbf
		sReg := d.x64LoadIntReg(op.Args[0], 0, wide)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		d.fe.floatFromInteger(dReg, sReg, wide)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}
	wide := code >= 0x61 && code <= 0x66 || code >= 0x99 && code <= 0xa6
	norm := code
	if norm >= 0x99 {
		norm -= 14
	} else if norm >= 0x61 && norm <= 0x66 {
		norm -= 6
	}
	// Fast direct SSE2 register arithmetic for sqrt/add/sub/mul/div.
	if norm == 0x91 {
		sReg := d.x64LoadFloatReg(op.Args[0], 0, wide)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		d.a.xfloat(wide, 0x51, dReg, sReg)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}
	if norm >= 0x92 && norm <= 0x95 {
		lReg := d.x64LoadFloatReg(op.Args[0], 0, wide)
		rReg := d.x64LoadFloatReg(op.Args[1], 1, wide)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		if dReg == rReg && dReg != lReg {
			d.fe.floatMove(2, rReg, wide)
			rReg = 2
		}
		d.fe.floatMove(dReg, lReg, wide)
		ins := [...]byte{0x58, 0x5c, 0x59, 0x5e}[norm-0x92]
		d.a.xfloat(wide, ins, dReg, rReg)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}

	// Sign ops, rounding, min/max, comparisons via battle-tested floatSign/floatAMD64.
	lReg := d.x64LoadFloatReg(op.Args[0], 0, wide)
	d.fe.floatToInteger(0, lReg, wide)
	if len(op.Args) == 2 {
		rReg := d.x64LoadFloatReg(op.Args[1], 1, wide)
		d.fe.floatToInteger(1, rReg, wide)
	}
	if norm == 0x8b || norm == 0x8c || norm == 0x98 {
		d.fe.floatSign(norm, wide)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		d.fe.floatFromInteger(dReg, 0, wide)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}
	d.fe.floatAMD64(norm, wide)
	if norm >= 0x5b && norm <= 0x60 {
		dReg, spilled := d.x64DestIntReg(dst, 0)
		d.fe.registerMove(dReg, 0, false)
		d.x64CommitInt(dst, dReg, spilled)
		return
	}
	dReg, spilled := d.x64DestFloatReg(dst, 0)
	d.fe.floatFromInteger(dReg, 0, wide)
	d.x64CommitFloat(dst, dReg, spilled)
}

func (d *directEmitter) emitConversionOpAMD64(code uint32, wasmOff uint64, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	if code == 0xb6 || code == 0xbb {
		wide := code == 0xbb
		sReg := d.x64LoadFloatReg(op.Args[0], 0, !wide)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		d.a.xfloat(!wide, 0x5a, dReg, sReg)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}
	if code >= 0xb2 && code <= 0xba {
		wide := code >= 0xb7
		variant := code - 0xb2
		if wide {
			variant = code - 0xb7
		}
		intWide := variant >= 2
		sReg := d.x64LoadIntReg(op.Args[0], 0, intWide)
		d.fe.registerMove(0, sReg, intWide) // zero-extends i32_u
		d.fe.integerToFloat(intWide, wide, variant&1 != 0)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		d.fe.floatMove(dReg, 0, wide)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}
	variant, saturating := code-0xa8, false
	if code >= 0xfc0000 {
		variant, saturating = code-0xfc0000, true
	} else if code >= 0xae {
		variant = code - 0xae + 4
	}
	floatWide, intWide, unsigned := variant&2 != 0, variant&4 != 0, variant&1 != 0
	sReg := d.x64LoadFloatReg(op.Args[0], 0, floatWide)
	d.fe.floatMove(0, sReg, floatWide)
	d.fe.truncateFloat(floatWide, intWide, unsigned, saturating, wasmOff, 0, 0)
	dReg, spilled := d.x64DestIntReg(dst, 0)
	d.fe.registerMove(dReg, 0, intWide)
	d.x64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) x64EmitCompareFlags(cmpOp ir.Operation) uint32 {
	code := d.f.Sources[cmpOp.Source].Wasm.Op
	wide := integerWide(code)
	if code == 0x45 || code == 0x50 {
		lReg := d.x64LoadIntReg(cmpOp.Args[0], 0, wide)
		d.fe.registerCompareImmediateFlags(lReg, code, 0)
		return code
	}
	if d.plan.isConst[cmpOp.Args[1]] {
		if _, ok := comparisonImmediate("amd64", wide, d.plan.constVal[cmpOp.Args[1]]); ok {
			lReg := d.x64LoadIntReg(cmpOp.Args[0], 0, wide)
			d.fe.registerCompareImmediateFlags(lReg, code, d.plan.constVal[cmpOp.Args[1]])
			return code
		}
	}
	if d.plan.isConst[cmpOp.Args[0]] {
		if swapped, ok := commutedImmediateOp(code); ok {
			if _, ok := comparisonImmediate("amd64", wide, d.plan.constVal[cmpOp.Args[0]]); ok {
				rReg := d.x64LoadIntReg(cmpOp.Args[1], 0, wide)
				d.fe.registerCompareImmediateFlags(rReg, swapped, d.plan.constVal[cmpOp.Args[0]])
				return swapped
			}
		}
	}
	lReg := d.x64LoadIntReg(cmpOp.Args[0], 0, wide)
	rReg := d.x64LoadIntReg(cmpOp.Args[1], 1, wide)
	d.fe.registerCompareFlags(lReg, rReg, code)
	return code
}

func (d *directEmitter) emitSelectAMD64(bi, oi int, op ir.Operation) {
	dst := d.plan.locs[op.Results[0]]
	if dst.kind == locNone {
		return
	}
	if dst.isFloat {
		// Move bits via rax/rcx, select with cmov, move back (preserves NaN payloads).
		lReg := d.x64LoadFloatReg(op.Args[0], 0, dst.isWide)
		rReg := d.x64LoadFloatReg(op.Args[1], 1, dst.isWide)
		d.fe.floatToInteger(0, lReg, dst.isWide)
		d.fe.floatToInteger(1, rReg, dst.isWide)
		cReg := d.x64LoadIntReg(op.Args[2], 2, false)
		d.fe.selectCondition(cReg)
		d.fe.selectBits(0, 0, 1)
		dReg, spilled := d.x64DestFloatReg(dst, 0)
		d.fe.floatFromInteger(dReg, 0, dst.isWide)
		d.x64CommitFloat(dst, dReg, spilled)
		return
	}
	dReg, spilled := d.x64DestIntReg(dst, 0)
	if d.plan.fusedSelect[opKey(bi, oi)] {
		cmpOp := d.f.Blocks[bi].Ops[oi-1]
		cmpCode := d.x64EmitCompareFlags(cmpOp)
		// Load select operands without modifying flags (mov/movabs preserve EFLAGS!).
		lReg := d.x64LoadIntReg(op.Args[0], 0, dst.isWide)
		rReg := d.x64LoadIntReg(op.Args[1], 1, dst.isWide)
		d.fe.selectBitsCond(dReg, lReg, rReg, cmpCode)
		d.x64CommitInt(dst, dReg, spilled)
		return
	}
	lReg := d.x64LoadIntReg(op.Args[0], 0, dst.isWide)
	rReg := d.x64LoadIntReg(op.Args[1], 1, dst.isWide)
	cReg := d.x64LoadIntReg(op.Args[2], 2, false)
	d.fe.selectCondition(cReg)
	d.fe.selectBits(dReg, lReg, rReg)
	d.x64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) emitGlobalAMD64(code, idx uint32, op ir.Operation) {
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
			d.copyLocAMD64(dst, valLoc{kind: locReg, isFloat: isFloat, isWide: wide, reg: valReg})
		} else {
			d.copyLocAMD64(valLoc{kind: locReg, isFloat: isFloat, isWide: wide, reg: valReg}, d.valLocation(op.Args[0]))
		}
		return
	}
	a := d.a
	cellReg, hasCell := d.plan.pinGlobalCell[idx]
	if !hasCell {
		cellReg = 2
		d.x64LoadRdi(2, nativeabi.RuntimeDataOffset) // rdx = RuntimeData
		a.bytes(0x48, 0x8b, 0x92)                    // mov rdx, [rdx + off]
		a.word(off)
	}
	if code == 0x23 {
		dst := d.plan.locs[op.Results[0]]
		if dst.kind == locNone {
			return
		}
		if isFloat {
			dReg, spilled := d.x64DestFloatReg(dst, 0)
			d.fe.globalRegisterMemory(dReg, cellReg, false, typ)
			d.x64CommitFloat(dst, dReg, spilled)
		} else {
			dReg, spilled := d.x64DestIntReg(dst, 0)
			if wide {
				d.fe.globalRegisterMemory(dReg, cellReg, false, typ)
			} else {
				if rex := byte(0x40) | (dReg>>3)<<2 | cellReg>>3; rex != 0x40 {
					a.bytes(rex)
				}
				a.bytes(0x8b)
				if cellReg&7 == 4 {
					a.bytes((dReg&7)<<3|4, 0x24)
				} else if cellReg&7 == 5 {
					a.bytes(0x40|(dReg&7)<<3|5, 0)
				} else {
					a.bytes((dReg&7)<<3 | cellReg&7)
				}
			}
			d.x64CommitInt(dst, dReg, spilled)
		}
		return
	}
	if isFloat {
		sReg := d.x64LoadFloatReg(op.Args[0], 0, wide)
		d.fe.globalRegisterMemory(sReg, cellReg, true, typ)
	} else {
		sReg := d.x64LoadIntReg(op.Args[0], 0, wide)
		if !wide {
			d.fe.registerMove(0, sReg, false) // canonical zero-extended i32
			sReg = 0
		}
		d.fe.globalRegisterMemory(sReg, cellReg, true, wasm.I64)
	}
}

func (d *directEmitter) x64MemOp(code uint32, load bool, size uint32, reg, index byte, offset uint32, scale byte) {
	a := d.a
	isFloat := code == 0x2a || code == 0x2b || code == 0x38 || code == 0x39
	if isFloat {
		prefix := byte(0xf3)
		if size == 8 {
			prefix = 0xf2
		}
		d.markGuard()
		a.bytes(prefix)
		a.bytes(0x41 | (reg>>3)<<2 | (index>>3)<<1)
		opcode := byte(0x11)
		if load {
			opcode = 0x10
		}
		a.bytes(0x0f, opcode)
		a.xscaledMemoryAddress(reg, index, offset, scale)
		return
	}
	if load {
		signed := code == 0x2c || code == 0x2e || code == 0x30 || code == 0x32 || code == 0x34
		wide := size == 8 || (signed && code >= 0x30)
		d.markGuard()
		rex := byte(0x41) | (reg>>3)<<2 | (index>>3)<<1
		if wide {
			rex |= 8
		}
		a.bytes(rex)
		if size < 4 {
			opcode := byte(0xb6)
			if size == 2 {
				opcode++
			}
			if signed {
				opcode += 8
			}
			a.bytes(0x0f, opcode)
		} else if signed {
			a.bytes(0x63)
		} else {
			a.bytes(0x8b)
		}
		a.xscaledMemoryAddress(reg, index, offset, scale)
		return
	}
	d.markGuard()
	if size == 2 {
		a.bytes(0x66)
	}
	rex := byte(0x41) | (reg>>3)<<2 | (index>>3)<<1
	if size == 8 {
		rex |= 8
	}
	a.bytes(rex)
	opcode := byte(0x89)
	if size == 1 {
		opcode = 0x88
	}
	a.bytes(opcode)
	a.xscaledMemoryAddress(reg, index, offset, scale)
}

func (d *directEmitter) emitMemoryAMD64(bi, oi int, code uint32, memOff, wasmOff uint64, op ir.Operation) {
	load, size := memoryAccess(code)
	isFloat := code == 0x2a || code == 0x2b || code == 0x38 || code == 0x39
	valWide := size == 8 || code == 0x29 || (code >= 0x30 && code <= 0x35) || code == 0x37 || (code >= 0x3c && code <= 0x3e)

	var dst valLoc
	var dataReg byte
	var dataSpilled bool
	if load {
		dst = d.plan.locs[op.Results[0]]
		if isFloat {
			dataReg, dataSpilled = d.x64DestFloatReg(dst, 0)
		} else {
			dataReg, dataSpilled = d.x64DestIntReg(dst, 1)
		}
	} else {
		if isFloat {
			dataReg = d.x64LoadFloatReg(op.Args[1], 0, size == 8)
		} else {
			dataReg = d.x64LoadIntReg(op.Args[1], 1, valWide)
		}
	}

	guarded := d.plan.guardedMemory && memOff <= nativeabi.GuardedMemoryMaxOffset
	if guarded {
		if ms, ok := d.plan.memScaleFolds[opKey(bi, oi)]; ok && ms.active {
			idxReg := d.x64LoadIntReg(ms.idx, 0, false)
			d.beginGuard(wasmOff)
			d.x64MemOp(code, load, size, dataReg, idxReg, uint32(memOff+ms.extraOff), ms.shift)
			d.finishGuard()
		} else if addrLoc := d.valLocation(op.Args[0]); addrLoc.kind == locConst {
			total := uint64(uint32(addrLoc.constVal)) + memOff
			if total <= math.MaxInt32 {
				d.beginGuard(wasmOff)
				d.x64MemOp(code, load, size, dataReg, 4, uint32(total), 0)
				d.finishGuard()
			} else {
				d.a.xconst(0, total)
				d.beginGuard(wasmOff)
				d.x64MemOp(code, load, size, dataReg, 0, 0, 0)
				d.finishGuard()
			}
		} else if memOff <= math.MaxInt32 {
			idxReg := d.x64LoadIntReg(op.Args[0], 0, false)
			d.beginGuard(wasmOff)
			d.x64MemOp(code, load, size, dataReg, idxReg, uint32(memOff), 0)
			d.finishGuard()
		} else {
			idxReg := d.x64LoadIntReg(op.Args[0], 0, false)
			d.fe.registerMove(0, idxReg, false)
			d.a.xconst(2, memOff)
			d.a.bytes(0x48, 0x01, 0xd0) // add rax, rdx
			d.beginGuard(wasmOff)
			d.x64MemOp(code, load, size, dataReg, 0, 0, 0)
			d.finishGuard()
		}
	} else {
		trap := d.trapStub(wasm.TrapMemoryBounds, wasmOff)
		idxReg := d.x64LoadIntReg(op.Args[0], 0, false)
		d.fe.registerMove(0, idxReg, false) // zero-extend i32 into rax
		if memOff != 0 {
			if memOff <= math.MaxInt32 {
				d.a.bytes(0x48, 0x05)
				d.a.word(uint32(memOff))
			} else {
				d.a.xconst(2, memOff)
				d.a.bytes(0x48, 0x01, 0xd0)
			}
		}
		d.a.bytes(0x48, 0x8d, 0x50, byte(size)) // lea rdx, [rax + size]
		d.a.bytes(0x4c, 0x39, 0xda)             // cmp rdx, r11
		d.a.branch(trap, true, 7)               // ja trap
		d.x64MemOp(code, load, size, dataReg, 0, 0, 0)
	}
	if load && dst.kind != locNone {
		if isFloat {
			d.x64CommitFloat(dst, dataReg, dataSpilled)
		} else {
			d.x64CommitInt(dst, dataReg, dataSpilled)
		}
	}
}

func (d *directEmitter) emitMemorySizeAMD64(dstVal ir.Value) {
	dst := d.plan.locs[dstVal]
	if dst.kind == locNone {
		return
	}
	dReg, spilled := d.x64DestIntReg(dst, 0)
	d.fe.registerMove(dReg, 11, true)
	rex := byte(0x48) | dReg>>3
	d.a.bytes(rex, 0xc1, 0xe8|dReg&7, 16) // shr dReg, 16
	d.x64CommitInt(dst, dReg, spilled)
}

func (d *directEmitter) emitIfBranchAMD64(bi int, condVal ir.Value, targetLabel int, nonzero bool) {
	if d.plan.fusedIfCond[bi] {
		blk := &d.f.Blocks[bi]
		cmpOp := blk.Ops[len(blk.Ops)-1]
		cmpCode := d.x64EmitCompareFlags(cmpOp)
		cc := x86IntegerCondition(cmpCode)
		if !nonzero {
			cc ^= 1
		}
		d.a.branch(targetLabel, true, cc)
		return
	}
	cReg := d.x64LoadIntReg(condVal, 0, false)
	if rex := byte(0x40) | (cReg>>3)<<2 | cReg>>3; rex != 0x40 {
		d.a.bytes(rex)
	}
	d.a.bytes(0x85, 0xc0|(cReg&7)<<3|(cReg&7)) // test cReg32, cReg32
	cc := byte(4)
	if nonzero {
		cc = 5
	}
	d.a.branch(targetLabel, true, cc)
}

func (d *directEmitter) emitTableDispatchAMD64(idxVal ir.Value, targets []int) {
	cReg := d.x64LoadIntReg(idxVal, 0, false)
	d.fe.registerMove(0, cReg, false) // eax = zero-extended index
	last := uint64(len(targets) - 1)
	d.a.xconst(1, last)
	d.a.bytes(0x39, 0xc8)       // cmp eax, ecx
	d.a.bytes(0x0f, 0x43, 0xc1) // cmovae eax, ecx
	d.a.dispatch(targets)
}

func (d *directEmitter) x64MoveCallArgs(args []ir.Value, sigParams []wasm.ValueType) {
	intArgs := directIRIntArgRegs("amd64")
	fpArgs := directIRFPArgRegs("amd64")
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

func (d *directEmitter) x64MoveCallResults(results []ir.Value, sigResults []wasm.ValueType) {
	intRets := directIRIntRetRegs("amd64")
	fpRets := directIRFPRetRegs("amd64")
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

func (d *directEmitter) x64ReloadMemoryAfterCall() {
	if !d.plan.usesMemory {
		return
	}
	d.x64LoadRdi(10, nativeabi.MemoryBaseOffset)
	if d.plan.usesMemoryLength {
		d.x64LoadRdi(11, nativeabi.MemorySizeOffset)
	}
}

func (d *directEmitter) emitDirectCallAMD64(target uint32, op ir.Operation, tail bool) {
	a := d.a
	info := d.config.DirectIRCallees[target]
	calleeBytes := uint64(info.CanonicalSlots) * 16
	if tail {
		selfBytes := uint64(d.config.DirectIRCanonicalSlots) * 16
		if calleeBytes > selfBytes {
			d.x64LoadRdi(0, nativeabi.BudgetOffset)
			a.xconst(1, calleeBytes-selfBytes)
			a.bytes(0x48, 0x01, 0xc8) // add rax, rcx
			d.x64LoadRdi(2, nativeabi.ResultHiOffset)
			a.bytes(0x48, 0x39, 0xd0)    // cmp rax, rdx
			a.branch(d.slotOvf, true, 7) // ja slotOvf
			d.x64StoreRdi(0, nativeabi.BudgetOffset)
		} else if selfBytes > calleeBytes {
			d.x64LoadRdi(0, nativeabi.BudgetOffset)
			a.xconst(1, selfBytes-calleeBytes)
			a.bytes(0x48, 0x29, 0xc8) // sub rax, rcx
			d.x64StoreRdi(0, nativeabi.BudgetOffset)
		}
		d.x64MoveCallArgs(op.Args, info.Signature.Params)
		d.emitEpilogueAMD64(false)
		lbl := a.label()
		a.mark(lbl)
		a.bytes(0xe9) // jmp target.DirectCallEntry
		a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.start})
		a.word(0)
		d.directRelocs = append(d.directRelocs, linkedRelocation{label: lbl, target: target})
		return
	}

	// Non-tail direct call: check logical depth + slot quotas
	// (omitted for leaf calls when selectUnmeteredEntry prechecked depth+1 & leaf slots).
	if info.IsLeaf && d.config.DirectIRLeafQuotaPrechecked {
		d.hasPrecheckedLeafCalls = true
		if info.CanonicalSlots > d.maxLeafInlineSlots {
			d.maxLeafInlineSlots = info.CanonicalSlots
		}
	} else {
		d.x64LoadRdi(0, nativeabi.RootMapOffset)
		a.bytes(0x48, 0x83, 0xc0, 1) // add rax, 1
		d.x64LoadRdi(1, nativeabi.ResultLoOffset)
		a.bytes(0x48, 0x39, 0xc8)     // cmp rax, rcx
		a.branch(d.overflow, true, 7) // ja overflow

		d.x64LoadRdi(1, nativeabi.BudgetOffset)
		if !info.IsLeaf {
			d.x64StoreSpill(1, d.plan.usedSaveOff, false, true)
		}
		if calleeBytes != 0 {
			a.xconst(2, calleeBytes)
			a.bytes(0x48, 0x01, 0xd1) // add rcx, rdx
		}
		d.x64LoadRdi(2, nativeabi.ResultHiOffset)
		a.bytes(0x48, 0x39, 0xd1)    // cmp rcx, rdx
		a.branch(d.slotOvf, true, 7) // ja slotOvf

		if !info.IsLeaf {
			d.x64StoreRdi(0, nativeabi.RootMapOffset)
			d.x64StoreRdi(1, nativeabi.BudgetOffset)
		}
	}
	d.x64MoveCallArgs(op.Args, info.Signature.Params)
	lbl := a.label()
	a.mark(lbl)
	a.bytes(0xe8) // call target.DirectCallEntry
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: d.start})
	a.word(0)
	d.directRelocs = append(d.directRelocs, linkedRelocation{label: lbl, target: target})
	if !info.IsLeaf {
		d.x64LoadRdi(0, nativeabi.RootMapOffset)
		a.bytes(0x48, 0x83, 0xe8, 1)
		d.x64StoreRdi(0, nativeabi.RootMapOffset)
		d.x64LoadSpill(0, d.plan.usedSaveOff, false, true)
		d.x64StoreRdi(0, nativeabi.BudgetOffset)
	}
	d.x64ReloadMemoryAfterCall()
	d.x64MoveCallResults(op.Results, info.Signature.Results)
}

func (d *directEmitter) emitIndirectCallAMD64(typeIdx uint32, wasmOff uint64, op ir.Operation) {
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

	// Load table index into eax (zero-extended into rax).
	idxVal := op.Args[len(op.Args)-1]
	idxReg := d.x64LoadIntReg(idxVal, 0, false)
	d.fe.registerMove(0, idxReg, false)

	// Load RuntimeData into rdx.
	d.x64LoadRdi(2, nativeabi.RuntimeDataOffset)
	// cmp rax, [rdx + tableOff] (tableLen)
	a.bytes(0x48, 0x3b, 0x82)
	a.word(tableOff)
	a.branch(boundsTrap, true, 3) // jae boundsTrap
	// mov rcx, [rdx + tableOff + 8] (tableBase)
	a.bytes(0x48, 0x8b, 0x8a)
	a.word(tableOff + 8)
	// mov rax, [rcx + rax*8] (funcref)
	a.bytes(0x48, 0x8b, 0x04, 0xc1)
	a.bytes(0x48, 0x85, 0xc0)
	a.branch(uninitTrap, true, 4) // je uninitTrap

	// Preserve funcref in rcx; delta = funcref - RuntimeData[first] in rax.
	a.bytes(0x48, 0x89, 0xc1) // mov rcx, rax
	a.bytes(0x48, 0x2b, 0x82) // sub rax, [rdx + first*8]
	a.word(first * 8)
	a.bytes(0x48, 0x3d) // cmp rax, imm32? Use rcx? Wait: count can fit in imm32 if <= 0x7fffffff.
	if count <= math.MaxInt32 {
		a.word(count)
		a.branch(typeTrap, true, 3) // jae typeTrap
	} else {
		panic("codegen: direct IR function count exceeds int32")
	}
	if !d.config.DirectIRContiguousFuncIDs {
		// Verify RuntimeData[first + delta] == funcref (rcx).
		a.bytes(0x48, 0x39, 0x8c, 0xc2) // cmp [rdx + rax*8 + disp32], rcx
		a.word(first * 8)
		a.branch(typeTrap, true, 5) // jne typeTrap
	}

	// Load shared DirectDispatchTable base into rcx (matches LinkDispatch template!).
	lbl := a.label()
	a.mark(lbl)
	d.dispatchRelocs = append(d.dispatchRelocs, lbl)
	a.bytes(0x48, 0x8d, 0x0d) // lea rcx, [rip + disp32]
	a.word(0)

	// 16-byte rows: rowPtr (rax) = rcx + rax<<4.
	a.bytes(0x48, 0xc1, 0xe0, 4) // shl rax, 4
	a.bytes(0x48, 0x01, 0xc8)    // add rax, rcx
	// Check row.sig == LinkedTypeLabels[typeIdx].
	a.bytes(0x81, 0x38) // cmp dword [rax], imm32
	a.word(d.config.LinkedTypeLabels[typeIdx])
	a.branch(typeTrap, true, 5) // jne typeTrap

	// Save call target (rax + 8) at [rsp + usedSaveOff + 8].
	a.bytes(0x48, 0x8d, 0x50, 8) // lea rdx, [rax + 8]
	d.x64StoreSpill(2, d.plan.usedSaveOff+8, false, true)

	allLeaf := int(typeIdx) < len(d.config.DirectIRIndirectAllLeaf) && d.config.DirectIRIndirectAllLeaf[typeIdx]
	precheckedLeaf := allLeaf && d.config.DirectIRLeafQuotaPrechecked
	if precheckedLeaf {
		d.hasPrecheckedLeafCalls = true
		typeLabel := d.config.LinkedTypeLabels[typeIdx]
		for i, sig := range d.config.LinkedSignatures {
			if sig == typeLabel {
				fnIdx := first + uint32(i)
				if info, ok := d.config.DirectIRCallees[fnIdx]; ok && info.CanonicalSlots > d.maxLeafInlineSlots {
					d.maxLeafInlineSlots = info.CanonicalSlots
				}
			}
		}
	} else {
		// Load callee slotBytes (uint32 [rax + 4]) into edx (zero-extended into rdx).
		a.bytes(0x8b, 0x50, 4) // mov edx, [rax + 4]

		// Logical quota checks: depth+1 <= ResultLo, used+slotBytes <= ResultHi.
		d.x64LoadRdi(0, nativeabi.RootMapOffset)
		a.bytes(0x48, 0x83, 0xc0, 1) // add rax, 1
		d.x64LoadRdi(1, nativeabi.ResultLoOffset)
		a.bytes(0x48, 0x39, 0xc8)
		a.branch(d.overflow, true, 7) // ja overflow

		d.x64LoadRdi(1, nativeabi.BudgetOffset)
		if !allLeaf {
			d.x64StoreSpill(1, d.plan.usedSaveOff, false, true)
		}
		a.bytes(0x48, 0x01, 0xd1) // add rcx, rdx
		d.x64LoadRdi(2, nativeabi.ResultHiOffset)
		a.bytes(0x48, 0x39, 0xd1)
		a.branch(d.slotOvf, true, 7) // ja slotOvf

		if !allLeaf {
			d.x64StoreRdi(0, nativeabi.RootMapOffset)
			d.x64StoreRdi(1, nativeabi.BudgetOffset)
		}
	}

	callArgs := op.Args[:len(op.Args)-1]
	argTypes := make([]wasm.ValueType, len(callArgs))
	for i, arg := range callArgs {
		argTypes[i] = d.f.Values[arg]
	}
	resTypes := make([]wasm.ValueType, len(op.Results))
	for i, res := range op.Results {
		resTypes[i] = d.f.Values[res]
	}
	d.x64MoveCallArgs(callArgs, argTypes)
	// call qword [rsp + usedSaveOff + 8]
	a.bytes(0xff)
	d.x64RspDisp(2, d.plan.usedSaveOff+8)

	if !allLeaf {
		d.x64LoadRdi(0, nativeabi.RootMapOffset)
		a.bytes(0x48, 0x83, 0xe8, 1)
		d.x64StoreRdi(0, nativeabi.RootMapOffset)
		d.x64LoadSpill(0, d.plan.usedSaveOff, false, true)
		d.x64StoreRdi(0, nativeabi.BudgetOffset)
	}
	d.x64ReloadMemoryAfterCall()
	d.x64MoveCallResults(op.Results, resTypes)
}

func (d *directEmitter) x64UnwindToWrap() {
	// nativeabi.Wrap saved 48 bytes below rbp (rbx, r12..r15 + 8B alignment).
	d.a.bytes(0x48, 0x8d, 0x65, 0xd0) // lea rsp, [rbp - 48]
}

func (d *directEmitter) emitTrapReturnAMD64(code wasm.TrapCode, source uint64) {
	d.emitFlushPinnedGlobals()
	d.x64UnwindToWrap()
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.SourceOffset, source)
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(code))
	d.a.bytes(0xb8)
	d.a.word(uint32(nativeabi.Trap))
	d.a.branch(d.exit, false, 0)
}

func (d *directEmitter) emitGuardTrapReturnAMD64() {
	d.emitFlushPinnedGlobals()
	d.x64UnwindToWrap()
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, uint64(wasm.TrapMemoryBounds))
	d.a.bytes(0xb8)
	d.a.word(uint32(nativeabi.Trap))
	d.a.branch(d.exit, false, 0)
}

func (d *directEmitter) emitAbortReturnAMD64(status nativeabi.Exit, payload uint64) {
	d.emitFlushPinnedGlobals()
	d.x64UnwindToWrap()
	if d.config.NativeFunction != 0 {
		d.fe.contextConst(nativeabi.FunctionOffset, d.config.NativeFunction-1)
	}
	d.fe.contextConst(nativeabi.PayloadOffset, payload)
	d.a.bytes(0xb8)
	d.a.word(uint32(status))
	d.a.branch(d.exit, false, 0)
}

func (d *directEmitter) emitBadReturnAMD64() {
	d.x64UnwindToWrap()
	d.a.bytes(0xb8)
	d.a.word(uint32(nativeabi.BadState))
	d.a.branch(d.exit, false, 0)
}
