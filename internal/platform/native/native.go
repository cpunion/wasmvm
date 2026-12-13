package native

import (
	"cmp"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Code owns immutable executable bytes. Close retires publication; existing
// leases can still enter, and storage is freed only after leases and entries
// drain. No finalizer participates in code lifetime.
type Code struct {
	mu          sync.Mutex
	address     unsafe.Pointer
	size        uint64
	entries     []uint32
	trapTable   unsafe.Pointer
	retired     bool
	integerOnly bool
	// A closed lease keeps its pin until all admitted entries have returned.
	leases uint64
}

// Publish copies code, seals it executable, and records approved C-ABI entry
// offsets. maxBytes is a literal budget. Interior continuation labels are not
// entries. The compiler must validate instructions, relocations and targets.
func Publish(code []byte, entries []uint32, maxBytes uint64) (*Code, error) {
	return publishCode(code, entries, nil, maxBytes, false)
}

// PublishIntegerCode requires a compiler proof for every entry, continuation
// and linked callee in this image: none may observe or change floating-point
// control/status. Such code preserves the ambient environment without a
// transition. Arbitrary machine code must use Publish's complete environment.
func PublishIntegerCode(code []byte, entries []uint32, maxBytes uint64) (*Code, error) {
	return publishCode(code, entries, nil, maxBytes, true)
}

// PublishTrapped publishes executable code together with hardware memory-trap
// recovery metadata. Every site's PC and handler offset must reside within code.
func PublishTrapped(code []byte, entries []uint32, traps []TrapSite, maxBytes uint64) (*Code, error) {
	return publishCode(code, entries, traps, maxBytes, false)
}

// PublishIntegerCodeTrapped combines PublishIntegerCode with hardware trap
// metadata for guarded linear memories.
func PublishIntegerCodeTrapped(code []byte, entries []uint32, traps []TrapSite, maxBytes uint64) (*Code, error) {
	return publishCode(code, entries, traps, maxBytes, true)
}

// PublishChunks publishes executable code accumulated across independent byte
// chunks without flattening them into one contiguous Go slice.
func PublishChunks(chunks [][]byte, entries []uint32, maxBytes uint64) (*Code, error) {
	return publishChunks(chunks, entries, nil, maxBytes, false)
}

// PublishChunksIntegerCode publishes chunked integer-only executable code.
func PublishChunksIntegerCode(chunks [][]byte, entries []uint32, maxBytes uint64) (*Code, error) {
	return publishChunks(chunks, entries, nil, maxBytes, true)
}

// PublishChunksTrapped publishes chunked executable code with hardware trap
// recovery sites. traps may be sorted in place by the publisher.
func PublishChunksTrapped(chunks [][]byte, entries []uint32, traps []TrapSite, maxBytes uint64) (*Code, error) {
	return publishChunks(chunks, entries, traps, maxBytes, false)
}

// PublishChunksIntegerCodeTrapped combines PublishChunksIntegerCode with
// hardware trap recovery sites. traps may be sorted in place by the publisher.
func PublishChunksIntegerCodeTrapped(chunks [][]byte, entries []uint32, traps []TrapSite, maxBytes uint64) (*Code, error) {
	return publishChunks(chunks, entries, traps, maxBytes, true)
}

func validatePublishMetadata(total uint64, entries []uint32, traps []TrapSite, maxBytes uint64, sortInPlace bool) ([]TrapSite, error) {
	if !Available {
		return nil, ErrUnavailable
	}
	if total == 0 || len(entries) == 0 {
		return nil, ErrInvalid
	}
	if total > maxBytes {
		return nil, ErrLimit
	}
	for _, off := range entries {
		if uint64(off) >= total || runtime.GOARCH == "arm64" && off%4 != 0 {
			return nil, ErrInvalid
		}
	}
	if runtime.GOARCH == "arm64" && total%4 != 0 {
		return nil, ErrInvalid
	}
	var sortedTraps []TrapSite
	if len(traps) != 0 {
		if sortInPlace {
			sortedTraps = traps
		} else {
			sortedTraps = append([]TrapSite(nil), traps...)
		}
		slices.SortFunc(sortedTraps, func(a, b TrapSite) int {
			return cmp.Compare(a.PCOffset, b.PCOffset)
		})
		for i, site := range sortedTraps {
			if uint64(site.PCOffset) >= total || uint64(site.HandlerOffset) >= total {
				return nil, ErrInvalid
			}
			if runtime.GOARCH == "arm64" && (site.PCOffset%4 != 0 || site.HandlerOffset%4 != 0) {
				return nil, ErrInvalid
			}
			if i > 0 && sortedTraps[i-1].PCOffset == site.PCOffset {
				return nil, ErrInvalid
			}
		}
	}
	return sortedTraps, nil
}

func publishChunks(chunks [][]byte, entries []uint32, traps []TrapSite, maxBytes uint64, integerOnly bool) (*Code, error) {
	var total uint64
	for _, c := range chunks {
		if uint64(len(c)) > maxBytes-total {
			if !Available {
				return nil, ErrUnavailable
			}
			return nil, ErrLimit
		}
		total += uint64(len(c))
	}
	sortedTraps, err := validatePublishMetadata(total, entries, traps, maxBytes, true)
	if err != nil {
		return nil, err
	}
	p := publishBegin(total)
	if p == nil {
		return nil, ErrUnavailable
	}
	var off uint64
	for _, c := range chunks {
		if len(c) == 0 {
			continue
		}
		publishWrite(p, off, c)
		off += uint64(len(c))
	}
	if !publishFinish(p, total) {
		return nil, ErrUnavailable
	}
	var table unsafe.Pointer
	if len(sortedTraps) != 0 {
		table = trapTableCreate(p, total, sortedTraps)
		if table == nil {
			unpublish(p, total)
			return nil, ErrUnavailable
		}
	}
	return &Code{address: p, size: total, entries: append([]uint32(nil), entries...), trapTable: table, integerOnly: integerOnly}, nil
}

func publishCode(code []byte, entries []uint32, traps []TrapSite, maxBytes uint64, integerOnly bool) (*Code, error) {
	sortedTraps, err := validatePublishMetadata(uint64(len(code)), entries, traps, maxBytes, false)
	if err != nil {
		return nil, err
	}
	p := publish(code)
	if p == nil {
		return nil, ErrUnavailable
	}
	var table unsafe.Pointer
	if len(sortedTraps) != 0 {
		table = trapTableCreate(p, uint64(len(code)), sortedTraps)
		if table == nil {
			unpublish(p, uint64(len(code)))
			return nil, ErrUnavailable
		}
	}
	return &Code{address: p, size: uint64(len(code)), entries: append([]uint32(nil), entries...), trapTable: table, integerOnly: integerOnly}, nil
}

type Lease struct {
	state atomic.Uint64
	code  *Code
}

const leaseClosed = uint64(1) << 63

func (c *Code) Acquire() (*Lease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired || c.address == nil {
		return nil, ErrClosed
	}
	c.leases++
	return &Lease{code: c}, nil
}

func (c *Code) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retired = true
	c.release()
}

