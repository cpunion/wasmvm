package codegen

import "github.com/cpunion/wasmvm/internal/compiler/nativeabi"

// Linked-call work registers may overwrite allocated caller registers only
// after they have been spilled. Context and current frame registers stay fixed.
func (e *functionEmitter) callReg(n byte) byte {
	if e.a.arch == "amd64" {
		return [...]byte{0, 1, 2, 8, 9, 10, 11, 3, 15, 14, 13}[n]
	}
	return [...]byte{9, 10, 11, 14, 15, 16, 17, 13, 28, 27, 26}[n]
}
func (e *functionEmitter) callContext() byte {
	if e.a.arch == "amd64" {
		return 7
	}
	return 0
}
func (e *functionEmitter) callFrame() byte {
	if e.a.arch == "amd64" {
		return 6
	}
	return 12
}
func (e *functionEmitter) callConst(n byte, v uint64) {
	if e.a.arch == "amd64" {
		e.a.xconst(e.callReg(n), v)
	} else {
		e.a.aconst(uint32(e.callReg(n)), v, true)
	}
}
func (e *functionEmitter) callMove(dst, src byte) {
	e.registerMove(e.callReg(dst), e.callReg(src), true)
}
func (e *functionEmitter) callMemory(n, base byte, offset uint32, store, narrow bool) {
	r := e.callReg(n)
	if e.a.arch == "amd64" {
		rex := byte(0x40) | (r>>3)<<2 | base>>3
		if !narrow {
			rex |= 8
		}
		if rex != 0x40 {
			e.a.bytes(rex)
		}
		op := byte(0x8b)
		if store {
			op = 0x89
		}
		e.a.bytes(op, 0x80|(r&7)<<3|base&7)
		e.a.word(offset)
		return
	}
	shift, op := uint32(3), uint32(0xf9400000)
	if narrow {
		shift, op = 2, 0xb9400000
	}
	if store {
		op &^= 1 << 22
	}
	if offset>>shift >= 4096 {
		e.a.aconst(uint32(e.callReg(7)), uint64(offset), true)
		e.a.word(0x8b000000 | uint32(e.callReg(7))<<16 | uint32(base)<<5 | uint32(e.callReg(7)))
		base, offset = e.callReg(7), 0
	}
	e.a.word(op | offset>>shift<<10 | uint32(base)<<5 | uint32(r))
}
func (e *functionEmitter) callLoad(n, base byte, off uint32) {
	e.callMemory(n, base, off, false, false)
}
func (e *functionEmitter) callStore(n, base byte, off uint32) {
	e.callMemory(n, base, off, true, false)
}

// Keep complete values in integer registers. ARM pair operations neither use
// vector state nor extend the checked memory span; large offsets use the same
// individually addressed words as the ordinary path.
func (e *functionEmitter) callPair(first, second, base byte, off uint32, store bool) {
	if e.a.arch == "arm64" && off%8 == 0 && off <= 504 {
		op := uint32(0xa9400000) // ldp xFirst,xSecond,[base,#off]
		if store {
			op = 0xa9000000
		}
		e.a.word(op | off/8<<15 | uint32(e.callReg(second))<<10 | uint32(base)<<5 | uint32(e.callReg(first)))
		return
	}
	e.callMemory(first, base, off, store, false)
	e.callMemory(second, base, off+8, store, false)
}
func (e *functionEmitter) callAdd(dst, left, right byte) {
	d, l, r := e.callReg(dst), e.callReg(left), e.callReg(right)
	if e.a.arch == "amd64" {
		if d == r {
			l, r = r, l
		}
		e.registerMove(d, l, true)
		e.a.bytes(0x48|(r>>3)<<2|d>>3, 0x01, 0xc0|(r&7)<<3|d&7)
	} else {
		e.a.word(0x8b000000 | uint32(r)<<16 | uint32(l)<<5 | uint32(d))
	}
}
func (e *functionEmitter) callAdvance(n byte, delta int) {
	r := e.callReg(n)
	if e.a.arch == "amd64" {
		group, imm := byte(0), delta
		if delta < 0 {
			group, imm = 5, -delta
		}
		e.a.bytes(0x48|r>>3, 0x81, 0xc0|group<<3|r&7)
		e.a.word(uint32(imm))
	} else {
		op, imm := uint32(0x91000000), delta
		if delta < 0 {
			op, imm = 0xd1000000, -delta
		}
		e.a.word(op | uint32(imm)<<10 | uint32(r)<<5 | uint32(r))
	}
}

