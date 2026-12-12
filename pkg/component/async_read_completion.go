package component

import (
	"context"
	"github.com/cpunion/wasmvm/internal/component/canonical"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// AwaitRead starts a native endpoint read without retaining the callback stack.
// The returned completion invokes consume with a fresh Caller when the read or
// operation context completes. consume owns the returned payload. The caller
// must keep the endpoint alive until completion, for example with AsyncWork.Owned.
func (c *Caller) AwaitRead(ctx context.Context, ref *Resource, limit uint32, consume func(*Caller, ReadResult, error) (*Value, error)) (*HostCompletion, error) {
	return c.awaitRead(ctx, ref, limit, nil, nil, false, consume)
}

// AwaitReadChecked validates each byte batch before acknowledging its writer.
// A rejected batch closes the reader without consuming those bytes; consume
// receives the validation error. check must be prompt and must not enter the VM.
func (c *Caller) AwaitReadChecked(ctx context.Context, ref *Resource, limit uint32, check func(ReadResult) error, consume func(*Caller, ReadResult, error) (*Value, error)) (*HostCompletion, error) {
	if check == nil {
		return nil, vm.ErrType
	}
	return c.awaitRead(ctx, ref, limit, check, nil, false, consume)
}

// StreamCloseWatch detaches an installed peer-close callback from a readable stream.
type StreamCloseWatch struct {
	end *asyncEnd
}

// Clear removes the peer-close callback if it has not already fired.
func (w *StreamCloseWatch) Clear() {
	if w.end != nil {
		w.end.onPeerClose = nil
		w.end = nil
	}
}

// WatchStreamClosed observes when a readable stream's writable peer detaches
// without starting a second read or allocating an extra buffer. Must be called
// on the Store thread; fn runs synchronously on the Store thread upon peer drop.
func (c *Caller) WatchStreamClosed(ref *Resource, fn func()) (bool, StreamCloseWatch, error) {
	if err := c.enter(); err != nil {
		return false, StreamCloseWatch{}, err
	}
	defer c.mu.Unlock()
	e, err := c.instance.readable(ref)
	if err != nil {
		return false, StreamCloseWatch{}, err
	}
	if e.other == nil {
		return true, StreamCloseWatch{}, nil
	}
	e.onPeerClose = fn
	return false, StreamCloseWatch{end: e}, nil
}

// AwaitReadInto starts a native stream<u8> read into caller-supplied storage
// without retaining the callback stack. destination receives the cumulative
// batch size after source bounds and copy budgets are checked, and must
// preserve any prefix written by earlier chunks in the same read. Returning an
// error from destination rejects the batch before acknowledging its writer,
// closing the reader and passing that error to consume; returning a short slice
// fails with vm.ErrType. destination must be prompt and must not enter the VM.
func (c *Caller) AwaitReadInto(ctx context.Context, ref *Resource, limit uint32, destination ByteDestination, consume func(*Caller, ReadResult, error) (*Value, error)) (*HostCompletion, error) {
	if destination == nil {
		return nil, vm.ErrType
	}
	return c.awaitRead(ctx, ref, limit, nil, destination, true, consume)
}
func (c *Caller) awaitRead(ctx context.Context, ref *Resource, limit uint32, check func(ReadResult) error, into ByteDestination, rejectIntoError bool, consume func(*Caller, ReadResult, error) (*Value, error)) (*HostCompletion, error) {
	if err := c.enter(); err != nil {
		return nil, err
	}
	defer c.mu.Unlock()
	if consume == nil {
		return nil, vm.ErrType
	}
	var parent context.Context
	var parentHost *hostCall
	if c.ctx != nil {
		parent = c.ctx
	} else if c.taskCtx && c.owner != nil {
		parent = c.owner.baseCtx
		parentHost = c.owner
	} else {
		parent = c.core.Context()
	}
	if ctx == nil {
		ctx = parent
	}
	in := c.instance
	e, err := in.readable(ref)
	if err != nil {
		return nil, err
	}
	if (check != nil || into != nil) && (e.typ.Kind != KindStream || e.typ.Element == nil || e.typ.Element.Kind != KindU8) {
		return nil, vm.ErrType
	}
	if e.state != endIdle || limit >= 1<<28 || e.typ.Kind == KindFuture && limit != 1 {
		return nil, wasm.ErrTrap
	}
	batch, err := in.bufferType(e.typ.Element)
	if err != nil {
		return nil, err
	}
	state := in.hostReads.new(in, e, ctx, parent, parentHost, consume)
	b := in.initHostReadBuffer(&state.storage, e, batch, limit, check, into, rejectIntoError)
	state.buffer = b
	e.waitable.syncWaiter = true
	e.waitable.hostRead = state
	if err = e.copy(c.core, b); err != nil {
		state.abort(c.core)
		return nil, err
	}
	c.addRead(state)
	if e.waitable.pending || parentHost != nil && parentHost.canceled {
		// The resolver checks both cancellation scopes before accepting this
		// already available event. No cancellation watcher is needed to wake it.
		state.resolve()
		return &state.completion, nil
	}
	fn := state.resolve
	state.stopOperation = afterCancel(ctx, fn)
	if parent != ctx {
		state.stopParent = afterCancel(parent, fn)
	}
	return &state.completion, nil
}

// AwaitSourceRead forwards an owned readable endpoint through an AsyncSource
// without retaining a callback stack. transform runs with a fresh Caller and
// owns the read payload, under the same rules as AwaitRead's consume callback.
func (c *Caller) AwaitSourceRead(ctx context.Context, ref *Resource, limit uint32, transform func(*Caller, ReadResult, error) (ReadResult, error)) (*ReadCompletion, error) {
	if transform == nil {
		return nil, vm.ErrType
	}
	result := &ReadCompletion{}
	completion, err := c.AwaitRead(ctx, ref, limit, func(fresh *Caller, value ReadResult, failed error) (*Value, error) {
		value, failed = transform(fresh, value, failed)
		if failed != nil {
			releaseByteLease(value.Lease)
			return nil, failed
		}
		return result.encode(value)
	})
	if err != nil {
		return nil, err
	}
	result.completion = completion
	return result, nil
}

func afterCancel(ctx context.Context, fn func()) func() bool {
	if ctx == nil || ctx == context.Background() || ctx == context.TODO() {
		return nil
	}
	if w, ok := ctx.(interface{ AfterFunc(func()) func() bool }); ok {
		return w.AfterFunc(fn)
	}
	return context.AfterFunc(ctx, fn)
}

type hostReadAllocator struct {
	block *[16]pendingHostRead
	next  uint8
}

func (a *hostReadAllocator) new(in *Instance, end *asyncEnd, ctx, parent context.Context, parentHost *hostCall, consume func(*Caller, ReadResult, error) (*Value, error)) *pendingHostRead {
	var state *pendingHostRead
	if a.block == nil && a.next == 0 {
		a.next = 16
		state = &pendingHostRead{}
	} else {
		if a.block == nil || a.next == uint8(len(a.block)) {
			a.block = new([16]pendingHostRead)
			a.next = 0
		}
		state = &a.block[a.next]
		a.next++
	}
	state.in = in
	state.end = end
	state.ctx = ctx
	state.parent = parent
	state.parentHost = parentHost
	state.consume = consume
	return state
}

func (a *hostReadAllocator) clear() { a.block, a.next = nil, 0 }

type pendingHostRead struct {
	in            *Instance
	end           *asyncEnd
	buffer        *guestBuffer
	storage       hostReadBuffer
	completion    HostCompletion
	ctx, parent   context.Context
	parentHost    *hostCall
	consume       func(*Caller, ReadResult, error) (*Value, error)
	finished      bool
	stopOperation func() bool
	stopParent    func() bool
}

func (r *pendingHostRead) resolve() {
	_ = r.completion.resolveRead(r)
}

func (r *pendingHostRead) complete(fresh *Caller) (*Value, error) {
	failed := r.ctx.Err()
	if failed == nil && r.parentHost != nil && r.parentHost.canceled {
		failed = context.Canceled
	}
	if failed == nil {
		failed = r.parent.Err()
	}
	if failed == nil {
		failed = fresh.Context().Err()
	}
	result, err := r.take(fresh.core, failed)
	if err == nil {
		canonical.VisitReferences(r.buffer.batch, &r.buffer.data, func(ref *Resource) { fresh.addCreated(ref) })
	}
	return r.consume(fresh, result, err)
}

func (r *pendingHostRead) detach() {
	r.finished = true
	r.end.waitable.syncWaiter = false
	r.end.waitable.hostRead = nil
	if r.stopOperation != nil {
		r.stopOperation()
		r.stopOperation = nil
	}
	if r.stopParent != nil {
		r.stopParent()
		r.stopParent = nil
	}
}
func (r *pendingHostRead) take(c *vm.Caller, failed error) (ReadResult, error) {
	if r.finished {
		return ReadResult{}, wasm.ErrClosed
	}
	if failed != nil {
		r.abort(c)
		return ReadResult{}, failed
	}
	if !r.end.waitable.pending {
		return ReadResult{}, wasm.ErrTrap
	}
	event, err := r.end.waitable.poll(c)
	if err != nil {
		r.abort(c)
		return ReadResult{}, err
	}
	r.detach()
	b := r.buffer
	if b.rejected != nil {
		return ReadResult{}, b.rejected
	}
	return ReadResult{Values: b.data.Elements, Bytes: b.data.Text, Count: b.progress, Closed: r.end.typ.Kind == KindFuture || event[2]&15 == 1}, nil
}
func (r *pendingHostRead) abort(c *vm.Caller) {
	if r.finished {
		return
	}
	r.detach()
	e, b := r.end, r.buffer
	guard := cleanupGuard{}
	if job := e.sourceJob; job != nil {
		guard.run(func() { job.finish(c, wasm.ErrTrap) })
	}
	if e.waitable.pending {
		guard.run(func() { e.waitable.poll(c) })
	} else if e.state != endDone {
		e.state = endIdle
	}
	e.buffer = nil
	canonical.VisitReferences(b.batch, &b.data, func(ref *Resource) { guard.run(func() { r.in.cleanupResource(c, ref) }) })
	guard.finish()
}