func (c *Code) release() {
	if c.retired && c.leases == 0 && c.address != nil {
		trapTableDestroy(c.trapTable)
		c.trapTable = nil
		unpublish(c.address, c.size)
		c.address = nil
		c.entries = nil
	}
}

func (l *Lease) Close() {
	for {
		state := l.state.Load()
		if state&leaseClosed != 0 {
			return
		}
		if l.state.CompareAndSwap(state, state|leaseClosed) {
			if state == 0 {
				l.releaseCode()
			}
			return
		}
	}
}

// IsClosed reports whether this lease rejects new admissions. Retiring the
// original Code does not close an independently held lease.
func (l *Lease) IsClosed() bool {
	return l == nil || l.state.Load()&leaseClosed != 0
}

// Admission pins the immutable code through this lease. Closing prevents new
// admissions; only the last departing entry may drop a closed lease's pin.
func (l *Lease) begin(entry uint32) (unsafe.Pointer, error) {
	for {
		state := l.state.Load()
		if state&leaseClosed != 0 {
			return nil, ErrClosed
		}
		if state == leaseClosed-1 {
			return nil, ErrLimit
		}
		if l.state.CompareAndSwap(state, state+1) {
			break
		}
	}
	c := l.code
	if c == nil {
		l.end()
		return nil, ErrClosed
	}
	if uint64(entry) >= uint64(len(c.entries)) {
		l.end()
		return nil, ErrInvalid
	}
	return unsafe.Add(c.address, uintptr(c.entries[entry])), nil
}

