package state

import (
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/platform/native"
)

// Native entries borrow only owned native allocations. Collection and growth
// run at serialized safepoints, compact payloads in allocation order, and
// republish every moved address before reentry. Guest references remain stable
// generation-checked handles; neither payloads nor views contain Go pointers.
type nativeHeap struct {
	payload, slots                      *native.Memory
	data                                []byte
	views                               []uint64
	used                                uint64
	objects                             []nativeHeapAllocation
	allocation                          *native.Memory
	allocationWords                     []uint64
	batchSizes                          []uint64
	batchTypes                          []uint32
	pendingCount                        uint64
	allocationBatches, allocatedObjects uint64
}

// Nonempty payloads retain allocation order for in-place relocation. Numeric
// handles avoid duplicate host pointers and validate reused generations. Empty
// objects are swept in metadata pages instead of appending relocation records.
type nativeHeapAllocation struct {
	offset, handle uint64
}

func (s *Store) prepareHeapViews(count uint64) error {
	h := s.nativeHeap
	if count <= uint64(len(h.views))/4 {
		return nil
	}
	maximum := (uint64(s.limits.MaxHeapObjects) + 1) * nativeabi.HeapSlotBytes
	size := min(maximum, max(count*nativeabi.HeapSlotBytes, max(64*nativeabi.HeapSlotBytes, uint64(len(h.views))*16)))
	var err error
	if h.slots == nil {
		h.slots, err = native.NewStableMemory(size, maximum)
	} else {
		err = h.slots.Grow(size)
	}
	if err != nil {
		return err
	}
	buffer, err := h.slots.Buffer()
	if err != nil {
		return err
	}
	h.views = unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(buffer))), len(buffer)/8)
	return nil
}

func (s *Store) allocateNativePayload(size uint64) ([]byte, uint64, error) {
	h := s.nativeHeap
	if size == 0 {
		return nil, 0, nil
	}
	if err := s.reserveNativePayload(size); err != nil {
		return nil, 0, err
	}
	offset := h.used
	h.used += size
	data := h.data[offset:h.used]
	clear(data)
	return data, offset, nil
}

func (s *Store) reserveNativePayload(size uint64) error {
	h := s.nativeHeap
	// Rollbacks can repeatedly reuse handles without triggering tracing. Bound
	// tombstone retention independently of a previously large arena capacity;
	// the live/dead ratio keeps compaction amortized for nearly full heaps.
	if size > uint64(len(h.data))-h.used || uint64(len(h.objects)) >= 2*s.usage.HeapObjects+64 {
		s.compactNativeHeap(false)
	}
	if size > uint64(len(h.data))-h.used {
		capacity := min(s.limits.MaxHeapBytes, max(h.used+size, max(4096, uint64(len(h.data))*2)))
		var err error
		if h.payload == nil {
			h.payload, err = native.NewMemory(capacity, s.limits.MaxHeapBytes)
		} else {
			err = h.payload.Grow(capacity)
		}
		if err != nil {
			return err
		}
		h.data, err = h.payload.Buffer()
		if err != nil {
			return err
		}
		for _, a := range h.objects {
			o, _ := s.heapObject(a.handle)
			o.Data = &h.data[a.offset]
		}
	}
	return nil
}

//go:noinline
func copyPayloadRun(data []byte, to, from, n uint64) {
	copy(data[to:to+n], data[from:from+n])
}

//go:noinline
func (s *Store) clearDeadExtra(index uint32) {
	extra := &s.heapObjects[uint64(index)/heapObjectsPerPage].extras[uint64(index)%heapObjectsPerPage]
	*extra = heapObjectExtra{}
}

//go:noinline
func (s *Store) liveExtraBytes(index uint32) uint64 {
	return s.heapObjects[uint64(index)/heapObjectsPerPage].extras[uint64(index)%heapObjectsPerPage].Bytes
}

