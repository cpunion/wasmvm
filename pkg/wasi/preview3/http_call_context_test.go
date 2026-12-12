//go:build linux || darwin

package preview3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cpunion/wasmvm/pkg/component"
)

func TestHTTPCallContextTimeoutAndClose(t *testing.T) {
	t.Run("handler-timeout", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{HTTP: HTTPConfig{Timeout: 600 * time.Millisecond}})
		in := instantiate(t, compileFixture(t, "native", "world-rust-http"), w.Imports())
		pr, pw := io.Pipe()
		defer pw.Close()
		req := httptest.NewRequest("POST", "http://localhost/", pr)
		start := time.Now()
		resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handler timeout error = %v, want %v", err, context.DeadlineExceeded)
		}
		if elapsed := time.Since(start); elapsed < 500*time.Millisecond || elapsed > 3*time.Second {
			t.Fatalf("handler timeout elapsed = %v, want within [500ms, 3s]", elapsed)
		}
	})

	t.Run("close-cancels-call", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{HTTP: HTTPConfig{Timeout: 30 * time.Second}})
		in := instantiate(t, compileFixture(t, "native", "world-rust-http"), w.Imports())
		reader := &observedHTTPBlockedReader{httpBlockedReader: newHTTPBlockedReader(), started: make(chan struct{})}
		req := httptest.NewRequest("POST", "http://localhost/", reader)
		done := make(chan error, 1)
		go func() {
			resp, err := w.HTTP().CallIncoming(context.Background(), in, req, component.CallOptions{})
			if resp != nil {
				_ = resp.Body.Close()
			}
			done <- err
		}()
		select {
		case <-reader.started:
		case <-time.After(3 * time.Second):
			t.Fatal("request did not enter the reader")
		}
		w.HTTP().Close()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected error after HTTP.Close")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("HTTP.Close did not cancel active call")
		}
	})
}

func TestHTTPCallContextPreservesParentAndTimeoutCause(t *testing.T) {
	type key struct{}
	w := worldOwnerForTest(t, WorldConfig{HTTP: HTTPConfig{Timeout: 550 * time.Millisecond}})
	parent := context.WithoutCancel(context.WithValue(context.Background(), key{}, "request"))
	call := w.HTTP().startCallCtx(parent)
	defer call.finish()
	if got := call.Value(key{}); got != "request" {
		t.Fatalf("call context value = %v", got)
	}
	child, cancel := context.WithCancel(call)
	defer cancel()
	select {
	case <-child.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("call deadline did not propagate to the child")
	}
	for _, ctx := range []context.Context{call, child} {
		if ctx.Err() != context.DeadlineExceeded || context.Cause(ctx) != context.DeadlineExceeded {
			t.Fatalf("deadline error = %v, cause = %v", ctx.Err(), context.Cause(ctx))
		}
	}
}

func TestHTTPStreamingBodyPoolingAndBestFitTransferBuffer(t *testing.T) {
	w := worldOwnerForTest(t, WorldConfig{})
	p := w.HTTP()
	in := instantiate(t, compileFixture(t, "native", "world-rust-http"), w.Imports())

	payload := bytes.Repeat([]byte("abcd1234"), 8192) // 64 KiB
	for range 2 {
		req := httptest.NewRequest("POST", "http://localhost/", bytes.NewReader(payload))
		resp, err := p.CallIncoming(context.Background(), in, req, component.CallOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("streaming echo mismatch: got %d bytes, want %d", len(got), len(payload))
		}
	}
	p.mu.Lock()
	pooled := len(p.freeBodies)
	p.mu.Unlock()
	if pooled < 2 {
		t.Fatalf("expected request and response httpBody to be pooled, got %d", pooled)
	}

	// Best-fit transfer buffer pool must not discard a 64 KiB buffer behind a 16 B buffer.
	ioOwner := p.network.io
	big := make([]byte, 65536)
	small := make([]byte, 16)
	ioOwner.mu.Lock()
	ioOwner.idleBuffers = nil
	ioOwner.mu.Unlock()
	ioOwner.releaseTransferBuffer(big)
	ioOwner.releaseTransferBuffer(small)
	gotBig := ioOwner.acquireTransferBuffer(65536)
	if &gotBig[0] != &big[0] {
		t.Fatal("acquireTransferBuffer did not reuse 64 KiB buffer behind 16 B buffer")
	}
	gotSmall := ioOwner.acquireTransferBuffer(16)
	if &gotSmall[0] != &small[0] {
		t.Fatal("acquireTransferBuffer did not reuse remaining 16 B buffer")
	}
}

