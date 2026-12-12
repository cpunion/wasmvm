//go:build linux || darwin

package preview3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cpunion/wasmvm/internal/wasi/host"
	"github.com/cpunion/wasmvm/pkg/component"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type httpReply struct {
	mu               sync.Mutex
	ready, abandoned bool
	readyFlag        atomic.Bool
	done             chan struct{}
	response         *http.Response
	failure          error
}

func (r *httpReply) isReady() bool { return r.readyFlag.Load() }

func (r *httpReply) set(response *http.Response, err error) {
	r.mu.Lock()
	if r.ready || r.abandoned {
		r.mu.Unlock()
		if response != nil {
			response.Body.(*httpCallBody).discard()
		}
		return
	}
	r.ready = true
	r.readyFlag.Store(true)
	r.response = response
	r.failure = err
	if r.done != nil {
		close(r.done)
	}
	r.mu.Unlock()
}
func (r *httpReply) abandonNoErr() { _ = r.abandon() }

type httpStreamCall struct {
	reply    httpReply
	callBody httpCallBody
}

func (r *httpReply) abandon() error {
	r.mu.Lock()
	r.abandoned = true
	response := r.response
	failure := r.failure
	r.response = nil
	if !r.ready && r.done != nil {
		r.ready = true
		r.readyFlag.Store(true)
		close(r.done)
	}
	r.mu.Unlock()
	if response != nil {
		response.Body.(*httpCallBody).discard()
	}
	return failure
}

// CallIncoming invokes the pinned async handler on an idle Store. Response
// reads drive no guest code on the network goroutine: the ordinary component
// scheduler supplies bounded batches while the invocation owns the Store.
// Close the returned Body before closing the request-scoped provider/instance.
func (p *HTTP) CallIncoming(ctx context.Context, in *component.Instance, request *http.Request, options component.CallOptions) (*http.Response, error) {
	return p.callIncoming(ctx, in, request, options, nil)
}

