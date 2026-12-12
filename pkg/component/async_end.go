package component

import (
	"errors"
	"github.com/cpunion/wasmvm/internal/component/canonical"
	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

const (
	endIdle       = 1
	endCopying    = 2
	endCancelling = 3
	endDone       = 4
)

// One state machine serves all readable/writable future/stream endpoints.
// State transitions occur on event delivery, preserving buffer ownership until
// the consumer actually observes completion, cancellation or peer closure.
type asyncEndPair struct {
	ends         [2]asyncEnd
	parkedBuffer guestBuffer
	retired      uint8
}

type asyncEnd struct {
	in             *Instance
	pair           *asyncEndPair
	typ            *model.Type
	scope, n       *namespace
	id             uint32
	progress       uint32
	read           bool
	state          uint8
	other          *asyncEnd
	buffer         *guestBuffer
	source         *sourceState
	sourceJob      *componentTask
	waitable       waitable
	group          *taskScheduler
	previous, next *asyncEnd
	onPeerClose    func()
}

func (e *asyncEnd) event(*vm.Caller) ([3]uint32, error) {
	code := uint32(2)
	if !e.read {
		code++
	}
	if e.typ.Kind == model.Future {
		code += 2
	}
	result := uint32(0)
	if e.typ.Kind == model.Future && e.progress == 1 {
		e.state = endDone
		e.clearBuffer()
	} else if e.other == nil {
		result = 1
		e.state = endDone
		e.clearBuffer()
	} else if e.state == endCancelling {
		result = 2
		e.state = endIdle
		e.clearBuffer()
	} else if e.typ.Kind == model.Stream && e.state == endCopying {
		e.state = endIdle
		e.clearBuffer()
	} else {
		return [3]uint32{}, wasm.ErrTrap
	}
	if e.typ.Kind == model.Stream {
		result |= e.progress << 4
	}
	return [3]uint32{code, e.id, result}, nil
}
func (e *asyncEnd) clearBuffer() {
	if e.pair != nil && e.buffer == &e.pair.parkedBuffer {
		e.pair.parkedBuffer = guestBuffer{}
	}
	e.buffer = nil
}
func (e *asyncEnd) notify(progress uint32) { e.progress = progress; e.waitable.notify() }
func (e *asyncEnd) unlink() {
	if e.group == nil {
		return
	}
	if e.previous != nil {
		e.previous.next = e.next
	} else {
		e.group.ends = e.next
	}
	if e.next != nil {
		e.next.previous = e.previous
	}
	e.group, e.previous, e.next = nil, nil, nil
}
func (e *asyncEnd) detach() {
	e.waitable.join(nil)
	e.unlink()
	if e.other != nil {
		other := e.other
		if other.source != nil {
			other.closeSource()
			e.clearBuffer()
			return
		}
		other.other = nil
		e.other = nil
		if other.state != endDone && !other.waitable.pending {
			other.notify(0)
		}
		if cb := other.onPeerClose; cb != nil {
			other.onPeerClose = nil
			cb()
		}
	}
	e.clearBuffer()
}
func (e *asyncEnd) markRetired() {
	pair := e.pair
	if pair == nil {
		return
	}
	in := e.in
	e.id = 0
	e.pair = nil
	pair.retired++
	if pair.retired == 2 &&
		pair.ends[0].group == nil && pair.ends[1].group == nil &&
		pair.ends[0].waitable.set == nil && pair.ends[1].waitable.set == nil &&
		pair.ends[0].source == nil && pair.ends[1].source == nil &&
		in != nil && len(in.freeEndPairs) < 16 {
		*pair = asyncEndPair{}
		in.freeEndPairs = append(in.freeEndPairs, pair)
	}
}

func (e *asyncEnd) abort() {
	if e.source != nil {
		e.closeSource()
		return
	}
	defer func() {
		_ = e.table().RemoveOpaque(e.id)
		e.markRetired()
	}()
	e.detach()
}
func (in *Instance) waitable(n *namespace, id uint32) (*waitable, error) {
	if n.handles == nil {
		return nil, wasm.ErrTrap
	}
	v, err := n.handles.Opaque(id)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case *componentSubtask:
		return &x.waitable, nil
	case *asyncEnd:
		return &x.waitable, nil
	}
	return nil, wasm.ErrTrap
}
func (in *Instance) end(n *namespace, id uint32, t *model.Type, read bool) (*asyncEnd, error) {
	if n.handles == nil {
		return nil, wasm.ErrTrap
	}
	v, err := n.handles.Opaque(id)
	if err != nil {
		return nil, err
	}
	e, ok := v.(*asyncEnd)
	if !ok || e.n != n || e.id != id || e.read != read {
		return nil, wasm.ErrTrap
	}
	equal, err := in.matchValue(e.typ, t, e.scope, n)
	if err != nil {
		return nil, err
	}
	if !equal {
		return nil, wasm.ErrTrap
	}
	return e, nil
}
func (in *Instance) newEnds(n *namespace, t *model.Type) (*asyncEnd, *asyncEnd, error) {
	return in.allocateEnds(n, n, t)
}
func (in *Instance) acquireEndPair() *asyncEndPair {
	if n := len(in.freeEndPairs); n != 0 {
		pair := in.freeEndPairs[n-1]
		in.freeEndPairs[n-1] = nil
		in.freeEndPairs = in.freeEndPairs[:n-1]
		return pair
	}
	return &asyncEndPair{}
}

