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
	clear(words)
	refs := words[nativeabi.HeapAllocationHeaderBytes/8:]
	count := min(uint64(batchLimit), uint64(s.limits.MaxHeapObjects)-s.usage.HeapObjects, math.MaxUint64-s.heapSerial)
	heap := s.heap
	heapFree := s.heapFree
	if len(heap) == 0 {
		heap = appendValue(heap, heapSlot{})
	}
	pending := h.pendingCount
	for pending < count {
		index := uint32(len(heap))
		if heapFree != 0 {
			index = heapFree
			heapFree = heap[index].Next
			heap[index].Next = 0
		} else {
			if uint64(len(heap)) > uint64(s.limits.MaxHeapObjects) {
				break
			}
			heap = appendValue(heap, heapSlot{Generation: 1})
		}
		refs[pending] = heapTag | uint64(heap[index].Generation)<<32 | uint64(index)
		pending++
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
	h := s.nativeHeap
	if h == nil || h.pendingCount == 0 {
		return nil
	}
	return s.finishNativeAllocations(types)
}

// Keep deferred rollback inside the active-batch path. In particular, an idle
// finish must not construct LLGo's heap-owned exception/defer records.
func (s *Store) finishNativeAllocations(types []uint32) error {
	h := s.nativeHeap
	words := h.allocationWords
	count, end := words[nativeabi.HeapAllocationCursor/8], words[nativeabi.HeapAllocationUsed/8]
	if count > h.pendingCount || end < h.used || end > uint64(len(h.data)) {
		s.releaseNativeReservations(0)
		return wasm.ErrInvalid
	}
	refs := words[nativeabi.HeapAllocationHeaderBytes/8:]
	var sizes [nativeabi.HeapAllocationBatch]uint64
	var identities [nativeabi.HeapAllocationBatch]uint32
	offset, bytes := h.used, uint64(0)
	previous := ^uint64(0)
	var typ uint32
	var layout *heapLayout
	var maxIndex uint32
	var nonEmpty uint64
	heap := s.heap
	views := h.views
	for i, ref := range refs[:count] {
		index := uint32(ref)
		at := uint64(index) * 4
		if index == 0 || uint64(index) >= uint64(len(heap)) || at+4 > uint64(len(views)) || heap[index].Generation != uint32(ref>>32)&heapGenMask {
			s.releaseNativeReservations(0)
			return wasm.ErrInvalid
		}
		maxIndex = max(maxIndex, index)
		local := views[at+2] >> 32
		if views[at] != ref || local >= uint64(len(types)) || views[at+3] != 0 {
			s.releaseNativeReservations(0)
			return wasm.ErrInvalid
		}
		if local != previous {
			typ = types[local]
			var err error
			layout, err = s.layout(typ)
			if err != nil {
				s.releaseNativeReservations(0)
				return err
			}
			definition := s.registry.Types[typ].Definition
			if definition.Kind != module.StructKind || definition.Descriptor != 0 || definition.Describes != 0 || len(definition.Fields) > nativeabi.MaxNativeStructFields {
				s.releaseNativeReservations(0)
				return wasm.ErrInvalid
			}
			previous = local
		}
		if uint32(views[at+2]) != uint32(len(layout.widths)) || layout.size > end-offset {
			s.releaseNativeReservations(0)
			return wasm.ErrInvalid
		}
		address := uint64(0)
		if layout.size != 0 {
			address = uint64(uintptr(unsafe.Pointer(&h.data[offset])))
			nonEmpty++
		}
		if views[at+1] != address {
			s.releaseNativeReservations(0)
			return wasm.ErrInvalid
		}
		offset += layout.size
		bytes += layout.size + 64
		sizes[i], identities[i] = layout.size, typ
	}
	if offset != end || count > uint64(s.limits.MaxHeapObjects)-s.usage.HeapObjects || bytes > s.limits.MaxHeapBytes-s.usage.HeapBytes || count > math.MaxUint64-s.heapSerial {
		s.releaseNativeReservations(0)
		return wasm.ErrInvalid
	}
	if count != 0 {
		if err := s.materializeObjectSlabs(uint64(maxIndex) / heapObjectsPerPage); err != nil {
			s.releaseNativeReservations(0)
			return err
		}
	}
	heapPages := s.heapObjects
	for _, ref := range refs[:count] {
		index := uint64(uint32(ref))
		if index%heapObjectsPerPage >= uint64(len(heapPages[index/heapObjectsPerPage].objects)) {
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
	for i, ref := range refs[:count] {
		sz := sizes[i]
		serial++
		index := uint64(uint32(ref))
		o := &heapPages[index/heapObjectsPerPage].objects[index%heapObjectsPerPage]
		// The initialized header is already the native view. Publish only its
		// canonical type and full epoch after validating the entire batch.
		o.Type, o.Serial = identities[i], serial
		if sz != 0 {
			objects = append(objects, nativeHeapAllocation{offset, ref})
		} else {
			page := index / heapObjectsPerPage
			if page != previousEmptyPage {
				heapPages[page].hasEmpty = true
				previousEmptyPage = page
			}
		}
		heap[uint32(ref)].Generation |= heapLive
		offset += sz
	}
	s.heapSerial = serial
	h.objects = objects
	h.used = end
	s.usage.HeapObjects += count
	s.usage.HeapBytes += bytes
	if count != 0 {
		h.allocationBatches++
		h.allocatedObjects += count
	}
	s.releaseNativeReservations(count)
	return nil
}

func (s *Store) releaseNativeReservations(committed uint64) {
	h := s.nativeHeap
	if h.pendingCount == 0 {
		return
	}
	refs := h.allocationWords[nativeabi.HeapAllocationHeaderBytes/8:]
	for _, ref := range refs[committed:h.pendingCount] {
		index := uint32(ref)
		if int(index)*4+4 <= len(h.views) {
			clear(h.views[int(index)*4 : int(index)*4+4])
		}
		s.heap[index].Next = s.heapFree
		s.heapFree = index
	}
	h.pendingCount = 0
	clear(h.allocationWords)
}
