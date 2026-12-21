// Package nativeexec connects owned generated code to the common frame machine.
// Calls, host requests and explicit runtime helpers never interpret a function.
package nativeexec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// DirectIRInput passes an optimized, verified SSA ir.Function into nativeexec
// for Direct Typed-IR -> Native compilation, bypassing slots.Function lowering.
type DirectIRInput struct {
	IR           *ir.Function
	InlineFrames uint32
	InlineSlots  uint32
}

type Module struct {
	code                *native.Code
	shared              *sharedState
	entries             []functionEntries
	first               uint32
	linked              bool
	maxInlineSlots      uint32
	maxInlineFrames     uint32
	maxDirectStackBytes uint32
}

type Lease struct {
	code                *native.Lease
	shared              *sharedState
	entries             []functionEntries
	first               uint32
	linked              bool
	maxInlineSlots      uint32
	maxInlineFrames     uint32
	maxDirectStackBytes uint32
	closed              atomic.Bool
}

type functionEntries struct {
	function                  *slots.Function
	ordinaryCode              *slots.Function
	inlineCode                *slots.Function
	linkedCode                *slots.Function
	ordinary, expanded        uint32
	inlineSlots, inlineFrames uint32
	requiredSlots             uint32
	hasExpansion              bool
	directIR                  bool
	directIRHasCalls          bool
	directRuntimeData         bool
	usesRuntimeData           bool
	globals                   []uint32
	inlineGlobals             []uint32
	allocationBatch           uint32
	nativeMemory              bool
	integerOnly               bool
}

type meteredFunctionEntry struct {
	entry        uint32
	runtimeData  bool
	globals      []uint32
	nativeMemory bool
	integerOnly  bool
}

type unexpandedEntry struct {
	code            *native.Code
	lease           *native.Lease
	globals         []uint32
	runtimeData     bool
	nativeMemory    bool
	integerOnly     bool
	allocationBatch uint32
}

type lazyPlan struct {
	m                 *slots.Module
	limits            codegen.Limits
	baseConfig        codegen.Config
	linkedCallees1    map[uint32]*slots.Function
	linkedGlobals     []uint32
	linkedSignatures  []uint32
	keys              []uint32
	importedFunctions uint32
	hasLinked         bool
	allowLink         bool
	guardedMemory0    bool
	integerOnly       bool
	perFuncInteger    []bool
	entries           []functionEntries
}

// sharedState coordinates lifetime and lazy compilation (metered Tier 1 and
// tight-quota unexpanded fallbacks) across a Module and all live Leases so
// existing Stores remain callable even after CompiledModule.Close()/Engine.Close().
type sharedState struct {
	code *native.Code
	plan *lazyPlan

	mu             sync.Mutex
	refs           int
	retired        bool
	remainingBytes uint64

	meteredReady   atomic.Bool
	meteredCode    *native.Code
	meteredLease   *native.Lease
	meteredEntries []meteredFunctionEntry
	meteredLinked  bool

	unexpanded map[int]*unexpandedEntry
}

func (s *sharedState) freeLocked() {
	if s.meteredLease != nil {
		s.meteredLease.Close()
		s.meteredLease = nil
	}
	if s.meteredCode != nil {
		s.meteredCode.Close()
		s.meteredCode = nil
	}
	for k, u := range s.unexpanded {
		if u != nil {
			if u.lease != nil {
				u.lease.Close()
			}
			if u.code != nil {
				u.code.Close()
			}
		}
		delete(s.unexpanded, k)
	}
	s.unexpanded = nil
	s.plan = nil
}

func (s *sharedState) retireModule() {
	if s == nil {
		return
	}
	var codeToClose *native.Code
	s.mu.Lock()
	if !s.retired {
		s.retired = true
		codeToClose = s.code
		s.code = nil
		s.refs--
		if s.refs == 0 {
			s.freeLocked()
		}
	}
	s.mu.Unlock()
	if codeToClose != nil {
		codeToClose.Close()
	}
}

func (s *sharedState) releaseLease() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.refs--
	if s.refs == 0 {
		s.freeLocked()
	}
	s.mu.Unlock()
}

// InlinePublished reports whether function index published an SSA-inlined
// variant together with its combined logical frame and slot headroom requirements.
func (m *Module) InlinePublished(index int) (inlineFrames, requiredSlots uint32, ok bool) {
	if m == nil || index < 0 || index >= len(m.entries) {
		return 0, 0, false
	}
	e := &m.entries[index]
	if e.inlineCode == nil || !e.hasExpansion {
		return 0, 0, false
	}
	return e.inlineFrames, e.requiredSlots, true
}

// DirectIRPublished reports whether function index was compiled directly from
// typed SSA IR, bypassing slots.Function lowering on the unmetered hot path.
func (m *Module) DirectIRPublished(index int) bool {
	if m == nil || index < 0 || index >= len(m.entries) {
		return false
	}
	return m.entries[index].directIR
}

// Compile prepares the unmetered execution tier in a single pass within the
// aggregate code-byte budget; metered Tier 1 and tight-quota unexpanded bodies
// compile lazily within the remaining budget when first needed.
// Publication is atomic: no executable allocation survives a failed compile.
func Compile(ctx context.Context, m *slots.Module, limits codegen.Limits) (*Module, error) {
	return CompileWithIR(ctx, m, nil, limits)
}

// CompileWithIR compiles m with optional Direct Typed-IR inputs for eligible
// unmetered functions while preserving canonical slots bodies for interpreter,
// metered Tier 1, and tight-quota fallbacks.
func CompileWithIR(ctx context.Context, m *slots.Module, directIRs []DirectIRInput, limits codegen.Limits) (*Module, error) {
	if !native.Available {
		return nil, wasm.ErrUnsupported
	}
	hasSSAInline := false
	for _, inl := range m.InlineFunctions {
		if inl != nil && inl.Code != nil {
			hasSSAInline = true
			break
		}
	}
	hasDirectIR := false
	for i := range directIRs {
		if directIRs[i].IR != nil {
			hasDirectIR = true
			break
		}
	}
	compiled, err := compileModuleOptions(ctx, m, directIRs, limits, true, hasSSAInline, true)
	if errors.Is(err, wasm.ErrLimit) && (hasSSAInline || hasDirectIR) {
		// Direct-IR and SSA inlining are optimizations. Retry linked compilation
		// on canonical slots bodies before shedding leaf expansion or linking.
		compiled, err = compileModuleOptions(ctx, m, nil, limits, true, false, true)
	}
	if errors.Is(err, wasm.ErrLimit) {
		// Leaf/FastLeaf expansion is optional under tight code budgets.
		compiled, err = compileModuleOptions(ctx, m, nil, limits, true, false, false)
	}
	if errors.Is(err, wasm.ErrLimit) {
		// Linking is an optimization. A module that fits the complete ordinary
		// tier must still compile when its linked metadata exceeds the budget.
		return compileModuleOptions(ctx, m, nil, limits, false, false, false)
	}
	return compiled, err
}

