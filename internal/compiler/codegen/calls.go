package codegen

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type CallRelocation struct{ Offset, Function uint32 }
type nativeCallResume struct {
	label, pc    int
	plan         *registerPlan
	callerPlan   *registerPlan
	result       slots.Slot
	storeResult  bool
	noPrefix     bool
	preserveCS   bool
	destinations []slots.Slot
}
type linkedRelocation struct {
	label  int
	target uint32
}

// The first two non-floating parameter positions of short private calls can
// retain their low words in work registers 5/6 through metadata publication
// (and position 2 in work register 7 on unmetered ARM64 frame-register bodies).
// Their complete canonical frame copies remain authoritative at every exit.
func (e *functionEmitter) fastArgRegister(count, index int, typ wasm.ValueType) (byte, bool) {
	if !e.fastCallRecord() || count > 8 || index >= 8 || (typ != wasm.I32 && typ != wasm.I64) {
		return 0, false
	}
	return byte(1 + index), true
}

// calleeZeroEnd returns the exclusive slot upper bound that must be zeroed on
// entry to callee. Unmetered functions without handlers/prompts only need
// declared non-param locals and reference-typed temporary slots zeroed.
func (e *functionEmitter) calleeZeroEnd(callee *slots.Function) uint32 {
	total := uint32(len(callee.Slots))
	if !e.unmetered || len(callee.Handlers) != 0 || len(callee.Prompts) != 0 {
		return total
	}
	end := max(callee.LocalCount, uint32(len(callee.Signature.Params)))
	if end > total {
		end = total
	}
	for i := int(end); i < len(callee.Slots); i++ {
		if callee.Slots[i].IsReference() {
			end = uint32(i) + 1
		}
	}
	return end
}

// emitParallelMoves copies srcs[i] -> dsts[i] simultaneously using scratch as
// cycle-breaker. All dsts must be distinct and disjoint from scratch.
func (e *functionEmitter) emitParallelMoves(dsts, srcs []byte, scratch byte) {
	var d [24]byte
	var s [24]byte
	n := 0
	for i := range dsts {
		if dsts[i] != srcs[i] {
			d[n], s[n] = dsts[i], srcs[i]
			n++
		}
	}
	for n > 0 {
		moved := false
		for i := 0; i < n; i++ {
			blocked := false
			for j := 0; j < n; j++ {
				if j != i && s[j] == d[i] {
					blocked = true
					break
				}
			}
			if !blocked {
				e.registerMove(d[i], s[i], true)
				n--
				d[i], s[i] = d[n], s[n]
				moved = true
				break
			}
		}
		if !moved {
			cycleReg := d[0]
			e.registerMove(scratch, cycleReg, true)
			for j := 0; j < n; j++ {
				if s[j] == cycleReg {
					s[j] = scratch
				}
			}
		}
	}
}

// emitParallelFloatMoves copies 128-bit FP/SIMD registers srcs[i] -> dsts[i]
// simultaneously using scratch (v0/xmm0) as cycle-breaker.
func (e *functionEmitter) emitParallelFloatMoves(dsts, srcs []byte, scratch byte) {
	var d [32]byte
	var s [32]byte
	n := 0
	for i := range dsts {
		if dsts[i] != srcs[i] {
			d[n], s[n] = dsts[i], srcs[i]
			n++
		}
	}
	for n > 0 {
		moved := false
		for i := 0; i < n; i++ {
			blocked := false
			for j := 0; j < n; j++ {
				if j != i && s[j] == d[i] {
					blocked = true
					break
				}
			}
			if !blocked {
				e.vectorMove(d[i], s[i])
				n--
				d[i], s[i] = d[n], s[n]
				moved = true
				break
			}
		}
		if !moved {
			cycleReg := d[0]
			e.vectorMove(scratch, cycleReg)
			for j := 0; j < n; j++ {
				if s[j] == cycleReg {
					s[j] = scratch
				}
			}
		}
	}
}

// callLoadPhys loads a 64-bit value at [base, #offset] into physical ARM64
// register dst without touching x16/x17.
func (e *functionEmitter) callLoadPhys(dst, base byte, offset uint32) {
	if offset>>3 >= 4096 {
		e.a.aconst(uint32(e.callReg(7)), uint64(offset), true)
		e.a.word(0x8b000000 | uint32(e.callReg(7))<<16 | uint32(base)<<5 | uint32(e.callReg(7)))
		base, offset = e.callReg(7), 0
	}
	e.a.word(0xf9400000 | (offset>>3)<<10 | uint32(base)<<5 | uint32(dst))
}

func (e *functionEmitter) callArgumentRegister(count, index int, typ wasm.ValueType) (byte, bool) {
	if !e.frameRegisters || count > 8 || typ == wasm.F32 || typ == wasm.F64 || typ == wasm.V128 {
		return 0, false
	}
	if e.fastCallRecord() {
		return 0, false
	}
	if index < 2 {
		return byte(5 + index), true
	}
	return 0, false
}

func chunkByte(chunks [][]byte, shift uint, pos uint64) byte {
	return chunks[pos>>shift][pos&((1<<shift)-1)]
}

func chunkUint32(chunks [][]byte, shift uint, pos uint64) uint32 {
	mask := uint64(1<<shift) - 1
	ci, co := pos>>shift, pos&mask
	if co+4 <= uint64(len(chunks[ci])) {
		return binary.LittleEndian.Uint32(chunks[ci][co:])
	}
	var b [4]byte
	for i := uint64(0); i < 4; i++ {
		b[i] = chunkByte(chunks, shift, pos+i)
	}
	return binary.LittleEndian.Uint32(b[:])
}

