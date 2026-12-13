package codegen

import (
	"encoding/binary"
	"math"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// rdi/x0 is the context, rsi/x12 is the current frame, and rax/rcx or x9/x10
// carry operands. The unmetered tier retains selected scalar slots in registers across control
// transfers and spills them only on exits.
type functionEmitter struct {
	a                                                            *assembler
	f                                                            *slots.Function
	config                                                       Config
	scratch                                                      *Compiler
	frequencies                                                  []uint64
	frequenciesReady                                             bool
	intPoolBuf                                                   [24]byte
	floatPoolBuf                                                 [24]byte
	exit, bad, bodyBad, zero, overflow                           int
	statusExit                                                   int
	fastLeafAbortExit                                            int // Encoded label + 1; zero means unused.
	edgeCopies                                                   uint32
	mixedIntegers                                                uint32
	unmetered                                                    bool
	frameRegisters                                               bool
	leafCallRegisters                                            bool
	leafCallSaved                                                bool
	nativeFunction                                               uint64
	nativeCallLimits                                             bool
	x86Features                                                  X86Features
	arm64Features                                                ARM64Features
	usesMemory                                                   bool
	usesMemoryLength                                             bool
	guardedMemory                                                bool
	leafExtraRegs                                                []byte
	guardTrap, loopGuardTrap                                     int // Encoded label + 1; zero means unused.
	loopCallRegsSaved                                            bool
	guardTrapPending                                             bool
	guardTrapSource                                              uint64
	guardTrapSites                                               []guardTrapSite
	nativeBulk                                                   bool
	nativeThreads                                                bool
	sharedMemories                                               []bool
	memoryViews                                                  bool
	sharedDefaultMemory                                          bool
	memoryFunctions, memoryTables, memoryGlobals, memoryBindings uint32
	memoryMinimum                                                uint64
	memoryPageSizes                                              []uint64
	regionLimit                                                  int
	regionEnd                                                    int
	nativeRegionLimit                                            int
	regionStarts                                                 map[int]bool
	provenPCs                                                    map[int]bool
	guardPCs                                                     map[int]memoryGuard
	addresses                                                    map[int]memoryAddress
	elidedPCs                                                    map[int]bool
	regionPredicate                                              *loopPredicate
	boundsElided                                                 uint32
	directMemoryOperands                                         uint32
	forwardedMemory                                              uint32
	memoryOperands                                               map[int]memoryOperand
	memoryScales                                                 map[int]byte
	constantRegisters                                            map[uint64]byte
	runtimeRegisters                                             map[uint32]byte
	runtimeGlobalValues                                          map[uint32]bool
	registers                                                    map[slots.Slot]byte
	floatRegisters                                               map[slots.Slot]byte
	vectorRegisters                                              map[slots.Slot]byte
	vectorConstants                                              map[[2]uint64]byte
	vectorAliases                                                map[slots.Slot]slots.Slot
	aliasedVectorReads                                           uint32
	registerSlots                                                []slots.Slot
	registerPriorities                                           []uint64
	registerPlan                                                 *registerPlan
	allocationPlans                                              []*registerPlan
	allocationStarts                                             []int
	allocationLimit                                              int
	allocationEdges                                              []allocationEdge
	allocationEntries                                            []allocationEdge
	valueFlow                                                    *valueFlow
	valueIntervals                                               []registerInterval
	blockLiveIn                                                  [][]uint64
	blockLiveWords                                               int
	privatePollLabels                                            []int
	frameAliases                                                 map[slots.Slot]slots.Slot
	deferredFrameSlots                                           map[slots.Slot]bool
	frameCopyLimit                                               int
	pollSnapshot                                                 *frameSnapshot
	pollExits                                                    []pollExit
	trapExits                                                    []nativeTrapExit
	sharedSizeReloads                                            []sharedSizeReload
	callExits                                                    []nativeCallExit
	linkedCallExits                                              []linkedCallExit
	callZeroSlows                                                []callZeroSlow
	memoryFallbacks                                              []memoryFallback
	loopBackedges                                                map[int]loopBackedge
	loopDeadOnBackedge                                           map[slots.Slot]bool
	heapAccesses                                                 map[uint32]heapAccess
	heapPair                                                     uint32
	heapCaches                                                   map[uint64]heapCache
	structLoop                                                   *structLoop
	heapIndexBounds                                              map[uint64]uint32
	allocationTypes                                              []module.TypeDef
	hasAllocations                                               bool
	allocationBatch                                              uint32
	inlineSlots, inlineFrames, inlinedOps                        uint32
	start                                                        int
	callResumes                                                  []nativeCallResume
	callResumePCs                                                []int
	linkedStart                                                  int
	linkedRelocations                                            []linkedRelocation
	linkedDispatch                                               int
	dispatchRelocations                                          []int
	hasLinkedDispatch                                            bool
	hasCalls                                                     bool
	pinMemoryBase                                                bool
	fastLeaf                                                     bool
	fastLeafPlanned                                              bool
	fastLeafNeedsFrame                                           bool
	fastLeafSavedGPRs                                            []byte
	fastLeafSavedFPRs                                            []byte
	fastLeafSpillBytes, fastLeafGPRBytes, fastLeafFPRBytes       uint32
	fastLeafTotalStack                                           uint32
	fastLeafRetPC                                                uint32
	fastLeafRetSlot                                              slots.Slot
	fastLeafRelocations                                          []linkedRelocation
	fastDispatchRelocations                                      []int
	calleeSavedCalls                                             bool
	calleeSavedPlanned                                           bool
	calleeSavedGPRs                                              []byte
	calleeSavedFPRs                                              []byte
	calleeSavedGPRBytes, calleeSavedFPRBytes                     uint32
	calleeSavedTotalStack                                        uint32
	calleeSavedStubs                                             []calleeSavedUnwindStub
	calleeSavedUnwindExit                                        int
	calleeSavedRootExit                                          int
	calleeSavedTrapExit                                          int
	skipCompareResult                                            bool
	skipCompareSlot                                              slots.Slot
	skippedCompare                                               pollCompare
	pollCache                                                    []int8
	deadTemps                                                    [2]deadTempEntry
	deadTempCount                                                int
	currentPC                                                    int
	inColdEntry                                                  bool
	branchTargets                                                []bool
	slotZeroExt32                                                []bool
}

type pollCompare struct {
	active bool
	slot   slots.Slot
	op     uint32
}

type callZeroSlow struct {
	label, done, cancelled int
}

type memoryFallback struct {
	label, pc int
	registers *registerPlan
}

type sharedSizeReload struct {
	label, resume, bound int
}

type nativeCallExit struct {
	label, pc int
	source    uint64
	registers *registerPlan
}

type linkedCallExit struct {
	label     int
	pc, cont  uint32
	source    uint64
	status    nativeabi.Exit
	raw       bool
	fence     bool
	registers *registerPlan
	deferred  []slots.Slot
}

type pollExit struct {
	label     int
	pc        uint32
	registers *registerPlan
	snapshot  *frameSnapshot
	compare   pollCompare
}

func (e *functionEmitter) integer(in slots.Instruction) {
	op := in.Op
	if op == 0xd1 {
		op = 0x50
	}
	wide := integerWide(op)
	if e.registerInteger(op, in.Dst, in.A, in.B) {
		return
	}
	if e.frameInteger(op, in.Dst, in.A, in.B) {
		return
	}
	if op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82 {
		e.contextConst(nativeabi.SourceOffset, uint64(e.f.Sources[in.Source].Wasm.Offset))
	}
	e.slotLoad(in.A, 0, false, wide)
	if in.B != slots.NoSlot {
		e.slotLoad(in.B, 1, false, wide)
	}
	zero, overflow := e.zero, e.overflow
	if e.allocationPlans != nil && (op >= 0x6d && op <= 0x70 || op >= 0x7f && op <= 0x82) {
		source := uint64(e.f.Sources[in.Source].Wasm.Offset)
		zero = e.trapExit(wasm.TrapIntegerDivideByZero, source)
		overflow = e.trapExit(wasm.TrapIntegerOverflow, source)
	}
	if e.skipCompareResult && op >= 0x45 && op <= 0x5a {
		e.registerCompareFlags(e.operandRegister(0), e.operandRegister(1), op)
		e.skippedCompare = pollCompare{active: true, slot: e.skipCompareSlot, op: op}
		return
	}
	if e.a.arch == "amd64" {
		integerAMD64Core(e.a, op, wide, zero, overflow)
	} else {
		integerARM64Core(e.a, op, wide, zero, overflow)
	}
	e.slotStore(in.Dst, 0, false)
	if !e.unmetered {
		e.constant(0, 0)
		e.slotStore(in.Dst, 0, true)
	}
}

func (e *functionEmitter) constant(reg byte, v uint64) {
	a := e.a
	if a.arch == "amd64" {
		if v <= math.MaxUint32 {
			a.bytes(0xb8 + reg)
			a.word(uint32(v))
		} else {
			a.xconst(reg, v)
		}
	} else {
		a.aconst(uint32(reg)+9, v, v > math.MaxUint32)
	}
}
func (e *functionEmitter) contextLoad(reg byte, offset uintptr) {
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0x8b, 0x87+reg*8)
		e.a.word(uint32(offset))
	} else {
		e.a.word(0xf9400000 | uint32(reg+9) | uint32(offset/8)<<10)
	}
}
func (e *functionEmitter) contextStore(reg byte, offset uintptr) {
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0x89, 0x87+reg*8)
		e.a.word(uint32(offset))
	} else {
		e.a.word(0xf9000000 | uint32(reg+9) | uint32(offset/8)<<10)
	}
}
func (e *functionEmitter) contextConst(offset uintptr, v uint64) {
	e.constant(0, v)
	e.contextStore(0, offset)
}
func (e *functionEmitter) branch(label int, condition string) {
	var cc byte
	if e.a.arch == "amd64" {
		switch condition {
		case "eq":
			cc = 4
		case "ne":
			cc = 5
		case "lo":
			cc = 2
		case "hs":
			cc = 3
		default:
			panic("unknown native branch condition: " + condition)
		}
	} else {
		switch condition {
		case "eq":
			cc = 0
		case "ne":
			cc = 1
		case "lo":
			cc = 3
		case "hs":
			cc = 2
		default:
			panic("unknown native branch condition: " + condition)
		}
	}
	e.a.branch(label, true, cc)
}
func (e *functionEmitter) test(wide bool) {
	if e.a.arch == "amd64" {
		e.a.xop(wide, 0x85, 0xc0)
	} else {
		e.a.arm(wide, 0x7100013f)
	}
}
func (e *functionEmitter) compare(wide bool) {
	if e.a.arch == "amd64" {
		e.a.xop(wide, 0x39, 0xc8)
	} else {
		e.a.arm(wide, 0x6b0a013f)
	}
}
func (e *functionEmitter) decrement() {
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0x83, 0xe8, 1)
	} else {
		e.a.word(0xd1000529)
	}
}
func (e *functionEmitter) slotLoad(slot slots.Slot, reg byte, high, wide bool) {
	slot = e.frameRead(slot)
	if slot == slots.NoSlot {
		e.constant(reg, 0)
		return
	}
	if e.unmetered && e.f.Slots[slot] != wasm.V128 {
		if high {
			e.constant(reg, 0)
			return
		}
		if r, ok := e.floatRegisters[slot]; ok {
			e.floatToInteger(e.operandRegister(reg), r, e.f.Slots[slot] == wasm.F64)
			if !wide {
				e.registerMove(e.operandRegister(reg), e.operandRegister(reg), false)
			}
			return
		}
		if r, ok := e.registers[slot]; ok {
			e.registerMove(e.operandRegister(reg), r, wide)
			return
		}
		if r, ok := e.readDeadTempReg(slot); ok {
			e.registerMove(e.operandRegister(reg), r, wide)
			return
		}
	}
	offset := uint32(slot) * 16
	if high {
		offset += 8
	}
	a := e.a
	if a.arch == "amd64" {
		a.xop(wide, 0x8b, 0x86+reg*8)
		a.word(offset)
		return
	}
	ins, scale := uint32(0xb9400000), uint32(4)
	if wide {
		ins, scale = 0xf9400000, 8
	}
	base := uint32(12)
	if offset/scale >= 4096 {
		a.aconst(15, uint64(offset), false)
		a.word(0x8b0f018f)
		base = 15
		offset = 0
	}
	a.word(ins | uint32(reg+9) | base<<5 | (offset/scale)<<10)
}
func (e *functionEmitter) slotStore(slot slots.Slot, reg byte, high bool) {
	if slot == slots.NoSlot {
		return
	}
	if !high && e.hasDeadTemps() {
		e.killDeadTempSlot(slot)
	}
	if e.unmetered && e.f.Slots[slot] != wasm.V128 {
		if high {
			return
		}
		if r, ok := e.floatRegisters[slot]; ok {
			e.floatFromInteger(r, e.operandRegister(reg), e.f.Slots[slot] == wasm.F64)
			return
		}
		if r, ok := e.registers[slot]; ok {
			e.registerMove(r, e.operandRegister(reg), true)
			return
		}
	}
	offset := uint32(slot) * 16
	if high {
		offset += 8
	}
	a := e.a
	if a.arch == "amd64" {
		a.bytes(0x48, 0x89, 0x86+reg*8)
		a.word(offset)
		return
	}
	base := uint32(12)
	if offset/8 >= 4096 {
		a.aconst(15, uint64(offset), false)
		a.word(0x8b0f018f)
		base = 15
		offset = 0
	}
	a.word(0xf9000000 | uint32(reg+9) | base<<5 | (offset/8)<<10)
}
func (e *functionEmitter) move(dst, src slots.Slot) {
	if e.deferredFrameSlots != nil && e.deferredFrameSlots[dst] {
		return
	}
	src = e.frameRead(src)
	if dst == slots.NoSlot || dst == src {
		return
	}
	if e.f.Slots[dst] == wasm.V128 {
		source := src
		if alias, ok := e.vectorAliases[src]; ok {
			source = alias
		}
		r := e.vectorOperand(src, 0)
		e.vectorStore(dst, r)
		if e.vectorAliases != nil && source != dst {
			if _, cached := e.vectorRegisters[source]; cached {
				e.vectorAliases[dst] = source
			}
		}
		return
	}
	if e.unmetered && src != slots.NoSlot && e.f.Slots[src] != wasm.V128 {
		if d, ok := e.floatRegisters[dst]; ok {
			if s, ok := e.floatRegisters[src]; ok {
				e.floatMove(d, s, e.f.Slots[dst] == wasm.F64)
				return
			}
			if _, ok := e.registers[src]; !ok {
				e.frameRegister(src, d, true, false)
				return
			}
		}
		if s, ok := e.floatRegisters[src]; ok {
			if _, ok := e.registers[dst]; !ok {
				e.frameRegister(dst, s, true, true)
				return
			}
		}
		if d, ok := e.registers[dst]; ok {
			if s, ok := e.readIntegerHome(src); ok {
				e.registerMove(d, s, true)
				return
			}
			if _, ok := e.floatRegisters[src]; !ok {
				e.frameRegister(src, d, false, false)
				return
			}
		}
		if s, ok := e.readIntegerHome(src); ok {
			if _, ok := e.floatRegisters[dst]; !ok {
				if d, ok := e.tryAllocDeadTemp(e.currentPC, dst); ok {
					e.registerMove(d, s, true)
					return
				}
				e.killDeadTempSlot(dst)
				e.frameRegister(dst, s, false, true)
				return
			}
		}
		if _, ok := e.floatRegisters[src]; !ok {
			if d, ok := e.tryAllocDeadTemp(e.currentPC, dst); ok {
				e.frameRegister(src, d, false, false)
				return
			}
		}
	}
	e.slotLoad(src, 0, false, true)
	if !e.unmetered || e.f.Slots[dst] == wasm.V128 {
		e.slotLoad(src, 1, true, true)
	}
	e.slotStore(dst, 0, false)
	e.slotStore(dst, 1, true)
}
func (e *functionEmitter) status(status nativeabi.Exit) {
	e.spillRegisters()
	e.rawStatus(status)
}
func (e *functionEmitter) rawStatus(status nativeabi.Exit) {
	if e.fastLeaf && status != nativeabi.Return && status != nativeabi.BadState {
		if e.fastLeafAbortExit == 0 {
			e.fastLeafAbortExit = e.a.label() + 1
		}
		e.callConst(1, uint64(status))
		e.a.branch(e.fastLeafAbortExit-1, false, 0)
		return
	}
	if e.calleeSavedCalls && status == nativeabi.Trap {
		if e.calleeSavedTrapExit == 0 {
			e.calleeSavedTrapExit = e.a.label() + 1
		}
		e.callConst(1, uint64(status))
		e.a.branch(e.calleeSavedTrapExit-1, false, 0)
		return
	}
	if e.frameRegisters && status != nativeabi.BadState {
		if e.statusExit == 0 {
			e.statusExit = e.a.label() + 1
		}
		e.callConst(1, uint64(status))
		e.a.branch(e.statusExit-1, false, 0)
		return
	}
	e.publishStatusState(status != nativeabi.BadState)
	if e.a.arch == "amd64" {
		e.a.bytes(0xb8)
		e.a.word(uint32(status))
	} else {
		e.a.aconst(0, uint64(status), false)
	}
	e.a.branch(e.exit, false, 0)
}

