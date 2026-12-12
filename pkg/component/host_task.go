package component

import (
	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/pkg/vm"
)

func (in *Instance) startHostTask(c *vm.Caller, f *Function, args taskArguments, resolve taskResolution) (*componentTask, error) {
	t, err := in.makeTask(c, f.scope, nil, vm.Extern{}, args, resolve)
	if err != nil {
		return nil, err
	}
	t.hostFunction = f
	if !t.waitingEnter && t.ready() {
		if err := t.resume(c); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (t *componentTask) resumeHost(c *vm.Caller) error {
	if err := c.Context().Err(); err != nil {
		return err
	}

	var ready bool
	var resolve func(*Caller) (*Value, error)
	var pendingRead *pendingHostRead
	var readTarget *ReadCompletion
	var cancelled bool
	var err error
	if !t.started {
		h := t.host
		if h == nil {
			var args []Value
			if t.args != nil {
				args, err = t.args(c)
				if err != nil {
					return err
				}
				t.args = nil
			}
			var storage *resourceHostCall
			if t.sourceRead != nil {
				storage = &t.sourceRead.host
			}
			h, err = t.hostFunction.hostParameters(c, args, false, storage)
			t.host = h
			if err != nil {
				return err
			}
		}
		t.started = true
		h.baseCtx = c.Context()
		if t.work != nil && t.work.control != nil {
			h.ensureContext()
			t.work.control.bind(h.callCtx.cancel)
		}

		var p *HostCompletion
		if t.work != nil && t.work.start != nil {
			p, err = h.startWith(c, t.work.startWork)
		} else if t.sourceRead != nil {
			p, err = h.startWith(c, t.sourceRead.start)
		} else {
			p, err = h.start(c)
		}
		if err != nil {
			return err
		}
		t.syncCancellation()
		if p == nil {
			return vm.ErrType
		}
		h.completion = p
		if h.canceled && p.cancelWithHost {
			_ = p.Cancelled()
		}
		if resolve, pendingRead, readTarget, cancelled, ready, err = p.pollResult(t.in.scheduler().wake, true); err != nil {
			return err
		}
	} else {
		resolve, pendingRead, readTarget, cancelled, ready, err = t.host.completion.pollResult(nil, false)
		if err != nil {
			return err
		}
	}
	h := t.host
	if !ready {
		return nil
	}
	if cancelled {
		// Cancellation can arrive after resume's initial snapshot but before the
		// producer publishes this acknowledgement. Synchronize after the handoff.
		t.syncCancellation()
		if err := c.Context().Err(); err != nil {
			return err
		}
		if !t.cancelRequested {
			return vm.ErrType
		}
		t.task.resolved = true
		if err := t.resolve(c, nil, true); err != nil {
			return err
		}
		h.finish(c, false, nil)
		return nil
	}
	var value *Value
	if pendingRead != nil {
		value, err = h.invokeRead(c, pendingRead)
	} else if readTarget != nil {
		value, err = h.invokeReadCompletion(c, readTarget)
	} else {
		value, err = h.invoke(c, resolve)
	}
	if err != nil {
		return err
	}
	if t.sourceRead != nil && t.sourceRead.completion != nil && t.sourceRead.completion.lease != nil {
		if t.sourceRead.r.typ.Kind != model.Stream || t.sourceRead.r.typ.Element == nil || t.sourceRead.r.typ.Element.Kind != model.U8 {
			t.sourceRead.completion.releaseLease()
			return vm.ErrType
		}
		if err = h.acceptByteSlice(uint64(len(t.sourceRead.completion.lease.Bytes))); err != nil {
			t.sourceRead.completion.releaseLease()
			return err
		}
		t.task.resultValue = Value{}
		value = &t.task.resultValue
	} else {
		if err = h.acceptInto(value, &t.task.resultValue); err != nil {
			return err
		}
		if value != nil {
			value = &t.task.resultValue
		}
	}
	t.task.result, t.task.resolved = value, true
	if err := t.resolve(c, value, false); err != nil {
		return err
	}
	return h.finish(c, true, nil)
}
