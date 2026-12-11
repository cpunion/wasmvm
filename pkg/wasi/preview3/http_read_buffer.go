package preview3

import (
	"sync"
	"sync/atomic"

	"github.com/cpunion/wasmvm/pkg/component"
)

// Small external reads stay on the ordinary immutable string path so 16 B
// traffic pays zero lease allocation or refcount overhead.
const httpBorrowedMinBytes = 512

// httpTransferLease shares ownership of one pooled transfer buffer between
// httpReadBuffer (for any unread tail), an unresolved completion, and active
// copy batches. Close stops new reads and drops only the buffer's tail ref;
// active copies keep the backing array live until their own release runs.
type httpTransferLease struct {
	ioOwner     *IO
	owned       []byte
	releaseFn   func()
	releaseInl  func()
	inlineBatch component.ByteLease
	inlineUsed  atomic.Bool
	refs        atomic.Int32
}

var httpTransferLeasePool sync.Pool

func newHTTPTransferLease(ioOwner *IO, owned []byte) *httpTransferLease {
	var l *httpTransferLease
	if raw := httpTransferLeasePool.Get(); raw != nil {
		l = raw.(*httpTransferLease)
	} else {
		l = &httpTransferLease{}
		l.releaseFn = l.release
		l.releaseInl = l.releaseInline
	}
	l.ioOwner = ioOwner
	l.owned = owned
	l.inlineBatch = component.ByteLease{}
	l.inlineUsed.Store(false)
	l.refs.Store(1)
	return l
}

func (l *httpTransferLease) retain() {
	l.refs.Add(1)
}

func (l *httpTransferLease) releaseInline() {
	l.inlineBatch.Bytes = nil
	l.inlineUsed.Store(false)
	l.release()
}

func (l *httpTransferLease) borrow(chunk []byte) *component.ByteLease {
	l.retain()
	if l.inlineUsed.CompareAndSwap(false, true) {
		l.inlineBatch = component.ByteLease{Bytes: chunk, Release: l.releaseInl}
		return &l.inlineBatch
	}
	return &component.ByteLease{Bytes: chunk, Release: l.releaseFn}
}

func (l *httpTransferLease) release() {
	if l.refs.Add(-1) == 0 {
		ioOwner, buf := l.ioOwner, l.owned
		l.ioOwner, l.owned = nil, nil
		l.inlineBatch = component.ByteLease{}
		if ioOwner != nil && buf != nil {
			ioOwner.releaseTransferBuffer(buf)
		}
		httpTransferLeasePool.Put(l)
	}
}

// One external read supplies a bounded batch (either an immutable snapshot
// string or a reference-counted pooled transfer slice). Smaller guest reads
// consume it without another worker handoff. A source close clears any unread
// tail; a late completion cannot publish into a closed source.
type httpReadBuffer struct {
	mu      sync.Mutex
	data    string
	lease   *httpTransferLease
	off     uint32
	end     uint32
	closed  bool
	stopped bool
}

func (b *httpReadBuffer) take(limit uint32) (component.ReadResult, bool) {
	b.mu.Lock()
	if b.data == "" && b.off == b.end && !b.closed && !b.stopped && limit != 0 {
		b.mu.Unlock()
		return component.ReadResult{}, false
	}
	res, dropped := b.takeLocked(limit)
	b.mu.Unlock()
	if dropped != nil {
		dropped.release()
	}
	return res, true
}

func (b *httpReadBuffer) takeLocked(limit uint32) (component.ReadResult, *httpTransferLease) {
	if b.lease != nil && b.off < b.end {
		avail := b.end - b.off
		n := min(limit, avail)
		var batch *component.ByteLease
		if n != 0 {
			lease := b.lease
			chunk := lease.owned[b.off : b.off+n]
			b.off += n
			batch = lease.borrow(chunk)
		}
		var dropped *httpTransferLease
		if b.off == b.end {
			dropped = b.lease
			b.lease, b.off, b.end = nil, 0, 0
		}
		return component.ReadResult{Lease: batch, Closed: b.stopped || b.closed && b.off == b.end}, dropped
	}
	n := min(uint64(limit), uint64(len(b.data)))
	data := b.data[:n]
	b.data = b.data[n:]
	return component.ReadResult{Bytes: data, Closed: b.stopped || b.closed && len(b.data) == 0}, nil
}

func (b *httpReadBuffer) deliver(data string, closed bool, limit uint32) component.ReadResult {
	b.mu.Lock()
	var old *httpTransferLease
	if !b.stopped {
		old = b.lease
		b.lease, b.off, b.end = nil, 0, 0
		b.data, b.closed = data, closed
	}
	res, dropped := b.takeLocked(limit)
	b.mu.Unlock()
	if old != nil {
		old.release()
	}
	if dropped != nil {
		dropped.release()
	}
	return res
}

func (b *httpReadBuffer) deliverLease(lease *httpTransferLease, n int, closed bool, limit uint32) component.ReadResult {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return component.ReadResult{Closed: true}
	}
	old := b.lease
	lease.retain()
	b.data = ""
	b.lease = lease
	b.off = 0
	b.end = uint32(n)
	b.closed = closed
	res, dropped := b.takeLocked(limit)
	b.mu.Unlock()
	if old != nil {
		old.release()
	}
	if dropped != nil {
		dropped.release()
	}
	return res
}

func (b *httpReadBuffer) close() {
	b.mu.Lock()
	lease := b.lease
	b.data, b.lease, b.off, b.end, b.stopped = "", nil, 0, 0, true
	b.mu.Unlock()
	if lease != nil {
		lease.release()
	}
}
