package codegen

import (
	"math"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

const (
	// MaxFastLeafSlots bounds the per-invocation stack headroom reserved for
	// register-only leaf calls.
	MaxFastLeafSlots = 64
	maxFastLeafCode  = 2048
)

var (
	arm64FastLeafSmallIntPool = [...]byte{1, 2, 3, 4, 5, 6, 7, 8, 19, 20, 21, 22, 23, 24, 25}
	arm64FastLeafLargeIntPool = [...]byte{19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 1, 2, 3, 4, 5, 6, 7, 8}
	arm64FastLeafFloatPool    = [...]byte{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 8, 9, 10, 11, 12, 13, 14, 15}
)

// CanFastLeaf reports whether f can be compiled with a register-only ARM64
// FastLeafEntry (args in x1..x8, result in x1, x19..x25 and v8..v15 callee-saved,
// zero CallRecord/CallView/arena-frame traffic, direct abort on Trap or sticky Poll).
func CanFastLeaf(arch string, f *slots.Function, config Config) bool {
	if arch != "arm64" || !config.Unmetered || !config.NativeFrameRegisters || !config.StickyCancel {
		return false
	}
	if f == nil || len(f.Code) == 0 || len(f.Code) > maxFastLeafCode || len(f.Slots) > MaxFastLeafSlots {
		return false
	}
	if len(f.Handlers) != 0 || len(f.Prompts) != 0 {
		return false
	}
	if len(f.Signature.Params) > 8 || len(f.Signature.Results) > 1 {
		return false
	}
	for _, p := range f.Signature.Params {
		if p != wasm.I32 && p != wasm.I64 {
			return false
		}
	}
	for _, r := range f.Signature.Results {
		if r != wasm.I32 && r != wasm.I64 {
			return false
		}
	}
	for _, t := range f.Slots {
		if t.IsReference() {
			return false
		}
	}
	if config.MemoryCount > 1 || len(config.SharedMemories) != 0 && config.SharedMemories[0] {
		return false
	}
	hasReturn := false
	for _, in := range f.Code {
		op := in.Op
		if op >= slots.ControlBase {
			kind := ir.TermKind(op - slots.ControlBase)
			switch kind {
			case ir.Return:
				hasReturn = true
			case ir.Trap:
			case ir.Jump, ir.If, ir.Table:
				for i := uint32(0); i < in.Count; i++ {
					if f.Edges[in.Extra+i].Count > 256 {
						return false
					}
				}
			default:
				return false
			}
			continue
		}
		if op == 0x23 || op == 0x24 {
			if _, _, ok := globalCell(f, in, config); !ok {
				return false
			}
			continue
		}
		if module.IsWideArithmetic(op) {
			continue
		}
		if !plainOpcode(op) {
			return false
		}
		if isMemoryAccess(op) && f.Sources[in.Source].Wasm.Memory != 0 {
			return false
		}
		if op == 0x3f && f.Sources[in.Source].Wasm.A != 0 {
			return false
		}
	}
	return hasReturn
}

func isARM64CalleeSavedGPR(r byte) bool {
	return r >= 19 && r <= 25
}

func isARM64FastLeafSavedGPR(r byte) bool {
	return r >= 19 && r <= 28
}

func isARM64CalleeSavedFPR(r byte) bool {
	return r >= 8 && r <= 15
}

// planFastLeafFrame inspects all register plans of a fast-leaf function to
// determine the exact subset of callee-saved registers (x19..x25, v8..v15) and
// whether a local stack spill frame is needed at all.
func (e *functionEmitter) planFastLeafFrame(regions map[int]memoryRegion) {
	var usedGPR [32]bool
	var usedFPR [32]bool
	recordPlan := func(p *registerPlan) {
		if p == nil {
			return
		}
		for _, r := range p.homes {
			if isARM64FastLeafSavedGPR(r) {
				usedGPR[r] = true
			}
		}
		for _, r := range p.floats {
			if isARM64CalleeSavedFPR(r) {
				usedFPR[r] = true
			}
		}
		for _, r := range p.vectors {
			if isARM64CalleeSavedFPR(r) {
				usedFPR[r] = true
			}
		}
	}
	recordPlan(e.currentRegisterPlan())
	for _, p := range e.allocationPlans {
		recordPlan(p)
	}
	for _, r := range regions {
		if r.values != nil {
			for _, p := range r.values.plans {
				recordPlan(p)
			}
		}
	}
	for r := byte(19); r <= 28; r++ {
		if usedGPR[r] {
			e.fastLeafSavedGPRs = append(e.fastLeafSavedGPRs, r)
		}
	}
	for r := byte(8); r <= 15; r++ {
		if usedFPR[r] {
			e.fastLeafSavedFPRs = append(e.fastLeafSavedFPRs, r)
		}
	}
	needsFrame := e.allocationPlans != nil || len(regions) != 0
	if !needsFrame {
		for s, typ := range e.f.Slots {
			slot := slots.Slot(s)
			if typ == wasm.V128 {
				if _, ok := e.vectorRegisters[slot]; !ok {
					needsFrame = true
					break
				}
			} else if typ == wasm.F32 || typ == wasm.F64 {
				if _, ok := e.floatRegisters[slot]; !ok {
					needsFrame = true
					break
				}
			} else {
				if _, ok := e.registers[slot]; !ok {
					needsFrame = true
					break
				}
			}
		}
	}
	if !needsFrame {
		for _, in := range e.f.Code {
			if module.IsWideArithmetic(in.Op) || (in.Op == 0x1b || in.Op == 0x1c) && (e.f.Slots[in.Dst] == wasm.F32 || e.f.Slots[in.Dst] == wasm.F64 || e.f.Slots[in.Dst] == wasm.V128) {
				needsFrame = true
				break
			}
		}
	}
	e.fastLeafNeedsFrame = needsFrame
	if needsFrame {
		e.fastLeafSpillBytes = uint32(len(e.f.Slots)) * 16
	}
	gprCount := len(e.fastLeafSavedGPRs)
	if needsFrame {
		gprCount++ // also preserve caller's x12
	}
	e.fastLeafGPRBytes = uint32(((gprCount + 1) / 2) * 16)
	e.fastLeafFPRBytes = uint32(len(e.fastLeafSavedFPRs)) * 16
	e.fastLeafTotalStack = e.fastLeafSpillBytes + e.fastLeafGPRBytes + e.fastLeafFPRBytes
	e.fastLeafPlanned = true
	for pc, in := range e.f.Code {
		if in.Op == slots.ControlBase+uint32(ir.Return) {
			e.fastLeafRetPC = uint32(pc)
			if in.Count == 1 {
				e.fastLeafRetSlot = e.f.Args[in.Extra]
			}
			break
		}
	}
}

func (e *functionEmitter) fastLeafSaveRegs() []byte {
	regs := make([]byte, 0, len(e.fastLeafSavedGPRs)+1)
	if e.fastLeafNeedsFrame {
		regs = append(regs, 12)
	}
	regs = append(regs, e.fastLeafSavedGPRs...)
	return regs
}

func (e *functionEmitter) emitFastLeafPrologue() {
	a := e.a
	if e.fastLeafTotalStack != 0 {
		// sub sp, sp, #totalStack (totalStack <= 1216 <= 4095, 16-byte aligned).
		a.word(0xd10003ff | e.fastLeafTotalStack<<10)
	}
	regs := e.fastLeafSaveRegs()
	off := e.fastLeafSpillBytes
	for i := 0; i < len(regs); i += 2 {
		if i+1 < len(regs) && off <= 504 {
			a.word(0xa90003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i])) // stp r1, r2, [sp, #off]
			off += 16
		} else {
			a.word(0xf90003e0 | (off/8)<<10 | uint32(regs[i])) // str r1, [sp, #off]
			off += 8
			if i+1 < len(regs) {
				a.word(0xf90003e0 | (off/8)<<10 | uint32(regs[i+1]))
				off += 8
			}
		}
	}
	foff := e.fastLeafSpillBytes + e.fastLeafGPRBytes
	for i := 0; i < len(e.fastLeafSavedFPRs); i += 2 {
		if i+1 < len(e.fastLeafSavedFPRs) && foff <= 1008 {
			a.word(0xad0003e0 | (foff/16)<<15 | uint32(e.fastLeafSavedFPRs[i+1])<<10 | uint32(e.fastLeafSavedFPRs[i])) // stp q1, q2, [sp, #foff]
			foff += 32
		} else {
			a.word(0x3d8003e0 | (foff/16)<<10 | uint32(e.fastLeafSavedFPRs[i])) // str q1, [sp, #foff]
			foff += 16
			if i+1 < len(e.fastLeafSavedFPRs) {
				a.word(0x3d8003e0 | (foff/16)<<10 | uint32(e.fastLeafSavedFPRs[i+1]))
				foff += 16
			}
		}
	}
	if e.fastLeafNeedsFrame {
		a.word(0x910003ec) // mov x12, sp
	}
}