func compileModule(ctx context.Context, m *slots.Module, limits codegen.Limits, allowLink, allowSSAInline bool) (*Module, error) {
	return compileModuleOptions(ctx, m, nil, limits, allowLink, allowSSAInline, true)
}

const (
	codeChunkShift = 19
	codeChunkSize  = 1 << codeChunkShift // 512 KiB fixed chunks; zero slice doubling
)

type chunkBuffer struct {
	chunks [][]byte
	total  uint64
}

func (b *chunkBuffer) appendBytes(src []byte) {
	for len(src) != 0 {
		if len(b.chunks) == 0 || len(b.chunks[len(b.chunks)-1]) == codeChunkSize {
			allocCap := codeChunkSize
			if len(b.chunks) == 0 && len(src) < 16384 {
				allocCap = 16384
			}
			b.chunks = append(b.chunks, make([]byte, 0, allocCap))
		}
		last := b.chunks[len(b.chunks)-1]
		// Grow the very first small chunk up to codeChunkSize if needed before
		// starting a second chunk so every non-final chunk has exact length codeChunkSize.
		if len(b.chunks) == 1 && cap(last) < codeChunkSize && len(last)+len(src) > cap(last) {
			grown := make([]byte, len(last), codeChunkSize)
			copy(grown, last)
			b.chunks[0] = grown
			last = grown
		}
		space := codeChunkSize - len(last)
		n := min(space, len(src))
		b.chunks[len(b.chunks)-1] = append(last, src[:n]...)
		src = src[n:]
		b.total += uint64(n)
	}
}

func (b *chunkBuffer) release() {
	b.chunks = nil
	b.total = 0
}

