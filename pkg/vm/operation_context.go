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

const (
	opStateCanceled uint32 = 1 << iota
	opStateObserved
)

// An invocation context avoids eager context.WithCancel allocation until a Done
// channel is observed. It implements Go's context.AfterFunc interface so both
// internal and standard-library watchers avoid Done channel allocations and
// bridge goroutines. Each instance belongs to one operation and is never
// rebound once exposed, observed, or bound to a custom parent.
type operationContext struct {
	parent        context.Context
	hasParent     bool
	state         atomic.Uint32
	canceled      atomic.Bool
	parentErr     atomic.Pointer[error]
	mu            sync.Mutex
	done          chan struct{}
	doneClosed    bool
	fired         bool
	parentWatched bool
	stopParent    func() bool
	slot0, slot1  func()
	extra         []*opCancelEntry
}

type opCancelEntry struct {
	fn func()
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
	c.state.Or(opStateCanceled)
	c.canceled.Store(true)
	if c.done != nil && !c.doneClosed {
		close(c.done)
		c.doneClosed = true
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
	if c.hasParent {
		if perr := c.parent.Err(); perr != nil {
			err := perr
			c.parentErr.CompareAndSwap(nil, &err)
		}
	}
	prev := c.state.Or(opStateCanceled)
	c.canceled.Store(true)
	if !c.hasParent && prev&opStateObserved == 0 {
		return
	}
	c.fireWatchers(nil)
}

func (c *operationContext) AfterFunc(fn func()) func() bool {
	prev := c.state.Or(opStateObserved)
	if fn == nil {
		return noopStopFalse
	}
	if prev&opStateCanceled != 0 || c.hasParent && c.parent.Err() != nil {
		go fn()
		return noopStopFalse
	}
	c.mu.Lock()
	if c.fired || c.state.Load()&opStateCanceled != 0 {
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

func (c *operationContext) Deadline() (time.Time, bool) {
	if c.hasParent {
		return c.parent.Deadline()
	}
	return time.Time{}, false
}

func (c *operationContext) Done() <-chan struct{} {
	prev := c.state.Or(opStateObserved)
	c.mu.Lock()
	ch := c.done
	if ch == nil {
		ch = make(chan struct{})
		if c.fired || prev&opStateCanceled != 0 {
			close(ch)
			c.doneClosed = true
		} else if !c.parentWatched && c.parent != nil && c.parent != context.Background() && c.parent != context.TODO() {
			if perr := c.parent.Err(); perr != nil {
				err := perr
				c.parentErr.CompareAndSwap(nil, &err)
				c.fired = true
				c.state.Or(opStateCanceled)
				c.canceled.Store(true)
				close(ch)
				c.doneClosed = true
			} else {
				c.parentWatched = true
				c.stopParent = afterCancel(c.parent, c.onParentCancel)
			}
		}
		c.done = ch
	}
	c.mu.Unlock()
	return ch
}

func (c *operationContext) Value(key any) any {
	c.state.Or(opStateObserved)
	if c.hasParent {
		return c.parent.Value(key)
	}
	return nil
}

func (c *operationContext) Err() error {
	if c.state.Load()&opStateCanceled != 0 {
		if perr := c.parentErr.Load(); perr != nil {
			return *perr
		}
		return context.Canceled
	}
	if c.hasParent {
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
