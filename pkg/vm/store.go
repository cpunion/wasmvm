package vm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/engine/execute"
	"github.com/cpunion/wasmvm/internal/engine/nativeexec"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

var (
	ErrBusy      = errors.New("WebAssembly Store is already executing")
	ErrType      = errors.New("WebAssembly value or export type mismatch")
	ErrReference = state.ErrReference
	ErrLink      = state.ErrLink
)

type StoreLimits = state.Limits
type ExecutionLimits = execute.Limits
type StoreConfig struct {
	Limits                                  StoreLimits
	Execution                               ExecutionLimits
	MaxExternRefs, MaxHostRoots, MaxReentry uint32
	MaxContinuations                        uint32
	CollectEveryAllocation                  bool
}

func DefaultStoreConfig() StoreConfig {
	return StoreConfig{Limits: state.DefaultLimits(), Execution: execute.DefaultLimits(), MaxExternRefs: 1 << 20, MaxHostRoots: 1 << 20, MaxReentry: 32, MaxContinuations: 1024}
}

type CallOptions struct {
	Metered bool
	Fuel    uint64
}
type CallResult struct {
	Values        []Value
	FuelRemaining uint64
}
type Store struct {
	mu            sync.Mutex
	engine        *Engine
	config        StoreConfig
	state         *state.Store
	closing       bool
	closed        chan struct{}
	active        *operation
	idleOperation *operation
	roots         map[*reference]struct{}
	externs       map[uint64]any
	nextExtern    uint64
	nativeModules map[*slots.Module]*nativeexec.Lease
	workspace     *callWorkspace
	resultBlock   *[32]Value
	nextResult    uint8
	callerBlock   *[32]callerAllocation
	nextCaller    uint8
	contBlock     *[16]Continuation
	nextCont      uint8
}
type operation struct {
	store            *Store
	ctx              context.Context
	parentCancelable bool
	background       operationContext
	stopInterrupt    func() bool
	options          CallOptions
	fuel             uint64
	inlineFrames     [2]*execute.Execution
	frames           []*execute.Execution
	pending          []*state.Instance
	depth            uint32
	collect          bool
	exposed          atomic.Bool
	workspace        *callWorkspace
	ownedWorkspace   bool
	workspaceDone    bool
	inlineConts      [4]*Continuation
	continuations    []*Continuation
}

func (e *Engine) NewStore(config StoreConfig) (*Store, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, wasm.ErrClosed
	}
	core := state.New(config.Limits)
	if e.config.Backend == "native" {
		core = state.NewNative(config.Limits)
	}
	core.Domain = e.domain
	s := &Store{engine: e, config: config, state: core, nativeModules: make(map[*slots.Module]*nativeexec.Lease), closed: make(chan struct{}), roots: make(map[*reference]struct{}), externs: make(map[uint64]any)}
	core.CollectEveryAllocation = config.CollectEveryAllocation
	core.HeapSafepoint = func() { s.mu.Lock(); defer s.mu.Unlock(); s.collectLocked(s.active) }
	return s, nil
}
func resourceLimit(detail string) error { return &wasm.Error{Kind: wasm.ErrLimit, Detail: detail} }
func (s *Store) begin(ctx context.Context, options CallOptions) (*operation, error) {
	return s.beginWithWorkspace(ctx, options, false)
}

func (s *Store) beginCall(ctx context.Context, options CallOptions) (*operation, error) {
	return s.beginWithWorkspace(ctx, options, true)
}