func chunkPutUint32(chunks [][]byte, shift uint, pos uint64, v uint32) {
	mask := uint64(1<<shift) - 1
	ci, co := pos>>shift, pos&mask
	if co+4 <= uint64(len(chunks[ci])) {
		binary.LittleEndian.PutUint32(chunks[ci][co:], v)
		return
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	for i := uint64(0); i < 4; i++ {
		p := pos + i
		chunks[p>>shift][p&mask] = b[i]
	}
}

// LinkCallsChunks resolves compiler-owned body branches across fixed-size code
// chunks (each full chunk of size 1<<chunkShift, final chunk <= 1<<chunkShift).
func LinkCallsChunks(arch string, chunks [][]byte, chunkShift uint, totalLen uint64, relocations []CallRelocation, targets map[uint32]uint32) error {
	for _, r := range relocations {
		target, ok := targets[r.Function]
		if !ok || uint64(target) >= totalLen {
			return wasm.ErrInvalid
		}
		pos := uint64(r.Offset)
		switch arch {
		case "amd64":
			if pos+5 > totalLen {
				return wasm.ErrInvalid
			}
			if op := chunkByte(chunks, chunkShift, pos); op != 0xe9 && op != 0xe8 {
				return wasm.ErrInvalid
			}
			delta := int64(target) - int64(pos) - 5
			if delta < math.MinInt32 || delta > math.MaxInt32 {
				return wasm.ErrLimit
			}
		case "arm64":
			if pos%4 != 0 || target%4 != 0 || pos+4 > totalLen {
				return wasm.ErrInvalid
			}
			op := chunkUint32(chunks, chunkShift, pos) >> 26
			if op != 5 && op != 37 {
				return wasm.ErrInvalid
			}
			delta := int64(target) - int64(pos)
			if delta < -(1<<27) || delta >= 1<<27 {
				return wasm.ErrLimit
			}
		default:
			return wasm.ErrUnsupported
		}
	}
	for _, r := range relocations {
		pos := uint64(r.Offset)
		delta := int64(targets[r.Function]) - int64(pos)
		if arch == "amd64" {
			chunkPutUint32(chunks, chunkShift, pos+1, uint32(delta-5))
		} else {
			op := chunkUint32(chunks, chunkShift, pos) & 0xfc000000
			chunkPutUint32(chunks, chunkShift, pos, op|uint32(delta/4)&0x3ffffff)
		}
	}
	return nil
}

// LinkCalls resolves compiler-owned body branches after module layout. Validate
// every relocation before changing the unpublished code buffer.
func LinkCalls(arch string, code []byte, relocations []CallRelocation, targets map[uint32]uint32) error {
	for _, r := range relocations {
		target, ok := targets[r.Function]
		if !ok || uint64(target) >= uint64(len(code)) {
			return wasm.ErrInvalid
		}
		pos := uint64(r.Offset)
		switch arch {
		case "amd64":
			if pos+5 > uint64(len(code)) || (code[pos] != 0xe9 && code[pos] != 0xe8) {
				return wasm.ErrInvalid
			}
			delta := int64(target) - int64(pos) - 5
			if delta < math.MinInt32 || delta > math.MaxInt32 {
				return wasm.ErrLimit
			}
		case "arm64":
			if pos%4 != 0 || target%4 != 0 || pos+4 > uint64(len(code)) {
				return wasm.ErrInvalid
			}
			op := binary.LittleEndian.Uint32(code[pos:]) >> 26
			if op != 5 && op != 37 {
				return wasm.ErrInvalid
			}
			delta := int64(target) - int64(pos)
			if delta < -(1<<27) || delta >= 1<<27 {
				return wasm.ErrLimit
			}
		default:
			return wasm.ErrUnsupported
		}
	}
	for _, r := range relocations {
		delta := int64(targets[r.Function]) - int64(r.Offset)
		if arch == "amd64" {
			binary.LittleEndian.PutUint32(code[r.Offset+1:], uint32(delta-5))
		} else {
			op := binary.LittleEndian.Uint32(code[r.Offset:]) & 0xfc000000
			binary.LittleEndian.PutUint32(code[r.Offset:], op|uint32(delta/4)&0x3ffffff)
		}
	}
	return nil
}

func (e *functionEmitter) callAddFrame(n byte) {
	r, base := e.callReg(n), e.callFrame()
	if e.a.arch == "amd64" {
		e.a.bytes(0x48|(base>>3)<<2|r>>3, 0x01, 0xc0|(base&7)<<3|r&7)
	} else {
		e.a.word(0x8b000000 | uint32(base)<<16 | uint32(r)<<5 | uint32(r))
	}
}

// Copy indexed complete values. Work registers 3/4 retain parent metadata and
// destination frame, 6/7 walk immutable source/destination index tables.
func (e *functionEmitter) callCopy(count uint32, cancelled int) {
	if count == 0 {
		return
	}
	e.callConst(5, uint64(count))
	loop := e.a.label()
	e.a.mark(loop)
	e.callMemory(0, e.callReg(6), 0, false, true)
	e.callAdvance(6, 4)
	e.callShift(0, 4)
	e.callAddFrame(0)
	e.callPair(1, 2, e.callReg(0), 0, false)
	e.callMemory(0, e.callReg(7), 0, false, true)
	e.callAdvance(7, 4)
	e.callShift(0, 4)
	e.callAdd(0, 0, 4)
	e.callPair(1, 2, e.callReg(0), 0, true)
	e.callCancelled(cancelled)
	e.callAdvance(5, -1)
	e.callTest(5)
	e.branch(loop, "ne")
}
func (e *functionEmitter) callPlan(label int, indices []slots.Slot) {
	e.a.mark(label)
	e.callIndices(indices)
}

func (e *functionEmitter) callIndices(indices []slots.Slot) {
	for _, slot := range indices {
		e.a.dataWord(uint32(slot))
	}
}

// Linked callers have checked depth, slot quotas and physical arena capacity.
// The shared runtime view was validated at the ordinary entry and cannot move
// inside this native run. Restore frame/root state and the compiler-known PC
// directly, without reloading a just-written continuation from memory.
func (e *functionEmitter) callEntryFrame(pc uint64) {
	e.registerMove(e.callFrame(), e.callReg(4), true)
	// Ordinary entry established root map zero for this native run. Private
	// calls never change it; every body uses the same conservative root map.
	// Frame-register bodies enter emitCallStart / emitCallResumes directly
	// without dispatching on operand register 0.
	if !e.frameRegisters {
		e.constant(0, pc)
	}
}

func (e *functionEmitter) linkedCall(pc int, callee *slots.Function) bool {
	return e.linkedCallBody(pc, callee, 0, true)
}

func (e *functionEmitter) linkedCallBody(pc int, callee *slots.Function, indirectFallback int, preserveRegs bool) bool {
	in := e.f.Code[pc]
	indirect := in.Op == 0x11 || in.Op == 0x14
	count := in.Count
	if indirect {
		count--
	} else if callee == nil || int(count) != len(callee.Signature.Params) || int(count) > len(callee.Slots) {
		return false
	}
	resultsCount := e.f.SourceOutputs(in.Source)
	if callee != nil {
		resultsCount = len(callee.Signature.Results)
	}
	end := uint64(in.Extra) + uint64(in.Count) + uint64(resultsCount)
	if end > uint64(len(e.f.Args)) {
		return false
	}
	a := e.a
	fallback := indirectFallback
	if !indirect {
		fallback = a.label()
	}
	cancelled, resume := a.label(), a.label()
	inputs, parameters := a.label(), a.label()
	if e.nativeFunction == 0 {
		// Wasm function indices occupy one word in the private call record.
		// Reject a malformed standalone context instead of truncating its ID.
		e.callMemory(0, e.callContext(), uint32(nativeabi.FunctionOffset)+4, false, true)
		e.callBranchZero(0, fallback, true)
	}
	e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
	e.callBranchZero(2, fallback, false)
	if !e.nativeCallLimits {
		e.callLoad(1, e.callReg(2), nativeabi.CallCapacityOffset)
		if e.frameRegisters {
			e.callCompare(callTop, 1)
		} else {
			e.callTopLoad(0)
			e.callCompare(0, 1)
		}
		e.branch(fallback, "hs")
	}
	pairedLimits := e.a.arch == "arm64" && e.nativeCallLimits && e.frameRegisters
	if pairedLimits {
		// CallSlots (16) and CallDepth (24) are adjacent words in the call header.
		e.callPair(7, 1, e.callReg(2), nativeabi.CallSlotsOffset, false)
		e.callCompare(callDepth, 1)
	} else {
		e.callLoad(1, e.callReg(2), nativeabi.CallDepthOffset)
		if e.frameRegisters {
			e.callCompare(callDepth, 1)
		} else {
			e.callStateLoad(0, nativeabi.DepthOffset)
			e.callCompare(0, 1)
		}
	}
	e.branch(fallback, "hs")
	if e.a.arch == "arm64" && e.frameRegisters && !indirect {
		totalBytes := uint64(len(e.f.Slots)+len(callee.Slots)) * 16
		if totalBytes <= 4095 {
			a.word(0x91000000 | uint32(totalBytes)<<10 | uint32(e.callReg(callUsed))<<5 | uint32(e.callReg(0))) // add x9, x28, #totalBytes
		} else {
			e.callStateLoad(0, nativeabi.UsedOffset)
			e.callConst(1, totalBytes)
			e.callAdd(0, 0, 1)
		}
	} else if e.a.arch == "arm64" && e.frameRegisters && indirect {
		// callReg(5) = x16 already holds callee.Slots from linkedIndirect.
		if len(e.f.Slots) == 0 {
			e.callMove(0, 5)
		} else if len(e.f.Slots) <= 4095 {
			a.word(0x91000000 | uint32(len(e.f.Slots))<<10 | uint32(e.callReg(5))<<5 | uint32(e.callReg(0))) // add x9, x16, #callerSlots
		} else {
			e.callConst(0, uint64(len(e.f.Slots)))
			e.callAdd(0, 0, 5)
		}
		a.word(0x8b001000 | uint32(e.callReg(0))<<16 | uint32(e.callReg(callUsed))<<5 | uint32(e.callReg(0))) // add x9, x28, x9, lsl #4
	} else {
		e.callStateLoad(0, nativeabi.UsedOffset)
		if indirect {
			// callReg(5) holds callee.Slots from linkedIndirect.
			e.callConst(1, uint64(len(e.f.Slots)))
			e.callAdd(1, 1, 5)
			e.callShift(1, 4)
		} else {
			e.callConst(1, uint64(len(e.f.Slots)+len(callee.Slots))*16)
		}
		e.callAdd(0, 0, 1)
	}
	if pairedLimits {
		e.callCompare(7, 0)
	} else {
		e.callLoad(1, e.callReg(2), nativeabi.CallSlotsOffset)
		e.callCompare(1, 0)
	}
	e.branch(fallback, "lo")
	if !e.nativeCallLimits {
		e.callLoad(1, e.callContext(), uint32(nativeabi.CapacityOffset))
		e.callCompare(1, 0)
		e.branch(fallback, "lo")
	}
	if indirect {
		// Save checked dispatch rowPtr once into scratch Payload[0] before
		// callZeroDynamic/callMeta overwrite callReg(3).
		e.callStore(3, e.callContext(), uint32(nativeabi.PayloadOffset))
	}
	args := e.f.Args[in.Extra : in.Extra+count]
	dests := e.f.Args[in.Extra+in.Count : uint32(end)]
	zeroEnd := uint32(0)
	if !indirect {
		zeroEnd = e.calleeZeroEnd(callee)
	}
	needsCancelled := indirect || len(args) > 8 || !indirect && zeroEnd-count >= 256
	result := slots.NoSlot
	if e.frameRegisters && resultsCount == 1 {
		slot := e.f.Args[in.Extra+in.Count]
		if typ := e.f.Slots[slot]; typ != wasm.F32 && typ != wasm.F64 && typ != wasm.V128 {
			result = slot
		}
	}
	fastReturn := e.fastCallRecord()
	useRAS := fastReturn && (resultsCount == 0 || result != slots.NoSlot)
	preserveCS := e.calleeSavedCalls && useRAS
	callerPlan := e.currentRegisterPlan()
	var deferredCS []slots.Slot
	if !indirect || preserveRegs {
		canElideDead := e.unmetered && e.frameRegisters && len(e.f.Handlers) == 0 && len(e.f.Prompts) == 0 && (!needsCancelled || indirect && len(args) <= 8)
		if (canElideDead || preserveCS) && len(e.registerSlots) != 0 {
			var live []slots.Slot
			var scan functionEmitter
			canScan := canElideDead && pc+1 < len(e.f.Code) && (pc+1)%256 != 0 && !e.regionStarts[pc+1]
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
			var indirectInput slots.Slot = slots.NoSlot
			if indirect {
				indirectInput = e.f.Args[in.Extra+in.Count-1]
			}
			needsFrameArg := func(s slots.Slot) bool {
				for i, a := range args {
					if e.frameRead(a) != s && a != s {
						continue
					}
					if len(args) > 8 || !fastReturn {
						return true
					}
					if _, ok := e.fastArgRegister(len(args), i, e.f.Slots[a]); !ok {
						return true
					}
					if reg, ok := e.registers[e.frameRead(a)]; !ok || reg == 14 || reg == 15 || reg == 16 || reg == 17 {
						return true
					}
				}
				return false
			}
			for _, s := range e.registerSlots {
				if preserveCS {
					isCS := false
					if r, ok := e.registers[s]; ok && isARM64CalleeSavedGPR(r) {
						isCS = true
					} else if r, ok := e.floatRegisters[s]; ok && isARM64CalleeSavedFPR(r) {
						isCS = true
					} else if r, ok := e.vectorRegisters[s]; ok && isARM64CalleeSavedFPR(r) {
						isCS = true
					}
					if isCS {
						if needsFrameArg(s) {
							// Materialize into the frame for callCopy/non-carrier arg
							// loads while still keeping the callee-saved reg live.
							live = append(live, s)
						} else {
							deferredCS = append(deferredCS, s)
						}
						continue
					}
				}
				dead := canElideDead && !e.f.Slots[s].IsReference() && (slices.Contains(dests, s) || canScan && scan.overwrittenBeforeExit(pc+1, s))
				if dead && indirect && (s == indirectInput || slices.Contains(args, s)) {
					// If callZeroDynamic cancels, execution resumes at pc and
					// re-reads the indirect selector and arguments from the frame.
					dead = false
				}
				if dead && needsFrameArg(s) {
					dead = false
				}
				if !dead {
					live = append(live, s)
				}
			}
			e.spillRegisterSlots(live)
		} else {
			e.spillRegisters()
		}
	}
	if e.frameRegisters {
		// The current frame is already Arena+Used. Quotas above checked
		// the complete child before deriving its address from that frame.
		callerBytes := uint64(len(e.f.Slots)) * 16
		if e.a.arch == "arm64" && callerBytes <= 4095 {
			a.word(0x91000000 | uint32(callerBytes)<<10 | uint32(e.callFrame())<<5 | uint32(e.callReg(4))) // add x15, x12, #callerBytes
		} else {
			e.callConst(4, callerBytes)
			e.callAddFrame(4)
		}
	} else {
		e.callStateLoad(0, nativeabi.UsedOffset)
		e.callConst(1, uint64(len(e.f.Slots))*16)
		e.callAdd(0, 0, 1)
		e.callLoad(4, e.callContext(), uint32(nativeabi.ArenaOffset))
		e.callAdd(4, 4, 0)
	}
	clobberedX16 := indirect
	if indirect {
		// callReg(5) still holds callee.Slots (spillRegisters never touches callReg(5)).
		e.callZeroDynamic(count, cancelled)
	} else {
		if zeroEnd-count > 4 || (uint64(zeroEnd))*16 > 512 {
			clobberedX16 = true
		}
		e.callZero(zeroEnd, count, cancelled)
	}
	afterCall := 0
	if useRAS {
		afterCall = a.label()
	}
	emitCallRecord := func(haveView bool) {
		e.callMeta(false, haveView)
		if e.nativeFunction != 0 {
			// Both halves are compiler constants. Publish their complete packed
			// word with one store; the remaining record words stay full width.
			e.callConst(0, uint64(uint32(pc))<<32|(e.nativeFunction-1))
			e.callPair(0, callUsed, e.callReg(3), e.callRecordOffset(nativeabi.CallFunctionOffset), true)
		} else {
			e.callMemory(0, e.callContext(), uint32(nativeabi.FunctionOffset), false, true)
			e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallFunctionOffset), true, true)
			e.callConst(0, uint64(pc))
			e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallPCOffset), true, true)
			if e.frameRegisters {
				e.callStore(callUsed, e.callReg(3), e.callRecordOffset(nativeabi.CallUsedOffset))
			} else {
				e.callStateLoad(0, nativeabi.UsedOffset)
				e.callStore(0, e.callReg(3), e.callRecordOffset(nativeabi.CallUsedOffset))
			}
		}
		if useRAS {
			// afterCall lies a few instructions ahead; a single adr x13 suffices.
			a.addresses = append(a.addresses, addressRelocation{position: len(a.code), label: afterCall})
			a.word(0)
			e.callStore(7, e.callReg(3), e.callRecordOffset(nativeabi.CallResumeOffset))
		} else {
			e.callAddress(resume, 0)
			e.callStore(0, e.callReg(3), e.callRecordOffset(nativeabi.CallResumeOffset))
		}
	}
	if len(args) <= 8 {
		if fastReturn {
			// Publish call metadata before copying arguments so x1..x8
			// remain intact as argument carriers across the call transfer.
			emitCallRecord(true)
			var moveDsts [8]byte
			var moveSrcs [8]byte
			moveCount := 0
			var spilledMask uint8
			for i, slot := range args {
				typ := e.f.Slots[slot]
				if carrier, ok := e.fastArgRegister(len(args), i, typ); ok {
					if reg, resident := e.registers[e.frameRead(slot)]; resident && reg != 14 && reg != 15 && reg != 17 && reg != 16 {
						a.word(0xa9007c00 | (uint32(i)*2)<<15 | uint32(e.callReg(4))<<5 | uint32(reg)) // stp xReg, xzr, [x15, #i*16]
						moveDsts[moveCount], moveSrcs[moveCount] = carrier, reg
						moveCount++
					} else {
						spilledMask |= 1 << uint(i)
					}
					continue
				}
				e.callPair(0, 1, e.callFrame(), uint32(slot)*16, false)
				e.callPair(0, 1, e.callReg(4), uint32(i)*16, true)
			}
			if moveCount != 0 {
				e.emitParallelMoves(moveDsts[:moveCount], moveSrcs[:moveCount], 9)
			}
			for i, slot := range args {
				if spilledMask&(1<<uint(i)) == 0 {
					continue
				}
				carrier := byte(1 + i)
				e.callLoadPhys(carrier, e.callFrame(), uint32(slot)*16)
				a.word(0xa9007c00 | (uint32(i)*2)<<15 | uint32(e.callReg(4))<<5 | uint32(carrier)) // stp xCarrier, xzr, [x15, #i*16]
			}
		} else {
			for i, slot := range args {
				typ := e.f.Slots[slot]
				carrier, hasCarrier := e.callArgumentRegister(len(args), i, typ)
				low := byte(0)
				if hasCarrier && i != 2 {
					low = carrier
				}
				e.callPair(low, 1, e.callFrame(), uint32(slot)*16, false)
				e.callPair(low, 1, e.callReg(4), uint32(i)*16, true)
				if hasCarrier && i == 2 {
					e.callLoad(7, e.callReg(4), uint32(i)*16)
				}
			}
			emitCallRecord(true)
		}
	} else {
		clobberedX16 = true
		e.callAddress(inputs, 6)
		e.callAddress(parameters, 7)
		e.callCopy(count, cancelled)
		emitCallRecord(false)
	}
	if clobberedX16 && e.pinMemoryBase {
		e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
	}
	if e.frameRegisters {
		e.callAdvance(callTop, 1)
	} else {
		e.callTopLoad(0)
		e.callAdvance(0, 1)
		e.callStore(0, e.callReg(2), nativeabi.CallTopOffset)
	}
	e.callPushState()
	if !e.frameRegisters {
		e.contextConst(nativeabi.ContinuationOffset, 0)
	}
	inlineResume := useRAS && e.unmetered && len(args) <= 8
	resumePlan := callerPlan
	if e.allocationPlans != nil {
		resumePlan = e.allocationPlans[pc+1]
	}
	if e.calleeSavedCalls {
		coldResume := 0
		if preserveCS {
			coldResume = a.label()
			e.callResumes = append(e.callResumes, nativeCallResume{
				label: coldResume, pc: pc + 1, plan: resumePlan, result: result,
				storeResult: result != slots.NoSlot, noPrefix: true, preserveCS: false,
				destinations: dests,
			})
		}
		unwindLabel := e.registerCalleeSavedStub(callerPlan, coldResume, preserveCS)
		e.callAddress(unwindLabel, 7) // x13 = parentUnwind
	}
	if indirect {
		e.callLoad(1, e.callContext(), uint32(nativeabi.PayloadOffset))
		if e.nativeFunction == 0 {
			e.callMemory(0, e.callReg(1), 4, false, true)
			e.callStore(0, e.callContext(), uint32(nativeabi.FunctionOffset))
		}
		e.callAdvance(1, int(dispatchBranchOffset(e.a.arch)))
		e.callEntryFrame(0)
		if useRAS {
			a.word(0xd63f0000 | uint32(e.callReg(1))<<5) // blr x10
			a.mark(afterCall)
			if !inlineResume {
				a.branch(resume, false, 0)
			}
		} else {
			e.callJump(1)
		}
	} else {
		target := e.f.SourceA(in.Source)
		if e.nativeFunction == 0 {
			e.contextConst(nativeabi.FunctionOffset, uint64(target))
		}
		e.callEntryFrame(0)
		jump := a.label()
		a.mark(jump)
		if useRAS {
			a.fixups = append(a.fixups, relocation{position: len(a.code), label: e.start})
			a.word(0x94000000) // bl target
			e.linkedRelocations = append(e.linkedRelocations, linkedRelocation{jump, target})
			a.mark(afterCall)
			if !inlineResume {
				a.branch(resume, false, 0)
			}
		} else {
			a.branch(e.start, false, 0)
			e.linkedRelocations = append(e.linkedRelocations, linkedRelocation{jump, target})
		}
	}
	if inlineResume {
		e.emitCallResumeBody(nativeCallResume{
			label: resume, pc: pc + 1, plan: resumePlan, callerPlan: callerPlan, result: result,
			storeResult: result != slots.NoSlot, noPrefix: true, preserveCS: preserveCS,
			destinations: dests,
		}, true)
	} else if e.unmetered {
		e.callResumes = append(e.callResumes, nativeCallResume{
			label: resume, pc: pc + 1, plan: resumePlan, callerPlan: callerPlan, result: result,
			storeResult: useRAS && result != slots.NoSlot, noPrefix: useRAS, preserveCS: preserveCS,
			destinations: dests,
		})
	} else {
		e.callIndices(dests)
		a.mark(resume)
		e.callEntryFrame(uint64(pc + 1))
		a.branch(e.linkedStart, false, 0)
	}
	if len(args) > 8 {
		e.callPlan(inputs, args)
		a.mark(parameters)
		for i := range args {
			a.word(uint32(i))
		}
	}
	source := e.f.SourceOffset(in.Source)
	plan := callerPlan
	if needsCancelled {
		e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
			label: cancelled, pc: uint32(pc), cont: uint32(pc + 1), source: source,
			status: nativeabi.Call, raw: true, fence: true, registers: plan, deferred: deferredCS,
		})
	}
	e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
		label: fallback, pc: uint32(pc), cont: uint32(pc + 1), source: source,
		status: nativeabi.Call, raw: indirect && !preserveRegs, registers: plan,
	})
	return true
}

