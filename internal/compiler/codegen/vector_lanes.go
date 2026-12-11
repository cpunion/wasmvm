package codegen

import "github.com/cpunion/wasmvm/internal/compiler/slots"

func vectorLane(op uint32) (size uint32, replace, signed bool) {
	switch op {
	case 21, 22, 23:
		return 0, op == 23, op == 21
	case 24, 25, 26:
		return 1, op == 26, op == 24
	case 27, 28, 31, 32:
		return 2, op == 28 || op == 32, false
	default:
		return 3, op == 30 || op == 34, false
	}
}

func (e *functionEmitter) vectorExtractTo(src, dst byte, size, lane uint32, signed bool) {
	ins := uint32(0x0e003c00)
	if signed {
		ins = 0x0e002c00
	}
	if size == 3 {
		ins |= 1 << 30
	}
	e.a.word(ins | ((1<<size)|(lane<<(size+1)))<<16 | uint32(src)<<5 | uint32(dst))
}

func (e *functionEmitter) vectorExtract(src byte, size, lane uint32, signed bool) {
	if e.a.arch == "arm64" {
		e.vectorExtractTo(src, 9, size, lane, signed)
		return
	}
	if size == 1 {
		// SSE2 PEXTRW extracts directly without shifting a scratch vector.
		e.a.bytes(0x66)
		if src >= 8 {
			e.a.bytes(0x41)
		}
		e.a.bytes(0x0f, 0xc5, 0xc0|src&7, byte(lane))
		if signed {
			e.a.bytes(0x0f, 0xbf, 0xc0)
		}
		return
	}
	if e.x86Features&(X86SSE41|X86AVX2) != 0 {
		e.a.bytes(0x66)
		rex := byte(0x40) | (src>>3)<<2
		if size == 3 {
			rex |= 8
		}
		if rex != 0x40 {
			e.a.bytes(rex)
		}
		op := byte(0x16) // PEXTRD/Q.
		if size == 0 {
			op = 0x14 // PEXTRB.
		}
		e.a.bytes(0x0f, 0x3a, op, 0xc0|(src&7)<<3, byte(lane))
		if signed {
			e.a.bytes(0x0f, 0xbe, 0xc0)
		}
		return
	}
	e.vectorMove(11, src)
	if lane != 0 {
		e.a.xvector(0x73, 3, 11)
		e.a.bytes(byte(lane << size))
	}
	e.floatToInteger(0, 11, size == 3)
	if size < 2 {
		if signed {
			e.a.bytes(0x0f, []byte{0xbe, 0xbf}[size], 0xc0)
		} else {
			e.a.bytes(0x25)
			e.a.word((1 << (8 << size)) - 1)
		}
	}
}

func (e *functionEmitter) vectorScalarResult(dst slots.Slot) {
	e.slotStore(dst, 0, false)
	if !e.unmetered {
		e.constant(0, 0)
		e.slotStore(dst, 0, true)
	}
}

func (e *functionEmitter) vectorSplat(in slots.Instruction) {
	size := []uint32{0, 1, 2, 3, 2, 3}[in.Op-0xfd000f]
	d := e.vectorDestination(in.Dst)
	if e.a.arch == "arm64" {
		if r, ok := e.registers[in.A]; ok {
			e.a.word(0x4e000c00 | (1<<size)<<16 | uint32(r)<<5 | uint32(d))
			e.vectorStore(in.Dst, d)
			return
		}
	}
	e.slotLoad(in.A, 0, false, size == 3)
	e.vectorSplatBits(d, size)
	e.vectorStore(in.Dst, d)
}

// Broadcast the low integer operand register, preserving the raw FP bits too.
func (e *functionEmitter) vectorSplatBits(d byte, size uint32) {
	if e.a.arch == "arm64" {
		e.a.word(0x4e000d20 | (1<<size)<<16 | uint32(d))
	} else {
		e.floatFromInteger(d, 0, size == 3)
		if size == 3 {
			e.a.xvector(0x6c, d, d)
		} else {
			if size == 0 {
				e.a.xvector(0x60, d, d)
			}
			if size <= 1 {
				e.a.xvector(0x61, d, d)
			}
			e.a.xvector(0x70, d, d)
			e.a.bytes(0)
		}
	}
}

func (e *functionEmitter) vectorLaneInstruction(in slots.Instruction) {
	size, replace, signed := vectorLane(in.Op & 0xffff)
	lane := uint32(e.f.Sources[in.Source].Wasm.Lane)
	l := e.vectorOperand(in.A, 0)
	if !replace {
		if e.a.arch == "arm64" && e.unmetered {
			if dstReg, ok := e.registers[in.Dst]; ok {
				e.vectorExtractTo(l, dstReg, size, lane, signed)
				return
			}
		}
		e.vectorExtract(l, size, lane, signed)
		e.vectorScalarResult(in.Dst)
		return
	}
	if e.a.arch == "arm64" {
		d := e.vectorDestination(in.Dst)
		if r, ok := e.registers[in.B]; ok {
			e.vectorMove(d, l)
			e.a.word(0x4e001c00 | ((1<<size)|(lane<<(size+1)))<<16 | uint32(r)<<5 | uint32(d))
		} else {
			e.slotLoad(in.B, 0, false, size == 3)
			e.vectorMove(d, l)
			e.a.word(0x4e001d20 | ((1<<size)|(lane<<(size+1)))<<16 | uint32(d))
		}
		e.vectorStore(in.Dst, d)
		return
	}
	e.slotLoad(in.B, 0, false, size == 3)
	e.vectorInsertAMD64(in.Dst, l, size, lane)
}

// SSE2 lacks a general lane insert. Mask and merge the scalar in RAX without
// touching an allocated input; MOVD/Q zeroes unused replacement bits.
func (e *functionEmitter) vectorInsertAMD64(dst slots.Slot, left byte, size, lane uint32) {
	if size == 1 || e.x86Features&(X86SSE41|X86AVX2) != 0 {
		d := e.vectorDestination(dst)
		e.vectorMove(d, left)
		e.a.bytes(0x66)
		rex := byte(0x40) | (d>>3)<<2
		if size == 3 {
			rex |= 8
		}
		if rex != 0x40 {
			e.a.bytes(rex)
		}
		if size == 1 {
			e.a.bytes(0x0f, 0xc4, 0xc0|(d&7)<<3, byte(lane)) // PINSRW.
		} else {
			op := byte(0x22) // PINSRD/Q.
			if size == 0 {
				op = 0x20 // PINSRB.
			}
			e.a.bytes(0x0f, 0x3a, op, 0xc0|(d&7)<<3, byte(lane))
		}
		e.vectorStore(dst, d)
		return
	}
	e.vectorMove(0, left)
	if size < 2 {
		e.a.bytes(0x25)
		e.a.word((1 << (8 << size)) - 1)
	}
	e.floatFromInteger(2, 0, size == 3)
	if lane != 0 {
		e.a.xvector(0x73, 7, 2)
		e.a.bytes(byte(lane << size))
	}
	mask := ^uint64(0) >> (64 - (8 << size))
	shift := lane * (8 << size)
	lo, hi := ^uint64(0), ^uint64(0)
	if shift < 64 {
		lo &^= mask << shift
	} else {
		hi &^= mask << (shift - 64)
	}
	e.vectorConstant(12, lo, hi)
	e.a.xvector(0xdb, 0, 12)
	e.a.xvector(0xeb, 0, 2)
	e.vectorStore(dst, 0)
}
