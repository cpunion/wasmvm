package vm

import (
	"context"
	"errors"
	"sync"

	"github.com/cpunion/wasmvm/internal/engine/execute"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type HostFunction func(caller *Caller, args []Value) ([]Value, error)

// Caller is a capability for the duration of one synchronous host callback.
// Reentry shares fuel and frame quotas with its suspended parent. Concurrent
// use returns ErrBusy; retaining Caller past the callback returns ErrClosed.
type Caller struct{ *callerState }

type callerState struct {
	mu        sync.Mutex
	active    bool
	op        *operation
	instance  *state.Instance
	temporary []Value
}

// Header copies share one guard. No callback state is ever rebound.
type callerAllocation struct {
	caller Caller
	state  callerState
}

func (op *operation) newCaller(instance *state.Instance) *Caller {
	op.exposed.Store(true)
	s := op.store
	var allocation *callerAllocation
	if s.callerBlock == nil && s.nextCaller == 0 {
		// Most stores need only a single capability for one call. Allocate a
		// batch only once a store actually creates multiple callbacks.
		allocation = &callerAllocation{}
		s.nextCaller = 32
	} else {
		if s.callerBlock == nil || s.nextCaller == uint8(len(s.callerBlock)) {
			s.callerBlock = new([32]callerAllocation)
			s.nextCaller = 0
		}
		allocation = &s.callerBlock[s.nextCaller]
		s.nextCaller++
	}
	// Slots are consumed once, never reset or rebound. Retained header copies
	// keep their own guard alive, including across collection and block growth.
	allocation.state.active = true
	allocation.state.op = op
	allocation.state.instance = instance
	allocation.caller.callerState = &allocation.state
	return &allocation.caller
}

func (c *Caller) enter() error {
	if c == nil || c.callerState == nil {
		return wasm.ErrClosed
	}
	if !c.mu.TryLock() {
		return ErrBusy
	}
	if !c.active {
		c.mu.Unlock()
		return wasm.ErrClosed
	}
	if err := c.op.ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	return nil
}
func (c *Caller) Context() context.Context { return c.op.publicContext() }
func (c *Caller) Store() *Store            { return c.op.store }

// NewExternRef creates a callback-scoped root, valid through result handoff.
// Use Store.Root to keep a separate root after the callback returns.
func (c *Caller) NewExternRef(object any) (Value, error) {
	if err := c.enter(); err != nil {
		return Value{}, err
	}
	defer c.mu.Unlock()
	v, err := c.op.store.NewExternRef(object)
	if err == nil {
		c.temporary = append(c.temporary, v)
	}
	return v, err
}
func (c *Caller) Call(fn Extern, args []Value) (CallResult, error) {
	if err := c.enter(); err != nil {
		return CallResult{}, err
	}
	defer c.mu.Unlock()
	return c.op.callPublic(fn, args)
}
func (c *Caller) CallRef(fn Value, args []Value) (CallResult, error) {
	if err := c.enter(); err != nil {
		return CallResult{}, err
	}
	defer c.mu.Unlock()
	s := c.op.store
	s.mu.Lock()
	raw, err := s.rawLocked(fn, wasm.FuncRef)
	s.mu.Unlock()
	if err != nil {
		return CallResult{}, err
	}
	return c.op.callPublic(Extern{store: s, external: state.Extern{Owner: s.state, Kind: 0, Function: raw.Lo}}, args)
}
func (c *Caller) Collect() error {
	if err := c.enter(); err != nil {
		return err
	}
	defer c.mu.Unlock()
	s := c.op.store
	s.mu.Lock()
	s.collectLocked(c.op)
	s.mu.Unlock()
	return nil
}
func (c *Caller) ReadMemory(index uint32, offset uint64, dst []byte) error {
	if err := c.enter(); err != nil {
		return err
	}
	if c.instance == nil || uint64(index) >= uint64(len(c.instance.Memories)) {
		c.mu.Unlock()
		return ErrReference
	}
	if !c.instance.Memories[index].Read(offset, dst) {
		c.mu.Unlock()
		return &wasm.Trap{Code: wasm.TrapMemoryBounds}
	}
	c.mu.Unlock()
	return nil
}
func (c *Caller) WriteMemory(index uint32, offset uint64, src []byte) error {
	if err := c.enter(); err != nil {
		return err
	}
	if c.instance == nil || uint64(index) >= uint64(len(c.instance.Memories)) {
		c.mu.Unlock()
		return ErrReference
	}
	if !c.instance.Memories[index].Write(offset, src) {
		c.mu.Unlock()
		return &wasm.Trap{Code: wasm.TrapMemoryBounds}
	}
	c.mu.Unlock()
	return nil
}
func (s *Store) Call(ctx context.Context, fn Extern, args []Value, options CallOptions) (CallResult, error) {
	op, err := s.beginCall(ctx, options)
	if err != nil {
		return CallResult{}, err
	}
	defer op.finish()
	return op.callPublic(fn, args)
}
func (s *Store) CallRef(ctx context.Context, fn Value, args []Value, options CallOptions) (CallResult, error) {
	op, err := s.beginCall(ctx, options)
	if err != nil {
		return CallResult{}, err
	}
	defer op.finish()
	s.mu.Lock()
	raw, err := s.rawLocked(fn, wasm.FuncRef)
	s.mu.Unlock()
	if err != nil {
		return CallResult{}, err
	}
	return op.callPublic(Extern{store: s, external: state.Extern{Owner: s.state, Kind: 0, Function: raw.Lo}}, args)
}
func typesHaveReference(types []wasm.ValueType) bool {
	for _, t := range types {
		if t.IsReference() {
			return true
		}
	}
	return false
}

func (op *operation) callPublic(fn Extern, args []Value) (CallResult, error) {
	s := op.store
	if fn.store != s {
		return CallResult{}, ErrReference
	}
	if fn.external.Kind != 0 {
		return CallResult{}, ErrType
	}
	f, ok := s.state.Function(fn.external.Function)
	if !ok {
		return CallResult{}, ErrReference
	}
	var rawBuf [4]value.Value
	var raw []value.Value
	var err error
	if f.HasRefParams {
		s.mu.Lock()
		raw, err = s.decodeValuesIntoLocked(args, f.Signature.Params, rawBuf[:0])
		s.mu.Unlock()
	} else {
		raw, err = s.decodeValuesIntoLocked(args, f.Signature.Params, rawBuf[:0])
	}
	if err != nil {
		return CallResult{}, err
	}
	result, err := op.callFunction(f, raw)
	if err != nil {
		return CallResult{FuelRemaining: op.fuel}, err
	}
	var out []Value
	if f.HasRefResults {
		s.mu.Lock()
		out, err = s.encodeValuesLocked(result, f.Signature.Results)
		s.mu.Unlock()
	} else if n := len(result); n != 0 {
		if n <= 4 {
			if s.resultBlock == nil || int(s.nextResult)+n > len(s.resultBlock) {
				s.resultBlock = new([32]Value)
				s.nextResult = 0
			}
			start := int(s.nextResult)
			s.nextResult += uint8(n)
			out = s.resultBlock[start : start+n : start+n]
			for i, v := range result {
				out[i] = Value{kind: f.Signature.Results[i], bits: v}
			}
		} else {
			out, err = s.encodeValuesLocked(result, f.Signature.Results)
		}
	}
	return CallResult{Values: out, FuelRemaining: op.fuel}, err
}
func (s *Store) decodeValuesLocked(values []Value, types []wasm.ValueType) ([]value.Value, error) {
	return s.decodeValuesIntoLocked(values, types, nil)
}
func (s *Store) decodeValuesIntoLocked(values []Value, types []wasm.ValueType, dst []value.Value) ([]value.Value, error) {
	if len(values) != len(types) {
		return nil, ErrType
	}
	if len(values) == 0 {
		return nil, nil
	}
	var out []value.Value
	if len(values) <= cap(dst) {
		out = dst[:len(values)]
	} else {
		out = make([]value.Value, len(values))
	}
	for i, v := range values {
		raw, err := s.rawLocked(v, types[i])
		if err != nil {
			return nil, err
		}
		out[i] = raw
	}
	return out, nil
}
func (s *Store) encodeValuesLocked(values []value.Value, types []wasm.ValueType) ([]Value, error) {
	return s.encodeValuesIntoLocked(values, types, nil)
}
func (s *Store) encodeValuesIntoLocked(values []value.Value, types []wasm.ValueType, dst []Value) ([]Value, error) {
	if len(values) == 0 {
		return nil, nil
	}
	var out []Value
	if len(values) <= cap(dst) {
		out = dst[:len(values)]
	} else {
		out = make([]Value, len(values))
	}
	for i, v := range values {
		root, err := s.rootLocked(types[i], v)
		if err != nil {
			for _, p := range out[:i] {
				if p.ref != nil {
					s.releaseLocked(p.ref)
				}
			}
			return nil, err
		}
		out[i] = root
	}
	return out, nil
}
func (op *operation) call(ref uint64, args []value.Value) ([]value.Value, error) {
	fn, ok := op.store.state.Function(ref)
	if !ok {
		return nil, state.ErrReference
	}
	return op.callFunction(fn, args)
}

func (op *operation) callFunction(fn *state.Function, args []value.Value) ([]value.Value, error) {
	if op.parentCancelable || op.background.canceled.Load() {
		if err := op.ctx.Err(); err != nil {
			return nil, err
		}
	}
	if op.depth > op.store.config.MaxReentry {
		return nil, resourceLimit("host reentry depth")
	}
	op.depth++
	var w *callWorkspace
	if op.depth == 1 && op.workspace != nil {
		w = op.workspace
	} else {
		limits := op.store.config.Execution
		if len(op.frames) != 0 {
			var err error
			limits, err = op.executionLimits(nil)
			if err != nil {
				op.depth--
				return nil, err
			}
		}
		var err error
		w, err = op.acquireWorkspace(limits)
		if err != nil {
			op.depth--
			return nil, err
		}
	}
	owned := op.depth == 1 && op.ownedWorkspace && w == op.workspace
	if owned {
		op.workspaceDone = false
	}
	e := w.execution
	if err := e.StartFunction(fn, args); err != nil {
		if owned {
			op.workspaceDone = true
		} else {
			op.releaseWorkspace(w)
		}
		op.depth--
		return nil, err
	}
	status := e.Run()
	op.fuel = e.Fuel()
	switch status {
	case execute.Done:
		res := e.Results()
		if owned {
			op.workspaceDone = true
		} else {
			op.releaseWorkspace(w)
		}
		op.depth--
		return res, nil
	case execute.Failed:
		err := op.guestError(e.Err())
		if owned {
			op.workspaceDone = true
		} else {
			op.releaseWorkspace(w)
		}
		op.depth--
		return nil, err
	default:
		return op.callHostLoop(w, e, status, owned)
	}
}

func (op *operation) callHostLoop(w *callWorkspace, e *execute.Execution, status execute.Status, owned bool) ([]value.Value, error) {
	defer op.leaveCall()
	completed := false
	defer func() {
		if owned {
			op.workspaceDone = completed
		} else {
			op.releaseWorkspace(w)
		}
	}()
	for {
		switch status {
		case execute.Done:
			completed = true
			return e.Results(), nil
		case execute.Failed:
			completed = true
			return nil, op.guestError(e.Err())
		case execute.HostRequest:
			if op.parentCancelable || op.background.canceled.Load() {
				if err := op.ctx.Err(); err != nil {
					completed = true
					return nil, err
				}
			}
			request := e.Host()
			results, err := op.host(request, request.Caller)
			if err == nil && (op.parentCancelable || op.background.canceled.Load()) {
				err = op.ctx.Err()
			}
			e.SetFuel(op.fuel)
			if err = e.ResumeHost(results, err); err != nil {
				completed = true
				return nil, op.guestError(err)
			}
		}
		limits, err := op.executionLimits(e)
		if err != nil {
			completed = true
			return nil, err
		}
		if err := e.SetLimits(limits); err != nil {
			completed = true
			return nil, err
		}
		status = e.Run()
		op.fuel = e.Fuel()
	}
}
func (op *operation) leaveCall() { op.depth-- }

func (op *operation) host(request *execute.HostCall, in *state.Instance) ([]value.Value, error) {
	switch host := request.Function.Host.(type) {
	case *state.ScalarLeaf:
		var a, b uint64
		if len(request.Args) > 0 {
			a = request.Args[0].Lo
		}
		if len(request.Args) > 1 {
			b = request.Args[1].Lo
		}
		v, err := host.Call(request.Function.Signature, a, b)
		if err != nil || len(request.Function.Signature.Results) == 0 {
			return nil, err
		}
		results := request.Args[:1]
		results[0] = v
		return results, nil
	case *state.ScalarAccess:
		var bits uint64
		if host.Write {
			bits = request.Args[0].Lo
		}
		bits, err := host.Access(bits)
		if err != nil || host.Write {
			return nil, err
		}
		results := request.Args[:1]
		results[0] = value.Value{Lo: bits}
		return results, nil
	case BorrowedScalarHostFunction:
		return op.hostBorrowedScalar(request, in, host)
	case ScalarHostFunction:
		return op.hostScalar(request, in, host)
	case BorrowedSuspendableScalarHostFunction:
		return op.hostSuspendableScalar(request, in, host)
	}
	s := op.store
	s.mu.Lock()
	args, err := s.encodeValuesLocked(request.Args, request.Function.Signature.Params)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	caller := op.newCaller(in)
	guard := caller.callerState
	panicked := true
	deactivated := false
	// Invalidate the capability and drain an in-flight capability operation
	// before touching the suspended continuation, including on host panic.
	defer func() {
		if panicked {
			op.cancel()
		}
		if !deactivated {
			guard.mu.Lock()
			guard.active = false
			guard.mu.Unlock()
		}
		for _, v := range args {
			v.Release()
		}
		for _, v := range guard.temporary {
			v.Release()
		}
	}()
	var results []Value
	var errResult error
	if host, ok := request.Function.Host.(SuspendableHostFunction); ok {
		var step HostResult
		step, errResult = host(caller, args)
		if step.Pending != nil && errResult == nil {
			errResult = wasm.ErrTrap
		}
		results = step.Values
	} else {
		results, errResult = request.Function.Host.(HostFunction)(caller, args)
	}
	err = errResult
	panicked = false

	if err != nil {
		return nil, op.hostError(err)
	}
	guard.mu.Lock()
	guard.active = false
	guard.mu.Unlock()
	deactivated = true
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decodeValuesLocked(results, request.Function.Signature.Results)
}

func (op *operation) hostBorrowedScalar(request *execute.HostCall, in *state.Instance, host BorrowedScalarHostFunction) ([]value.Value, error) {
	caller := op.newCaller(in)
	guard := caller.callerState
	panicked := true
	deactivated := false
	defer func() {
		if panicked || !deactivated || len(guard.temporary) != 0 {
			op.cleanupCaller(guard, panicked, deactivated)
		}
	}()
	signature := FunctionType(request.Function.Signature)
	stack := borrowedScalarStack(request.Args, signature)
	err := host(caller, stack)
	panicked = false
	if err != nil {
		return nil, op.hostError(err)
	}
	guard.mu.Lock()
	guard.active = false
	guard.mu.Unlock()
	deactivated = true
	return scalarResults(request.Args, stack, signature.Results), nil
}

func (op *operation) hostScalar(request *execute.HostCall, in *state.Instance, host ScalarHostFunction) ([]value.Value, error) {
	caller := op.newCaller(in)
	guard := caller.callerState
	panicked := true
	deactivated := false
	defer func() {
		if panicked || !deactivated || len(guard.temporary) != 0 {
			op.cleanupCaller(guard, panicked, deactivated)
		}
	}()
	signature := FunctionType(request.Function.Signature)
	stack := scalarStack(request.Args, signature)
	err := host(caller, stack)
	panicked = false
	if err != nil {
		return nil, op.hostError(err)
	}
	guard.mu.Lock()
	guard.active = false
	guard.mu.Unlock()
	deactivated = true
	return scalarResults(request.Args, stack, signature.Results), nil
}

func (op *operation) hostSuspendableScalar(request *execute.HostCall, in *state.Instance, host BorrowedSuspendableScalarHostFunction) ([]value.Value, error) {
	caller := op.newCaller(in)
	guard := caller.callerState
	panicked := true
	deactivated := false
	defer func() {
		if panicked || !deactivated || len(guard.temporary) != 0 {
			op.cleanupCaller(guard, panicked, deactivated)
		}
	}()
	signature := FunctionType(request.Function.Signature)
	stack := borrowedScalarStack(request.Args, signature)
	pending, err := host(caller, stack)
	if pending != nil && err == nil {
		err = wasm.ErrTrap
	}
	panicked = false
	if err != nil {
		return nil, op.hostError(err)
	}
	guard.mu.Lock()
	guard.active = false
	guard.mu.Unlock()
	deactivated = true
	return scalarResults(request.Args, stack, signature.Results), nil
}

func (op *operation) cleanupCaller(guard *callerState, panicked, deactivated bool) {
	if panicked {
		op.cancel()
	}
	if !deactivated {
		guard.mu.Lock()
		guard.active = false
		guard.mu.Unlock()
	}
	for _, v := range guard.temporary {
		v.Release()
	}
}

func (op *operation) hostError(err error) error {
	s := op.store
	var ex *Exception
	if errors.As(err, &ex) && ex != nil {
		s.mu.Lock()
		raw, e := s.rawLocked(ex.reference, wasm.ExnRef.NonNull())
		s.mu.Unlock()
		if e != nil {
			return e
		}
		return &state.Exception{Owner: s.state, Ref: raw.Lo}
	}
	return err
}