func (e *functionEmitter) publishStatusState(identity bool) {
	e.callTopExit()
	if e.frameRegisters {
		e.callStore(callUsed, e.callContext(), uint32(nativeabi.UsedOffset))
		e.callStore(callDepth, e.callContext(), uint32(nativeabi.DepthOffset))
	}
	if e.nativeFunction != 0 && identity {
		e.contextConst(nativeabi.FunctionOffset, e.nativeFunction-1)
	}
}

// All normal exits share state publication. BadState retains its diagnostic
// identity, and private returns keep their result carrier without entering here.
func (e *functionEmitter) badExit() int {
	if e.leafCallRegisters && e.leafCallSaved {
		return e.bodyBad
	}
	return e.bad
}
func (e *functionEmitter) emitStatusExit() {
	if e.calleeSavedCalls {
		e.emitCalleeSavedStatusExits()
		return
	}
	if e.fastLeafAbortExit != 0 {
		e.a.mark(e.fastLeafAbortExit - 1)
		e.a.word(0xd10343bf) // sub sp, x29, #208
		if e.nativeFunction != 0 {
			e.contextConst(nativeabi.FunctionOffset, e.nativeFunction-1)
		}
		e.registerMove(0, e.callReg(1), false)
		e.a.branch(e.exit, false, 0)
	}
	if e.statusExit != 0 {
		e.a.mark(e.statusExit - 1)
		if e.leafCallRegisters {
			e.restoreLoopCallRegisters()
		}
		e.publishStatusState(true)
		e.registerMove(0, e.callReg(1), false)
	}
}
func (e *functionEmitter) leave(status nativeabi.Exit, payload, pc uint64) {
	e.contextConst(nativeabi.ContinuationOffset, pc)
	e.contextConst(nativeabi.PayloadOffset, payload)
	e.status(status)
}
func (e *functionEmitter) trapCode(trap wasm.TrapCode) {
	e.contextConst(nativeabi.PayloadOffset, uint64(trap))
	if e.fastLeaf {
		e.rawStatus(nativeabi.Trap)
	} else {
		e.status(nativeabi.Trap)
	}
}
func (e *functionEmitter) trap(trap wasm.TrapCode, source uint64) {
	e.contextConst(nativeabi.SourceOffset, source)
	e.trapCode(trap)
}