func (e *functionEmitter) emitFastLeafEpilogue() {
	a := e.a
	foff := e.fastLeafSpillBytes + e.fastLeafGPRBytes
	for i := 0; i < len(e.fastLeafSavedFPRs); i += 2 {
		if i+1 < len(e.fastLeafSavedFPRs) && foff <= 1008 {
			a.word(0xad4003e0 | (foff/16)<<15 | uint32(e.fastLeafSavedFPRs[i+1])<<10 | uint32(e.fastLeafSavedFPRs[i])) // ldp q1, q2, [sp, #foff]
			foff += 32
		} else {
			a.word(0x3dc003e0 | (foff/16)<<10 | uint32(e.fastLeafSavedFPRs[i])) // ldr q1, [sp, #foff]
			foff += 16
			if i+1 < len(e.fastLeafSavedFPRs) {
				a.word(0x3dc003e0 | (foff/16)<<10 | uint32(e.fastLeafSavedFPRs[i+1]))
				foff += 16
			}
		}
	}
	regs := e.fastLeafSaveRegs()
	off := e.fastLeafSpillBytes
	for i := 0; i < len(regs); i += 2 {
		if i+1 < len(regs) && off <= 504 {
			a.word(0xa94003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i])) // ldp r1, r2, [sp, #off]
			off += 16
		} else {
			a.word(0xf94003e0 | (off/8)<<10 | uint32(regs[i])) // ldr r1, [sp, #off]
			off += 8
			if i+1 < len(regs) {
				a.word(0xf94003e0 | (off/8)<<10 | uint32(regs[i+1]))
				off += 8
			}
		}
	}
	if e.fastLeafTotalStack != 0 {
		a.word(0x910003ff | e.fastLeafTotalStack<<10) // add sp, sp, #totalStack
	}
	a.word(0xd65f03c0) // ret
}

