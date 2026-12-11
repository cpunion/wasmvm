package vm

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

func afterCancel(ctx context.Context, fn func()) func() bool {
	if ctx == nil || ctx == context.Background() || ctx == context.TODO() {
		return nil
	}
	if w, ok := ctx.(interface{ AfterFunc(func()) func() bool }); ok {
		return w.AfterFunc(fn)
	}
	return context.AfterFunc(ctx, fn)
}

func noopStopFalse() bool { return false }

// An invocation context avoids eager context.WithCancel allocation until a Done
// channel or standard child is observed. It supports Go's afterFuncer fast path
// so internal and standard-library watchers avoid Done channel allocations and
// bridge goroutines. Each instance belongs to one operation and is never
// rebound once exposed, watched, or bound to a custom parent.
type operationContext struct {
	parent        context.Context
	canceled      atomic.Bool
	observed      atomic.Bool
	parentErr     atomic.Pointer[error]
	mu            sync.Mutex
	fired         bool
	parentWatched bool
	stopParent    func() bool
	slot0, slot1  func()
	extra         []*opCancelEntry
	once          sync.Once
	child         atomic.Pointer[operationCancellation]
	storage       operationCancellation
}

type opCancelEntry struct {
	fn func()
}

type operationCancellation struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (c *operationContext) standard() context.Context {
	child := c.child.Load()
	if child == nil {
		c.once.Do(func() {
			c.storage.ctx, c.storage.cancel = context.WithCancel(c.parent)
			c.child.Store(&c.storage)
		})
		child = c.child.Load()
	}
	// Publication precedes this check. Racing Cancel either finds the published
	// child or leaves the sticky bit for this path; neither can lose cancellation.
	if c.canceled.Load() {
		child.cancel()
	}
	return child.ctx
}

func (c *operationContext) fireWatchers(parentErr error) {
	c.mu.Lock()
	if c.fired {
		c.mu.Unlock()
		return
	}
	c.fired = true
	if parentErr != nil {
		err := parentErr
		c.parentErr.CompareAndSwap(nil, &err)
	}
	s0, s1, extra, stopParent := c.slot0, c.slot1, c.extra, c.stopParent
	c.slot0, c.slot1, c.extra, c.stopParent = nil, nil, nil, nil
	c.mu.Unlock()
	if stopParent != nil {
		stopParent()
	}
	if s0 != nil {
		go s0()
	}
	if s1 != nil {
		go s1()
	}
	for _, e := range extra {
		if e.fn != nil {
			go e.fn()
		}
	}
}

func (c *operationContext) onParentCancel() {
	err := c.parent.Err()
	if err == nil {
		err = context.Canceled
	}
	c.fireWatchers(err)
}

func (c *operationContext) cancel() {
	if c.parent != nil && c.parent != context.Background() && c.parent != context.TODO() {
		if perr := c.parent.Err(); perr != nil {
			err := perr
			c.parentErr.CompareAndSwap(nil, &err)
		}
	}
	c.canceled.Store(true)
	if child := c.child.Load(); child != nil {
		child.cancel()
	}
	c.fireWatchers(nil)
}

func (c *operationContext) AfterFunc(fn func()) func() bool {
	c.observed.Store(true)
	if fn == nil {
		return noopStopFalse
	}
	if c.Err() != nil {
		go fn()
		return noopStopFalse
	}
	c.mu.Lock()
	if c.fired || c.Err() != nil {
		c.mu.Unlock()
		go fn()
		return noopStopFalse
	}
	if !c.parentWatched && c.parent != nil && c.parent != context.Background() && c.parent != context.TODO() {
		c.parentWatched = true
		c.stopParent = afterCancel(c.parent, c.onParentCancel)
	}
	var slot *func()
	if c.slot0 == nil {
		slot = &c.slot0
	} else if c.slot1 == nil {
		slot = &c.slot1
	} else {
		entry := &opCancelEntry{fn: fn}
		c.extra = append(c.extra, entry)
		slot = &entry.fn
	}
	*slot = fn
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		if !c.fired && *slot != nil {
			*slot = nil
			c.mu.Unlock()
			return true
		}
		c.mu.Unlock()
		return false
	}
}

func (c *operationContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *operationContext) Done() <-chan struct{}       { return c.standard().Done() }
func (c *operationContext) Value(key any) any {
	c.observed.Store(true)
	if child := c.child.Load(); child != nil {
		return child.ctx.Value(key)
	}
	return c.parent.Value(key)
}
func (c *operationContext) Err() error {
	if perr := c.parentErr.Load(); perr != nil {
		return *perr
	}
	if c.canceled.Load() {
		// Complete channel publication before exposing an error to a waiter.
		if child := c.child.Load(); child != nil {
			child.cancel()
		}
		return context.Canceled
	}
	if c.parent != nil && c.parent != context.Background() && c.parent != context.TODO() {
		return c.parent.Err()
	}
	return nil
}

func (op *operation) cancelContext() {
	op.background.cancel()
}

func (op *operation) cancellationFlag() *atomic.Bool {
	if !op.parentCancelable {
		return &op.background.canceled
	}
	return nil
}

func (op *operation) publicContext() context.Context {
	op.exposed.Store(true)
	return &op.background
}
