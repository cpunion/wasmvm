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

type Limits struct {
	MaxCodeBytes              uint64
	MaxInstructions, MaxSlots uint32
}

func DefaultLimits() Limits { return Limits{64 << 20, 1 << 20, 1 << 20} }

// CompiledFunction is immutable. A continuation is an original slot-code PC,
// never an interior machine address. ReferenceSlots conservatively describes
// every reference-bearing slot in the current frame (root-map ID zero).
type CompiledFunction struct {
	NativeAtomics uint32
	Entry         nativeabi.Entry
	// LinkedEntry is a compiler-only target after ordinary entry checks.
	// Its caller must establish the checked frame and root map. Unmetered
	// frame-register bodies enter at PC zero without reading Continuation;
	// other policies require their dispatch PC in the context.
	LinkedEntry                   uint32
	Function                      *slots.Function
	Offsets                       []uint32
	ReferenceSlots                []uint32
	Helpers, Calls, EdgeCopies    uint32
	FusedIntegers                 uint32
	ByteSwaps                     uint32
	MixedIntegers                 uint32
	ForwardedPredicates           uint32
	UsesMemory                    bool
	BoundsElided                  uint32
	DirectMemoryOperands          uint32
	ForwardedMemory               uint32
	MemoryGuards, GuardedAccesses uint32
	LoopGuards                    uint32
	RegisterRegions               uint32
	AllocationBlocks              uint32
	ValueVersions, ValuePhis      uint32
	ValueLoops                    uint32
	DeferredFrameCopies           uint32
	DeferredPredicates            uint32
	DeferredPredicateLiterals     uint32
	// Generated private backedge polls, excluding header/guard/cold polls.
	PrivatePollOffsets            []uint32
	CoalescedSlotGroups           uint32
	HoistedLiterals               uint32
	NativeLoops                   uint32
	UnrolledLoops, UnrolledCopies uint32
	DeadScalarOps                 uint32
	MemoryGrows                   uint32
	ForwardedScalars              uint32
	InlinedCalls, InlineSlots     uint32
	InlineFrames                  uint32
	UsesRuntimeData               bool
	GlobalIndices                 []uint32
	NativeGlobals                 uint32
	NativeTables, NativeFunctions uint32
	NativeVectors                 uint32
	FusedVectors                  uint32
	AliasedVectorReads            uint32
	NativeHeap                    uint32
	HeapCaches                    uint32
	GuardedStructLoops            uint32
	ForwardedHeap                 uint32
	NativeBulk                    uint32
	NativeAllocations             uint32
	NativeAllocationBatch         uint32
	CallRelocations               []CallRelocation
	DispatchRelocations           []uint32
	FastLeafEntry                 uint32
	HasFastLeaf                   bool
	FastLeafRelocations           []CallRelocation
	FastDispatchRelocations       []uint32
	DirectIR                      bool
	DirectCallEntry               uint32
	HasDirectCall                 bool
	DirectIRHasCalls              bool
	DirectIRHasLeafCalls          bool
	DirectIRLeafInlineSlots       uint32
	DirectIRStackBytes            uint32
	DirectCallRelocations         []CallRelocation
	DirectDispatchRelocations     []uint32
	TrapSites                     []nativeabi.TrapSite
}

// CompileFunction consumes trusted, immutable output of slot lowering. It emits
// complete control flow, integer operations, local/constant/select operations
// and explicit runtime exits for the remaining Core 2.0 semantics. A driver
// must service RuntimeHelper/Call; the compiler never inserts an interpreter.
// Payload[3] enables semantic fuel; Budget bounds native instructions per slice.
// RuntimeHelper/Call publish the instruction PC in Payload[0] and the next PC
// in Continuation. Return publishes its PC for multi-result marshalling.
// Move publishes a large edge-copy plan in Payload[0] and its destination PC
// in Continuation; the driver copies it in bounded, cancelable chunks.
func CompileFunction(arch string, f *slots.Function, limits Limits) (*CompiledFunction, error) {
	return compileFunction(arch, f, limits, Config{}, nil)
}

// CompileUnmeteredFunction emits bounded interrupt polls without periodic host
// round trips or dynamic fuel checks. The driver must supply canonical scalar
// values (Hi == 0), as required by value.Value, and Payload[3] == 0. Budget is
// unused. All scalar slots are canonical on exit; vectors retain all 128 bits.
// The shared runtime selects this tier for calls without semantic fuel.
func CompileUnmeteredFunction(arch string, f *slots.Function, limits Limits) (*CompiledFunction, error) {
	return compileFunction(arch, f, limits, Config{Unmetered: true}, nil)
}