// emitFastLeafEntries emits the Go C-ABI wrapper (falling through from
// e.linkedStart), the generic LinkedEntry adapter, and FastLeafEntry (which
// falls straight through into pcs[0]).
func (e *functionEmitter) emitFastLeafEntries(initial *registerPlan) (linkedEntry, fastEntry int) {
	a := e.a
	previous := e.currentRegisterPlan()
	defer e.useRegisterPlan(previous)
	fastEntry = a.label()
	linkedEntry = a.label()

	// 1. Go C-ABI ordinary entry wrapper (already checked header + memory + RuntimeData).
	// Fast leaves have no resumable exits, so Continuation must be 0.
	a.compareBranch(e.bad, e.operandRegister(0), true, true)
	for i := range e.f.Signature.Params {
		e.callLoadPhys(byte(1+i), e.callFrame(), uint32(i)*16)
	}
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: fastEntry})
	a.word(0x94000000) // bl fastEntry
	if len(e.f.Signature.Results) == 1 {
		off := uint32(e.fastLeafRetSlot) * 16
		if off <= 504 {
			a.word(0xa9007c01 | (off/8)<<15 | uint32(e.callFrame())<<5) // stp x1, xzr, [x12, #off]
		} else {
			e.registerMove(e.callReg(0), 1, true)
			e.callStore(0, e.callFrame(), off)
			e.callConst(0, 0)
			e.callStore(0, e.callFrame(), off+8)
		}
	}
	e.contextConst(nativeabi.PayloadOffset, uint64(e.fastLeafRetPC))
	e.contextConst(nativeabi.ContinuationOffset, uint64(e.fastLeafRetPC))
	e.rawStatus(nativeabi.Return)

	// 2. Generic LinkedEntry adapter (for linkedTailCall, unexpanded callers, or
	// mixed-signature indirect calls). fastCallRecord already carries args in x1..xN.
	a.mark(linkedEntry)
	if !e.pinMemoryBase && e.usesMemory {
		e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
	}
	a.fixups = append(a.fixups, relocation{position: len(a.code), label: fastEntry})
	a.word(0x94000000) // bl fastEntry
	fallback := a.label()
	e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
	e.callBranchZero(2, fallback, false)
	e.callBranchZero(callTop, fallback, false)
	e.callMeta(true, true)
	if len(e.f.Signature.Results) == 1 {
		e.registerMove(e.callReg(1), 1, true) // mov x10, x1
	}
	if e.nativeFunction == 0 {
		e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
		e.callStore(0, e.callContext(), uint32(nativeabi.FunctionOffset))
	}
	a.word(0xa9400000 | (e.callRecordOffset(nativeabi.CallUsedOffset)/8)<<15 | 30<<10 | uint32(e.callReg(3))<<5 | uint32(e.callReg(callUsed))) // ldp x28, x30, [x14, #48]
	e.callAdvance(callDepth, -1)
	e.callAdvance(callTop, -1)
	a.word(0xd65f03c0) // ret
	a.mark(fallback)
	if len(e.f.Signature.Results) == 1 {
		off := uint32(e.fastLeafRetSlot) * 16
		if off <= 504 {
			a.word(0xa9007c01 | (off/8)<<15 | uint32(e.callFrame())<<5)
		} else {
			e.registerMove(e.callReg(0), 1, true)
			e.callStore(0, e.callFrame(), off)
			e.callConst(0, 0)
			e.callStore(0, e.callFrame(), off+8)
		}
	}
	e.contextConst(nativeabi.PayloadOffset, uint64(e.fastLeafRetPC))
	e.contextConst(nativeabi.ContinuationOffset, uint64(e.fastLeafRetPC))
	e.rawStatus(nativeabi.Return)

	// 3. FastLeafEntry (falls straight through into pcs[0]).
	a.mark(fastEntry)
	e.emitFastLeafPrologue()
	e.useRegisterPlan(nil)
	if e.allocationPlans != nil {
		initial = e.allocationPlans[0]
	}
	if e.fastLeafNeedsFrame {
		// Store spilled params to the local stack frame before moving x1..xN.
		for i := range e.f.Signature.Params {
			slot := slots.Slot(i)
			if !slotInPlan(initial, slot) {
				off := uint32(i) * 16
				a.word(0xa9007c00 | (off/8)<<15 | uint32(e.callFrame())<<5 | uint32(1+i)) // stp x(1+i), xzr, [x12, #i*16]
			}
		}
	}
	incoming := e.callArgumentPlan(initial)
	if e.usesMemory {
		if !e.pinMemoryBase {
			e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
		}
		if e.usesMemoryLength {
			e.callLoad(6, e.callContext(), uint32(nativeabi.MemorySizeOffset))
		}
	}
	e.reloadVectorConstants()
	e.prepareConstants()
	e.reloadRuntimeRegisters()
	incoming = e.callZeroEntryRegisters(initial, incoming)
	if e.fastLeafNeedsFrame {
		params := uint32(len(e.f.Signature.Params))
		zeroEnd := e.calleeZeroEnd(e.f)
		for i := params; i < zeroEnd; i++ {
			slot := slots.Slot(i)
			if slotInPlan(incoming, slot) {
				continue
			}
			off := i * 16
			if off <= 504 {
				a.word(0xa9007c1f | (off/8)<<15 | uint32(e.callFrame())<<5) // stp xzr, xzr, [x12, #off]
			} else {
				e.callConst(0, 0)
				e.callStore(0, e.callFrame(), off)
				e.callStore(0, e.callFrame(), off+8)
			}
		}
	}
	e.useRegisterPlan(incoming)
	e.transitionRegisters(initial)
	return linkedEntry, fastEntry
}

