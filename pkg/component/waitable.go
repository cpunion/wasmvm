package component

import (
	"encoding/binary"

	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/internal/component/validate"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type eventProducer interface {
	event(*vm.Caller) ([3]uint32, error)
}

// Membership and ready queues are intrusive: joining, notifying and polling
// take constant time and a producer occupies at most one slot in each queue.
type waitable struct {
	set                      *waitableSet
	previous, next           *waitable
	readyPrevious, readyNext *waitable
	pending, syncWaiter      bool
	producer                 eventProducer
	hostRead                 *pendingHostRead
}

type waitableSet struct {
	head, ready, tail *waitable
	waiters           uint32
	n                 *namespace
	id                uint32
	group             *taskScheduler
	previous, next    *waitableSet
}

func (s *waitableSet) unlink() {
	if s.group == nil {
		return
	}
	if s.previous != nil {
		s.previous.next = s.next
	} else {
		s.group.sets = s.next
	}
	if s.next != nil {
		s.next.previous = s.previous
	}
	s.previous, s.next, s.group = nil, nil, nil
}

func (w *waitable) unlinkReady() {
	s := w.set
	if w.readyPrevious != nil {
		w.readyPrevious.readyNext = w.readyNext
	} else {
		s.ready = w.readyNext
	}
	if w.readyNext != nil {
		w.readyNext.readyPrevious = w.readyPrevious
	} else {
		s.tail = w.readyPrevious
	}
	w.readyPrevious, w.readyNext = nil, nil
}

func (w *waitable) notify() {
	if w.pending {
		return
	}
	w.pending = true
	if w.hostRead != nil {
		w.hostRead.resolve()
	}
	if w.set != nil {
		w.enqueue()
	}
}

func (w *waitable) enqueue() {
	s := w.set
	w.readyPrevious = s.tail
	if s.tail != nil {
		s.tail.readyNext = w
	} else {
		s.ready = w
	}
	s.tail = w
}

func (w *waitable) join(s *waitableSet) {
	if old := w.set; old != nil {
		if w.pending {
			w.unlinkReady()
		}
		if w.previous != nil {
			w.previous.next = w.next
		} else {
			old.head = w.next
		}
		if w.next != nil {
			w.next.previous = w.previous
		}
	}
	w.previous, w.next, w.set = nil, nil, s
	if s != nil {
		w.next = s.head
		if s.head != nil {
			s.head.previous = w
		}
		s.head = w
		if w.pending {
			w.enqueue()
		}
	}
}

func (w *waitable) poll(c *vm.Caller) ([3]uint32, error) {
	if w.set != nil {
		w.unlinkReady()
	}
	w.pending = false
	return w.producer.event(c)
}

func (s *waitableSet) poll(c *vm.Caller) ([3]uint32, error) {
	if s.ready == nil {
		return [3]uint32{}, nil
	}
	return s.ready.poll(c)
}

func (in *Instance) waitableSet(n *namespace, id uint32) (*waitableSet, error) {
	if n.handles == nil {
		return nil, wasm.ErrTrap
	}
	v, err := n.handles.Opaque(id)
	if err != nil {
		return nil, err
	}
	s, ok := v.(*waitableSet)
	if !ok {
		return nil, wasm.ErrTrap
	}
	return s, nil
}

func (in *Instance) subtask(n *namespace, id uint32) (*componentSubtask, error) {
	if n.handles == nil {
		return nil, wasm.ErrTrap
	}
	v, err := n.handles.Opaque(id)
	if err != nil {
		return nil, err
	}
	s, ok := v.(*componentSubtask)
	if !ok {
		return nil, wasm.ErrTrap
	}
	return s, nil
}

