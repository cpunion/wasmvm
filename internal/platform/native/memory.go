package native

import (
	"sync"
	"sync/atomic"
	"unsafe"
)

// Memory owns zeroed native storage. Context bindings retain it across exits;
// Close retires the owner but does not invalidate already bound executions.
// The Store driver supplies guest page limits and aggregate allocation quotas.
// Only the trusted Store runtime may borrow its buffer while native entry is
// idle. Embedding callers use copied reads and writes.
type Memory struct {
	mu                      sync.Mutex
	data                    unsafe.Pointer
	size, maximum, bindings uint64
	active                  uint64
	retired                 bool
	sharedSize              *uint64
	reserved                uint64
	guarded                 bool
}

// GuardPagesSupported reports whether the host OS page size supports 64-KiB
// Wasm linear memory guard pages and hardware trap recovery.
func GuardPagesSupported() bool { return Available && guardPagesSupported() }

// NewGuardedMemory reserves GuardedMemoryBytes (6 GiB) of PROT_NONE virtual
// address space and commits only the initial 64-KiB-aligned logical length.
// Out-of-bounds accesses within [size, 6 GiB) fault deterministically without
// software bounds checks. Growth commits pages in place without moving base.
func NewGuardedMemory(size, maximum uint64) (*Memory, error) {
	if !Available || !guardPagesSupported() {
		return nil, ErrUnavailable
	}
	const pageUnit = 65536
	if size > maximum || maximum > 4<<30 || size%pageUnit != 0 || maximum%pageUnit != 0 {
		return nil, ErrLimit
	}
	data := reserve(GuardedMemoryBytes)
	if data == nil {
		return nil, ErrLimit
	}
	if !commit(data, 0, size) {
		unreserve(data, GuardedMemoryBytes)
		return nil, ErrLimit
	}
	return &Memory{data: data, size: size, maximum: maximum, reserved: GuardedMemoryBytes, guarded: true}, nil
}

// Guarded reports whether this memory is backed by a 6 GiB PROT_NONE guard
// reservation suitable for hardware bounds-checked native code.
func (m *Memory) Guarded() bool { return m != nil && m.guarded }

// NewStableMemory reserves a bounded virtual range and exposes only its initial
// zeroed length. Growth commits pages without moving existing addresses or
// copying old bytes. Its private access and binding lifetime match NewMemory.
func NewStableMemory(size, maximum uint64) (*Memory, error) {
	if !Available {
		return nil, ErrUnavailable
	}
	if size > maximum || maximum > uint64(^uint(0)>>1) {
		return nil, ErrLimit
	}
	data := reserve(maximum)
	if data == nil {
		return nil, ErrLimit
	}
	if !commit(data, 0, size) {
		unreserve(data, maximum)
		return nil, ErrLimit
	}
	return &Memory{data: data, size: size, maximum: maximum, reserved: max(1, maximum)}, nil
}

func NewMemory(size, maximum uint64) (*Memory, error) {
	if !Available {
		return nil, ErrUnavailable
	}
	if size > maximum || size > uint64(^uint(0)>>1) {
		return nil, ErrLimit
	}
	allocation := size
	if allocation == 0 {
		allocation = 1
	}
	data := allocate(allocation)
	if data == nil {
		return nil, ErrLimit
	}
	return &Memory{data: data, size: size, maximum: maximum}, nil
}

func (m *Memory) idle() error {
	if m.retired {
		return ErrClosed
	}
	if m.active != 0 {
		return ErrBusy
	}
	return nil
}
func (m *Memory) Size() (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retired {
		return 0, ErrClosed
	}
	return m.size, nil
}
func (m *Memory) Read(offset uint64, dst []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.idle(); err != nil {
		return err
	}
	if offset > m.size || uint64(len(dst)) > m.size-offset {
		return ErrLimit
	}
	if m.sharedSize != nil {
		sharedTransfer(unsafe.Pointer(unsafe.SliceData(dst)), unsafe.Add(m.data, uintptr(offset)), uint64(len(dst)), 2)
	} else {
		copy(dst, unsafe.Slice((*byte)(m.data), int(m.size))[offset:offset+uint64(len(dst))])
	}
	return nil
}
func (m *Memory) Write(offset uint64, src []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.idle(); err != nil {
		return err
	}
	if offset > m.size || uint64(len(src)) > m.size-offset {
		return ErrLimit
	}
	if m.sharedSize != nil {
		sharedTransfer(unsafe.Add(m.data, uintptr(offset)), unsafe.Pointer(unsafe.SliceData(src)), uint64(len(src)), 1)
	} else {
		copy(unsafe.Slice((*byte)(m.data), int(m.size))[offset:offset+uint64(len(src))], src)
	}
	return nil
}