// linkedTailCall replaces the active private child frame in place without
// changing call depth or returning to the Go driver. Root frames (callTop==0)
// and large/metered frames fall back to the common runtime boundary so
// adoptNativeFrames keeps its root identity invariant.
func (e *functionEmitter) linkedTailCall(pc int, callee *slots.Function) bool {
	if !e.unmetered || !e.frameRegisters || callee == nil {
		return false
	}
	in := e.f.Code[pc]
	count := in.Count
	zeroEnd := e.calleeZeroEnd(callee)
	if int(count) != len(callee.Signature.Params) || int(count) > len(callee.Slots) ||
		count > 8 || uint64(in.Extra)+uint64(count) > uint64(len(e.f.Args)) ||
		zeroEnd-count >= 256 {
		return false
	}
	a := e.a
	fallback := a.label()
	e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
	e.callBranchZero(2, fallback, false)
	e.callBranchZero(callTop, fallback, false)
	if e.calleeSavedCalls {
		e.emitBranchIfAtEntrySP(fallback)
	}
	e.callStateLoad(0, nativeabi.UsedOffset)
	e.callConst(1, uint64(len(callee.Slots))*16)
	e.callAdd(0, 0, 1)
	e.callLoad(1, e.callReg(2), nativeabi.CallSlotsOffset)
	e.callCompare(1, 0)
	e.branch(fallback, "lo")
	if !e.nativeCallLimits {
		e.callLoad(1, e.callContext(), uint32(nativeabi.CapacityOffset))
		e.callCompare(1, 0)
		e.branch(fallback, "lo")
	}
	e.callCancelled(fallback)
	args := e.f.Args[in.Extra : in.Extra+count]
	if len(e.registerSlots) != 0 {
		var argSpills []slots.Slot
		for _, s := range e.registerSlots {
			if slices.Contains(args, s) {
				argSpills = append(argSpills, s)
			}
		}
		e.spillRegisterSlots(argSpills)
	}
	e.callMeta(true, true)
	// Mark the surviving parent record as having a tail-replaced child so frame
	// adoption validates result compatibility rather than the original target.
	e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallPCOffset), false, true)
	e.callConst(1, 1<<31)
	e.callOr(0, 1)
	e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallPCOffset), true, true)
	usedCycleRegs := e.tailMoveArgs(args)
	e.registerMove(e.callReg(4), e.callFrame(), true)
	e.callZero(zeroEnd, count, fallback)
	if e.fastCallRecord() {
		for i := range args {
			if carrier, ok := e.fastArgRegister(len(args), i, callee.Signature.Params[i]); ok {
				e.callLoadPhys(carrier, e.callFrame(), uint32(i)*16)
			}
		}
		if e.pinMemoryBase && (usedCycleRegs || zeroEnd-count > 4 || uint64(zeroEnd)*16 > 512) {
			e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
		}
	} else {
		for i := 0; i < len(args) && i < 3; i++ {
			if carrier, ok := e.callArgumentRegister(len(args), i, callee.Signature.Params[i]); ok {
				e.callLoad(carrier, e.callFrame(), uint32(i)*16)
			}
		}
	}
	target := e.f.SourceA(in.Source)
	if e.nativeFunction == 0 {
		e.contextConst(nativeabi.FunctionOffset, uint64(target))
	}
	e.callEntryFrame(0)
	if e.calleeSavedCalls {
		// Restore parent's x19..x25/v8..v15 and parentUnwind (x13) before tail jump.
		e.emitCalleeSavedEpilogue(true)
	}
	jump := a.label()
	a.mark(jump)
	a.branch(e.start, false, 0)
	e.linkedRelocations = append(e.linkedRelocations, linkedRelocation{jump, target})
	e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
		label: fallback, pc: uint32(pc), cont: uint32(pc), source: e.f.SourceOffset(in.Source),
		status: nativeabi.Call, registers: e.currentRegisterPlan(),
	})
	return true
}

