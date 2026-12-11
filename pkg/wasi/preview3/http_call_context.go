//go:build linux || darwin

package preview3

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

func noopStop() bool      { return true }
func noopStopFalse() bool { return false }

// httpCallTimer wraps a reusable time.Timer. It is returned to HTTP.freeTimers
// only when timer.Stop() succeeds, guaranteeing fire() cannot race with reuse.
type httpCallTimer struct {
	mu     sync.Mutex
	timer  *time.Timer
	target *httpCallContext
}

func (t *httpCallTimer) arm(target *httpCallContext, d time.Duration) {
	t.mu.Lock()
	t.target = target
	if t.timer == nil {
		t.timer = time.AfterFunc(d, t.fire)
	} else {
		t.timer.Reset(d)
	}
	t.mu.Unlock()
}

func (t *httpCallTimer) stop() bool {
	stopped := t.timer.Stop()
	t.mu.Lock()
	t.target = nil
	t.mu.Unlock()
	return stopped
}

func (t *httpCallTimer) fire() {
	t.mu.Lock()
	target := t.target
	t.target = nil
	t.mu.Unlock()
	if target != nil {
		target.cancel(context.DeadlineExceeded)
	}
}

type callCancelEntry struct {
	fn func()
}

// httpCallContext implements a per-call timeout and owner-shutdown context
// without eager context.WithTimeout / Done-channel allocations. Slots are
// allocated consume-once so retained contexts never revive after finish.
type httpCallContext struct {
	owner        *HTTP
	parent       context.Context
	deadline     time.Time
	err          atomic.Pointer[error]
	mu           sync.Mutex
	done         chan struct{}
	timer        *httpCallTimer
	parentStop   func() bool
	slot0, slot1 func()
	extra        []*callCancelEntry
	prevCall     *httpCallContext
	nextCall     *httpCallContext
	linked       bool
}

func (p *HTTP) allocCallContextLocked() *httpCallContext {
	if p.callCtxBlock == nil || p.callCtxNext == uint8(len(p.callCtxBlock)) {
		p.callCtxBlock = new([16]httpCallContext)
		p.callCtxNext = 0
	}
	c := &p.callCtxBlock[p.callCtxNext]
	p.callCtxNext++
	return c
}

func (p *HTTP) takeCallTimerLocked() *httpCallTimer {
	if n := len(p.freeTimers); n != 0 {
		t := p.freeTimers[n-1]
		p.freeTimers[n-1] = nil
		p.freeTimers = p.freeTimers[:n-1]
		return t
	}
	return &httpCallTimer{}
}

func (p *HTTP) startCallCtx(ctx context.Context) *httpCallContext {
	timeout := p.config.Timeout
	deadline := time.Now().Add(timeout)
	customParent := ctx != nil && ctx != context.Background() && ctx != context.TODO()
	if customParent {
		if pd, ok := ctx.Deadline(); ok && pd.Before(deadline) {
			deadline = pd
			timeout = max(0, time.Until(deadline))
		}
	}
	p.mu.Lock()
	c := p.allocCallContextLocked()
	c.owner = p
	c.deadline = deadline
	if customParent {
		c.parent = ctx
	}
	if p.closed {
		p.mu.Unlock()
		c.cancel(context.Canceled)
		return c
	}
	c.nextCall = p.activeCalls
	if p.activeCalls != nil {
		p.activeCalls.prevCall = c
	}
	p.activeCalls = c
	c.linked = true
	timer := p.takeCallTimerLocked()
	c.mu.Lock()
	c.timer = timer
	timer.arm(c, timeout)
	c.mu.Unlock()
	p.mu.Unlock()
	if customParent {
		stop := afterCancel(ctx, c.onParentCancel)
		c.mu.Lock()
		if c.err.Load() != nil {
			c.mu.Unlock()
			if stop != nil {
				stop()
			}
		} else {
			c.parentStop = stop
			c.mu.Unlock()
		}
	}
	return c
}

func (p *HTTP) startCallContext(ctx context.Context) (context.Context, context.CancelFunc, func() bool) {
	c := p.startCallCtx(ctx)
	return c, c.finish, noopStop
}

func (c *httpCallContext) onParentCancel() {
	err := c.parent.Err()
	if err == nil {
		err = context.Canceled
	}
	c.cancel(err)
}

func (c *httpCallContext) cancel(err error) {
	if err == nil {
		err = context.Canceled
	}
	c.mu.Lock()
	if c.err.Load() != nil {
		c.mu.Unlock()
		return
	}
	copied := err
	c.err.Store(&copied)
	if c.done != nil {
		close(c.done)
	}
	timer, parentStop := c.timer, c.parentStop
	c.timer, c.parentStop = nil, nil
	s0, s1, extra := c.slot0, c.slot1, c.extra
	c.slot0, c.slot1, c.extra = nil, nil, nil
	c.mu.Unlock()
	if timer != nil && timer.stop() {
		p := c.owner
		p.mu.Lock()
		if !p.closed && len(p.freeTimers) < 8 {
			p.freeTimers = append(p.freeTimers, timer)
		}
		p.mu.Unlock()
	}
	if parentStop != nil {
		parentStop()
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

func (c *httpCallContext) finish() {
	c.cancel(context.Canceled)
	p := c.owner
	if p == nil {
		return
	}
	p.mu.Lock()
	if c.linked {
		if c.prevCall != nil {
			c.prevCall.nextCall = c.nextCall
		} else {
			p.activeCalls = c.nextCall
		}
		if c.nextCall != nil {
			c.nextCall.prevCall = c.prevCall
		}
		c.prevCall, c.nextCall = nil, nil
		c.linked = false
	}
	p.mu.Unlock()
}

func (c *httpCallContext) Deadline() (time.Time, bool) { return c.deadline, true }

func (c *httpCallContext) Done() <-chan struct{} {
	c.mu.Lock()
	ch := c.done
	if ch == nil {
		ch = make(chan struct{})
		if c.err.Load() != nil {
			close(ch)
		}
		c.done = ch
	}
	c.mu.Unlock()
	return ch
}

func (c *httpCallContext) Err() error {
	if err := c.err.Load(); err != nil {
		return *err
	}
	if c.parent != nil {
		return c.parent.Err()
	}
	return nil
}

func (c *httpCallContext) Value(key any) any {
	if c.parent != nil {
		return c.parent.Value(key)
	}
	return nil
}

func (c *httpCallContext) AfterFunc(fn func()) func() bool {
	if fn == nil {
		return noopStopFalse
	}
	if c.err.Load() != nil {
		go fn()
		return noopStopFalse
	}
	c.mu.Lock()
	if c.err.Load() != nil {
		c.mu.Unlock()
		go fn()
		return noopStopFalse
	}
	var slot *func()
	if c.slot0 == nil {
		slot = &c.slot0
	} else if c.slot1 == nil {
		slot = &c.slot1
	} else {
		entry := &callCancelEntry{fn: fn}
		c.extra = append(c.extra, entry)
		slot = &entry.fn
	}
	*slot = fn
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		if c.err.Load() == nil && *slot != nil {
			*slot = nil
			c.mu.Unlock()
			return true
		}
		c.mu.Unlock()
		return false
	}
}
