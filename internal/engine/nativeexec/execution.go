package nativeexec

import (
	"context"
	"runtime"
	"sync/atomic"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type Execution struct {
	ctx             context.Context
	native          *native.Context
	modules         map[*slots.Module]*Lease
	lastCompiled    *slots.Module
	lastModule      *Lease
	lastModulesLen  int
	maximum         uint64
	maxFrames       uint64
	metered         bool
	owned           bool
	stop            func() bool
	cancelFlag      *atomic.Bool
	interrupted     atomic.Bool
	reusable        bool
	values          []value.Value
	runtimeData     *native.Memory
	runtimeWords    []uint64
	runtimeHeapBase int
	allocationView  uint64
	runtimeInstance *state.Instance
	runtimeFunction *slots.Function
	runtimeGlobals  []globalBinding
	scalarData      *native.Memory
	scalarWords     []uint64
	scalarInstance  *state.Instance
	scalarBindings  []scalarBinding
	scalarAccesses  []scalarAccess
	entryState      native.State
	callData        *native.Memory
	callWords       []uint64
	callFrames      []state.NativeFrame
	callEnabled     bool
	callGrow        bool
	resumeToken     uint64
	nextResume      uint64
	resumeDepth     int
}

func New(ctx context.Context, modules map[*slots.Module]*Lease, maxSlots, maxFrames uint32, metered bool) (*Execution, error) {
	return newExecution(ctx, modules, maxSlots, maxFrames, metered, false)
}

// NewOwned delegates cancellation delivery and exclusive execution ownership to
// the invocation owner. The owner serializes execution/rebinding/Close, interrupts
// on cancellation and drains that delivery before Close or reuse.
func NewOwned(ctx context.Context, modules map[*slots.Module]*Lease, maxSlots, maxFrames uint32, metered bool) (*Execution, error) {
	return newExecution(ctx, modules, maxSlots, maxFrames, metered, true)
}

func newExecution(ctx context.Context, modules map[*slots.Module]*Lease, maxSlots, maxFrames uint32, metered, owned bool) (*Execution, error) {
	c, err := native.NewContext(0, uint64(maxSlots)*16, uint64(max(1, maxFrames)))
	if err != nil {
		return nil, err
	}
	e := &Execution{native: c, modules: modules, maximum: uint64(maxSlots) * 16, maxFrames: uint64(maxFrames), reusable: true}
	if err := e.begin(ctx, metered, owned); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// Begin binds an idle context to a new invocation. A context whose cancellation
// callback started is never reused: Suspend returns false and the owner closes it.
func (e *Execution) Begin(ctx context.Context, metered bool) error {
	return e.begin(ctx, metered, false)
}

// BeginOwned binds a new invocation with the same owner-delivered cancellation
// contract as NewOwned. No per-workspace watcher is registered.
func (e *Execution) BeginOwned(ctx context.Context, metered bool) error {
	return e.begin(ctx, metered, true)
}

func (e *Execution) begin(ctx context.Context, metered, owned bool) error {
	if e.native == nil || e.ctx != nil || !e.reusable || e.interrupted.Load() {
		return wasm.ErrInvalid
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.ctx, e.metered, e.owned = ctx, metered, owned
	e.cancelFlag = nil
	e.reusable = false
	if !owned {
		e.stop = context.AfterFunc(ctx, e.native.Cancel)
	}
	return nil
}

// SetCancellationFlag binds an owner-controlled signal for fast pre-entry
// polling when the bound context is a private background operation.
func (e *Execution) SetCancellationFlag(flag *atomic.Bool) { e.cancelFlag = flag }

// Interrupt is concurrent with Run. The owner serializes it with Close and
// rebinding. Native cancellation is sticky, so interrupted storage is retired.
func (e *Execution) Interrupt() {
	e.interrupted.Store(true)
	e.native.Cancel()
}

// Suspend removes the former cancellation writer and releases native-visible
// instance memory. Only a callback stopped before it started permits reuse;
// the native context's sticky control word is never cleared.
func (e *Execution) Suspend() bool {
	return e.suspend(true)
}

// SuspendKeepMemory suspends a Store-owned workspace without unbinding its
// current native memory. The owning Store must call UnbindMemory before GC or
// Store closure releases any instance memory.
func (e *Execution) SuspendKeepMemory() bool {
	return e.suspend(false)
}

// UnbindMemory releases any retained native memory binding on an idle workspace.
func (e *Execution) UnbindMemory() {
	if e.native != nil {
		_ = e.native.BindOwnedMemory(nil)
	}
}

func (e *Execution) suspend(unbindMemory bool) bool {
	if e.native == nil {
		return false
	}
	if e.ctx == nil {
		return e.reusable
	}
	stopped := !e.interrupted.Load()
	if e.stop != nil {
		stopped = e.stop() && stopped
	}
	e.stop, e.ctx, e.cancelFlag, e.runtimeInstance = nil, nil, nil, nil
	owned := e.owned
	e.owned = false
	e.resetCalls()
	e.resetRuntimeGlobals()
	e.resetScalarStorage()
	var unbindErr error
	if unbindMemory {
		e.entryState = native.State{}
		e.lastCompiled, e.lastModule, e.lastModulesLen = nil, nil, 0
		if owned {
			unbindErr = e.native.BindOwnedMemory(nil)
		} else {
			unbindErr = e.native.BindMemory(nil)
		}
	}
	e.reusable = unbindErr == nil && stopped
	return e.reusable
}

func (e *Execution) Resize(length, capacity int) ([]value.Value, error) {
	if e.native == nil {
		return nil, native.ErrClosed
	}
	if length < 0 || capacity < length || uint64(capacity) > e.maximum/16 {
		return nil, wasm.ErrLimit
	}
	buffer, err := e.native.ResizeArena(uint64(capacity)*16, e.maximum)
	if err != nil {
		return nil, err
	}
	// Value contains exactly two uint64s and no Go references. Only this
	// execution retains the view, and all accesses stop during native entry.
	e.values = unsafe.Slice((*value.Value)(unsafe.Pointer(unsafe.SliceData(buffer))), len(buffer)/16)
	return e.values[:length], nil
}

func (e *Execution) Close() {
	e.reusable = false
	e.ctx = nil
	e.owned = false
	e.entryState = native.State{}
	e.resetCalls()
	if e.callData != nil {
		e.callData.Close()
		e.callData = nil
	}
	e.callWords, e.callFrames = nil, nil
	if e.stop != nil {
		e.stop()
		e.stop = nil
	}
	e.lastCompiled, e.lastModule = nil, nil
	e.values = nil
	if e.native != nil {
		e.native.Close()
		e.native = nil
	}
	if e.runtimeData != nil {
		e.runtimeData.Close()
		e.runtimeData = nil
	}
	e.runtimeWords, e.runtimeInstance = nil, nil
	e.resetRuntimeGlobals()
	e.resetScalarStorage()
	if e.scalarData != nil {
		e.scalarData.Close()
		e.scalarData = nil
	}
	e.scalarWords = nil
}

func frameCode(fn *state.Function, code *slots.Function) *slots.Function {
	if code != nil {
		return code
	}
	if fn != nil {
		return fn.Code
	}
	return nil
}

func (e *Execution) Run(fn *state.Function, base, depth int, pc uint32, fuel uint64) (uint32, uint64, error) {
	e.resetCalls()
	code := frameCode(fn, nil)
	return e.runFrames(fn, code, code, base, depth, pc, fuel, e.maximum/16, e.maxFrames)
}

// RunFrames uses the invocation's current budgets, which may be smaller than
// the workspace's original capacity after a suspended parent shares its quota.
// Frame transfer is handled by the common machine before runtime effects.
func (e *Execution) RunFrames(frames *state.NativeFrames) error {
	resume := e.resumeCalls(frames)
	if !resume {
		e.resetCalls()
	}
	e.resumeToken = 0
	frames.Resume, frames.Parents = 0, 0
	e.callEnabled = true
	fn, activeCode, base, depth := frames.Function, frameCode(frames.Function, frames.Code), frames.Base, frames.Depth
	rootCode := activeCode
	if resume {
		frames.Parents = uint32(len(e.callFrames) - 1)
		root := e.callFrames[0]
		rootCode = frameCode(root.Function, root.Code)
		frames.Function, frames.Code, frames.Base, frames.Depth = root.Function, rootCode, root.Base, depth-int(frames.Parents)
	} else {
		frames.Code = rootCode
	}
	var err error
	frames.PC, frames.Fuel, err = e.runFrames(fn, activeCode, rootCode, base, depth, frames.PC, frames.Fuel,
		min(e.maximum/16, uint64(frames.MaxSlots)), min(e.maxFrames, uint64(frames.MaxFrames)))
	if err == nil && len(e.callWords) != 0 && (e.callWords[0] != 0 || resume) {
		err = e.publishCallFrames(frames)
	}
	if len(e.callWords) != 0 {
		e.callGrow = e.callWords[0] == e.callWords[1]
		if err == nil && e.callWords[0] != 0 && e.nextResume != ^uint64(0) {
			e.nextResume++
			e.resumeToken, frames.Resume = e.nextResume, e.nextResume
			e.resumeDepth = int(e.entryState.Depth)
		}
	}
	if err != nil {
		e.resetCalls()
	}
	e.callEnabled = false
	return err
}

func (e *Execution) runFrames(fn *state.Function, activeCode, rootCode *slots.Function, base, depth int, pc uint32, fuel, maxSlots, maxFrames uint64) (uint32, uint64, error) {
	if e.native == nil {
		return 0, fuel, native.ErrClosed
	}
	if e.ctx == nil {
		return 0, fuel, wasm.ErrInvalid
	}
	if fn == nil || fn.Code == nil || activeCode == nil || fn.Instance == nil || base < 0 || depth < 1 {
		return 0, fuel, wasm.ErrInvalid
	}
	if uint64(depth) > maxFrames || uint64(base)+uint64(len(activeCode.Slots)) > maxSlots {
		return 0, fuel, wasm.ErrLimit
	}
	var module *Lease
	if fn.Instance.Compiled == e.lastCompiled && len(e.modules) == e.lastModulesLen {
		module = e.lastModule
	} else {
		module = e.modules[fn.Instance.Compiled]
		if module != nil {
			e.lastCompiled, e.lastModule, e.lastModulesLen = fn.Instance.Compiled, module, len(e.modules)
		}
	}
	if module == nil {
		return 0, fuel, wasm.ErrUnsupported
	}
	entries, row, ok := module.function(fn)
	if !ok {
		return 0, fuel, wasm.ErrInvalid
	}
	var (
		codeLease          *native.Lease
		entry              uint32
		needsData          bool
		activeGlobals      []uint32
		activeLinked       bool
		activeNativeMemory bool
		activeIntegerOnly  bool
		activeAllocBatch   uint32
	)
	lazyCtx := e.ctx
	if e.cancelFlag != nil {
		if e.cancelFlag.Load() {
			if err := e.ctx.Err(); err != nil {
				return 0, fuel, err
			}
		}
		lazyCtx = context.Background()
	}
	if e.metered {
		if activeCode != entries.function {
			return 0, fuel, wasm.ErrInvalid
		}
		if err := module.ensureMetered(lazyCtx); err != nil {
			return 0, fuel, err
		}
		me := &module.shared.meteredEntries[row]
		codeLease = module.shared.meteredLease
		entry = me.entry
		needsData = me.runtimeData
		activeGlobals = me.globals
		activeLinked = module.shared.meteredLinked
		activeNativeMemory = me.nativeMemory
		activeIntegerOnly = me.integerOnly
	} else {
		var needUnexpanded bool
		entry, needsData, activeGlobals, needUnexpanded, ok = selectUnmeteredEntry(entries, activeCode, base, uint64(depth), maxSlots, maxFrames)
		if !ok {
			return 0, fuel, wasm.ErrInvalid
		}
		if !needUnexpanded && entries.directIR && entries.directIRHasCalls {
			// Bound hardware C-stack depth safely on huge custom MaxFrames, and
			// honor module-wide inline quota headroom on tight limits.
			safeFrames := min(uint64(2048), uint64(224*1024)/uint64(max(uint32(32), module.maxDirectStackBytes)))
			if maxFrames > uint64(depth)+safeFrames ||
				uint64(depth)+uint64(module.maxInlineFrames) > maxFrames ||
				uint64(base)+uint64(len(activeCode.Slots))+uint64(module.maxInlineSlots) > maxSlots {
				needUnexpanded = true
			}
		}
		if needUnexpanded {
			u, err := module.ensureUnexpanded(lazyCtx, row)
			if err != nil {
				return 0, fuel, err
			}
			codeLease = u.lease
			entry = 0
			needsData = u.runtimeData
			activeGlobals = u.globals
			activeLinked = false
			activeNativeMemory = u.nativeMemory
			activeIntegerOnly = u.integerOnly
			activeAllocBatch = u.allocationBatch
		} else {
			codeLease = module.code
			activeLinked = module.linked
			activeNativeMemory = entries.nativeMemory
			activeIntegerOnly = entries.integerOnly
			activeAllocBatch = entries.allocationBatch
		}
	}
	var memory *native.Memory
	if len(fn.Instance.Memories) != 0 {
		memory = fn.Instance.Memories[0].Native()
		if memory == nil && fn.Instance.Memories[0].Shared() {
			memory = fn.Instance.Memories[0].NativeShared()
		}
		if memory == nil {
			return 0, fuel, wasm.ErrInvalid
		}
		if !activeNativeMemory {
			// Preserve ownership/retirement validation without binding data that
			// the selected artifact cannot access.
			if e.owned && memory.OwnedOpen() {
				memory = nil
			} else if _, err := memory.Size(); err != nil {
				return 0, fuel, err
			} else {
				memory = nil
			}
		}
	}
	var bindErr error
	if e.owned {
		if memory != nil || activeNativeMemory {
			bindErr = e.native.BindOwnedMemory(memory)
		}
	} else {
		bindErr = e.native.BindMemory(memory)
	}
	if bindErr != nil {
		return 0, fuel, bindErr
	}
	e.allocationView = 0
	if !e.metered && activeAllocBatch != 0 {
		return e.runAllocations(module, entries, codeLease, entry, needsData, activeGlobals, activeLinked, activeNativeMemory, activeIntegerOnly, activeAllocBatch, fn, activeCode, rootCode, base, depth, pc, fuel, maxSlots, maxFrames)
	}
	return e.run(module, entries, codeLease, entry, needsData, activeGlobals, activeLinked, activeNativeMemory, activeIntegerOnly, fn, activeCode, rootCode, base, depth, pc, fuel, maxSlots, maxFrames)
}

// Only allocating entries need an unwind frame. It still covers every error
// and panic after reservation, including binding and pre-entry cancellation.
func (e *Execution) runAllocations(module *Lease, entries *functionEntries, codeLease *native.Lease, entry uint32, needsData bool, activeGlobals []uint32, activeLinked, activeNativeMemory, activeIntegerOnly bool, allocBatch uint32, fn *state.Function, activeCode, rootCode *slots.Function, base, depth int, pc uint32, fuel, maxSlots, maxFrames uint64) (uint32, uint64, error) {
	var err error
	e.allocationView, err = fn.Instance.Owner.PrepareNativeAllocations(allocBatch)
	if err != nil {
		return 0, fuel, err
	}
	defer fn.Instance.Owner.FinishNativeAllocations(fn.Instance.Types)
	return e.run(module, entries, codeLease, entry, needsData, activeGlobals, activeLinked, activeNativeMemory, activeIntegerOnly, fn, activeCode, rootCode, base, depth, pc, fuel, maxSlots, maxFrames)
}

func selectUnmeteredEntry(entries *functionEntries, activeCode *slots.Function, base int, depth, maxSlots, maxFrames uint64) (entry uint32, needsData bool, globals []uint32, needUnexpanded, ok bool) {
	if entries.inlineCode != nil && activeCode == entries.inlineCode {
		g := entries.globals
		if len(entries.inlineGlobals) != 0 {
			g = entries.inlineGlobals
		}
		return entries.expanded, entries.directRuntimeData || entries.usesRuntimeData, g, false, true
	}
	if activeCode == entries.ordinaryCode {
		if entries.inlineCode != nil {
			return 0, false, nil, true, true
		}
		if entries.hasExpansion {
			if depth <= maxFrames &&
				uint64(entries.inlineFrames) <= maxFrames-depth &&
				uint64(base)+uint64(len(activeCode.Slots))+uint64(entries.inlineSlots) <= maxSlots {
				return entries.expanded, entries.directRuntimeData || entries.usesRuntimeData, entries.globals, false, true
			}
			return 0, false, nil, true, true
		}
		return entries.ordinary, entries.directRuntimeData, entries.globals, false, true
	}
	return 0, false, nil, false, false
}

func (e *Execution) run(module *Lease, entries *functionEntries, codeLease *native.Lease, entry uint32, needsData bool, activeGlobals []uint32, activeLinked, activeNativeMemory, activeIntegerOnly bool, fn *state.Function, activeCode, rootCode *slots.Function, base, depth int, pc uint32, fuel, maxSlots, maxFrames uint64) (uint32, uint64, error) {
	s := &e.entryState
	s.Used, s.Depth, s.Function, s.Continuation = uint64(base)*16, uint64(depth), uint64(fn.Index), uint64(pc)
	s.Fuel, s.Budget = fuel, 64
	s.Payload[1], s.Payload[2], s.Payload[3] = 0, 0, 0
	if e.metered {
		s.Payload[3] = 1
	} else {
		// Exact logical quotas for Direct-IR non-leaf calls (unused by slots).
		s.ResultLo = maxFrames
		s.ResultHi = maxSlots * 16
	}
	if needsData {
		var err error
		binding := activeCode
		bindGlobals := activeGlobals
		if activeLinked {
			binding = nil
		}
		s.Payload[2], err = e.bindRuntimeGlobals(fn.Instance, binding, bindGlobals)
		if err != nil {
			return 0, fuel, err
		}
	}
	if activeLinked && e.callEnabled {
		callSlots, callFrames := maxSlots, maxFrames
		enabled := true
		if !e.metered && (module.maxInlineSlots != 0 || module.maxInlineFrames != 0) {
			if callSlots > uint64(module.maxInlineSlots) && callFrames > uint64(module.maxInlineFrames) {
				callSlots -= uint64(module.maxInlineSlots)
				callFrames -= uint64(module.maxInlineFrames)
			} else {
				enabled = false
			}
		}
		if enabled {
			if !e.metered && runtime.GOARCH == "arm64" {
				// Bound native hardware stack depth for callee-saved linked frames;
				// deeper recursion falls back to Go and resumes on a fresh C stack.
				callFrames = min(callFrames, uint64(depth)+512)
			}
			var err error
			s.Payload[1], err = e.prepareCalls(callSlots, callFrames)
			if err != nil {
				return 0, fuel, err
			}
		}
	}
	instance := fn.Instance
	for {
		if e.cancelFlag == nil || e.cancelFlag.Load() {
			if err := e.ctx.Err(); err != nil {
				return 0, s.Fuel, err
			}
		}
		previousFuel := s.Fuel
		var exit native.Exit
		var err error
		if e.owned {
			exit, err = e.native.RunOwnedEntry(codeLease, entry, s, activeIntegerOnly, activeNativeMemory)
		} else {
			exit, err = e.native.RunState(codeLease, entry, s)
		}
		var committed uint64
		if e.allocationView != 0 {
			var finishErr error
			committed, finishErr = fn.Instance.Owner.FinishNativeAllocationsCount(fn.Instance.Types)
			if finishErr != nil {
				return 0, s.Fuel, finishErr
			}
		}
		if len(activeGlobals) != 0 || len(entries.globals) != 0 || len(e.scalarBindings) != 0 {
			e.flushRuntimeGlobals()
		}
		if err != nil {
			return 0, previousFuel, err
		}
		if s.Function != uint64(fn.Index) {
			if !activeLinked || (!e.callEnabled && !entries.directIR) {
				return 0, s.Fuel, wasm.ErrInvalid
			}
			var ok bool
			fn, ok = linkedFunction(instance, s.Function)
			if !ok {
				return 0, s.Fuel, wasm.ErrInvalid
			}
		}
		if exit == native.GrowStack {
			if s.Payload[0] == 1 {
				return 0, s.Fuel, &wasm.Error{Kind: wasm.ErrLimit, Detail: "guest frame slots"}
			}
			return 0, s.Fuel, &wasm.Error{Kind: wasm.ErrLimit, Detail: "guest call stack exhausted"}
		}
		if exit == native.Trap {
			return 0, s.Fuel, &wasm.Trap{Code: wasm.TrapCode(s.Payload[0]), Function: fn.Index, Offset: s.Source}
		}
		if exit == native.Poll {
			if e.cancelFlag == nil || e.cancelFlag.Load() {
				if err := e.ctx.Err(); err != nil {
					return 0, s.Fuel, err
				}
			}
		}
		if activeLinked && e.callEnabled {
			active, activeRow, exists := module.function(fn)
			if !exists {
				return 0, s.Fuel, wasm.ErrInvalid
			}
			top := uint64(0)
			if len(e.callWords) != 0 {
				top = e.callWords[0]
			}
			if e.metered {
				activeCode = active.function
			} else if top > 0 {
				activeCode = active.linkedCode
			} else {
				activeCode = rootCode
			}
			if s.Used%16 != 0 || s.Used/16+uint64(len(activeCode.Slots)) > uint64(len(e.values)) {
				return 0, s.Fuel, wasm.ErrInvalid
			}
			base = int(s.Used / 16)
			var activeNeedsData bool
			if e.metered {
				me := &module.shared.meteredEntries[activeRow]
				entry, activeNeedsData, activeGlobals = me.entry, me.runtimeData, me.globals
				activeNativeMemory, activeIntegerOnly = me.nativeMemory, me.integerOnly
			} else {
				var needUnexp, entryOK bool
				entry, activeNeedsData, activeGlobals, needUnexp, entryOK = selectUnmeteredEntry(active, activeCode, base, s.Depth, maxSlots, maxFrames)
				if !entryOK || needUnexp {
					return 0, s.Fuel, wasm.ErrInvalid
				}
				activeNativeMemory, activeIntegerOnly = active.nativeMemory, active.integerOnly
			}
			if activeNeedsData && s.Payload[2] == 0 {
				var err error
				s.Payload[2], err = e.bindRuntimeGlobals(fn.Instance, nil, activeGlobals)
				if err != nil {
					return 0, s.Fuel, err
				}
			}
		}
		switch exit {
		case native.Poll:
			s.Budget = 64
			continue
		case native.Move:
			if s.Payload[0] >= uint64(len(activeCode.Edges)) {
				return 0, s.Fuel, wasm.ErrInvalid
			}
			edge := activeCode.Edges[s.Payload[0]]
			for i, move := range activeCode.Moves[edge.Start : edge.Start+edge.Count] {
				if i%256 == 0 {
					if err := e.ctx.Err(); err != nil {
						return 0, s.Fuel, err
					}
				}
				e.values[base+int(move.Dst)] = e.values[base+int(move.Src)]
			}
			continue
		case native.Trap:
			return 0, s.Fuel, &wasm.Trap{Code: wasm.TrapCode(s.Payload[0]), Function: fn.Index, Offset: s.Source}
		case native.FuelExhausted:
			return 0, s.Fuel, &wasm.Error{Kind: wasm.ErrLimit, Offset: s.Source, Detail: "execution fuel"}
		case native.Return, native.Call, native.GrowMemory, native.RuntimeHelper:
			pc := s.Payload[0]
			if pc >= uint64(len(activeCode.Code)) {
				return 0, s.Fuel, wasm.ErrInvalid
			}
			op := activeCode.Code[pc].Op
			// Reject mismatched exits instead of interpreting arbitrary code.
			valid := exit == native.Return && op == slots.ControlBase+uint32(ir.Return) ||
				exit == native.Call && (op >= 0x10 && op <= 0x15) || exit == native.GrowMemory && op == 0x40 ||
				exit == native.RuntimeHelper && (op >= 0xe0 && op <= 0xe6 || op>>16 == 0xfe || sharedMemoryBoundary(fn, activeCode, activeCode.Code[pc]) || op == 8 || op == 10 || op >= 0x23 && op <= 0x26 || op == 0xd2 || op == 0xd3 || op>>16 == 0xfb || op == slots.ControlBase+uint32(ir.IfCast) || op >= 0xfc0008 && op <= 0xfc0011 || op>>16 == 0xfd)
			if !valid {
				return 0, s.Fuel, wasm.ErrInvalid
			}
			if exit == native.RuntimeHelper && e.allocationView != 0 && committed != 0 && !e.metered && (op == 0xfb0000 || op == 0xfb0001) {
				active, _, exists := module.function(fn)
				if exists && active.allocationBatch != 0 && instance.Owner.CanRefillNativeAllocations() {
					view, prepErr := instance.Owner.PrepareNativeAllocations(active.allocationBatch)
					if prepErr != nil {
						return 0, s.Fuel, prepErr
					}
					if view != 0 {
						e.allocationView = view
						e.runtimeWords[e.runtimeHeapBase], e.runtimeWords[e.runtimeHeapBase+1] = instance.Owner.NativeHeapView()
						e.runtimeWords[e.runtimeHeapBase+2] = view
						s.Continuation = pc
						continue
					}
				}
			}
			if exit == native.GrowMemory && op == 0x40 && !e.metered && e.allocationView == 0 && instance.Owner != nil {
				code := activeCode
				site := &code.Code[pc]
				if uint64(site.Extra) < uint64(len(instance.Memories)) {
					mem := instance.Memories[site.Extra]
					values := e.values[base : base+len(code.Slots)]
					delta := mem.Limits().Address(values[site.A].Lo)
					old, ok := instance.Owner.GrowMemory(mem, delta)
					result := old
					if !ok {
						result = mem.Limits().Failure()
					}
					if site.Dst != slots.NoSlot {
						values[site.Dst] = value.Value{Lo: result}
					}
					if ok && delta != 0 && s.Payload[2] != 0 {
						binding := activeCode
						bindGlobals := activeGlobals
						if activeLinked {
							binding = nil
							if active, activeRow, exists := module.function(fn); exists {
								if e.metered {
									bindGlobals = module.shared.meteredEntries[activeRow].globals
								} else {
									bindGlobals = active.globals
								}
							}
						}
						var bindErr error
						s.Payload[2], bindErr = e.bindRuntimeGlobals(instance, binding, bindGlobals)
						if bindErr != nil {
							return 0, s.Fuel, bindErr
						}
					}
					s.Continuation = pc + 1
					continue
				}
			}
			// Internal scalar leaves operate on host state only. They can finish
			// in the current native frame without a public Caller or a frame
			// transfer to execute. The next entry still tests cancellation.
			if exit == native.Call && op == 0x10 && activeLinked && e.callEnabled && !e.metered && e.allocationView == 0 {
				code := activeCode
				site := &code.Code[pc]
				index, _ := code.SourceIndices(site.Source)
				if callee, ok := instance.Owner.Function(instance.Functions[index]); ok {
					if leaf, ok := callee.Host.(*state.ScalarLeaf); ok {
						end := site.Extra + site.Count
						values := e.values[base : base+len(code.Slots)]
						if err := leaf.CallSlots(callee.Signature, code.Args[site.Extra:end], code.Args[end:end+uint32(len(callee.Signature.Results))], values); err != nil {
							return 0, s.Fuel, err
						}
						s.Continuation = pc + 1
						continue
					}
				}
			}
			return uint32(pc), s.Fuel, nil
		default:
			return 0, s.Fuel, wasm.ErrInvalid
		}
	}
}

func sharedMemoryBoundary(fn *state.Function, code *slots.Function, in slots.Instruction) bool {
	op := in.Op
	memoryAccess := op >= 0x28 && op <= 0x40 || op>>16 == 0xfd && (op&0xffff <= 11 || op&0xffff >= 84 && op&0xffff <= 93)
	if !memoryAccess {
		return false
	}
	var scratch ir.Source
	source := code.ReadSource(in.Source, &scratch).Wasm
	index := source.Memory
	if op == 0x3f || op == 0x40 {
		index = source.A
	}
	return uint64(index) < uint64(len(fn.Instance.Memories)) && fn.Instance.Memories[index].Shared()
}
