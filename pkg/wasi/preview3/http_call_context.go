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

func noopStopFalse() bool { return false }

// httpCallTimer wraps a reusable time.Timer. It is returned to HTTP.freeTimers
// only when timer.Stop() succeeds, guaranteeing fire() cannot race with reuse.
type httpCallTimer struct {
	timer  *time.Timer
	target atomic.Pointer[httpCallContext]
}

func (t *httpCallTimer) fire() {
	if target := t.target.Swap(nil); target != nil {
		target.cancel(context.DeadlineExceeded)
	}
}

type callCancelEntry struct {
	fn func()
}

type httpCancelToken struct {
	ctx   *httpCallContext
	slot  int8
	entry *callCancelEntry
}

func (t httpCancelToken) stop() bool {
	if t.ctx == nil {
		return false
	}
	c := t.ctx
	c.mu.Lock()
	var stopped bool
	if c.err.Load() == nil {
		if t.entry != nil {
			if t.entry.fn != nil {
				t.entry.fn = nil
				stopped = true
			}
		} else if t.slot >= 0 && int(t.slot) < len(c.slots) && c.slots[t.slot] != nil {
			c.slots[t.slot] = nil
			stopped = true
		}
	}
	c.mu.Unlock()
	return stopped
}

// httpCallContext implements a per-call timeout and owner-shutdown context
// without eager context.WithTimeout / Done-channel allocations. Slots are
// allocated consume-once so retained contexts never revive after finish.
type httpCallContext struct {
	owner      *HTTP
	parent     context.Context
	deadline   time.Time
	err        atomic.Pointer[error]
	mu         sync.Mutex
	done       chan struct{}
	timer      *httpCallTimer
	parentStop func() bool
	slots      [4]func()
	extra      []*callCancelEntry
	prevCall   *httpCallContext
	nextCall   *httpCallContext
	linked     bool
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
	c.timer = timer
	timer.target.Store(c)
	if timer.timer == nil {
		timer.timer = time.AfterFunc(timeout, timer.fire)
	} else {
		timer.timer.Reset(timeout)
	}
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

func (c *httpCallContext) onParentCancel() {
	err := c.parent.Err()
	if err == nil {
		err = context.Canceled
	}
	c.cancel(err)
}

func (c *httpCallContext) cancel(err error) {
	c.cancelAndUnlink(err, false)
}

func (c *httpCallContext) finish() {
	c.cancelAndUnlink(context.Canceled, true)
}

func (c *httpCallContext) cancelAndUnlink(err error, unlink bool) {
	if err == nil {
		err = context.Canceled
	}
	c.mu.Lock()
	var timer *httpCallTimer
	var parentStop func() bool
	var slots [4]func()
	var extra []*callCancelEntry
	if c.err.Load() == nil {
		copied := err
		c.err.Store(&copied)
		if c.done != nil {
			close(c.done)
		}
		timer, parentStop = c.timer, c.parentStop
		c.timer, c.parentStop = nil, nil
		slots, extra = c.slots, c.extra
		c.slots, c.extra = [4]func(){}, nil
	}
	c.mu.Unlock()
	var reusableTimer *httpCallTimer
	if timer != nil {
		stopped := timer.timer.Stop()
		timer.target.Store(nil)
		if stopped {
			reusableTimer = timer
		}
	}
	if p := c.owner; p != nil && (reusableTimer != nil || unlink) {
		p.mu.Lock()
		if reusableTimer != nil && !p.closed && len(p.freeTimers) < 8 {
			p.freeTimers = append(p.freeTimers, reusableTimer)
		}
		if unlink && c.linked {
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
	if parentStop != nil {
		parentStop()
	}
	for _, fn := range slots {
		if fn != nil {
			go fn()
		}
	}
	for _, e := range extra {
		if e.fn != nil {
			go e.fn()
		}
	}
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

func (c *httpCallContext) watchCancel(fn func()) httpCancelToken {
	if fn == nil {
		return httpCancelToken{}
	}
	if c.err.Load() != nil {
		go fn()
		return httpCancelToken{}
	}
	c.mu.Lock()
	if c.err.Load() != nil {
		c.mu.Unlock()
		go fn()
		return httpCancelToken{}
	}
	for i := range c.slots {
		if c.slots[i] == nil {
			c.slots[i] = fn
			c.mu.Unlock()
			return httpCancelToken{ctx: c, slot: int8(i)}
		}
	}
	entry := &callCancelEntry{fn: fn}
	c.extra = append(c.extra, entry)
	c.mu.Unlock()
	return httpCancelToken{ctx: c, slot: -1, entry: entry}
}

func (c *httpCallContext) AfterFunc(fn func()) func() bool {
	tok := c.watchCancel(fn)
	if tok.ctx == nil {
		return noopStopFalse
	}
	return tok.stop
}