func (s *Store) beginWithWorkspace(ctx context.Context, options CallOptions, grabWorkspace bool) (*operation, error) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return nil, wasm.ErrClosed
	}
	if s.active != nil {
		s.mu.Unlock()
		return nil, ErrBusy
	}
	if ctx == nil {
		ctx = context.Background()
	}
	isBackground := ctx == context.Background() || ctx == context.TODO()
	watch := false
	if !isBackground {
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		watch = true
	}
	op := s.idleOperation
	s.idleOperation = nil
	if op == nil || op.exposed.Load() {
		op = &operation{store: s}
	}
	op.options, op.fuel = options, options.Fuel
	op.ownedWorkspace = grabWorkspace
	op.workspaceDone = true
	if op.frames == nil {
		op.frames = op.inlineFrames[:0]
	}
	op.parentCancelable = !isBackground
	op.background.parent = ctx
	op.background.hasParent = !isBackground
	if op.background.state.Load() != 0 {
		op.background.state.Store(0)
	}
	if op.background.canceled.Load() {
		op.background.canceled.Store(false)
	}
	op.background.fired = false
	op.ctx = &op.background
	if grabWorkspace && s.workspace != nil {
		w := s.workspace
		s.workspace = nil
		var err error
		if w.native != nil {
			err = w.native.BeginOwned(op.ctx, op.options.Metered)
		}
		if err == nil {
			err = w.execution.Rebind(op.ctx, s.config.Execution, op.options.Metered, op.fuel)
		}
		if err != nil {
			op.cancelContext()
			s.mu.Unlock()
			w.execution.Close()
			return nil, err
		}
		flag := op.cancellationFlag()
		w.execution.SetCancellationFlag(flag)
		if w.native != nil {
			w.native.SetCancellationFlag(flag)
		}
		op.frames = append(op.frames, w.execution)
		op.workspace = w
	}
	if watch {
		op.background.parentWatched = true
		op.stopInterrupt = afterCancel(ctx, op.onParentCancel)
	}
	s.active = op
	s.mu.Unlock()
	return op, nil
}

func (op *operation) onParentCancel() {
	op.background.onParentCancel()
	op.interrupt()
}

func (op *operation) interrupt() {
	s := op.store
	if s.engine.config.Backend != "native" {
		return
	}
	s.mu.Lock()
	op.interruptLocked()
	s.mu.Unlock()
}

// The existing frame registry also owns cancellation delivery. Registration and
// removal use Store.mu, so an old watcher cannot reach a recycled workspace.
func (op *operation) interruptLocked() {
	if op.store.engine.config.Backend != "native" {
		return
	}
	for _, frame := range op.frames {
		frame.Interrupt()
	}
}

func (op *operation) stopWatcher() {
	if op.stopInterrupt != nil {
		op.stopInterrupt()
		op.stopInterrupt = nil
	}
}

func (op *operation) cancel() {
	op.cancelContext()
	op.interrupt()
}
func (op *operation) finish() {
	s := op.store
	op.stopWatcher()
	op.cancelContext()
	w := op.workspace
	op.workspace = nil
	// Host capabilities have drained before finish. Only this driver can now
	// mutate the registry; no native writer remains after its last frame left.
	// Panic cleanup and external cancellation still take Store.mu unconditionally.
	if len(op.frames) != 0 && (w == nil || !op.workspaceDone || len(op.frames) > 1 || op.frames[0] != w.execution) {
		op.interrupt()
	}
	if len(op.continuations) != 0 {
		op.finishContinuations()
		op.continuations = nil
		op.inlineConts = [4]*Continuation{}
	}
	cached := false
	s.mu.Lock()
	if w != nil {
		op.removeFrameLocked(w.execution)
		reusable := true
		if w.native != nil {
			reusable = w.native.SuspendKeepMemory()
		}
		w.execution.Quiesce()
		cached = reusable && !s.closing && s.workspace == nil
		if cached {
			s.workspace = w
		}
	}
	s.active = nil
	if s.closing {
		s.closeLocked()
	} else if op.collect {
		s.collectLocked(nil)
	}
	// Only private background operations can return to this one-slot cache.
	// No Caller, continuation, published context/channel or parent watcher may
	// retain them. Their frames have synchronously left and quiesced already.
	if !s.closing && !op.exposed.Load() && !op.parentCancelable &&
		op.background.state.Load()&opStateObserved == 0 && !op.background.parentWatched &&
		len(op.frames) == 0 && op.depth == 0 {
		op.pending = nil
		op.inlineFrames = [2]*execute.Execution{}
		op.frames = op.inlineFrames[:0]
		op.options, op.fuel, op.collect = CallOptions{}, 0, false
		op.ownedWorkspace, op.workspaceDone = false, false
		s.idleOperation = op
	}
	s.mu.Unlock()
	if w != nil && !cached {
		w.execution.Close()
	}
}