// Subtract one work register from another after caller registers are spilled.
func (e *functionEmitter) callSubtract(left, right byte) {
	l, r := e.callReg(left), e.callReg(right)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48|(r>>3)<<2|l>>3, 0x29, 0xc0|(r&7)<<3|l&7)
	} else {
		e.a.word(0xcb000000 | uint32(r)<<16 | uint32(l)<<5 | uint32(l))
	}
}
func (e *functionEmitter) callOr(dst, src byte) {
	d, r := e.callReg(dst), e.callReg(src)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48|(r>>3)<<2|d>>3, 0x09, 0xc0|(r&7)<<3|d&7)
	} else {
		e.a.word(0xaa000000 | uint32(r)<<16 | uint32(d)<<5 | uint32(d))
	}
}

// The checked row supplies the callee's slot count in register 5. Parameters
// are copied completely before publication; clear only the remaining slots.
// Match direct calls' 4KiB cancellation bound, including very large frames.
func (e *functionEmitter) callZeroDynamic(parameters uint32, cancelled int) {
	done := e.a.label()
	if e.a.arch == "arm64" {
		if parameters == 0 {
			e.callBranchZero(5, done, false)
			e.callMove(3, 5)
		} else if parameters <= 4095 {
			e.a.word(0xf1000000 | parameters<<10 | uint32(e.callReg(5))<<5 | uint32(e.callReg(3))) // subs x14, x16, #params
			e.branch(done, "eq")
		} else {
			e.callConst(0, uint64(parameters))
			e.callSubtract(5, 0)
			e.callBranchZero(5, done, false)
			e.callMove(3, 5)
		}
		e.callZeroCursor(parameters)
		e.a.word(0xf104001f | uint32(e.callReg(3))<<5) // cmp x14, #256
		slow := e.a.label()
		e.branch(slow, "hs")
		tail := e.a.label()
		e.a.mark(tail)
		e.a.word(0xa8817c1f | uint32(e.callReg(6))<<5) // stp xzr, xzr, [x17], #16
		e.a.word(0xf1000400 | uint32(e.callReg(3))<<5 | uint32(e.callReg(3)))
		e.branch(tail, "ne")
		e.a.mark(done)
		e.callZeroSlows = append(e.callZeroSlows, callZeroSlow{label: slow, done: done, cancelled: cancelled})
		return
	}
	loop, tail := e.a.label(), e.a.label()
	if parameters != 0 {
		e.callConst(0, uint64(parameters))
		e.callSubtract(5, 0)
	}
	e.callTest(5)
	e.branch(done, "eq")
	e.callMove(3, 5)
	e.callZeroCursor(parameters)
	e.registerMove(e.callReg(7), e.callContext(), true)
	e.callConst(0, 256)
	e.callCompare(3, 0)
	e.branch(tail, "lo")
	e.a.mark(loop)
	e.callZeroChunk(256, true)
	e.callCancelled(cancelled)
	e.callAdvance(3, -256)
	e.callConst(0, 256)
	e.callCompare(3, 0)
	e.branch(loop, "hs")
	e.a.mark(tail)
	e.callTest(3)
	e.branch(done, "eq")
	e.registerMove(7, e.callReg(6), true)
	e.callMove(1, 3)
	e.callShift(1, 1)
	e.callZeroAMD64()
	e.a.mark(done)
}

func (e *functionEmitter) emitCallZeroSlows() {
	for _, z := range e.callZeroSlows {
		e.a.mark(z.label)
		loop := e.a.label()
		e.a.mark(loop)
		e.callZeroChunk(256, true)
		e.callCancelled(z.cancelled)
		e.a.word(0xf1040000 | uint32(e.callReg(3))<<5 | uint32(e.callReg(3))) // subs x14, x14, #256
		e.a.word(0xf104001f | uint32(e.callReg(3))<<5)                        // cmp x14, #256
		e.branch(loop, "hs")
		e.callBranchZero(3, z.done, false)
		tail := e.a.label()
		e.a.mark(tail)
		e.a.word(0xa8817c1f | uint32(e.callReg(6))<<5) // stp xzr, xzr, [x17], #16
		e.a.word(0xf1000400 | uint32(e.callReg(3))<<5 | uint32(e.callReg(3)))
		e.branch(tail, "ne")
		e.a.branch(z.done, false, 0)
	}
}

func (e *functionEmitter) callIndexedLoad8(idxDst, base byte) {
	rIdx, rBase := e.callReg(idxDst), e.callReg(base)
	if e.a.arch == "arm64" {
		e.a.word(0xf8607800 | uint32(rIdx)<<16 | uint32(rBase)<<5 | uint32(rIdx)) // ldr xIdx, [xBase, xIdx, lsl #3]
		return
	}
	// AMD64: mov rIdx, [rBase + rIdx*8] (idxDst == 0 -> rax, rBase in {rcx, rdx, r8}).
	e.a.bytes(0x48|(rIdx>>3)<<2|(rIdx>>3)<<1|rBase>>3, 0x8b, 0x04|(rIdx&7)<<3, 0xc0|(rIdx&7)<<3|rBase&7)
}

