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

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type Module struct {
	code            *native.Code
	entries         []functionEntries
	first           uint32
	linked          bool
	maxInlineSlots  uint32
	maxInlineFrames uint32
}
type Lease struct {
	code            *native.Lease
	entries         []functionEntries
	first           uint32
	linked          bool
	maxInlineSlots  uint32
	maxInlineFrames uint32
}

type functionEntries struct {
	function                    *slots.Function
	ordinary, metered, expanded uint32
	inlineSlots, inlineFrames   uint32
	hasExpansion                bool
	directRuntimeData           bool
	usesRuntimeData             bool
	globals                     []uint32
	allocationBatch             uint32
	nativeMemory                bool
	integerOnly                 bool
}

// Compile prepares both policy tiers within one aggregate code-byte budget.
// Publication is atomic: no executable allocation survives a failed compile.
func Compile(ctx context.Context, m *slots.Module, limits codegen.Limits) (*Module, error) {
	if !native.Available {
		return nil, wasm.ErrUnsupported
	}
	compiled, err := compileModule(ctx, m, limits, true)
	if errors.Is(err, wasm.ErrLimit) {
		// Linking is an optimization. A module that fits the complete ordinary
		// tiers must still compile when its linked metadata exceeds the budget.
		return compileModule(ctx, m, limits, false)
	}
	return compiled, err
}

