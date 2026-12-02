package codegen

import "github.com/cpunion/wasmvm/internal/compiler/slots"

// Variable counts are masked once, before broadcasting to every packed lane.
func (e *functionEmitter) vectorShift(in slots.Instruction, l byte, size, kind uint32) {
	if e.a.arch == "arm64" {
		if r, ok := e.registers[in.B]; ok {
			e.a.word(0x12000009 | (size+2)<<10 | uint32(r)<<5) // AND w9, r, laneBits-1.
		} else {
			e.slotLoad(in.B, 0, false, false)
			e.a.word(0x12000129 | (size+2)<<10) // AND w9, w9, laneBits-1.
		}
		if kind != 11 {
			e.a.word(0x4b0903e9) // NEG w9; SSHL/USHL use signed low-byte counts.
		}
		e.vectorSplatBits(1, size)
		ins := uint32(0x6e214400) // USHL also implements signed/unsigned left shift.
		if kind == 12 {
			ins = 0x4e214400 // SSHL
		}
		d := e.vectorDestination(in.Dst)
		e.a.word(ins | size<<22 | uint32(l)<<5 | uint32(d))
		e.vectorStore(in.Dst, d)
		return
	}
	e.slotLoad(in.B, 0, false, false)
	e.a.bytes(0x83, 0xe0, byte((8<<size)-1))
	if e.x86Features&X86AVX512VL != 0 && size == 3 && kind == 12 {
		e.vectorSplatBits(1, size)
		d := e.vectorDestination(in.Dst)
		e.a.xevex(2, 1, 0x46, d, l, 1, true) // VPSRAVQ.
		e.vectorStore(in.Dst, d)
		return
	}
	if e.x86Features&X86AVX2 != 0 && size >= 2 {
		e.vectorSplatBits(1, size)
		e.vectorShiftAVX2(l, size, kind)
		e.vectorStore(in.Dst, 2)
		return
	}
	e.floatFromInteger(1, 0, true)
	if size == 0 {
		e.vectorByteShiftAMD64(l, kind)
	} else if size == 3 && kind == 12 {
		// Arithmetic qword shift: ((x XOR sign) >> n) XOR sign. SSE2's
		// dword arithmetic shift duplicates each qword's high sign bit.
		e.a.xvector(0x70, 11, l)
		e.a.bytes(0xf5)
		e.vectorShiftImmediateAMD64(11, 1, 4, 31)
		e.vectorMove(2, l)
		e.a.xvector(0xef, 2, 11)
		e.a.xvector(0xd3, 2, 1)
		e.a.xvector(0xef, 2, 11)
	} else {
		op := byte(0xd0 + size) // PSRLW/D/Q
		if kind == 11 {
			op = 0xf0 + byte(size)
		} else if kind == 12 {
			op = 0xe0 + byte(size)
		}
		e.vectorMove(2, l)
		e.a.xvector(op, 2, 1)
	}
	e.vectorStore(in.Dst, 2)
}

func (e *functionEmitter) vectorShiftAVX2(l byte, size, kind uint32) {
	code := byte(0x45) // VPSRLVD/Q
	if kind == 11 {
		code = 0x47
	} else if kind == 12 && size == 2 {
		code = 0x46
	}
	if kind == 12 && size == 3 {
		// AVX2 lacks VPSRAVQ. Preserve the SSE2 sign identity with a native
		// per-lane logical shift, without a serialized scalar-count operand.
		e.a.xvex(1, 1, 0x70, 11, 0, l, false)
		e.a.bytes(0xf5)
		e.a.xvexShift(0x72, 11, 11, 4, 31)
		e.a.xvex(1, 1, 0xef, 2, l, 11, false)
		e.a.xvex(2, 1, 0x45, 2, 2, 1, true)
		e.a.xvex(1, 1, 0xef, 2, 2, 11, false)
		return
	}
	e.a.xvex(2, 1, code, 2, l, 1, size == 3)
}

func (e *functionEmitter) vectorByteShiftAMD64(l byte, kind uint32) {
	if kind == 12 {
		e.vectorZero(11)
		e.a.xvector(0x64, 11, l)
		e.vectorMove(2, l)
		e.vectorMove(12, l)
		e.a.xvector(0x60, 2, 11)
		e.a.xvector(0x68, 12, 11)
		e.a.xvector(0xe1, 2, 1)
		e.a.xvector(0xe1, 12, 1)
		e.a.xvector(0x63, 2, 12)
		return
	}
	// Word shifts can leak bits across bytes. A repeated shifted byte mask
	// removes exactly that contamination without splitting individual lanes.
	e.a.bytes(0x89, 0xc1, 0xb8)
	e.a.word(255)
	op, shift := byte(0xd1), byte(0xe8)
	if kind == 11 {
		op, shift = 0xf1, 0xe0
	}
	e.a.bytes(0xd3, shift, 0x25)
	e.a.word(255)
	e.vectorSplatBits(12, 0)
	e.vectorMove(2, l)
	e.a.xvector(op, 2, 1)
	e.a.xvector(0xdb, 2, 12)
}

