package state

import (
	"math"
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// NativeAllocationStats reports committed batches/objects for internal probes.
func (s *Store) NativeAllocationStats() (uint64, uint64) {
	if s.nativeHeap == nil {
		return 0, 0
	}
	return s.nativeHeap.allocationBatches, s.nativeHeap.allocatedObjects
}

// CanRefillNativeAllocations reports whether another native allocation batch can
// be prepared immediately without hitting a collection safepoint or heap quota.
func (s *Store) CanRefillNativeAllocations() bool {
	if s.closed || s.nativeHeap == nil || s.nativeHeap.pendingCount != 0 {
		return false
	}
	return !s.CollectEveryAllocation && s.usage.HeapObjects < uint64(s.limits.MaxHeapObjects) && s.usage.HeapBytes < s.limits.MaxHeapBytes && s.usage.HeapBytes < s.heapThreshold && s.heapSerial != math.MaxUint64
}

// PrepareNativeAllocations reserves handles and stable payload capacity. It
// neither traces roots nor allocates guest objects. Serialized native execution
// is the only borrower; FinishNativeAllocations must run on every exit/error.
// batchLimit must be positive and no greater than HeapAllocationBatch.
func (s *Store) PrepareNativeAllocations(batchLimit uint32) (uint64, error) {
	if s.closed {
		return 0, wasm.ErrClosed
	}
	h := s.nativeHeap
	if h == nil || h.pendingCount != 0 || batchLimit == 0 || batchLimit > nativeabi.HeapAllocationBatch {
		return 0, wasm.ErrInvalid
	}
	if s.CollectEveryAllocation || s.usage.HeapObjects >= uint64(s.limits.MaxHeapObjects) || s.usage.HeapBytes >= s.limits.MaxHeapBytes || s.usage.HeapBytes >= s.heapThreshold || s.heapSerial == math.MaxUint64 {
		return 0, nil
	}
	if h.allocation == nil {
		size := uint64(nativeabi.HeapAllocationHeaderBytes + nativeabi.HeapAllocationBatch*8)
		var err error
		h.allocation, err = native.NewMemory(size, size)
		if err != nil {
			return 0, err
		}
		buffer, err := h.allocation.Buffer()
		if err != nil {
			return 0, err
		}
		h.allocationWords = unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(buffer))), int(size/8))
	}
	if err := s.reserveNativePayload(1); err != nil {
		return 0, err
	}
	words := h.allocationWords
	words[nativeabi.HeapAllocationCursor/8] = 0
	count := min(uint64(batchLimit), uint64(s.limits.MaxHeapObjects)-s.usage.HeapObjects, math.MaxUint64-s.heapSerial)
	refs := words[nativeabi.HeapAllocationHeaderBytes/8 : nativeabi.HeapAllocationHeaderBytes/8+int(count)]
	heap := s.heap
	heapFree := s.heapFree
	if len(heap) == 0 {
		heap = appendValue(heap, heapSlot{})
	}
	pending := uint64(0)
	for pending < count && heapFree != 0 {
		index := heapFree
		slot := &heap[index]
		heapFree = slot.Next
		slot.Next = 0
		refs[pending] = heapTag | uint64(slot.Generation)<<32 | uint64(index)
		pending++
	}
	if pending < count {
		maxLen := uint64(s.limits.MaxHeapObjects) + 1
		if uint64(len(heap)) < maxLen {
			add := min(count-pending, maxLen-uint64(len(heap)))
			need := len(heap) + int(add)
			if need > cap(heap) {
				grown := make([]heapSlot, len(heap), max(need, cap(heap)*2))
				copy(grown, heap)
				heap = grown
			}
			base := len(heap)
			heap = heap[:need]
			for i := uint64(0); i < add; i++ {
				index := uint32(base + int(i))
				heap[index] = heapSlot{Generation: 1}
				refs[pending] = heapTag | uint64(1)<<32 | uint64(index)
				pending++
			}
		}
	}
	s.heap = heap
	s.heapFree = heapFree
	h.pendingCount = pending
	if err := s.prepareHeapViews(uint64(len(s.heap))); err != nil {
		s.releaseNativeReservations(0)
		return 0, err
	}
	address := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(words))))
	words[nativeabi.HeapAllocationCapacity/8] = h.pendingCount
	words[nativeabi.HeapAllocationHandles/8] = address + nativeabi.HeapAllocationHeaderBytes
	words[nativeabi.HeapAllocationBase/8] = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(h.data))))
	words[nativeabi.HeapAllocationUsed/8] = h.used
	words[nativeabi.HeapAllocationLimit/8] = uint64(len(h.data))
	words[nativeabi.HeapAllocationBudget/8] = min(s.limits.MaxHeapBytes-s.usage.HeapBytes, s.heapThreshold-s.usage.HeapBytes)
	words[nativeabi.HeapAllocationDescriptors/8] = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(h.views))))
	return address, nil
}