func slotInPlan(p *registerPlan, s slots.Slot) bool {
	if p == nil {
		return false
	}
	if _, ok := p.homes[s]; ok {
		return true
	}
	if _, ok := p.floats[s]; ok {
		return true
	}
	_, ok := p.vectors[s]
	return ok
}

func (e *functionEmitter) emitFastLeafReturn(in slots.Instruction) {
	if in.Count == 1 {
		src := e.frameRead(e.f.Args[in.Extra])
		if reg, ok := e.registers[src]; ok {
			e.registerMove(1, reg, true)
		} else if reg, ok := e.readDeadTempReg(src); ok {
			e.registerMove(1, reg, true)
		} else {
			e.callLoadPhys(1, e.callFrame(), uint32(src)*16)
		}
	}
	e.emitFastLeafEpilogue()
}

// spillCallerSavedBeforeFastLeaf spills only live caller-saved guest slots
// (leaving callee-saved x19..x25 and v8..v15 live in registers across bl).
func (e *functionEmitter) spillCallerSavedBeforeFastLeaf(pc int, dests []slots.Slot) {
	if len(e.registerSlots) == 0 {
		return
	}
	var scan functionEmitter
	canScan := pc+1 < len(e.f.Code) && (pc+1)%256 != 0 && !e.regionStarts[pc+1]
	if canScan {
		scan = functionEmitter{
			a:               e.a,
			f:               e.f,
			unmetered:       e.unmetered,
			guardedMemory:   e.guardedMemory,
			allocationPlans: e.allocationPlans,
			allocationLimit: e.allocationBlockEnd(pc + 1),
			pollCache:       e.ensurePollCache(),
		}
	}
	var live []slots.Slot
	for _, s := range e.registerSlots {
		if r, ok := e.registers[s]; ok && isARM64CalleeSavedGPR(r) {
			continue
		}
		if r, ok := e.floatRegisters[s]; ok && isARM64CalleeSavedFPR(r) {
			continue
		}
		if r, ok := e.vectorRegisters[s]; ok && isARM64CalleeSavedFPR(r) {
			continue
		}
		if !e.f.Slots[s].IsReference() && (slices.Contains(dests, s) || canScan && scan.overwrittenBeforeExit(pc+1, s)) {
			continue
		}
		live = append(live, s)
	}
	e.spillRegisterSlots(live)
}

