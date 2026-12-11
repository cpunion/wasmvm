package component

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestHostCallContextLazyAndMetadata(t *testing.T) {
	c := newHostCallContext(nil)
	if c.Err() != nil || c.done != nil || c.Value(struct{}{}) != nil {
		t.Fatal("unexpected initial background state")
	}
	if d, ok := c.Deadline(); ok || !d.IsZero() {
		t.Fatalf("unexpected background deadline: %v, %v", d, ok)
	}
	if _, ok := any(c).(interface{ AfterFunc(func()) func() bool }); !ok {
		t.Fatal("hostCallContext must implement AfterFunc")
	}
	c.cancel()
	if c.Err() != context.Canceled || c.done != nil {
		t.Fatal("unobserved cancel allocated Done channel or lost error")
	}
	done := c.Done()
	select {
	case <-done:
	default:
		t.Fatal("Done not closed after cancel")
	}
	if c.Done() != done {
		t.Fatal("Done channel not stable")
	}

	key := struct{}{}
	deadline := time.Now().Add(time.Hour)
	parent, parentCancel := context.WithDeadline(context.WithValue(context.Background(), key, "val"), deadline)
	defer parentCancel()
	child := newHostCallContext(parent)
	if child.Value(key) != "val" {
		t.Fatal("parent Value not forwarded")
	}
	if got, ok := child.Deadline(); !ok || !got.Equal(deadline) {
		t.Fatalf("parent Deadline = %v, %v; want %v", got, ok, deadline)
	}
	if child.Err() != nil || child.parentWatched {
		t.Fatal("unobserved child eagerly attached parent watcher")
	}
	child.cancel()
	if child.Err() != context.Canceled || parent.Err() != nil {
		t.Fatal("child cancel did not isolate parent")
	}

	expired, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	expChild := newHostCallContext(expired)
	if expChild.Err() != context.DeadlineExceeded {
		t.Fatalf("expired parent Err = %v", expChild.Err())
	}
	expChild.cancel()
	if expChild.Err() != context.DeadlineExceeded {
		t.Fatalf("canceled child did not preserve parent DeadlineExceeded: %v", expChild.Err())
	}
	select {
	case <-expChild.Done():
	default:
		t.Fatal("expired child Done not closed")
	}

	// Pre-canceled hostCall lazily materializes a canceled context preserving parent error.
	preCanceled := &hostCall{baseCtx: expired, canceled: true}
	if got := preCanceled.ensureContext().Err(); got != context.DeadlineExceeded {
		t.Fatalf("pre-canceled ensureContext Err = %v, want DeadlineExceeded", got)
	}
	preCanceledBG := &hostCall{baseCtx: context.Background(), canceled: true}
	if got := preCanceledBG.ensureContext().Err(); got != context.Canceled {
		t.Fatalf("pre-canceled background ensureContext Err = %v, want Canceled", got)
	}
}

type customHostAfterFuncParent struct {
	context.Context
	fn func()
}

func (p *customHostAfterFuncParent) AfterFunc(fn func()) func() bool {
	p.fn = fn
	return func() bool {
		if p.fn != nil {
			p.fn = nil
			return true
		}
		return false
	}
}

func TestHostCallContextAfterFuncAndDonePropagation(t *testing.T) {
	parent := &customHostAfterFuncParent{Context: context.Background()}
	c := newHostCallContext(parent)
	if c.AfterFunc(nil)() {
		t.Fatal("nil callback reported stopped")
	}
	stopped := false
	stop0 := c.AfterFunc(func() { stopped = true })
	if !stop0() || stop0() {
		t.Fatal("stop0 did not unregister once")
	}
	fired := make(chan int, 3)
	s0 := c.AfterFunc(func() { fired <- 0 })
	s1 := c.AfterFunc(func() { fired <- 1 })
	s2 := c.AfterFunc(func() { fired <- 2 })
	if parent.fn == nil {
		t.Fatal("parent AfterFunc was not registered")
	}
	parent.fn()
	for range 3 {
		select {
		case <-fired:
		case <-time.After(2 * time.Second):
			t.Fatal("watcher did not fire on parent cancel")
		}
	}
	if stopped || s0() || s1() || s2() {
		t.Fatal("fired watchers reported stopped")
	}
	late := make(chan struct{})
	if c.AfterFunc(func() { close(late) })() {
		t.Fatal("late AfterFunc reported stopped")
	}
	select {
	case <-late:
	case <-time.After(2 * time.Second):
		t.Fatal("late AfterFunc did not fire")
	}

	// Done() watches parent directly and closes when parent cancels.
	p2, p2Cancel := context.WithCancel(context.Background())
	c2 := newHostCallContext(p2)
	d2 := c2.Done()
	select {
	case <-d2:
		t.Fatal("Done closed prematurely")
	default:
	}
	p2Cancel()
	select {
	case <-d2:
	case <-time.After(2 * time.Second):
		t.Fatal("Done did not close on parent cancel")
	}
	if c2.Err() != context.Canceled {
		t.Fatalf("Err = %v", c2.Err())
	}

	// Already-canceled parent closes Done and fires AfterFunc immediately.
	c3 := newHostCallContext(p2)
	select {
	case <-c3.Done():
	default:
		t.Fatal("Done not closed for already-canceled parent")
	}
	fired3 := make(chan struct{})
	if c3.AfterFunc(func() { close(fired3) })() {
		t.Fatal("AfterFunc on canceled parent reported stopped")
	}
	<-fired3

	// Parent cancel racing with stopParent cleanup on child cancel.
	p4, p4Cancel := context.WithCancel(context.Background())
	defer p4Cancel()
	c4 := newHostCallContext(p4)
	w4 := make(chan struct{})
	_ = c4.AfterFunc(func() { close(w4) })
	d4 := c4.Done()
	c4.cancel()
	c4.cancel()
	select {
	case <-d4:
	default:
		t.Fatal("child Done not closed")
	}
	select {
	case <-w4:
	case <-time.After(2 * time.Second):
		t.Fatal("child watcher did not fire")
	}

	// Standard context.WithCancel derives cleanly via afterFuncer.
	p5, p5Cancel := context.WithCancel(context.Background())
	defer p5Cancel()
	c5 := newHostCallContext(p5)
	stdChild, stdStop := context.WithCancel(c5)
	defer stdStop()
	c5.cancel()
	select {
	case <-stdChild.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("stdlib child context did not observe hostCallContext cancel")
	}
}

func TestHostCallContextConcurrentDoneAndCancel(t *testing.T) {
	for range 64 {
		c := newHostCallContext(context.Background())
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ch := c.Done()
				<-ch
				if c.Err() != context.Canceled {
					t.Error("lost concurrent cancellation")
				}
			}()
		}
		close(start)
		c.cancel()
		wg.Wait()
	}
}
