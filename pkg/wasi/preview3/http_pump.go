//go:build linux || darwin

package preview3

import (
	"io"
	"net/http"
	"sync"

	"github.com/cpunion/wasmvm/pkg/component"
)

// The external reader owns the blocking half of an unbuffered pipe. One
// bounded guest batch is retained by the existing task scheduler per message.
type httpPump struct {
	body      *httpBody
	reader    *io.PipeReader
	writer    *io.PipeWriter
	trailer   http.Header
	expected  *uint64
	written   uint64
	finished  bool
	closeOnce sync.Once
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
	pump := &httpPump{body: b, reader: reader, writer: writer, trailer: trailer, expected: expected}
	b.setPumpHook(pump)
	b.mu.Lock()
	original, trailing, anchor := b.original, b.trailers, b.anchor
	b.mu.Unlock()
	var refs []*component.Resource
	if original != nil {
		refs = append(refs, original)
	}
	if trailing != nil {
		refs = append(refs, trailing)
	}
	b.acquire()
	var release sync.Once
	cleanup := func() {
		release.Do(func() {
			if !pump.finished {
				b.dispose(nil, httpErr("connection-terminated"))
				writer.CloseWithError(httpErr("connection-terminated"))
			}
			b.release()
		})
	}
	if err := pump.schedule(c, refs, original != nil, cleanup); err != nil {
		b.clearPumpHook(pump)
		cleanup()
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
func (p *httpPump) fail(err error) {
	if err == nil {
		err = httpErr("connection-terminated")
	}
	p.finished = true
	p.body.dispose(nil, err)
	p.writer.CloseWithError(err)
}
func (p *httpPump) schedule(c *component.Caller, refs []*component.Resource, hasBody bool, cleanup func()) error {
	var s struct {
		next        []*component.Resource
		buf         []byte
		failure     error
		count       uint32
		reserved    uint32
		closed      bool
		transferred bool
	}
	ioOwner := p.body.owner.network.io
	return c.Schedule(component.AsyncWork{Owned: refs, Start: func(c *component.Caller, owned []*component.Resource) (*component.HostCompletion, error) {
		s.next = owned
		if !hasBody {
			s.closed = true
			completion := component.NewHostCompletion()
			completion.Resolve(func(*component.Caller) (*component.Value, error) { return nil, nil })
			return completion, nil
		}
		limit := min(ioOwner.config.MaxWriteBytes, p.body.owner.config.BodyBufferBytes)
		return c.AwaitReadInto(p.body.ctx, owned[0], limit, func(total uint32) ([]byte, error) {
			if uint64(total) > ^uint64(0)-p.written {
				return nil, httpErr(p.body.sizeFailure)
			}
			size := p.written + uint64(total)
			if p.expected != nil && size > *p.expected {
				return nil, httpSizeError(p.body.sizeFailure, size)
			}
			if cap(s.buf) < int(total) {
				grown := ioOwner.acquireTransferBuffer(int(total))
				if s.reserved != 0 {
					copy(grown, s.buf[:s.reserved])
				}
				if s.buf != nil {
					ioOwner.releaseTransferBuffer(s.buf)
				}
				s.buf = grown
			}
			s.reserved = total
			return s.buf[:total], nil
		}, func(_ *component.Caller, result component.ReadResult, err error) (*component.Value, error) {
			s.count, s.closed, s.failure = result.Count, result.Closed, err
			return nil, nil
		})
	}, Done: func(c *component.Caller, cancelled bool) error {
		if cancelled || s.failure != nil {
			p.fail(httpTransportError(s.failure, "connection-terminated"))
			return nil
		}
		if uint64(s.count) > ^uint64(0)-p.written {
			p.fail(httpErr(p.body.sizeFailure))
			return nil
		}
		p.written += uint64(s.count)
		if p.expected != nil && (p.written > *p.expected || s.closed && p.written != *p.expected) {
			p.fail(httpSizeError(p.body.sizeFailure, p.written))
			return nil
		}
		if err := p.scheduleWrite(c, s.next, hasBody, s.buf, s.count, s.closed, cleanup); err != nil {
			return err
		}
		s.buf = nil
		s.transferred = true
		return nil
	}, Cleanup: func() {
		if s.buf != nil {
			ioOwner.releaseTransferBuffer(s.buf)
			s.buf = nil
		}
		if !s.transferred {
			cleanup()
		}
	}})
}
func (p *httpPump) scheduleWrite(c *component.Caller, refs []*component.Resource, hasBody bool, buf []byte, count uint32, closed bool, cleanup func()) error {
	s := struct {
		writer      sync.WaitGroup
		next        []*component.Resource
		pendingBuf  []byte
		failure     error
		transferred bool
	}{pendingBuf: buf}
	ioOwner := p.body.owner.network.io
	return c.Schedule(component.AsyncWork{Owned: refs, Start: func(c *component.Caller, owned []*component.Resource) (*component.HostCompletion, error) {
		s.next = owned
		completion := component.NewHostCompletion()
		ctx := c.Context()
		writeBuf := s.pendingBuf
		s.pendingBuf = nil
		// Cancellation must wake the writer before the scheduled body reference is released.
		s.writer.Add(1)
		if err := p.body.owner.worker(func() {
			defer func() {
				if recover() != nil {
					s.failure = httpErr("internal-error")
				}
				if writeBuf != nil {
					ioOwner.releaseTransferBuffer(writeBuf)
				}
				if s.failure != nil {
					p.writer.CloseWithError(s.failure)
					p.body.dispose(nil, s.failure)
				}
				s.writer.Done()
				if ctx.Err() != nil {
					completion.Cancelled()
				} else {
					completion.Resolve(func(*component.Caller) (*component.Value, error) { return nil, nil })
				}
			}()
			if count != 0 {
				_, s.failure = p.writer.Write(writeBuf[:count:count])
			}
			if s.failure == nil && closed {
				p.body.end(nil)
				done := p.body.trailerDoneChan()
				if done != nil {
					select {
					case <-done:
					case <-p.body.ctx.Done():
						s.failure = p.body.ctx.Err()
					case <-ctx.Done():
						s.failure = ctx.Err()
					}
				}
				p.body.mu.Lock()
				if s.failure == nil {
					s.failure = p.body.failure
				}
				p.body.mu.Unlock()
				if s.failure == nil {
					s.failure = p.writer.Close()
				}
			}
		}); err != nil {
			s.writer.Done()
			s.pendingBuf = writeBuf
			return nil, err
		}
		return completion, nil
	}, Done: func(c *component.Caller, cancelled bool) error {
		if cancelled || s.failure != nil {
			p.fail(httpErr("connection-terminated"))
			return nil
		}
		if closed {
			p.finished = true
			return nil
		}
		if err := p.schedule(c, s.next, hasBody, cleanup); err != nil {
			return err
		}
		s.transferred = true
		return nil
	}, Cleanup: func() {
		if s.pendingBuf != nil {
			ioOwner.releaseTransferBuffer(s.pendingBuf)
			s.pendingBuf = nil
		}
		if !s.transferred {
			if !p.finished {
				p.fail(errConnectionTerminated)
			}
			s.writer.Wait()
			cleanup()
		}
	}})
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
