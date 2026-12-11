package component

import (
	"context"

	"github.com/cpunion/wasmvm/internal/component/canonical"
	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Resource is opaque. Copying its Go representation copies the capability,
// not ownership; a move or drop invalidates all copies of that capability.
type Resource = canonical.Reference

type resourceCodec struct {
	in            *Instance
	core          *vm.Caller
	n             *namespace
	scope         *canonical.BorrowScope
	inlineCreated [6]*Resource
	inlineLowered [2]ownedHandle
	created       []*Resource
	escaped       []*Resource
	seen          referenceSet
	borrows       uint32
	lowered       []ownedHandle
}

func (r *resourceCodec) addCreated(ref *Resource) {
	if r.created == nil {
		r.created = r.inlineCreated[:0]
	}
	r.created = append(r.created, ref)
}

func (r *resourceCodec) addLowered(h ownedHandle) {
	if r.lowered == nil {
		r.lowered = r.inlineLowered[:0]
	}
	r.lowered = append(r.lowered, h)
}

type ownedHandle struct {
	table      *canonical.Resources
	rt         *resourceType
	id         uint32
	end        *asyncEnd
	generation uint64
}

func (r *resourceCodec) declaration(t *model.Type) (*resourceType, error) {
	rt := r.n.resources[t.ResourceID]
	if rt == nil || rt.instance != r.in {
		return nil, vm.ErrType
	}
	return rt, nil
}

func (r *resourceCodec) borrowScope() *canonical.BorrowScope {
	if r.scope == nil {
		r.scope = r.in.borrowScopes.New(r.in.config.MaxResources)
	}
	return r.scope
}

func (r *resourceCodec) inspect(t *model.Type, v Value) (*resourceType, *canonical.Resources, uint32, error) {
	rt, err := r.declaration(t)
	if err != nil {
		return nil, nil, 0, err
	}
	table, identity, id, owner, borrow, err := canonical.ReferenceInfo(v.Resource)
	if err != nil {
		return nil, nil, 0, err
	}
	if owner != rt || identity != rt.identity {
		return nil, nil, 0, vm.ErrType
	}
	if t.Kind == model.Own {
		if borrow || table != r.in.hostResources {
			return nil, nil, 0, vm.ErrType
		}
		err = table.CheckOwn(identity, id)
	} else {
		_, err = table.Rep(identity, id)
	}
	return rt, table, id, err
}

func (r *resourceCodec) Validate(t *model.Type, v Value) error {
	if asyncValueType(t) {
		_, err := r.asyncReference(t, v)
		return err
	}
	_, _, _, err := r.inspect(t, v)
	return err
}

func (r *resourceCodec) Lift(t *model.Type, id uint32) (Value, error) {
	if asyncValueType(t) {
		return r.liftAsync(t, id)
	}
	if t.Kind == model.ErrorContext {
		return r.n.handles.ErrorContext(id)
	}
	rt, err := r.declaration(t)
	if err != nil {
		return Value{}, err
	}
	if t.Kind == model.Borrow {
		_, err = r.borrowScope().Lift(r.n.handles, rt.identity, id)
		if err != nil {
			return Value{}, err
		}
		return Value{Resource: r.in.references.New(r.n.handles, rt.identity, id, rt, r.scope)}, nil
	}
	rep, err := r.n.handles.Take(rt.identity, id)
	if err != nil {
		return Value{}, err
	}
	id, err = r.in.hostResources.New(rt.identity, rep)
	if err != nil {
		return Value{}, err
	}
	ref := r.in.references.New(r.in.hostResources, rt.identity, id, rt, nil)
	r.addCreated(ref)
	return Value{Resource: ref}, nil
}

func (r *resourceCodec) Lower(t *model.Type, v Value) (uint64, error) {
	if asyncValueType(t) {
		id, err := r.lowerAsync(t, v)
		return uint64(id), err
	}
	if t.Kind == model.ErrorContext {
		id, err := r.n.handles.AddErrorContext(v)
		if err == nil {
			r.addLowered(ownedHandle{table: r.n.handles, id: id, generation: r.n.handles.EntryGeneration(id)})
		}
		return uint64(id), err
	}
	rt, table, id, err := r.inspect(t, v)
	if err != nil {
		return 0, err
	}
	if t.Kind == model.Borrow {
		rep, err := r.borrowScope().Lift(table, rt.identity, id)
		if err != nil {
			return 0, err
		}
		if rt.owner == r.n {
			return rep, nil
		}
		id, err := r.scope.Lower(r.n.handles, rt.identity, rep)
		return uint64(id), err
	}
	rep, err := table.Take(rt.identity, id)
	if err != nil {
		return 0, err
	}
	canonical.InvalidateReference(v.Resource)
	id, err = r.n.handles.New(rt.identity, rep)
	if err == nil {
		r.addLowered(ownedHandle{table: r.n.handles, rt: rt, id: id, generation: r.n.handles.EntryGeneration(id)})
	}
	return uint64(id), err
}

func (r *resourceCodec) Accept(t *model.Type, v Value, commit bool) (Value, error) {
	if asyncValueType(t) {
		return r.acceptAsync(t, v, commit)
	}
	rt, table, id, err := r.inspect(t, v)
	if err != nil {
		return Value{}, err
	}
	if !commit {
		if !r.seen.add(canonical.ReferenceKey(v.Resource), t.Kind) {
			return Value{}, vm.ErrType
		}
		if t.Kind == model.Borrow {
			if r.borrows >= r.in.config.MaxResources {
				return Value{}, wasm.ErrLimit
			}
			r.borrows++
		}
		return v, nil
	}
	if t.Kind == model.Borrow {
		if _, err := r.borrowScope().Lift(table, rt.identity, id); err != nil {
			return Value{}, err
		}
		return Value{Resource: r.in.references.New(table, rt.identity, id, rt, r.scope)}, nil
	}
	ref, err := r.in.references.Move(v.Resource)
	if err != nil {
		return Value{}, err
	}
	r.addCreated(ref)
	return Value{Resource: ref}, nil
}

// finishSuccess handles the common error-free completion without installing a
// defer/recover frame. If ending the borrow scope reports escaped borrows, it
// returns (ended, false) so the caller runs rollback under a panic guard.
func (r *resourceCodec) finishSuccess() (error, bool) {
	scope := r.scope
	r.scope = nil
	if scope != nil {
		if ended := scope.End(); ended != nil {
			return ended, false
		}
	}
	created, lowered, escaped := r.created, r.lowered, r.escaped
	r.created, r.lowered, r.escaped = nil, nil, nil
	r.seen.reset()
	for _, ref := range escaped {
		r.in.publishReference(ref)
	}
	if created != nil {
		if len(created) <= len(r.inlineCreated) {
			clear(created)
		} else {
			clear(r.inlineCreated[:])
		}
	}
	if lowered != nil {
		if len(lowered) <= len(r.inlineLowered) {
			clear(lowered)
		} else {
			clear(r.inlineLowered[:])
		}
	}
	return nil, true
}

func (r *resourceCodec) finishRollback(err error) error {
	created, lowered := r.created, r.lowered
	r.created, r.lowered, r.escaped = nil, nil, nil
	r.seen.reset()
	defer func() {
		if created != nil {
			if len(created) <= len(r.inlineCreated) {
				clear(created)
			} else {
				clear(r.inlineCreated[:])
			}
		}
		if lowered != nil {
			if len(lowered) <= len(r.inlineLowered) {
				clear(lowered)
			} else {
				clear(r.inlineLowered[:])
			}
		}
	}()
	guard := cleanupGuard{}
	for _, ref := range created {
		guard.run(func() { r.in.cleanupResource(r.core, ref) })
	}
	for _, h := range lowered {
		guard.run(func() {
			if h.table.EntryGeneration(h.id) != h.generation {
				return
			}
			if h.end != nil {
				if h.end.table() == h.table && h.end.id == h.id {
					h.end.abort()
				}
				return
			}
			if h.rt == nil {
				h.table.DropErrorContext(h.id)
				return
			}
			if rep, failed := h.table.Take(h.rt.identity, h.id); failed == nil {
				r.in.cleanupRepresentation(r.core, h.rt, rep)
			}
		})
	}
	guard.finish()
	return err
}

func (r *resourceCodec) Finish(err error) error {
	if err == nil {
		ended, done := r.finishSuccess()
		if done {
			return nil
		}
		return r.finishRollback(ended)
	}
	scope := r.scope
	r.scope = nil
	if scope != nil {
		_ = scope.End()
	}
	return r.finishRollback(err)
}

func (in *Instance) discardResource(ref *Resource) {
	table, identity, id, owner, borrow, err := canonical.ReferenceInfo(ref)
	if err != nil || borrow || table != in.hostResources {
		return
	}
	rt, ok := owner.(*resourceType)
	if !ok || rt.instance != in {
		return
	}
	if _, err := table.Take(identity, id); err == nil {
		canonical.InvalidateReference(ref)
	}
}

func (in *Instance) dropResource(c *vm.Caller, ref *Resource) (err error) {
	defer in.finishSourceCleanup(c, &err)
	table, identity, id, owner, borrow, err := canonical.ReferenceInfo(ref)
	if err != nil {
		return err
	}
	rt, ok := owner.(*resourceType)
	if !ok || rt.instance != in || table != in.hostResources || borrow {
		return vm.ErrReference
	}
	if err := table.CheckOwn(identity, id); err != nil {
		return err
	}
	return table.DropWith(c.Context(), identity, id, func(_ context.Context, rep uint64) error {
		canonical.InvalidateReference(ref)
		return rt.destroy(c, rep)
	})
}

// DropResource consumes host ownership and invokes its defining destructor in
// the same Store. Use Caller.DropResource while a host callback is active.
func (in *Instance) DropResource(ctx context.Context, ref *Resource, options CallOptions) (uint64, error) {
	return in.store.WithCaller(ctx, options, func(c *vm.Caller) error { return in.dropResource(c, ref) })
}

func (c *Caller) DropResource(ref *Resource) error {
	if err := c.enter(); err != nil {
		return err
	}
	defer c.mu.Unlock()
	return c.instance.dropResource(c.core, ref)
}

func finishResources(codec *canonical.Codec, complete bool, err error) error {
	if !complete && err == nil {
		return codec.Finish(wasm.ErrTrap)
	}
	return codec.Finish(err)
}

func returnBorrows(codec *canonical.Codec) error {
	r, ok := codec.Resources.(*resourceCodec)
	if !ok || r.scope == nil {
		return nil
	}
	if err := r.scope.CheckReturned(); err != nil {
		return err
	}
	if err := r.scope.End(); err != nil {
		return err
	}
	r.scope = nil
	return nil
}

// Cleanup always consumes unpublished ownership. Host destructors still get a
// cancellation context; failed/canceled guest code is never reentered.
func (in *Instance) cleanupResource(core *vm.Caller, ref *Resource) (err error) {
	defer in.finishSourceCleanup(core, &err)
	table, identity, id, owner, borrow, err := canonical.ReferenceInfo(ref)
	if err != nil || borrow || table != in.hostResources {
		return nil
	}
	if end, ok := owner.(*asyncEnd); ok && end.in == in {
		defer canonical.InvalidateReference(ref)
		end.abort()
		return nil
	}
	rt, ok := owner.(*resourceType)
	if !ok || rt.instance != in {
		return nil
	}
	rep, err := table.Take(identity, id)
	if err != nil {
		return nil
	}
	canonical.InvalidateReference(ref)
	return in.cleanupRepresentation(core, rt, rep)
}

func (in *Instance) cleanupRepresentation(core *vm.Caller, rt *resourceType, rep uint64) (err error) {
	if core == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			err = wasm.ErrTrap
		}
	}()
	if rt.host != nil {
		return rt.destroyHost(core, rep)
	}
	if core.Context().Err() == nil && !rt.owner.failed && !rt.owner.blocked {
		return rt.destroy(core, rep)
	}
	return nil
}