func (e *functionEmitter) callCompareImm(left byte, v uint64) {
	if e.a.arch == "arm64" && v <= 4095 {
		e.a.word(0xf100001f | uint32(v)<<10 | uint32(e.callReg(left))<<5) // cmp xLeft, #v
		return
	}
	e.callConst(1, v)
	e.callCompare(left, 1)
}
func (e *functionEmitter) callShift(n, bits byte) {
	r := e.callReg(n)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48|r>>3, 0xc1, 0xe0|r&7, bits)
	} else {
		e.a.word(0xd3400000 | uint32(64-bits)<<16 | uint32(63-bits)<<10 | uint32(r)<<5 | uint32(r))
	}
}
func (e *functionEmitter) callCompare(left, right byte) {
	l, r := e.callReg(left), e.callReg(right)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48|(r>>3)<<2|l>>3, 0x39, 0xc0|(r&7)<<3|l&7)
	} else {
		e.a.word(0xeb00001f | uint32(r)<<16 | uint32(l)<<5)
	}
}
func (e *functionEmitter) callTest(n byte) {
	r := e.callReg(n)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48|(r>>3)<<2|r>>3, 0x85, 0xc0|(r&7)<<3|r&7)
	} else {
		e.a.word(0xf100001f | uint32(r)<<5)
	}
}
func (e *functionEmitter) callBranchZero(n byte, label int, nonzero bool) {
	if e.a.arch == "arm64" {
		e.a.compareBranch(label, e.callReg(n), true, nonzero)
		return
	}
	e.callTest(n)
	if nonzero {
		e.branch(label, "ne")
	} else {
		e.branch(label, "eq")
	}
}
func (e *functionEmitter) callAddress(label int, dst byte) {
	if e.a.arch == "amd64" {
		r := e.callReg(dst)
		e.a.bytes(0x48|(r>>3)<<2, 0x8d, 0x05|(r&7)<<3)
		e.a.fixups = append(e.a.fixups, relocation{position: len(e.a.code), label: label})
		e.a.word(0)
	} else {
		if e.a.compactBranches {
			e.a.addresses = append(e.a.addresses, addressRelocation{position: len(e.a.code), label: label, extra: 4})
			e.a.word(0)
			e.a.word(0xd503201f)
			e.a.word(0xd503201f)
			e.a.word(0xd503201f)
			e.a.word(0xd503201f)
		} else {
			e.a.addresses = append(e.a.addresses, addressRelocation{position: len(e.a.code), label: label})
			e.a.word(0)
		}
		e.registerMove(e.callReg(dst), 13, true)
	}
}
func (e *functionEmitter) callJump(n byte) {
	r := e.callReg(n)
	if e.a.arch == "amd64" {
		if r >= 8 {
			e.a.bytes(0x41)
		}
		e.a.bytes(0xff, 0xe0|r&7)
	} else {
		e.a.word(0xd61f0000 | uint32(r)<<5)
	}
}
func (e *functionEmitter) fastCallRecord() bool {
	return e.a.arch == "arm64" && e.unmetered && e.frameRegisters
}
func (e *functionEmitter) callRecordOffset(off uint32) uint32 {
	if e.fastCallRecord() {
		return off + nativeabi.CallHeaderBytes
	}
	return off
}
func (e *functionEmitter) callMeta(parent, haveView bool) {
	if !haveView {
		e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
	}
	if parent && e.frameRegisters && e.a.arch == "arm64" {
		e.a.word(0xd1000400 | uint32(e.callReg(callTop))<<5 | uint32(e.callReg(0))) // sub x9, x26, #1
	} else {
		e.callTopLoad(0)
		if parent {
			e.callAdvance(0, -1)
		}
	}
	if parent {
		// Only pops can lower the changed suffix. A later push is already
		// covered by that suffix or the active frame at entry.
		unchanged := e.a.label()
		e.callLoad(1, e.callReg(2), nativeabi.CallChangedOffset)
		e.callCompare(0, 1)
		e.branch(unchanged, "hs")
		e.callStore(0, e.callReg(2), nativeabi.CallChangedOffset)
		e.a.mark(unchanged)
	}
	if e.a.arch == "amd64" {
		// RAX *= 3; R8 = view + RAX*8 + header, without an extra shift.
		e.a.bytes(0x48, 0x8d, 0x04, 0x40)
		e.a.bytes(0x4c, 0x8d, 0x44, 0xc2, nativeabi.CallHeaderBytes)
	} else {
		index, base, dst := uint32(e.callReg(0)), uint32(e.callReg(2)), uint32(e.callReg(3))
		e.a.word(0x8b000000 | index<<16 | 1<<10 | index<<5 | index)
		e.a.word(0x8b000000 | index<<16 | 3<<10 | base<<5 | dst)
		if !e.fastCallRecord() {
			e.callAdvance(3, nativeabi.CallHeaderBytes)
		}
	}
}
func (e *functionEmitter) callCancelled(label int) {
	e.callLoad(0, e.callContext(), uint32(nativeabi.ControlOffset))
	e.callBranchZero(0, label, true)
}
func (e *functionEmitter) callRawLeave(status nativeabi.Exit, payload, pc uint64) {
	e.contextConst(nativeabi.ContinuationOffset, pc)
	e.contextConst(nativeabi.PayloadOffset, payload)
	e.rawStatus(status)
}