// sweepNativeHeap sweeps and compacts nonempty native objects during collection.
// When no metadata page holds empty objects, surviving objects account for the
// complete heap usage directly, so dead slots never load their object headers or
// layouts. Freed slots are linked in ascending order with a contiguous-run hint
// so batch preparation streams sequentially instead of chasing pointers.
func (s *Store) sweepNativeHeap() {
	for i := range s.heapObjects {
		if s.heapObjects[i].hasEmpty {
			s.compactNativeHeap(true)
			return
		}
	}
	h := s.nativeHeap
	kept := 0
	var used, liveBytes uint64
	var runFrom, runTo, runBytes uint64
	heap := s.heap
	heapLen := uint64(len(heap))
	views := h.views
	var headers []heapObject
	if len(views) != 0 {
		headers = unsafe.Slice((*heapObject)(unsafe.Pointer(unsafe.SliceData(views))), len(views)/4)
	}
	data := h.data
	var dataBase uint64
	if len(data) != 0 {
		dataBase = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(data))))
	}
	layouts := s.heapLayouts
	lastType := ^uint32(0)
	var lastLayout *heapLayout
	freeHead := s.heapFree
	objects := h.objects
	for _, a := range objects {
		index := uint32(a.handle)
		if a.handle&heapTag == 0 || index == 0 || uint64(index) >= heapLen {
			continue
		}
		slot := &heap[index]
		if slot.Generation != uint32(a.handle>>32) {
			continue
		}
		next := slot.Next
		if next&heapMarked == 0 {
			if next&heapHasExtra != 0 {
				s.clearDeadExtra(index)
			}
			*(*[4]uint64)(unsafe.Pointer(&views[uint64(index)*4])) = [4]uint64{}
			gen := slot.Generation & heapGenMask
			if gen < heapGenMask {
				slot.Generation = gen + 1
				slot.Next = freeHead
				freeHead = index
			} else {
				slot.Generation = gen
				slot.Next = 0
			}
			continue
		}
		slot.Next = next &^ heapMarked
		o := &headers[index]
		if o.Type != lastType {
			lastType = o.Type
			lastLayout = layouts[lastType]
		}
		size := lastLayout.size
		if lastLayout.stride != 0 {
			size = uint64(o.Length) * uint64(lastLayout.stride)
		}
		liveBytes += size + lastLayout.overhead
		if next&heapHasExtra != 0 {
			liveBytes += s.liveExtraBytes(index)
		}
		if size != 0 && a.offset != used {
			if runBytes != 0 && a.offset != runFrom+runBytes {
				copyPayloadRun(data, runTo, runFrom, runBytes)
				runBytes = 0
			}
			if runBytes == 0 {
				runFrom, runTo = a.offset, used
			}
			runBytes += size
			views[uint64(index)*4+1] = dataBase + used
		}
		a.offset = used
		used += size
		objects[kept] = a
		kept++
	}
	s.heapFree = freeHead
	if runBytes != 0 {
		copyPayloadRun(data, runTo, runFrom, runBytes)
	}
	s.usage.HeapObjects = uint64(kept)
	s.usage.HeapBytes = liveBytes
	h.objects, h.used = objects[:kept], used
}

