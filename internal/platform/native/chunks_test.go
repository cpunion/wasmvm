package native

import (
	"testing"
)

func TestPublishChunksAndValidation(t *testing.T) {
	if !Available {
		if _, err := PublishChunks([][]byte{{0}}, []uint32{0}, 1); err != ErrUnavailable {
			t.Fatal(err)
		}
		return
	}
	probe := addProbe()
	mid := len(probe) / 2
	chunks := [][]byte{probe[:mid], nil, probe[mid:]}
	code, err := PublishChunks(chunks, []uint32{0}, uint64(len(probe)))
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
	s := State{ResultLo: 19, ResultHi: 23, Payload: [4]uint64{uint64(Return)}}
	if exit, err := ctx.RunState(lease, 0, &s); err != nil || exit != Return || s.ResultLo != 42 {
		t.Fatalf("chunked code execution failed: exit=%v err=%v lo=%d", exit, err, s.ResultLo)
	}
	ctx.Close()
	lease.Close()
	code.Close()

	// Integer-only chunked publish.
	intCode, err := PublishChunksIntegerCode(chunks, []uint32{0}, uint64(len(probe)))
	if err != nil {
		t.Fatal(err)
	}
	intCode.Close()

	// Trapped chunked publish (both general and integer-only) with unsorted traps.
	traps := []TrapSite{
		{PCOffset: 4, HandlerOffset: 0, Source: 2},
		{PCOffset: 0, HandlerOffset: 4, Source: 1},
	}
	tc, err := PublishChunksTrapped(chunks, []uint32{0}, traps, uint64(len(probe)))
	if err != nil {
		t.Fatal(err)
	}
	tc.Close()
	traps2 := []TrapSite{{PCOffset: 0, HandlerOffset: 4, Source: 1}}
	itc, err := PublishChunksIntegerCodeTrapped(chunks, []uint32{0}, traps2, uint64(len(probe)))
	if err != nil {
		t.Fatal(err)
	}
	itc.Close()

	// Error cases.
	if _, err := PublishChunks(nil, []uint32{0}, 1024); err != ErrInvalid {
		t.Fatalf("empty chunks: got %v", err)
	}
	if _, err := PublishChunks(chunks, nil, 1024); err != ErrInvalid {
		t.Fatalf("empty entries: got %v", err)
	}
	if _, err := PublishChunks(chunks, []uint32{0}, uint64(len(probe)-1)); err != ErrLimit {
		t.Fatalf("over limit: got %v", err)
	}
	if _, err := PublishChunks(chunks, []uint32{uint32(len(probe))}, 4096); err != ErrInvalid {
		t.Fatalf("entry OOB: got %v", err)
	}
	dupTraps := []TrapSite{
		{PCOffset: 0, HandlerOffset: 4},
		{PCOffset: 0, HandlerOffset: 4},
	}
	if _, err := PublishChunksTrapped(chunks, []uint32{0}, dupTraps, 4096); err != ErrInvalid {
		t.Fatalf("duplicate traps: got %v", err)
	}
	// Large block publish + unpublish exercises interior page madvise path on macOS.
	big := make([]byte, 128<<10)
	copy(big, probe)
	bigCode, err := PublishChunks([][]byte{big[:64<<10], big[64<<10:]}, []uint32{0}, uint64(len(big)))
	if err != nil {
		t.Fatal(err)
	}
	bigCode.Close()
}
