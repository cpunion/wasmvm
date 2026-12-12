package component

import (
	"context"
	"errors"
	"fmt"
	"github.com/cpunion/wasmvm/internal/component/canonical"
	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/internal/component/validate"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type taskArguments func(*vm.Caller) ([]Value, error)
type taskResolution func(*vm.Caller, *Value, bool) error

// Component tasks retain explicit Core continuations and canonical transactions,
// never an expired Caller or a host Go stack. Callback and stackful ABIs share
// the same task, budget, cancellation and cleanup state machine.
type componentTask struct {
	in                               *Instance
	n                                *namespace
	task                             callTask
	codecs                           *guestTaskCodecs
	entry                            vm.Extern
	args                             taskArguments
	onResolve                        taskResolution
	previous, next                   *componentTask
	waiting                          *waitableSet
	core                             *vm.Continuation
	hostFunction                     *Function
	host                             *hostCall
	work                             *workState
	sourceRead                       *sourceReadTask
	started, running, exited         bool
	cancelRequested, cancelDelivered bool
	waitingEnter                     bool
	pendingCleanup                   func()
	guestPool                        *guestComponentTask
	guestPinned                      bool
	schedPool                        *scheduledTask
	readPool                         *sourceReadTask
}

type taskScheduler struct {
	head, tail *componentTask
	live       uint32
	ends       *asyncEnd
	subtasks   *componentSubtask
	sets       *waitableSet
	wake       chan struct{}
	wakeNotify func()
}

func (in *Instance) scheduler() *taskScheduler {
	if in.tasks == nil {
		in.taskSched = taskScheduler{}
		in.tasks = &in.taskSched
	}
	if in.tasks.wake == nil {
		if in.taskWake == nil {
			in.taskWake = make(chan struct{}, 1)
		}
		in.tasks.wake = in.taskWake
	}
	if in.tasks.wakeNotify == nil {
		wake := in.tasks.wake
		in.tasks.wakeNotify = func() {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
	return in.tasks
}

func (t *componentTask) needsExclusive() bool {
	return t.task.plan != nil && (!t.task.plan.Async || t.task.plan.Callback != nil)
}
func (t *componentTask) canEnter() bool {
	if t.n.backpressure != 0 {
		return false
	}
	if t.needsExclusive() {
		if t.n.exclusive != nil && t.n.exclusive != t {
			return false
		}
		if t.n.entered && (t.n.task == nil || t.n.task.runtime == nil) {
			return false
		}
	}
	return true
}

type guestTaskCodecs struct {
	param  resourceCodecState
	result resourceCodecState
}

type guestComponentTask struct {
	task   componentTask
	codecs guestTaskCodecs
	argBuf [canonical.MaxFlatParams]vm.Value
}

func (in *Instance) acquireGuestTask() *guestComponentTask {
	if n := len(in.freeGuestTasks); n != 0 {
		alloc := in.freeGuestTasks[n-1]
		in.freeGuestTasks[n-1] = nil
		in.freeGuestTasks = in.freeGuestTasks[:n-1]
		return alloc
	}
	return &guestComponentTask{}
}

func (in *Instance) acquireScheduledTask() *scheduledTask {
	if n := len(in.freeScheduledTasks); n != 0 {
		alloc := in.freeScheduledTasks[n-1]
		in.freeScheduledTasks[n-1] = nil
		in.freeScheduledTasks = in.freeScheduledTasks[:n-1]
		return alloc
	}
	return &scheduledTask{}
}

func (in *Instance) acquireSourceReadTask() *sourceReadTask {
	if n := len(in.freeSourceReads); n != 0 {
		alloc := in.freeSourceReads[n-1]
		in.freeSourceReads[n-1] = nil
		in.freeSourceReads = in.freeSourceReads[:n-1]
		return alloc
	}
	return &sourceReadTask{}
}

func (in *Instance) recycleTask(guest *guestComponentTask, sched *scheduledTask, read *sourceReadTask) {
	if in == nil {
		return
	}
	if guest != nil && len(in.freeGuestTasks) < 4 {
		realloc := guest.codecs.param.realloc
		*guest = guestComponentTask{}
		guest.codecs.param.realloc = realloc
		in.freeGuestTasks = append(in.freeGuestTasks, guest)
	}
	if sched != nil && len(in.freeScheduledTasks) < 4 {
		*sched = scheduledTask{}
		in.freeScheduledTasks = append(in.freeScheduledTasks, sched)
	}
	if read != nil && len(in.freeSourceReads) < 4 {
		*read = sourceReadTask{}
		in.freeSourceReads = append(in.freeSourceReads, read)
	}
}

func (in *Instance) releaseGuestTask(t *componentTask) {
	if in == nil || t == nil {
		return
	}
	t.guestPinned = false
	if t.exited && !t.running && t.guestPool != nil {
		gp := t.guestPool
		t.guestPool = nil
		in.recycleTask(gp, nil, nil)
	}
}

func (in *Instance) makeTask(c *vm.Caller, n *namespace, plan *validate.CanonicalFunction, entry vm.Extern, args taskArguments, resolve taskResolution) (*componentTask, error) {
	if n.failed || n.blocked {
		return nil, wasm.ErrTrap
	}
	if in.scheduler().live >= in.config.MaxTasks {
		return nil, wasm.ErrLimit
	}
	var t *componentTask
	if plan != nil {
		alloc := in.acquireGuestTask()
		t = &alloc.task
		t.codecs = &alloc.codecs
		t.guestPool = alloc
		t.guestPinned = true
	} else {
		t = &componentTask{}
	}
	if err := in.attachTask(t, n, plan, entry, args, resolve); err != nil {
		if t.guestPool != nil {
			alloc := t.guestPool
			t.guestPool = nil
			in.recycleTask(alloc, nil, nil)
		}
		return nil, err
	}
	return t, nil
}

func (in *Instance) attachTask(t *componentTask, n *namespace, plan *validate.CanonicalFunction, entry vm.Extern, args taskArguments, resolve taskResolution) error {
	if n.failed || n.blocked {
		return wasm.ErrTrap
	}
	s := in.scheduler()
	if s.live >= in.config.MaxTasks {
		return wasm.ErrLimit
	}
	t.in, t.n, t.entry, t.args, t.onResolve = in, n, entry, args, resolve
	t.task = callTask{plan: plan, runtime: t}
	if !t.canEnter() || n.waitingEnter != 0 {
		t.waitingEnter = true
		n.waitingEnter++
	}
	t.previous = s.tail
	if s.tail != nil {
		s.tail.next = t
	} else {
		s.head = t
	}
	s.tail = t
	s.live++
	return nil
}

func (in *Instance) startTask(c *vm.Caller, n *namespace, plan *validate.CanonicalFunction, entry vm.Extern, args taskArguments, resolve taskResolution) (*componentTask, error) {
	t, err := in.makeTask(c, n, plan, entry, args, resolve)
	if err != nil {
		return nil, err
	}
	if !t.waitingEnter && t.ready() {
		if err := t.resume(c); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (t *componentTask) ready() bool {
	if t.running || t.exited {
		return false
	}
	if !t.started {
		return t.cancelRequested || t.canEnter()
	}
	if t.needsExclusive() && t.n.exclusive != nil && t.n.exclusive != t {
		return false
	}
	if t.work != nil && t.work.control != nil && t.work.control.requested.Load() && !t.cancelRequested {
		return true
	}
	if t.host != nil {
		return t.host.completion != nil && t.host.completion.ready()
	}
	if t.core != nil {
		return t.core.Ready()
	}
	return t.cancelRequested && !t.cancelDelivered || t.waiting == nil || t.waiting.ready != nil
}

func bindResourceCaller(codec *canonical.Codec, c *vm.Caller) {
	if codec != nil {
		if r, ok := codec.Resources.(*resourceCodec); ok {
			r.core = c
		}
	}
}
func (t *componentTask) resolve(c *vm.Caller, value *Value, cancelled bool) error {
	if t.work != nil {
		if t.work.done == nil {
			return nil
		}
		return t.host.invokeDone(c, t.work.done, cancelled)
	}
	if t.sourceRead != nil {
		return t.sourceRead.resolve(c, value, cancelled)
	}
	if t.onResolve != nil {
		return t.onResolve(c, value, cancelled)
	}
	return nil
}
func (t *componentTask) leaveWait() {
	if t.waiting != nil {
		t.waiting.waiters--
		t.waiting = nil
	}
}
func (t *componentTask) releaseExclusive() {
	if t.n.exclusive == t {
		t.n.exclusive = nil
	}
}

func (t *componentTask) finish(c *vm.Caller, failed error) error {
	if t.exited {
		return failed
	}
	t.leaveWait()
	t.releaseExclusive()
	pending := t.pendingCleanup
	t.pendingCleanup = nil
	if t.waitingEnter {
		t.n.waitingEnter--
		t.waitingEnter = false
	}
	t.exited = true
	s := t.in.tasks
	if t.previous != nil {
		t.previous.next = t.next
	} else {
		s.head = t.next
	}
	if t.next != nil {
		t.next.previous = t.previous
	} else {
		s.tail = t.previous
	}
	s.live--
	t.previous, t.next, t.args, t.onResolve = nil, nil, nil, nil
	core, host, returned, parameters := t.core, t.host, t.task.returned, t.task.parameters
	t.core, t.host, t.task.returned, t.task.parameters = nil, nil, nil, nil
	if failed != nil && t.started && t.task.plan != nil {
		t.n.failed = true
	}
	if host != nil {
		host.cancelOnly()
	}
	guard := cleanupGuard{}
	if core != nil {
		guard.run(func() { c.Abort(core) })
	}
	if pending != nil {
		guard.run(pending)
	}
	if sr := t.sourceRead; sr != nil && !sr.aborted {
		guard.run(sr.cleanup)
	}
	t.sourceRead = nil
	if host != nil {
		guard.run(func() { failed = host.finish(c, failed == nil, failed) })
	}
	for _, codec := range []*canonical.Codec{returned, parameters} {
		if codec != nil {
			guard.run(func() { bindResourceCaller(codec, c); failed = finishResources(codec, failed == nil, failed) })
		}
	}
	if (failed != nil || guard.panicked != nil) && t.started && t.task.plan != nil {
		t.n.failed = true
	}
	if t.work != nil {
		state := t.work
		t.work = nil
		guard.run(func() { state.finish(c, t.in) })
	}
	guard.finish()
	if !t.running {
		in, sp, rp := t.in, t.schedPool, t.readPool
		t.schedPool, t.readPool = nil, nil
		var gp *guestComponentTask
		if !t.guestPinned {
			gp = t.guestPool
			t.guestPool = nil
		}
		in.recycleTask(gp, sp, rp)
	}
	return failed
}

func (t *componentTask) requestCancel(c *vm.Caller) error {
	t.cancelRequested = true
	if !t.started {
		return t.resume(c)
	}
	if t.host != nil {
		t.host.cancelHost()
		if t.host.completion != nil && t.host.completion.ready() {
			return t.resume(c)
		}
		return nil
	}
	if !t.started || t.task.plan != nil && t.task.plan.Callback != nil && t.core == nil && t.ready() {
		return t.resume(c)
	}
	return nil
}

func (t *componentTask) resume(c *vm.Caller) (err error) {
	t.syncCancellation()
	t.running = true
	previous, entered := t.n.task, t.n.entered
	t.n.task, t.n.entered = &t.task, true
	complete := false
	defer func() {
		panicked := recover()
		t.running = false
		t.n.task, t.n.entered = previous, entered
		if !complete {
			guard := cleanupGuard{panicked: panicked}
			guard.run(func() { err = t.finish(c, errors.Join(wasm.ErrTrap, err)) })
			guard.finish()
		} else if panicked != nil {
			panic(panicked)
		}
		if t.exited {
			in, sp, rp := t.in, t.schedPool, t.readPool
			t.schedPool, t.readPool = nil, nil
			var gp *guestComponentTask
			if !t.guestPinned {
				gp = t.guestPool
				t.guestPool = nil
			}
			in.recycleTask(gp, sp, rp)
		}
	}()
	if !t.started {
		if t.waitingEnter {
			t.waitingEnter = false
			t.n.waitingEnter--
		}
		if t.cancelRequested {
			t.task.resolved = true
			if err = t.resolve(c, nil, true); err != nil {
				return err
			}
			complete = true
			return t.finish(c, nil)
		}
		if t.needsExclusive() {
			t.n.exclusive = t
		}
	}
	if t.hostFunction != nil {
		if err = t.resumeHost(c); err != nil {
			return err
		}
		complete = true
		if t.task.resolved {
			return t.finish(c, nil)
		}
		return nil
	}
	plan := t.task.plan
	if !t.started {
		args, failed := t.args(c)
		if failed != nil {
			return failed
		}
		t.args = nil
		t.started = true
		codec := t.in.initResourceCodecState(&t.codecs.param, c, t.n, plan, true)
		t.task.parameters = codec
		for i, p := range plan.Type.Parameters {
			if err = codec.Validate(p.Type, args[i]); err != nil {
				return err
			}
		}
		if codec.Resources != nil {
			if err = codec.PrepareParameters(plan.Type.Parameters, args); err != nil {
				return err
			}
		}
		var slotBuf [canonical.MaxFlatParams]canonical.Slot
		slots, failed := lowerParametersInto(codec, plan, args, slotBuf[:0])
		if failed != nil {
			return failed
		}
		var argSlice []vm.Value
		if t.guestPool != nil {
			argSlice = vmValuesInto(slots, t.guestPool.argBuf[:0])
		} else {
			var argBuf [canonical.MaxFlatParams]vm.Value
			argSlice = vmValuesInto(slots, argBuf[:0])
		}
		t.core, err = c.Start(t.entry, argSlice)
		if t.guestPool != nil {
			clear(t.guestPool.argBuf[:len(argSlice)])
		}
		if err != nil {
			return err
		}
	} else if t.core == nil {
		if t.needsExclusive() {
			t.n.exclusive = t
		}
		var event [3]uint32
		if t.cancelRequested && !t.cancelDelivered {
			t.cancelDelivered = true
			event[0] = 6
		} else if t.waiting != nil {
			event, err = t.waiting.poll(c)
			if err != nil {
				return err
			}
		}
		t.leaveWait()
		eventArgs := [3]vm.Value{vm.I32(event[0]), vm.I32(event[1]), vm.I32(event[2])}
		t.core, err = c.Start(t.n.items[model.CoreFunctionSort][*plan.Callback].core, eventArgs[:])
		if err != nil {
			return err
		}
	}
	called, done, err := c.Poll(t.core)
	if err != nil {
		return err
	}
	if !done {
		complete = true
		return nil
	}
	t.core = nil
	if !plan.Async {
		codec := t.task.parameters
		t.in.configureCodecState(codec, &t.codecs.param, c, t.n, plan, false)
		bindResourceCaller(codec, c)
		t.task.result, err = liftResult(codec, plan, called.Values)
		if err != nil {
			return err
		}
		if err = returnBorrows(codec); err != nil {
			return err
		}
		t.task.resolved = true
		if err = t.resolve(c, t.task.result, false); err != nil {
			return err
		}
		if plan.PostReturn != nil {
			t.n.blocked = true
			_, err = c.Call(t.n.items[model.CoreFunctionSort][*plan.PostReturn].core, called.Values)
			t.n.blocked = false
			if err != nil {
				return err
			}
		}
		complete = true
		return t.finish(c, nil)
	}
	if plan.Callback == nil {
		if !t.task.resolved {
			return wasm.ErrTrap
		}
		complete = true
		return t.finish(c, nil)
	}
	t.releaseExclusive()
	bits, _, _ := called.Values[0].Bits()
	packed := uint32(bits)
	switch packed & 15 {
	case 0:
		if !t.task.resolved {
			return wasm.ErrTrap
		}
		complete = true
		return t.finish(c, nil)
	case 1:
	case 2:
		t.waiting, err = t.in.waitableSet(t.n, packed>>4)
		if err != nil {
			return err
		}
		t.waiting.waiters++
	default:
		return wasm.ErrTrap
	}
	complete = true
	return nil
}

func liftResult(codec *canonical.Codec, plan *validate.CanonicalFunction, values []vm.Value) (*Value, error) {
	if plan.Type.Result == nil {
		return nil, nil
	}
	var v Value
	var err error
	if plan.ABI.ResultMemory != nil {
		ptr, _, _ := values[0].Bits()
		v, err = codec.Load(plan.Type.Result, ptr)
	} else {
		var slots []canonical.Slot
		slots, err = flatValues(values)
		if err == nil {
			v, err = codec.LiftFlat(plan.Type.Result, slots)
		}
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (in *Instance) stepTasks(c *vm.Caller) (bool, error) {
	if err := in.flushSourceCleanup(c); err != nil {
		return false, err
	}
	if in.tasks == nil {
		return false, nil
	}
	for t := in.tasks.head; t != nil; t = t.next {
		if t.ready() {
			if t != in.tasks.tail {
				if t.previous != nil {
					t.previous.next = t.next
				} else {
					in.tasks.head = t.next
				}
				t.next.previous = t.previous
				t.previous, t.next = in.tasks.tail, nil
				in.tasks.tail.next, in.tasks.tail = t, t
			}
			return true, t.resume(c)
		}
	}
	return false, nil
}
func (in *Instance) awaitTasks(c *vm.Caller, ready func() bool) error {
	return in.awaitTasksContext(c, c.Context(), ready)
}

func (in *Instance) externalProgressPossible() bool {
	if in.tasks == nil || in.tasks.head == nil {
		return true
	}
	for t := in.tasks.head; t != nil; t = t.next {
		// Host completions include asynchronous sources and scheduled IO. Their
		// producers may wake the scheduler independently of guest execution.
		if t.hostFunction != nil {
			return true
		}
	}
	return false
}

func (in *Instance) awaitTasksContext(c *vm.Caller, ctx context.Context, ready func() bool) error {
	return in.awaitTasksContexts(c, ctx, nil, nil, ready, nil)
}

// Preserve the callback and optional operation cancellations independently.
// Context channels are needed only while actually blocking; ready transfers
// do not allocate a child context or register propagation callbacks.
func (in *Instance) awaitTasksContexts(c *vm.Caller, ctx, parent context.Context, parentHost *hostCall, ready func() bool, signal <-chan struct{}) error {
	var watched bool
	var stopCtx, stopParent, stopCaller func() bool
	defer func() {
		if stopCaller != nil {
			stopCaller()
		}
		if stopParent != nil {
			stopParent()
		}
		if stopCtx != nil {
			stopCtx()
		}
	}()
	checkCanceled := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if parentHost != nil && parentHost.canceled {
			return context.Canceled
		}
		if parent != nil {
			if err := parent.Err(); err != nil {
				return err
			}
		}
		if err := c.Context().Err(); err != nil {
			return err
		}
		return nil
	}
	for !ready() {
		if err := checkCanceled(); err != nil {
			return err
		}
		progress, err := in.stepTasks(c)
		if err != nil {
			return err
		}
		if !progress {
			if ready() {
				return nil
			}
			if signal == nil && !in.externalProgressPossible() {
				return fmt.Errorf("%w: component deadlock: no runnable task or external producer", wasm.ErrTrap)
			}
			sched := in.scheduler()
			if !watched {
				watched = true
				notify := sched.wakeNotify
				callerCtx := c.Context()
				stopCtx = afterCancel(ctx, notify)
				if parent != nil && parent != ctx {
					stopParent = afterCancel(parent, notify)
				}
				if callerCtx != ctx && callerCtx != parent {
					stopCaller = afterCancel(callerCtx, notify)
				}
				// Re-check after subscribing so cancellation racing before
				// registration cannot strand the wait.
				if err := checkCanceled(); err != nil {
					return err
				}
			}
			if signal != nil {
				select {
				case <-signal:
					return nil
				case <-sched.wake:
				}
			} else {
				<-sched.wake
			}
		}
	}
	return nil
}
func (in *Instance) finishTasks(c *vm.Caller, failed *error, complete *bool) {
	guard := cleanupGuard{panicked: recover()}
	if in.tasks == nil {
		guard.run(func() {
			if err := in.flushSourceCleanup(c); *failed == nil {
				*failed = err
			}
		})
		guard.finish()
		return
	}
	if (!*complete || guard.panicked != nil) && *failed == nil {
		*failed = wasm.ErrTrap
	}
	if *failed == nil {
		guard.run(func() { *failed = in.awaitTasks(c, func() bool { return in.tasks.live == 0 }) })
	}
	if guard.panicked != nil && *failed == nil {
		*failed = wasm.ErrTrap
	}
	for in.tasks.head != nil {
		task := in.tasks.head
		guard.run(func() { task.finish(c, wasm.ErrTrap) })
	}
	for in.tasks.ends != nil {
		end := in.tasks.ends
		if *failed != nil {
			guard.run(end.abort)
		} else {
			end.unlink()
		}
	}
	if *failed != nil {
		for in.tasks.subtasks != nil {
			sub := in.tasks.subtasks
			guard.run(func() { sub.abort(c) })
		}
		for in.tasks.sets != nil {
			set := in.tasks.sets
			for set.head != nil {
				set.head.join(nil)
			}
			set.unlink()
			set.n.handles.RemoveOpaque(set.id)
			in.releaseWaitableSet(set)
		}
	}
	// Handles can survive a successful call. Detach their list links before
	// the next call starts using the same scheduler storage.
	for in.tasks.sets != nil {
		in.tasks.sets.unlink()
	}
	for in.tasks.subtasks != nil {
		in.tasks.subtasks.unlink()
	}
	in.taskSched = taskScheduler{}
	in.tasks = nil
	guard.run(func() {
		if err := in.flushSourceCleanup(c); *failed == nil {
			*failed = err
		}
	})
	guard.finish()
}