func (l *Lease) end() {
	if l.state.Add(^uint64(0)) == leaseClosed {
		l.releaseCode()
	}
}

// Called exactly once, with admission closed and no entries still using code.
func (l *Lease) releaseCode() {
	c := l.code
	l.code = nil
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leases--
	c.release()
}

// Context owns a zeroed off-heap record and frame arena. Every access is either
// by one native entry or by the idle driver. Cancellation is the only concurrent
// native-visible mutation and uses the adapter's release/acquire atomic word.
type Context struct {
	mu             sync.Mutex
	record         *record
	arena          unsafe.Pointer
	memory         *Memory
	memoryOwned    bool
	size           uint64
	active, closed bool
}

func NewContext(arenaBytes, maxBytes, maxDepth uint64) (*Context, error) {
	if !Available {
		return nil, ErrUnavailable
	}
	if arenaBytes > maxBytes || arenaBytes > uint64(^uint(0)>>1) {
		return nil, ErrLimit
	}
	if maxDepth == 0 {
		return nil, ErrLimit
	}
	r := (*record)(allocate(uint64(RecordSize)))
	if r == nil {
		return nil, ErrLimit
	}
	// Even an empty frame arena has an owned, non-nil base.
	n := arenaBytes
	if n == 0 {
		n = 1
	}
	a := allocate(n)
	if a == nil {
		deallocate(unsafe.Pointer(r))
		return nil, ErrLimit
	}
	r.Version, r.Arena, r.Capacity, r.MaxDepth = ABIVersion, uint64(uintptr(a)), arenaBytes, maxDepth
	return &Context{record: r, arena: a, size: arenaBytes}, nil
}

func (c *Context) idle() error {
	if c.closed {
		return ErrClosed
	}
	if c.active {
		return ErrBusy
	}
	return nil
}

func (c *Context) State() (State, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.idle(); err != nil {
		return State{}, err
	}
	return c.record.State, nil
}

func (c *Context) SetState(s State) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.idle(); err != nil {
		return err
	}
	if s.Used > c.size || s.Depth > c.record.MaxDepth {
		return ErrLimit
	}
	c.record.State = s
	return nil
}

// Read and Write copy bytes; no native storage or Go pointer is retained by the
// caller or generated code. Reference slots contain handles, not host pointers.
func (c *Context) Read(offset uint64, dst []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.idle(); err != nil {
		return err
	}
	if offset > c.size || uint64(len(dst)) > c.size-offset {
		return ErrLimit
	}
	copy(dst, unsafe.Slice((*byte)(c.arena), int(c.size))[offset:offset+uint64(len(dst))])
	return nil
}

func (c *Context) Write(offset uint64, src []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.idle(); err != nil {
		return err
	}
	if offset > c.size || uint64(len(src)) > c.size-offset {
		return ErrLimit
	}
	copy(unsafe.Slice((*byte)(c.arena), int(c.size))[offset:offset+uint64(len(src))], src)
	return nil
}

