package native

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"sync"
	"testing"
)

func guardedMemoryProbe() (code []byte, traps []TrapSite) {
	if runtime.GOARCH == "amd64" {
		code = []byte{
			0x4c, 0x8b, 0x97, 0x98, 0x00, 0x00, 0x00, // mov r10, [rdi+152]
			0x48, 0x8b, 0x4f, 0x70, // mov rcx, [rdi+112]
			0x8b, 0x57, 0x78, // mov edx, [rdi+120]
			0x48, 0x8b, 0x87, 0x80, 0x00, 0x00, 0x00, // mov rax, [rdi+128]
			0x48, 0x85, 0xc0, // test rax, rax
			0x75, 0x0e, // jne store (+14 -> 40)
			0x41, 0x8b, 0x04, 0x0a, // 26: mov eax, [r10+rcx]
			0x48, 0x89, 0x47, 0x60, // 30: mov [rdi+96], rax
			0xb8, 0x01, 0x00, 0x00, 0x00, // 34: mov eax, 1
			0xc3,                   // 39: ret
			0x41, 0x89, 0x14, 0x0a, // 40: mov [r10+rcx], edx
			0xb8, 0x01, 0x00, 0x00, 0x00, // 44: mov eax, 1
			0xc3,                                           // 49: ret
			0x48, 0xc7, 0x47, 0x70, 0x07, 0x00, 0x00, 0x00, // 50: mov qword [rdi+112], 7
			0xb8, 0x02, 0x00, 0x00, 0x00, // 58: mov eax, 2
			0xc3, // 63: ret
		}
		return code, []TrapSite{
			{PCOffset: 40, HandlerOffset: 50, Source: 202}, // unsorted on purpose to test sorting
			{PCOffset: 26, HandlerOffset: 50, Source: 101},
		}
	}
	code = armWords(
		0xf9404c01, // 0:  ldr x1, [x0, #152]
		0xf9403802, // 4:  ldr x2, [x0, #112]
		0xb9407803, // 8:  ldr w3, [x0, #120]
		0xf9404004, // 12: ldr x4, [x0, #128]
		0xb50000a4, // 16: cbnz x4, #20 -> 36
		0xb8626823, // 20: ldr w3, [x1, x2]
		0xf9003003, // 24: str x3, [x0, #96]
		0x52800020, // 28: mov w0, #1
		0xd65f03c0, // 32: ret
		0xb8226823, // 36: str w3, [x1, x2]
		0x52800020, // 40: mov w0, #1
		0xd65f03c0, // 44: ret
		0xd28000e1, // 48: mov x1, #7
		0xf9003801, // 52: str x1, [x0, #112]
		0x52800040, // 56: mov w0, #2
		0xd65f03c0, // 60: ret
	)
	return code, []TrapSite{
		{PCOffset: 36, HandlerOffset: 48, Source: 202}, // unsorted on purpose to test sorting
		{PCOffset: 20, HandlerOffset: 48, Source: 101},
	}
}