func (e *functionEmitter) emitFastLeafArgs(args []slots.Slot) {
	var moveDsts [8]byte
	var moveSrcs [8]byte
	moveCount := 0
	var spilledMask uint8
	for i, slot := range args {
		if reg, ok := e.registers[e.frameRead(slot)]; ok {
			moveDsts[moveCount], moveSrcs[moveCount] = byte(1+i), reg
			moveCount++
		} else {
			spilledMask |= 1 << uint(i)
		}
	}
	if moveCount != 0 {
		e.emitParallelMoves(moveDsts[:moveCount], moveSrcs[:moveCount], 9)
	}
	for i, slot := range args {
		if spilledMask&(1<<uint(i)) == 0 {
			continue
		}
		e.callLoadPhys(byte(1+i), e.callFrame(), uint32(slot)*16)
	}
}

func (e *functionEmitter) restoreAfterFastLeaf(pc int, result slots.Slot, callerPlan *registerPlan) {
	resumePlan := callerPlan
	if e.allocationPlans != nil {
		resumePlan = e.allocationPlans[pc+1]
	}
	incoming := e.installCalleeSavedResult(callerPlan, resumePlan, result, 1, true, pc+1)
	if e.usesMemory && (!e.memoryViews || e.sharedDefaultMemory) {
		if !e.pinMemoryBase {
			e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
		}
		if e.usesMemoryLength {
			e.callLoad(6, e.callContext(), uint32(nativeabi.MemorySizeOffset))
		}
	}
	e.reloadVectorConstants()
	e.prepareConstants()
	e.reloadRuntimeRegisters()
	e.prepareHeapCaches()
	e.useRegisterPlan(incoming)
	e.transitionRegistersAt(resumePlan, pc+1)
}

// linkedFastLeafCall emits a direct register-only call (bl target.FastLeafEntry)
// with zero CallRecord/CallView/frame setup and full preservation of x19..x25/v8..v15.
func (e *functionEmitter) linkedFastLeafCall(pc int, callee *slots.Function) bool {
	if !e.unmetered || !e.frameRegisters || !e.config.StickyCancel || e.a.arch != "arm64" || callee == nil {
		return false
	}
	in := e.f.Code[pc]
	count := in.Count
	if int(count) != len(callee.Signature.Params) || count > 8 || len(callee.Signature.Results) > 1 {
		return false
	}
	resultsCount := len(callee.Signature.Results)
	end := uint64(in.Extra) + uint64(count) + uint64(resultsCount)
	if end > uint64(len(e.f.Args)) {
		return false
	}
	args := e.f.Args[in.Extra : in.Extra+count]
	dests := e.f.Args[in.Extra+count : uint32(end)]
	result := slots.NoSlot
	if resultsCount == 1 {
		result = dests[0]
	}
	callerPlan := e.currentRegisterPlan()
	e.spillCallerSavedBeforeFastLeaf(pc, dests)
	e.emitFastLeafArgs(args)
	target := e.f.Sources[in.Source].Wasm.A
	jump := e.a.label()
	e.a.mark(jump)
	e.a.fixups = append(e.a.fixups, relocation{position: len(e.a.code), label: e.start})
	e.a.word(0x94000000) // bl target.FastLeafEntry
	e.fastLeafRelocations = append(e.fastLeafRelocations, linkedRelocation{jump, target})
	e.restoreAfterFastLeaf(pc, result, callerPlan)
	e.inlineSlots = max(e.inlineSlots, uint32(len(callee.Slots)))
	e.inlineFrames = max(e.inlineFrames, 1)
	return true
}

