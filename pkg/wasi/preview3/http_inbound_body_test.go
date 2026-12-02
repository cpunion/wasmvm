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
)

type observedHTTPBlockedReader struct {
	*httpBlockedReader
	started chan struct{}
	observe sync.Once
}

func (r *observedHTTPBlockedReader) Read(dst []byte) (int, error) {
	r.observe.Do(func() { close(r.started) })
	return r.httpBlockedReader.Read(dst)
}

func TestHTTPInboundRequestTimeoutAndBodyPooling(t *testing.T) {
	t.Run("inbound-blocked-reader-respects-config-timeout", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{HTTP: HTTPConfig{Timeout: 200 * time.Millisecond}})
		in := instantiate(t, compileFixture(t, "interpreter", "world-rust-http"), w.Imports())
		blocked := &observedHTTPBlockedReader{
			httpBlockedReader: newHTTPBlockedReader(),
			started:           make(chan struct{}),
		}
		req, err := http.NewRequestWithContext(context.Background(), "POST", "http://localhost/echo", blocked)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = 16
		start := time.Now()
		resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked inbound request error = %v, want %v", err, context.DeadlineExceeded)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("inbound request timeout took too long: %v", elapsed)
		}
		select {
		case <-blocked.started:
		default:
			t.Fatal("request expired before entering the read")
		}
		select {
		case <-blocked.done:
		case <-time.After(time.Second):
			t.Fatal("blocked inbound reader was not closed on timeout")
		}
	})

	t.Run("inbound-bytes-reader-reuses-pooled-httpBody", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		in := instantiate(t, compileFixture(t, "interpreter", "world-rust-http"), w.Imports())
		payload := []byte("0123456789abcdef")
		for range 4 {
			req, err := http.NewRequestWithContext(context.Background(), "POST", "http://localhost/echo", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("got %q, want %q", got, payload)
			}
		}
		p := w.HTTP()
		p.mu.Lock()
		freeCount := len(p.freeBodies)
		liveCount := len(p.bodies)
		p.mu.Unlock()
		if liveCount != 0 {
			t.Fatalf("leaked live bodies: %d", liveCount)
		}
		if freeCount == 0 {
			t.Fatal("expected inbound request httpBody to return to freeBodies pool")
		}
	})

	t.Run("running-network-stop-prevents-body-reuse", func(t *testing.T) {
		p := httpOwner(t, HTTPConfig{})
		b, err := p.newBody()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan struct{})
		unblock := make(chan struct{})
		done := make(chan struct{})
		defer func() {
			close(unblock)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("network callback did not finish")
			}
		}()
		b.mu.Lock()
		b.reader = http.NoBody
		b.networkStop = context.AfterFunc(ctx, func() {
			close(started)
			<-unblock
			b.dispose(nil, ctx.Err())
			close(done)
		})
		b.mu.Unlock()

		cancel()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("network callback did not start")
		}
		b.release()
		replacement, err := p.newBody()
		if err != nil {
			t.Fatal(err)
		}
		defer replacement.release()
		if replacement == b {
			t.Fatal("body with a live cancellation callback went back to the pool")
		}
	})
}

func TestHTTPExternalPumpKeepsBodyUntilReadUnlocks(t *testing.T) {
	provider := httpOwner(t, HTTPConfig{})
	body, err := provider.newBody()
	if err != nil {
		t.Fatal(err)
	}
	body.reader = io.NopCloser(bytes.NewReader([]byte("forwarded")))
	pump := &httpExternalPump{body: body}
	defer pump.Close()
	data, err := io.ReadAll(pump)
	if err != nil || string(data) != "forwarded" {
		t.Fatalf("forwarded body = %q, %v", data, err)
	}

	reused, err := provider.newBody()
	if err != nil {
		t.Fatal(err)
	}
	defer reused.release()
	if reused != body {
		t.Fatal("expected the completed body to be reused")
	}
	var out [1]byte
	if n, err := pump.Read(out[:]); n != 0 || err != io.EOF {
		t.Fatalf("read after EOF and body reuse = %d, %v", n, err)
	}
}

func TestHTTPExternalPumpCloseInterruptsActiveRead(t *testing.T) {
	provider := httpOwner(t, HTTPConfig{})
	body, err := provider.newBody()
	if err != nil {
		t.Fatal(err)
	}
	reader := &observedHTTPBlockedReader{
		httpBlockedReader: newHTTPBlockedReader(),
		started:           make(chan struct{}),
	}
	body.reader = reader
	pump := &httpExternalPump{body: body}
	defer pump.Close()
	readDone := make(chan error, 1)
	go func() {
		var buf [1]byte
		_, err := pump.Read(buf[:])
		readDone <- err
	}()
	select {
	case <-reader.started:
	case <-time.After(2 * time.Second):
		t.Fatal("forwarded body read did not start")
	}
	if err := pump.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("active read returned without a close error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing the pump did not interrupt its active read")
	}
	var buf [1]byte
	if n, err := pump.Read(buf[:]); n != 0 || err != io.ErrClosedPipe {
		t.Fatalf("read after close = %d, %v", n, err)
	}
}