// Config records validated module assumptions. Entry checks the minimum memory
// length before any optimized access; every resume repeats this binding check.
type Config struct {
	Unmetered          bool
	MemoryMinimumPages uint32
	// MemoryMaximumPages records a bounded declared maximum for memory 0 when
	// MemoryHasMax is true (default 64-KiB memory32). Growth exceeding this
	// declared limit is spec-guaranteed to fail without host side effects.
	MemoryHasMax       bool
	MemoryMaximumPages uint32
	// MemoryPageSizes follows memory index order; nil means default 64-KiB pages.
	MemoryPageSizes []uint64
	X86Features     X86Features
	ARM64Features   ARM64Features
	// DirectCallees contains only immutable definitions in the same module.
	// An expanded entry requires InlineFrames additional logical frames and
	// InlineSlots remaining slots for the original nested call tree. The runtime
	// must select an ordinary entry when either invocation quota does not fit.
	DirectCallees map[uint32]*slots.Function
	// IndirectCallees indexes bounded leaf candidates by the call's type index.
	// Every candidate must have that validated structural signature. Identity
	// is checked against the current instance's function reference at runtime.
	IndirectCallees map[uint32][]uint32
	FunctionCount   uint32
	// ScalarImports enables guarded integer-storage accessors among imports.
	ScalarImports  uint32
	TableCount     uint32
	SharedMemories []bool
	MemoryCount    uint32
	// Globals follows validated imported-then-defined global index order.
	Globals []module.GlobalType
	// HeapTypes contains the validated module-local aggregate definitions.
	HeapTypes []module.TypeDef
	// NativeAllocations requires the driver's prepare/finish batch protocol.
	NativeAllocations bool
	// NativeThreads requires stable shared views and machine atomic helpers.
	NativeThreads bool
	// LinkedCallees enables bounded native direct calls within this module.
	// All linked bodies use the same sorted global binding layout. The caller
	// must resolve CallRelocations before publishing any linked body.
	LinkedCallees map[uint32]*slots.Function
	LinkedGlobals []uint32
	// LinkedSignatures follows defined-function order. LinkedTypeLabels maps
	// module type indices to the same validated structural identities.
	LinkedSignatures []uint32
	LinkedTypeLabels []uint32
	// SharedDispatch leaves forward address relocations for one module table
	// per policy. The owner must append and link that table before publication.
	SharedDispatch bool
	// NativeFrameRegisters retains Used/Depth/Top in dedicated callee-saved words.
	// Only unmetered linked modules may enable it, consistently for every body.
	// Ordinary entries reload state and all exits publish it to the record/view.
	NativeFrameRegisters bool
	// NativeFunction identifies an unmetered linked body by module index + 1.
	// Zero retains record-based function identity. Linked modules set this for
	// every body so identity is published only when execution leaves native code.
	NativeFunction uint64
	// NativeCallLimits uses host-checked effective slot/depth bounds in the
	// private call view. Every linked body must use the same convention.
	NativeCallLimits bool
	// GuardedMemory enables hardware signal-trapping bounds checks against a
	// 6 GiB PROT_NONE virtual reservation for single private 32-bit 64-KiB memory.
	GuardedMemory bool
	// OmitOffsets skips computing the per-PC machine offset table on
	// CompiledFunction when the caller only needs entry/relocation metadata.
	OmitOffsets bool
	// ResumablePCsOnly restricts dispatch table entries and PC labels to PCs
	// that can be targeted by branches, handlers, polls, calls, or resumable
	// runtime exits. Requires OmitOffsets and Unmetered; eliminates interior
	// basic-block peephole barriers and unreachable cold-entry copies.
	ResumablePCsOnly bool
	// StickyCancel certifies that ControlOffset is set only by sticky
	// cancellation (never resumed in-place), allowing short leaf returns to
	// omit redundant polls and fast-leaf callees to abort directly to exit.
	StickyCancel bool
	// PinMemoryBase certifies that MemoryBase is bound for every linked body
	// in a single private guarded-memory module so x16 stays pinned across calls.
	PinMemoryBase bool
	// EmitFastLeaf compiles an eligible leaf function with a register-only
	// FastLeafEntry (plus Go C-ABI and generic LinkedEntry adapters).
	EmitFastLeaf bool
	// FastLeafCallees maps defined function indices to FastLeaf callees whose
	// FastLeafEntry can be called directly without CallRecord/frame setup.
	FastLeafCallees map[uint32]*slots.Function
	// FastLeafIndirectSigs marks module type indices whose defined callees are
	// all FastLeaf functions, enabling register-only indirect dispatch.
	FastLeafIndirectSigs []bool
	// SharedFastDispatch emits forward relocations for the shared 8-byte-row
	// fast-leaf indirect dispatch table.
	SharedFastDispatch bool
	// MaxFastLeafSlots bounds the stack/slot headroom needed by fast-leaf
	// indirect targets in this module.
	MaxFastLeafSlots uint32
	// CalleeSavedCalls preserves x19..x25 and v8..v15 across ARM64 unmetered
	// linked calls, unwinding saved registers to parent arena frames on cold exits.
	CalleeSavedCalls bool
	// DirectIRCallees maps defined function indices to Direct-IR-closed callees
	// callable directly via DirectCallEntry without CallRecord/arena frame setup.
	DirectIRCallees map[uint32]DirectIRCalleeInfo
	// DirectIRIndirectSigs marks module type indices whose valid targets on
	// table 0 are strictly Direct-IR-closed functions of this module.
	DirectIRIndirectSigs []bool
	// DirectIRIndirectAllLeaf marks DirectIRIndirectSigs entries where every
	// matching defined target is a leaf (no calls or tail calls).
	DirectIRIndirectAllLeaf []bool
	// DirectIRNoTailCalls certifies that no Direct-IR-closed function in the
	// module uses tail calls, so callers can restore callUsed with a constant sub.
	DirectIRNoTailCalls bool
	// DirectIRContiguousFuncIDs certifies that RuntimeData[first+delta] ==
	// RuntimeData[first] + delta for every defined function of the instance.
	DirectIRContiguousFuncIDs bool
	// DirectIRLeafQuotaPrechecked certifies that selectUnmeteredEntry enforces
	// depth+1 <= maxFrames and used+selfSlots+DirectIRLeafInlineSlots <= maxSlots
	// before entering this function, allowing leaf calls to omit per-call checks.
	DirectIRLeafQuotaPrechecked bool
	// DirectIRLeafPrecheck marks defined function rows eligible for
	// DirectIRLeafQuotaPrechecked (top-level only, never called internally).
	DirectIRLeafPrecheck []bool
	// SharedDirectDispatch emits forward relocations for the shared Direct-IR
	// indirect dispatch table.
	SharedDirectDispatch bool
	// DirectIRReturnPC / DirectIRReturnSlots / DirectIRCanonicalSlots supply
	// canonical return marshalling and logical slot accounting for Direct-IR.
	DirectIRReturnPC       uint32
	DirectIRReturnSlots    []slots.Slot
	DirectIRCanonicalSlots uint32
}

const (
	maxRetainedCodeBytes   = 128 << 10
	maxRetainedLabels      = 8 << 10
	maxRetainedRelocations = 4 << 10
	maxRetainedVFTable     = 16 << 10
)

// ResetValueFlow releases pooled SSA value-flow buffers between compilation
// tiers that do not run unmetered linear scan.
func (c *Compiler) ResetValueFlow() {
	if c == nil {
		return
	}
	c.vfNodes = nil
	c.vfInputs = nil
	c.vfAccesses = nil
	c.vfOps = nil
	c.vfBlocks = nil
	c.vfEdges = nil
	c.vfEdgeVals = nil
	c.vfPending = nil
	c.vfDefNode = nil
	c.vfCurrent = nil
	c.vfEntry = nil
	c.vfIntervals = nil
}

// Compiler reuses bounded assembler scratch buffers across sequential function
// compilations on one worker. It must not be shared concurrently.
type Compiler struct {
	code                []byte
	alignBuf            []byte
	labels              []int
	fixups              []relocation
	tables              []tableRelocation
	addresses           []addressRelocation
	conditionalBranches []conditionalRelocation
	layoutBlocks        []branchLayoutBlock
	dataPositions       []int
	nonBranchLabels     []int
	loopLabels          []int
	peepholeBarriers    []uint64
	peepholeTraps       []uint64
	nonBranch           []bool
	pcs                 []int
	frequencies         []uint64
	freqEnds            []uint32
	freqDelta           []int32
	pollCache           []int8
	vfNodes             []valueFlowNode
	vfInputs            []int
	vfAccesses          []valueFlowAccess
	vfOps               []valueFlowOperation
	vfBlocks            []valueFlowBlock
	vfEdges             []valueFlowEdge
	vfEdgeVals          []slotNodePair
	vfPending           []int
	vfDefNode           []int32
	vfCurrent           []int32
	vfEntry             []int32
	vfIntervals         []registerInterval
}

func retainScratch[T any](buf []T, maxCap int) []T {
	if cap(buf) > maxCap {
		return nil
	}
	return buf[:0]
}

func (c *Compiler) CompileFunction(arch string, f *slots.Function, limits Limits, config Config) (*CompiledFunction, error) {
	return compileFunction(arch, f, limits, config, c)
}

func CompileFunctionWithConfig(arch string, f *slots.Function, limits Limits, config Config) (*CompiledFunction, error) {
	return compileFunction(arch, f, limits, config, nil)
}