// Move up to 8 16-byte arguments into slots 0..len(args)-1 of the current frame
// in place. Acyclic destinations copy first; any remaining subset is a disjoint
// union of cycles broken with work registers 5 and 6 before callZero.
func (e *functionEmitter) tailMoveArgs(args []slots.Slot) bool {
	var done [8]bool
	usedCycle := false
	for i, src := range args {
		if uint32(src) == uint32(i) {
			done[i] = true
		}
	}
	for {
		progressed := false
		for dst, src := range args {
			if done[dst] {
				continue
			}
			blocked := false
			for other, otherSrc := range args {
				if !done[other] && other != dst && uint32(otherSrc) == uint32(dst) {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			e.callPair(0, 1, e.callFrame(), uint32(src)*16, false)
			e.callPair(0, 1, e.callFrame(), uint32(dst)*16, true)
			done[dst] = true
			progressed = true
		}
		if !progressed {
			break
		}
	}
	for start := range args {
		if done[start] {
			continue
		}
		usedCycle = true
		e.callPair(5, 6, e.callFrame(), uint32(start)*16, false)
		cur := start
		for {
			next := int(args[cur])
			if next == start {
				e.callPair(5, 6, e.callFrame(), uint32(cur)*16, true)
				done[cur] = true
				break
			}
			e.callPair(0, 1, e.callFrame(), uint32(next)*16, false)
			e.callPair(0, 1, e.callFrame(), uint32(cur)*16, true)
			done[cur] = true
			cur = next
		}
	}
	return usedCycle
}

func (e *functionEmitter) linkedReturn(pc int) {
	a := e.a
	fallback, cancelled, sources := a.label(), a.label(), a.label()
	e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
	e.callBranchZero(2, fallback, false)
	if e.leafCallRegisters {
		if e.a.arch == "amd64" {
			a.bytes(0x48, 0x8b, 0x44, 0x24, 0x10) // mov rax, [rsp+16] (saved callTop)
		} else {
			a.word(0xf9400be9) // ldr x9, [sp, #16]
		}
		e.callBranchZero(0, fallback, false)
	} else if e.frameRegisters {
		e.callBranchZero(callTop, fallback, false)
	} else {
		e.callTopLoad(0)
		e.callBranchZero(0, fallback, false)
	}
	in := e.f.Code[pc]
	scalar := false
	var source slots.Slot
	var cached byte
	var hasCached bool
	if e.frameRegisters && in.Count == 1 {
		source = e.f.Args[in.Extra]
		typ := e.f.Slots[source]
		scalar = typ != wasm.F32 && typ != wasm.F64 && typ != wasm.V128
		cached, hasCached = e.registers[source]
	}
	needsCancelled := scalar && !e.unmetered || !scalar && in.Count != 0
	var deferred []slots.Slot
	if needsCancelled || !e.frameRegisters {
		deferred = e.callReturnSpills(in, scalar && hasCached)
	}
	fastReturn := e.fastCallRecord()
	clobberedCached := cached == 9 || cached == 10 || cached == 11 || cached == 14 || cached == 15 || cached == 17 ||
		e.leafCallRegisters && (cached == 26 || cached == 27 || cached == 28)
	if scalar && hasCached && (!fastReturn || clobberedCached) {
		// Work word 5 (or x13 on fastReturn so x16 MemoryBase stays intact)
		// survives parent-metadata preparation.
		saveReg := e.callReg(5)
		if fastReturn {
			saveReg = e.callReg(7)
		}
		e.registerMove(saveReg, cached, true)
	}
	if e.leafCallRegisters {
		if needsCancelled {
			e.reloadLoopCallRegisters()
		} else {
			e.restoreLoopCallRegisters()
		}
	}
	e.callMeta(true, true)
	if fastReturn && (scalar || in.Count == 0) {
		if scalar {
			if hasCached {
				if clobberedCached {
					e.callMove(1, 7)
				} else {
					e.registerMove(e.callReg(1), cached, true)
				}
			} else {
				e.callLoad(1, e.callFrame(), uint32(source)*16)
			}
			typ := e.f.Slots[source]
			if typ != wasm.I32 && typ != wasm.I64 {
				e.callLoad(2, e.callFrame(), uint32(source)*16+8)
			}
		}
		if e.nativeFunction == 0 {
			e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
			e.callStore(0, e.callContext(), uint32(nativeabi.FunctionOffset))
		}
		// Load both CallUsed (x28) and CallResume (x30) in one pair load, then
		// return via ARM64 ret. Caller restores x12 via sub x12, x12, #callerBytes
		// without reloading ArenaOffset from memory.
		a.word(0xa9400000 | (e.callRecordOffset(nativeabi.CallUsedOffset)/8)<<15 | 30<<10 | uint32(e.callReg(3))<<5 | uint32(e.callReg(callUsed))) // ldp x28, x30, [x14, #48]
		e.callAdvance(callDepth, -1)
		e.callAdvance(callTop, -1)
		if e.calleeSavedCalls {
			skipPop := a.label()
			e.emitBranchIfAtEntrySP(skipPop)
			e.emitCalleeSavedEpilogue(false)
			a.mark(skipPop)
		}
		a.word(0xd65f03c0) // ret
	} else {
		e.callLoad(4, e.callReg(3), e.callRecordOffset(nativeabi.CallUsedOffset))
		e.callLoad(0, e.callContext(), uint32(nativeabi.ArenaOffset))
		e.callAdd(4, 4, 0)
		if scalar {
			e.callScalarResult(source, hasCached, cancelled)
		} else if in.Count != 0 {
			e.callAddress(sources, 6)
			e.callDestinations(in.Count)
			e.callCopy(in.Count, cancelled)
		}
		if e.nativeFunction == 0 {
			e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
			e.callStore(0, e.callContext(), uint32(nativeabi.FunctionOffset))
		}
		if fastReturn {
			if e.pinMemoryBase {
				// Non-scalar copy path (callCopy/callScalarResult) may clobber x16.
				e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
			}
			a.word(0xa9400000 | (e.callRecordOffset(nativeabi.CallUsedOffset)/8)<<15 | 30<<10 | uint32(e.callReg(3))<<5 | uint32(e.callReg(callUsed))) // ldp x28, x30, [x14, #48]
			e.callAdvance(callDepth, -1)
			e.callAdvance(callTop, -1)
			if e.leafCallRegisters && needsCancelled {
				e.popLoopCallRegisters()
			}
			if e.calleeSavedCalls {
				skipPop := a.label()
				e.emitBranchIfAtEntrySP(skipPop)
				e.emitCalleeSavedEpilogue(false)
				a.mark(skipPop)
			}
			a.word(0xd65f03c0) // ret
		} else {
			e.callPopState()
			if !e.unmetered {
				e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallPCOffset), false, true)
				e.callAdvance(0, 1)
				e.callStore(0, e.callContext(), uint32(nativeabi.ContinuationOffset))
			}
			if e.frameRegisters {
				e.callAdvance(callTop, -1)
			} else {
				e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
				e.callTopLoad(0)
				e.callAdvance(0, -1)
				e.callStore(0, e.callReg(2), nativeabi.CallTopOffset)
			}
			e.callLoad(0, e.callReg(3), e.callRecordOffset(nativeabi.CallResumeOffset))
			if e.leafCallRegisters && needsCancelled {
				e.popLoopCallRegisters()
			}
			e.callJump(0)
		}
	}
	if !scalar && in.Count != 0 {
		e.callPlan(sources, e.f.Args[in.Extra:in.Extra+in.Count])
	}
	plan := e.currentRegisterPlan()
	if needsCancelled {
		e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
			label: cancelled, pc: uint32(pc), cont: uint32(pc),
			status: nativeabi.Return, raw: true, fence: true, registers: plan, deferred: deferred,
		})
	}
	e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
		label: fallback, pc: uint32(pc), cont: uint32(pc),
		status: nativeabi.Return, registers: plan,
	})
}

