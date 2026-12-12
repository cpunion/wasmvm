//go:build linux || darwin

package preview3

import (
	"io"
	"net/http"
	"sync"

	"github.com/cpunion/wasmvm/internal/wasi/host"
	"github.com/cpunion/wasmvm/pkg/component"
)

var noopHostResolve = func(*component.Caller) (*component.Value, error) { return nil, nil }

var httpPumpLoopPool sync.Pool

// httpPump delivers one bounded guest transfer buffer directly to an external
// io.Reader without io.Pipe or an auxiliary writer goroutine. Sub-reads drain
// locally under mu until the full batch is consumed, then release the pooled
// buffer and resolve the scheduler completion so at most one batch stays live.
// Batch readiness and terminal wakeups share a single 1-buffered channel; any
// reader observing a terminal state re-signals ready so concurrent readers
// wake in cascade without allocating a separate close channel.
type httpPump struct {
	body      *httpBody
	trailer   http.Header
	closeOnce sync.Once

	mu           sync.Mutex
	ready        chan struct{}
	ioOwner      *IO
	buf          []byte
	off, end     int
	peerClosed   bool
	eof          bool
	trailingErr  error
	err          error
	readerClosed bool
	drainComp    *component.HostCompletion
}

func newHTTPPump(b *httpBody, trailer http.Header) *httpPump {
	p := &httpPump{
		body:    b,
		trailer: trailer,
		ready:   make(chan struct{}, 1),
	}
	if b != nil && b.owner != nil && b.owner.network != nil {
		p.ioOwner = b.owner.network.io
	}
	return p
}

func (p *httpPump) notifyReadyLocked() {
	select {
	case p.ready <- struct{}{}:
	default:
	}
}

// httpPumpLoop owns the internal component-scheduled read/write cycle and its
// pre-bound callbacks. It never escapes to external callers and is recycled
// strictly once in cleanupSchedule after all callbacks have detached.
type httpPumpLoop struct {
	body      *httpBody
	ioOwner   *IO
	pump      *httpPump
	expected  *uint64
	written   uint64
	finished  bool
	hasBody   bool
	cleanedUp bool

	refsBuf [2]*component.Resource

	readNext        []*component.Resource
	readBuf         []byte
	readFailure     error
	readCount       uint32
	readReserved    uint32
	readClosed      bool
	readTransferred bool

	writeNext         []*component.Resource
	writePendingBuf   []byte
	writeFailure      error
	writeCount        uint32
	writeClosed       bool
	writeEOFPublished bool
	writeWaitingTr    bool
	writeStreamWatch  component.StreamCloseWatch
	writeTransferred  bool

	readWork       component.AsyncWork
	writeWork      component.AsyncWork
	readDst        component.ByteDestination
	readConsume    func(*component.Caller, component.ReadResult, error) (*component.Value, error)
	onStreamClosed func()
}

func acquireHTTPPumpLoop(b *httpBody, pump *httpPump, expected *uint64) *httpPumpLoop {
	p, ok := httpPumpLoopPool.Get().(*httpPumpLoop)
	if !ok {
		p = &httpPumpLoop{}
		p.readDst = p.onReadDest
		p.readConsume = p.onReadConsume
		p.onStreamClosed = p.handleStreamClosed
		p.readWork = component.AsyncWork{Start: p.readStart, Done: p.readDone, Cleanup: p.readCleanup}
		p.writeWork = component.AsyncWork{Start: p.writeStart, Done: p.writeDone, Cleanup: p.writeCleanup}
	}
	p.body = b
	p.ioOwner = b.owner.network.io
	p.pump = pump
	p.expected = expected
	p.written = 0
	p.finished = false
	p.hasBody = false
	p.cleanedUp = false
	return p
}