func (e *functionEmitter) header(bytes uint64, instructions int) {
	a := e.a
	if a.arch == "amd64" {
		a.bytes(0x48, 0x8b, 0x77, byte(nativeabi.ArenaOffset), 0x48, 0x8b, 0x57, byte(nativeabi.UsedOffset))
		e.contextLoad(0, nativeabi.CapacityOffset)
		a.bytes(0x48, 0x29, 0xd0)
		e.constant(1, bytes)
		e.compare(true)
		e.branch(e.bad, "lo")
		a.bytes(0x48, 0x89, 0xd0, 0x83, 0xe0, 15)
		e.branch(e.bad, "ne")
		a.bytes(0x48, 0x01, 0xd6)
	} else {
		a.word(0xf940040c)
		a.word(0xf940100d)
		e.contextLoad(0, nativeabi.CapacityOffset)
		a.word(0xcb0d0129)
		e.constant(1, bytes)
		e.compare(true)
		e.branch(e.bad, "lo")
		a.word(0x92400da9)
		e.test(true)
		e.branch(e.bad, "ne")
		a.word(0x8b0d018c)
	}
	e.contextConst(nativeabi.RootMapOffset, 0)
	e.contextLoad(0, nativeabi.ContinuationOffset)
	e.constant(1, uint64(instructions))
	e.compare(true)
	e.branch(e.bad, "hs")
}

