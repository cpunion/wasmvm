//go:build linux || darwin

package preview3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/cpunion/wasmvm/pkg/component"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type delayedUnwindReader struct {
	started chan struct{}
	unblock chan struct{}
}

func (r *delayedUnwindReader) Read([]byte) (int, error) {
	close(r.started)
	<-r.unblock
	return 0, io.ErrClosedPipe
}

func (r *delayedUnwindReader) Close() error {
	return nil
}

// Closing the stream leaves the blocked read worker as the sole body owner.
func TestHTTPBodyReadWorkerRetainsBodyOnCancel(t *testing.T) {
	p := httpOwner(t, HTTPConfig{})
	in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
	reader := &delayedUnwindReader{
		started: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	b, err := p.newBody()
	if err != nil {
		t.Fatal(err)
	}
	b.reader = reader
	releaseBody := sync.OnceFunc(b.release)
	defer releaseBody()
	unblockRead := sync.OnceFunc(func() { close(reader.unblock) })
	defer unblockRead()
	var stream component.Value
	fn, err := in.Function("types", "[constructor]fields")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fn.CallWithResultPrepared(context.Background(), component.CallOptions{}, func(c *component.Caller) ([]component.Value, error) {
		var failed error
		stream, failed = b.byteSource(c, component.ByteStreamType())
		return nil, failed
	}, func(c *component.Caller, v *component.Value) error {
		if v != nil && v.Resource != nil {
			_ = c.DropResource(v.Resource)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	readCtx, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	readErr := make(chan error, 1)
	go func() {
		_, err := in.ReadAsync(readCtx, stream.Resource, 16, component.CallOptions{})
		readErr <- err
	}()
	select {
	case <-reader.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never entered reader.Read")
	}
	cancelRead()
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("cancelled ReadAsync succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled ReadAsync did not return")
	}
	if _, err := in.DropAsync(nil, stream.Resource, component.CallOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		closed := b.readerClosed && !b.closeQueued
		b.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader closure did not finish while the read was blocked")
		}
		time.Sleep(time.Millisecond)
	}
	releaseBody()
	p.mu.Lock()
	_, liveWhileReading := p.bodies[b]
	b.mu.Lock()
	refs := b.refs
	b.mu.Unlock()
	p.mu.Unlock()
	if !liveWhileReading || refs != 1 {
		t.Fatalf("worker body live = %v, refs = %d, want one live reference", liveWhileReading, refs)
	}

	unblockRead()
	p.workers.Wait()

	p.mu.Lock()
	live := len(p.bodies)
	p.mu.Unlock()
	if live != 0 {
		t.Fatalf("body leaked after worker exit: live=%d", live)
	}
}

// A blocked response keeps the incoming call alive after headers return.
func TestHTTPIncomingWorkerKeepsRequestBodyUntilResponseCloses(t *testing.T) {
	compiled := compileFixture(t, "interpreter", "world-rust-http")
	payload := bytes.Repeat([]byte("a"), 128*1024)
	for _, tc := range []struct {
		name string
		make func() (*http.Request, error)
	}{
		{"snapshot", func() (*http.Request, error) {
			return NewSnapshotRequest(context.Background(), "POST", "http://localhost/echo", string(payload))
		}},
		{"bytes-reader", func() (*http.Request, error) {
			return http.NewRequestWithContext(context.Background(), "POST", "http://localhost/echo", bytes.NewReader(payload))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := worldOwnerForTest(t, WorldConfig{})
			in := instantiate(t, compiled, w.Imports())
			req, err := tc.make()
			if err != nil {
				t.Fatal(err)
			}
			resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			p := w.HTTP()
			callDone := resp.Body.(*httpCallBody).done
			deadline := time.Now().Add(2 * time.Second)
			var requestBody *httpBody
			for {
				select {
				case <-callDone:
					t.Fatal("incoming call finished before response started draining")
				default:
				}
				p.mu.Lock()
				requestBody = nil
				var ready bool
				for body := range p.bodies {
					body.mu.Lock()
					if body.reader == req.Body {
						requestBody = body
						ready = body.readerClosed && body.refs == 1
					}
					body.mu.Unlock()
					if requestBody != nil {
						break
					}
				}
				p.mu.Unlock()
				if requestBody == nil {
					t.Fatal("request body was released while the incoming call was still running")
				}
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("request body did not reach its final worker reference")
				}
				time.Sleep(time.Millisecond)
			}
			b2, err := p.newBody()
			if err != nil {
				t.Fatal(err)
			}
			if err := resp.Body.Close(); err != nil {
				b2.release()
				t.Fatal(err)
			}
			b2.mu.Lock()
			closed, failure := b2.closed, b2.failure
			b2.mu.Unlock()
			b2.release()
			if b2 == requestBody || closed {
				t.Fatalf("incoming worker touched a recycled body: closed=%v failure=%v", closed, failure)
			}
			p.mu.Lock()
			live := len(p.bodies)
			p.mu.Unlock()
			if live != 0 {
				t.Fatalf("leaked live bodies after close: %d", live)
			}
		})
	}
}

func TestHTTPNewMessageFailureDisposesBeforeRelease(t *testing.T) {
	t.Run("failure-after-newBody-keeps-body-until-rollback-finishes", func(t *testing.T) {
		p := httpOwner(t, HTTPConfig{})
		in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
		a := httpAPI{t, in}
		f := a.function("types", "[static]request.new")
		_, tt := f.Info().Parameter(2)
		headers := a.call("[constructor]fields")
		trailers := a.source(tt, httpOK(component.Value{}))

		// Make take(headers) fail after p.newBody() succeeds, leaving the
		// constructor as the sole owner of the newly allocated httpBody.
		p.mu.Lock()
		var headerEntry *httpEntry
		for _, e := range p.entries {
			if e.kind == "fields" {
				e.children = 1
				headerEntry = e
				break
			}
		}
		p.mu.Unlock()
		if headerEntry == nil {
			t.Fatal("missing fields entry")
		}

		_, err := f.Call(context.Background(), []component.Value{
			headers,
			component.Value{},
			trailers,
			component.Value{},
		}, component.CallOptions{})
		if !errors.Is(err, wasm.ErrTrap) {
			t.Fatalf("request.new error = %v, want %v", err, wasm.ErrTrap)
		}

		p.mu.Lock()
		live := len(p.bodies)
		var pooled *httpBody
		if len(p.freeBodies) > 0 {
			pooled = p.freeBodies[len(p.freeBodies)-1]
		}
		headerEntry.children = 0
		p.mu.Unlock()
		if live != 0 {
			t.Fatalf("leaked live bodies after failed newMessage: %d", live)
		}
		if pooled != nil {
			pooled.mu.Lock()
			corrupted := pooled.closed
			pooled.mu.Unlock()
			if corrupted {
				t.Fatal("pooled httpBody was mutated by rollback after release")
			}
		}
	})

	t.Run("newBody-limit-failure-drops-input-resources", func(t *testing.T) {
		p := httpOwner(t, HTTPConfig{MaxMessages: 1})
		in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
		a := httpAPI{t, in}
		held, err := p.newBody()
		if err != nil {
			t.Fatal(err)
		}
		defer held.release()

		f := a.function("types", "[static]request.new")
		_, tt := f.Info().Parameter(2)
		headers := a.call("[constructor]fields")
		trailers := a.source(tt, httpOK(component.Value{}))

		_, err = f.Call(context.Background(), []component.Value{
			headers,
			component.Value{},
			trailers,
			component.Value{},
		}, component.CallOptions{})
		if !errors.Is(err, wasm.ErrLimit) {
			t.Fatalf("request.new error = %v, want %v", err, wasm.ErrLimit)
		}
		p.mu.Lock()
		entries := len(p.entries)
		p.mu.Unlock()
		if entries != 0 {
			t.Fatalf("input fields resource leaked on newBody failure: entries=%d", entries)
		}
	})
}

func TestHTTPSendWorkerReleasesBodyBeforePublish(t *testing.T) {
	p := httpOwner(t, HTTPConfig{
		MaxMessages: 2,
		Handler: func(_ context.Context, _ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: http.NoBody, ContentLength: 0}, nil
		},
	})
	in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
	a := httpAPI{t, in}

	for i := range 20 {
		req, tx := a.message("request", "", httpOK(component.Value{}), component.Value{})
		a.call("[method]request.set-scheme", req, component.Value{Case: 1, Elements: []component.Value{{Case: 0}}})
		a.call("[method]request.set-authority", req, component.Value{Case: 1, Elements: []component.Value{{Text: "localhost"}}})
		a.call("[method]request.set-path-with-query", req, component.Value{Case: 1, Elements: []component.Value{{Text: "/"}}})
		a.dropAsync(tx)

		res := a.invoke("handler", "handle", req)
		if res.Case != 0 {
			t.Fatalf("iter %d: handler.handle returned error case %d", i, res.Case)
		}
		// With MaxMessages=2, the response holds 1 slot and the completed request
		// body must already be released before the completion is published.
		p.mu.Lock()
		live := len(p.bodies)
		p.mu.Unlock()
		if live != 1 {
			t.Fatalf("iter %d: live bodies right after send publish = %d, want 1", i, live)
		}
		nextReq, nextTx := a.message("request", "", httpOK(component.Value{}), component.Value{})
		a.dropAsync(nextTx)
		a.drop(nextReq)
		a.drop(res.Elements[0])
		// Dropping the response closes its requestBody asynchronously via reap().
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.mu.Lock()
			rem := len(p.bodies)
			p.mu.Unlock()
			if rem == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("iter %d: dropped response body did not finish async cleanup (live=%d)", i, rem)
			}
			time.Sleep(time.Millisecond)
		}
	}
}