func (in *Instance) waitableBuiltin(caller *vm.Caller, n *namespace, plan *validate.CanonicalFunction) error {
	in.resourceTable(n)
	n.taskOps = true
	op := plan.Definition.Op
	switch op {
	case 0x20:
		return in.waitableWait(caller, n, plan)
	case 6:
		return in.subtaskCancel(caller, n, plan)
	case 0x1f, 0x22, 0x23, 0x0d:
		return n.addScalarLeaf(caller, plan.Signature, func(a, b uint64) (uint64, error) {
			return in.waitableLeaf(n, op, uint32(a), uint32(b))
		})
	}
	fn, err := caller.NewBorrowedScalarFunction(plan.Signature, func(c *vm.Caller, words []uint64) error {
		if n.failed || n.blocked {
			return wasm.ErrTrap
		}
		if op == 5 {
			t := n.task
			if t == nil || t.plan == nil || !t.plan.Async || t.runtime == nil || t.resolved || !t.runtime.cancelDelivered {
				return wasm.ErrTrap
			}
			if err := returnBorrows(t.parameters); err != nil {
				return err
			}
			t.resolved = true
			return t.runtime.resolve(c, nil, true)
		}
		if op != 0x21 {
			return wasm.ErrTrap
		}
		s, err := in.waitableSet(n, uint32(words[0]))
		if err != nil {
			return err
		}
		bits, err := in.eventBits(c, n, plan, s, words[1])
		words[0] = uint64(bits)
		return err
	})
	if err == nil {
		n.add(item{sort: model.CoreFunctionSort, core: fn})
	}
	return err
}

func (in *Instance) acquireWaitableSet(n *namespace) *waitableSet {
	if l := len(in.freeWaitableSets); l != 0 {
		s := in.freeWaitableSets[l-1]
		in.freeWaitableSets[l-1] = nil
		in.freeWaitableSets = in.freeWaitableSets[:l-1]
		*s = waitableSet{n: n}
		return s
	}
	return &waitableSet{n: n}
}

func (in *Instance) releaseWaitableSet(s *waitableSet) {
	if s == nil || len(in.freeWaitableSets) >= 8 {
		return
	}
	*s = waitableSet{}
	in.freeWaitableSets = append(in.freeWaitableSets, s)
}

func (in *Instance) waitableLeaf(n *namespace, op byte, id, other uint32) (uint64, error) {
	if n.failed || n.blocked {
		return 0, wasm.ErrTrap
	}
	switch op {
	case 0x1f:
		s := in.acquireWaitableSet(n)
		id, err := n.handles.AddOpaque(s)
		if err != nil {
			in.releaseWaitableSet(s)
			return 0, err
		}
		tasks := in.scheduler()
		s.id, s.group, s.next = id, tasks, tasks.sets
		if s.next != nil {
			s.next.previous = s
		}
		tasks.sets = s
		return uint64(id), nil
	case 0x22:
		s, err := in.waitableSet(n, id)
		if err != nil {
			return 0, err
		}
		if s.head != nil || s.waiters != 0 {
			return 0, wasm.ErrTrap
		}
		s.unlink()
		err = n.handles.RemoveOpaque(id)
		in.releaseWaitableSet(s)
		return 0, err
	case 0x23:
		w, err := in.waitable(n, id)
		if err != nil {
			return 0, err
		}
		if w.syncWaiter {
			return 0, wasm.ErrTrap
		}
		var set *waitableSet
		if other != 0 {
			set, err = in.waitableSet(n, other)
			if err != nil {
				return 0, err
			}
		}
		w.join(set)
		return 0, nil
	case 0x0d:
		s, err := in.subtask(n, id)
		if err != nil {
			return 0, err
		}
		if !s.delivered || s.waitable.syncWaiter {
			return 0, wasm.ErrTrap
		}
		s.waitable.join(nil)
	default:
		return 0, wasm.ErrTrap
	}
	return 0, n.handles.RemoveOpaque(id)
}

func (in *Instance) eventMemory(c *vm.Caller, n *namespace, plan *validate.CanonicalFunction, s *waitableSet, ptr uint64) (vm.HostResult, error) {
	bits, err := in.eventBits(c, n, plan, s, ptr)
	if err != nil {
		return vm.HostResult{}, err
	}
	return vm.HostResult{Values: []vm.Value{vm.I32(uint32(bits))}}, nil
}