func (e *functionEmitter) emitLinkedCallExits() {
	previous := e.currentRegisterPlan()
	defer e.useRegisterPlan(previous)
	for _, exit := range e.linkedCallExits {
		e.useRegisterPlan(exit.registers)
		e.a.mark(exit.label)
		if exit.fence && e.a.arch == "arm64" {
			e.a.word(0xd50339bf)
		}
		if len(exit.deferred) != 0 {
			e.spillRegisterSlots(exit.deferred)
		}
		if exit.status == nativeabi.Call {
			e.contextConst(nativeabi.SourceOffset, exit.source)
		}
		if exit.raw {
			e.callRawLeave(exit.status, uint64(exit.pc), uint64(exit.cont))
		} else {
			e.leave(exit.status, uint64(exit.pc), uint64(exit.cont))
		}
	}
}

// Keep the complete canonical result in the parent frame and also carry its
// low word in work register 1 until the caller's private continuation. The high
// word remains authoritative in the frame, including opaque reference values.
func (e *functionEmitter) callScalarResult(source slots.Slot, cached bool, cancelled int) {
	if cached {
		e.callMove(1, 5)
	} else {
		e.callLoad(1, e.callFrame(), uint32(source)*16)
	}
	zeroHigh := e.a.arch == "arm64" && e.unmetered && e.f != nil && int(source) < len(e.f.Slots) &&
		(e.f.Slots[source] == wasm.I32 || e.f.Slots[source] == wasm.I64)
	if !zeroHigh {
		e.callLoad(2, e.callFrame(), uint32(source)*16+8)
	}
	e.callDestinations(1)
	e.callMemory(0, e.callReg(7), 0, false, true)
	e.callShift(0, 4)
	e.callAdd(0, 0, 4)
	if zeroHigh {
		e.a.word(0xa9007c00 | uint32(e.callReg(0))<<5 | uint32(e.callReg(1))) // stp x10, xzr, [x9]
	} else {
		e.callPair(1, 2, e.callReg(0), 0, true)
	}
	if !e.unmetered {
		e.callCancelled(cancelled)
	}
}