func (p *HTTP) callIncoming(ctx context.Context, in *component.Instance, request *http.Request, options component.CallOptions, collector *httpCollector) (*http.Response, error) {
	if in == nil || request == nil {
		return nil, vm.ErrReference
	}
	if request.URL == nil {
		return nil, wasm.ErrInvalid
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.begin(ctx); err != nil {
		return nil, err
	}
	defer p.active.Done()
	function, err := in.Function(HTTPHandlerInterface, "handle")
	if err != nil {
		return nil, err
	}
	if p.checkedHandler.Load() != function {
		if err = httpWITFunctions["handler"]["handle"].check(p.types)(function.Info()); err != nil {
			return nil, err
		}
		p.checkedHandler.Store(function)
	}
	fields, err := p.fieldsFromHeader(request.Header)
	if err != nil {
		return nil, err
	}
	body, err := p.newBody()
	if err != nil {
		return nil, err
	}
	defer body.release()
	callCtx := p.startCallCtx(ctx)
	accepted := false
	defer func() {
		if !accepted {
			callCtx.finish()
			body.dispose(nil, httpErr("connection-terminated"))
		}
	}()
	reader := request.Body
	if reader == nil {
		reader = http.NoBody
	}
	_, isSnapshot := reader.(*snapshotReader)
	body.mu.Lock()
	body.reader = reader
	if collector == nil || !isSnapshot {
		body.cancelCallCtx = callCtx
		body.networkToken = callCtx.watchCancel(body.hooks.disposeCallCtx)
	}
	body.sizeFailure = "HTTP-request-body-size"
	if !isSnapshot || len(request.Trailer) != 0 {
		body.trailerSnapshot = func() (*host.HTTPFields, error) {
			if len(request.Trailer) == 0 {
				return nil, nil
			}
			fields, err := p.fieldsFromHeader(request.Trailer)
			if err != nil {
				return nil, httpErr("HTTP-request-trailer-section-size")
			}
			return fields, nil
		}
	}
	if request.ContentLength >= 0 {
		body.expectedValue = uint64(request.ContentLength)
		body.expected = &body.expectedValue
	}
	body.mu.Unlock()
	if err = p.reserveRequest(); err != nil {
		return nil, err
	}
	reserved := true
	defer func() {
		if reserved {
			p.releaseRequest()
		}
	}()
	authority := request.Host
	if authority == "" {
		authority = request.URL.Host
	}
	scheme := request.URL.Scheme
	if scheme == "" {
		scheme = "http"
		if request.TLS != nil {
			scheme = "https"
		}
	}
	path := request.URL.RequestURI()
	var reply *httpReply
	var streamCall *httpStreamCall
	var callDone chan struct{}
	if collector == nil {
		streamCall = &httpStreamCall{}
		streamCall.reply.done = make(chan struct{})
		reply = &streamCall.reply
		callDone = make(chan struct{})
	} else {
		reply = &collector.reply
	}
	if collector != nil {
		p.runIncoming(callCtx, function, options, fields, body, request.Method, path, scheme, authority, reply, nil, callDone, collector)
	} else {
		body.acquire()
		if err = p.worker(func() {
			p.runIncoming(callCtx, function, options, fields, body, request.Method, path, scheme, authority, reply, streamCall, callDone, nil)
		}); err != nil {
			body.release()
			return nil, err
		}
	}
	reserved = false
	accepted = true
	if collector != nil {
		defer callCtx.finish()
		defer collector.releaseBody()
		if collector.failure != nil {
			return nil, collector.failure
		}
		// runIncoming joined the guest tasks synchronously. The complete reply has
		// no channel handoff or streaming body lifetime left to manage.
		return reply.response, reply.failure
	}
	stopTok := callCtx.watchCancel(reply.abandonNoErr)
	<-reply.done
	stopTok.stop()
	reply.mu.Lock()
	response, failure, abandoned := reply.response, reply.failure, reply.abandoned
	reply.response = nil
	reply.mu.Unlock()
	if abandoned {
		callCtx.finish()
		if failure != nil {
			return nil, failure
		}
		return nil, callCtx.Err()
	}
	if failure != nil {
		callCtx.finish()
		return nil, failure
	}
	return response, nil
}

func (p *HTTP) runIncoming(callCtx *httpCallContext, function *component.Function, options component.CallOptions, fields *host.HTTPFields, body *httpBody, method, path, scheme, authority string, reply *httpReply, streamCall *httpStreamCall, callDone chan struct{}, collector *httpCollector) {
	if callDone != nil {
		defer close(callDone)
		defer body.release()
	}
	defer func() {
		if recover() != nil {
			body.dispose(nil, httpErr("internal-error"))
			reply.set(nil, httpErr("internal-error"))
			if collector != nil {
				collector.failure = httpErr("internal-error")
			}
			callCtx.finish()
		}
	}()
	defer p.releaseRequest()
	fuel, failed := function.CallWithResultPrepared(callCtx, options, func(c *component.Caller) ([]component.Value, error) {
		body.msg = httpMessage{
			headers:      fields,
			method:       method,
			pathVal:      path,
			schemeVal:    scheme,
			authorityVal: authority,
			body:         body,
		}
		body.msg.path = &body.msg.pathVal
		body.msg.scheme = &body.msg.schemeVal
		body.msg.authority = &body.msg.authorityVal
		body.msgEntry = httpEntry{kind: "request", message: &body.msg}
		input, failed := p.publish(c, &body.msgEntry)
		body.argBuf[0] = input
		return body.argBuf[:1], failed
	}, func(c *component.Caller, v *component.Value) error {
		if v == nil {
			return vm.ErrType
		}
		if v.Case == 1 {
			reply.set(nil, &httpError{value: v.Elements[0]})
			return nil
		}
		entry, failed := p.take(c, v.Elements[0], "response", false)
		if failed != nil {
			return failed
		}
		message := entry.message
		owned := true
		defer func() {
			if owned {
				message.body.dispose(c, errConnectionTerminated)
				message.body.release()
			}
		}()
		if message.status < 200 {
			return httpErr("HTTP-protocol-error")
		}
		length, failed := httpContentLength(message.headers)
		if failed != nil {
			return failed
		}
		if collector == nil {
			response := &http.Response{StatusCode: int(message.status), Header: httpHeader(message.headers), Trailer: http.Header{}, ContentLength: -1}
			stream, failed := message.body.pump(c, response.Trailer, length)
			if failed != nil {
				return failed
			}
			message.body.handled()
			message.body.mu.Lock()
			message.body.cancelCallCtx = callCtx
			message.body.mu.Unlock()
			cb := &streamCall.callBody
			cb.ReadCloser = stream
			cb.body = message.body
			cb.callCtx = callCtx
			cb.done = callDone
			cb.interruptToken = callCtx.watchCancel(message.body.hooks.disposeCallCtx)
			response.Body = cb
			owned = false
			reply.set(response, nil)
			return nil
		}
		collector.statusCode = int(message.status)
		collector.header = httpHeader(message.headers)
		collector.trailer = http.Header{}
		if failed = collector.collectBody(c, message.body, length); failed != nil {
			return failed
		}
		message.body.handled()
		collector.body = message.body
		owned = false
		reply.set(nil, nil)
		return nil
	})
	if failed != nil && errors.Is(failed, context.Canceled) && callCtx.Err() == context.DeadlineExceeded {
		failed = context.DeadlineExceeded
	}
	if collector != nil {
		collector.fuel, collector.failure = fuel, failed
	}
	if failed != nil {
		body.dispose(nil, failed)
		reply.set(nil, failed)
		callCtx.finish()
	} else if !reply.isReady() {
		reply.set(nil, errResponseIncomplete)
	}
}

type httpCallBody struct {
	io.ReadCloser
	body           *httpBody
	callCtx        *httpCallContext
	once           sync.Once
	done           <-chan struct{}
	eof            atomic.Bool
	interruptToken httpCancelToken
}

func (b *httpCallBody) discard() (err error) {
	b.once.Do(func() {
		if b.interruptToken.ctx != nil && !b.interruptToken.stop() && b.body != nil {
			b.body.markUnpooled()
		}
		err = b.ReadCloser.Close()
		if b.body != nil {
			b.body.release()
		}
		if b.callCtx != nil {
			b.callCtx.finish()
		}
	})
	return err
}

func (b *httpCallBody) Read(out []byte) (int, error) {
	n, err := b.ReadCloser.Read(out)
	if err == io.EOF {
		b.eof.Store(true)
	}
	return n, err
}
func (b *httpCallBody) Close() error {
	if b.eof.Load() {
		<-b.done
	}
	err := b.discard()
	<-b.done
	return err
}

// HTTPInstanceFactory supplies a fresh Store and request-scoped owners. Cleanup
// closes and joins the HTTP/network/IO owners and then the component instance.
type HTTPInstanceFactory func(context.Context) (*component.Instance, *HTTP, func(), error)

func HTTPHandler(factory HTTPInstanceFactory, options component.CallOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if factory == nil {
			http.Error(w, "HTTP component unavailable", 503)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		in, p, cleanup, err := factory(ctx)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			http.Error(w, "HTTP component unavailable", 503)
			return
		}
		if in == nil || p == nil || cleanup == nil {
			http.Error(w, "invalid HTTP component factory", 500)
			return
		}
		controller := http.NewResponseController(w)
		request := r.Clone(ctx)
		request.Body = &httpServerBody{ReadCloser: r.Body, interrupt: func() { _ = controller.SetReadDeadline(time.Now()) }}
		response, err := p.CallIncoming(ctx, in, request, options)
		if err != nil {
			p.Close()
			http.Error(w, "HTTP component failed", 502)
			return
		}
		defer response.Body.Close()
		for name, values := range response.Header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		if _, err = io.Copy(w, response.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
		for name, values := range response.Trailer {
			for _, value := range values {
				w.Header().Add(http.TrailerPrefix+name, value)
			}
		}
	})
}

// The deadline interrupts an unfinished server-side read before Body.Close.
// Some net/http bodies otherwise wait for a peer indefinitely during Close.
type httpServerBody struct {
	io.ReadCloser
	mu        sync.Mutex
	done      bool
	interrupt func()
}

func (b *httpServerBody) Read(out []byte) (int, error) {
	if b.ReadCloser == nil {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(out)
	if err != nil {
		b.mu.Lock()
		b.done = true
		b.mu.Unlock()
	}
	return n, err
}
func (b *httpServerBody) Close() error {
	b.mu.Lock()
	done := b.done
	b.mu.Unlock()
	if !done && b.interrupt != nil {
		b.interrupt()
	}
	if b.ReadCloser != nil {
		return b.ReadCloser.Close()
	}
	return nil
}