func compileFunction(arch string, f *slots.Function, limits Limits, config Config, scratch *Compiler) (out *CompiledFunction, err error) {
	unmetered := config.Unmetered
	if config.NativeFrameRegisters && (!unmetered || config.LinkedCallees == nil) {
		return nil, wasm.ErrInvalid
	}
	if config.NativeFunction != 0 && (!config.NativeFrameRegisters || config.NativeFunction > 1<<32) {
		return nil, wasm.ErrInvalid
	}
	if config.NativeCallLimits && config.NativeFunction == 0 {
		return nil, wasm.ErrInvalid
	}
	pageSize := uint64(65536)
	if len(config.MemoryPageSizes) != 0 {
		if len(config.MemoryPageSizes) != max(1, int(config.MemoryCount)) {
			return nil, wasm.ErrInvalid
		}
		for _, size := range config.MemoryPageSizes {
			if size != 1 && size != 65536 {
				return nil, wasm.ErrInvalid
			}
		}
		pageSize = config.MemoryPageSizes[0]
	}
	if pageSize == 65536 && config.MemoryMinimumPages > 65536 {
		return nil, wasm.ErrInvalid
	}
	if config.GuardedMemory && (!unmetered || pageSize != 65536 || config.MemoryCount > 1 || len(config.SharedMemories) != 0 && config.SharedMemories[0]) {
		return nil, wasm.ErrInvalid
	}
	if config.X86Features&^x86KnownFeatures != 0 || arch != "amd64" && config.X86Features != 0 {
		return nil, wasm.ErrUnsupported
	}
	defer func() {
		if p := recover(); p != nil {
			if e, ok := p.(*wasm.Error); ok {
				out = nil
				err = e
			} else {
				panic(p)
			}
		}
	}()
	if f == nil || len(f.Code) == 0 || len(f.Slots) < int(f.LocalCount) {
		return nil, wasm.ErrInvalid
	}
	if uint64(len(f.Code)) > uint64(limits.MaxInstructions) || uint64(len(f.Slots)) > uint64(limits.MaxSlots) || uint64(len(f.Slots)) > math.MaxInt32/16 {
		return nil, wasm.ErrLimit
	}
	// Each continuation/table edge needs at least one word of code or metadata.
	// Bound label arrays before allocating them, even for enormous br_tables.
	if uint64(len(f.Code)) > limits.MaxCodeBytes/4 || uint64(len(f.Edges)) > limits.MaxCodeBytes/4 {
		return nil, wasm.ErrLimit
	}
	if err := checkFunction(f); err != nil {
		return nil, err
	}
	originalFunction := f
	if !config.NativeThreads {
		f = sharedMemoryHelpers(f, config.SharedMemories)
	}
	overhead, err := nativeabi.Overhead(arch)
	if err != nil {
		return nil, err
	}
	if overhead > limits.MaxCodeBytes {
		return nil, wasm.ErrLimit
	}
	a := assembler{arch: arch, bounded: true, limit: limits.MaxCodeBytes - overhead, longBranches: true, compactBranches: arch == "arm64", peephole: arch == "arm64" && unmetered, align32: arch == "arm64"}
	var pcs []int
	if scratch != nil {
		a.code = scratch.code[:0]
		if cap(scratch.labels) >= len(f.Code)+8 {
			a.labels = scratch.labels[:1]
			a.labels[0] = 0
		} else {
			a.labels = make([]int, 1, len(f.Code)+8)
		}
		a.fixups = scratch.fixups[:0]
		a.tables = scratch.tables[:0]
		a.addresses = scratch.addresses[:0]
		a.conditionalBranches = scratch.conditionalBranches[:0]
		a.layoutBlocks = scratch.layoutBlocks[:0]
		a.dataPositions = scratch.dataPositions[:0]
		a.nonBranchLabels = scratch.nonBranchLabels[:0]
		a.loopLabels = scratch.loopLabels[:0]
		a.alignBuf = scratch.alignBuf[:0]
		a.peepholeBarriers = scratch.peepholeBarriers[:0]
		a.peepholeTraps = scratch.peepholeTraps[:0]
		a.nonBranch = scratch.nonBranch[:0]
		if cap(scratch.pcs) >= len(f.Code) {
			pcs = scratch.pcs[:len(f.Code)]
		} else {
			pcs = make([]int, len(f.Code))
		}
		defer func() {
			clear(a.labels)
			scratch.code = retainScratch(a.code, maxRetainedCodeBytes)
			scratch.alignBuf = retainScratch(a.alignBuf, maxRetainedCodeBytes)
			scratch.labels = retainScratch(a.labels, maxRetainedLabels)
			scratch.fixups = retainScratch(a.fixups, maxRetainedRelocations)
			scratch.tables = retainScratch(a.tables, maxRetainedRelocations)
			scratch.addresses = retainScratch(a.addresses, maxRetainedRelocations)
			scratch.conditionalBranches = retainScratch(a.conditionalBranches, maxRetainedRelocations)
			scratch.layoutBlocks = retainScratch(a.layoutBlocks, maxRetainedRelocations)
			scratch.dataPositions = retainScratch(a.dataPositions, maxRetainedRelocations)
			scratch.nonBranchLabels = retainScratch(a.nonBranchLabels, maxRetainedRelocations)
			scratch.loopLabels = retainScratch(a.loopLabels, maxRetainedRelocations)
			scratch.peepholeBarriers = retainScratch(a.peepholeBarriers, maxRetainedLabels)
			scratch.peepholeTraps = retainScratch(a.peepholeTraps, maxRetainedLabels)
			scratch.nonBranch = retainScratch(a.nonBranch, maxRetainedLabels)
			scratch.pcs = retainScratch(pcs, maxRetainedLabels)
			scratch.frequencies = retainScratch(scratch.frequencies, maxRetainedLabels)
			scratch.freqEnds = retainScratch(scratch.freqEnds, maxRetainedLabels)
			scratch.freqDelta = retainScratch(scratch.freqDelta, maxRetainedLabels)
			scratch.pollCache = retainScratch(scratch.pollCache, maxRetainedLabels)
			scratch.vfNodes = retainScratch(scratch.vfNodes, maxRetainedLabels)
			scratch.vfInputs = retainScratch(scratch.vfInputs, maxRetainedLabels)
			scratch.vfAccesses = retainScratch(scratch.vfAccesses, maxRetainedLabels)
			scratch.vfOps = retainScratch(scratch.vfOps, maxRetainedLabels)
			scratch.vfBlocks = retainScratch(scratch.vfBlocks, maxRetainedRelocations)
			scratch.vfEdges = retainScratch(scratch.vfEdges, maxRetainedRelocations)
			scratch.vfEdgeVals = retainScratch(scratch.vfEdgeVals, maxRetainedRelocations)
			scratch.vfPending = retainScratch(scratch.vfPending, maxRetainedLabels)
			scratch.vfDefNode = retainScratch(scratch.vfDefNode, maxRetainedLabels)
			scratch.vfCurrent = retainScratch(scratch.vfCurrent, maxRetainedVFTable)
			scratch.vfEntry = retainScratch(scratch.vfEntry, maxRetainedVFTable)
			scratch.vfIntervals = retainScratch(scratch.vfIntervals, maxRetainedLabels)
		}()
	} else {
		a.labels = make([]int, 1, len(f.Code)+8)
		pcs = make([]int, len(f.Code))
	}
	e := functionEmitter{a: &a, f: f, config: config, scratch: scratch, currentPC: -1, exit: a.label(), bad: a.label(), zero: a.label(), overflow: a.label(), unmetered: unmetered, memoryMinimum: uint64(config.MemoryMinimumPages) * pageSize, memoryPageSizes: config.MemoryPageSizes}
	e.frameRegisters = config.NativeFrameRegisters
	e.nativeFunction = config.NativeFunction
	e.nativeCallLimits = config.NativeCallLimits
	e.x86Features = config.X86Features
	e.arm64Features = config.ARM64Features
	e.nativeThreads = config.NativeThreads
	e.sharedMemories = config.SharedMemories
	e.sharedDefaultMemory = config.NativeThreads && len(config.SharedMemories) != 0 && config.SharedMemories[0]
	e.nativeBulk = unmetered && config.MemoryCount == 1 && (len(config.SharedMemories) == 0 || !config.SharedMemories[0])
	for i := range pcs {
		pcs[i] = a.label()
	}
	hasCalls := false
	hasIndirectCalls := false
	hasBulk := false
	hasAtomics := false
	hasMemSizeOrGrow := false
	hasSoftwareMem := false
	maxTables := uint64(config.TableCount)
	maxFuncs := uint64(config.FunctionCount)
	for _, in := range f.Code {
		if in.Op >= 0x10 && in.Op <= 0x15 {
			hasCalls = true
			if in.Op == 0x11 || in.Op == 0x13 || in.Op == 0x14 || in.Op == 0x15 {
				hasIndirectCalls = true
			}
			if in.Op == 0x11 {
				maxTables = max(maxTables, uint64(f.SourceB(in.Source))+1)
			}
		}
		if in.Op == 0x25 || in.Op == 0x26 {
			maxTables = max(maxTables, uint64(f.SourceA(in.Source))+1)
		}
		if in.Op == 0xd2 {
			maxFuncs = max(maxFuncs, uint64(f.SourceA(in.Source))+1)
		}
		if e.bulkMemoryOpcode(in) {
			e.usesMemory = true
			hasBulk = true
		}
		if config.NativeThreads && in.Op>>16 == 0xfe {
			hasAtomics = true
		}
		if in.Op == 0x3f || in.Op == 0x40 {
			hasMemSizeOrGrow = true
		}
		if isMemoryAccess(in.Op) && (f.Slots[in.A] == wasm.I64 || f.SourceMemoryOffset(in.Source) > nativeabi.GuardedMemoryMaxOffset) {
			hasSoftwareMem = true
		}
		if isMemoryAccess(in.Op) || in.Op == 0x3f || in.Op == 0x40 || config.NativeThreads && in.Op>>16 == 0xfe && (in.Op&0xffff <= 2 || in.Op&0xffff >= 0x10) {
			e.usesMemory = true
			index := f.SourceMemory(in.Source)
			if in.Op == 0x3f || in.Op == 0x40 {
				index = f.SourceA(in.Source)
			}
			if index != 0 && index >= config.MemoryCount {
				return nil, wasm.ErrInvalid
			}
			if index != 0 {
				e.sharedDefaultMemory = false
			}
			if in.Op != 0x40 && (index != 0 || config.NativeThreads && uint64(index) < uint64(len(config.SharedMemories)) && config.SharedMemories[index]) {
				e.memoryViews = true
			}
		}
	}
	e.sharedDefaultMemory = e.sharedDefaultMemory && e.memoryViews
	if config.GuardedMemory && unmetered && !e.usesMemory && !e.memoryViews && !e.sharedDefaultMemory && pageSize == 65536 && len(config.DirectCallees) != 0 {
		for _, in := range f.Code {
			if in.Op == 0x10 || in.Op == 0x12 {
				callee := config.DirectCallees[f.SourceA(in.Source)]
				if callee != nil && !CanExpandLeaf(callee, config.DirectCallees) && CanExpandGuardedLeaf(callee, config.DirectCallees) {
					e.usesMemory = true
					break
				}
			}
		}
	}
	e.guardedMemory = config.GuardedMemory && unmetered && e.usesMemory && !e.memoryViews && !e.sharedDefaultMemory && pageSize == 65536
	e.hasCalls = hasCalls
	e.pinMemoryBase = config.PinMemoryBase && unmetered && e.frameRegisters && arch == "arm64" && !e.memoryViews && !e.sharedDefaultMemory && pageSize == 65536
	e.fastLeaf = config.EmitFastLeaf && CanFastLeaf(arch, f, config) && !e.memoryViews && !e.sharedDefaultMemory
	e.calleeSavedCalls = config.CalleeSavedCalls && unmetered && e.frameRegisters && arch == "arm64" && !e.fastLeaf
	// Leaf functions with high register pressure save the three persistent
	// call-state registers across the body to expand the integer pool
	// (x26-x28 -> 18 base GPRs on ARM64; r13-r15 -> 6 GPRs on AMD64).
	e.leafCallRegisters = !e.fastLeaf && !e.calleeSavedCalls && unmetered && e.frameRegisters && !hasCalls && !e.memoryViews && !e.sharedDefaultMemory &&
		(arch == "arm64" && len(f.Slots) > 15 || arch == "amd64" && len(f.Slots) > 3)
	if e.leafCallRegisters {
		e.bodyBad = a.label()
	}
	e.start = a.label()
	a.mark(e.start)
	if e.frameRegisters {
		e.callConst(callTop, ^uint64(0))
		e.callLoad(callUsed, e.callContext(), uint32(nativeabi.UsedOffset))
		e.callLoad(callDepth, e.callContext(), uint32(nativeabi.DepthOffset))
	}
	e.header(uint64(len(f.Slots))*16, len(pcs))
	e.prepareHeapAccesses(config)
	if config.NativeAllocations && unmetered {
		e.allocationTypes = config.HeapTypes
		for _, in := range f.Code {
			if _, ok := e.heapAllocationType(in); ok {
				e.hasAllocations = true
				break
			}
		}
	}
	globalIndices, usesRuntimeData := e.prepareRuntimeData(config)
	e.callTopEntry()
	e.linkedStart = a.label()
	a.mark(e.linkedStart)
	e.memoryFunctions, e.memoryTables, e.memoryGlobals, e.memoryBindings = config.FunctionCount, config.TableCount, uint32(len(config.Globals)), uint32(len(globalIndices))
	if e.usesMemory && (!e.memoryViews || e.sharedDefaultMemory) {
		e.prepareMemory()
	} else if e.pinMemoryBase {
		e.callLoad(5, e.callContext(), uint32(nativeabi.MemoryBaseOffset))
		e.contextLoad(0, nativeabi.ContinuationOffset)
	}
	regions := e.addNativeLoops(e.memoryRegions())
	if len(regions) != 0 {
		e.regionStarts = make(map[int]bool, len(regions))
		for start := range regions {
			e.regionStarts[start] = true
		}
	}
	e.usesMemoryLength = e.usesMemory
	if unmetered && !hasBulk && !hasAtomics && !e.memoryViews && !e.sharedDefaultMemory {
		hasMemLoop := false
		for _, r := range regions {
			if len(r.guards) != 0 || r.loop != nil && r.loop.memory != nil {
				hasMemLoop = true
				break
			}
		}
		if arch == "arm64" {
			if !e.hasAllocations && len(e.heapAccesses) == 0 {
				if !hasIndirectCalls {
					e.leafExtraRegs = append(e.leafExtraRegs, 14)
				}
				maxRuntimeOffset := (maxFuncs + maxTables*2 + uint64(len(config.Globals)) + uint64(len(globalIndices)) + uint64(config.MemoryCount)*2 + 4) * 8
				if len(f.Slots) < 1024 && maxRuntimeOffset < 32768 {
					e.leafExtraRegs = append(e.leafExtraRegs, 15)
				}
			}
			if !hasIndirectCalls && (!e.usesMemory || e.guardedMemory && !hasMemSizeOrGrow && !hasSoftwareMem && !hasMemLoop) {
				e.usesMemoryLength = false
				e.leafExtraRegs = append(e.leafExtraRegs, 17)
			}
		} else if arch == "amd64" && e.guardedMemory && e.frameRegisters && !hasIndirectCalls && !hasMemSizeOrGrow && !hasSoftwareMem && !hasMemLoop {
			e.usesMemoryLength = false
			e.leafExtraRegs = append(e.leafExtraRegs, 11)
		}
	}
	var initialPlan *registerPlan
	if unmetered {
		e.selectVectorConstants()
		e.selectRegisters(config, regions)
		regions = e.addStructLoops(regions)
		if !e.fastLeaf {
			e.reloadVectorConstants()
			e.prepareConstants()
			e.prepareRuntimeRegisters(config)
			e.prepareHeapCaches()
		}
		e.prepareLinearScan(regions, 1<<18)
		plan := e.currentRegisterPlan()
		initialPlan = plan
		if e.fastLeaf {
			e.planFastLeafFrame(regions)
			e.useRegisterPlan(nil)
			e.contextLoad(0, nativeabi.PayloadOffset+24)
			e.test(true)
			e.branch(e.bad, "ne")
			e.contextLoad(0, nativeabi.ContinuationOffset)
		} else {
			if e.calleeSavedCalls {
				e.planCalleeSavedFrame(regions)
			}
			e.useRegisterPlan(nil)
			e.contextLoad(0, nativeabi.PayloadOffset+24)
			e.test(true)
			e.branch(e.bad, "ne")
			if e.leafCallRegisters {
				e.saveLoopCallRegisters()
				e.leafCallSaved = true
			}
			if e.allocationPlans == nil {
				e.transitionRegisters(plan)
			}
			e.contextLoad(0, nativeabi.ContinuationOffset)
		}
	}
	var isLoopHeader []bool
	var isTarget []bool
	if unmetered {
		isTarget = make([]bool, len(f.Code))
		if len(f.Code) != 0 {
			isTarget[0] = true
		}
		for pc, in := range f.Code {
			if in.Op < slots.ControlBase {
				continue
			}
			kind := ir.TermKind(in.Op - slots.ControlBase)
			var count uint32
			switch kind {
			case ir.Jump:
				count = 1
			case ir.If, ir.IfNull, ir.IfCast:
				count = 2
			case ir.Table:
				count = in.Count
			}
			for i := uint32(0); i < count; i++ {
				edge := f.Edges[in.Extra+i]
				if int(edge.PC) < len(isTarget) {
					isTarget[edge.PC] = true
				}
				if arch == "arm64" && len(f.Code) <= 8192 && (kind == ir.Jump || kind == ir.If) && int(edge.PC) <= pc && int(edge.PC) < len(f.Code) && f.Code[edge.PC].Op < slots.ControlBase {
					if edge.PC/256 != uint32(pc)/256 || e.intraBucketReaches(int(edge.PC), pc, uint32(pc)/256) {
						if isLoopHeader == nil {
							isLoopHeader = make([]bool, len(f.Code))
						}
						isLoopHeader[edge.PC] = true
					}
				}
			}
		}
		for _, handler := range f.Handlers {
			for _, c := range handler.Catches {
				if int(c.PC) < len(isTarget) {
					isTarget[c.PC] = true
				}
			}
		}
		for _, catches := range f.Prompts {
			for _, c := range catches {
				if int(c.PC) < len(isTarget) {
					isTarget[c.PC] = true
				}
			}
		}
		e.branchTargets = isTarget
	}
	var resumable []bool
	if unmetered && config.ResumablePCsOnly && config.OmitOffsets {
		resumable = e.computeResumablePCs(isTarget, regions, config)
	}
	entryPCs := pcs
	dispatchPCs := pcs
	if resumable != nil {
		dispatchPCs = make([]int, len(pcs))
		for pc, l := range pcs {
			if resumable[pc] {
				dispatchPCs[pc] = l
			} else {
				dispatchPCs[pc] = e.bad
			}
		}
		entryPCs = dispatchPCs
	}
	if e.allocationPlans != nil {
		entryPCs = make([]int, len(pcs))
		entries := map[*registerPlan]int{}
		for pc, plan := range e.allocationPlans {
			if resumable != nil && !resumable[pc] {
				entryPCs[pc] = e.bad
				continue
			}
			label, ok := entries[plan]
			if !ok {
				label = a.label()
				entries[plan] = label
				e.allocationEntries = append(e.allocationEntries, allocationEdge{label: label, from: e.currentRegisterPlan(), to: plan})
			}
			entryPCs[pc] = label
		}
	}
	var linkedEntry, fastLeafEntry int
	if e.fastLeaf {
		linkedEntry, fastLeafEntry = e.emitFastLeafEntries(initialPlan)
		if e.allocationPlans == nil {
			e.useRegisterPlan(initialPlan)
		}
	} else {
		e.emitContinuationDispatch(entryPCs, resumable)
		linkedEntry = e.emitCallStart(pcs, initialPlan)
	}
	var offsets []uint32
	if !config.OmitOffsets {
		offsets = make([]uint32, len(pcs))
	}
	out = &CompiledFunction{Function: originalFunction, Offsets: offsets, UsesMemory: e.usesMemory, GlobalIndices: globalIndices, UsesRuntimeData: usesRuntimeData}
	out.HeapCaches = uint32(len(e.heapCaches))
	out.NativeAllocationBatch = e.allocationBatch
	out.AllocationBlocks = uint32(len(e.allocationStarts))
	if e.valueFlow != nil {
		out.ValueVersions = uint32(len(e.valueFlow.nodes))
		for _, node := range e.valueFlow.nodes {
			if node.phi {
				out.ValuePhis++
			}
		}
	}
	for _, in := range f.Code {
		if nativeVectorOpcode(in.Op) || nativeVectorMemoryOpcode(in.Op) {
			out.NativeVectors++
		}
	}
	if !config.OmitOffsets {
		for i, t := range f.Slots {
			if t.IsReference() {
				out.ReferenceSlots = append(out.ReferenceSlots, uint32(i))
			}
		}
	}
	var independentEntries []int
	var omitPCLabel []bool
	if arch == "arm64" && unmetered {
		e.slotZeroExt32 = e.computeSlotZeroExt32()
		if resumable == nil && len(f.Code) <= 8192 {
			omitPCLabel = e.planOmitPCLabels(isTarget)
		}
	}
	var regionStarts []int
	for pc := range regions {
		regionStarts = append(regionStarts, pc)
	}
	slices.Sort(regionStarts)
	regionPosition := 0
	combinedThrough := -1
	allocationBlock := 0
	for pc, in := range f.Code {
		if pc <= combinedThrough {
			continue
		}
		e.currentPC = pc
		if e.hasDeadTemps() {
			if pc%256 == 0 || e.regionStarts[pc] || (e.branchTargets != nil && e.branchTargets[pc]) {
				e.flushDeadTemps()
			}
		}
		for regionPosition < len(regionStarts) && regionStarts[regionPosition] <= pc {
			regionPosition++
		}
		e.nativeRegionLimit = 0
		if regionPosition < len(regionStarts) {
			e.nativeRegionLimit = regionStarts[regionPosition]
		}
		if edge, ok := e.loopBackedges[pc]; ok {
			e.flushDeadTemps()
			e.frameAliases = edge.aliases
			e.pollSnapshot = edge.snapshot
			if edge.branch != nil {
				e.transitionRegisters(edge.branch)
			}
			poll := a.label()
			a.mark(poll)
			e.privatePollLabels = append(e.privatePollLabels, poll)
			e.interrupt(uint32(pc))
			e.pollSnapshot = nil
			if edge.always {
				a.branch(edge.header, false, 0)
				if edge.registers != nil {
					e.useRegisterPlan(edge.registers)
				}
				independentEntries = append(independentEntries, pc)
				e.frameAliases = nil
				continue
			}
			if edge.snapshot != nil && edge.snapshot.predicate != nil {
				in := edge.snapshot.predicate.in
				e.predicateFlags(edge.snapshot.predicate)
				cc := x86IntegerCondition(in.Op)
				if arch == "arm64" {
					cc = armIntegerCondition(in.Op)
				}
				if !edge.yes {
					cc ^= 1
				}
				a.branch(edge.header, true, cc)
			} else if arch == "arm64" && edge.flags {
				cc := armIntegerCondition(f.Code[pc-1].Op)
				if !edge.yes {
					cc ^= 1
				}
				a.branch(edge.header, true, cc)
				out.ForwardedPredicates++
			} else {
				e.branchCondition(in.A, edge.header, edge.yes)
			}
			e.frameAliases = nil
			if edge.exitLabel != 0 {
				a.mark(edge.exitLabel)
			}
			e.materializeFrameSnapshot(edge.snapshot, true, !edge.yes)
			restoreMemory := edge.restoreMemory || e.loopBorrowedMemoryLength()
			savedCallRegs := edge.snapshot != nil && edge.snapshot.savedCallRegs
			if edge.registers != nil || savedCallRegs {
				e.transitionRegisters(edge.registers)
			}
			if savedCallRegs {
				e.restoreLoopCallRegisters()
			}
			if restoreMemory {
				e.prepareMemory()
			}
			if edge.exit != pc+1 {
				a.branch(e.targetPC(pcs, edge.exit), false, 0)
			}
			independentEntries = append(independentEntries, pc)
			continue
		}
		if e.allocationPlans != nil {
			for allocationBlock+1 < len(e.allocationStarts) && pc >= e.allocationStarts[allocationBlock+1] {
				allocationBlock++
			}
			e.allocationLimit = len(f.Code)
			if allocationBlock+1 < len(e.allocationStarts) {
				e.allocationLimit = e.allocationStarts[allocationBlock+1]
			}
			if pc == 0 {
				e.useRegisterPlan(e.allocationPlans[pc])
			} else {
				if e.hasDeadTemps() && e.currentRegisterPlan() != e.allocationPlans[pc] {
					e.flushDeadTemps()
				}
				e.transitionRegistersAt(e.allocationPlans[pc], pc)
			}
		}
		// Only fallthrough from the preceding constant proves an immediate.
		// Keep the original PC as a generic cold entry for branches/resumption.
		if regions[pc].heap == nil && unmetered && pc > 0 && pc%256 != 0 {
			previous := f.Code[pc-1]
			if (previous.Op == 0x41 || previous.Op == 0x42) && previous.Dst == in.B && in.B != slots.NoSlot {
				if e.hasDeadTemps() && canRegisterDivRemImmediate(arch, in.Op, f.SourceBits(previous.Source)) {
					e.flushDeadTempReg(11)
				}
				e.skippedCompare = pollCompare{}
				e.skipCompareResult, e.skipCompareSlot = e.canSkipCompareResult(pc, in.Dst), in.Dst
				ok := e.registerImmediate(in.Op, in.Dst, in.A, f.SourceBits(previous.Source)) ||
					e.frameImmediate(in.Op, in.Dst, in.A, f.SourceBits(previous.Source))
				e.skipCompareResult = false
				if ok {
					e.retireDeadTemps(pc)
					independentEntries = append(independentEntries, pc)
					continue
				}
			}
		}
		if e.hasDeadTemps() && in.Op == slots.ControlBase+uint32(ir.If) {
			e.flushDeadTemps()
		}
		if e.compareBranchFallthrough(pc, pcs) {
			out.ForwardedPredicates++
			independentEntries = append(independentEntries, pc)
			continue
		}
		e.skippedCompare = pollCompare{}
		if resumable != nil && !resumable[pc] {
			// Non-resumable straight-line PC: omit label barrier and cold entry.
		} else if omitPCLabel != nil && omitPCLabel[pc] {
			independentEntries = append(independentEntries, pc)
		} else if isLoopHeader != nil && isLoopHeader[pc] {
			e.flushDeadTemps()
			a.markLoopHeader(pcs[pc])
		} else {
			a.mark(pcs[pc])
		}
		isControl := in.Op >= slots.ControlBase
		if unmetered {
			if pc%256 == 0 || in.Op >= 0x10 && in.Op <= 0x15 || isControl && e.needsControlPoll(pc) {
				e.flushDeadTemps()
				e.interrupt(uint32(pc))
			}
		} else {
			e.boundary(uint32(pc), in.Source, in.Op >= 0x10 && in.Op <= 0x15 || isControl)
		}
		if region, ok := regions[pc]; ok {
			e.flushDeadTemps()
			e.emitMemoryRegion(pc, region, pcs, out)
			for entry := pc + 1; entry <= region.end; entry++ {
				independentEntries = append(independentEntries, entry)
			}
			combinedThrough = region.end
			continue
		}
		if end, ok := e.combineARM64CompareBranch(pc, pcs); ok {
			out.ForwardedPredicates++
			for entry := pc + 1; entry <= end; entry++ {
				independentEntries = append(independentEntries, entry)
			}
			combinedThrough = end
			continue
		}
		if end, ok := e.combinePlain(pc, 0, out); ok {
			e.retireDeadTemps(end)
			for entry := pc + 1; entry <= end; entry++ {
				independentEntries = append(independentEntries, entry)
			}
			combinedThrough = end
			continue
		}
		if e.hasDeadTemps() {
			safe, clob11 := e.deadTempOpSafe(in, true)
			if !safe {
				e.flushDeadTemps()
			} else {
				if clob11 {
					e.flushDeadTempReg(11)
				}
				if isScalarIntegerLoad(in.Op) || isScalarIntegerStore(in.Op) {
					e.flushDeadTempsAfter(pc)
				}
			}
		}
		if e.atomicInstruction(in, uint32(pc)) {
			out.NativeAtomics++
			if in.Op&0xffff <= 2 && e.atomicShared(in) {
				out.Helpers++ // Queue/pending-registration fallback remains complete.
			}
			continue
		}
		switch op := in.Op; {
		case isControl:
			kind := ir.TermKind(op - slots.ControlBase)
			switch kind {
			case ir.Return:
				if e.fastLeaf {
					e.emitFastLeafReturn(in)
					continue
				}
				if config.LinkedCallees != nil {
					e.linkedReturn(pc)
					continue
				}
				e.leave(nativeabi.Return, uint64(pc), uint64(pc))
			case ir.Trap:
				e.trap(wasm.TrapUnreachable, f.SourceOffset(in.Source))
			case ir.Jump:
				e.edge(in.Extra, pcs, pc+1)
			case ir.IfCast:
				out.Helpers++
				e.contextConst(nativeabi.SourceOffset, f.SourceOffset(in.Source))
				e.leave(nativeabi.RuntimeHelper, uint64(pc), uint64(pc))
			case ir.IfNull:
				e.nullConditionalEdges(in, pcs, pc+1)
			case ir.If:
				e.conditionalEdges(in, pcs, pc+1)
			case ir.Table:
				targets := make([]int, in.Count)
				direct := make([]bool, in.Count)
				curPlan := e.currentRegisterPlan()
				for i := range targets {
					edge := e.f.Edges[in.Extra+uint32(i)]
					if edge.Count == 0 && e.frameAliases == nil &&
						(e.allocationPlans == nil || e.allocationPlans[edge.PC] == curPlan) {
						targets[i] = e.targetPC(pcs, int(edge.PC))
						direct[i] = true
					} else {
						targets[i] = a.label()
					}
				}
				e.slotLoad(in.A, 0, false, false)
				e.constant(1, uint64(in.Count-1))
				e.compare(false)
				if arch == "arm64" {
					a.word(0x1a8a3129) // csel w9, w9, w10, lo
				} else {
					valid := a.label()
					e.branch(valid, "lo")
					e.constant(0, uint64(in.Count-1))
					a.mark(valid)
				}
				a.dispatch(targets)
				for i, l := range targets {
					if direct[i] {
						continue
					}
					a.mark(l)
					e.edge(in.Extra+uint32(i), pcs, -1)
				}
			}
		case nativeVectorOpcode(op):
			e.vectorInstruction(in)
		case module.IsWideArithmetic(op):
			e.wideArithmetic(in)
		case plainOpcode(op):
			e.skipCompareResult, e.skipCompareSlot = e.canSkipCompareResult(pc, in.Dst), in.Dst
			e.plain(in, false)
			e.skipCompareResult = false
			e.retireDeadTemps(pc)
		case (op == 0x23 || op == 0x24) && e.globalInstruction(in, config):
			out.NativeGlobals++
			e.retireDeadTemps(pc)
		case (op == 0x25 || op == 0x26 || op == 0xd2) && e.referenceInstruction(in, config):
			if op == 0xd2 {
				out.NativeFunctions++
			} else {
				out.NativeTables++
			}
		case e.heapInstruction(in):
			out.NativeHeap++
		case e.heapAllocation(in, uint32(pc)):
			out.NativeAllocations++
			out.Helpers++ // The checked slow allocation remains an explicit exit.
		case e.bulkMemoryOpcode(in):
			e.bulkMemory(in, uint32(pc))
			out.NativeBulk++
		case op == 0x40:
			out.MemoryGrows++
			if unmetered && config.MemoryHasMax && config.MemoryMaximumPages <= 65536 && !e.memoryViews && !e.sharedDefaultMemory && f.SourceA(in.Source) == 0 && pageSize == 65536 && int(in.A) < len(f.Slots) && f.Slots[in.A] == wasm.I32 {
				// Any growth exceeding the module's declared maximum is guaranteed
				// by the Wasm specification to fail and return -1 with no effect.
				slow, done := a.label(), a.label()
				e.slotLoad(in.A, 0, false, false) // x9/eax = zero-extended uint32 delta
				if arch == "arm64" {
					a.word(0xd350fc00 | 17<<5 | 10) // lsr x10, x17, #16
					a.word(0x8b09014a)              // add x10, x10, x9
					e.constant(0, uint64(config.MemoryMaximumPages)+1)
					a.word(0xeb09015f) // cmp x10, x9
					e.branch(slow, "lo")
				} else {
					a.bytes(0x4c, 0x89, 0xda)       // mov rdx, r11
					a.bytes(0x48, 0xc1, 0xea, 0x10) // shr rdx, 16
					a.bytes(0x48, 0x01, 0xc2)       // add rdx, rax
					e.constant(1, uint64(config.MemoryMaximumPages)+1)
					a.bytes(0x48, 0x39, 0xca) // cmp rdx, rcx
					e.branch(slow, "lo")
				}
				if in.Dst != slots.NoSlot {
					e.constant(0, 0xffffffff)
					e.slotStore(in.Dst, 0, false)
				}
				a.branch(done, false, 0)
				a.mark(slow)
				e.contextConst(nativeabi.SourceOffset, f.SourceOffset(in.Source))
				e.leave(nativeabi.GrowMemory, uint64(pc), uint64(pc+1))
				a.mark(done)
				continue
			}
			e.contextConst(nativeabi.SourceOffset, f.SourceOffset(in.Source))
			e.leave(nativeabi.GrowMemory, uint64(pc), uint64(pc+1))
		case op == 0x12 || op == 0x13 || op == 0x15:
			out.Calls++
			if op == 0x12 {
				calleeIdx := f.SourceA(in.Source)
				if callee := config.DirectCallees[calleeIdx]; e.inlineTailLeaf(pc, callee, config.DirectCallees) {
					out.InlinedCalls++
					out.InlineSlots = max(out.InlineSlots, uint32(len(callee.Slots)))
					continue
				}
				if e.linkedTailCall(pc, config.LinkedCallees[calleeIdx]) {
					continue
				}
			}
			e.contextConst(nativeabi.SourceOffset, f.SourceOffset(in.Source))
			// Tail calls discard this continuation in the common frame driver.
			e.leave(nativeabi.Call, uint64(pc), uint64(pc))
		case op == 0x10 || op == 0x11 || op == 0x14:
			out.Calls++
			if op == 0x10 && e.scalarStorageCall(pc, config, uint32(len(globalIndices))) {
				continue
			}
			var end int
			var expanded bool
			calleeIdx := f.SourceA(in.Source)
			if op == 0x10 {
				end, expanded = e.inlineLeaf(pc, config.DirectCallees[calleeIdx], config.DirectCallees)
				if expanded {
					out.InlineSlots = max(out.InlineSlots, uint32(len(config.DirectCallees[calleeIdx].Slots)))
				}
			} else if op == 0x11 {
				var needed uint32
				end, needed, expanded = e.inlineIndirect(pc, config)
				if expanded {
					out.InlineSlots = max(out.InlineSlots, needed)
					out.UsesRuntimeData = true
				}
			}
			if expanded {
				out.InlinedCalls++
				if end != pc {
					independentEntries = append(independentEntries, end)
					combinedThrough = end
				}
				continue
			}
			if (op == 0x11 || op == 0x14) && e.linkedFastLeafIndirect(pc, config) {
				out.InlinedCalls++
				continue
			}
			if (op == 0x11 || op == 0x14) && e.linkedIndirect(pc, config) {
				continue
			}
			if op == 0x10 && e.linkedFastLeafCall(pc, config.FastLeafCallees[calleeIdx]) {
				out.InlinedCalls++
				continue
			}
			if op == 0x10 && e.linkedCall(pc, config.LinkedCallees[calleeIdx]) {
				continue
			}
			e.contextConst(nativeabi.SourceOffset, f.SourceOffset(in.Source))
			e.leave(nativeabi.Call, uint64(pc), uint64(pc+1))
		case helperOpcode(op):
			out.Helpers++
			e.contextConst(nativeabi.SourceOffset, f.SourceOffset(in.Source))
			e.leave(nativeabi.RuntimeHelper, uint64(pc), uint64(pc+1))
		default:
			return nil, wasm.ErrUnsupported
		}
	}
	e.flushDeadTemps()
	e.currentPC = -1
	e.inColdEntry = true
	emitColdTail := func(start int, markFirst bool) {
		for cur := start; cur < len(f.Code); cur++ {
			if cur != start {
				if resumable == nil || resumable[cur] || a.labels[pcs[cur]] != 0 {
					a.branch(e.targetPC(pcs, cur), false, 0)
					return
				}
				if e.allocationPlans != nil {
					e.transitionRegistersAt(e.allocationPlans[cur], cur)
				}
			} else if markFirst {
				a.mark(pcs[cur])
			}
			in := f.Code[cur]
			if in.Op == slots.ControlBase+uint32(ir.If) {
				if cur%256 == 0 || e.needsControlPoll(cur) {
					e.interrupt(uint32(cur))
				}
				e.conditionalEdges(in, pcs, -1)
				return
			}
			if in.Op == slots.ControlBase+uint32(ir.Jump) {
				if cur%256 == 0 || e.needsControlPoll(cur) {
					e.interrupt(uint32(cur))
				}
				e.edge(in.Extra, pcs, -1)
				return
			}
			if !e.heapInstruction(in) && !e.atomicInstruction(in, uint32(cur)) && !((in.Op == 0x23 || in.Op == 0x24) && e.globalInstruction(in, config)) {
				e.plain(in, false)
			}
			if cur+1 >= len(f.Code) || resumable == nil || resumable[cur+1] || a.labels[pcs[cur+1]] != 0 {
				a.branch(e.targetPC(pcs, cur+1), false, 0)
				return
			}
		}
	}
	// A validated function never falls through its final terminator.
	for _, pc := range independentEntries {
		if resumable != nil && !resumable[pc] {
			continue
		}
		if e.allocationPlans != nil {
			e.useRegisterPlan(e.allocationPlans[pc])
		}
		emitColdTail(pc, true)
	}
	for _, fallback := range e.memoryFallbacks {
		e.useRegisterPlan(fallback.registers)
		a.mark(fallback.label)
		if !e.heapInstruction(f.Code[fallback.pc]) && !e.atomicInstruction(f.Code[fallback.pc], uint32(fallback.pc)) {
			e.plain(f.Code[fallback.pc], false)
		}
		if resumable != nil && fallback.pc+1 < len(f.Code) && !resumable[fallback.pc+1] && a.labels[pcs[fallback.pc+1]] == 0 {
			emitColdTail(fallback.pc+1, false)
		} else {
			a.branch(e.targetPC(pcs, fallback.pc+1), false, 0)
		}
	}
	e.emitAllocationEdges()
	if !e.fastLeaf {
		e.emitAllocationEntries(dispatchPCs, resumable)
	}
	e.emitPollExits()
	e.emitCallExits(config)
	e.emitLinkedCallExits()
	e.emitCallZeroSlows()
	e.emitCallResumes(pcs)
	e.emitSharedSizeReloads()
	e.emitTrapExits()
	e.emitGuardTrap()
	e.emitLinkedDispatch(config)
	if e.leafCallRegisters {
		a.mark(e.bodyBad)
		e.restoreLoopCallRegisters()
	}
	a.mark(e.bad)
	if e.fastLeaf || e.calleeSavedCalls {
		a.word(0xd10343bf) // sub sp, x29, #208
	}
	e.rawStatus(nativeabi.BadState)
	a.mark(e.zero)
	e.trapCode(wasm.TrapIntegerDivideByZero)
	a.mark(e.overflow)
	e.trapCode(wasm.TrapIntegerOverflow)
	e.emitStatusExit()
	a.mark(e.exit)
	out.InlineSlots = max(out.InlineSlots, e.inlineSlots)
	out.InlineFrames = e.inlineFrames
	out.EdgeCopies = e.edgeCopies
	out.MixedIntegers = e.mixedIntegers
	out.BoundsElided = e.boundsElided
	out.DirectMemoryOperands = e.directMemoryOperands
	out.ForwardedMemory = e.forwardedMemory
	out.AliasedVectorReads = e.aliasedVectorReads
	body, err := a.finish()
	if err != nil {
		return nil, err
	}
	out.Entry, err = nativeabi.Wrap(arch, body, limits.MaxCodeBytes)
	if err != nil {
		return nil, err
	}
	linkedPosition, _ := a.labelAt(linkedEntry)
	out.LinkedEntry = out.Entry.BodyOffset + uint32(linkedPosition)
	if e.fastLeaf {
		fastPosition, _ := a.labelAt(fastLeafEntry)
		out.FastLeafEntry = out.Entry.BodyOffset + uint32(fastPosition)
		out.HasFastLeaf = true
	}
	if !config.OmitOffsets {
		for i, l := range pcs {
			position, _ := a.labelAt(l)
			out.Offsets[i] = out.Entry.BodyOffset + uint32(position)
		}
		for _, label := range e.privatePollLabels {
			position, _ := a.labelAt(label)
			out.PrivatePollOffsets = append(out.PrivatePollOffsets, out.Entry.BodyOffset+uint32(position))
		}
	}
	for _, call := range e.linkedRelocations {
		position, _ := a.labelAt(call.label)
		out.CallRelocations = append(out.CallRelocations, CallRelocation{Offset: out.Entry.BodyOffset + uint32(position), Function: call.target})
	}
	for _, label := range e.dispatchRelocations {
		position, _ := a.labelAt(label)
		out.DispatchRelocations = append(out.DispatchRelocations, out.Entry.BodyOffset+uint32(position))
	}
	for _, call := range e.fastLeafRelocations {
		position, _ := a.labelAt(call.label)
		out.FastLeafRelocations = append(out.FastLeafRelocations, CallRelocation{Offset: out.Entry.BodyOffset + uint32(position), Function: call.target})
	}
	for _, label := range e.fastDispatchRelocations {
		position, _ := a.labelAt(label)
		out.FastDispatchRelocations = append(out.FastDispatchRelocations, out.Entry.BodyOffset+uint32(position))
	}
	if len(e.guardTrapSites) != 0 {
		out.TrapSites = make([]nativeabi.TrapSite, 0, len(e.guardTrapSites))
		for _, site := range e.guardTrapSites {
			pcPos, _ := a.labelAt(site.pcLabel)
			handlerPos, _ := a.labelAt(site.handlerLabel)
			out.TrapSites = append(out.TrapSites, nativeabi.TrapSite{
				PCOffset:      out.Entry.BodyOffset + uint32(pcPos),
				HandlerOffset: out.Entry.BodyOffset + uint32(handlerPos),
				Source:        site.source,
			})
		}
	}
	return out, nil
}