// linkedFastLeafIndirect emits a register-only indirect call when every
// module-defined function matching the call's signature is a FastLeaf.
func (e *functionEmitter) linkedFastLeafIndirect(pc int, config Config) bool {
	if !e.unmetered || !e.frameRegisters || !e.config.StickyCancel || e.a.arch != "arm64" || !config.SharedFastDispatch {
		return false
	}
	count := uint32(len(config.LinkedSignatures))
	if count == 0 || count > config.FunctionCount {
		return false
	}
	in := e.f.Code[pc]
	source := e.f.Sources[in.Source].Wasm
	if uint64(source.A) >= uint64(len(config.FastLeafIndirectSigs)) || !config.FastLeafIndirectSigs[source.A] {
		return false
	}
	if in.Count == 0 || in.Count-1 > 8 {
		return false
	}
	resultsCount := len(e.f.Sources[in.Source].Outputs)
	if resultsCount > 1 || uint64(in.Extra)+uint64(in.Count)+uint64(resultsCount) > uint64(len(e.f.Args)) {
		return false
	}
	first := config.FunctionCount - count
	offset, valid := nativeabi.TablePairOffset(config.FunctionCount, source.B)
	if in.Op == 0x11 && !valid {
		return false
	}
	fallback := e.a.label()
	e.callLoad(2, e.callContext(), uint32(nativeabi.RuntimeDataOffset))
	e.callBranchZero(2, fallback, false)
	input := e.f.Args[in.Extra+in.Count-1]
	if in.Op == 0x11 {
		narrowIdx := e.f.Slots[input] != wasm.I64
		if reg, ok := e.registers[e.frameRead(input)]; ok {
			e.registerMove(e.callReg(0), reg, !narrowIdx)
		} else {
			e.callMemory(0, e.callFrame(), uint32(input)*16, false, narrowIdx)
		}
		lenReg, hasLen := e.runtimeRegisters[uint32(offset)]
		baseReg, hasBase := e.runtimeRegisters[uint32(offset+8)]
		if hasLen && hasBase {
			e.a.word(0xeb00001f | uint32(lenReg)<<16 | uint32(e.callReg(0))<<5) // cmp x9, xLen
			e.branch(fallback, "hs")
			e.a.word(0xf8607800 | uint32(e.callReg(0))<<16 | uint32(baseReg)<<5 | uint32(e.callReg(0))) // ldr x9, [xBase, x9, lsl #3]
		} else {
			e.callPair(1, 3, e.callReg(2), uint32(offset), false)
			e.callCompare(0, 1)
			e.branch(fallback, "hs")
			e.a.word(0xf8607800 | uint32(e.callReg(0))<<16 | uint32(e.callReg(3))<<5 | uint32(e.callReg(0))) // ldr x9, [x14, x9, lsl #3]
		}
	} else {
		if reg, ok := e.registers[e.frameRead(input)]; ok {
			e.registerMove(e.callReg(0), reg, true)
		} else {
			e.callLoad(0, e.callFrame(), uint32(input)*16)
		}
	}
	// Use x13 (callReg(7)) for funcref and x14 (callReg(3), never a guest reg
	// when hasIndirectCalls is true) for delta, then hand delta to x11 once
	// RuntimeData is done, keeping x15, x16, and x17 completely untouched.
	e.callMove(7, 0) // x13 = funcref
	if r, ok := e.runtimeRegisters[first*8]; ok {
		e.a.word(0xcb000000 | uint32(r)<<16 | uint32(e.callReg(0))<<5 | uint32(e.callReg(0))) // sub x9, x9, xFirst
	} else {
		e.callLoad(1, e.callReg(2), first*8)
		e.callSubtract(0, 1)
	}
	e.callMove(3, 0) // x14 = delta
	e.callCompareImm(0, uint64(count))
	e.branch(fallback, "hs")
	if first != 0 {
		if first <= 4095 {
			e.a.word(0x91000000 | first<<10 | uint32(e.callReg(0))<<5 | uint32(e.callReg(0)))
		} else {
			e.callConst(1, uint64(first))
			e.callAdd(0, 0, 1)
		}
	}
	e.callIndexedLoad8(0, 2)
	e.callCompare(0, 7)
	e.branch(fallback, "ne")
	e.callMove(2, 3)              // x11 = delta (RuntimeData no longer needed)
	e.sharedFastDispatchAddress() // sets x10 = fastDispatchBase (clobbers x14)
	// 8-byte rows: rowPtr (x10) = x10 + x11<<3.
	e.a.word(0x8b000c00 | uint32(e.callReg(2))<<16 | uint32(e.callReg(1))<<5 | uint32(e.callReg(1))) // add x10, x10, x11, lsl #3
	e.callMemory(0, e.callReg(1), 0, false, true)                                                    // ldr w9, [x10, #0] (sig)
	e.callCompareImm(0, uint64(config.LinkedTypeLabels[source.A]))
	e.branch(fallback, "ne")
	// Branch target is rowPtr + 4 in x10 (survives spill + emitFastLeafArgs!).
	e.a.word(0x91001000 | uint32(e.callReg(1))<<5 | uint32(e.callReg(1))) // add x10, x10, #4

	argCount := in.Count - 1
	args := e.f.Args[in.Extra : in.Extra+argCount]
	dests := e.f.Args[in.Extra+in.Count : in.Extra+in.Count+uint32(resultsCount)]
	result := slots.NoSlot
	if resultsCount == 1 {
		result = dests[0]
	}
	callerPlan := e.currentRegisterPlan()
	e.spillCallerSavedBeforeFastLeaf(pc, dests)
	e.emitFastLeafArgs(args)
	e.a.word(0xd63f0000 | uint32(e.callReg(1))<<5) // blr x10
	e.restoreAfterFastLeaf(pc, result, callerPlan)
	e.inlineSlots = max(e.inlineSlots, config.MaxFastLeafSlots)
	e.inlineFrames = max(e.inlineFrames, 1)

	e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
		label: fallback, pc: uint32(pc), cont: uint32(pc + 1), source: source.Offset,
		status: nativeabi.Call, raw: false, registers: callerPlan,
	})
	return true
}