// The caller's immutable result indices immediately precede its continuation.
// Structural signature checks establish the count before a private call.
func (e *functionEmitter) callDestinations(count uint32) {
	e.callLoad(7, e.callReg(3), e.callRecordOffset(nativeabi.CallResumeOffset))
	bytes := uint64(count) * 4
	if bytes <= 4095 || e.a.arch == "amd64" {
		e.callAdvance(7, -int(bytes))
	} else {
		e.callConst(0, bytes)
		e.callSubtract(7, 0)
	}
}

// Private returns have a compiler-known PC and a fully materialized caller
// frame. Restore the ordinary memory/constants/register environment, then
// branch to that exact continuation without the host-entry dispatcher.
func (e *functionEmitter) emitCallResumeBody(resume nativeCallResume, inline bool) {
	if resume.noPrefix && e.fastCallRecord() {
		// Callee skipped ArenaOffset reload; x12 is parentFrame + callerBytes.
		callerBytes := uint64(len(e.f.Slots)) * 16
		if callerBytes == 0 {
			// x12 already equals parentFrame.
		} else if callerBytes <= 4095 {
			e.a.word(0xd1000000 | uint32(callerBytes)<<10 | uint32(e.callFrame())<<5 | uint32(e.callFrame())) // sub x12, x12, #callerBytes
		} else {
			e.callConst(0, callerBytes)
			e.a.word(0xcb000000 | uint32(e.callReg(0))<<16 | uint32(e.callFrame())<<5 | uint32(e.callFrame())) // sub x12, x12, x9
		}
	} else {
		e.callEntryFrame(0)
	}
	var incoming *registerPlan
	if resume.preserveCS {
		incoming = e.installCalleeSavedResult(resume.callerPlan, resume.plan, resume.result, e.callReg(1), resume.storeResult, resume.pc)
	} else {
		inReg := false
		if resume.result != slots.NoSlot && resume.plan != nil {
			if reg, ok := resume.plan.homes[resume.result]; ok && slices.Contains(e.integerRegisterPool(), reg) {
				// Install the value before scratch/binding initialization. The
				// selected guest home is disjoint from those register classes.
				e.registerMove(reg, e.callReg(1), true)
				incoming = &registerPlan{homes: map[slots.Slot]byte{resume.result: reg}, slots: []slots.Slot{resume.result}}
				inReg = true
			}
		}
		if resume.storeResult && resume.result != slots.NoSlot {
			typ := e.f.Slots[resume.result]
			off := uint32(resume.result) * 16
			if typ != wasm.I32 && typ != wasm.I64 {
				e.callPair(1, 2, e.callFrame(), off, true)
			} else if !inReg {
				if e.a.arch == "arm64" && off <= 504 {
					e.a.word(0xa9007c00 | (off/8)<<15 | uint32(e.callFrame())<<5 | uint32(e.callReg(1))) // stp x10, xzr, [x12, #off]
				} else {
					e.callStore(1, e.callFrame(), off)
					e.callConst(0, 0)
					e.callStore(0, e.callFrame(), off+8)
				}
			}
		}
	}
	e.callEnvironment()
	e.useRegisterPlan(incoming)
	e.transitionRegistersAt(resume.plan, resume.pc)
	if !inline {
		e.a.branch(e.callResumePCs[resume.pc], false, 0)
	}
}

