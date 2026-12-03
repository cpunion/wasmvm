package state

import (
	"encoding/binary"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/memory"
	"github.com/cpunion/wasmvm/internal/engine/value"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Publish makes a successfully initialized instance a Store-lifetime root.
// The caller must finish its start function before publication.
func (s *Store) Publish(in *Instance) error {
	if s.closed {
		return wasm.ErrClosed
	}
	if in == nil || in.Owner != s || in.disposed {
		return ErrReference
	}
	in.published = true
	return nil
}

// HasUnpublished reports whether any instance can still become unreachable.
// Published instances and host-owned objects remain Store-lifetime roots.
func (s *Store) HasUnpublished() bool {
	for _, in := range s.instances {
		if !in.published {
			return true
		}
	}
	return false
}

// CollectFailed reclaims unpublished instances unreachable from published
// instances, host-owned objects, explicit function roots, or active instances.
// It runs only at a serialized safepoint. The driver must supply every active
// or suspended frame's instance and every host-held function reference. Root
// discovery is iterative, so cycles and deep instance chains cannot recurse
// through the host stack. Imported effects are never rolled back.
func (s *Store) CollectFailed(functionRoots []uint64, active []*Instance) {
	roots := make([]ReferenceValue, len(functionRoots))
	for i, ref := range functionRoots {
		roots[i] = ReferenceValue{wasm.FuncRef, value.Value{Lo: ref}}
	}
	s.CollectReferences(roots, active, nil)
}

// CollectReferences traverses the joint object/instance graph. External roots
// discovered through internalized references are handed back to the host.
func (s *Store) CollectReferences(roots []ReferenceValue, active []*Instance, external func(uint64)) {
	if s.closed {
		return
	}
	marked := make(map[*Instance]bool)
	queue := make([]*Instance, 0, len(active))
	objects := s.markObjects[:cap(s.markObjects)]
	pending := 0
	s.markObjects = nil
	mark := func(in *Instance) {
		if in != nil && in.Owner == s && !in.disposed && !marked[in] {
			marked[in] = true
			queue = appendValue(queue, in)
		}
	}
	markFunction := func(ref uint64) {
		if f, ok := s.Function(ref); ok {
			mark(f.Instance)
		}
	}
	visit := func(t wasm.ValueType, v value.Value) {
		if v.Lo == 0 {
			return
		}
		if t.IsFunctionReference() {
			markFunction(v.Lo)
			return
		}
		if v.Lo&heapTag != 0 {
			if slot := s.heapSlot(v.Lo); slot != nil && slot.Next&heapMarked == 0 {
				slot.Next |= heapMarked
				o := s.heapObjectAt(uint32(v.Lo))
				if pending == len(objects) {
					objects = appendValue(objects, o)
				} else {
					objects[pending] = o
				}
				pending++
			}
		} else if v.Lo&i31Tag != 0 {
		} else if v.Lo&externalTag != 0 {
			if external != nil {
				external(v.Lo &^ externalTag)
			}
		} else if t.IsExternalReference() && external != nil {
			external(v.Lo)
		}
	}
	for _, in := range s.instances {
		if in.published || len(s.allocating) != 0 {
			mark(in)
		}
	}
	for _, in := range active {
		mark(in)
	}
	for _, in := range s.allocating {
		mark(in)
	}
	for _, r := range roots {
		visit(r.Type, r.Value)
	}
	for _, r := range s.temporary {
		visit(r.Type, r.Value)
	}
	for _, t := range s.tables {
		if t.OwnerInstance == nil {
			for _, ref := range t.Values {
				visit(t.Type.Element, value.Value{Lo: ref})
			}
		}
	}
	for _, g := range s.globals {
		if g != nil && g.OwnerInstance == nil {
			visit(g.Type.Value, g.Value)
		}
	}
	ih := 0
	for ih < len(queue) || pending != 0 {
		for ih < len(queue) {
			in := queue[ih]
			ih++
			for _, ref := range in.Functions {
				markFunction(ref)
			}
			for _, t := range in.Tags {
				mark(t.OwnerInstance)
			}
			for _, t := range in.Tables {
				mark(t.OwnerInstance)
			}
			for _, m := range in.Memories {
				mark(m.OwnerInstance)
			}
			for _, g := range in.Globals {
				if g != nil {
					mark(g.OwnerInstance)
				}
			}
			in.RetainedValues(visit)
		}
		for pending != 0 {
			// Retain only pending objects. Long chains need a small worklist,
			// while mark bits still deduplicate cycles and shared children.
			// Reuse slots without rebuilding a slice header for each object.
			pending--
			o := objects[pending]
			objects[pending] = nil

			if extra := s.existingObjectExtras(o); extra != nil {
				if extra.Tag != nil {
					mark(extra.Tag.OwnerInstance)
				} else {
					if extra.Continuation != nil {
						extra.Continuation.Visit(visit, mark)
					}
					if extra.Descriptor != 0 {
						visit(wasm.AnyRef, value.Value{Lo: extra.Descriptor})
					}
				}
			}
			layout := s.heapLayouts[o.Type]
			if layout.stride != 0 {
				if len(layout.references) != 0 {
					typ := layout.references[0].typ
					for i := uint32(0); i < o.Length; i++ {
						offset := uint64(i) * uint64(layout.stride)
						visit(typ, value.Value{Lo: heapReferenceAt(o, offset)})
					}
				}
			} else {
				for _, ref := range layout.references {
					visit(ref.typ, value.Value{Lo: heapReferenceAt(o, uint64(ref.offset))})
				}
			}
		}
	}
	if s.nativeHeap != nil {
		s.compactNativeHeap(true)
		s.sweepNativeEmpty()
	} else {
		for i := 1; i < len(s.heap); i++ {
			slot := &s.heap[i]
			if !slot.live() {
				continue
			}
			if slot.Next&heapMarked == 0 {
				s.releaseHeapObject(uint32(i), slot)
			} else {
				slot.Next &^= heapMarked
			}
		}
	}
	s.heapThreshold = max(1<<20, s.usage.HeapBytes*2)
	s.markObjects = objects[:0]

	kept := s.instances[:0]
	for _, in := range s.instances {
		if marked[in] {
			kept = appendValue(kept, in)
		} else {
			s.dispose(in)
		}
	}
	clear(s.instances[len(kept):])
	s.instances = kept
	// Never reuse an interior identity. Removing a suffix is safe because no
	// roots or executing frames reference any of the retired functions.
	for len(s.functions) > 1 && s.functions[len(s.functions)-1] == nil {
		s.functions = s.functions[:len(s.functions)-1]
	}
	s.sweepObjects()
}

// Admitted layouts enumerate only full eight-byte reference fields. Array
// positions are bounded by the initialized length, whose complete payload was
// quota/size checked on allocation. Trace exact field widths without rebuilding
// a variable payload slice and its checks for every object in the graph.
func heapReferenceAt(o *heapObject, offset uint64) uint64 {
	return binary.LittleEndian.Uint64((*[8]byte)(unsafe.Add(unsafe.Pointer(o.Data), uintptr(offset)))[:])
}

func (s *Store) dispose(in *Instance) {
	for _, ref := range in.Functions {
		if f, ok := s.Function(ref); ok && f.Instance == in {
			s.functions[ref] = nil
			s.usage.Functions--
		}
	}
	for i := range in.Data {
		in.DropData(uint32(i))
	}
	for i := range in.Elements {
		in.DropElement(uint32(i))
	}
	s.usage.Instances--
	in.disposed = true
	in.Compiled = nil
	in.Types = nil
	in.Functions = nil
	in.Tables = nil
	in.Memories = nil
	in.Globals = nil
	in.Tags = nil
	in.Elements = nil
	in.Data = nil
	in.Exports = nil
}

func (s *Store) sweepObjects() {
	tags := s.tags[:0]
	for _, t := range s.tags {
		if s.closed || t.OwnerInstance != nil && t.OwnerInstance.disposed {
			s.usage.Tags--
			t.Owner = nil
			t.OwnerInstance = nil
			t.Signature = module.FuncType{}
			t.TypeID = 0
		} else {
			tags = appendValue(tags, t)
		}
	}
	clear(s.tags[len(tags):])
	s.tags = tags
	tables := s.tables[:0]
	for _, t := range s.tables {
		if s.closed || t.OwnerInstance != nil && t.OwnerInstance.disposed {
			s.usage.Tables--
			s.usage.TableElements -= uint64(len(t.Values))
			t.release()
			t.maximum = 0
			t.Owner = nil
			t.OwnerInstance = nil
		} else {
			tables = appendValue(tables, t)
		}
	}
	clear(s.tables[len(tables):])
	s.tables = tables
	memories := s.memories[:0]
	for _, m := range s.memories {
		if s.closed || m.OwnerInstance != nil && m.OwnerInstance.disposed {
			s.usage.Memories--
			if m.Shared() {
				s.reservedShared -= m.ReservationPages()
			} else {
				s.usage.MemoryPages -= memory.QuotaPages(m.Limits(), m.Pages())
			}
			m.Release()
			m.Owner = nil
			m.OwnerInstance = nil
		} else {
			memories = appendValue(memories, m)
		}
	}
	clear(s.memories[len(memories):])
	s.memories = memories
	globals := s.globals[:0]
	for _, g := range s.globals {
		if s.closed || g.OwnerInstance != nil && g.OwnerInstance.disposed {
			s.usage.Globals--
			g.Value = value.Value{}
			g.Owner = nil
			g.OwnerInstance = nil
		} else {
			globals = appendValue(globals, g)
		}
	}
	clear(s.globals[len(globals):])
	s.globals = globals
}

// RetainedValues visits host-object and surviving instance reference roots.
// The driver adds execution roots and explicit host roots before collection.
func (s *Store) RetainedValues(visit func(wasm.ValueType, value.Value)) {
	for _, in := range s.instances {
		in.RetainedValues(visit)
	}
	for _, t := range s.tables {
		if t.OwnerInstance == nil {
			for _, ref := range t.Values {
				visit(t.Type.Element, value.Value{Lo: ref})
			}
		}
	}
	for _, g := range s.globals {
		if g != nil && g.OwnerInstance == nil && g.Type.Value.IsReference() {
			visit(g.Type.Value, g.Value)
		}
	}
}

// Close releases all backing storage and host callback objects. This internal
// operation requires the embedding driver to have drained execution leases;
// the public nonblocking close request is a separate synchronization layer.
func (s *Store) Close() {
	if s.closed {
		return
	}
	s.closed = true
	for _, in := range s.instances {
		s.dispose(in)
	}
	s.sweepObjects()
	clear(s.functions)
	s.functions = nil
	s.instances = nil
	s.tables = nil
	s.memories = nil
	s.globals = nil
	s.tags = nil
	s.registry = module.TypeRegistry{}
	for i := 1; i < len(s.heap); i++ {
		s.releaseObject(uint32(i))
	}
	s.heap = nil
	s.heapObjects = nil
	s.markObjects = nil
	if s.nativeHeap != nil {
		s.nativeHeap.close()
	}
	s.heapLayouts = nil
	s.heapFree = 0
	s.temporary = nil
	s.allocating = nil
	s.HeapSafepoint = nil
	s.usage = Usage{}
}
