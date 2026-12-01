package component

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpunion/wasmvm/pkg/vm"
)

func TestSourceByteLeaseContractsAndValidation(t *testing.T) {
	t.Run("public-ReadAsync-owns-string-after-release-overwrites-buffer", func(t *testing.T) {
		for _, mode := range []string{"ReadBytes", "ReadCompletion"} {
			t.Run(mode, func(t *testing.T) {
				in := asyncInstance(t, "interpreter", "host-result-stream", Imports{})
				backing := []byte("\x00\xff\x80borrowed-payload")
				want := string(backing)
				var releases atomic.Int32
				release := func() {
					releases.Add(1)
					for i := range backing {
						backing[i] = 'X'
					}
				}
				readOnce := false
				src := AsyncSource{
					Read: func(*Caller, uint32) (*ReadCompletion, error) {
						c := NewReadCompletion()
						c.Resolve(func(*Caller) (ReadResult, error) {
							return ReadResult{Lease: &ByteLease{Bytes: backing, Release: release}, Closed: true}, nil
						})
						return c, nil
					},
				}
				if mode == "ReadBytes" {
					src.ReadBytes = func(limit uint32) (ReadResult, bool, error) {
						if readOnce {
							return ReadResult{Closed: true}, true, nil
						}
						readOnce = true
						return ReadResult{Lease: &ByteLease{Bytes: backing[:min(int(limit), len(backing))], Release: release}, Closed: true}, true, nil
					}
				}
				v, err := in.NewSource(nil, ByteStreamType(), src)
				if err != nil {
					t.Fatal(err)
				}
				res, err := in.ReadAsync(context.Background(), v.Resource, uint32(len(want)), CallOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if got := releases.Load(); got != 1 {
					t.Fatalf("release count = %d, want 1", got)
				}
				if res.Bytes != want || !res.Closed || res.Count != uint32(len(want)) || res.Lease != nil {
					t.Fatalf("ReadAsync got %+v, want owned Bytes=%q", res, want)
				}
				if _, err := in.DropAsync(nil, v.Resource, CallOptions{}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})

	t.Run("AwaitReadChecked-invokes-check-exactly-once", func(t *testing.T) {
		for _, mode := range []string{"ReadBytes", "ReadCompletion"} {
			t.Run(mode, func(t *testing.T) {
				in, typ := sourceType(t, "interpreter", "host-source-stream-u8")
				backing := []byte("checked-borrowed-payload")
				want := string(backing)
				var releases, checks atomic.Int32
				release := func() {
					releases.Add(1)
					for i := range backing {
						backing[i] = 'Z'
					}
				}
				readOnce := false
				src := AsyncSource{
					Read: func(*Caller, uint32) (*ReadCompletion, error) {
						c := NewReadCompletion()
						c.Resolve(func(*Caller) (ReadResult, error) {
							return ReadResult{Lease: &ByteLease{Bytes: backing, Release: release}, Closed: true}, nil
						})
						return c, nil
					},
				}
				if mode == "ReadBytes" {
					src.ReadBytes = func(limit uint32) (ReadResult, bool, error) {
						if readOnce {
							return ReadResult{Closed: true}, true, nil
						}
						readOnce = true
						return ReadResult{Lease: &ByteLease{Bytes: backing[:min(int(limit), len(backing))], Release: release}, Closed: true}, true, nil
					}
				}
				var got ReadResult
				var gotErr error
				observed := false
				_, err := in.WithCaller(nil, CallOptions{}, func(c *Caller) error {
					v, err := c.NewSource(typ, src)
					if err != nil {
						return err
					}
					return c.Schedule(AsyncWork{Owned: []*Resource{v.Resource}, Start: func(c *Caller, refs []*Resource) (*HostCompletion, error) {
						return c.AwaitReadChecked(nil, refs[0], uint32(len(want)), func(r ReadResult) error {
							checks.Add(1)
							if r.Bytes != want || r.Count != uint32(len(want)) {
								t.Errorf("check got %+v, want %q", r, want)
							}
							return nil
						}, func(_ *Caller, r ReadResult, err error) (*Value, error) {
							observed = true
							got, gotErr = r, err
							return nil, nil
						})
					}})
				})
				if err != nil || !observed || gotErr != nil || got.Bytes != want || !got.Closed {
					t.Fatalf("AwaitReadChecked err=%v observed=%v got=%+v gotErr=%v", err, observed, got, gotErr)
				}
				if n := checks.Load(); n != 1 {
					t.Fatalf("hooks.check invoked %d times, want 1", n)
				}
				if n := releases.Load(); n != 1 {
					t.Fatalf("lease released %d times, want 1", n)
				}
			})
		}
	})

	t.Run("concurrent-Instance-Close-during-copy-keeps-lease-live", func(t *testing.T) {
		for _, mode := range []string{"ReadBytes", "ReadCompletion"} {
			t.Run(mode, func(t *testing.T) {
				in := asyncInstance(t, "interpreter", "host-result-stream", Imports{})
				backing := bytes.Repeat([]byte("A"), 1024)
				want := append([]byte(nil), backing...)
				var leaseRefs atomic.Int32
				leaseRefs.Store(1)
				var recycled atomic.Int32
				release := func() {
					if leaseRefs.Add(-1) == 0 {
						recycled.Add(1)
						for i := range backing {
							backing[i] = '!'
						}
					}
				}
				sourceClosed := make(chan struct{})
				var closeOnce sync.Once
				readOnce := false
				src := AsyncSource{
					Read: func(*Caller, uint32) (*ReadCompletion, error) {
						c := NewReadCompletion()
						leaseRefs.Add(1)
						c.Resolve(func(*Caller) (ReadResult, error) {
							return ReadResult{Lease: &ByteLease{Bytes: backing, Release: release}, Closed: false}, nil
						})
						return c, nil
					},
					Close: func() {
						closeOnce.Do(func() {
							release()
							close(sourceClosed)
						})
					},
				}
				if mode == "ReadBytes" {
					src.ReadBytes = func(limit uint32) (ReadResult, bool, error) {
						if readOnce {
							return ReadResult{Closed: true}, true, nil
						}
						readOnce = true
						leaseRefs.Add(1)
						return ReadResult{Lease: &ByteLease{Bytes: backing[:min(int(limit), len(backing))], Release: release}, Closed: false}, true, nil
					}
				}
				v, err := in.NewSource(nil, ByteStreamType(), src)
				if err != nil {
					t.Fatal(err)
				}

				inCopy := make(chan struct{})
				resumeCopy := make(chan struct{})
				var dst []byte
				readDone := make(chan error, 1)
				go func() {
					_, err := in.ReadAsyncInto(context.Background(), v.Resource, uint32(len(want)), func(n uint32) ([]byte, error) {
						dst = make([]byte, n)
						close(inCopy)
						<-resumeCopy
						return dst, nil
					}, CallOptions{})
					readDone <- err
				}()

				select {
				case <-inCopy:
				case <-time.After(2 * time.Second):
					t.Fatal("ReadAsyncInto did not reach destination callback")
				}
				// Concurrently close the instance while the copy is paused.
				closeDone := make(chan struct{})
				go func() {
					in.Close()
					close(closeDone)
				}()
				select {
				case <-sourceClosed:
				case <-time.After(2 * time.Second):
					t.Fatal("Instance.Close did not invoke source.Close concurrently")
				}
				if got := recycled.Load(); got != 0 {
					close(resumeCopy)
					t.Fatalf("backing buffer recycled (%d) while copy was still active", got)
				}
				close(resumeCopy)
				<-readDone
				<-closeDone
				if !bytes.Equal(dst, want) {
					t.Fatalf("copied bytes corrupted during concurrent Instance.Close")
				}
				if got := recycled.Load(); got != 1 {
					t.Fatalf("backing buffer recycled %d times after copy finished, want 1", got)
				}
			})
		}
	})

	t.Run("validation-rejects-invalid-combinations-and-releases-lease", func(t *testing.T) {
		in := asyncInstance(t, "interpreter", "host-result-stream", Imports{})
		fallback := func(*Caller, uint32) (*ReadCompletion, error) { return NewReadCompletion(), nil }

		var rel1 atomic.Int32
		v, err := in.NewSource(nil, ByteStreamType(), AsyncSource{
			ReadBytes: func(uint32) (ReadResult, bool, error) {
				return ReadResult{Bytes: "a", Lease: &ByteLease{Bytes: []byte("b"), Release: func() { rel1.Add(1) }}}, true, nil
			},
			Read: fallback,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.ReadAsync(context.Background(), v.Resource, 4, CallOptions{}); !errors.Is(err, vm.ErrType) {
			t.Fatalf("Bytes+Lease err = %v, want ErrType", err)
		}
		if rel1.Load() != 1 {
			t.Fatalf("invalid Bytes+Lease release count = %d, want 1", rel1.Load())
		}
		_, _ = in.DropAsync(nil, v.Resource, CallOptions{})

		var rel2 atomic.Int32
		v2, err := in.NewSource(nil, ByteStreamType(), AsyncSource{
			ReadBytes: func(uint32) (ReadResult, bool, error) {
				return ReadResult{Lease: &ByteLease{Bytes: []byte("x"), Release: func() { rel2.Add(1) }}}, false, nil
			},
			Read: fallback,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.ReadAsync(context.Background(), v2.Resource, 4, CallOptions{}); !errors.Is(err, vm.ErrType) {
			t.Fatalf("not-ready Lease err = %v, want ErrType", err)
		}
		if rel2.Load() != 1 {
			t.Fatalf("not-ready Lease release count = %d, want 1", rel2.Load())
		}
		_, _ = in.DropAsync(nil, v2.Resource, CallOptions{})
	})

	t.Run("ResolveWithCleanup-runs-both-cleanups-and-preserves-first-panic", func(t *testing.T) {
		var firstCalls, secondCalls atomic.Int32
		p := NewHostCompletionWithCleanup(func() {
			firstCalls.Add(1)
			panic("first-cleanup-panic")
		})
		err := p.ResolveWithCleanup(
			func(*Caller) (*Value, error) { return &Value{}, nil },
			func() {
				secondCalls.Add(1)
				panic("second-cleanup-panic")
			},
		)
		if err != nil {
			t.Fatalf("ResolveWithCleanup err = %v", err)
		}
		var caught any
		func() {
			defer func() { caught = recover() }()
			p.close()
		}()
		if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
			t.Fatalf("cleanup counts = (%d, %d), want (1, 1)", firstCalls.Load(), secondCalls.Load())
		}
		if caught != "first-cleanup-panic" {
			t.Fatalf("recovered panic = %v, want %q", caught, "first-cleanup-panic")
		}
	})

	t.Run("ReadReady-error-with-lease-releases-lease", func(t *testing.T) {
		in, typ := sourceType(t, "interpreter", "host-source-stream-u8")
		wantErr := errors.New("read-ready-boom")
		var releases atomic.Int32
		v, err := in.NewSource(nil, typ, AsyncSource{
			ReadReady: func(*Caller, uint32) (ReadResult, bool, error) {
				return ReadResult{
					Lease: &ByteLease{Bytes: []byte("abc"), Release: func() { releases.Add(1) }},
				}, true, wantErr
			},
			Read: func(*Caller, uint32) (*ReadCompletion, error) {
				return NewReadCompletion(), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.ReadAsync(context.Background(), v.Resource, 4, CallOptions{}); !errors.Is(err, wantErr) {
			t.Fatalf("ReadReady error+lease err = %v, want %v", err, wantErr)
		}
		if releases.Load() != 1 {
			t.Fatalf("ReadReady error+lease release count = %d, want 1", releases.Load())
		}
		_, _ = in.DropAsync(nil, v.Resource, CallOptions{})
	})

	t.Run("AwaitSourceRead-transform-error-with-lease-releases-lease", func(t *testing.T) {
		in, typ := sourceType(t, "interpreter", "host-source-stream-u8")
		wantErr := errors.New("transform-boom")
		var releases atomic.Int32
		var outer *Resource
		_, err := in.WithCaller(nil, CallOptions{}, func(c *Caller) error {
			inner, err := c.NewSource(typ, AsyncSource{
				Read: func(*Caller, uint32) (*ReadCompletion, error) {
					rc := NewReadCompletion()
					rc.Resolve(func(*Caller) (ReadResult, error) {
						return ReadResult{Bytes: "abc", Closed: true}, nil
					})
					return rc, nil
				},
			})
			if err != nil {
				return err
			}
			v, err := c.NewSource(typ, AsyncSource{
				Owned: []*Resource{inner.Resource},
				ReadOwned: func(c *Caller, owned []*Resource, limit uint32) (*ReadCompletion, error) {
					return c.AwaitSourceRead(nil, owned[0], limit, func(*Caller, ReadResult, error) (ReadResult, error) {
						return ReadResult{
							Lease: &ByteLease{Bytes: []byte("xyz"), Release: func() { releases.Add(1) }},
						}, wantErr
					})
				},
			})
			if err != nil {
				return err
			}
			outer = v.Resource
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.ReadAsync(context.Background(), outer, 4, CallOptions{}); !errors.Is(err, wantErr) {
			t.Fatalf("AwaitSourceRead transform error+lease err = %v, want %v", err, wantErr)
		}
		if releases.Load() != 1 {
			t.Fatalf("AwaitSourceRead transform error+lease release count = %d, want 1", releases.Load())
		}
		_, _ = in.DropAsync(nil, outer, CallOptions{})
	})

	t.Run("stream-u32-rejects-empty-byte-lease-and-releases-once", func(t *testing.T) {
		in, typ := sourceType(t, "interpreter", "host-source-stream-u32")
		var releases atomic.Int32
		v, err := in.NewSource(nil, typ, AsyncSource{
			Read: func(*Caller, uint32) (*ReadCompletion, error) {
				rc := NewReadCompletion()
				rc.Resolve(func(*Caller) (ReadResult, error) {
					return ReadResult{
						Lease:  &ByteLease{Bytes: nil, Release: func() { releases.Add(1) }},
						Closed: true,
					}, nil
				})
				return rc, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.ReadAsync(context.Background(), v.Resource, 4, CallOptions{}); !errors.Is(err, vm.ErrType) {
			t.Fatalf("stream<u32> empty lease err = %v, want ErrType", err)
		}
		if releases.Load() != 1 {
			t.Fatalf("stream<u32> empty lease release count = %d, want 1", releases.Load())
		}
		_, _ = in.DropAsync(nil, v.Resource, CallOptions{})
	})
}