func (e *functionEmitter) boundary(pc uint32, src ir.Source, control bool) {
	a := e.a
	ready := a.label()
	e.contextLoad(0, nativeabi.BudgetOffset)
	e.test(true)
	e.branch(ready, "ne")
	e.leave(nativeabi.Poll, 0, uint64(pc))
	a.mark(ready)
	e.decrement()
	e.contextStore(0, nativeabi.BudgetOffset)
	if control {
		e.interrupt(pc)
	}
	if src.Fuel() == 0 {
		return
	}
	done, charged := a.label(), a.label()
	e.contextLoad(0, nativeabi.PayloadOffset+24)
	e.test(true)
	e.branch(done, "eq")
	e.contextConst(nativeabi.SourceOffset, uint64(src.Wasm.Offset))
	e.contextLoad(0, nativeabi.FuelOffset)
	e.test(true)
	e.branch(charged, "ne")
	e.contextConst(nativeabi.ContinuationOffset, uint64(pc))
	e.status(nativeabi.FuelExhausted)
	a.mark(charged)
	e.decrement()
	e.contextStore(0, nativeabi.FuelOffset)
	a.mark(done)
}

func (e *functionEmitter) edge(index uint32, pcs []int, next int) {
	edge := e.f.Edges[index]
	if edge.Count > 256 {
		e.edgeCopies++
		e.leave(nativeabi.Move, uint64(index), uint64(edge.PC))
		return
	}
	for _, m := range e.f.Moves[edge.Start : edge.Start+edge.Count] {
		e.move(m.Dst, m.Src)
	}
	if int(edge.PC) != next {
		e.a.branch(e.targetPC(pcs, int(edge.PC)), false, 0)
	}
}

