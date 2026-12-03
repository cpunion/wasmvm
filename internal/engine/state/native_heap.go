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

// Collection sweeps nonempty objects while compacting their payloads. Capacity
// maintenance removes only tombstones and leaves live mark bits alone.
func (s *Store) compactNativeHeap(sweep bool) {
	h := s.nativeHeap
	kept := 0
	var used uint64
	var runFrom, runTo, runBytes uint64
	for _, a := range h.objects {
		slot := s.heapSlot(a.handle)
		if slot == nil {
			continue
		}
		o := s.heapObjectAt(uint32(a.handle))
		if sweep {
			if slot.Next&heapMarked == 0 {
				s.releaseHeapObject(uint32(a.handle), slot)
				continue
			}
			slot.Next &^= heapMarked
		}
		size := s.objectSize(o)
		if size != 0 && a.offset != used {
			// Adjacent survivors share one overlapping-safe move. Object views
			// may be rebound before the move because this serialized safepoint
			// exposes no payloads until the complete run has been copied.
			if runBytes != 0 && a.offset != runFrom+runBytes {
				copy(h.data[runTo:runTo+runBytes], h.data[runFrom:runFrom+runBytes])
				runBytes = 0
			}
			if runBytes == 0 {
				runFrom, runTo = a.offset, used
			}
			runBytes += size
			h.views[uint64(uint32(a.handle))*4+1] = uint64(uintptr(unsafe.Pointer(&h.data[used])))
		}
		a.offset = used
		used += size
		h.objects[kept] = a
		kept++
	}
	if runBytes != 0 {
		copy(h.data[runTo:runTo+runBytes], h.data[runFrom:runFrom+runBytes])
	}
	h.objects, h.used = h.objects[:kept], used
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