func (in *Instance) eventBits(c *vm.Caller, n *namespace, plan *validate.CanonicalFunction, s *waitableSet, ptr uint64) (uint32, error) {
	event, err := s.poll(c)
	if err != nil {
		return 0, err
	}
	if ptr&3 != 0 {
		return 0, wasm.ErrTrap
	}
	var bytes [8]byte
	binary.LittleEndian.PutUint32(bytes[:4], event[1])
	binary.LittleEndian.PutUint32(bytes[4:], event[2])
	if err := c.WriteExternalMemory(n.items[model.CoreMemorySort][*plan.Memory].core, ptr, bytes[:]); err != nil {
		return 0, err
	}
	return event[0], nil
}

func (in *Instance) waitableWait(caller *vm.Caller, n *namespace, plan *validate.CanonicalFunction) error {
	fn, err := caller.NewSuspendableFunction(plan.Signature, func(c *vm.Caller, args []vm.Value) (vm.HostResult, error) {
		if n.failed || n.blocked {
			return vm.HostResult{}, wasm.ErrTrap
		}
		id, _, _ := args[0].Bits()
		ptr, _, _ := args[1].Bits()
		s, err := in.waitableSet(n, uint32(id))
		if err != nil {
			return vm.HostResult{}, err
		}
		if s.ready != nil {
			return in.eventMemory(c, n, plan, s, ptr)
		}
		if n.task == nil || n.task.runtime == nil || n.task.plan == nil || n.task.plan.Type.Kind != model.AsyncFunction {
			return vm.HostResult{}, wasm.ErrTrap
		}
		t := n.task.runtime
		t.waiting = s
		s.waiters++
		return vm.HostResult{Pending: &vm.HostSuspension{Ready: func() bool { return s.ready != nil }, Resume: func(current *vm.Caller) (vm.HostResult, error) {
			t.leaveWait()
			return in.eventMemory(current, n, plan, s, ptr)
		}}}, nil
	})
	if err == nil {
		n.add(item{sort: model.CoreFunctionSort, core: fn})
	}
	return err
}

func (in *Instance) subtaskCancel(caller *vm.Caller, n *namespace, plan *validate.CanonicalFunction) error {
	fn, err := caller.NewSuspendableFunction(plan.Signature, func(c *vm.Caller, args []vm.Value) (result vm.HostResult, err error) {
		if n.failed || n.blocked {
			return result, wasm.ErrTrap
		}
		id, _, _ := args[0].Bits()
		s, err := in.subtask(n, uint32(id))
		if err != nil {
			return result, err
		}
		if s.delivered || s.cancellationRequested || s.waitable.set != nil {
			return result, wasm.ErrTrap
		}
		finish := func(current *vm.Caller) (vm.HostResult, error) {
			_, err := s.waitable.poll(current)
			if err != nil {
				return vm.HostResult{}, err
			}
			return vm.HostResult{Values: []vm.Value{vm.I32(s.state)}}, nil
		}
		if s.state >= 2 {
			return finish(c)
		}
		s.cancellationRequested, s.waitable.syncWaiter = true, true
		if err := s.task.requestCancel(c); err != nil {
			s.waitable.syncWaiter = false
			return result, err
		}
		if s.state >= 2 {
			s.waitable.syncWaiter = false
			return finish(c)
		}
		if plan.Async {
			s.waitable.syncWaiter = false
			return vm.HostResult{Values: []vm.Value{vm.I32(^uint32(0))}}, nil
		}
		if n.task == nil || n.task.runtime == nil || n.task.plan.Type.Kind != model.AsyncFunction {
			s.waitable.syncWaiter = false
			return result, wasm.ErrTrap
		}
		parent := n.task.runtime
		parent.pendingCleanup = func() { s.waitable.syncWaiter = false }
		return vm.HostResult{Pending: &vm.HostSuspension{Ready: func() bool { return s.state >= 2 }, Resume: func(current *vm.Caller) (vm.HostResult, error) {
			parent.pendingCleanup = nil
			s.waitable.syncWaiter = false
			return finish(current)
		}}}, nil
	})
	if err == nil {
		n.add(item{sort: model.CoreFunctionSort, core: fn})
	}
	return err
}