func TestHTTPCallAndBodyContextAfterFuncPaths(t *testing.T) {
	w := worldOwnerForTest(t, WorldConfig{HTTP: HTTPConfig{Timeout: 5 * time.Second}})
	p := w.HTTP()
	parent, parentCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer parentCancel()
	call := p.startCallCtx(parent)
	if d, ok := call.Deadline(); !ok || time.Until(d) > time.Second {
		t.Fatalf("call deadline = %v, ok=%v", d, ok)
	}
	if stop := call.AfterFunc(nil); stop() {
		t.Fatal("nil callback stopped")
	}
	if (httpCancelToken{}).stop() {
		t.Fatal("zero token reported stopped")
	}
	stop0 := call.AfterFunc(func() {})
	if !stop0() || stop0() {
		t.Fatal("stop0 did not stop once")
	}
	fired := make(chan int, 6)
	s0 := call.AfterFunc(func() { fired <- 0 })
	s1 := call.AfterFunc(func() { fired <- 1 })
	s2 := call.AfterFunc(func() { fired <- 2 })
	s3 := call.AfterFunc(func() { fired <- 3 })
	s4 := call.AfterFunc(func() { fired <- 4 })
	extraStop := call.watchCancel(func() { fired <- 99 })
	if !extraStop.stop() || extraStop.stop() {
		t.Fatal("overflow extraStop did not stop once")
	}
	parentCancel()
	for range 5 {
		select {
		case v := <-fired:
			if v == 99 {
				t.Fatal("stopped overflow watcher fired")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("call watcher did not fire on parent cancel")
		}
	}
	if s0() || s1() || s2() || s3() || s4() {
		t.Fatal("fired call watchers reported stopped")
	}
	late := make(chan struct{})
	if call.AfterFunc(func() { close(late) })() {
		t.Fatal("late call watcher reported stopped")
	}
	if _, ok := any(call).(interface{ AfterFunc(func()) func() bool }); !ok {
		t.Fatal("httpCallContext must implement AfterFunc")
	}
	<-late
	call.finish()

	b, err := p.newBody()
	if err != nil {
		t.Fatal(err)
	}
	defer b.release()
	bctx := b.waitContext()
	if _, ok := any(bctx).(interface{ AfterFunc(func()) func() bool }); !ok {
		t.Fatal("httpBodyContext must implement AfterFunc")
	}
	if _, ok := bctx.Deadline(); ok || bctx.Value(struct{}{}) != nil {
		t.Fatal("unexpected body context metadata")
	}
	if b.afterCancel(nil)() {
		t.Fatal("nil body watcher reported stopped")
	}
	bs0 := b.afterCancel(func() {})
	bs1 := b.afterCancel(func() {})
	bs2 := b.afterCancel(func() {})
	if !bs0() || bs0() || !bs1() || bs1() || !bs2() || bs2() {
		t.Fatal("body watchers did not unregister once")
	}
	bodyFired := make(chan int, 3)
	bf0 := b.afterCancel(func() { bodyFired <- 0 })
	bf1 := b.afterCancel(func() { bodyFired <- 1 })
	bf2 := b.afterCancel(func() { bodyFired <- 2 })
	bodyDone := bctx.Done()
	select {
	case <-bodyDone:
		t.Fatal("body Done closed prematurely")
	default:
	}
	b.dispose(nil, errConnectionTerminated)
	select {
	case <-bodyDone:
	default:
		t.Fatal("body Done not closed on dispose")
	}
	if bctx.Err() != context.Canceled {
		t.Fatalf("body Err after dispose = %v", bctx.Err())
	}
	for range 3 {
		select {
		case <-bodyFired:
		case <-time.After(2 * time.Second):
			t.Fatal("body watcher did not fire on dispose")
		}
	}
	if bf0() || bf1() || bf2() {
		t.Fatal("fired body watchers reported stopped")
	}
	bodyLate := make(chan struct{})
	if b.afterCancel(func() { close(bodyLate) })() {
		t.Fatal("late body watcher reported stopped")
	}
	<-bodyLate
}