func isInteger(op uint32) bool {
	return op >= 0x45 && op <= 0x5a || op >= 0x67 && op <= 0x8a || op == 0xa7 || op == 0xac || op == 0xad || op >= 0xc0 && op <= 0xc4
}
func integerWide(op uint32) bool {
	return op >= 0x50 && op <= 0x5a || op >= 0x79 && op <= 0x8a || op == 0xac || op == 0xad || op >= 0xc2
}
func helperOpcode(op uint32) bool {
	return op >= 0xe0 && op <= 0xe6 || op == slots.SharedMemoryOp || op>>16 == 0xfe || op == 8 || op == 10 || op >= 0x23 && op <= 0x26 || op >= 0x28 && op <= 0x40 || op >= 0x5b && op <= 0x66 || op >= 0x8b && op <= 0xbf || op == 0xd2 || op == 0xd3 || op>>16 == 0xfb || op >= 0xfc0000 && op <= 0xfc0011 || op>>16 == 0xfd
}

func checkFunction(f *slots.Function) error {
	valid := func(s slots.Slot) bool { return s != slots.NoSlot && uint64(s) < uint64(len(f.Slots)) }
	for _, s := range f.Args {
		if !valid(s) {
			return wasm.ErrInvalid
		}
	}
	for _, m := range f.Moves {
		if !valid(m.Dst) || !valid(m.Src) {
			return wasm.ErrInvalid
		}
	}
	for _, e := range f.Edges {
		if uint64(e.PC) >= uint64(len(f.Code)) || uint64(e.Start)+uint64(e.Count) > uint64(len(f.Moves)) {
			return wasm.ErrInvalid
		}
	}
	for _, in := range f.Code {
		if uint64(in.Source) >= uint64(f.SourceCount()) {
			return wasm.ErrInvalid
		}
		for _, s := range []slots.Slot{in.A, in.B, in.C, in.Dst} {
			if s != slots.NoSlot && !valid(s) {
				return wasm.ErrInvalid
			}
		}
		if in.Op >= 0x20 && in.Op <= 0x22 && f.SourceA(in.Source) >= f.LocalCount {
			return wasm.ErrInvalid
		}
		if in.Op >= slots.ControlBase {
			if in.Op > slots.ControlBase+uint32(ir.IfNull) {
				return wasm.ErrInvalid
			}
			kind := ir.TermKind(in.Op - slots.ControlBase)
			switch kind {
			case ir.Return:
				if uint64(in.Extra)+uint64(in.Count) > uint64(len(f.Args)) {
					return wasm.ErrInvalid
				}
			case ir.Trap:
			case ir.Jump, ir.If, ir.Table, ir.IfNull, ir.IfCast:
				if in.Count == 0 || kind == ir.Jump && in.Count != 1 || (kind == ir.If || kind == ir.IfNull || kind == ir.IfCast) && in.Count != 2 || uint64(in.Extra)+uint64(in.Count) > uint64(len(f.Edges)) {
					return wasm.ErrInvalid
				}
			default:
				return wasm.ErrInvalid
			}
		}
		if in.Op == 8 || in.Op == 10 || in.Op >= 0x10 && in.Op <= 0x15 || in.Op>>16 == 0xfb || module.IsWideArithmetic(in.Op) || in.Op >= 0xe0 && in.Op <= 0xe6 {
			outputs := 0
			if in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x14 || in.Op>>16 == 0xfb || module.IsWideArithmetic(in.Op) || in.Op >= 0xe0 && in.Op <= 0xe6 {
				outputs = f.SourceOutputs(in.Source)
			}
			if uint64(in.Extra)+uint64(in.Count)+uint64(outputs) > uint64(len(f.Args)) {
				return wasm.ErrInvalid
			}
			if module.IsWideArithmetic(in.Op) {
				count := uint32(2)
				if in.Op <= 0xfc0014 {
					count = 4
				}
				if in.Count != count || outputs != 2 || f.Args[in.Extra+count] == f.Args[in.Extra+count+1] {
					return wasm.ErrInvalid
				}
				for _, slot := range f.Args[in.Extra : in.Extra+count+2] {
					if f.Slots[slot] != wasm.I64 {
						return wasm.ErrInvalid
					}
				}
			}
		}
	}
	return nil
}