// Only accepted host parameters can escape through a successful imported effect.
// Results remain unpublished until the caller's canonical handoff succeeds.
func (r *resourceCodec) ParametersAccepted() {
	// created only appends until Finish. A fixed-length view retains exactly
	// the accepted prefix even when result ownership grows or reallocates it.
	r.escaped = r.created
}

// Most ownership transactions contain a few capabilities. Keep up to four
// inline in the transaction; additional identities retain the ordinary map and
// its duplicate-own / mixed-own-borrow checks. Repeated borrows remain legal.
type referenceEntry struct {
	key  any
	kind model.Kind
}

type referenceSet struct {
	inline [6]referenceEntry
	count  uint8
	rest   map[any]model.Kind
}

func (r *resourceCodec) reset() {
	r.in, r.core, r.n, r.scope = nil, nil, nil, nil
	if r.created != nil {
		if len(r.created) <= len(r.inlineCreated) {
			clear(r.created)
		} else {
			clear(r.inlineCreated[:])
		}
		r.created = nil
	}
	if r.lowered != nil {
		if len(r.lowered) <= len(r.inlineLowered) {
			clear(r.lowered)
		} else {
			clear(r.inlineLowered[:])
		}
		r.lowered = nil
	}
	r.escaped = nil
	r.seen.reset()
	r.borrows = 0
}

func (s *referenceSet) reset() {
	if s.count != 0 {
		clear(s.inline[:s.count])
		s.count = 0
	}
	s.rest = nil
}

func (s *referenceSet) add(key any, kind model.Kind) bool {
	for i := range int(s.count) {
		if s.inline[i].key == key {
			return s.inline[i].kind == model.Borrow && kind == model.Borrow
		}
	}
	if s.rest != nil {
		if previous := s.rest[key]; previous != 0 {
			return previous == model.Borrow && kind == model.Borrow
		}
	}
	if int(s.count) < len(s.inline) {
		s.inline[s.count] = referenceEntry{key: key, kind: kind}
		s.count++
		return true
	}
	if s.rest == nil {
		s.rest = map[any]model.Kind{}
	}
	s.rest[key] = kind
	return true
}