func (e *functionEmitter) isDeadTemp(defPC int, slot slots.Slot, maxReads int32) bool {
	if !e.unmetered || (!e.frameRegisters && !e.guardedMemory) || e.valueFlow == nil ||
		slot == slots.NoSlot || slot < slots.Slot(e.f.LocalCount) || e.f.Slots[slot].IsReference() ||
		len(e.f.Handlers) != 0 || len(e.f.Prompts) != 0 || defPC < 0 || defPC >= len(e.valueFlow.defNode) {
		return false
	}
	if e.valueFlow.remapped[slot] {
		return false
	}
	id := e.valueFlow.defNode[defPC]
	if id < 0 {
		return false
	}
	n := e.valueFlow.nodes[id]
	return n.slot == slot && n.readCount <= maxReads
}

// intraBucketReaches reports whether target can reach goal without leaving
// bucket or passing a mandatory poll (Return, Trap, Call, or cross-bucket edge).
// Any intra-bucket cycle has a unique maximum-PC node u whose cycle edge (u->v)
// has v <= u and v reaches u, so polling whenever intraBucketReaches(v, u) holds
// guarantees every cycle polls while skipping polls on acyclic backward exits.
func (e *functionEmitter) intraBucketReaches(target, goal int, bucket uint32) bool {
	if target == goal {
		return true
	}
	var visited [4]uint64
	var stack [64]int
	top := 0
	push := func(pc int) {
		if pc < 0 || pc >= len(e.f.Code) || uint32(pc)/256 != bucket {
			return
		}
		off := pc & 255
		bit := uint64(1) << (off & 63)
		if visited[off>>6]&bit != 0 {
			return
		}
		visited[off>>6] |= bit
		if top < len(stack) {
			stack[top] = pc
			top++
		}
	}
	push(target)
	for top > 0 {
		top--
		pc := stack[top]
		if pc == goal {
			return true
		}
		in := e.f.Code[pc]
		op := in.Op
		if op >= 0x10 && op <= 0x15 || op == 8 || op == 10 {
			// Calls and throws/suspends always poll or leave this frame.
			continue
		}
		if op >= slots.ControlBase {
			kind := ir.TermKind(op - slots.ControlBase)
			var count uint32
			switch kind {
			case ir.Jump:
				count = 1
			case ir.If, ir.IfNull:
				count = 2
			case ir.Table:
				count = in.Count
			default:
				// Return / Trap terminate the path without forming a cycle.
				continue
			}
			for i := uint32(0); i < count; i++ {
				edge := e.f.Edges[in.Extra+i]
				if edge.Count > 32 || edge.PC/256 != bucket {
					continue
				}
				if int(edge.PC) == goal {
					return true
				}
				if top >= len(stack) {
					return true // conservative on deep fanout
				}
				push(int(edge.PC))
			}
			continue
		}
		next := pc + 1
		if next == goal {
			return true
		}
		if next < len(e.f.Code) && uint32(next)/256 == bucket {
			if top >= len(stack) {
				return true
			}
			push(next)
		}
	}
	return false
}