func releaseHTTPPumpLoop(p *httpPumpLoop) {
	p.body = nil
	p.ioOwner = nil
	p.pump = nil
	p.expected = nil
	p.written = 0
	p.finished = false
	p.hasBody = false
	p.refsBuf = [2]*component.Resource{}
	p.readNext = nil
	p.readBuf = nil
	p.readFailure = nil
	p.readCount = 0
	p.readReserved = 0
	p.readClosed = false
	p.readTransferred = false
	p.writeNext = nil
	p.writePendingBuf = nil
	p.writeFailure = nil
	p.writeCount = 0
	p.writeClosed = false
	p.writeEOFPublished = false
	p.writeWaitingTr = false
	p.writeStreamWatch = component.StreamCloseWatch{}
	p.writeTransferred = false
	httpPumpLoopPool.Put(p)
}

func (p *httpPumpLoop) cleanupSchedule() {
	if p.cleanedUp {
		return
	}
	p.cleanedUp = true
	p.writeStreamWatch.Clear()
	if p.writeWaitingTr {
		p.body.clearTrailerWaiter()
		p.writeWaitingTr = false
	}
	if !p.finished {
		p.body.dispose(nil, errConnectionTerminated)
		p.pump.abort(errConnectionTerminated)
	}
	p.body.release()
	releaseHTTPPumpLoop(p)
}

func (p *httpPump) Read(data []byte) (int, error) {
	for {
		p.mu.Lock()
		if p.off < p.end {
			n := copy(data, p.buf[p.off:p.end])
			p.off += n
			if p.off < p.end {
				p.mu.Unlock()
				return n, nil
			}
			buf, ioOwner, comp := p.buf, p.ioOwner, p.drainComp
			eof, trailingErr := p.eof, p.trailingErr
			p.buf, p.off, p.end, p.drainComp = nil, 0, 0, nil
			if eof || trailingErr != nil {
				p.notifyReadyLocked()
			}
			p.mu.Unlock()
			if buf != nil && ioOwner != nil {
				ioOwner.releaseTransferBuffer(buf)
			}
			if comp != nil {
				_ = comp.Resolve(noopHostResolve)
			}
			if trailingErr != nil {
				return n, trailingErr
			}
			if eof {
				p.finish(true)
				return n, io.EOF
			}
			return n, nil
		}
		if p.err != nil || p.trailingErr != nil || p.eof || p.readerClosed {
			err := p.err
			if err == nil {
				err = p.trailingErr
			}
			if err == nil {
				if p.eof {
					err = io.EOF
				} else {
					err = io.ErrClosedPipe
				}
			}
			p.notifyReadyLocked()
			p.mu.Unlock()
			if err == io.EOF {
				p.finish(true)
			}
			return 0, err
		}
		ready := p.ready
		p.mu.Unlock()
		<-ready
	}
}

func (p *httpPump) publishBatch(buf []byte, count int, eofNow bool, comp *component.HostCompletion) error {
	p.mu.Lock()
	if p.readerClosed || p.err != nil {
		err := p.err
		if err == nil {
			err = io.ErrClosedPipe
		}
		ioOwner := p.ioOwner
		p.mu.Unlock()
		if buf != nil && ioOwner != nil {
			ioOwner.releaseTransferBuffer(buf)
		}
		return err
	}
	p.buf = buf
	p.off = 0
	p.end = count
	p.eof = eofNow
	p.drainComp = comp
	p.notifyReadyLocked()
	p.mu.Unlock()
	return nil
}

// publishEOF marks end-of-stream once trailers are ready. If a buffered batch
// is still being drained, the final Read returns (n, io.EOF) directly without
// forcing callers like io.ReadAll to allocate an extra doubled buffer.
func (p *httpPump) publishEOF() {
	p.mu.Lock()
	if p.err == nil && p.trailingErr == nil && !p.readerClosed {
		p.eof = true
		if p.off == p.end {
			p.notifyReadyLocked()
		}
	}
	p.mu.Unlock()
}

func (p *httpPump) setTrailingErr(err error) {
	if err == nil {
		err = errConnectionTerminated
	}
	p.mu.Lock()
	if p.trailingErr == nil {
		p.trailingErr = err
	}
	if p.off == p.end {
		p.notifyReadyLocked()
	}
	p.mu.Unlock()
}