func compileModuleOptions(ctx context.Context, m *slots.Module, directIRs []DirectIRInput, limits codegen.Limits, allowLink, allowSSAInline, allowExpand bool) (*Module, error) {
	out := &Module{}
	var codeBuf chunkBuffer
	entries := make([]uint32, 0, len(m.Functions))
	definition := m.IR.Validated.Definition()
	var minimum uint32
	var hasMax bool
	var maximum uint32
	var memory0Index64 bool
	var importedFunctions uint32
	var tables, memories uint32
	var shared []bool
	var pageSizes []uint64
	var globals []module.GlobalType
	for _, im := range definition.Imports {
		if im.Kind == 0 {
			importedFunctions++
		}
		if im.Kind == 2 {
			shared = append(shared, im.Memory.Shared)
			pageSizes = append(pageSizes, im.Memory.PageBytes())
			memories++
			if memories == 1 {
				memory0Index64 = im.Memory.Index64
				if !im.Memory.Index64 {
					minimum = uint32(im.Memory.Min)
					if im.Memory.HasMax && im.Memory.PageBytes() == 65536 && im.Memory.Max <= 65536 {
						hasMax, maximum = true, uint32(im.Memory.Max)
					}
				}
			}
		}
		if im.Kind == 1 {
			tables++
		}
		if im.Kind == 3 {
			globals = append(globals, im.Global)
		}
	}
	for _, mem := range definition.Memories {
		shared = append(shared, mem.Shared)
		pageSizes = append(pageSizes, mem.PageBytes())
	}
	tables += uint32(len(definition.Tables))
	memories += uint32(len(definition.Memories))
	for _, g := range definition.Globals {
		globals = append(globals, g.Type)
	}
	if len(definition.Memories) != 0 && memories == uint32(len(definition.Memories)) {
		memory0Index64 = definition.Memories[0].Index64
		if !definition.Memories[0].Index64 {
			minimum = uint32(definition.Memories[0].Min)
			if definition.Memories[0].HasMax && definition.Memories[0].PageBytes() == 65536 && definition.Memories[0].Max <= 65536 {
				hasMax, maximum = true, uint32(definition.Memories[0].Max)
			}
		}
	}
	guardedMemory0 := native.GuardPagesSupported() && memories == 1 && !shared[0] && pageSizes[0] == 65536 && !memory0Index64
	out.first = importedFunctions
	out.entries = make([]functionEntries, len(m.Functions))
	ordinaryFuncs := make([]*slots.Function, len(m.Functions))
	var ssaInlineInfo []*slots.InlineFunction
	for i, f := range m.Functions {
		ordinaryFuncs[i] = f
		if i < len(m.OptFunctions) && m.OptFunctions[i] != nil {
			ordinaryFuncs[i] = m.OptFunctions[i]
		}
		if allowSSAInline && i < len(m.InlineFunctions) && m.InlineFunctions[i] != nil && m.InlineFunctions[i].Code != nil {
			if ssaInlineInfo == nil {
				ssaInlineInfo = make([]*slots.InlineFunction, len(m.Functions))
			}
			ssaInlineInfo[i] = m.InlineFunctions[i]
		}
	}
	tier0Funcs := make([]*slots.Function, len(m.Functions))
	for i := range m.Functions {
		if ssaInlineInfo != nil && ssaInlineInfo[i] != nil {
			tier0Funcs[i] = ssaInlineInfo[i].Code
		} else {
			tier0Funcs[i] = ordinaryFuncs[i]
		}
	}
	hasCalls := false
	for _, f := range m.Functions {
		for _, in := range f.Code {
			if in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x12 || in.Op == 0x14 {
				hasCalls = true
				break
			}
		}
		if hasCalls {
			break
		}
	}
	var callees map[uint32]*slots.Function
	var linkedCallees0, linkedCallees1 map[uint32]*slots.Function
	var linkedGlobals []uint32
	hasLinked := false
	if hasCalls {
		callees = make(map[uint32]*slots.Function, len(m.Functions))
		for i, f := range ordinaryFuncs {
			callees[importedFunctions+uint32(i)] = f
		}
		if allowLink {
			var seen map[uint32]bool
			for _, f := range m.Functions {
				for _, in := range f.Code {
					if in.Op == 0x11 || in.Op == 0x14 || (in.Op == 0x10 || in.Op == 0x12) && callees[f.SourceA(in.Source)] != nil {
						hasLinked = true
					}
					if in.Op == 0x23 || in.Op == 0x24 {
						if seen == nil {
							seen = map[uint32]bool{}
						}
						seen[f.SourceA(in.Source)] = true
					}
				}
			}
			if hasLinked {
				linkedCallees0 = make(map[uint32]*slots.Function, len(m.Functions))
				linkedCallees1 = make(map[uint32]*slots.Function, len(m.Functions))
				for i := range m.Functions {
					fnIdx := importedFunctions + uint32(i)
					linkedCallees0[fnIdx] = tier0Funcs[i]
					linkedCallees1[fnIdx] = m.Functions[i]
				}
			}
			for index := range seen {
				linkedGlobals = append(linkedGlobals, index)
			}
			slices.Sort(linkedGlobals)
		}
	}
	out.linked = linkedCallees0 != nil
	var relocations []codegen.CallRelocation
	var dispatchSites []uint32
	var fastLeafRelocations []codegen.CallRelocation
	var fastDispatchSites []uint32
	var fastLeafTargets map[uint32]uint32
	var fastLeafActual map[uint32]bool
	var fastLeafCallees map[uint32]*slots.Function
	var fastLeafIndirectSigs []bool
	var maxFastLeafSlots uint32
	var trapSites []native.TrapSite
	var dispatchBytes uint64
	var targets map[uint32]uint32
	if out.linked {
		targets = make(map[uint32]uint32, len(m.Functions))
		if runtime.GOARCH == "arm64" {
			fastLeafTargets = make(map[uint32]uint32)
		}
	}
	usesMemory := false
	var keys []uint32
	var indirect map[uint32][]uint32
	var linkedSignatures []uint32
	if hasCalls {
		keys = m.IR.Validated.TypeLabels()
		if allowExpand {
			referenced := map[uint32]bool{}
			for _, elem := range definition.Elements {
				for _, fnIdx := range elem.Functions {
					referenced[fnIdx] = true
				}
				for _, expr := range elem.Expressions {
					for _, ins := range expr {
						if ins.Op == 0xd2 {
							referenced[ins.A] = true
						}
					}
				}
			}
			for _, exp := range definition.Exports {
				if exp.Kind == 0 {
					referenced[exp.Index] = true
				}
			}
			for _, f := range m.Functions {
				for _, ins := range f.Code {
					if ins.Op == 0xd2 {
						referenced[f.SourceA(ins.Source)] = true
					}
				}
			}
			bySignature := map[uint32][]uint32{}
			refTotal := map[uint32]int{}
			var fallbackBySig map[uint32][]uint32
			for i, f := range ordinaryFuncs {
				fnIdx := importedFunctions + uint32(i)
				key := keys[definition.Functions[i].Type]
				if referenced[fnIdx] {
					refTotal[key]++
				}
				if codegen.CanExpandLeaf(f, callees) {
					if referenced[fnIdx] {
						if len(bySignature[key]) < 4 {
							bySignature[key] = append(bySignature[key], fnIdx)
						}
					} else if len(bySignature[key]) < 4 {
						if fallbackBySig == nil {
							fallbackBySig = map[uint32][]uint32{}
						}
						if len(fallbackBySig[key]) < 4 {
							fallbackBySig[key] = append(fallbackBySig[key], fnIdx)
						}
					}
				} else if guardedMemory0 && codegen.CanExpandGuardedLeaf(f, callees) {
					if referenced[fnIdx] && len(bySignature[key]) < 4 && codegen.CanExpandGuardedReadOnlyLeaf(f, callees) {
						bySignature[key] = append(bySignature[key], fnIdx)
					}
				}
			}
			for key, total := range refTotal {
				if total > 4 || len(bySignature[key]) != total {
					delete(bySignature, key)
				}
			}
			for key, list := range fallbackBySig {
				if refTotal[key] != 0 {
					continue
				}
				for _, fnIdx := range list {
					if len(bySignature[key]) >= 4 {
						break
					}
					bySignature[key] = append(bySignature[key], fnIdx)
				}
			}
			indirect = map[uint32][]uint32{}
			for i, key := range keys {
				indirect[uint32(i)] = bySignature[key]
			}
		}
		linkedSignatures = make([]uint32, len(m.Functions))
		for i, f := range definition.Functions {
			linkedSignatures[i] = keys[f.Type]
		}
	}
	features := codegen.X86Features(native.CPUFeatures())
	armFeatures := codegen.ARM64Features(native.ARM64CPUFeatures())
	baseConfig := codegen.Config{
		NativeThreads:      true,
		MemoryMinimumPages: minimum,
		MemoryHasMax:       hasMax,
		MemoryMaximumPages: maximum,
		X86Features:        features,
		ARM64Features:      armFeatures,
		MemoryPageSizes:    pageSizes,
		HeapTypes:          definition.TypeDefs,
		FunctionCount:      importedFunctions + uint32(len(m.Functions)),
		ScalarImports:      importedFunctions,
		TableCount:         tables,
		MemoryCount:        memories,
		SharedMemories:     shared,
		Globals:            globals,
		SharedDispatch:     true,
		OmitOffsets:        true,
	}
	config := baseConfig
	config.Unmetered = true
	config.NativeAllocations = true
	config.LinkedCallees = linkedCallees0
	config.LinkedGlobals = linkedGlobals
	config.NativeFrameRegisters = config.LinkedCallees != nil
	config.NativeCallLimits = config.NativeFrameRegisters
	config.GuardedMemory = guardedMemory0
	config.ResumablePCsOnly = true
	config.StickyCancel = true
	config.PinMemoryBase = runtime.GOARCH == "arm64" && config.LinkedCallees != nil && guardedMemory0 && memories == 1 && (len(shared) == 0 || !shared[0])
	config.EmitFastLeaf = out.linked && runtime.GOARCH == "arm64"
	config.CalleeSavedCalls = out.linked && runtime.GOARCH == "arm64"
	if config.LinkedCallees != nil {
		config.LinkedSignatures, config.LinkedTypeLabels = linkedSignatures, keys
	}
	// Compute closed Direct Typed-IR hot-path eligibility before Tier 0 so
	// eligible functions compile straight from *ir.Function -> native machine code.
	var directActive []*ir.Function
	var directIRCallees map[uint32]codegen.DirectIRCalleeInfo
	var directIRIndirectSigs []bool
	var directRelocations []codegen.CallRelocation
	var directDispatchSites []uint32
	var directTargets map[uint32]uint32
	if len(directIRs) == len(m.Functions) && !memory0Index64 {
		var directIRIndirectAllLeaf []bool
		var directIRNoTailCalls bool
		var directIRLeafPrecheck []bool
		directActive, directIRCallees, directIRIndirectSigs, directIRIndirectAllLeaf, directIRNoTailCalls, directIRLeafPrecheck = computeDirectIRClosure(
			runtime.GOARCH, m, definition, directIRs, config, importedFunctions, tables, linkedSignatures, keys, allowLink, allowExpand,
		)
		// Immediately release any IR graphs not selected by module closure so
		// parallel codegen never retains discarded IR in heap memory.
		for i := range directIRs {
			if directActive == nil || directActive[i] == nil {
				directIRs[i].IR = nil
			}
		}
		if len(directIRCallees) != 0 {
			config.DirectIRCallees = directIRCallees
			config.DirectIRIndirectSigs = directIRIndirectSigs
			config.DirectIRIndirectAllLeaf = directIRIndirectAllLeaf
			config.DirectIRNoTailCalls = directIRNoTailCalls
			config.DirectIRContiguousFuncIDs = true
			config.DirectIRLeafPrecheck = directIRLeafPrecheck
			config.SharedDirectDispatch = len(directIRIndirectSigs) != 0
			directTargets = make(map[uint32]uint32, len(directIRCallees))
		}
	}

	// Precompute FastLeaf targets before Tier 0 so callers emit direct and
	// indirect fast-leaf calls in the single Tier 0 compilation pass.
	if allowExpand && config.EmitFastLeaf {
		for i, f := range tier0Funcs {
			fnIdx := importedFunctions + uint32(i)
			isFast := false
			if directActive != nil && directActive[i] != nil {
				if info, ok := directIRCallees[fnIdx]; ok && info.IsLeaf && codegen.DirectIRFastLeafCompatible(runtime.GOARCH, info.Signature) {
					isFast = true
				}
			} else if codegen.CanFastLeaf(runtime.GOARCH, f, config) {
				isFast = true
			}
			if isFast {
				if fastLeafActual == nil {
					fastLeafActual = make(map[uint32]bool)
					fastLeafCallees = make(map[uint32]*slots.Function)
				}
				fastLeafActual[fnIdx] = true
				fastLeafCallees[fnIdx] = f
				maxFastLeafSlots = max(maxFastLeafSlots, uint32(len(f.Slots)))
			}
		}
		if len(fastLeafActual) != 0 {
			fastLeafIndirectSigs = buildFastLeafIndirectSigs(linkedSignatures, keys, importedFunctions, fastLeafActual, definition.Types)
		}
	}
	if allowExpand && hasCalls {
		config.DirectCallees = callees
		config.IndirectCallees = indirect
		if len(fastLeafCallees) != 0 {
			config.FastLeafCallees = fastLeafCallees
			config.FastLeafIndirectSigs = fastLeafIndirectSigs
			config.SharedFastDispatch = true
			config.MaxFastLeafSlots = maxFastLeafSlots
		}
	}

	// Precompute integer-only classification before per-function IR graphs are released.
	var integerOnly bool
	var perFunc []bool
	if len(m.Functions) != 0 {
		var err error
		integerOnly, perFunc, err = integerFunctionsWithIR(ctx, m, directIRs, importedFunctions, out.linked)
		if err != nil {
			return nil, err
		}
	}

	workerCount := min(4, runtime.GOMAXPROCS(0), len(m.Functions))
	compilers := make([]*codegen.Compiler, workerCount)
	for i := range compilers {
		compilers[i] = new(codegen.Compiler)
	}
	bounded := limits
	bounded.MaxCodeBytes = min(limits.MaxCodeBytes, uint64(math.MaxUint32))
	if err := func() error {
		compiler := newFunctionCompilerWithIR(ctx, tier0Funcs, m.Functions, directActive, bounded, config, false, nil, compilers...)
		defer compiler.close()
		for row, f := range tier0Funcs {
			if err := ctx.Err(); err != nil {
				return err
			}
			remaining := min(limits.MaxCodeBytes, uint64(math.MaxUint32)) - codeBuf.total - dispatchBytes
			result := compiler.next(remaining)
			if directActive != nil && directActive[row] != nil {
				directActive[row] = nil
				directIRs[row].IR = nil
			}
			if result.panicked {
				panic(result.panicValue)
			}
			body, err := result.body, result.err
			var newDispatchBytes uint64
			if err == nil {
				if len(body.DispatchRelocations) != 0 && len(dispatchSites) == 0 {
					newDispatchBytes += uint64(len(linkedSignatures)) * uint64(codegen.DispatchRowBytes(runtime.GOARCH))
				}
				if len(body.FastDispatchRelocations) != 0 && len(fastDispatchSites) == 0 {
					newDispatchBytes += uint64(len(linkedSignatures)) * codegen.FastDispatchRowBytes
				}
				if len(body.DirectDispatchRelocations) != 0 && len(directDispatchSites) == 0 {
					newDispatchBytes += uint64(len(linkedSignatures)) * codegen.DirectDispatchRowBytes(runtime.GOARCH)
				}
				if uint64(len(body.Entry.Code))+newDispatchBytes > remaining {
					err = wasm.ErrLimit
				}
			}
			if err != nil {
				return fmt.Errorf("native function %d tier 0 (%d instructions, %d slots, %d/%d code bytes): %w", importedFunctions+uint32(row), len(f.Code), len(f.Slots), codeBuf.total, limits.MaxCodeBytes, err)
			}
			index := uint32(len(entries))
			hasSSA := ssaInlineInfo != nil && ssaInlineInfo[row] != nil
			indexes := functionEntries{
				function:          m.Functions[row],
				ordinaryCode:      ordinaryFuncs[row],
				linkedCode:        f,
				ordinary:          index,
				directIR:          body.DirectIR,
				directIRHasCalls:  body.DirectIRHasCalls,
				globals:           body.GlobalIndices,
				directRuntimeData: body.UsesRuntimeData,
				allocationBatch:   body.NativeAllocationBatch,
				nativeMemory:      body.UsesMemory,
			}
			if body.DirectIR {
				if body.DirectIRHasCalls {
					out.maxDirectStackBytes = max(out.maxDirectStackBytes, body.DirectIRStackBytes)
				}
				var inlF, inlS uint32
				if row < len(directIRs) {
					inlF, inlS = directIRs[row].InlineFrames, directIRs[row].InlineSlots
				}
				if body.DirectIRHasLeafCalls {
					inlF = max(inlF, 1)
					inlS = max(inlS, body.DirectIRLeafInlineSlots)
				}
				if inlF != 0 || inlS != 0 {
					indexes.expanded, indexes.hasExpansion = index, true
					indexes.usesRuntimeData = body.UsesRuntimeData
					indexes.inlineFrames = inlF
					indexes.inlineSlots = inlS
					indexes.requiredSlots = uint32(len(m.Functions[row].Slots)) + inlS
					out.maxInlineFrames = max(out.maxInlineFrames, inlF)
					out.maxInlineSlots = max(out.maxInlineSlots, inlS)
				}
			} else if hasSSA {
				inl := ssaInlineInfo[row]
				indexes.expanded, indexes.hasExpansion = index, true
				indexes.inlineCode = f
				indexes.inlineGlobals = body.GlobalIndices
				indexes.usesRuntimeData = body.UsesRuntimeData
				totalFrames := inl.InlineFrames + body.InlineFrames
				canonNeed := uint32(len(m.Functions[row].Slots)) + inl.InlineSlots + body.InlineSlots
				actualNeed := uint32(len(f.Slots)) + body.InlineSlots
				reqSlots := max(canonNeed, actualNeed)
				extraSlots := body.InlineSlots
				if reqSlots > uint32(len(f.Slots)) {
					extraSlots = max(extraSlots, reqSlots-uint32(len(f.Slots)))
				}
				indexes.inlineFrames = totalFrames
				indexes.inlineSlots = extraSlots
				indexes.requiredSlots = reqSlots
				out.maxInlineSlots = max(out.maxInlineSlots, extraSlots)
				out.maxInlineFrames = max(out.maxInlineFrames, totalFrames)
			} else if body.InlinedCalls > 0 {
				indexes.expanded, indexes.hasExpansion = index, true
				indexes.usesRuntimeData = body.UsesRuntimeData
				indexes.inlineSlots = body.InlineSlots
				indexes.inlineFrames = body.InlineFrames
				out.maxInlineSlots = max(out.maxInlineSlots, body.InlineSlots)
				out.maxInlineFrames = max(out.maxInlineFrames, body.InlineFrames)
			}
			usesMemory = usesMemory || body.UsesMemory
			dispatchBytes += newDispatchBytes
			baseOffset := uint32(codeBuf.total)
			for _, site := range body.DispatchRelocations {
				dispatchSites = append(dispatchSites, baseOffset+site)
			}
			for _, site := range body.FastDispatchRelocations {
				fastDispatchSites = append(fastDispatchSites, baseOffset+site)
			}
			for _, site := range body.DirectDispatchRelocations {
				directDispatchSites = append(directDispatchSites, baseOffset+site)
			}
			if out.linked {
				targets[importedFunctions+uint32(row)] = baseOffset + body.LinkedEntry
			}
			if body.HasDirectCall && directTargets != nil {
				directTargets[importedFunctions+uint32(row)] = baseOffset + body.DirectCallEntry
			}
			if body.HasFastLeaf && fastLeafTargets != nil {
				fastLeafTargets[importedFunctions+uint32(row)] = baseOffset + body.FastLeafEntry
			}
			for _, relocation := range body.CallRelocations {
				relocation.Offset += baseOffset
				relocations = append(relocations, relocation)
			}
			for _, relocation := range body.FastLeafRelocations {
				relocation.Offset += baseOffset
				fastLeafRelocations = append(fastLeafRelocations, relocation)
			}
			for _, relocation := range body.DirectCallRelocations {
				relocation.Offset += baseOffset
				directRelocations = append(directRelocations, relocation)
			}
			for _, site := range body.TrapSites {
				trapSites = append(trapSites, native.TrapSite{
					PCOffset:      baseOffset + site.PCOffset,
					HandlerOffset: baseOffset + site.HandlerOffset,
					Source:        site.Source,
				})
			}
			entries = append(entries, baseOffset)
			codeBuf.appendBytes(body.Entry.Code)
			out.entries[row] = indexes
		}
		return nil
	}(); err != nil {
		return nil, err
	}
	compilers = nil
	if len(dispatchSites) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, calls, err := codegen.LinkedDispatchTable(runtime.GOARCH, codegen.Config{
			FunctionCount: importedFunctions + uint32(len(m.Functions)), LinkedCallees: linkedCallees0, LinkedSignatures: linkedSignatures,
		})
		if err != nil {
			return nil, err
		}
		offset := uint32(codeBuf.total)
		codeBuf.appendBytes(table)
		if err := codegen.LinkDispatchChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, dispatchSites, offset); err != nil {
			return nil, err
		}
		for _, call := range calls {
			call.Offset += offset
			relocations = append(relocations, call)
		}
	}
	if len(fastDispatchSites) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, calls, err := codegen.FastLeafDispatchTable(runtime.GOARCH, codegen.Config{
			FunctionCount: importedFunctions + uint32(len(m.Functions)), LinkedSignatures: linkedSignatures,
		}, fastLeafActual)
		if err != nil {
			return nil, err
		}
		offset := uint32(codeBuf.total)
		codeBuf.appendBytes(table)
		if err := codegen.LinkDispatchChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, fastDispatchSites, offset); err != nil {
			return nil, err
		}
		for _, call := range calls {
			call.Offset += offset
			fastLeafRelocations = append(fastLeafRelocations, call)
		}
	}
	if len(directDispatchSites) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, calls, err := codegen.DirectDispatchTable(runtime.GOARCH, codegen.Config{
			FunctionCount: importedFunctions + uint32(len(m.Functions)), LinkedSignatures: linkedSignatures,
		}, directIRCallees)
		if err != nil {
			return nil, err
		}
		offset := uint32(codeBuf.total)
		codeBuf.appendBytes(table)
		if err := codegen.LinkDispatchChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, directDispatchSites, offset); err != nil {
			return nil, err
		}
		for _, call := range calls {
			call.Offset += offset
			directRelocations = append(directRelocations, call)
		}
	}
	if len(relocations) != 0 {
		if err := codegen.LinkCallsChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, relocations, targets); err != nil {
			return nil, err
		}
	}
	if len(fastLeafRelocations) != 0 {
		if err := codegen.LinkCallsChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, fastLeafRelocations, fastLeafTargets); err != nil {
			return nil, err
		}
	}
	if len(directRelocations) != 0 {
		if err := codegen.LinkCallsChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, directRelocations, directTargets); err != nil {
			return nil, err
		}
	}
	if out.linked && (usesMemory || runtime.GOARCH == "arm64" && guardedMemory0 && memories == 1 && (len(shared) == 0 || !shared[0])) {
		for f, entry := range out.entries {
			entry.nativeMemory = true
			out.entries[f] = entry
		}
	}
	if out.linked {
		anyRuntimeData := false
		for _, entry := range out.entries {
			if entry.directRuntimeData || (entry.hasExpansion && entry.usesRuntimeData) {
				anyRuntimeData = true
				break
			}
		}
		if anyRuntimeData {
			for f, entry := range out.entries {
				entry.directRuntimeData = true
				if len(entry.globals) == 0 && len(linkedGlobals) != 0 {
					entry.globals = linkedGlobals
				}
				out.entries[f] = entry
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	usedBytes := codeBuf.total
	if len(entries) != 0 {
		var err error
		for i := range out.entries {
			if i < len(perFunc) {
				out.entries[i].integerOnly = perFunc[i]
			}
		}
		if len(trapSites) != 0 {
			if integerOnly {
				out.code, err = native.PublishChunksIntegerCodeTrapped(codeBuf.chunks, entries, trapSites, limits.MaxCodeBytes)
			} else {
				out.code, err = native.PublishChunksTrapped(codeBuf.chunks, entries, trapSites, limits.MaxCodeBytes)
			}
		} else if integerOnly {
			out.code, err = native.PublishChunksIntegerCode(codeBuf.chunks, entries, limits.MaxCodeBytes)
		} else {
			out.code, err = native.PublishChunks(codeBuf.chunks, entries, limits.MaxCodeBytes)
		}
		codeBuf.release()
		if err != nil {
			return nil, err
		}
	}
	remainingBytes := uint64(0)
	if capLimit := min(limits.MaxCodeBytes, uint64(math.MaxUint32)); capLimit > usedBytes {
		remainingBytes = capLimit - usedBytes
	}
	out.shared = &sharedState{
		code:           out.code,
		refs:           1,
		remainingBytes: remainingBytes,
		plan: &lazyPlan{
			m:                 m,
			limits:            limits,
			baseConfig:        baseConfig,
			linkedCallees1:    linkedCallees1,
			linkedGlobals:     linkedGlobals,
			linkedSignatures:  linkedSignatures,
			keys:              keys,
			importedFunctions: importedFunctions,
			hasLinked:         hasLinked,
			allowLink:         allowLink,
			guardedMemory0:    guardedMemory0,
			integerOnly:       integerOnly,
			perFuncInteger:    perFunc,
			entries:           out.entries,
		},
	}
	return out, nil
}

func (s *sharedState) ensureMetered(ctx context.Context) error {
	if s.meteredReady.Load() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meteredReady.Load() {
		return nil
	}
	if s.plan == nil || len(s.plan.m.Functions) == 0 {
		s.meteredReady.Store(true)
		return nil
	}
	compileCtx := ctx
	if compileCtx == nil || compileCtx.Done() == nil {
		compileCtx = context.Background()
	}
	allowLink := s.plan.allowLink && s.plan.hasLinked
	compiled, lease, entries, used, linked, err := compileMeteredLocked(compileCtx, s.plan, s.remainingBytes, allowLink)
	if errors.Is(err, wasm.ErrLimit) && allowLink {
		compiled, lease, entries, used, linked, err = compileMeteredLocked(compileCtx, s.plan, s.remainingBytes, false)
	}
	if err != nil {
		return err
	}
	if used <= s.remainingBytes {
		s.remainingBytes -= used
	} else {
		s.remainingBytes = 0
	}
	s.meteredCode = compiled
	s.meteredLease = lease
	s.meteredEntries = entries
	s.meteredLinked = linked
	s.meteredReady.Store(true)
	return nil
}

func compileMeteredLocked(ctx context.Context, p *lazyPlan, maxBytes uint64, allowLink bool) (*native.Code, *native.Lease, []meteredFunctionEntry, uint64, bool, error) {
	m := p.m
	var codeBuf chunkBuffer
	entries := make([]uint32, 0, len(m.Functions))
	outEntries := make([]meteredFunctionEntry, len(m.Functions))
	linked := allowLink && p.linkedCallees1 != nil
	config := p.baseConfig
	config.Unmetered = false
	config.NativeAllocations = false
	config.LinkedGlobals = p.linkedGlobals
	if linked {
		config.LinkedCallees = p.linkedCallees1
		config.LinkedSignatures, config.LinkedTypeLabels = p.linkedSignatures, p.keys
	}
	var relocations []codegen.CallRelocation
	var dispatchSites []uint32
	var targets map[uint32]uint32
	if linked {
		targets = make(map[uint32]uint32, len(m.Functions))
	}
	var dispatchBytes uint64
	usesMemory := false
	workerCount := min(4, runtime.GOMAXPROCS(0), len(m.Functions))
	compilers := make([]*codegen.Compiler, workerCount)
	for i := range compilers {
		compilers[i] = new(codegen.Compiler)
	}
	bounded := p.limits
	bounded.MaxCodeBytes = maxBytes
	if err := func() error {
		compiler := newFunctionCompiler(ctx, m.Functions, bounded, config, false, nil, compilers...)
		defer compiler.close()
		for row, f := range m.Functions {
			if err := ctx.Err(); err != nil {
				return err
			}
			remaining := maxBytes - codeBuf.total - dispatchBytes
			result := compiler.next(remaining)
			if result.panicked {
				panic(result.panicValue)
			}
			body, err := result.body, result.err
			var newDispatchBytes uint64
			if err == nil {
				if len(body.DispatchRelocations) != 0 && len(dispatchSites) == 0 {
					newDispatchBytes += uint64(len(p.linkedSignatures)) * uint64(codegen.DispatchRowBytes(runtime.GOARCH))
				}
				if uint64(len(body.Entry.Code))+newDispatchBytes > remaining {
					err = wasm.ErrLimit
				}
			}
			if err != nil {
				return fmt.Errorf("native function %d tier 1 (%d instructions, %d slots, %d/%d code bytes): %w", p.importedFunctions+uint32(row), len(f.Code), len(f.Slots), codeBuf.total, maxBytes, err)
			}
			baseOffset := uint32(codeBuf.total)
			index := uint32(len(entries))
			outEntries[row] = meteredFunctionEntry{
				entry:        index,
				runtimeData:  body.UsesRuntimeData,
				globals:      body.GlobalIndices,
				nativeMemory: body.UsesMemory,
			}
			usesMemory = usesMemory || body.UsesMemory
			dispatchBytes += newDispatchBytes
			for _, site := range body.DispatchRelocations {
				dispatchSites = append(dispatchSites, baseOffset+site)
			}
			if linked {
				targets[p.importedFunctions+uint32(row)] = baseOffset + body.LinkedEntry
			}
			for _, relocation := range body.CallRelocations {
				relocation.Offset += baseOffset
				relocations = append(relocations, relocation)
			}
			entries = append(entries, baseOffset)
			codeBuf.appendBytes(body.Entry.Code)
		}
		return nil
	}(); err != nil {
		return nil, nil, nil, 0, false, err
	}
	if len(dispatchSites) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, 0, false, err
		}
		table, calls, err := codegen.LinkedDispatchTable(runtime.GOARCH, codegen.Config{
			FunctionCount: p.importedFunctions + uint32(len(m.Functions)), LinkedCallees: p.linkedCallees1, LinkedSignatures: p.linkedSignatures,
		})
		if err != nil {
			return nil, nil, nil, 0, false, err
		}
		offset := uint32(codeBuf.total)
		codeBuf.appendBytes(table)
		if err := codegen.LinkDispatchChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, dispatchSites, offset); err != nil {
			return nil, nil, nil, 0, false, err
		}
		for _, call := range calls {
			call.Offset += offset
			relocations = append(relocations, call)
		}
	}
	if len(relocations) != 0 {
		if err := codegen.LinkCallsChunks(runtime.GOARCH, codeBuf.chunks, codeChunkShift, codeBuf.total, relocations, targets); err != nil {
			return nil, nil, nil, 0, false, err
		}
	}
	if linked && usesMemory {
		for i := range outEntries {
			outEntries[i].nativeMemory = true
		}
	}
	if linked {
		anyRuntimeData := false
		for _, e := range outEntries {
			if e.runtimeData {
				anyRuntimeData = true
				break
			}
		}
		if anyRuntimeData {
			for i := range outEntries {
				outEntries[i].runtimeData = true
				if len(outEntries[i].globals) == 0 && len(p.linkedGlobals) != 0 {
					outEntries[i].globals = p.linkedGlobals
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, 0, false, err
	}
	for i := range outEntries {
		if i < len(p.perFuncInteger) {
			outEntries[i].integerOnly = p.perFuncInteger[i]
		}
	}
	used := codeBuf.total
	var published *native.Code
	var err error
	if p.integerOnly {
		published, err = native.PublishChunksIntegerCode(codeBuf.chunks, entries, maxBytes)
	} else {
		published, err = native.PublishChunks(codeBuf.chunks, entries, maxBytes)
	}
	codeBuf.release()
	if err != nil {
		return nil, nil, nil, 0, false, err
	}
	lease, err := published.Acquire()
	if err != nil {
		published.Close()
		return nil, nil, nil, 0, false, err
	}
	return published, lease, outEntries, used, linked, nil
}

func (s *sharedState) ensureUnexpanded(ctx context.Context, row int) (*unexpandedEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.unexpanded[row]; u != nil {
		return u, nil
	}
	if s.plan == nil || row < 0 || row >= len(s.plan.entries) {
		return nil, wasm.ErrInvalid
	}
	if ctx != nil && ctx.Done() != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	p := s.plan
	f := p.entries[row].ordinaryCode
	config := p.baseConfig
	config.Unmetered = true
	config.NativeAllocations = true
	config.GuardedMemory = p.guardedMemory0
	config.ResumablePCsOnly = true
	config.StickyCancel = true
	bounded := p.limits
	bounded.MaxCodeBytes = s.remainingBytes
	body, err := codegen.CompileFunctionWithConfig(runtime.GOARCH, f, bounded, config)
	if err != nil {
		return nil, err
	}
	if uint64(len(body.Entry.Code)) > s.remainingBytes {
		return nil, wasm.ErrLimit
	}
	var trapSites []native.TrapSite
	for _, site := range body.TrapSites {
		trapSites = append(trapSites, native.TrapSite{
			PCOffset:      site.PCOffset,
			HandlerOffset: site.HandlerOffset,
			Source:        site.Source,
		})
	}
	integerFunc := row < len(p.perFuncInteger) && p.perFuncInteger[row]
	var published *native.Code
	if len(trapSites) != 0 {
		if integerFunc {
			published, err = native.PublishIntegerCodeTrapped(body.Entry.Code, []uint32{0}, trapSites, s.remainingBytes)
		} else {
			published, err = native.PublishTrapped(body.Entry.Code, []uint32{0}, trapSites, s.remainingBytes)
		}
	} else if integerFunc {
		published, err = native.PublishIntegerCode(body.Entry.Code, []uint32{0}, s.remainingBytes)
	} else {
		published, err = native.Publish(body.Entry.Code, []uint32{0}, s.remainingBytes)
	}
	if err != nil {
		return nil, err
	}
	lease, err := published.Acquire()
	if err != nil {
		published.Close()
		return nil, err
	}
	s.remainingBytes -= uint64(len(body.Entry.Code))
	u := &unexpandedEntry{
		code:            published,
		lease:           lease,
		globals:         body.GlobalIndices,
		runtimeData:     body.UsesRuntimeData,
		nativeMemory:    body.UsesMemory,
		integerOnly:     integerFunc,
		allocationBatch: body.NativeAllocationBatch,
	}
	if s.unexpanded == nil {
		s.unexpanded = make(map[int]*unexpandedEntry)
	}
	s.unexpanded[row] = u
	return u, nil
}

func (m *Module) Acquire() (*Lease, error) {
	if m.shared == nil {
		return nil, native.ErrClosed
	}
	m.shared.mu.Lock()
	if m.shared.retired {
		m.shared.mu.Unlock()
		return nil, native.ErrClosed
	}
	var codeLease *native.Lease
	if m.shared.code != nil {
		var err error
		codeLease, err = m.shared.code.Acquire()
		if err != nil {
			m.shared.mu.Unlock()
			return nil, err
		}
	}
	m.shared.refs++
	m.shared.mu.Unlock()
	return &Lease{
		code:                codeLease,
		shared:              m.shared,
		entries:             m.entries,
		linked:              m.linked,
		first:               m.first,
		maxInlineSlots:      m.maxInlineSlots,
		maxInlineFrames:     m.maxInlineFrames,
		maxDirectStackBytes: m.maxDirectStackBytes,
	}, nil
}

func (m *Module) Close() {
	if m.shared != nil {
		m.shared.retireModule()
	}
}

func (l *Lease) Close() {
	if !l.closed.CompareAndSwap(false, true) {
		return
	}
	if l.code != nil {
		l.code.Close()
	}
	if l.shared != nil {
		l.shared.releaseLease()
	}
}

func (l *Lease) ensureMetered(ctx context.Context) error {
	if l.closed.Load() || l.shared == nil {
		return native.ErrClosed
	}
	return l.shared.ensureMetered(ctx)
}

func (l *Lease) ensureUnexpanded(ctx context.Context, row int) (*unexpandedEntry, error) {
	if l.closed.Load() || l.shared == nil {
		return nil, native.ErrClosed
	}
	return l.shared.ensureUnexpanded(ctx, row)
}

func (l *Lease) function(fn *state.Function) (*functionEntries, int, bool) {
	index := uint64(fn.Index) - uint64(l.first)
	if index >= uint64(len(l.entries)) {
		return nil, 0, false
	}
	entry := &l.entries[index]
	return entry, int(index), fn.Code != nil && entry.function == fn.Code
}

func buildFastLeafIndirectSigs(linkedSignatures, keys []uint32, importedFunctions uint32, fastLeafActual map[uint32]bool, types []module.FuncType) []bool {
	if len(linkedSignatures) == 0 || len(keys) == 0 {
		return nil
	}
	sigTotal := map[uint32]int{}
	sigFast := map[uint32]int{}
	for i, sig := range linkedSignatures {
		sigTotal[sig]++
		if fastLeafActual[importedFunctions+uint32(i)] {
			sigFast[sig]++
		}
	}
	sigs := make([]bool, len(keys))
	for typeIdx, key := range keys {
		if sigTotal[key] == 0 || sigFast[key] != sigTotal[key] {
			continue
		}
		ft := types[typeIdx]
		if len(ft.Params) > 8 || len(ft.Results) > 1 {
			continue
		}
		allInt := true
		for _, p := range ft.Params {
			if p != wasm.I32 && p != wasm.I64 {
				allInt = false
				break
			}
		}
		for _, r := range ft.Results {
			if r != wasm.I32 && r != wasm.I64 {
				allInt = false
				break
			}
		}
		sigs[typeIdx] = allInt
	}
	return sigs
}

func computeDirectIRClosure(
	arch string,
	m *slots.Module,
	def *module.Module,
	directIRs []DirectIRInput,
	config codegen.Config,
	importedFunctions uint32,
	tables uint32,
	linkedSignatures []uint32,
	keys []uint32,
	allowLink bool,
	allowExpand bool,
) ([]*ir.Function, map[uint32]codegen.DirectIRCalleeInfo, []bool, []bool, bool, []bool) {
	n := len(m.Functions)
	if n == 0 {
		return nil, nil, nil, nil, false, nil
	}
	closed := make([]bool, n)
	directCallees := make([][]uint32, n)
	indirectTypes := make([][]uint32, n)
	anyEligible := false
	for i := 0; i < n; i++ {
		fn := directIRs[i].IR
		if fn == nil {
			continue
		}
		ok, dc, ic := codegen.CanCompileDirectIRLocal(arch, fn, config)
		if !ok {
			continue
		}
		if _, _, _, hasRet := codegen.ExtractCanonicalReturn(m.Functions[i]); !hasRet {
			canReturn := false
			for bi := range fn.Blocks {
				k := fn.Blocks[bi].Term.Kind
				if k == ir.Return || k == ir.TailCall {
					canReturn = true
					break
				}
			}
			if canReturn {
				// Functions that can return (via tail call or inlined tail call)
				// without a canonical Return PC in m.Functions[i] stay on slots.
				continue
			}
		}
		if !allowLink && (len(dc) != 0 || len(ic) != 0) {
			continue
		}
		closed[i] = true
		directCallees[i] = dc
		indirectTypes[i] = ic
		anyEligible = true
	}
	if !anyEligible {
		return nil, nil, nil, nil, false, nil
	}

	// Prove table 0 is private, immutable after active elem init, and populated
	// strictly by module-defined functions (no imported/foreign funcrefs).
	table0Pure := allowLink && tables > 0 && len(linkedSignatures) != 0 && len(keys) != 0
	if table0Pure {
		for _, im := range def.Imports {
			if im.Kind == 1 { // imported table (table 0 is imported)
				table0Pure = false
				break
			}
		}
	}
	if table0Pure {
		for _, exp := range def.Exports {
			if exp.Kind == 1 && exp.Index == 0 {
				table0Pure = false
				break
			}
		}
	}
	if table0Pure {
		for _, elem := range def.Elements {
			if elem.Mode != module.Active || elem.Table != 0 {
				continue
			}
			for _, fnIdx := range elem.Functions {
				if fnIdx < importedFunctions {
					table0Pure = false
					break
				}
			}
			for _, expr := range elem.Expressions {
				if !table0Pure {
					break
				}
				for _, ins := range expr {
					if ins.Op == 0x0b || ins.Op == 0xd0 {
						continue
					}
					if ins.Op == 0xd2 && ins.A >= importedFunctions {
						continue
					}
					table0Pure = false
					break
				}
			}
			if !table0Pure {
				break
			}
		}
	}
	if table0Pure {
		for _, f := range m.Functions {
			for _, in := range f.Code {
				if in.Op == 0x26 || in.Op == 0xfc000c || in.Op == 0xfc000e || in.Op == 0xfc000f || in.Op == 0xfc0011 {
					table0Pure = false
					break
				}
			}
			if !table0Pure {
				break
			}
		}
	}
	importedSigKeys := map[uint32]bool{}
	if table0Pure {
		for _, im := range def.Imports {
			if im.Kind == 0 && int(im.Type) < len(keys) {
				importedSigKeys[keys[im.Type]] = true
			}
		}
	}

	// Greatest fixed point: a function stays Direct-IR-closed iff every direct
	// callee is closed and every indirect call signature on table 0 is closed.
	var indirectSigs []bool
	for changed := true; changed; {
		changed = false
		if table0Pure {
			if indirectSigs == nil {
				indirectSigs = make([]bool, len(keys))
			}
			for typeIdx, key := range keys {
				ok := !importedSigKeys[key] && codegen.DirectIRSignatureFitsCallABI(arch, def.Types[typeIdx])
				if ok {
					for i, sig := range linkedSignatures {
						if sig == key && !closed[i] {
							ok = false
							break
						}
					}
				}
				indirectSigs[typeIdx] = ok
			}
		}
		for i := 0; i < n; i++ {
			if !closed[i] {
				continue
			}
			for _, target := range directCallees[i] {
				if target < importedFunctions || int(target-importedFunctions) >= n || !closed[target-importedFunctions] {
					closed[i] = false
					changed = true
					break
				}
			}
			if !closed[i] {
				continue
			}
			for _, typeIdx := range indirectTypes[i] {
				if !table0Pure || int(typeIdx) >= len(indirectSigs) || !indirectSigs[typeIdx] {
					closed[i] = false
					changed = true
					break
				}
			}
		}
	}

	active := make([]*ir.Function, n)
	callees := make(map[uint32]codegen.DirectIRCalleeInfo)
	anyClosed := false
	noTailCalls := true
	for i := 0; i < n; i++ {
		if !closed[i] {
			continue
		}
		anyClosed = true
		active[i] = directIRs[i].IR
		if noTailCalls {
			for bi := range directIRs[i].IR.Blocks {
				if directIRs[i].IR.Blocks[bi].Term.Kind == ir.TailCall {
					noTailCalls = false
					break
				}
			}
		}
		fnIdx := importedFunctions + uint32(i)
		_, _, canonSlots, _ := codegen.ExtractCanonicalReturn(m.Functions[i])
		callees[fnIdx] = codegen.DirectIRCalleeInfo{
			Signature:      directIRs[i].IR.Signature,
			CanonicalSlots: canonSlots,
			IsLeaf:         len(directCallees[i]) == 0 && len(indirectTypes[i]) == 0,
		}
	}
	if !anyClosed {
		return nil, nil, nil, nil, false, nil
	}
	var indirectAllLeaf []bool
	if len(indirectSigs) != 0 {
		indirectAllLeaf = make([]bool, len(indirectSigs))
		for typeIdx, ok := range indirectSigs {
			if !ok {
				continue
			}
			key := keys[typeIdx]
			allLeaf := true
			for i, sig := range linkedSignatures {
				if sig == key {
					fnIdx := importedFunctions + uint32(i)
					if !callees[fnIdx].IsLeaf {
						allLeaf = false
						break
					}
				}
			}
			indirectAllLeaf[typeIdx] = allLeaf
		}
	}
	// Functions never called internally (neither by direct call/tail-call nor
	// referenced in any table/elem/ref.func) can only be entered through
	// selectUnmeteredEntry, which enforces inlineFrames & inlineSlots before entry.
	var leafPrecheck []bool
	if allowExpand {
		internallyCalled := make([]bool, n)
		markCalled := func(fnIdx uint32) {
			if fnIdx >= importedFunctions && int(fnIdx-importedFunctions) < n {
				internallyCalled[fnIdx-importedFunctions] = true
			}
		}
		for _, f := range m.Functions {
			for _, in := range f.Code {
				if in.Op == 0x10 || in.Op == 0x12 || in.Op == 0xd2 {
					markCalled(f.SourceA(in.Source))
				}
			}
		}
		for _, el := range def.Elements {
			for _, idx := range el.Functions {
				markCalled(idx)
			}
			for _, expr := range el.Expressions {
				for _, ins := range expr {
					if ins.Op == 0xd2 {
						markCalled(ins.A)
					}
				}
			}
		}
		for _, g := range def.Globals {
			for _, ins := range g.Init {
				if ins.Op == 0xd2 {
					markCalled(ins.A)
				}
			}
		}
		for i := 0; i < n; i++ {
			if closed[i] && !internallyCalled[i] && (len(directCallees[i]) != 0 || len(indirectTypes[i]) != 0) {
				if leafPrecheck == nil {
					leafPrecheck = make([]bool, n)
				}
				leafPrecheck[i] = true
			}
		}
	}
	return active, callees, indirectSigs, indirectAllLeaf, noTailCalls, leafPrecheck
}
