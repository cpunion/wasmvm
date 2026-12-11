package vm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestOperationContextLazyCancellationAndStandardPublication(t *testing.T) {
	for _, parent := range []context.Context{context.Background(), context.TODO()} {
		for _, early := range []bool{false, true} {
			c := &operationContext{parent: parent}
			if c.Err() != nil || c.done != nil {
				t.Fatal("eager cancellation state")
			}
			if deadline, ok := c.Deadline(); ok || !deadline.IsZero() {
				t.Fatal("background deadline")
			}
			if early {
				c.cancel()
				if c.Err() != context.Canceled || c.done != nil {
					t.Fatal("cancel allocated an unobserved channel")
				}
			}
			done := c.Done()
			if c.Done() != done || c.Value(struct{}{}) != nil {
				t.Fatal("unstable public context")
			}
			if !early {
				if c.Err() != nil || context.Cause(c) != nil {
					t.Fatal("premature cancellation")
				}
				c.cancel()
			}
			c.cancel()
			select {
			case <-done:
			default:
				t.Fatal("unpublished cancellation")
			}
			if c.Err() != context.Canceled || context.Cause(c) != context.Canceled {
				t.Fatal("wrong cancellation cause")
			}
			child, stop := context.WithCancel(c)
			if child.Err() != context.Canceled {
				t.Fatal("late child revived")
			}
			stop()
		}
	}
}

func TestOperationContextConcurrentPublicationAndCancellation(t *testing.T) {
	for range 64 {
		c := &operationContext{parent: context.Background()}
		start := make(chan struct{})
		chans := make(chan (<-chan struct{}), 8)
		var workers sync.WaitGroup
		for range 8 {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				ch := c.Done()
				chans <- ch
				<-ch
				if c.Err() != context.Canceled {
					t.Error("lost concurrent cancellation")
				}
			}()
		}
		close(start)
		c.cancel()
		workers.Wait()
		close(chans)
		var first <-chan struct{}
		for ch := range chans {
			if first == nil {
				first = ch
			}
			if ch != first || c.Err() != context.Canceled || context.Cause(c) != context.Canceled {
				t.Fatal("different or live published channel")
			}
		}
	}
	c := &operationContext{parent: context.Background()}
	called := make(chan struct{})
	stop := context.AfterFunc(c, func() { close(called) })
	c.cancel()
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("AfterFunc did not observe cancellation")
	}
	if stop() {
		t.Fatal("completed AfterFunc stopped")
	}
}

type nonComparableOperationParent struct {
	context.Context
	cells []int
}

func TestOperationContextParentSelectionAndUnobservedRetirement(t *testing.T) {
	withBackends(t, func(t *testing.T, newEngine func() *Engine) {
		_, store, _ := setupWithEngine(t, newEngine)
		for _, parent := range []context.Context{nil, context.Background(), context.TODO()} {
			op, err := store.begin(parent, CallOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if op.parentCancelable || op.ctx != &op.background || op.background.done != nil {
				t.Fatal("standard background was not lazy")
			}
			op.finish()
			if op.ctx.Err() != context.Canceled || op.background.done != nil {
				t.Fatal("unobserved operation allocated or survived")
			}
			late := op.publicContext()
			if late.Err() != context.Canceled || context.Cause(late) != context.Canceled {
				t.Fatal("late public context revived")
			}
		}
		key := struct{}{}
		parent := context.WithValue(context.Background(), key, "retained")
		for _, ctx := range []context.Context{parent, nonComparableOperationParent{Context: parent, cells: []int{1}}} {
			op, err := store.begin(ctx, CallOptions{})
			if err != nil {
				t.Fatal(err)
			}
			retained := op.publicContext()
			if !op.parentCancelable || retained.Value(key) != "retained" {
				t.Fatal("custom parent changed")
			}
			op.finish()
			if !errors.Is(retained.Err(), context.Canceled) || ctx.Err() != nil {
				t.Fatal("custom parent lifetime")
			}
		}
	})
}

type customAfterFuncParent struct {
	context.Context
	fn func()
}

func (p *customAfterFuncParent) AfterCancel(fn func()) func() bool {
	p.fn = fn
	return func() bool {
		if p.fn != nil {
			p.fn = nil
			return true
		}
		return false
	}
}

func TestOperationContextAfterFuncPaths(t *testing.T) {
	if stop := afterCancel(nil, func() {}); stop != nil {
		t.Fatal("nil context registered watcher")
	}
	parent := &customAfterFuncParent{Context: context.Background()}
	c := &operationContext{parent: parent}
	if stop := c.AfterCancel(nil); stop() {
		t.Fatal("nil callback returned active stop")
	}
	stopped := false
	stop0 := c.AfterCancel(func() { stopped = true })
	if !stop0() || stop0() {
		t.Fatal("stop0 did not unregister once")
	}
	fired := make(chan int, 3)
	s0 := c.AfterCancel(func() { fired <- 0 })
	s1 := c.AfterCancel(func() { fired <- 1 })
	s2 := c.AfterCancel(func() { fired <- 2 })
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
	if stopLate := c.AfterCancel(func() { close(late) }); stopLate() {
		t.Fatal("already-canceled AfterFunc reported stopped")
	}
	select {
	case <-late:
	case <-time.After(2 * time.Second):
		t.Fatal("late AfterFunc did not fire")
	}
}