func (op *operation) finishContinuations() {
	for len(op.continuations) != 0 {
		call := op.continuations[len(op.continuations)-1]
		call.mu.Lock()
		call.abort()
		call.mu.Unlock()
	}
}

// Close requests cancellation and returns without waiting for user callbacks.
// Final reclamation happens once the active operation and callbacks leave.
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.closing = true
	if s.active != nil {
		s.active.cancelContext()
		s.active.interruptLocked()
	} else {
		s.closeLocked()
	}
}
func (s *Store) closeLocked() {
	s.idleOperation = nil
	s.resultBlock = nil
	s.nextResult = 0
	s.callerBlock = nil
	s.nextCaller = 0
	s.contBlock = nil
	s.nextCont = 0
	if s.workspace != nil {
		s.workspace.execution.Close()
		s.workspace = nil
	}
	s.state.Close()
	for _, lease := range s.nativeModules {
		lease.Close()
	}
	s.nativeModules = nil
	for r := range s.roots {
		r.released = true
	}
	// Retaining the closed Store must not retain the reference maps' capacity.
	s.roots = nil
	s.externs = nil
	close(s.closed)
}

// WaitClosed waits for final reclamation. Do not call it from a callback of
// this Store: that callback itself holds the lease which must first leave.
func (s *Store) WaitClosed(ctx context.Context) error {
	ctx = contextOrBackground(ctx)
	select {
	case <-s.closed:
		return nil
	default:
	}
	select {
	case <-s.closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type Usage struct {
	Core                  state.Usage
	ExternRefs, HostRoots uint64
}

func (s *Store) Usage() (Usage, error) {
	op, err := s.begin(nil, CallOptions{})
	if err != nil {
		return Usage{}, err
	}
	defer op.finish()
	s.mu.Lock()
	defer s.mu.Unlock()
	return Usage{s.state.Usage(), uint64(len(s.externs)), uint64(len(s.roots))}, nil
}
func (s *Store) Collect() error {
	op, err := s.begin(nil, CallOptions{})
	if err != nil {
		return err
	}
	defer op.finish()
	s.mu.Lock()
	s.collectLocked(op)
	s.mu.Unlock()
	return nil
}
func (s *Store) collectLocked(op *operation) {
	if s.workspace != nil && s.workspace.native != nil {
		s.workspace.native.UnbindMemory()
	}
	if op != nil && op.workspace != nil && op.workspace.native != nil {
		op.workspace.native.UnbindMemory()
	}
	var roots []state.ReferenceValue
	var active []*state.Instance
	visit := func(t wasm.ValueType, v value.Value) {
		if t.IsReference() && v.Lo != 0 {
			roots = append(roots, state.ReferenceValue{Type: t, Value: v})
		}
	}

	for r := range s.roots {
		visit(r.kind, value.Value{Lo: r.id})
	}
	if op != nil {
		active = append(active, op.pending...)
		for _, frame := range op.frames {
			frame.RetainedValues(visit)
			frame.RetainedInstances(func(in *state.Instance) { active = append(active, in) })
		}
	}
	var marked map[uint64]bool
	var markExternal func(uint64)
	if len(s.externs) != 0 {
		marked = make(map[uint64]bool, len(s.externs))
		markExternal = func(id uint64) { marked[id] = true }
	}
	s.state.CollectReferences(roots, active, markExternal)
	if len(s.nativeModules) != 0 {
		live := make(map[*slots.Module]bool, len(s.nativeModules))
		s.state.RetainedModules(func(m *slots.Module) { live[m] = true })
		for m, lease := range s.nativeModules {
			if !live[m] {
				lease.Close()
				delete(s.nativeModules, m)
			}
		}
	}
	for id := range s.externs {
		if !marked[id] {
			delete(s.externs, id)
		}
	}
}
