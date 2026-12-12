package component

import (
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
	"sync"
	"sync/atomic"
)

// AsyncHostFunction starts work without retaining its Caller. The completion's
// resolver runs in the Store session with a fresh Caller when work is ready.
type AsyncHostFunction func(*Caller, []Value) (*HostCompletion, error)

// HostCompletion is a one-shot handoff from external work to one invocation.
// Resolve and Cancelled may be called from another goroutine. Resource creation
// and guest reentry belong in Resolve's function, where Caller is valid.
type HostCompletion struct {
	mu             sync.Mutex
	state          uint8
	published      atomic.Bool
	bound          bool
	cancelWithHost bool
	resolve        func(*Caller) (*Value, error)
	pendingRead    *pendingHostRead
	readTarget     *ReadCompletion
	wake           chan<- struct{}
	cleanup        func()
}

func NewHostCompletion() *HostCompletion { return &HostCompletion{} }

// NewHostCompletionWithCleanup releases external, unpublished results after the
// invocation finishes or is abandoned. Cleanup runs once after an accepted
// completion, outside its mutex, and must be nonblocking and must not enter the
// VM. The starter retains cleanup responsibility if it fails before acceptance.
func NewHostCompletionWithCleanup(cleanup func()) *HostCompletion {
	return &HostCompletion{cleanup: cleanup}
}
func (p *HostCompletion) Resolve(fn func(*Caller) (*Value, error)) error {
	return p.ResolveWithCleanup(fn, nil)
}

// ResolveWithCleanup publishes fn and attaches cleanup to run once when the
// completion closes (or immediately if the completion is already closed).
func (p *HostCompletion) ResolveWithCleanup(fn func(*Caller) (*Value, error), cleanup func()) error {
	if p == nil || fn == nil {
		if cleanup != nil {
			cleanup()
		}
		return vm.ErrType
	}
	p.mu.Lock()
	if p.state != 0 {
		p.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		return wasm.ErrClosed
	}
	p.resolve, p.state = fn, 1
	if cleanup != nil {
		prev := p.cleanup
		if prev == nil {
			p.cleanup = cleanup
		} else {
			p.cleanup = func() {
				var guard cleanupGuard
				guard.run(prev)
				guard.run(cleanup)
				guard.finish()
			}
		}
	}
	p.published.Store(true)
	p.notify()
	p.mu.Unlock()
	return nil
}

func (p *HostCompletion) resolveReadCompletion(r *ReadCompletion, fn func(*Caller) (ReadResult, error), value ReadResult, useVal bool, cleanup func()) error {
	p.mu.Lock()
	if p.state != 0 {
		p.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		return wasm.ErrClosed
	}
	r.resolveFn, r.resolveVal, r.useVal = fn, value, useVal
	p.readTarget, p.state = r, 1
	if cleanup != nil {
		prev := p.cleanup
		if prev == nil {
			p.cleanup = cleanup
		} else {
			p.cleanup = func() {
				var guard cleanupGuard
				guard.run(prev)
				guard.run(cleanup)
				guard.finish()
			}
		}
	}
	p.published.Store(true)
	p.notify()
	p.mu.Unlock()
	return nil
}

func (p *HostCompletion) resolveRead(r *pendingHostRead) error {
	p.mu.Lock()
	if p.state != 0 {
		p.mu.Unlock()
		return wasm.ErrClosed
	}
	p.pendingRead, p.state = r, 1
	p.published.Store(true)
	p.notify()
	p.mu.Unlock()
	return nil
}

// Cancelled acknowledges a cancellation request without publishing a result.
func (p *HostCompletion) Cancelled() error {
	if p == nil {
		return vm.ErrType
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != 0 {
		return wasm.ErrClosed
	}
	p.state = 2
	p.published.Store(true)
	p.notify()
	return nil
}
func (p *HostCompletion) notify() {
	if p.wake != nil {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
}

// ready is a scheduling hint; result fields are consumed under mu in poll.
func (p *HostCompletion) ready() bool { return p.published.Load() }

// poll combines readiness and consumption in one locked snapshot. On first
// admission it also subscribes before checking readiness, so a concurrent
// producer either supplies the result here or sends the subscribed wake.
func (p *HostCompletion) poll(wake chan<- struct{}, bind bool) (resolve func(*Caller) (*Value, error), cancelled, ready bool, err error) {
	resolve, pendingRead, readTarget, cancelled, ready, err := p.pollResult(wake, bind)
	if resolve == nil {
		if pendingRead != nil {
			resolve = pendingRead.complete
		} else if readTarget != nil {
			resolve = readTarget.complete
		}
	}
	return resolve, cancelled, ready, err
}

func (p *HostCompletion) pollResult(wake chan<- struct{}, bind bool) (resolve func(*Caller) (*Value, error), pendingRead *pendingHostRead, readTarget *ReadCompletion, cancelled, ready bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if bind {
		if p.bound || p.state == 3 {
			return nil, nil, nil, false, false, vm.ErrType
		}
		p.bound, p.wake = true, wake
	}
	if !p.bound {
		return nil, nil, nil, false, false, vm.ErrType
	}
	if p.state != 1 && p.state != 2 {
		return nil, nil, nil, false, false, nil
	}
	resolve, pendingRead, readTarget, cancelled = p.resolve, p.pendingRead, p.readTarget, p.state == 2
	p.resolve, p.pendingRead, p.readTarget, p.state, p.wake = nil, nil, nil, 3, nil
	p.published.Store(false)
	return resolve, pendingRead, readTarget, cancelled, true, nil
}
func (p *HostCompletion) close() {
	p.mu.Lock()
	cleanup := p.cleanup
	p.cleanup = nil
	p.resolve, p.pendingRead, p.readTarget, p.state, p.wake = nil, nil, nil, 3, nil
	p.published.Store(false)
	p.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
}