func (p *httpPump) markPeerClosed() {
	p.mu.Lock()
	p.peerClosed = true
	p.mu.Unlock()
}

func (p *httpPump) producerState() (peerClosed, eofPublished bool, err error) {
	p.mu.Lock()
	peerClosed = p.peerClosed
	eofPublished = p.eof
	err = p.err
	if err == nil {
		err = p.trailingErr
	}
	if err == nil && p.readerClosed {
		err = io.ErrClosedPipe
	}
	p.mu.Unlock()
	return peerClosed, eofPublished, err
}

func (p *httpPump) closeReader() {
	p.mu.Lock()
	p.readerClosed = true
	buf, ioOwner, comp := p.buf, p.ioOwner, p.drainComp
	p.buf, p.off, p.end, p.drainComp = nil, 0, 0, nil
	p.notifyReadyLocked()
	p.mu.Unlock()
	if buf != nil && ioOwner != nil {
		ioOwner.releaseTransferBuffer(buf)
	}
	if comp != nil {
		_ = comp.Resolve(noopHostResolve)
	}
}

func (p *httpPump) Close() error {
	p.finish(false)
	return nil
}

func (p *httpPump) finish(eof bool) {
	p.closeOnce.Do(func() {
		b := p.body
		if b == nil {
			if !eof {
				p.closeReader()
			}
			return
		}
		b.clearPumpHook(p)
		if eof {
			b.mu.Lock()
			fields := b.trailersValue
			b.mu.Unlock()
			if fields != nil && p.trailer != nil {
				fields.ForEach(func(field host.HTTPField) {
					p.trailer.Add(field.Name, field.Value)
				})
			}
			b.transferred()
		} else {
			b.mu.Lock()
			transmitted := b.transmitted
			b.mu.Unlock()
			if !transmitted {
				b.dispose(nil, errConnectionTerminated)
			}
			p.closeReader()
		}
		b.release()
	})
}
func (b *httpBody) pump(c *component.Caller, trailer http.Header, expected *uint64) (io.ReadCloser, error) {
	b.mu.Lock()
	external := b.reader != nil
	b.mu.Unlock()
	if external {
		b.acquire()
		return &httpExternalPump{body: b, trailer: trailer, expected: expected}, nil
	}
	if err := b.watchTrailers(c); err != nil {
		return nil, err
	}
	pump := newHTTPPump(b, trailer)
	loop := acquireHTTPPumpLoop(b, pump, expected)
	b.setPumpHook(pump)
	b.mu.Lock()
	original, trailing, anchor := b.original, b.trailers, b.anchor
	b.mu.Unlock()
	nrefs := 0
	if original != nil {
		loop.refsBuf[nrefs] = original
		nrefs++
	}
	if trailing != nil {
		loop.refsBuf[nrefs] = trailing
		nrefs++
	}
	loop.hasBody = original != nil
	b.acquire()
	if err := loop.schedule(c, loop.refsBuf[:nrefs]); err != nil {
		b.clearPumpHook(pump)
		loop.cleanupSchedule()
		return nil, err
	}
	b.acquire() // The external reader keeps ownership after scheduled writes finish.
	b.mu.Lock()
	b.original, b.trailers, b.anchor = nil, nil, nil
	b.mu.Unlock()
	if anchor != nil {
		_ = c.DropAsync(anchor)
	}
	return pump, nil
}
func (p *httpPumpLoop) fail(err error) {
	if err == nil {
		err = errConnectionTerminated
	}
	p.finished = true
	p.body.dispose(nil, err)
	p.pump.abort(err)
}
func (p *httpPumpLoop) onReadDest(total uint32) ([]byte, error) {
	if uint64(total) > ^uint64(0)-p.written {
		return nil, httpErr(p.body.sizeFailure)
	}
	size := p.written + uint64(total)
	if p.expected != nil && size > *p.expected {
		return nil, httpSizeError(p.body.sizeFailure, size)
	}
	if cap(p.readBuf) < int(total) {
		grown := p.ioOwner.acquireTransferBuffer(int(total))
		if p.readReserved != 0 {
			copy(grown, p.readBuf[:p.readReserved])
		}
		if p.readBuf != nil {
			p.ioOwner.releaseTransferBuffer(p.readBuf)
		}
		p.readBuf = grown
	}
	p.readReserved = total
	return p.readBuf[:total], nil
}
func (p *httpPumpLoop) onReadConsume(_ *component.Caller, result component.ReadResult, err error) (*component.Value, error) {
	p.readCount, p.readClosed, p.readFailure = result.Count, result.Closed, err
	return nil, nil
}
func (p *httpPumpLoop) readStart(c *component.Caller, owned []*component.Resource) (*component.HostCompletion, error) {
	p.readNext = owned
	if !p.hasBody {
		p.readClosed = true
		completion := component.NewHostCompletion()
		completion.Resolve(noopHostResolve)
		return completion, nil
	}
	limit := min(p.ioOwner.config.MaxWriteBytes, p.body.owner.config.BodyBufferBytes)
	return c.AwaitReadInto(p.body.waitContext(), owned[0], limit, p.readDst, p.readConsume)
}
func (p *httpPumpLoop) readDone(c *component.Caller, cancelled bool) error {
	if cancelled || p.readFailure != nil {
		p.fail(httpTransportError(p.readFailure, "connection-terminated"))
		return nil
	}
	if uint64(p.readCount) > ^uint64(0)-p.written {
		p.fail(httpErr(p.body.sizeFailure))
		return nil
	}
	p.written += uint64(p.readCount)
	if p.expected != nil && (p.written > *p.expected || p.readClosed && p.written != *p.expected) {
		p.fail(httpSizeError(p.body.sizeFailure, p.written))
		return nil
	}
	next := p.readNext
	p.readNext = nil
	// Handle 0-byte EOF directly on the scheduler thread without spawning a
	// writer goroutine or touching bodyCtx.Done() (which would defeat pooling).
	if p.readCount == 0 && p.readClosed {
		if p.readBuf != nil {
			p.ioOwner.releaseTransferBuffer(p.readBuf)
			p.readBuf = nil
		}
		p.body.end(nil)
		if ready, err := p.body.checkTrailerReady(); ready {
			if err != nil {
				p.fail(err)
			} else {
				p.finished = true
				p.pump.publishEOF()
			}
			return nil
		}
	}
	if err := p.scheduleWrite(c, next, p.readBuf, p.readCount, p.readClosed); err != nil {
		return err
	}
	p.readBuf = nil
	p.readTransferred = true
	return nil
}
func (p *httpPumpLoop) readCleanup() {
	p.readNext = nil
	if p.readBuf != nil {
		p.ioOwner.releaseTransferBuffer(p.readBuf)
		p.readBuf = nil
	}
	if !p.readTransferred {
		p.cleanupSchedule()
	}
}
func (p *httpPumpLoop) schedule(c *component.Caller, refs []*component.Resource) error {
	p.readNext, p.readBuf, p.readFailure = nil, nil, nil
	p.readCount, p.readReserved, p.readClosed, p.readTransferred = 0, 0, false, false
	work := p.readWork
	work.Owned = refs
	return c.Schedule(work)
}
func (p *httpPumpLoop) handleStreamClosed() {
	pump := p.pump
	body := p.body
	pump.markPeerClosed()
	if p.expected != nil && p.written != *p.expected {
		pump.setTrailingErr(httpSizeError(body.sizeFailure, p.written))
		return
	}
	body.end(nil)
	ready, trErr := body.awaitTrailerPump()
	if ready {
		if trErr != nil {
			pump.setTrailingErr(trErr)
		} else {
			pump.publishEOF()
		}
	}
}