// Interrupt polling is distinct from a scheduling round trip. Straight-line
// sequences poll at every 256-PC boundary, calls and returns always poll, and
// branches poll on every cyclic back-edge, non-fallthrough 256-PC bucket crossing, or
// large copy edge. Acyclic intra-bucket branches and traps cannot form
// cycles or skip a 256-PC boundary, keeping polling latency strictly bounded.
func (e *functionEmitter) ensurePollCache() []int8 {
	if e.pollCache != nil || len(e.f.Code) == 0 {
		return e.pollCache
	}
	if e.scratch != nil && cap(e.scratch.pollCache) >= len(e.f.Code) {
		e.pollCache = e.scratch.pollCache[:len(e.f.Code)]
		clear(e.pollCache)
	} else {
		e.pollCache = make([]int8, len(e.f.Code))
		if e.scratch != nil {
			e.scratch.pollCache = e.pollCache
		}
	}
	return e.pollCache
}

func (e *functionEmitter) needsControlPoll(pc int) bool {
	if e.pollCache != nil && pc < len(e.pollCache) {
		if v := e.pollCache[pc]; v != 0 {
			return v == 2
		}
	}
	in := e.f.Code[pc]
	kind := ir.TermKind(in.Op - slots.ControlBase)
	var count uint32
	switch kind {
	case ir.Return:
		if e.config.StickyCancel && !e.hasCalls && len(e.f.Code) < 256 {
			return false
		}
		return true
	case ir.Jump:
		count = 1
	case ir.If, ir.IfNull:
		count = 2
	case ir.Table:
		count = in.Count
	default:
		return false
	}
	bucket := uint32(pc) / 256
	needed := false
	for i := uint32(0); i < count; i++ {
		edge := e.f.Edges[in.Extra+i]
		if edge.PC == uint32(pc+1) && edge.Count == 0 {
			continue
		}
		if edge.PC/256 != bucket || edge.Count > 32 {
			needed = true
			break
		}
		if edge.PC <= uint32(pc) && e.intraBucketReaches(int(edge.PC), pc, bucket) {
			needed = true
			break
		}
	}
	cache := e.ensurePollCache()
	if cache != nil && pc < len(cache) {
		if needed {
			cache[pc] = 2
		} else {
			cache[pc] = 1
		}
	}
	return needed
}

func (e *functionEmitter) interrupt(pc uint32) {
	e.interruptWithCompare(pc, pollCompare{})
}

func (e *functionEmitter) interruptWithCompare(pc uint32, compare pollCompare) {
	// An aligned machine load is atomic on both targets. Only a nonzero
	// observation needs acquire ordering; the cold exit supplies that fence.
	// Keep register spills and continuation publication outside the hot region.
	exit := e.a.label()
	if e.a.arch == "arm64" {
		e.contextLoad(0, nativeabi.ControlOffset)
		e.a.compareBranch(exit, e.operandRegister(0), true, true)
	} else {
		e.a.bytes(0x48, 0x83, 0xbf) // cmpq $0, control(%rdi), one aligned 64-bit load.
		e.a.word(uint32(nativeabi.ControlOffset))
		e.a.bytes(0)
		e.branch(exit, "ne")
	}
	e.pollExits = append(e.pollExits, pollExit{exit, pc, e.currentRegisterPlan(), e.pollSnapshot, compare})
}

func (e *functionEmitter) emitPollExits() {
	baseline := e.currentRegisterPlan()
	for _, exit := range e.pollExits {
		e.useRegisterPlan(exit.registers)
		e.a.mark(exit.label)
		if e.a.arch == "arm64" {
			e.a.word(0xd50339bf) // dmb ishld: acquire after the atomic load.
			if exit.compare.active && exit.compare.slot != slots.NoSlot {
				cc := uint32(armIntegerCondition(exit.compare.op))
				if r, ok := e.registers[exit.compare.slot]; ok {
					e.a.word(0x1a9f07e0 | ((cc ^ 1) << 12) | uint32(r))
				} else {
					e.a.word(0x1a9f07e0 | ((cc ^ 1) << 12) | 9)
					e.frameRegister(exit.compare.slot, 9, false, true)
				}
			}
		}
		e.materializeFrameSnapshot(exit.snapshot, false, false)
		if exit.snapshot != nil && exit.snapshot.savedCallRegs {
			e.spillRegisters()
			e.restoreLoopCallRegisters()
			e.useRegisterPlan(nil)
		}
		if e.fastLeaf {
			e.callRawLeave(nativeabi.Poll, 0, uint64(exit.pc))
		} else {
			e.leave(nativeabi.Poll, 0, uint64(exit.pc))
		}
	}
	e.useRegisterPlan(baseline)
}