// Parameters are copied completely before the child becomes live. Zero only
// the remaining slots, at most 4KiB between cancellation checks. The caller has
// spilled all registers; canceled partial children are outside the live chain.
func (e *functionEmitter) callZero(slots, parameters uint32, cancelled int) {
	slots -= parameters
	if slots == 0 {
		return
	}
	if e.a.arch == "arm64" && slots <= 4 && (uint64(parameters)+uint64(slots))*16 <= 512 {
		base := uint32(e.callReg(4)) << 5
		for i := uint32(0); i < slots; i++ {
			off := (parameters + i) * 16
			e.a.word(0xa9007c1f | (off/8)<<15 | base) // stp xzr, xzr, [x15, #off]
		}
		return
	}
	e.callZeroCursor(parameters)
	chunks, tail := slots/256, slots%256
	counter := byte(7)
	if e.a.arch == "amd64" {
		e.registerMove(e.callReg(7), e.callContext(), true)
		counter = 5
	}
	if chunks != 0 {
		e.callConst(counter, uint64(chunks))
		loop := e.a.label()
		e.a.mark(loop)
		e.callZeroChunk(256, true)
		e.callCancelled(cancelled)
		e.callAdvance(counter, -1)
		e.callTest(counter)
		e.branch(loop, "ne")
	}
	if tail != 0 {
		e.callZeroChunk(tail, false)
	}
}

func (e *functionEmitter) callZeroCursor(parameters uint32) {
	offset := uint64(parameters) * 16
	if offset == 0 {
		e.callMove(6, 4)
	} else if e.a.arch == "arm64" && offset <= 4095 {
		e.a.word(0x91000000 | uint32(offset)<<10 | uint32(e.callReg(4))<<5 | uint32(e.callReg(6)))
	} else {
		e.callConst(6, offset)
		e.callAdd(6, 6, 4)
	}
}

// Clear a bounded constant span and advance work cursor 6. On amd64 work
// register 7 retains the context while REP STOSQ temporarily uses RDI.
func (e *functionEmitter) callZeroChunk(n uint32, advance bool) {
	if e.a.arch == "amd64" {
		e.registerMove(7, e.callReg(6), true)
		e.a.xconst(1, uint64(n)*2)
		e.callZeroAMD64()
		return
	}
	e.a.word(0x4f00e400) // movi v0.16b, #0; all guest vectors were spilled.
	if blocks := n / 8; blocks != 0 {
		e.callConst(5, uint64(blocks))
		loop := e.a.label()
		e.a.mark(loop)
		for pair := uint32(0); pair < 4; pair++ {
			e.a.word(0xad000000 | pair*2<<15 | uint32(e.callReg(6))<<5) // stp q0,q0,[cursor,#pair*32]
		}
		e.callAdvance(6, 128)
		e.callAdvance(5, -1)
		e.callTest(5)
		e.branch(loop, "ne")
	}
	remaining := n % 8
	for pair := uint32(0); pair < remaining/2; pair++ {
		e.a.word(0xad000000 | pair*2<<15 | uint32(e.callReg(6))<<5)
	}
	if remaining%2 != 0 {
		e.a.word(0x3d800000 | (remaining-1)<<10 | uint32(e.callReg(6))<<5) // str q0,[cursor,#slot*16]
	}
	if advance && remaining != 0 {
		e.callAdvance(6, int(remaining)*16)
	}
}

func (e *functionEmitter) callZeroAMD64() {
	e.a.xconst(0, 0)
	e.a.bytes(0xf3, 0x48, 0xab) // rep stosq; RCX supplies the word count.
	e.registerMove(e.callReg(6), 7, true)
	e.registerMove(7, e.callReg(7), true)
}