func TestGuardedMemoryTrapsAndGrowth(t *testing.T) {
	if !GuardPagesSupported() {
		if _, err := NewGuardedMemory(0, 65536); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
		return
	}
	if _, err := NewGuardedMemory(1, 65536); !errors.Is(err, ErrLimit) {
		t.Fatalf("unaligned size should fail with ErrLimit, got %v", err)
	}
	if _, err := NewGuardedMemory(0, 65537); !errors.Is(err, ErrLimit) {
		t.Fatalf("unaligned max should fail with ErrLimit, got %v", err)
	}
	if _, err := NewGuardedMemory(65536, 0); !errors.Is(err, ErrLimit) {
		t.Fatalf("size > max should fail with ErrLimit, got %v", err)
	}
	if _, err := NewGuardedMemory(0, 4<<30+65536); !errors.Is(err, ErrLimit) {
		t.Fatalf("max > 4 GiB should fail with ErrLimit, got %v", err)
	}

	probe, traps := guardedMemoryProbe()
	if _, err := PublishTrapped(probe, []uint32{0}, []TrapSite{{PCOffset: uint32(len(probe)), HandlerOffset: 0}}, 1024); !errors.Is(err, ErrInvalid) {
		t.Fatalf("out-of-range trap PC should fail, got %v", err)
	}
	if _, err := PublishTrapped(probe, []uint32{0}, []TrapSite{{PCOffset: 0, HandlerOffset: uint32(len(probe))}}, 1024); !errors.Is(err, ErrInvalid) {
		t.Fatalf("out-of-range trap handler should fail, got %v", err)
	}
	if _, err := PublishTrapped(probe, []uint32{0}, []TrapSite{{PCOffset: 0, HandlerOffset: 0}, {PCOffset: 0, HandlerOffset: 0}}, 1024); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate trap PC should fail, got %v", err)
	}
	if runtime.GOARCH == "arm64" {
		if _, err := PublishTrapped(probe, []uint32{0}, []TrapSite{{PCOffset: 2, HandlerOffset: 0}}, 1024); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unaligned arm64 trap PC should fail, got %v", err)
		}
	}

	for _, integerOnly := range []bool{false, true} {
		pub := PublishTrapped
		if integerOnly {
			pub = PublishIntegerCodeTrapped
		}
		code, err := pub(probe, []uint32{0}, traps, 1024)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := code.Acquire()
		if err != nil {
			code.Close()
			t.Fatal(err)
		}
		ctx, err := NewContext(64, 64, 16)
		if err != nil {
			lease.Close()
			code.Close()
			t.Fatal(err)
		}
		// Trapped code must reject an unguarded memory.
		unguarded, err := NewMemory(65536, 65536)
		if err != nil {
			t.Fatal(err)
		}
		if unguarded.Guarded() {
			t.Fatal("NewMemory must not report Guarded")
		}
		if err := ctx.BindMemory(unguarded); err != nil {
			t.Fatal(err)
		}
		if _, exit, err := ctx.Run(lease, 0, State{}); !errors.Is(err, ErrInvalid) || exit != 0 {
			t.Fatalf("expected ErrInvalid for unguarded memory, got exit=%v err=%v", exit, err)
		}
		unguarded.Close()

		mem, err := NewGuardedMemory(0, 2*65536)
		if err != nil {
			t.Fatal(err)
		}
		if !mem.Guarded() {
			t.Fatal("NewGuardedMemory must report Guarded")
		}
		if err := mem.Grow(1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unaligned guarded Grow should fail with ErrInvalid, got %v", err)
		}
		if err := ctx.BindMemory(mem); err != nil {
			t.Fatal(err)
		}

		// Zero-page memory: offset 0 must trap.
		state, exit, err := ctx.Run(lease, 0, State{Payload: [4]uint64{0, 0, 0, 0}})
		if err != nil || exit != Trap || state.Source != 101 || state.Payload[0] != 7 {
			t.Fatalf("zero-page load: exit=%v err=%v source=%d payload=%d", exit, err, state.Source, state.Payload[0])
		}

		// Grow to 1 page and verify in-bounds store/load.
		if err := mem.Grow(65536); err != nil {
			t.Fatal(err)
		}
		state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{65532, 0x11223344, 1, 0}})
		if err != nil || exit != Return {
			t.Fatalf("in-bounds store failed: exit=%v err=%v", exit, err)
		}
		state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{65532, 0, 0, 0}})
		if err != nil || exit != Return || state.ResultLo != 0x11223344 {
			t.Fatalf("in-bounds load failed: exit=%v err=%v result=%#x", exit, err, state.ResultLo)
		}

		// Straddling 4-byte store at 65534 must trap AND leave bytes [65532..65535] unchanged!
		state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{65534, 0xaabbccdd, 1, 0}})
		if err != nil || exit != Trap || state.Source != 202 || state.Payload[0] != 7 {
			t.Fatalf("straddling store: exit=%v err=%v source=%d payload=%d", exit, err, state.Source, state.Payload[0])
		}
		var tail [4]byte
		if err := mem.Read(65532, tail[:]); err != nil {
			t.Fatal(err)
		}
		if got := binary.LittleEndian.Uint32(tail[:]); got != 0x11223344 {
			t.Fatalf("straddling store corrupted memory: got %#x want 0x11223344", got)
		}

		// Far out-of-bounds accesses across the 6 GiB guard zone must trap cleanly.
		for _, off := range []uint64{65536, 1 << 20, 1 << 30, 0xffffffff, uint64(0xffffffff) + GuardedMemoryMaxOffset} {
			state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{off, 0, 0, 0}})
			if err != nil || exit != Trap || state.Source != 101 || state.Payload[0] != 7 {
				t.Fatalf("OOB load at %#x: exit=%v err=%v source=%d payload=%d", off, exit, err, state.Source, state.Payload[0])
			}
			state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{off, 0xdeadbeef, 1, 0}})
			if err != nil || exit != Trap || state.Source != 202 || state.Payload[0] != 7 {
				t.Fatalf("OOB store at %#x: exit=%v err=%v source=%d payload=%d", off, exit, err, state.Source, state.Payload[0])
			}
		}

		// Grow to 2 pages: formerly faulting offset 65534 now succeeds without moving base!
		if err := mem.Grow(2 * 65536); err != nil {
			t.Fatal(err)
		}
		state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{65534, 0x55667788, 1, 0}})
		if err != nil || exit != Return {
			t.Fatalf("post-grow store failed: exit=%v err=%v", exit, err)
		}
		state, exit, err = ctx.Run(lease, 0, State{Payload: [4]uint64{65534, 0, 0, 0}})
		if err != nil || exit != Return || state.ResultLo != 0x55667788 {
			t.Fatalf("post-grow load failed: exit=%v err=%v result=%#x", exit, err, state.ResultLo)
		}
		// Original first-page prefix remained intact.
		var prefix [2]byte
		if err := mem.Read(65532, prefix[:]); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(prefix[:], []byte{0x44, 0x33}) {
			t.Fatalf("unexpected prefix after grow: %x", prefix)
		}

		ctx.Close()
		mem.Close()
		lease.Close()
		code.Close()
	}
}