func (p *httpPumpLoop) writeStart(c *component.Caller, owned []*component.Resource) (*component.HostCompletion, error) {
	p.writeNext = owned
	completion := component.NewHostCompletion()
	writeBuf := p.writePendingBuf
	p.writePendingBuf = nil
	count, closed := p.writeCount, p.writeClosed
	p.writeEOFPublished = false
	p.writeWaitingTr = false
	if count != 0 {
		if err := p.body.contextErr(); err != nil {
			if writeBuf != nil {
				p.ioOwner.releaseTransferBuffer(writeBuf)
			}
			p.writeFailure = err
			_ = completion.Resolve(noopHostResolve)
			return completion, nil
		}
		eofNow := false
		// Observe whether the guest already closed the writable end (or closes
		// it while the external reader is draining this batch) without starting
		// a second read. This keeps 1-batch backpressure while letting io.ReadAll
		// receive (n, io.EOF) on the final chunk and skip its 2x tail allocation.
		if !closed && p.hasBody && len(owned) != 0 {
			peerClosed, watch, err := c.WatchStreamClosed(owned[0], p.onStreamClosed)
			if err == nil {
				if peerClosed {
					closed = true
					p.writeClosed = true
				} else {
					p.writeStreamWatch = watch
				}
			}
		}
		if closed {
			if p.expected != nil && p.written != *p.expected {
				if writeBuf != nil {
					p.ioOwner.releaseTransferBuffer(writeBuf)
				}
				p.writeFailure = httpSizeError(p.body.sizeFailure, p.written)
				_ = completion.Resolve(noopHostResolve)
				return completion, nil
			}
			p.body.end(nil)
			ready, err := p.body.awaitTrailerPump()
			if ready {
				if err != nil {
					if writeBuf != nil {
						p.ioOwner.releaseTransferBuffer(writeBuf)
					}
					p.writeFailure = err
					_ = completion.Resolve(noopHostResolve)
					return completion, nil
				}
				eofNow = true
				p.writeEOFPublished = true
			} else {
				p.writeWaitingTr = true
			}
		}
		if err := p.pump.publishBatch(writeBuf, int(count), eofNow, completion); err != nil {
			p.writeStreamWatch.Clear()
			if p.writeWaitingTr {
				p.body.clearTrailerWaiter()
				p.writeWaitingTr = false
			}
			p.writeFailure = err
			_ = completion.Resolve(noopHostResolve)
		}
		return completion, nil
	}
	if writeBuf != nil {
		p.ioOwner.releaseTransferBuffer(writeBuf)
	}
	if !closed {
		_ = completion.Resolve(noopHostResolve)
		return completion, nil
	}
	p.body.end(nil)
	ready, err := p.body.awaitTrailer(func() {
		_ = completion.Resolve(noopHostResolve)
	})
	if ready {
		p.writeFailure = err
		_ = completion.Resolve(noopHostResolve)
		return completion, nil
	}
	p.writeWaitingTr = true
	return completion, nil
}
func (p *httpPumpLoop) writeDone(c *component.Caller, cancelled bool) error {
	p.writeStreamWatch.Clear()
	if p.writeWaitingTr {
		p.body.clearTrailerWaiter()
		p.writeWaitingTr = false
	}
	if cancelled || p.writeFailure != nil {
		err := p.writeFailure
		if err == nil {
			err = errConnectionTerminated
		}
		p.fail(err)
		return nil
	}
	peerClosed, eofPublished, pumpErr := p.pump.producerState()
	if peerClosed {
		p.body.clearTrailerWaiter()
		p.writeClosed = true
	}
	if pumpErr != nil {
		p.fail(pumpErr)
		return nil
	}
	if eofPublished {
		p.finished = true
		return nil
	}
	next := p.writeNext
	p.writeNext = nil
	if p.writeClosed {
		if p.writeEOFPublished {
			p.finished = true
			return nil
		}
		ready, err := p.body.checkTrailerReady()
		if ready {
			if err != nil {
				p.fail(err)
			} else {
				p.finished = true
				p.pump.publishEOF()
			}
			return nil
		}
		if err := p.scheduleWrite(c, next, nil, 0, true); err != nil {
			return err
		}
		p.writeTransferred = true
		return nil
	}
	if err := p.schedule(c, next); err != nil {
		return err
	}
	p.writeTransferred = true
	return nil
}
func (p *httpPumpLoop) writeCleanup() {
	p.writeNext = nil
	if p.writePendingBuf != nil {
		p.ioOwner.releaseTransferBuffer(p.writePendingBuf)
		p.writePendingBuf = nil
	}
	if !p.writeTransferred {
		if !p.finished {
			p.fail(errConnectionTerminated)
		}
		p.cleanupSchedule()
	}
}
func (p *httpPumpLoop) scheduleWrite(c *component.Caller, refs []*component.Resource, buf []byte, count uint32, closed bool) error {
	p.writeNext, p.writePendingBuf, p.writeFailure = nil, buf, nil
	p.writeCount, p.writeClosed, p.writeTransferred = count, closed, false
	p.writeEOFPublished, p.writeWaitingTr = false, false
	p.writeStreamWatch = component.StreamCloseWatch{}
	work := p.writeWork
	work.Owned = refs
	return c.Schedule(work)
}