// Grow changes the logical length. Private storage must be idle; moving owners
// copy bounded old bytes, while stable owners commit zero pages in place.
// Shared storage atomically publishes length within its existing reservation.
// Failure preserves the old contents and logical length.
func (m *Memory) Grow(size uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.retired {
		return ErrClosed
	}
	if m.active != 0 && m.sharedSize == nil {
		return ErrBusy
	}
	if size < m.size || m.guarded && size%65536 != 0 {
		return ErrInvalid
	}
	if size > m.maximum || size > uint64(^uint(0)>>1) {
		return ErrLimit
	}
	if size == m.size {
		return nil
	}
	if m.sharedSize != nil {
		// The whole reserved extent was zeroed at construction. No checked
		// guest can address the extension until this publication.
		m.size = size
		atomic.StoreUint64(m.sharedSize, size)
		return nil
	}
	if m.reserved != 0 {
		if !commit(m.data, m.size, size) {
			return ErrLimit
		}
		m.size = size
		return nil
	}
	data := allocate(size)
	if data == nil {
		return ErrLimit
	}
	copy(unsafe.Slice((*byte)(data), int(size)), unsafe.Slice((*byte)(m.data), int(m.size)))
	deallocate(m.data)
	m.data, m.size = data, size
	return nil
}
func (m *Memory) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retired = true
	m.release()
}
func (m *Memory) release() {
	if m.retired && m.bindings == 0 && m.active == 0 && m.data != nil {
		if m.reserved != 0 {
			unreserve(m.data, m.reserved)
			m.reserved = 0
		} else {
			deallocate(m.data)
		}
		m.data = nil
		if m.sharedSize != nil {
			deallocate(unsafe.Pointer(m.sharedSize))
			m.sharedSize = nil
		}
	}
}
func (m *Memory) retain() error {
	m.mu.Lock()
	if m.retired {
		m.mu.Unlock()
		return ErrClosed
	}
	m.bindings++
	m.mu.Unlock()
	return nil
}
func (m *Memory) drop() {
	m.mu.Lock()
	m.bindings--
	if m.retired && m.bindings == 0 && m.active == 0 {
		m.releaseAndUnlock()
		return
	}
	m.mu.Unlock()
}
func (m *Memory) begin() (uint64, uint64, error) {
	m.mu.Lock()
	if m.data == nil {
		m.mu.Unlock()
		return 0, 0, ErrClosed
	}
	if m.active != 0 && m.sharedSize == nil {
		m.mu.Unlock()
		return 0, 0, ErrBusy
	}
	if m.active == ^uint64(0) {
		m.mu.Unlock()
		return 0, 0, ErrLimit
	}
	m.active++
	address, size := uint64(uintptr(m.data)), m.size
	m.mu.Unlock()
	return address, size, nil
}
func (m *Memory) end() {
	m.mu.Lock()
	if m.active != 0 {
		m.active--
	}
	if m.retired && m.bindings == 0 && m.active == 0 {
		m.releaseAndUnlock()
		return
	}
	m.mu.Unlock()
}

// Only retirement can reclaim storage. Preserve deferred unlocking around
// that cold operation while ordinary departures only update the counter.
func (m *Memory) releaseAndUnlock() {
	defer m.mu.Unlock()
	m.release()
}

// OwnedOpen reports whether an exclusively-owned non-shared memory still holds
// live backing storage without taking the memory mutex.
func (m *Memory) OwnedOpen() bool {
	return m != nil && m.sharedSize == nil && m.data != nil
}

// BindMemory replaces the current Core 2.0 memory while idle. Multiple contexts
// can bind the same owner, but only one may execute against it at a time. Pass
// nil to release a binding. Entry refreshes the record after any intervening
// growth or host reentry; no stale native address survives that handoff.
func (c *Context) BindMemory(m *Memory) error {
	c.mu.Lock()
	if err := c.idle(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.memory == m {
		c.memoryOwned = false
		c.mu.Unlock()
		return nil
	}
	return c.replaceMemoryLocked(m)
}

// The common unchanged binding needs no cleanup frame. Keep exceptional
// cleanup around the ownership transfer, including its nested memory locks.
func (c *Context) replaceMemoryLocked(m *Memory) error {
	if m != nil {
		if err := m.retain(); err != nil {
			c.mu.Unlock()
			return err
		}
	}
	if c.memory != nil {
		c.memory.drop()
	}
	c.memory = m
	c.memoryOwned = false
	c.record.MemoryBase, c.record.MemorySize = 0, 0
	c.mu.Unlock()
	return nil
}