// Collection sweeps nonempty objects while compacting their payloads. Capacity
// maintenance removes only tombstones and leaves live mark bits alone.
func (s *Store) compactNativeHeap(sweep bool) {
	h := s.nativeHeap
	kept := 0
	var used uint64
	var runFrom, runTo, runBytes uint64
	heap := s.heap
	heapLen := uint64(len(heap))
	views := h.views
	var headers []heapObject
	if len(views) != 0 {
		headers = unsafe.Slice((*heapObject)(unsafe.Pointer(unsafe.SliceData(views))), len(views)/4)
	}
	data := h.data
	var dataBase uint64
	if len(data) != 0 {
		dataBase = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(data))))
	}
	layouts := s.heapLayouts
	lastType := ^uint32(0)
	var lastLayout *heapLayout
	freeHead := s.heapFree
	var freedObjects, freedBytes uint64
	objects := h.objects
	for _, a := range objects {
		index := uint32(a.handle)
		if a.handle&heapTag == 0 || index == 0 || uint64(index) >= heapLen {
			continue
		}
		slot := &heap[index]
		if slot.Generation != uint32(a.handle>>32) {
			continue
		}
		o := &headers[index]
		if o.Type != lastType {
			lastType = o.Type
			lastLayout = layouts[lastType]
		}
		size := lastLayout.size
		if lastLayout.stride != 0 {
			size = uint64(o.Length) * uint64(lastLayout.stride)
		}
		if sweep {
			if slot.Next&heapMarked == 0 {
				if slot.Next&heapHasExtra != 0 {
					s.heapFree = freeHead
					s.usage.HeapObjects -= freedObjects
					s.usage.HeapBytes -= freedBytes
					freedObjects, freedBytes = 0, 0
					s.releaseHeapObject(index, slot)
					freeHead = s.heapFree
				} else {
					freedObjects++
					freedBytes += size + lastLayout.overhead
					*(*[4]uint64)(unsafe.Pointer(&views[uint64(index)*4])) = [4]uint64{}
					gen := slot.Generation & heapGenMask
					if gen < heapGenMask {
						slot.Generation = gen + 1
						slot.Next = freeHead
						freeHead = index
					} else {
						slot.Generation = gen
						slot.Next = 0
					}
				}
				continue
			}
			slot.Next &^= heapMarked
		}
		if size != 0 && a.offset != used {
			// Adjacent survivors share one overlapping-safe move. Object views
			// may be rebound before the move because this serialized safepoint
			// exposes no payloads until the complete run has been copied.
			if runBytes != 0 && a.offset != runFrom+runBytes {
				copy(data[runTo:runTo+runBytes], data[runFrom:runFrom+runBytes])
				runBytes = 0
			}
			if runBytes == 0 {
				runFrom, runTo = a.offset, used
			}
			runBytes += size
			views[uint64(index)*4+1] = dataBase + used
		}
		a.offset = used
		used += size
		objects[kept] = a
		kept++
	}
	if freedObjects != 0 {
		s.heapFree = freeHead
		s.usage.HeapObjects -= freedObjects
		s.usage.HeapBytes -= freedBytes
	}
	if runBytes != 0 {
		copy(data[runTo:runTo+runBytes], data[runFrom:runFrom+runBytes])
	}
	h.objects, h.used = objects[:kept], used
}

func (s *Store) trackNativeEmpty(index uint32) {
	s.heapObjects[uint64(index)/heapObjectsPerPage].hasEmpty = true
}

// Only pages that may contain empty objects need this scan. Released cells
// have no live slot; a conservative page summary retains no individual identities
// and is reset by collection. Empty allocation adds no record or backing array.
func (s *Store) sweepNativeEmpty() {
	for page := range s.heapObjects {
		p := &s.heapObjects[page]
		if !p.hasEmpty {
			continue
		}
		p.hasEmpty = false
		for cell := range p.objects {
			o := &p.objects[cell]
			index := uint64(page)*heapObjectsPerPage + uint64(cell)
			if index >= uint64(len(s.heap)) {
				continue
			}
			slot := &s.heap[index]
			if !slot.live() || o.Data != nil {
				continue
			}
			if slot.Next&heapMarked != 0 {
				slot.Next &^= heapMarked
				p.hasEmpty = true
			} else {
				s.releaseHeapObject(uint32(index), slot)
			}
		}
	}
}

// NativeHeapView borrows the handle view until the next serialized safepoint.
// The native driver refreshes it on every entry, including after host calls.
func (s *Store) NativeHeapView() (count, address uint64) {
	if s.closed || s.nativeHeap == nil || len(s.nativeHeap.views) == 0 {
		return 0, 0
	}
	return uint64(len(s.heap)), uint64(uintptr(unsafe.Pointer(unsafe.SliceData(s.nativeHeap.views))))
}

func (h *nativeHeap) close() {
	if h.allocation != nil {
		h.allocation.Close()
	}
	if h.payload != nil {
		h.payload.Close()
	}
	if h.slots != nil {
		h.slots.Close()
	}
	*h = nativeHeap{}
}