func (p *httpPump) abort(err error) {
	if err == nil {
		err = errConnectionTerminated
	}
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}
	buf, ioOwner, comp := p.buf, p.ioOwner, p.drainComp
	p.buf, p.off, p.end, p.drainComp = nil, 0, 0, nil
	p.notifyReadyLocked()
	p.mu.Unlock()
	if buf != nil && ioOwner != nil {
		ioOwner.releaseTransferBuffer(buf)
	}
	if comp != nil {
		_ = comp.Resolve(noopHostResolve)
	}
}

// External HTTP messages can be forwarded without entering a component callback
// from a network goroutine. Guest-backed messages use the scheduled pump above.
type httpExternalPump struct {
	mu       sync.Mutex
	body     *httpBody
	closeErr error
	trailer  http.Header
	expected *uint64
	seen     uint64
	once     sync.Once
}

func (p *httpExternalPump) Read(data []byte) (int, error) {
	p.mu.Lock()
	body := p.body
	if body == nil {
		err := p.closeErr
		p.mu.Unlock()
		return 0, err
	}
	// Keep the body alive through readerMu.Unlock, including when Close runs
	// concurrently or this read closes the pump at EOF.
	body.acquire()
	p.mu.Unlock()
	defer body.release()
	body.readerMu.Lock()
	defer body.readerMu.Unlock()
	n, err := body.readExternal(data)
	if uint64(n) > ^uint64(0)-p.seen {
		err = httpErr(body.sizeFailure)
	} else {
		p.seen += uint64(n)
	}
	if p.expected != nil && (p.seen > *p.expected || err == io.EOF && p.seen != *p.expected) {
		err = httpSizeError(body.sizeFailure, p.seen)
	}
	if err == io.EOF {
		body.mu.Lock()
		fields := body.trailersValue
		body.mu.Unlock()
		if fields != nil && p.trailer != nil {
			fields.ForEach(func(field host.HTTPField) {
				p.trailer.Add(field.Name, field.Value)
			})
		}
		body.transferred()
		p.Close()
	} else if err != nil {
		body.end(err)
	}
	return n, err
}
func (p *httpExternalPump) Close() error {
	p.once.Do(func() {
		p.mu.Lock()
		body := p.body
		body.mu.Lock()
		transmitted := body.transmitted
		body.mu.Unlock()
		p.body = nil
		if transmitted {
			p.closeErr = io.EOF
		} else {
			p.closeErr = io.ErrClosedPipe
		}
		p.mu.Unlock()
		if !transmitted {
			body.dispose(nil, errConnectionTerminated)
		}
		body.release()
	})
	return nil
}
