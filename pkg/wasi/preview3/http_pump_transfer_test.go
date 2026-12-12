//go:build linux || darwin

package preview3

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cpunion/wasmvm/pkg/component"
)

func TestHTTPPumpDirectTransferBufferLifecycle(t *testing.T) {
	t.Run("streaming-64KiB-echo-reuses-transfer-buffer-on-response-pump", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		in := instantiate(t, compileFixture(t, "interpreter", "world-rust-http"), w.Imports())
		payload := bytes.Repeat([]byte("R"), 64*1024)
		ioOwner := w.IO()

		for round := range 2 {
			req, err := http.NewRequestWithContext(context.Background(), "POST", "http://localhost/echo", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
			if err != nil {
				t.Fatalf("round %d CallIncoming err = %v", round, err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("round %d ReadAll err = %v", round, err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("round %d Close err = %v", round, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("round %d payload mismatch len=%d", round, len(got))
			}
		}

		ioOwner.mu.Lock()
		idle := len(ioOwner.idleBuffers)
		ioOwner.mu.Unlock()
		if idle == 0 {
			t.Fatal("expected pooled transfer buffer returned to io.idleBuffers after streaming response")
		}
	})

	t.Run("oversized-response-releases-pooled-buffer-on-rejection", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		p := w.HTTP()
		ioOwner := w.IO()
		in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
		fn, err := in.Function("types", "[constructor]fields")
		if err != nil {
			t.Fatal(err)
		}
		ioOwner.mu.Lock()
		ioOwner.idleBuffers = nil
		ioOwner.mu.Unlock()

		var readErr error
		readDone := make(chan struct{})
		chunkSent := 0
		if _, err := fn.CallWithResultPrepared(context.Background(), component.CallOptions{}, func(c *component.Caller) ([]component.Value, error) {
			streamVal, err := c.NewSource(component.ByteStreamType(), component.AsyncSource{
				Read: func(*component.Caller, uint32) (*component.ReadCompletion, error) {
					rc := component.NewReadCompletion()
					chunkSent++
					n := chunkSent
					rc.Resolve(func(*component.Caller) (component.ReadResult, error) {
						if n == 1 {
							return component.ReadResult{Bytes: strings.Repeat("a", 8)}, nil
						}
						return component.ReadResult{Bytes: strings.Repeat("b", 8), Closed: true}, nil
					})
					return rc, nil
				},
			})
			if err != nil {
				return nil, err
			}
			body, err := p.newBody()
			if err != nil {
				return nil, err
			}
			expected := uint64(10)
			body.sizeFailure = "HTTP-response-body-size"
			body.original = streamVal.Resource
			pump, err := body.pump(c, http.Header{}, &expected)
			body.release()
			if err != nil {
				return nil, err
			}
			go func() {
				defer close(readDone)
				_, readErr = io.ReadAll(pump)
				_ = pump.Close()
			}()
			return nil, nil
		}, func(c *component.Caller, v *component.Value) error {
			if v != nil && v.Resource != nil {
				_ = c.DropResource(v.Resource)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		<-readDone
		if readErr == nil || !strings.Contains(readErr.Error(), "HTTP-response-body-size") {
			t.Fatalf("expected HTTP-response-body-size error, got %v", readErr)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ioOwner.mu.Lock()
			idle := len(ioOwner.idleBuffers)
			ioOwner.mu.Unlock()
			if idle > 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("pooled transfer buffer was not returned after oversized response rejection")
	})

	t.Run("concurrent-Instance-Close-during-blocked-pipe-write-releases-buffer", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		in := instantiate(t, compileFixture(t, "interpreter", "world-rust-http"), w.Imports())
		ioOwner := w.IO()
		payload := bytes.Repeat([]byte("W"), 16*1024)

		req, err := http.NewRequestWithContext(context.Background(), "POST", "http://localhost/echo", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// Do NOT read resp.Body so the httpPump worker blocks in p.writer.Write,
		// then concurrently close the instance and verify clean shutdown & buffer release.
		time.Sleep(20 * time.Millisecond)
		in.Close()
		_ = resp.Body.Close()
		if err := in.WaitClosed(context.Background()); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ioOwner.mu.Lock()
			idle := len(ioOwner.idleBuffers)
			ioOwner.mu.Unlock()
			if idle > 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("pooled transfer buffer was not returned after concurrent Instance.Close")
	})
}

func TestHTTPPumpAbortWakesAllReaders(t *testing.T) {
	p := newHTTPPump(nil, nil)
	started := make(chan struct{}, 2)
	done := make(chan error, 2)
	for range 2 {
		go func() {
			var buf [1]byte
			started <- struct{}{}
			_, err := p.Read(buf[:])
			done <- err
		}()
	}
	<-started
	<-started
	p.abort(io.ErrUnexpectedEOF)
	for range 2 {
		select {
		case err := <-done:
			if err != io.ErrUnexpectedEOF {
				t.Fatalf("Read returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("reader blocked after abort")
		}
	}
}

func TestHTTPPumpSubReadsTrailingErrorAndDelayedTrailers(t *testing.T) {
	t.Run("subreads-publishEOF-and-trailingErr", func(t *testing.T) {
		p := newHTTPPump(nil, nil)
		comp := component.NewHostCompletion()
		if err := p.publishBatch([]byte("abcdefghij"), 10, false, comp); err != nil {
			t.Fatal(err)
		}
		var out [4]byte
		n, err := p.Read(out[:])
		if err != nil || n != 4 || string(out[:n]) != "abcd" {
			t.Fatalf("subread 1 = (%q, %v)", out[:n], err)
		}
		// Mark EOF while batch is partially drained; final subread returns (n, io.EOF).
		p.publishEOF()
		n, err = p.Read(out[:])
		if err != nil || n != 4 || string(out[:n]) != "efgh" {
			t.Fatalf("subread 2 = (%q, %v)", out[:n], err)
		}
		n, err = p.Read(out[:])
		if err != io.EOF || n != 2 || string(out[:n]) != "ij" {
			t.Fatalf("subread 3 = (%q, %v), want (ij, EOF)", out[:n], err)
		}
		// Subsequent Read returns (0, io.EOF).
		if n, err = p.Read(out[:]); n != 0 || err != io.EOF {
			t.Fatalf("post-EOF Read = (%d, %v)", n, err)
		}

		// Trailing error delivered after draining buffered data, and publishBatch after Close fails.
		p2 := newHTTPPump(nil, nil)
		comp2 := component.NewHostCompletion()
		if err := p2.publishBatch([]byte("xyz"), 3, false, comp2); err != nil {
			t.Fatal(err)
		}
		p2.setTrailingErr(io.ErrUnexpectedEOF)
		n, err = p2.Read(out[:])
		if n != 3 || string(out[:n]) != "xyz" || err != io.ErrUnexpectedEOF {
			t.Fatalf("trailingErr Read = (%q, %v)", out[:n], err)
		}
		if n, err = p2.Read(out[:]); n != 0 || err != io.ErrUnexpectedEOF {
			t.Fatalf("post-trailingErr Read = (%d, %v)", n, err)
		}
		_ = p2.Close()
		if err := p2.publishBatch([]byte("late"), 4, false, component.NewHostCompletion()); err == nil {
			t.Fatal("publishBatch after Close succeeded")
		}
	})

	t.Run("zero-byte-EOF-awaits-delayed-trailers", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		p := w.HTTP()
		in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
		fn, err := in.Function("types", "[constructor]fields")
		if err != nil {
			t.Fatal(err)
		}
		trailers := http.Header{}
		readDone := make(chan error, 1)
		var gotBody []byte
		if _, err := fn.CallWithResultPrepared(context.Background(), component.CallOptions{}, func(c *component.Caller) ([]component.Value, error) {
			streamVal, err := c.NewSource(component.ByteStreamType(), component.AsyncSource{
				Read: func(*component.Caller, uint32) (*component.ReadCompletion, error) {
					rc := component.NewReadCompletion()
					_ = rc.ResolveValue(component.ReadResult{Closed: true}, nil)
					return rc, nil
				},
			})
			if err != nil {
				return nil, err
			}
			body, err := p.newBody()
			if err != nil {
				return nil, err
			}
			body.sizeFailure = "HTTP-response-body-size"
			body.original = streamVal.Resource
			body.hasTrailers = true
			pump, err := body.pump(c, trailers, nil)
			if err != nil {
				body.release()
				return nil, err
			}
			go func() {
				time.Sleep(15 * time.Millisecond)
				fields, ferr := p.fieldsFromHeader(http.Header{"X-Late-Trailer": []string{"ok"}})
				body.finishTrailers(fields, ferr)
				body.release()
			}()
			go func() {
				var rerr error
				gotBody, rerr = io.ReadAll(pump)
				_ = pump.Close()
				readDone <- rerr
			}()
			return nil, nil
		}, func(c *component.Caller, v *component.Value) error {
			if v != nil && v.Resource != nil {
				_ = c.DropResource(v.Resource)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-readDone; err != nil {
			t.Fatalf("delayed trailer ReadAll err = %v", err)
		}
		if len(gotBody) != 0 || trailers.Get("X-Late-Trailer") != "ok" {
			t.Fatalf("body=%q trailers=%v", gotBody, trailers)
		}
	})

	t.Run("peer-close-with-size-mismatch-sets-trailing-error", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		p := w.HTTP()
		in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
		fn, err := in.Function("types", "[constructor]fields")
		if err != nil {
			t.Fatal(err)
		}
		readDone := make(chan error, 1)
		var gotBody []byte
		if _, err := fn.CallWithResultPrepared(context.Background(), component.CallOptions{}, func(c *component.Caller) ([]component.Value, error) {
			streamVal, err := c.NewSource(component.ByteStreamType(), component.AsyncSource{
				Read: func(*component.Caller, uint32) (*component.ReadCompletion, error) {
					rc := component.NewReadCompletion()
					_ = rc.ResolveValue(component.ReadResult{Bytes: "short", Closed: true}, nil)
					return rc, nil
				},
			})
			if err != nil {
				return nil, err
			}
			body, err := p.newBody()
			if err != nil {
				return nil, err
			}
			expected := uint64(100)
			body.sizeFailure = "HTTP-response-body-size"
			body.original = streamVal.Resource
			pump, err := body.pump(c, http.Header{}, &expected)
			body.release()
			if err != nil {
				return nil, err
			}
			go func() {
				var rerr error
				gotBody, rerr = io.ReadAll(pump)
				_ = pump.Close()
				readDone <- rerr
			}()
			return nil, nil
		}, func(c *component.Caller, v *component.Value) error {
			if v != nil && v.Resource != nil {
				_ = c.DropResource(v.Resource)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		err = <-readDone
		if err == nil || !strings.Contains(err.Error(), "HTTP-response-body-size") {
			t.Fatalf("got body=%q err=%v, want HTTP-response-body-size", gotBody, err)
		}
	})
}