// Cancel is sticky and never waits for native execution. A new invocation needs
// a new context after cancellation. Generated code must poll ControlOffset with
// acquire semantics and return through its regular exit path.
func (c *Context) Cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.record != nil {
		cancel(unsafe.Pointer(c.record))
	}
}

// Enter calls an approved C entry, never an interior continuation address. The
// generated entry validates its continuation ID and restores spilled state.
func (c *Context) Enter(l *Lease, entry uint32) (Exit, error) {
	return c.run(l, entry, nil)
}

// Run combines state publication, native entry and the exit snapshot. The
// snapshot is copied before a concurrent close can retire the native record.
// It uses the same lease, memory and active-entry protocol as Enter.
func (c *Context) Run(l *Lease, entry uint32, state State) (State, Exit, error) {
	exit, err := c.run(l, entry, &state)
	return state, exit, err
}

// RunState publishes and updates caller-owned state in place. The host-side
// pointer is borrowed only for this call; generated code sees the native
// record, and the snapshot is copied before a concurrent close can release it.
func (c *Context) RunState(l *Lease, entry uint32, state *State) (Exit, error) {
	if state == nil {
		return 0, ErrInvalid
	}
	return c.run(l, entry, state)
}

func (c *Context) run(l *Lease, entry uint32, state *State) (Exit, error) {
	c.mu.Lock()
	address, err := c.prepareEntry(l, entry, state)
	if err != nil {
		c.mu.Unlock()
		return 0, err
	}
	c.active = true
	r := c.record
	c.mu.Unlock()
	status := c.runEntry(l, address, r)
	c.mu.Lock()
	if state != nil {
		*state = r.State
	}
	closed := c.closed
	c.active = false
	c.release()
	c.mu.Unlock()
	if status < Return || status > Move {
		return 0, ErrInvalid
	}
	if state != nil && closed {
		return status, ErrClosed
	}
	return status, nil
}

// The ordinary caller holds mu; an owned caller excludes every Context method
// except Cancel. Both paths keep identical state, code and memory admissions.
func (c *Context) prepareEntry(l *Lease, entry uint32, state *State) (unsafe.Pointer, error) {
	if l == nil {
		return nil, ErrInvalid
	}
	if err := c.idle(); err != nil {
		return nil, err
	}
	if state != nil {
		if state.Used > c.size || state.Depth > c.record.MaxDepth {
			return nil, ErrLimit
		}
		c.record.State = *state
	}
	address, err := l.begin(entry)
	if err != nil {
		return nil, err
	}
	if c.memory != nil {
		if l.code.trapTable != nil && !c.memory.Guarded() {
			l.end()
			return nil, ErrInvalid
		}
		base, size, err := c.memory.begin()
		if err != nil {
			l.end()
			return nil, err
		}
		c.record.MemoryBase, c.record.MemorySize = base, size
	}
	return address, nil
}

func (c *Context) runEntry(l *Lease, address unsafe.Pointer, r *record) Exit {
	var status Exit
	if l.code.trapTable != nil {
		status = enterTrapped(address, unsafe.Pointer(r), l.code.trapTable, l.code.integerOnly)
	} else {
		status = enter(address, unsafe.Pointer(r), l.code.integerOnly)
	}
	runtime.KeepAlive(c)
	runtime.KeepAlive(l)
	l.end()
	if c.memory != nil {
		c.memory.end()
	}
	return status
}

// Close requests cancellation and defers freeing until the active entry exits.
func (c *Context) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.record != nil {
		cancel(unsafe.Pointer(c.record))
	}
	c.release()
}

func (c *Context) release() {
	if c.closed && !c.active && c.record != nil {
		if c.memory != nil {
			c.memory.drop()
			c.memory = nil
		}
		deallocate(c.arena)
		deallocate(unsafe.Pointer(c.record))
		c.arena, c.record = nil, nil
	}
}