func TestGuardedTrapsConcurrentAndGoNilRecovery(t *testing.T) {
	if !GuardPagesSupported() {
		t.Skip("guard pages unsupported")
	}
	probe, traps := guardedMemoryProbe()
	code, err := PublishTrapped(probe, []uint32{0}, traps, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	lease, err := code.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	// Verify Go's own SIGSEGV/SIGBUS nil-pointer panic/recover still works
	// both sequentially and concurrently with native guard-page traps.
	checkNilRecover := func() error {
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			var p *int
			_ = *p
		}()
		if recovered == nil {
			return errors.New("nil dereference did not panic")
		}
		return nil
	}
	if err := checkNilRecover(); err != nil {
		t.Fatal(err)
	}

	const workers = 6
	errs := make(chan error, workers*2)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			mem, err := NewGuardedMemory(65536, 65536)
			if err != nil {
				errs <- err
				return
			}
			defer mem.Close()
			ctx, err := NewContext(64, 64, 16)
			if err != nil {
				errs <- err
				return
			}
			defer ctx.Close()
			if err := ctx.BindMemory(mem); err != nil {
				errs <- err
				return
			}
			for i := 0; i < 64; i++ {
				if i%2 == 0 {
					st, exit, err := ctx.Run(lease, 0, State{Payload: [4]uint64{65536 + uint64(id)*4096, 0, 0, 0}})
					if err != nil || exit != Trap || st.Source != 101 || st.Payload[0] != 7 {
						errs <- errors.New("unexpected concurrent trap result")
						return
					}
				} else {
					_, exit, err := ctx.Run(lease, 0, State{Payload: [4]uint64{uint64(i * 4), uint64(id + i), 1, 0}})
					if err != nil || exit != Return {
						errs <- errors.New("unexpected concurrent store result")
						return
					}
				}
			}
		}(w)
		go func() {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				if err := checkNilRecover(); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
