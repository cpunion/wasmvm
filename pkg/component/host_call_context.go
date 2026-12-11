package component

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hostCtxCanceled uint32 = 1 << iota
	hostCtxObserved
)

func noopHostStopFalse() bool { return false }

type hostCancelEntry struct {
	fn func()
}

// hostCallContext derives a per-host-call cancelable context lazily without
// allocating a stdlib cancelCtx, Done channel, or parent AfterFunc registration
// unless Done or AfterFunc is actually observed. It implements Go's
// context.AfterFunc interface so standard-library children avoid bridge
// goroutines.
type hostCallContext struct {
	parent        context.Context
	hasParent     bool
	state         atomic.Uint32
	parentErr     atomic.Pointer[error]
	mu            sync.Mutex
	done          chan struct{}
	doneClosed    bool
	fired         bool
	parentWatched bool
	stopParent    func() bool
	slot0, slot1  func()
	extra         []*hostCancelEntry
}

func newHostCallContext(parent context.Context) *hostCallContext {
	if parent == nil {
		parent = context.Background()
	}
	hasParent := parent != context.Background() && parent != context.TODO()
	return &hostCallContext{parent: parent, hasParent: hasParent}
}

func (c *hostCallContext) fireWatchers(parentErr error) {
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
	c.state.Or(hostCtxCanceled)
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

func (c *hostCallContext) markCanceled() {
	if c.hasParent {
		if perr := c.parent.Err(); perr != nil {
			err := perr
			c.parentErr.CompareAndSwap(nil, &err)
		}
	}
	c.state.Or(hostCtxCanceled)
}

func (c *hostCallContext) onParentCancel() {
	err := c.parent.Err()
	if err == nil {
		err = context.Canceled
	}
	c.fireWatchers(err)
}

func (c *hostCallContext) cancel() {
	if c.hasParent {
		if perr := c.parent.Err(); perr != nil {
			err := perr
			c.parentErr.CompareAndSwap(nil, &err)
		}
	}
	prev := c.state.Or(hostCtxCanceled)
	if prev&hostCtxObserved == 0 {
		return
	}
	c.fireWatchers(nil)
}

func (c *hostCallContext) Deadline() (time.Time, bool) {
	if c.hasParent {
		return c.parent.Deadline()
	}
	return time.Time{}, false
}

func (c *hostCallContext) Value(key any) any {
	if c.hasParent {
		return c.parent.Value(key)
	}
	return nil
}

func (c *hostCallContext) Err() error {
	if c.state.Load()&hostCtxCanceled != 0 {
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

func (c *hostCallContext) Done() <-chan struct{} {
	prev := c.state.Or(hostCtxObserved)
	c.mu.Lock()
	ch := c.done
	if ch == nil {
		ch = make(chan struct{})
		if c.fired || prev&hostCtxCanceled != 0 {
			close(ch)
			c.doneClosed = true
		} else if !c.parentWatched && c.hasParent {
			if perr := c.parent.Err(); perr != nil {
				err := perr
				c.parentErr.CompareAndSwap(nil, &err)
				c.fired = true
				c.state.Or(hostCtxCanceled)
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

func (c *hostCallContext) AfterFunc(fn func()) func() bool {
	prev := c.state.Or(hostCtxObserved)
	if fn == nil {
		return noopHostStopFalse
	}
	if prev&hostCtxCanceled != 0 || c.hasParent && c.parent.Err() != nil {
		go fn()
		return noopHostStopFalse
	}
	c.mu.Lock()
	if c.fired || c.state.Load()&hostCtxCanceled != 0 {
		c.mu.Unlock()
		go fn()
		return noopHostStopFalse
	}
	if !c.parentWatched && c.hasParent {
		c.parentWatched = true
		c.stopParent = afterCancel(c.parent, c.onParentCancel)
	}
	var slot *func()
	if c.slot0 == nil {
		slot = &c.slot0
	} else if c.slot1 == nil {
		slot = &c.slot1
	} else {
		entry := &hostCancelEntry{fn: fn}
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
