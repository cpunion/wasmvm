package native

import (
	"runtime"
	"unsafe"
)

// RunOwnedState uses the same C ABI, state checks and code/memory entry pins as
// RunState. Its owner must serialize every Context operation, including Close,
// except Cancel, and drain cancellation delivery before rebinding or closing.
// State and backing storage remain borrowed only for this call. A VM Store's
// exclusive operation/workspace ownership supplies this contract; ordinary
// users with concurrent Context access must use RunState.
func (c *Context) RunOwnedState(l *Lease, entry uint32, state *State) (Exit, error) {
	if state == nil {
		return 0, ErrInvalid
	}
	address, err := c.prepareEntry(l, entry, state)
	if err != nil {
		return 0, err
	}
	status := c.runEntry(l, address, c.record)
	*state = c.record.State
	if status < Return || status > Move {
		return 0, ErrInvalid
	}
	return status, nil
}

// RunOwnedEntry follows the same exclusive-ownership contract as RunOwnedState
// while avoiding full State copies, skipping the memory mutex for Store-owned
// non-shared memories, and accepting per-function integer-only classification.
func (c *Context) RunOwnedEntry(l *Lease, entry uint32, state *State, integerOnly, needsMemory bool) (Exit, error) {
	if l == nil || state == nil {
		return 0, ErrInvalid
	}
	if err := c.idle(); err != nil {
		return 0, err
	}
	if state.Used > c.size || state.Depth > c.record.MaxDepth {
		return 0, ErrLimit
	}
	address, err := l.begin(entry)
	if err != nil {
		return 0, err
	}
	r := c.record
	unlockMem := false
	trapped := false
	if needsMemory {
		if m := c.memory; m != nil {
			if l.code.trapTable != nil {
				if !m.Guarded() {
					l.end()
					return 0, ErrInvalid
				}
				trapped = true
			}
			if c.memoryOwned {
				if m.data == nil {
					l.end()
					return 0, ErrClosed
				}
				r.MemoryBase, r.MemorySize = uint64(uintptr(m.data)), m.size
			} else {
				base, size, err := m.begin()
				if err != nil {
					l.end()
					return 0, err
				}
				r.MemoryBase, r.MemorySize = base, size
				unlockMem = true
			}
		}
	}
	r.Used, r.Depth, r.Function, r.Continuation = state.Used, state.Depth, state.Function, state.Continuation
	r.Fuel, r.Budget = state.Fuel, state.Budget
	r.ResultLo, r.ResultHi = state.ResultLo, state.ResultHi
	r.Payload[1], r.Payload[2], r.Payload[3] = state.Payload[1], state.Payload[2], state.Payload[3]
	intOnly := l.code.integerOnly || integerOnly
	var status Exit
	if trapped {
		status = enterTrapped(address, unsafe.Pointer(r), l.code.trapTable, intOnly)
	} else {
		status = enter(address, unsafe.Pointer(r), intOnly)
	}
	runtime.KeepAlive(c)
	runtime.KeepAlive(l)
	l.end()
	if unlockMem {
		c.memory.end()
	}
	state.Used, state.Depth, state.Function, state.Continuation = r.Used, r.Depth, r.Function, r.Continuation
	state.Source, state.Fuel, state.Payload[0] = r.Source, r.Fuel, r.Payload[0]
	if status < Return || status > Move {
		return 0, ErrInvalid
	}
	return status, nil
}

// BindOwnedMemory follows the same exclusive-ownership contract as RunOwnedState.
// When the requested memory is already bound to this open, idle context, it skips
// the mutex and retain/drop round-trip.
func (c *Context) BindOwnedMemory(m *Memory) error {
	if err := c.idle(); err != nil {
		return err
	}
	if c.memory == m {
		c.memoryOwned = m != nil && m.sharedSize == nil
		return nil
	}
	if err := c.BindMemory(m); err != nil {
		return err
	}
	c.memoryOwned = m != nil && m.sharedSize == nil
	return nil
}
