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
	marked := s.markInstances
	if marked == nil {
		marked = make(map[*Instance]bool, max(1, len(s.instances)))
		s.markInstances = marked
	} else {
		clear(marked)
	}
	queue := s.markQueue[:0]
	objects := s.markObjects[:cap(s.markObjects)]
	pending := 0
	s.markObjects = nil
	heap := s.heap
	heapLen := uint64(len(heap))
	var headers []heapObject
	if s.nativeHeap != nil && len(s.nativeHeap.views) != 0 {
		headers = unsafe.Slice((*heapObject)(unsafe.Pointer(unsafe.SliceData(s.nativeHeap.views))), len(s.nativeHeap.views)/4)
	}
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
			index := uint32(v.Lo)
			if index != 0 && uint64(index) < heapLen {
				slot := &heap[index]
				if slot.Generation == uint32(v.Lo>>32) && slot.Next&heapMarked == 0 {
					slot.Next |= heapMarked
					var o *heapObject
					if headers != nil {
						o = &headers[index]
					} else {
						o = s.heapObjectAt(index)
					}
					if pending == len(objects) {
						objects = appendValue(objects, o)
					} else {
						objects[pending] = o
					}
					pending++
				}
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
		layouts := s.heapLayouts
		lastType := ^uint32(0)
		var lastLayout *heapLayout
		lastSingleHeapRef := false
		var lastRefOffset uint64
		for pending != 0 {
			// Retain only pending objects. Long chains need a small worklist,
			// while mark bits still deduplicate cycles and shared children.
			// Reuse slots without rebuilding a slice header for each object.
			pending--
			o := objects[pending]
			objects[pending] = nil
			idx := uint32(o.Ref)
			for {
				if idx != 0 && heap[idx].Next&heapHasExtra != 0 {
					extra := &s.heapObjects[uint64(idx)/heapObjectsPerPage].extras[uint64(idx)%heapObjectsPerPage]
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
				if o.Type != lastType {
					lastType = o.Type
					lastLayout = layouts[lastType]
					lastSingleHeapRef = lastLayout.stride == 0 && len(lastLayout.references) == 1 && !lastLayout.references[0].typ.IsFunctionReference() && !lastLayout.references[0].typ.IsExternalReference()
					if lastSingleHeapRef {
						lastRefOffset = uint64(lastLayout.references[0].offset)
					}
				}
				if lastSingleHeapRef {
					if headers != nil {
						nextObj, nextIdx, cont := traceSingleHeapRefChain(o, heap, headers, lastType, lastRefOffset, external)
						if cont {
							o = nextObj
							idx = nextIdx
							continue
						}
						break
					}
					v := heapReferenceAt(o, lastRefOffset)
					if v&heapTag != 0 {
						childIdx := uint32(v)
						if childIdx != 0 && uint64(childIdx) < heapLen {
							slot := &heap[childIdx]
							if slot.Generation == uint32(v>>32) && slot.Next&heapMarked == 0 {
								slot.Next |= heapMarked
								idx = childIdx
								o = s.heapObjectAt(childIdx)
								continue
							}
						}
					} else if v&externalTag != 0 && v&i31Tag == 0 && external != nil {
						external(v &^ externalTag)
					}
					break
				}
				if lastLayout.stride != 0 {
					if len(lastLayout.references) != 0 {
						typ := lastLayout.references[0].typ
						stride := uint64(lastLayout.stride)
						if !typ.IsFunctionReference() && !typ.IsExternalReference() {
							base := unsafe.Pointer(o.Data)
							for i := uint32(0); i < o.Length; i++ {
								v := binary.LittleEndian.Uint64((*[8]byte)(unsafe.Add(base, uintptr(uint64(i)*stride)))[:])
								if v&heapTag != 0 {
									childIdx := uint32(v)
									if childIdx != 0 && uint64(childIdx) < heapLen {
										slot := &heap[childIdx]
										if slot.Generation == uint32(v>>32) && slot.Next&heapMarked == 0 {
											slot.Next |= heapMarked
											var child *heapObject
											if headers != nil {
												child = &headers[childIdx]
											} else {
												child = s.heapObjectAt(childIdx)
											}
											if pending == len(objects) {
												objects = appendValue(objects, child)
											} else {
												objects[pending] = child
											}
											pending++
										}
									}
								} else if v&externalTag != 0 && v&i31Tag == 0 && external != nil {
									external(v &^ externalTag)
								}
							}
						} else {
							for i := uint32(0); i < o.Length; i++ {
								visit(typ, value.Value{Lo: heapReferenceAt(o, uint64(i)*stride)})
							}
						}
					}
				} else {
					for _, ref := range lastLayout.references {
						v := heapReferenceAt(o, uint64(ref.offset))
						if v == 0 {
							continue
						}
						if !ref.typ.IsFunctionReference() && v&heapTag != 0 {
							childIdx := uint32(v)
							if childIdx != 0 && uint64(childIdx) < heapLen {
								slot := &heap[childIdx]
								if slot.Generation == uint32(v>>32) && slot.Next&heapMarked == 0 {
									slot.Next |= heapMarked
									var child *heapObject
									if headers != nil {
										child = &headers[childIdx]
									} else {
										child = s.heapObjectAt(childIdx)
									}
									if pending == len(objects) {
										objects = appendValue(objects, child)
									} else {
										objects[pending] = child
									}
									pending++
								}
							}
							continue
						}
						visit(ref.typ, value.Value{Lo: v})
					}
				}
				break
			}
		}
	}
	if s.nativeHeap != nil {
		s.sweepNativeHeap()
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
	clear(queue)
	s.markQueue = queue[:0]
	kept := s.instances[:0]
	for _, in := range s.instances {
		if marked[in] {
			kept = appendValue(kept, in)
		} else {
			s.dispose(in)
		}
	}
	clear(marked)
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

// traceSingleHeapRefChain follows homogeneous single-reference struct chains
// (such as linked lists) in a small register set without spilling worklist state
// or reloading heap[idx] to check heapHasExtra on every hop.
func traceSingleHeapRefChain(o *heapObject, heap []heapSlot, headers []heapObject, typ uint32, refOffset uint64, external func(uint64)) (*heapObject, uint32, bool) {
	heapLen := uint64(len(heap))
	for {
		v := heapReferenceAt(o, refOffset)
		if v&heapTag == 0 {
			if v&externalTag != 0 && v&i31Tag == 0 && external != nil {
				external(v &^ externalTag)
			}
			return nil, 0, false
		}
		childIdx := uint32(v)
		if childIdx == 0 || uint64(childIdx) >= heapLen {
			return nil, 0, false
		}
		slot := &heap[childIdx]
		if slot.Generation != uint32(v>>32) {
			return nil, 0, false
		}
		next := slot.Next
		if next&heapMarked != 0 {
			return nil, 0, false
		}
		slot.Next = next | heapMarked
		o = &headers[childIdx]
		if next&heapHasExtra != 0 || o.Type != typ {
			return o, childIdx, true
		}
	}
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
	s.markInstances = nil
	s.markQueue = nil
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
