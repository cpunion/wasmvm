package component

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/cpunion/wasmvm/pkg/vm"
)

func TestAwaitReadIntoContractsAndRejection(t *testing.T) {
	t.Run("validation-rejects-nil-destination-and-non-u8-stream", func(t *testing.T) {
		in, u8Typ := sourceType(t, "interpreter", "host-source-stream-u8")
		_, err := in.WithCaller(nil, CallOptions{}, func(c *Caller) error {
			v, err := c.NewSource(u8Typ, AsyncSource{Read: func(*Caller, uint32) (*ReadCompletion, error) {
				return NewReadCompletion(), nil
			}})
			if err != nil {
				return err
			}
			defer func() { _ = c.DropAsync(v.Resource) }()
			if _, err := c.AwaitReadInto(nil, v.Resource, 16, nil, func(*Caller, ReadResult, error) (*Value, error) { return nil, nil }); !errors.Is(err, vm.ErrType) {
				t.Fatalf("nil destination err = %v, want ErrType", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		for _, fixture := range []string{"host-source-stream-u32", "host-source-future-u32", "host-source-stream-unit"} {
			inst, typ := sourceType(t, "interpreter", fixture)
			_, err := inst.WithCaller(nil, CallOptions{}, func(c *Caller) error {
				v, err := c.NewSource(typ, AsyncSource{Read: func(*Caller, uint32) (*ReadCompletion, error) {
					return NewReadCompletion(), nil
				}})
				if err != nil {
					return err
				}
				defer func() { _ = c.DropAsync(v.Resource) }()
				_, err = c.AwaitReadInto(nil, v.Resource, 1, func(uint32) ([]byte, error) {
					t.Fatal("wrong type invoked destination")
					return nil, nil
				}, func(*Caller, ReadResult, error) (*Value, error) { return nil, nil })
				if !errors.Is(err, vm.ErrType) {
					t.Fatalf("%s AwaitReadInto err = %v, want ErrType", fixture, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(fixture, err)
			}
		}
	})

	t.Run("guest-write-into-and-soft-rejection", func(t *testing.T) {
		for _, backend := range []string{"interpreter", "native"} {
			for _, reject := range []bool{false, true} {
				in := asyncInstance(t, backend, "host-result-bytes", Imports{})
				run, _ := in.Function("run")
				denied := errors.New("destination rejected guest batch")
				var got []byte
				var gotRes ReadResult
				var gotErr error
				observed := false
				_, err := run.CallWithResult(nil, nil, CallOptions{}, func(c *Caller, v *Value) error {
					return c.Schedule(AsyncWork{Owned: []*Resource{v.Resource}, Start: func(c *Caller, refs []*Resource) (*HostCompletion, error) {
						return c.AwaitReadInto(nil, refs[0], 16, func(n uint32) ([]byte, error) {
							if reject {
								return nil, denied
							}
							grown := make([]byte, n)
							copy(grown, got)
							got = grown
							return got, nil
						}, func(_ *Caller, r ReadResult, err error) (*Value, error) {
							observed = true
							gotRes, gotErr = r, err
							return nil, nil
						})
					}})
				})
				if err != nil {
					t.Fatalf("%s reject=%v call err = %v", backend, reject, err)
				}
				if !observed {
					t.Fatalf("%s reject=%v consume not observed", backend, reject)
				}
				if reject {
					if !errors.Is(gotErr, denied) || gotRes.Count != 0 {
						t.Fatalf("%s reject got res=%+v err=%v, want %v", backend, gotRes, gotErr, denied)
					}
				} else {
					if gotErr != nil || gotRes.Bytes != "" || gotRes.Count == 0 || string(got[:gotRes.Count]) != "\x80" && string(got[:gotRes.Count]) != "\x80\xff" {
						t.Fatalf("%s accept got res=%+v data=%x err=%v", backend, gotRes, got, gotErr)
					}
				}
				if in.tasks != nil || in.heldValues != 0 || in.heldBytes != 0 {
					t.Fatalf("%s reject=%v leaked tasks/budget: values=%d bytes=%d", backend, reject, in.heldValues, in.heldBytes)
				}
			}
		}
	})

	t.Run("host-source-lease-and-bytes-into-and-reject", func(t *testing.T) {
		for _, mode := range []string{"ReadBytesLease", "ReadCompletionBytes", "ReadReadyBytes"} {
			for _, reject := range []bool{false, true} {
				in, typ := sourceType(t, "interpreter", "host-source-stream-u8")
				denied := errors.New("size overflow")
				backing := []byte("host-into-payload")
				want := string(backing)
				var releases atomic.Int32
				rel := func() {
					releases.Add(1)
					for i := range backing {
						backing[i] = '!'
					}
				}
				src := AsyncSource{
					Read: func(*Caller, uint32) (*ReadCompletion, error) {
						rc := NewReadCompletion()
						rc.Resolve(func(*Caller) (ReadResult, error) {
							return ReadResult{Bytes: want, Closed: true}, nil
						})
						return rc, nil
					},
				}
				switch mode {
				case "ReadBytesLease":
					done := false
					src.ReadBytes = func(limit uint32) (ReadResult, bool, error) {
						if done {
							return ReadResult{Closed: true}, true, nil
						}
						done = true
						return ReadResult{Lease: &ByteLease{Bytes: backing[:min(int(limit), len(backing))], Release: rel}, Closed: true}, true, nil
					}
				case "ReadReadyBytes":
					done := false
					src.ReadReady = func(*Caller, uint32) (ReadResult, bool, error) {
						if done {
							return ReadResult{Closed: true}, true, nil
						}
						done = true
						return ReadResult{Bytes: want, Closed: true}, true, nil
					}
				}
				var dst []byte
				var gotRes ReadResult
				var gotErr error
				observed := false
				_, err := in.WithCaller(nil, CallOptions{}, func(c *Caller) error {
					v, err := c.NewSource(typ, src)
					if err != nil {
						return err
					}
					return c.Schedule(AsyncWork{Owned: []*Resource{v.Resource}, Start: func(c *Caller, refs []*Resource) (*HostCompletion, error) {
						return c.AwaitReadInto(nil, refs[0], 32, func(n uint32) ([]byte, error) {
							if reject {
								return nil, denied
							}
							dst = make([]byte, n)
							return dst, nil
						}, func(_ *Caller, r ReadResult, err error) (*Value, error) {
							observed = true
							gotRes, gotErr = r, err
							return nil, nil
						})
					}})
				})
				if err != nil || !observed {
					t.Fatalf("%s reject=%v err=%v observed=%v", mode, reject, err, observed)
				}
				if reject {
					if !errors.Is(gotErr, denied) || gotRes.Count != 0 {
						t.Fatalf("%s reject got res=%+v err=%v", mode, gotRes, gotErr)
					}
				} else {
					if gotErr != nil || gotRes.Bytes != "" || gotRes.Count != uint32(len(want)) || !gotRes.Closed || string(dst) != want {
						t.Fatalf("%s accept got res=%+v dst=%q err=%v", mode, gotRes, dst, gotErr)
					}
				}
				if mode == "ReadBytesLease" && releases.Load() != 1 {
					t.Fatalf("%s reject=%v release count = %d, want 1", mode, reject, releases.Load())
				}
				if in.heldValues != 0 || in.heldBytes != 0 {
					t.Fatalf("%s reject=%v leaked budget", mode, reject)
				}
			}
		}
	})

	t.Run("empty-eof-does-not-invoke-destination", func(t *testing.T) {
		in, typ := sourceType(t, "interpreter", "host-source-stream-u8")
		var gotRes ReadResult
		var gotErr error
		observed := false
		_, err := in.WithCaller(nil, CallOptions{}, func(c *Caller) error {
			v, err := c.NewSource(typ, AsyncSource{Read: func(*Caller, uint32) (*ReadCompletion, error) {
				rc := NewReadCompletion()
				rc.Resolve(func(*Caller) (ReadResult, error) {
					return ReadResult{Closed: true}, nil
				})
				return rc, nil
			}})
			if err != nil {
				return err
			}
			return c.Schedule(AsyncWork{Owned: []*Resource{v.Resource}, Start: func(c *Caller, refs []*Resource) (*HostCompletion, error) {
				return c.AwaitReadInto(context.Background(), refs[0], 32, func(uint32) ([]byte, error) {
					t.Fatal("empty EOF invoked destination")
					return nil, nil
				}, func(_ *Caller, r ReadResult, err error) (*Value, error) {
					observed = true
					gotRes, gotErr = r, err
					return nil, nil
				})
			}})
		})
		if err != nil || !observed || gotErr != nil || gotRes.Count != 0 || !gotRes.Closed {
			t.Fatalf("empty EOF got err=%v observed=%v res=%+v gotErr=%v", err, observed, gotRes, gotErr)
		}
	})
}
