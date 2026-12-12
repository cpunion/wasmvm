package component

import (
	"context"
	"github.com/cpunion/wasmvm/internal/component/canonical"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Both immediate and delayed host functions share argument/result ownership.
type hostCall struct {
	function      *Function
	codec         canonical.Codec
	args          []Value
	inlineCreated [3]*Resource
	inlineReads   [1]*pendingHostRead
	created       []*Resource
	reads         []*pendingHostRead
	baseCtx       context.Context
	ctx           context.Context
	callCtx       *hostCallContext
	canceled      bool
	completion    *HostCompletion
	closed        bool
	prompt        bool
	values, bytes uint64
}

type resourceHostCall struct {
	hostCall
	resources resourceCodec
}

// Non-nil storage is zeroed, private synchronous canonical storage. It cannot
// belong to a pending task or escape through a public callback capability.
func (in *Instance) newHostCall(core *vm.Caller, f *Function, n *namespace, storage *resourceHostCall) *hostCall {
	var h *hostCall
	if storage != nil {
		h = &storage.hostCall
	}
	if n != nil && (len(n.resources) != 0 || n.handles != nil) {
		if storage == nil {
			storage = &resourceHostCall{}
			h = &storage.hostCall
		}
		storage.resources.in, storage.resources.n, storage.resources.core = in, n, core
		h.codec.Resources = &storage.resources
	} else if h == nil {
		h = &hostCall{}
	}
	h.function = f
	in.configureCodec(&h.codec, core, n, nil, true)
	return h
}

func (f *Function) hostCall(core *vm.Caller, args []Value) (h *hostCall, err error) {
	return f.hostParameters(core, args, false, nil)
}

// Only the canonical lower's normalized invocation-owned arguments may be
// borrowed. Public Function.Call and pending calls keep owned snapshots.
func (f *Function) hostParameters(core *vm.Caller, args []Value, borrowed bool, storage *resourceHostCall) (h *hostCall, err error) {
	h = f.instance.newHostCall(core, f, f.scope, storage)
	if len(args) != len(f.typ.Parameters) {
		return h, vm.ErrType
	}
	complete := false
	defer func() {
		h.account()
		if !complete {
			err = h.finish(core, false, err)
		}
	}()
	h.limit()
	if borrowed {
		h.args = args
	} else if len(args) == 0 {
		h.args = nil
	} else {
		h.args = make([]Value, len(args))
	}
	plans := f.valuePlans()
	for i := range f.typ.Parameters {
		if borrowed {
			err = plans.parameters[i].RetainBorrowed(&h.codec, args[i])
		} else {
			h.args[i], err = plans.parameters[i].Clone(&h.codec, args[i])
		}
		if err != nil {
			return h, err
		}
	}
	if h.codec.Resources != nil && plans.paramsAffine {
		if err = h.codec.AcceptParameters(f.typ.Parameters, h.args); err != nil {
			return h, err
		}
	}
	complete = true
	return h, nil
}
func (h *hostCall) caller(core *vm.Caller) *Caller {
	return newCallbackCallerForHost(core, h.function.instance, h.function, h.prompt, h)
}
func (h *hostCall) expire(c *Caller) {
	c.mu.Lock()
	c.active = false
	c.function = nil
	c.owner = nil
	c.mu.Unlock()
}
func (h *hostCall) invoke(core *vm.Caller, fn func(*Caller) (*Value, error)) (*Value, error) {
	c := h.caller(core)
	defer h.expire(c)
	return fn(c)
}
func (h *hostCall) invokeRead(core *vm.Caller, r *pendingHostRead) (*Value, error) {
	c := h.caller(core)
	defer h.expire(c)
	return r.complete(c)
}
func (h *hostCall) invokeReadCompletion(core *vm.Caller, r *ReadCompletion) (*Value, error) {
	c := h.caller(core)
	defer h.expire(c)
	return r.complete(c)
}
func (h *hostCall) invokeDone(core *vm.Caller, done func(*Caller, bool) error, cancelled bool) error {
	c := h.caller(core)
	defer h.expire(c)
	return done(c, cancelled)
}
func (h *hostCall) ensureContext() context.Context {
	if h.callCtx == nil {
		c := newHostCallContext(h.baseCtx)
		if h.canceled {
			c.markCanceled()
		}
		h.callCtx = c
		h.ctx = c
	}
	return h.ctx
}
func (h *hostCall) cancelOnly() {
	h.canceled = true
	if h.callCtx != nil {
		h.callCtx.cancel()
	}
}
func (h *hostCall) cancelHost() {
	h.canceled = true
	if h.callCtx != nil {
		h.callCtx.cancel()
	}
	if h.completion != nil && h.completion.cancelWithHost {
		_ = h.completion.Cancelled()
	}
	for _, r := range h.reads {
		r.resolve()
	}
}
func (h *hostCall) startWith(core *vm.Caller, fn func(*Caller) (*HostCompletion, error)) (*HostCompletion, error) {
	c := h.caller(core)
	c.ctx = h.ctx
	c.taskCtx = true
	defer h.expire(c)
	return fn(c)
}
func (h *hostCall) start(core *vm.Caller) (p *HostCompletion, err error) {
	c := h.caller(core)
	c.ctx = h.ctx
	c.taskCtx = true
	defer h.expire(c)
	return h.function.asyncHost(c, h.args)
}
func (h *hostCall) accept(result *Value) (*Value, error) {
	var accepted Value
	if err := h.acceptInto(result, &accepted); err != nil || result == nil {
		return nil, err
	}
	return &accepted, nil
}

func (h *hostCall) acceptInto(result, accepted *Value) error {
	return h.acceptIntoScratch(result, accepted, nil)
}

func (h *hostCall) acceptIntoScratch(result, accepted *Value, scratch *[]Value) error {
	h.limit()
	if (result == nil) != (h.function.typ.Result == nil) {
		h.account()
		return vm.ErrType
	}
	if result == nil {
		h.account()
		return nil
	}
	plans := h.function.valuePlans()
	v, err := plans.result.CloneScratch(&h.codec, *result, scratch)
	if err != nil {
		h.account()
		return err
	}
	*accepted = v
	if h.codec.Resources != nil && plans.resultAffine {
		err = h.codec.AcceptResult(h.function.typ.Result, accepted)
	}
	h.account()
	return err
}
func (h *hostCall) acceptByteSlice(count uint64) error {
	h.limit()
	if h.function.typ.Result == nil {
		h.account()
		return vm.ErrType
	}
	err := h.codec.ReserveByteBuffer(h.function.typ.Result, count)
	h.account()
	return err
}
func (h *hostCall) releaseAccounting() {
	in := h.function.instance
	in.heldValues -= h.values
	in.heldBytes -= h.bytes
	h.values, h.bytes = 0, 0
}

func (s *resourceHostCall) reset() {
	h := &s.hostCall
	h.function = nil
	h.codec.Reset()
	h.args = nil
	if h.created != nil {
		if len(h.created) <= len(h.inlineCreated) {
			clear(h.created)
		} else {
			clear(h.inlineCreated[:])
		}
		h.created = nil
	}
	if h.reads != nil {
		if len(h.reads) <= len(h.inlineReads) {
			clear(h.reads)
		} else {
			clear(h.inlineReads[:])
		}
		h.reads = nil
	}
	h.baseCtx, h.ctx, h.callCtx = nil, nil, nil
	h.canceled = false
	h.completion = nil
	h.closed = false
	h.prompt = false
	h.values, h.bytes = 0, 0
	if s.resources.in != nil {
		s.resources.reset()
	}
}

func (h *hostCall) finish(core *vm.Caller, complete bool, err error) error {
	if h.closed {
		return err
	}
	if complete && err == nil && len(h.reads) == 0 && h.completion == nil {
		if r, ok := h.codec.Resources.(*resourceCodec); h.codec.Resources == nil || ok {
			h.closed = true
			h.cancelOnly()
			created := h.created
			h.created = nil
			h.args = nil
			for _, ref := range created {
				h.function.instance.publishReference(ref)
			}
			if created != nil {
				if len(created) <= len(h.inlineCreated) {
					clear(created)
				} else {
					clear(h.inlineCreated[:])
				}
			}
			if r != nil {
				bindResourceCaller(&h.codec, core)
				ended, done := r.finishSuccess()
				if !done {
					return h.finishRollbackAfterSuccess(r, ended)
				}
			}
			h.releaseAccounting()
			return nil
		}
	}
	return h.finishSlow(core, complete, err)
}
func (h *hostCall) finishRollbackAfterSuccess(r *resourceCodec, err error) error {
	defer h.releaseAccounting()
	guard := cleanupGuard{}
	err = guard.finishResourceRollback(r, err)
	guard.finish()
	return err
}
func (h *hostCall) finishSlow(core *vm.Caller, complete bool, err error) error {
	h.closed = true
	defer h.releaseAccounting()
	h.cancelOnly()

	created := h.created
	h.created = nil
	h.args = nil
	reads := h.reads
	h.reads = nil
	guard := cleanupGuard{}
	for _, read := range reads {
		guard.run(func() { read.abort(core) })
	}
	if reads != nil {
		if len(reads) <= len(h.inlineReads) {
			clear(reads)
		} else {
			clear(h.inlineReads[:])
		}
	}
	if h.completion != nil {
		guard.run(h.completion.close)
	}
	if guard.panicked != nil {
		complete = false
		if err == nil {
			err = wasm.ErrTrap
		}
	}

	if !complete {
		for _, ref := range created {
			guard.run(func() { h.function.instance.cleanupResource(core, ref) })
		}
	} else {
		for _, ref := range created {
			h.function.instance.publishReference(ref)
		}
	}
	if created != nil {
		if len(created) <= len(h.inlineCreated) {
			clear(created)
		} else {
			clear(h.inlineCreated[:])
		}
	}
	bindResourceCaller(&h.codec, core)
	err = guard.finishCodec(&h.codec, complete, err)
	guard.finish()
	return err
}

func (h *hostCall) limit() {
	in := h.function.instance
	v, b := h.codec.Usage()
	h.codec.MaxValues = v + in.config.MaxValues - in.heldValues
	h.codec.Transfer.MaxBytes = b + in.config.MaxBytes - in.heldBytes
}
func (h *hostCall) account() {
	if h.closed {
		return
	}
	in := h.function.instance
	v, b := h.codec.Usage()
	in.heldValues += v - h.values
	in.heldBytes += b - h.bytes
	h.values, h.bytes = v, b
}

func (h *hostCall) finishDeferred(core *vm.Caller, complete *bool, err *error) {
	p := recover()
	if p == nil && *complete && *err == nil && len(h.reads) == 0 && h.completion == nil {
		*err = h.finish(core, true, nil)
		return
	}
	guard := cleanupGuard{panicked: p}
	guard.run(func() { *err = h.finish(core, *complete, *err) })
	guard.finish()
}