func (e *functionEmitter) literal(in slots.Instruction) {
	src := e.f.Sources[in.Source]
	op := in.Op
	lo, hi := src.Wasm.Bits, uint64(0)
	if op == 0xd0 {
		lo = 0
	}
	if op == 0xfd000c {
		lo = binary.LittleEndian.Uint64(src.Wasm.Vector[:8])
		hi = binary.LittleEndian.Uint64(src.Wasm.Vector[8:])
		if r, ok := e.vectorConstants[[2]uint64{lo, hi}]; ok {
			e.vectorStore(in.Dst, r)
		} else {
			e.vectorConstant(0, lo, hi)
			e.vectorStore(in.Dst, 0)
		}
		return
	}
	if r, ok := e.floatRegisters[in.Dst]; ok && e.a.arch == "arm64" {
		wide := e.f.Slots[in.Dst] == wasm.F64
		if immediate, ok := floatImmediate(lo, wide); ok {
			ins := uint32(0x1e201000) | uint32(immediate)<<13 | uint32(r)
			if wide {
				ins |= 1 << 22
			}
			e.a.word(ins)
			return
		}
	}
	if op == 0x41 || op == 0x42 {
		if op == 0x41 {
			lo = uint64(uint32(lo))
		}
		if r, ok := e.constantRegisters[lo]; ok {
			if dst, ok := e.registers[in.Dst]; ok {
				e.registerMove(dst, r, true)
			} else if dst, ok := e.tryAllocDeadTemp(e.currentPC, in.Dst); ok {
				e.registerMove(dst, r, true)
			} else {
				e.registerMove(e.operandRegister(0), r, true)
				e.slotStore(in.Dst, 0, false)
			}
			return
		}
	}
	if r, ok := e.registers[in.Dst]; ok {
		if e.a.arch == "arm64" {
			e.a.aconst(uint32(r), lo, lo > math.MaxUint32)
		} else {
			e.a.xconst(r, lo)
		}
	} else if (op == 0x41 || op == 0x42) && e.a.arch == "arm64" {
		if r, ok := e.tryAllocDeadTemp(e.currentPC, in.Dst); ok {
			e.a.aconst(uint32(r), lo, lo > math.MaxUint32)
		} else {
			e.constant(0, lo)
			e.slotStore(in.Dst, 0, false)
		}
	} else {
		e.constant(0, lo)
		e.slotStore(in.Dst, 0, false)
	}
	if !e.unmetered || e.f.Slots[in.Dst] == wasm.V128 {
		e.constant(0, hi)
		e.slotStore(in.Dst, 0, true)
	}
}

// Keep source publication and register spills off successful conversion paths.
// Each trap site retains its original instruction offset.
type guardTrapSite struct {
	pcLabel      int
	handlerLabel int
	source       uint64
}

type nativeTrapExit struct {
	label     int
	code      wasm.TrapCode
	source    uint64
	registers *registerPlan
}

func (e *functionEmitter) isGuardedMemoryAccess(in slots.Instruction) bool {
	return e.guardedMemory && isMemoryAccess(in.Op) && e.f.Slots[in.A] != wasm.I64 &&
		e.f.Sources[in.Source].Wasm.MemoryOffset() <= nativeabi.GuardedMemoryMaxOffset
}

// computeResumablePCs marks every PC that can legally be entered via branches,
// catch/prompt handlers, polls, calls, resumable runtime exits, memory region
// exits, or allocation-plan boundaries. Straight-line interior PCs remain
// unmarked so peepholeARM64 preserves forwarding and host-pointer CSE across
// entire basic blocks without emitting unreachable cold stubs.
func (e *functionEmitter) computeResumablePCs(isTarget []bool, regions map[int]memoryRegion, config Config) []bool {
	n := len(e.f.Code)
	resumable := make([]bool, n)
	if n == 0 {
		return resumable
	}
	resumable[0] = true
	for start, region := range regions {
		if start < n {
			resumable[start] = true
		}
		for pc := range region.guards {
			if pc < n {
				resumable[pc] = true
			}
		}
		if region.end+1 < n {
			resumable[region.end+1] = true
		}
	}
	for pc := range e.loopBackedges {
		if pc < n {
			resumable[pc] = true
		}
	}
	isStrictlyNonResumable := func(pc int, in slots.Instruction) bool {
		op := in.Op
		if op >= slots.ControlBase {
			kind := ir.TermKind(op - slots.ControlBase)
			return (kind == ir.If || kind == ir.Jump) && !e.needsControlPoll(pc)
		}
		if op == 0x23 || op == 0x24 {
			_, _, ok := globalCell(e.f, in, config)
			return ok
		}
		if op == 0x3f {
			return false
		}
		return plainOpcode(op)
	}
	for pc, in := range e.f.Code {
		if isTarget[pc] || pc%256 == 0 {
			resumable[pc] = true
		}
		if e.allocationPlans != nil && pc > 0 && e.allocationPlans[pc] != e.allocationPlans[pc-1] {
			resumable[pc] = true
		}
		if !isStrictlyNonResumable(pc, in) {
			resumable[pc] = true
			if pc+1 < n {
				resumable[pc+1] = true
			}
		}
	}
	return resumable
}