func (e *functionEmitter) emitCallResumes(pcs []int) {
	previous := e.currentRegisterPlan()
	defer e.useRegisterPlan(previous)
	e.callResumePCs = pcs
	for _, resume := range e.callResumes {
		if !resume.noPrefix {
			e.callIndices(resume.destinations)
		}
		e.a.mark(resume.label)
		e.emitCallResumeBody(resume, false)
	}
}

// A fresh private call has a checked, initialized frame and policy established
// by the ordinary entry. Emitted immediately before pcs[0] so calls fall
// straight through into the function body without an unconditional branch.
func (e *functionEmitter) emitCallStart(pcs []int, initial *registerPlan) int {
	if !e.frameRegisters {
		return e.linkedStart
	}
	previous := e.currentRegisterPlan()
	defer e.useRegisterPlan(previous)
	entry := e.a.label()
	e.a.mark(entry)
	if e.leafCallRegisters {
		e.saveLoopCallRegisters()
	}
	if e.calleeSavedCalls {
		e.emitCalleeSavedPrologue()
	}
	e.useRegisterPlan(nil)
	if e.allocationPlans != nil {
		initial = e.allocationPlans[0]
	}
	incoming := e.callArgumentPlan(initial)
	e.callEnvironment()
	incoming = e.callZeroEntryRegisters(initial, incoming)
	e.useRegisterPlan(incoming)
	// Allocation entry stubs reload and dispatch an arbitrary context PC.
	// Fresh calls establish only the first plan, then fall through to pcs[0].
	e.transitionRegisters(initial)
	return entry
}