func compileModule(ctx context.Context, m *slots.Module, limits codegen.Limits, allowLink bool) (*Module, error) {
	out := &Module{}
	var totalInstrs uint64
	for _, f := range m.Functions {
		totalInstrs += uint64(len(f.Code))
	}
	codeCap := min(limits.MaxCodeBytes, uint64(math.MaxUint32), uint64(2<<20))
	if est := totalInstrs * 160; est < codeCap {
		codeCap = est
	}
	var code []byte
	if codeCap > 0 {
		code = make([]byte, 0, int(codeCap))
	}
	entries := make([]uint32, 0, len(m.Functions)*2)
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
	for _, m := range definition.Memories {
		shared = append(shared, m.Shared)
		pageSizes = append(pageSizes, m.PageBytes())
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
	var linkedCallees map[uint32]*slots.Function
	var linkedGlobals []uint32
	if hasCalls {
		callees = make(map[uint32]*slots.Function, len(m.Functions))
		for i, f := range m.Functions {
			callees[importedFunctions+uint32(i)] = f
		}
		if allowLink {
			var seen map[uint32]bool
			for _, f := range m.Functions {
				for _, in := range f.Code {
					if in.Op == 0x11 || in.Op == 0x14 || (in.Op == 0x10 || in.Op == 0x12) && callees[f.Sources[in.Source].Wasm.A] != nil {
						linkedCallees = callees
					}
					if in.Op == 0x23 || in.Op == 0x24 {
						if seen == nil {
							seen = map[uint32]bool{}
						}
						seen[f.Sources[in.Source].Wasm.A] = true
					}
				}
			}
			for index := range seen {
				linkedGlobals = append(linkedGlobals, index)
			}
			slices.Sort(linkedGlobals)
		}
	}
	out.linked = linkedCallees != nil
	relocations := [2][]codegen.CallRelocation{}
	dispatchSites := [2][]uint32{}
	var trapSites []native.TrapSite
	var dispatchBytes uint64
	var targets [2]map[uint32]uint32
	if out.linked {
		targets = [2]map[uint32]uint32{make(map[uint32]uint32, len(m.Functions)), make(map[uint32]uint32, len(m.Functions))}
	}
	usesMemory := false
	var keys []uint32
	var leafCandidates map[uint32]bool
	var indirect map[uint32][]uint32
	var linkedSignatures []uint32
	var wantExpansion map[*slots.Function]bool
	if hasCalls {
		// Index structurally identical types once. Prefer functions referenced
		// by tables, ref.func, or exports so indirect devirtualization targets
		// real table entries without depending on map iteration order.
		keys = m.IR.Validated.TypeLabels()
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
					referenced[f.Sources[ins.Source].Wasm.A] = true
				}
			}
		}
		bySignature := map[uint32][]uint32{}
		leafCandidates = map[uint32]bool{}
		refTotal := map[uint32]int{}
		var fallbackBySig map[uint32][]uint32
		for i, f := range m.Functions {
			fnIdx := importedFunctions + uint32(i)
			key := keys[definition.Functions[i].Type]
			if referenced[fnIdx] {
				refTotal[key]++
			}
			if codegen.CanExpandLeaf(f, callees) {
				leafCandidates[fnIdx] = true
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
				leafCandidates[fnIdx] = true
				if referenced[fnIdx] && len(bySignature[key]) < 4 && codegen.CanExpandGuardedReadOnlyLeaf(f, callees) {
					bySignature[key] = append(bySignature[key], fnIdx)
				}
			}
		}
		// Only emit inline indirect dispatch for signatures whose table-referenced
		// targets are all covered by the <=4 inline leaf candidates; otherwise go
		// straight to the linked indirect dispatch table without stub checks.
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
		linkedSignatures = make([]uint32, len(m.Functions))
		for i, f := range definition.Functions {
			linkedSignatures[i] = keys[f.Type]
		}
		wantExpansion = map[*slots.Function]bool{}
	}
	features := codegen.X86Features(native.CPUFeatures())
	armFeatures := codegen.ARM64Features(native.ARM64CPUFeatures())
	// Publish all required ordinary tiers before spending spare code budget
	// on optional expansion, including when later functions are large.
	tiers := 2
	if hasCalls {
		tiers = 3
	}
	workerCount := min(4, runtime.GOMAXPROCS(0), len(m.Functions))
	compilers := make([]*codegen.Compiler, workerCount)
	for i := range compilers {
		compilers[i] = new(codegen.Compiler)
	}
	for tier := 0; tier < tiers; tier++ {
		if tier == 1 {
			for _, c := range compilers {
				c.ResetValueFlow()
			}
		}
		if tier == 2 && len(wantExpansion) == 0 {
			continue
		}
		bounded := limits
		bounded.MaxCodeBytes = min(limits.MaxCodeBytes, uint64(math.MaxUint32)) - uint64(len(code)) - dispatchBytes
		config := codegen.Config{Unmetered: tier != 1, NativeAllocations: tier != 1, NativeThreads: true, MemoryMinimumPages: minimum, MemoryHasMax: hasMax, MemoryMaximumPages: maximum, X86Features: features, ARM64Features: armFeatures,
			MemoryPageSizes: pageSizes, HeapTypes: definition.TypeDefs,
			FunctionCount: importedFunctions + uint32(len(m.Functions)), ScalarImports: importedFunctions, TableCount: tables, MemoryCount: memories, SharedMemories: shared, Globals: globals}
		config.LinkedCallees, config.LinkedGlobals = linkedCallees, linkedGlobals
		config.NativeFrameRegisters = tier != 1 && linkedCallees != nil
		config.NativeCallLimits = config.NativeFrameRegisters
		config.GuardedMemory = tier != 1 && guardedMemory0
		config.SharedDispatch = true
		config.OmitOffsets = true
		if linkedCallees != nil {
			config.LinkedSignatures, config.LinkedTypeLabels = linkedSignatures, keys
		}
		if tier == 2 {
			config.DirectCallees = callees
			config.IndirectCallees = indirect
		}
		if err := func() error {
			compiler := newFunctionCompiler(ctx, m.Functions, bounded, config, tier == 2, wantExpansion, compilers...)
			defer compiler.close()
			for functionIndex, f := range m.Functions {
				row := functionIndex
				indexes := out.entries[row]
				indexes.function = f
				if tier == 2 && !wantExpansion[f] {
					continue
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				remaining := min(limits.MaxCodeBytes, uint64(math.MaxUint32)) - uint64(len(code)) - dispatchBytes
				result := compiler.next(remaining)
				if result.panicked {
					panic(result.panicValue)
				}
				body, err := result.body, result.err
				policy := 0
				if tier == 1 {
					policy = 1
				}
				var newDispatchBytes uint64
				if err == nil {
					if len(body.DispatchRelocations) != 0 && len(dispatchSites[policy]) == 0 {
						newDispatchBytes = uint64(len(linkedSignatures)) * uint64(codegen.DispatchRowBytes(runtime.GOARCH))
					}
					if uint64(len(body.Entry.Code))+newDispatchBytes > remaining {
						err = wasm.ErrLimit
					}
				}
				if tier == 2 && errors.Is(err, wasm.ErrLimit) {
					// The optional expansion cannot consume the ordinary tiers'
					// code budget or make an otherwise valid module unavailable.
					continue
				}
				if err != nil {
					return fmt.Errorf("native function %d tier %d (%d instructions, %d slots, %d/%d code bytes): %w", importedFunctions+uint32(functionIndex), tier, len(f.Code), len(f.Slots), len(code), limits.MaxCodeBytes, err)
				}
				if tier == 2 && body.InlinedCalls == 0 {
					continue
				}
				index := uint32(len(entries))
				switch tier {
				case 0:
					indexes.ordinary = index
					indexes.globals = body.GlobalIndices
					indexes.directRuntimeData = body.UsesRuntimeData
					indexes.allocationBatch = body.NativeAllocationBatch
					if body.Calls != 0 {
						for _, instruction := range f.Code {
							source := f.Sources[instruction.Source].Wasm
							if (instruction.Op == 0x10 || instruction.Op == 0x12) && leafCandidates[source.A] || instruction.Op == 0x11 && len(indirect[source.A]) != 0 {
								wantExpansion[f] = true
								break
							}
						}
					}
				case 1:
					indexes.metered = index
				case 2:
					indexes.expanded, indexes.inlineSlots, indexes.hasExpansion = index, body.InlineSlots, true
					indexes.inlineFrames = body.InlineFrames
					indexes.usesRuntimeData = body.UsesRuntimeData
					out.maxInlineSlots = max(out.maxInlineSlots, body.InlineSlots)
					out.maxInlineFrames = max(out.maxInlineFrames, body.InlineFrames)
				}
				indexes.nativeMemory = indexes.nativeMemory || body.UsesMemory
				usesMemory = usesMemory || body.UsesMemory
				dispatchBytes += newDispatchBytes
				for _, site := range body.DispatchRelocations {
					dispatchSites[policy] = append(dispatchSites[policy], uint32(len(code))+site)
				}
				if out.linked && (tier != 2 || policy == 0) {
					targets[policy][importedFunctions+uint32(functionIndex)] = uint32(len(code)) + body.LinkedEntry
				}
				for _, relocation := range body.CallRelocations {
					relocation.Offset += uint32(len(code))
					relocations[policy] = append(relocations[policy], relocation)
				}
				baseOffset := uint32(len(code))
				for _, site := range body.TrapSites {
					trapSites = append(trapSites, native.TrapSite{
						PCOffset:      baseOffset + site.PCOffset,
						HandlerOffset: baseOffset + site.HandlerOffset,
						Source:        site.Source,
					})
				}
				entries = append(entries, baseOffset)
				code = append(code, body.Entry.Code...)
				out.entries[row] = indexes
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	compilers = nil
	for policy, sites := range dispatchSites {
		if len(sites) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, calls, err := codegen.LinkedDispatchTable(runtime.GOARCH, codegen.Config{
			FunctionCount: importedFunctions + uint32(len(m.Functions)), LinkedCallees: linkedCallees, LinkedSignatures: linkedSignatures,
		})
		if err != nil {
			return nil, err
		}
		offset := uint32(len(code))
		code = append(code, table...)
		if err := codegen.LinkDispatch(runtime.GOARCH, code, sites, offset); err != nil {
			return nil, err
		}
		for _, call := range calls {
			call.Offset += offset
			relocations[policy] = append(relocations[policy], call)
		}
	}
	for policy := range relocations {
		if err := codegen.LinkCalls(runtime.GOARCH, code, relocations[policy], targets[policy]); err != nil {
			return nil, err
		}
	}
	if out.linked && usesMemory {
		for f, entry := range out.entries {
			entry.nativeMemory = true
			out.entries[f] = entry
		}
	}
	if out.linked && out.maxInlineFrames != 0 {
		anyRuntimeData := false
		for _, entry := range out.entries {
			if entry.hasExpansion && entry.usesRuntimeData {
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
	if len(entries) != 0 {
		integerOnly, perFunc, err := integerFunctions(ctx, m, importedFunctions, out.linked)
		if err != nil {
			return nil, err
		}
		for i := range out.entries {
			if i < len(perFunc) {
				out.entries[i].integerOnly = perFunc[i]
			}
		}
		if len(trapSites) != 0 {
			if integerOnly {
				out.code, err = native.PublishIntegerCodeTrapped(code, entries, trapSites, limits.MaxCodeBytes)
			} else {
				out.code, err = native.PublishTrapped(code, entries, trapSites, limits.MaxCodeBytes)
			}
		} else {
			publish := native.Publish
			if integerOnly {
				publish = native.PublishIntegerCode
			}
			out.code, err = publish(code, entries, limits.MaxCodeBytes)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
func (m *Module) Acquire() (*Lease, error) {
	l := &Lease{
		entries:         m.entries,
		linked:          m.linked,
		first:           m.first,
		maxInlineSlots:  m.maxInlineSlots,
		maxInlineFrames: m.maxInlineFrames,
	}
	if m.code != nil {
		var err error
		l.code, err = m.code.Acquire()
		if err != nil {
			return nil, err
		}
	}
	return l, nil
}
func (m *Module) Close() {
	if m.code != nil {
		m.code.Close()
	}
}
func (l *Lease) Close() {
	if l.code != nil {
		l.code.Close()
	}
}

func (l *Lease) function(fn *state.Function) (*functionEntries, bool) {
	index := uint64(fn.Index) - uint64(l.first)
	if index >= uint64(len(l.entries)) {
		return nil, false
	}
	entry := &l.entries[index]
	return entry, fn.Code != nil && entry.function == fn.Code
}