func (e *functionEmitter) vectorReduce(in slots.Instruction, l byte, size, kind uint32) {
	if e.a.arch == "arm64" {
		if kind == 4 {
			e.vectorBitmaskARM64(l, size)
		} else if kind == 0 {
			e.a.word(0x6ea0a402 | uint32(l)<<16 | uint32(l)<<5) // UMAXP v2.4s, vL.4s, vL.4s
			e.a.word(0x9e660049)                                // FMOV x9, d2
			e.test(true)
			e.a.word(0x1a9f07e9) // CSET w9,NE
		} else {
			condition := uint32(0x1a9f07e9) // CSET w9,NE.
			extractSize := uint32(0)
			if kind == 3 && size < 3 {
				e.a.word(0x6e31a800 | size<<22 | uint32(l)<<5 | 2) // UMINV: zero iff a lane is zero.
				extractSize = size
			} else {
				if kind == 3 {
					e.a.word(0x4e209800 | size<<22 | uint32(l)<<5 | 2) // CMEQ lanes,#0.
					l, condition = 2, 0x1a9f17e9                       // No zero lane means EQ.
				}
				e.a.word(0x6e30a800 | uint32(l)<<5 | 2) // UMAXV bytes detects any set bit.
			}
			e.a.word(0x0e003c49 | (1<<extractSize)<<16)
			e.test(false)
			e.a.word(condition)
		}
	} else if kind == 4 {
		if size >= 2 {
			e.a.xpacked(size == 3, 0x50, 0, l) // MOVMSKPS/PD
		} else {
			if size == 1 {
				e.vectorMove(2, l)
				e.a.xvector(0x63, 2, 2) // PACKSSWB preserves every signed i16 sign.
				l = 2
			}
			e.a.xvector(0xd7, 0, l) // PMOVMSKB
			if size == 1 {
				e.a.bytes(0x25)
				e.a.word(255)
			}
		}
	} else {
		e.vectorZero(11)
		e.vectorMove(2, l)
		op := byte(0x74)
		if kind == 3 {
			op += byte(min(size, 2))
		}
		e.a.xvector(op, 2, 11)
		if kind == 3 && size == 3 {
			e.a.xvector(0x70, 11, 2)
			e.a.bytes(0xb1)
			e.a.xvector(0xdb, 2, 11)
		}
		e.a.xvector(0xd7, 0, 2)
		if kind == 3 {
			e.a.bytes(0x85, 0xc0, 0x0f, 0x94, 0xc0) // No zero lane.
		} else {
			e.a.bytes(0x3d)
			e.a.word(65535)
			e.a.bytes(0x0f, 0x95, 0xc0) // At least one nonzero byte.
		}
		e.a.bytes(0x0f, 0xb6, 0xc0)
	}
	e.vectorScalarResult(in.Dst)
}

func (e *functionEmitter) vectorBitmaskARM64(l byte, size uint32) {
	if size == 3 {
		e.vectorExtract(l, 3, 0, false)
		e.a.word(0xd37ffd2a) // LSR x10,x9,#63.
		e.vectorExtract(l, 3, 1, false)
		e.a.word(0xd37ffd29) // LSR x9,x9,#63.
		e.a.word(0x2a090549) // ORR w9,w10,w9,LSL #1.
		return
	}
	bits := vectorBitWeights(size)
	weight, ok := e.vectorConstants[bits]
	if !ok {
		e.vectorConstant(1, bits[0], bits[1])
		weight = 1
	}
	e.a.word(0x4f000402 | ((8<<size)+1)<<16 | uint32(l)<<5) // SSHR,#laneBits-1 (sign mask).
	e.a.word(0x4e201c42 | uint32(weight)<<16)               // AND with bit position weights.
	if size == 0 {
		e.a.word(0x4e22bc42) // ADDP v2.16b, v2.16b, v2.16b
		e.a.word(0x0e22bc42) // ADDP v2.8b, v2.8b, v2.8b
		e.a.word(0x0e22bc42) // ADDP v2.8b, v2.8b, v2.8b
		e.a.word(0x0e023c49) // UMOV w9, v2.h[0]
		return
	}
	e.a.word(0x4e31b842 | size<<22)      // ADDV all eight halfwords/four words.
	e.a.word(0x0e003c49 | (1<<size)<<16) // UMOV w9,scalar lane.
}

func vectorBitWeights(size uint32) [2]uint64 {
	return [...][2]uint64{
		{0x8040201008040201, 0x8040201008040201},
		{0x0008000400020001, 0x0080004000200010},
		{0x0000000200000001, 0x0000000800000004},
	}[size]
}