// Fresh private calls already cleared declared non-parameter locals and
// reference temps in the callee frame. Materialize zero directly into those
// register homes instead of reloading just-zeroed frame words from memory.
func (e *functionEmitter) callZeroEntryRegisters(initial, incoming *registerPlan) *registerPlan {
	if initial == nil || len(e.f.Code) == 0 {
		return incoming
	}
	params := slots.Slot(len(e.f.Signature.Params))
	zeroEnd := slots.Slot(e.calleeZeroEnd(e.f))
	for _, slot := range initial.slots {
		canon := e.frameRead(slot)
		if canon < params || canon >= zeroEnd {
			continue
		}
		if reg, ok := initial.homes[slot]; ok {
			if e.a.arch == "arm64" {
				e.a.word(0xaa1f03e0 | uint32(reg)) // mov xR, xzr
			} else {
				e.a.xconst(reg, 0)
			}
			if incoming == nil {
				incoming = &registerPlan{homes: map[slots.Slot]byte{}}
			} else if incoming.homes == nil {
				incoming.homes = map[slots.Slot]byte{}
			}
			incoming.homes[slot] = reg
			incoming.slots = append(incoming.slots, slot)
		} else if freg, ok := initial.floats[slot]; ok {
			if e.a.arch == "arm64" {
				e.a.word(0x9e6703e0 | uint32(freg)) // fmov dR, xzr
			} else {
				if freg >= 8 {
					e.a.bytes(0x45)
				}
				e.a.bytes(0x0f, 0x57, 0xc0|(freg&7)<<3|(freg&7)) // xorps xmmR, xmmR
			}
			if incoming == nil {
				incoming = &registerPlan{floats: map[slots.Slot]byte{}}
			} else if incoming.floats == nil {
				incoming.floats = map[slots.Slot]byte{}
			}
			incoming.floats[slot] = freg
			incoming.slots = append(incoming.slots, slot)
		}
	}
	return incoming
}

// Install carried values before restoring runtime bindings, just as private
// result continuations do. Only permanent integer homes survive that setup.
// Parallel moves preserve an amd64 swap between the two carrier registers.
func (e *functionEmitter) callArgumentPlan(initial *registerPlan) *registerPlan {
	if initial == nil {
		return nil
	}
	pool := e.integerRegisterPool()
	if e.fastCallRecord() {
		var dsts [8]byte
		var srcs [8]byte
		var movedSlots [8]slots.Slot
		n := 0
		for i, typ := range e.f.Signature.Params {
			src, ok := e.fastArgRegister(len(e.f.Signature.Params), i, typ)
			if !ok {
				continue
			}
			slot := slots.Slot(i)
			reg, ok := initial.homes[slot]
			if ok && e.frameRead(slot) == slot && slices.Contains(pool, reg) {
				dsts[n], srcs[n], movedSlots[n] = reg, src, slot
				n++
			}
		}
		if n == 0 {
			return nil
		}
		e.emitParallelMoves(dsts[:n], srcs[:n], 9)
		incoming := &registerPlan{homes: make(map[slots.Slot]byte, n), slots: make([]slots.Slot, 0, n)}
		for i := 0; i < n; i++ {
			incoming.homes[movedSlots[i]] = dsts[i]
			incoming.slots = append(incoming.slots, movedSlots[i])
		}
		return incoming
	}
	var targets [3]byte
	var active [3]bool
	var sources [3]byte
	for i, typ := range e.f.Signature.Params {
		carrier, ok := e.callArgumentRegister(len(e.f.Signature.Params), i, typ)
		if !ok {
			continue
		}
		slot := slots.Slot(i)
		reg, ok := initial.homes[slot]
		if ok && e.frameRead(slot) == slot && slices.Contains(pool, reg) {
			targets[i], sources[i], active[i] = reg, e.callReg(carrier), true
		}
	}
	if e.a.arch == "amd64" {
		if active[0] && active[1] && targets[0] == sources[1] {
			e.registerMove(e.callReg(0), sources[1], true)
			sources[1] = e.callReg(0)
		}
	}
	var incoming *registerPlan
	for i := 0; i < 3; i++ {
		if !active[i] {
			continue
		}
		e.registerMove(targets[i], sources[i], true)
		if incoming == nil {
			incoming = &registerPlan{homes: map[slots.Slot]byte{}}
		}
		slot := slots.Slot(i)
		incoming.homes[slot] = targets[i]
		incoming.slots = append(incoming.slots, slot)
	}
	return incoming
}

func (e *functionEmitter) callEnvironment() {
	if e.usesMemory && (!e.memoryViews || e.sharedDefaultMemory) {
		if e.pinMemoryBase {
			if e.usesMemoryLength {
				e.callLoad(6, e.callContext(), uint32(nativeabi.MemorySizeOffset))
			}
		} else if e.frameRegisters && !e.memoryViews && !e.sharedDefaultMemory && !e.usesMemoryLength {
			e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
		} else if e.frameRegisters && !e.memoryViews && !e.sharedDefaultMemory && nativeabi.MemorySizeOffset == nativeabi.MemoryBaseOffset+8 {
			// Ordinary entry validated the stable private memory base and size
			// for this native run; private calls and returns never grow memory.
			e.callPair(5, 6, e.callContext(), uint32(nativeabi.MemoryBaseOffset), false)
		} else {
			// Match the ordinary pre-allocation entry: cached runtime words
			// still belong to the callee until the reload below.
			runtimeRegisters := e.runtimeRegisters
			e.runtimeRegisters = nil
			e.prepareMemory()
			e.runtimeRegisters = runtimeRegisters
		}
	}
	e.reloadVectorConstants()
	e.prepareConstants()
	e.reloadRuntimeRegisters()
	e.prepareHeapCaches()
}

// A successful private return retires its child frame. Materialize results and
// any homes overwritten by the return's work registers now; preserve the rest
// in registers until the last cancellation poll. The cold exit materializes
// those surviving homes before exposing the still-live child to the driver.
func (e *functionEmitter) callReturnSpills(in slots.Instruction, scalarCarrier bool) []slots.Slot {
	if !e.frameRegisters {
		e.spillRegisters()
		return nil
	}
	var work [32]bool
	for n := byte(0); n < 8; n++ {
		work[e.callReg(n)] = true
	}
	if e.leafCallRegisters && (!e.unmetered || !scalarCarrier && in.Count != 0) {
		work[e.callReg(callUsed)] = true
		work[e.callReg(callDepth)] = true
		work[e.callReg(callTop)] = true
	}
	results := map[slots.Slot]bool{}
	if !scalarCarrier {
		for _, slot := range e.f.Args[in.Extra : in.Extra+in.Count] {
			results[slot] = true
		}
	}
	var early, deferred []slots.Slot
	for _, slot := range e.registerSlots {
		reg, integer := e.registers[slot]
		if results[slot] || integer && work[reg] {
			early = append(early, slot)
		} else {
			deferred = append(deferred, slot)
		}
	}
	e.spillRegisterSlots(early)
	return deferred
}
