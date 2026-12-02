//go:build linux || darwin

package preview3

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/cpunion/wasmvm/pkg/component"
)

func TestHTTPReadBufferLeasePartialAndConcurrentClose(t *testing.T) {
	ioOwner, err := NewIO(IOConfig{MaxReadBytes: 1024, MaxWriteBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer ioOwner.Close()

	// Partial reads retain the pooled buffer until both the unread tail and
	// every active copy batch release their references.
	buf := ioOwner.acquireTransferBuffer(1024)
	copy(buf, "abcdefgh")
	lease := newHTTPTransferLease(ioOwner, buf)
	rb := &httpReadBuffer{}
	first := rb.deliverLease(lease, 8, false, 3)
	lease.release() // simulate HostCompletion.close() dropping completion's ref
	if first.Lease == nil || string(first.Lease.Bytes) != "abc" || first.Closed {
		t.Fatalf("first = %+v", first)
	}
	first.Lease.Release()
	ioOwner.mu.Lock()
	idle := len(ioOwner.idleBuffers)
	ioOwner.mu.Unlock()
	if idle != 0 {
		t.Fatalf("buffer recycled while unread tail still held: idle=%d", idle)
	}

	// Zero-length probe leaves tail and lease intact.
	zero, ready := rb.take(0)
	if !ready || zero.Lease != nil || zero.Closed {
		t.Fatalf("zero probe = %+v ready=%v", zero, ready)
	}

	// Take a second partial chunk and close the buffer BEFORE the active copy
	// releases its ByteLease: backing buffer must stay out of idleBuffers until
	// the copy calls Release().
	mid, ready := rb.take(2)
	if !ready || mid.Lease == nil || string(mid.Lease.Bytes) != "de" || mid.Closed {
		t.Fatalf("mid = %+v ready=%v", mid, ready)
	}
	rb.close()
	ioOwner.mu.Lock()
	idle = len(ioOwner.idleBuffers)
	ioOwner.mu.Unlock()
	if idle != 0 {
		t.Fatalf("buffer recycled on close while active copy still held lease: idle=%d", idle)
	}
	if string(mid.Lease.Bytes) != "de" {
		t.Fatalf("active copy slice mutated after close: %q", mid.Lease.Bytes)
	}
	mid.Lease.Release()
	ioOwner.mu.Lock()
	idle = len(ioOwner.idleBuffers)
	ioOwner.mu.Unlock()
	if idle != 1 {
		t.Fatalf("buffer not recycled once after active copy released: idle=%d", idle)
	}

	// Late deliverLease into a closed buffer does not retain or leak the buffer.
	buf2 := ioOwner.acquireTransferBuffer(1024)
	lease2 := newHTTPTransferLease(ioOwner, buf2)
	late := rb.deliverLease(lease2, 4, true, 4)
	lease2.release()
	if late.Lease != nil || !late.Closed {
		t.Fatalf("late delivery = %+v", late)
	}
	ioOwner.mu.Lock()
	idle = len(ioOwner.idleBuffers)
	ioOwner.mu.Unlock()
	if idle != 1 {
		t.Fatalf("late buffer not returned on stopped buffer: idle=%d", idle)
	}
}

func TestHTTPInboundBorrowedTransferBufferLifecycle(t *testing.T) {
	t.Run("concurrent-Instance-Close-keeps-pooled-buffer-alive-during-copy", func(t *testing.T) {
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

		payload := bytes.Repeat([]byte("P"), 2048)
		b, err := p.newBody()
		if err != nil {
			t.Fatal(err)
		}
		defer b.release()
		b.reader = io.NopCloser(bytes.NewReader(payload))
		var stream component.Value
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

		// Read first half into destination callback, pause mid-copy while another
		// goroutine calls in.Close() (which immediately calls source.Close() ->
		// b.readBuf.close()!). The pooled buffer MUST NOT return to idleBuffers
		// until our copy finishes.
		inCopy := make(chan struct{})
		resumeCopy := make(chan struct{})
		var dst []byte
		readDone := make(chan error, 1)
		go func() {
			_, err := in.ReadAsyncInto(context.Background(), stream.Resource, 1024, func(n uint32) ([]byte, error) {
				dst = make([]byte, n)
				close(inCopy)
				<-resumeCopy
				return dst, nil
			}, component.CallOptions{})
			readDone <- err
		}()

		select {
		case <-inCopy:
		case <-time.After(2 * time.Second):
			t.Fatal("ReadAsyncInto did not reach copy callback")
		}
		closeDone := make(chan struct{})
		go func() {
			in.Close()
			close(closeDone)
		}()
		// Wait until source.Close() has run buffered.close() concurrently.
		deadline := time.Now().Add(2 * time.Second)
		for {
			b.readBuf.mu.Lock()
			stopped := b.readBuf.stopped
			b.readBuf.mu.Unlock()
			if stopped {
				break
			}
			if time.Now().After(deadline) {
				close(resumeCopy)
				t.Fatal("Instance.Close did not stop httpReadBuffer concurrently")
			}
			time.Sleep(time.Millisecond)
		}
		ioOwner.mu.Lock()
		idleDuringCopy := len(ioOwner.idleBuffers)
		ioOwner.mu.Unlock()
		if idleDuringCopy != 0 {
			close(resumeCopy)
			t.Fatalf("pooled buffer recycled (%d) while copy was still active!", idleDuringCopy)
		}

		close(resumeCopy)
		<-readDone
		<-closeDone
		if !bytes.Equal(dst, payload[:1024]) {
			t.Fatalf("copied prefix corrupted during concurrent Instance.Close (len=%d)", len(dst))
		}
		ioOwner.mu.Lock()
		idleAfter := len(ioOwner.idleBuffers)
		ioOwner.mu.Unlock()
		if idleAfter != 1 {
			t.Fatalf("expected pooled buffer returned once after copy finished, idle=%d", idleAfter)
		}
	})

	t.Run("public-ReadAsync-string-survives-pooled-buffer-reuse", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		p := w.HTTP()
		in := instantiate(t, compileFixture(t, "interpreter", "http-api"), p.Imports())
		fn, err := in.Function("types", "[constructor]fields")
		if err != nil {
			t.Fatal(err)
		}

		readViaStream := func(fill byte) string {
			payload := bytes.Repeat([]byte{fill}, 2048) // >= httpBorrowedMinBytes
			b, err := p.newBody()
			if err != nil {
				t.Fatal(err)
			}
			defer b.release()
			b.reader = io.NopCloser(bytes.NewReader(payload))
			var stream component.Value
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
			defer in.DropAsync(nil, stream.Resource, component.CallOptions{})

			var out []byte
			for {
				res, err := in.ReadAsync(context.Background(), stream.Resource, 1024, component.CallOptions{})
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, res.Bytes...)
				if res.Closed {
					break
				}
			}
			return string(out)
		}

		first := readViaStream('A')
		second := readViaStream('B')
		if first != string(bytes.Repeat([]byte{'A'}, 2048)) {
			t.Fatalf("first ReadAsync string corrupted after pooled buffer reuse")
		}
		if second != string(bytes.Repeat([]byte{'B'}, 2048)) {
			t.Fatalf("second ReadAsync string mismatch")
		}
	})

	t.Run("guest-64KiB-echo-reuses-transfer-buffer", func(t *testing.T) {
		w := worldOwnerForTest(t, WorldConfig{})
		in := instantiate(t, compileFixture(t, "interpreter", "world-rust-http"), w.Imports())
		payload := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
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
				t.Fatalf("echo mismatch: len=%d", len(got))
			}
		}
		ioOwner := w.IO()
		ioOwner.mu.Lock()
		idle := len(ioOwner.idleBuffers)
		ioOwner.mu.Unlock()
		if idle == 0 {
			t.Fatal("expected pooled transfer buffer in io.idleBuffers")
		}
	})
}