// FinishNativeAllocations publishes initialized native objects into the same
// typed heap used by the interpreter and collector. Local type IDs belong to
// the current entry's instance. Invalid batches discard their reservations.
func (s *Store) FinishNativeAllocations(types []uint32) error {
	_, err := s.FinishNativeAllocationsCount(types)
	return err
}

// FinishNativeAllocationsCount commits a native allocation batch and reports
// how many objects were published.
func (s *Store) FinishNativeAllocationsCount(types []uint32) (uint64, error) {
	h := s.nativeHeap
	if h == nil || h.pendingCount == 0 {
		return 0, nil
	}
	return s.finishNativeAllocations(types)
}

// Keep deferred rollback inside the active-batch path. In particular, an idle
// finish must not construct LLGo's heap-owned exception/defer records.
func (s *Store) finishNativeAllocations(types []uint32) (uint64, error) {
	h := s.nativeHeap
	words := h.allocationWords
	count, end := words[nativeabi.HeapAllocationCursor/8], words[nativeabi.HeapAllocationUsed/8]
	if count > h.pendingCount || end < h.used || end > uint64(len(h.data)) {
		s.releaseNativeReservations(0)
		return 0, wasm.ErrInvalid
	}
	if count == 0 {
		if end != h.used {
			s.releaseNativeReservations(0)
			return 0, wasm.ErrInvalid
		}
		s.releaseNativeReservations(0)
		return 0, nil
	}
	refs := words[nativeabi.HeapAllocationHeaderBytes/8 : nativeabi.HeapAllocationHeaderBytes/8+count]
	offset, bytes := h.used, uint64(0)
	previous := ^uint64(0)
	var typ uint32
	var layout *heapLayout
	var layoutSize uint64
	var layoutFields uint32
	var maxIndex uint32
	var nonEmpty uint64
	homogeneous := true
	var sizes []uint64
	var identities []uint32
	heap := s.heap
	heapLen := uint64(len(heap))
	views := h.views
	viewsLimit := min(heapLen, uint64(len(views))/4)
	var dataBase uint64
	if len(h.data) != 0 {
		dataBase = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(h.data))))
	}
	for i, ref := range refs {
		index := uint32(ref)
		if index == 0 || uint64(index) >= viewsLimit || heap[index].Generation != uint32(ref>>32)&heapGenMask {
			s.releaseNativeReservations(0)
			return 0, wasm.ErrInvalid
		}
		if index > maxIndex {
			maxIndex = index
		}
		v := (*[4]uint64)(unsafe.Pointer(&views[uint64(index)*4]))
		w2 := v[2]
		local := w2 >> 32
		if v[0] != ref || local >= uint64(len(types)) || v[3] != 0 {
			s.releaseNativeReservations(0)
			return 0, wasm.ErrInvalid
		}
		if local != previous {
			if previous != ^uint64(0) && homogeneous {
				homogeneous = false
				if uint64(cap(h.batchSizes)) < count {
					h.batchSizes = make([]uint64, count)
					h.batchTypes = make([]uint32, count)
				}
				sizes = h.batchSizes[:count]
				identities = h.batchTypes[:count]
				for j := 0; j < i; j++ {
					sizes[j] = layoutSize
					identities[j] = typ
				}
			}
			typ = types[local]
			var err error
			layout, err = s.layout(typ)
			if err != nil {
				s.releaseNativeReservations(0)
				return 0, err
			}
			definition := s.registry.Types[typ].Definition
			if definition.Kind != module.StructKind || definition.Descriptor != 0 || definition.Describes != 0 || len(definition.Fields) > nativeabi.MaxNativeStructFields {
				s.releaseNativeReservations(0)
				return 0, wasm.ErrInvalid
			}
			layoutSize = layout.size
			layoutFields = uint32(len(layout.widths))
			previous = local
		}
		if uint32(w2) != layoutFields || layoutSize > end-offset {
			s.releaseNativeReservations(0)
			return 0, wasm.ErrInvalid
		}
		address := uint64(0)
		if layoutSize != 0 {
			address = dataBase + offset
			nonEmpty++
		}
		if v[1] != address {
			s.releaseNativeReservations(0)
			return 0, wasm.ErrInvalid
		}
		offset += layoutSize
		bytes += layoutSize + 64
		if !homogeneous {
			sizes[i], identities[i] = layoutSize, typ
		}
	}
	if offset != end || count > uint64(s.limits.MaxHeapObjects)-s.usage.HeapObjects || bytes > s.limits.MaxHeapBytes-s.usage.HeapBytes || count > math.MaxUint64-s.heapSerial {
		s.releaseNativeReservations(0)
		return 0, wasm.ErrInvalid
	}
	if err := s.materializeObjectSlabs(uint64(maxIndex) / heapObjectsPerPage); err != nil {
		s.releaseNativeReservations(0)
		return 0, err
	}
	heapPages := s.heapObjects
	maxPage := uint64(maxIndex) / heapObjectsPerPage
	if maxPage >= uint64(len(heapPages)) || uint64(maxIndex)%heapObjectsPerPage >= uint64(len(heapPages[maxPage].objects)) {
		s.releaseNativeReservations(0)
		panic("state: metadata page truncated")
	}
	for p := uint64(0); p < maxPage; p++ {
		if len(heapPages[p].objects) != heapObjectsPerPage {
			s.releaseNativeReservations(0)
			panic("state: metadata page truncated")
		}
	}
	offset = h.used
	previousEmptyPage := ^uint64(0)
	objects := h.objects
	if nonEmpty != 0 && uint64(cap(objects)-len(objects)) < nonEmpty {
		need := uint64(len(objects)) + nonEmpty
		capacity := max(need, uint64(cap(objects))*2)
		grown := make([]nativeHeapAllocation, len(objects), int(capacity))
		copy(grown, objects)
		objects = grown
	}
	serial := s.heapSerial
	headers := unsafe.Slice((*heapObject)(unsafe.Pointer(unsafe.SliceData(views))), len(views)/4)
	if homogeneous {
		if layoutSize != 0 {
			baseObj := len(objects)
			objects = objects[:baseObj+int(count)]
			dstObj := objects[baseObj : baseObj+len(refs)]
			for i, ref := range refs {
				serial++
				index := uint32(ref)
				o := &headers[index]
				o.Type, o.Serial = typ, serial
				dstObj[i] = nativeHeapAllocation{offset, ref}
				heap[index].Generation |= heapLive
				offset += layoutSize
			}
		} else {
			for _, ref := range refs {
				serial++
				index := uint32(ref)
				o := &headers[index]
				o.Type, o.Serial = typ, serial
				page := uint64(index) / heapObjectsPerPage
				if page != previousEmptyPage {
					heapPages[page].hasEmpty = true
					previousEmptyPage = page
				}
				heap[index].Generation |= heapLive
			}
		}
	} else {
		for i, ref := range refs {
			sz := sizes[i]
			serial++
			index := uint32(ref)
			o := &headers[index]
			// The initialized header is already the native view. Publish only its
			// canonical type and full epoch after validating the entire batch.
			o.Type, o.Serial = identities[i], serial
			if sz != 0 {
				objects = append(objects, nativeHeapAllocation{offset, ref})
			} else {
				page := uint64(index) / heapObjectsPerPage
				if page != previousEmptyPage {
					heapPages[page].hasEmpty = true
					previousEmptyPage = page
				}
			}
			heap[index].Generation |= heapLive
			offset += sz
		}
	}
	s.heapSerial = serial
	h.objects = objects
	h.used = end
	s.usage.HeapObjects += count
	s.usage.HeapBytes += bytes
	h.allocationBatches++
	h.allocatedObjects += count
	s.releaseNativeReservations(count)
	return count, nil
}

func (s *Store) releaseNativeReservations(committed uint64) {
	h := s.nativeHeap
	pending := h.pendingCount
	if pending == 0 {
		return
	}
	if committed < pending {
		refs := h.allocationWords[nativeabi.HeapAllocationHeaderBytes/8:]
		views := h.views
		viewsLen := len(views)
		heap := s.heap
		freeHead := s.heapFree
		for _, ref := range refs[committed:pending] {
			index := uint32(ref)
			at := int(index) * 4
			if at+4 <= viewsLen && (committed == 0 || views[at] != 0) {
				views[at] = 0
				views[at+1] = 0
				views[at+2] = 0
				views[at+3] = 0
			}
			heap[index].Next = freeHead
			freeHead = index
		}
		s.heapFree = freeHead
	}
	h.pendingCount = 0
	clear(h.allocationWords[:nativeabi.HeapAllocationHeaderBytes/8+int(pending)])
}