func (e *functionEmitter) sharedFastDispatchAddress() {
	label := e.a.label()
	e.a.mark(label)
	e.fastDispatchRelocations = append(e.fastDispatchRelocations, label)
	e.a.word(0x1000000a) // adr x10, .
	e.a.word(0x5280000e) // movz w14, #0
	e.a.word(0x72a0000e) // movk w14, #0, lsl #16
	e.a.word(0x8b0e014a) // add x10, x10, x14
}

// FastDispatchRowBytes returns the byte stride of one ARM64 fast-leaf dispatch row.
const FastDispatchRowBytes = 8

// FastLeafDispatchTable emits 8-byte ARM64 dispatch rows [sig, b FastLeafEntry]
// for defined functions. Non-fast-leaf entries carry a sentinel signature (^uint32(0))
// and a trap-safe branch so only proven FastLeaf callees can pass the sig check.
func FastLeafDispatchTable(arch string, config Config, fastTargets map[uint32]bool) ([]byte, []CallRelocation, error) {
	if arch != "arm64" {
		return nil, nil, wasm.ErrUnsupported
	}
	count := uint32(len(config.LinkedSignatures))
	if count == 0 || count > config.FunctionCount || uint64(count)*FastDispatchRowBytes > math.MaxUint32 {
		return nil, nil, wasm.ErrInvalid
	}
	first := config.FunctionCount - count
	a := &assembler{arch: arch}
	var relocs []CallRelocation
	for i, sig := range config.LinkedSignatures {
		fnIdx := first + uint32(i)
		if fastTargets[fnIdx] {
			a.word(sig)
			pos := uint32(len(a.code))
			a.word(0x14000000) // b target.FastLeafEntry (patched by LinkCalls)
			relocs = append(relocs, CallRelocation{Offset: pos, Function: fnIdx})
		} else {
			a.word(^uint32(0)) // sentinel: never matches valid TypeLabel
			a.word(0xd4200000) // brk #0 (unreachable)
		}
	}
	return a.code, relocs, nil
}