func (in *Instance) releaseEndPair(pair *asyncEndPair) {
	if pair == nil || len(in.freeEndPairs) >= 16 {
		return
	}
	*pair = asyncEndPair{}
	in.freeEndPairs = append(in.freeEndPairs, pair)
}

func (in *Instance) allocateEnds(n, scope *namespace, t *model.Type) (*asyncEnd, *asyncEnd, error) {
	pair := in.acquireEndPair()
	r, w, err := in.initEnds(pair, n, scope, t)
	if err != nil {
		in.releaseEndPair(pair)
		return nil, nil, err
	}
	return r, w, nil
}

func (in *Instance) initEnds(pair *asyncEndPair, n, scope *namespace, t *model.Type) (*asyncEnd, *asyncEnd, error) {
	table := in.hostResources
	if n != nil {
		in.resourceTable(n)
		table = n.handles
	}
	pair.retired = 0
	pair.ends[0] = asyncEnd{in: in, pair: pair, typ: t, scope: scope, n: n, read: true, state: endIdle}
	pair.ends[1] = asyncEnd{in: in, pair: pair, typ: t, scope: scope, n: n, state: endIdle}
	r, w := &pair.ends[0], &pair.ends[1]
	r.other, w.other = w, r
	r.waitable.producer = r
	w.waitable.producer = w
	id, err := table.AddOpaque(r)
	if err != nil {
		return nil, nil, err
	}
	r.id = id
	id, err = table.AddOpaque(w)
	if err != nil {
		table.RemoveOpaque(r.id)
		return nil, nil, err
	}
	w.id = id
	s := in.scheduler()
	r.group, r.next = s, s.ends
	if r.next != nil {
		r.next.previous = r
	}
	s.ends = r
	w.group, w.next = s, s.ends
	if w.next != nil {
		w.next.previous = w
	}
	s.ends = w
	return r, w, nil
}
func (e *asyncEnd) copy(c *vm.Caller, b *guestBuffer) error {
	e.state = endCopying
	other := e.other
	if other == nil {
		if !e.waitable.pending {
			return wasm.ErrTrap
		}
		return nil
	}
	if other.buffer == nil {
		if e.read && other.source != nil {
			return e.in.startSourceRead(c, e, other, b)
		}
		e.buffer = b
		return nil
	}
	park, err := e.copyWithPeer(c, other, b)
	if err == nil && park {
		e.buffer = b
	}
	return err
}

// copyImmediate keeps a stack-allocated guestBuffer on the stack for immediate
// transfers and synchronous source probes, copying it to the heap only on park.
func (e *asyncEnd) copyImmediate(c *vm.Caller, b *guestBuffer) error {
	e.state = endCopying
	other := e.other
	if other == nil {
		if !e.waitable.pending {
			return wasm.ErrTrap
		}
		return nil
	}
	if other.buffer == nil {
		if e.read && other.source != nil {
			batch, err := e.in.bufferType(e.typ.Element)
			if err != nil {
				return err
			}
			if handled, err := e.in.tryImmediateSourceRead(c, e, other, b, batch); handled || err != nil {
				return err
			}
			if e.pair != nil {
				e.pair.parkedBuffer = *b
				return e.in.startSourceJob(c, e, other, &e.pair.parkedBuffer, batch)
			}
			parked := *b
			return e.in.startSourceJob(c, e, other, &parked, batch)
		}
		if e.pair != nil {
			e.pair.parkedBuffer = *b
			e.buffer = &e.pair.parkedBuffer
			return nil
		}
		parked := *b
		e.buffer = &parked
		return nil
	}
	park, err := e.copyWithPeer(c, other, b)
	if err == nil && park {
		if e.pair != nil {
			e.pair.parkedBuffer = *b
			e.buffer = &e.pair.parkedBuffer
		} else {
			parked := *b
			e.buffer = &parked
		}
	}
	return err
}

func (e *asyncEnd) copyWithPeer(c *vm.Caller, other *asyncEnd, b *guestBuffer) (bool, error) {
	ob := other.buffer
	if b.remain() > 0 && ob.remain() > 0 {
		if e.n != nil && e.n == other.n && !numberOrUnit(e.typ.Element) {
			return false, wasm.ErrTrap
		}
		count := min(b.remain(), ob.remain())
		var err error
		if e.read {
			err = copyGuestBuffers(c, ob, b, count)
		} else {
			err = copyGuestBuffers(c, b, ob, count)
		}
		if err != nil {
			reader := e
			if !reader.read {
				reader = other
			}
			if reader.rejectCopy(err) {
				return false, nil
			}
			return false, err
		}
		e.notify(b.progress)
		other.notify(ob.progress)
		if ob.remain() == 0 {
			other.clearBuffer()
		}
	} else if b.remain() > 0 || e.read && ob.remain() == 0 {
		other.notify(0)
		other.clearBuffer()
		return true, nil
	} else {
		e.notify(0)
	}
	return false, nil
}
func numberOrUnit(t *model.Type) bool { return t == nil || t.Kind >= model.F64 && t.Kind <= model.S8 }

func (e *asyncEnd) table() *canonical.Resources {
	if e.n == nil {
		return e.in.hostResources
	}
	return e.n.handles
}

func (e *asyncEnd) rejectCopy(err error) bool {
	var rejected *bufferRejection
	if !errors.As(err, &rejected) {
		return false
	}
	e.detach()
	e.notify(0)
	return true
}