// planOmitPCLabels identifies straight-line plain instructions lying between
// repeated accesses to the same spilled scalar slot or sibling memory base so
// peepholeARM64 can keep its frame forwarding and host-pointer CSE cache alive
// across them. Each omitted PC is still emitted as an independent cold entry.
func (e *functionEmitter) planOmitPCLabels(isTarget []bool) []bool {
	n := len(e.f.Code)
	if n == 0 {
		return nil
	}
	allResident := e.allocationPlans == nil && len(e.registers) >= len(e.f.Slots)
	var omit []bool
	lastAccess := make([]int, len(e.f.Slots))
	gen := make([]uint32, len(e.f.Slots))
	lastMemBase := make([]int, len(e.f.Slots))
	memGen := make([]uint32, len(e.f.Slots))
	var curGen uint32
	var activeRegs map[slots.Slot]byte
	isSpilled := func(s slots.Slot) bool {
		if allResident || s == slots.NoSlot {
			return false
		}
		t := e.f.Slots[s]
		if t == wasm.V128 || t == wasm.F32 || t == wasm.F64 {
			return false
		}
		_, cached := activeRegs[s]
		return !cached
	}
	inRun := false
	for pc := 0; pc < n; pc++ {
		in := e.f.Code[pc]
		_, isBackedge := e.loopBackedges[pc]
		if !plainOpcode(in.Op) || e.regionStarts[pc] || isBackedge {
			inRun = false
			continue
		}
		planChanged := e.allocationPlans != nil && pc > 0 && e.allocationPlans[pc] != e.allocationPlans[pc-1]
		if !inRun || isTarget[pc] || pc%256 == 0 || planChanged {
			curGen++
			inRun = true
			if e.allocationPlans != nil {
				if p := e.allocationPlans[pc]; p != nil {
					activeRegs = p.homes
				} else {
					activeRegs = nil
				}
			} else {
				activeRegs = e.registers
			}
		}
		if in.Op == 0x20 && in.Dst == slots.Slot(e.f.Sources[in.Source].Wasm.A) {
			continue
		}
		if isMemoryAccess(in.Op) && in.A != slots.NoSlot {
			if _, cached := activeRegs[in.A]; cached {
				if memGen[in.A] == curGen && pc-lastMemBase[in.A] <= 8 {
					if omit == nil {
						omit = make([]bool, n)
					}
					for k := lastMemBase[in.A] + 1; k <= pc; k++ {
						omit[k] = true
					}
				}
				memGen[in.A] = curGen
				lastMemBase[in.A] = pc
			}
		}
		checkRead := func(s slots.Slot) {
			if !isSpilled(s) {
				return
			}
			if gen[s] == curGen && pc-lastAccess[s] <= 24 {
				if omit == nil {
					omit = make([]bool, n)
				}
				for k := lastAccess[s] + 1; k <= pc; k++ {
					omit[k] = true
				}
			}
			gen[s] = curGen
			lastAccess[s] = pc
		}
		checkRead(in.A)
		checkRead(in.B)
		checkRead(in.C)
		if in.Op == 0x20 {
			checkRead(slots.Slot(e.f.Sources[in.Source].Wasm.A))
		}
		markWrite := func(s slots.Slot) {
			if s != slots.NoSlot {
				memGen[s] = 0
			}
			if !isSpilled(s) {
				return
			}
			gen[s] = curGen
			lastAccess[s] = pc
		}
		markWrite(in.Dst)
		if in.Op == 0x21 || in.Op == 0x22 {
			markWrite(slots.Slot(e.f.Sources[in.Source].Wasm.A))
		}
	}
	return omit
}

func (e *functionEmitter) beginGuardTrap(source uint64) {
	e.guardTrapPending = true
	e.guardTrapSource = source
}

func (e *functionEmitter) markGuardTrap() {
	if !e.guardTrapPending {
		return
	}
	e.guardTrapPending = false
	pcLabel := e.a.label()
	e.a.markNonBranch(pcLabel)
	var handler int
	if e.loopCallRegsSaved {
		if e.loopGuardTrap == 0 {
			e.loopGuardTrap = e.a.label() + 1
		}
		handler = e.loopGuardTrap - 1
	} else {
		if e.guardTrap == 0 {
			e.guardTrap = e.a.label() + 1
		}
		handler = e.guardTrap - 1
	}
	e.guardTrapSites = append(e.guardTrapSites, guardTrapSite{
		pcLabel:      pcLabel,
		handlerLabel: handler,
		source:       e.guardTrapSource,
	})
}

func (e *functionEmitter) finishGuardTrap() {
	if e.guardTrapPending {
		panic("codegen: guarded memory trap site not marked")
	}
}

func (e *functionEmitter) emitGuardTrap() {
	if e.loopGuardTrap != 0 {
		e.a.mark(e.loopGuardTrap - 1)
		e.restoreLoopCallRegisters()
		if e.guardTrap == 0 {
			e.guardTrap = e.a.label() + 1
		}
		e.a.branch(e.guardTrap-1, false, 0)
	}
	if e.guardTrap != 0 {
		e.a.mark(e.guardTrap - 1)
		e.contextConst(nativeabi.PayloadOffset, uint64(wasm.TrapMemoryBounds))
		e.rawStatus(nativeabi.Trap)
	}
}

func (e *functionEmitter) trapExit(code wasm.TrapCode, source uint64) int {
	label := e.a.label()
	e.trapExits = append(e.trapExits, nativeTrapExit{label, code, source, e.currentRegisterPlan()})
	return label
}

func (e *functionEmitter) emitCallExits(config Config) {
	baseline := e.currentRegisterPlan()
	for _, call := range e.callExits {
		e.useRegisterPlan(call.registers)
		e.a.mark(call.label)
		if len(config.LinkedSignatures) != 0 &&
			(e.f.Code[call.pc].Op == 0x11 || e.f.Code[call.pc].Op == 0x14) && e.linkedIndirect(call.pc, config) {
			continue
		}
		e.contextConst(nativeabi.SourceOffset, call.source)
		e.leave(nativeabi.Call, uint64(call.pc), uint64(call.pc+1))
	}
	e.useRegisterPlan(baseline)
}
func (e *functionEmitter) emitTrapExits() {
	baseline := e.currentRegisterPlan()
	for _, trap := range e.trapExits {
		e.useRegisterPlan(trap.registers)
		e.a.mark(trap.label)
		e.trap(trap.code, trap.source)
	}
	e.useRegisterPlan(baseline)
}
