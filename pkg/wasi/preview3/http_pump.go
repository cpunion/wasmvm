//go:build linux || darwin

package preview3

import (
	"io"
	"net/http"
	"sync"

	"github.com/cpunion/wasmvm/pkg/component"
)

var noopHostResolve = func(*component.Caller) (*component.Value, error) { return nil, nil }

var httpPumpLoopPool sync.Pool

// The external reader owns the blocking half of an unbuffered pipe. One
// bounded guest batch is retained by the existing task scheduler per message.
type httpPump struct {
	body      *httpBody
	reader    *io.PipeReader
	writer    *io.PipeWriter
	trailer   http.Header
	closeOnce sync.Once
}

// httpPumpLoop owns the internal component-scheduled read/write cycle and its
// pre-bound callbacks. It never escapes to external callers and is recycled
// strictly once in cleanupSchedule after all worker goroutines have joined.
type httpPumpLoop struct {
	body      *httpBody
	ioOwner   *IO
	writer    *io.PipeWriter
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

	writeWG          sync.WaitGroup
	writeNext        []*component.Resource
	writePendingBuf  []byte
	writeFailure     error
	writeCount       uint32
	writeClosed      bool
	writeTransferred bool

	readWork    component.AsyncWork
	writeWork   component.AsyncWork
	readDst     component.ByteDestination
	readConsume func(*component.Caller, component.ReadResult, error) (*component.Value, error)
}

func acquireHTTPPumpLoop(b *httpBody, writer *io.PipeWriter, expected *uint64) *httpPumpLoop {
	p, ok := httpPumpLoopPool.Get().(*httpPumpLoop)
	if !ok {
		p = &httpPumpLoop{}
		p.readDst = p.onReadDest
		p.readConsume = p.onReadConsume
		p.readWork = component.AsyncWork{Start: p.readStart, Done: p.readDone, Cleanup: p.readCleanup}
		p.writeWork = component.AsyncWork{Start: p.writeStart, Done: p.writeDone, Cleanup: p.writeCleanup}
	}
	p.body = b
	p.ioOwner = b.owner.network.io
	p.writer = writer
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
	p.writer = nil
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
	p.writeTransferred = false
	httpPumpLoopPool.Put(p)
}

func (p *httpPumpLoop) cleanupSchedule() {
	if p.cleanedUp {
		return
	}
	p.cleanedUp = true
	if !p.finished {
		p.body.dispose(nil, errConnectionTerminated)
		p.writer.CloseWithError(errConnectionTerminated)
	}
	p.body.release()
	releaseHTTPPumpLoop(p)
}

func (p *httpPump) Read(data []byte) (int, error) {
	n, err := p.reader.Read(data)
	if err == io.EOF {
		p.finish(true)
	}
	return n, err
}

func (p *httpPump) Close() error {
	p.finish(false)
	return nil
}

func (p *httpPump) finish(eof bool) {
	p.closeOnce.Do(func() {
		b := p.body
		b.clearPumpHook(p)
		if eof {
			b.mu.Lock()
			fields := b.trailersValue
			b.mu.Unlock()
			if fields != nil {
				for _, field := range fields.Entries() {
					p.trailer.Add(field.Name, field.Value)
				}
			}
			b.transferred()
		} else {
			b.mu.Lock()
			transmitted := b.transmitted
			b.mu.Unlock()
			if !transmitted {
				b.dispose(nil, errConnectionTerminated)
			}
			_ = p.reader.Close()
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
	reader, writer := io.Pipe()
	pump := &httpPump{body: b, reader: reader, writer: writer, trailer: trailer}
	loop := acquireHTTPPumpLoop(b, writer, expected)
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
	p.writer.CloseWithError(err)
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
func (p *httpPumpLoop) writeStart(c *component.Caller, owned []*component.Resource) (*component.HostCompletion, error) {
	p.writeNext = owned
	completion := component.NewHostCompletion()
	ctx := c.Context()
	writeBuf := p.writePendingBuf
	p.writePendingBuf = nil
	count, closed := p.writeCount, p.writeClosed
	// Cancellation must wake the writer before the scheduled body reference is released.
	p.writeWG.Add(1)
	if err := p.body.owner.worker(func() {
		defer func() {
			if recover() != nil {
				p.writeFailure = httpErr("internal-error")
			}
			if writeBuf != nil {
				p.ioOwner.releaseTransferBuffer(writeBuf)
			}
			if p.writeFailure != nil {
				p.writer.CloseWithError(p.writeFailure)
				p.body.dispose(nil, p.writeFailure)
			}
			p.writeWG.Done()
			if ctx.Err() != nil {
				completion.Cancelled()
			} else {
				completion.Resolve(noopHostResolve)
			}
		}()
		if count != 0 {
			_, p.writeFailure = p.writer.Write(writeBuf[:count:count])
		}
		if p.writeFailure == nil && closed {
			p.body.end(nil)
			done := p.body.trailerDoneChan()
			if done != nil {
				bodyCtx := p.body.waitContext()
				select {
				case <-done:
				case <-bodyCtx.Done():
					p.writeFailure = bodyCtx.Err()
				case <-ctx.Done():
					p.writeFailure = ctx.Err()
				}
			}
			p.body.mu.Lock()
			if p.writeFailure == nil {
				p.writeFailure = p.body.failure
			}
			p.body.mu.Unlock()
			if p.writeFailure == nil {
				p.writeFailure = p.writer.Close()
			}
		}
	}); err != nil {
		p.writeWG.Done()
		p.writePendingBuf = writeBuf
		return nil, err
	}
	return completion, nil
}
func (p *httpPumpLoop) writeDone(c *component.Caller, cancelled bool) error {
	if cancelled || p.writeFailure != nil {
		p.fail(errConnectionTerminated)
		return nil
	}
	if p.writeClosed {
		p.finished = true
		return nil
	}
	next := p.writeNext
	p.writeNext = nil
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
		p.writeWG.Wait()
		p.cleanupSchedule()
	}
}
func (p *httpPumpLoop) scheduleWrite(c *component.Caller, refs []*component.Resource, buf []byte, count uint32, closed bool) error {
	p.writeNext, p.writePendingBuf, p.writeFailure = nil, buf, nil
	p.writeCount, p.writeClosed, p.writeTransferred = count, closed, false
	work := p.writeWork
	work.Owned = refs
	return c.Schedule(work)
}

func (p *httpPump) abort(err error) {
	if err == nil {
		err = errConnectionTerminated
	}
	_ = p.writer.CloseWithError(err)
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
		if fields != nil {
			for _, field := range fields.Entries() {
				p.trailer.Add(field.Name, field.Value)
			}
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
		done := body.eof
		body.mu.Unlock()
		p.body = nil
		if !done {
			p.closeErr = io.ErrClosedPipe
		} else {
			p.closeErr = io.EOF
		}
		p.mu.Unlock()
		if !done {
			body.dispose(nil, httpErr("connection-terminated"))
		}
		body.release()
	})
	return nil
}
