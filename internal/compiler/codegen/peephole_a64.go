package codegen

import (
	"encoding/binary"
	"math/bits"
)

type arm64FrameEntry struct {
	offset  uint32
	regMask uint32
	full64  bool
	zero32  bool
}

type arm64PendingStore struct {
	offset uint32
	pos    int32
}

// peepholeARM64 eliminates straight-line frame store-to-load forwarding stalls,
// redundant frame reloads, and dead overwritten frame stores ([x12, #off])
// inside basic blocks before branch compaction. Every branch label, branch,
// relocation, data word, or unrecognized instruction resets the cache; every
// non-branch trap label clears pending stores so trap handlers observe exact
// frame state while retaining store-to-load forwarding across guarded accesses.
func (a *assembler) peepholeARM64(blocks []branchLayoutBlock) {
	if !a.peephole || a.arch != "arm64" || len(a.code) == 0 {
		return
	}
	nWords := len(a.code) / 4
	needBarriers := nWords/64 + 1
	if cap(a.peepholeBarriers) >= needBarriers {
		a.peepholeBarriers = a.peepholeBarriers[:needBarriers]
		clear(a.peepholeBarriers)
	} else {
		a.peepholeBarriers = make([]uint64, needBarriers)
	}
	barriers := a.peepholeBarriers
	markBarrier := func(pos int) {
		if pos >= 0 && pos < len(a.code) && pos%4 == 0 {
			w := pos / 4
			barriers[w/64] |= uint64(1) << (w % 64)
		}
	}
	isBarrier := func(pos int) bool {
		w := pos / 4
		return barriers[w/64]&(uint64(1)<<(w%64)) != 0
	}
	var nonBranch []bool
	var traps []uint64
	if len(a.nonBranchLabels) != 0 {
		if cap(a.nonBranch) >= len(a.labels) {
			a.nonBranch = a.nonBranch[:len(a.labels)]
			clear(a.nonBranch)
		} else {
			a.nonBranch = make([]bool, len(a.labels))
		}
		nonBranch = a.nonBranch
		if cap(a.peepholeTraps) >= needBarriers {
			a.peepholeTraps = a.peepholeTraps[:needBarriers]
			clear(a.peepholeTraps)
		} else {
			a.peepholeTraps = make([]uint64, needBarriers)
		}
		traps = a.peepholeTraps
		for _, l := range a.nonBranchLabels {
			if l > 0 && l < len(nonBranch) {
				nonBranch[l] = true
				if encoded := a.labels[l]; encoded != 0 {
					pos := encoded - 1
					if pos >= 0 && pos < len(a.code) && pos%4 == 0 {
						w := pos / 4
						traps[w/64] |= uint64(1) << (w % 64)
					}
				}
			}
		}
	}
	isTrapPos := func(pos int) bool {
		if traps == nil {
			return false
		}
		w := pos / 4
		return traps[w/64]&(uint64(1)<<(w%64)) != 0
	}
	for id, encoded := range a.labels {
		if encoded != 0 && (nonBranch == nil || !nonBranch[id]) {
			markBarrier(encoded - 1)
		}
	}
	for _, r := range a.fixups {
		markBarrier(r.position)
	}
	for _, r := range a.conditionalBranches {
		markBarrier(r.position)
		markBarrier(r.position + 4)
	}
	for _, r := range a.tables {
		markBarrier(r.position)
	}
	for _, r := range a.addresses {
		markBarrier(r.position)
		for k := 1; k <= int(r.extra); k++ {
			markBarrier(r.position + k*4)
		}
	}
	for _, pos := range a.dataPositions {
		markBarrier(pos)
	}

	var cache [16]arm64FrameEntry
	cacheLen := 0
	var pending [32]arm64PendingStore
	pendingLen := 0
	var zeroExt32 uint32 // bit r set iff xR's upper 32 bits are known zero
	var memBaseValid bool
	var memBaseSrc byte
	var memConstValid bool
	var memConstImm uint32

	flush := func() {
		cacheLen = 0
		pendingLen = 0
		zeroExt32 = 0
		memBaseValid = false
		memConstValid = false
	}
	clearPendingOffset := func(off uint32) {
		for i := 0; i < pendingLen; i++ {
			if pending[i].offset == off {
				pending[i] = pending[pendingLen-1]
				pendingLen--
				return
			}
		}
	}
	killReg := func(r byte) {
		if r >= 31 {
			return
		}
		if r == 12 {
			flush()
			return
		}
		if r == 9 || r == 16 || (memBaseValid && r == memBaseSrc) {
			memBaseValid = false
		}
		if r == 9 || r == 16 {
			memConstValid = false
		}
		bit := uint32(1) << r
		out := 0
		for i := 0; i < cacheLen; i++ {
			cache[i].regMask &^= bit
			if cache[i].regMask != 0 {
				cache[out] = cache[i]
				out++
			}
		}
		cacheLen = out
	}
	findOffset := func(off uint32) int {
		for i := 0; i < cacheLen; i++ {
			if cache[i].offset == off {
				return i
			}
		}
		return -1
	}
	setEntry := func(off uint32, r byte, full64, z32 bool) {
		if r >= 31 {
			return
		}
		idx := findOffset(off)
		if idx < 0 {
			if cacheLen < len(cache) {
				idx = cacheLen
				cacheLen++
			} else {
				copy(cache[:], cache[1:])
				idx = len(cache) - 1
			}
		}
		cache[idx] = arm64FrameEntry{
			offset:  off,
			regMask: uint32(1) << r,
			full64:  full64,
			zero32:  z32,
		}
	}
	removeAt := func(pos int) {
		blocks[pos/256].removed |= uint64(1) << ((pos / 4) % 64)
	}
	recordPendingStore := func(off uint32, pos int) {
		for i := 0; i < pendingLen; i++ {
			if pending[i].offset == off {
				removeAt(int(pending[i].pos))
				pending[i].pos = int32(pos)
				return
			}
		}
		if pendingLen < len(pending) {
			pending[pendingLen] = arm64PendingStore{offset: off, pos: int32(pos)}
			pendingLen++
		} else {
			copy(pending[:], pending[1:])
			pending[len(pending)-1] = arm64PendingStore{offset: off, pos: int32(pos)}
		}
	}

	for pos := 0; pos < len(a.code); pos += 4 {
		if blocks[pos/256].removed&(uint64(1)<<((pos/4)%64)) != 0 {
			continue
		}
		if isBarrier(pos) {
			flush()
			continue
		}
		if isTrapPos(pos) {
			pendingLen = 0
		}
		w := binary.LittleEndian.Uint32(a.code[pos:])
		// str xS, [x12, #off]
		if w&0xffc003e0 == 0xf9000180 {
			off := ((w >> 10) & 0xfff) * 8
			rs := byte(w & 31)
			if rs < 31 {
				if idx := findOffset(off); idx >= 0 && cache[idx].full64 && cache[idx].regMask&(uint32(1)<<rs) != 0 {
					removeAt(pos)
					continue
				}
				recordPendingStore(off, pos)
				setEntry(off, rs, true, zeroExt32&(uint32(1)<<rs) != 0)
			} else {
				// str xzr, [x12, #off]: drop stale cache entry for off.
				recordPendingStore(off, pos)
				if idx := findOffset(off); idx >= 0 {
					cache[idx] = cache[cacheLen-1]
					cacheLen--
				}
			}
			continue
		}
		// ldr xD, [x12, #off]
		if w&0xffc003e0 == 0xf9400180 {
			off := ((w >> 10) & 0xfff) * 8
			rd := byte(w & 31)
			if rd >= 31 || rd == 12 {
				flush()
				continue
			}
			if idx := findOffset(off); idx >= 0 && cache[idx].full64 {
				e := &cache[idx]
				if e.regMask&(uint32(1)<<rd) != 0 {
					removeAt(pos)
					continue
				}
				rs := byte(bits.TrailingZeros32(e.regMask))
				binary.LittleEndian.PutUint32(a.code[pos:], 0xaa0003e0|uint32(rs)<<16|uint32(rd))
				z32 := e.zero32
				killReg(rd)
				if z32 {
					zeroExt32 |= uint32(1) << rd
				} else {
					zeroExt32 &^= uint32(1) << rd
				}
				if idx2 := findOffset(off); idx2 >= 0 {
					cache[idx2].regMask |= uint32(1) << rd
				}
				continue
			}
			clearPendingOffset(off)
			killReg(rd)
			zeroExt32 &^= uint32(1) << rd
			setEntry(off, rd, true, false)
			continue
		}
		// ldr wD, [x12, #off]
		if w&0xffc003e0 == 0xb9400180 {
			off := ((w >> 10) & 0xfff) * 4
			rd := byte(w & 31)
			if rd >= 31 || rd == 12 {
				flush()
				continue
			}
			if idx := findOffset(off); idx >= 0 {
				e := &cache[idx]
				if e.regMask&(uint32(1)<<rd) != 0 && zeroExt32&(uint32(1)<<rd) != 0 {
					removeAt(pos)
					continue
				}
				rs := byte(bits.TrailingZeros32(e.regMask))
				binary.LittleEndian.PutUint32(a.code[pos:], 0x2a0003e0|uint32(rs)<<16|uint32(rd))
				wasZero32 := e.zero32
				killReg(rd)
				zeroExt32 |= uint32(1) << rd
				if wasZero32 {
					if idx2 := findOffset(off); idx2 >= 0 {
						cache[idx2].regMask |= uint32(1) << rd
					}
				}
				continue
			}
			clearPendingOffset(off &^ 7)
			killReg(rd)
			zeroExt32 |= uint32(1) << rd
			setEntry(off, rd, false, true)
			continue
		}
		// mov xD, xS
		if w&0xffe0ffe0 == 0xaa0003e0 {
			rd, rs := byte(w&31), byte((w>>16)&31)
			if rd == rs && rd < 31 {
				removeAt(pos)
				continue
			}
			if rd == 12 {
				flush()
				continue
			}
			srcZ := rs == 31 || zeroExt32&(uint32(1)<<rs) != 0
			killReg(rd)
			if rd < 31 {
				if srcZ {
					zeroExt32 |= uint32(1) << rd
				} else {
					zeroExt32 &^= uint32(1) << rd
				}
				if rs < 31 {
					srcBit := uint32(1) << rs
					for i := 0; i < cacheLen; i++ {
						if cache[i].regMask&srcBit != 0 {
							cache[i].regMask |= uint32(1) << rd
						}
					}
				}
			}
			continue
		}
		// mov wD, wS
		if w&0xffe0ffe0 == 0x2a0003e0 {
			rd, rs := byte(w&31), byte((w>>16)&31)
			if rd == rs && rd < 31 && zeroExt32&(uint32(1)<<rd) != 0 {
				removeAt(pos)
				continue
			}
			if rd == 12 {
				flush()
				continue
			}
			srcZ := rs == 31 || zeroExt32&(uint32(1)<<rs) != 0
			killReg(rd)
			if rd < 31 {
				zeroExt32 |= uint32(1) << rd
				if rs < 31 && srcZ {
					srcBit := uint32(1) << rs
					for i := 0; i < cacheLen; i++ {
						if cache[i].regMask&srcBit != 0 && cache[i].zero32 {
							cache[i].regMask |= uint32(1) << rd
						}
					}
				}
			}
			continue
		}
		// add x9, x16, wR, uxtw: host-pointer CSE for sibling field offsets.
		if w&0xffe0ffff == 0x8b204209 {
			src := byte((w >> 16) & 31)
			if memBaseValid && memBaseSrc == src {
				removeAt(pos)
				continue
			}
			killReg(9)
			zeroExt32 &^= uint32(1) << 9
			if src != 9 && src < 31 {
				memBaseValid = true
				memBaseSrc = src
			}
			continue
		}
		// add x9, x16, #imm12: host-pointer CSE for repeated unaligned offsets.
		if w&0xffc003ff == 0x91000209 {
			imm := (w >> 10) & 0xfff
			if memConstValid && memConstImm == imm {
				removeAt(pos)
				continue
			}
			killReg(9)
			zeroExt32 &^= uint32(1) << 9
			memConstValid = true
			memConstImm = imm
			continue
		}
		writes, rd, wide, readsFrame, safe := decodeARM64StraightLine(w)
		if !safe {
			flush()
			continue
		}
		if readsFrame {
			pendingLen = 0
		}
		if writes {
			killReg(rd)
			if wide {
				zeroExt32 &^= uint32(1) << rd
			} else {
				zeroExt32 |= uint32(1) << rd
			}
		}
	}

	// Second sweep: pair adjacent non-trapping, non-barrier 32-bit/64-bit
	// unsigned-offset loads or stores sharing a base register into LDP/STP.
	prevPos := -1
	for pos := 0; pos < len(a.code); pos += 4 {
		if blocks[pos/256].removed&(uint64(1)<<((pos/4)%64)) != 0 {
			continue
		}
		if isBarrier(pos) || isTrapPos(pos) {
			prevPos = -1
			continue
		}
		w := binary.LittleEndian.Uint32(a.code[pos:])
		kind := w & 0xffc00000
		if kind != 0xb9000000 && kind != 0xb9400000 && kind != 0xf9000000 && kind != 0xf9400000 {
			prevPos = -1
			continue
		}
		if prevPos >= 0 {
			w1 := binary.LittleEndian.Uint32(a.code[prevPos:])
			if w1&0xffc00000 == kind {
				rn1 := (w1 >> 5) & 31
				rn2 := (w >> 5) & 31
				if rn1 == rn2 && rn1 != 31 {
					imm1 := (w1 >> 10) & 0xfff
					imm2 := (w >> 10) & 0xfff
					rt1 := w1 & 31
					rt2 := w & 31
					isLoad := kind == 0xb9400000 || kind == 0xf9400000
					var minImm, out1, out2 uint32
					adjacent := false
					if imm2 == imm1+1 && imm1 <= 63 {
						minImm, out1, out2, adjacent = imm1, rt1, rt2, true
					} else if imm1 == imm2+1 && imm2 <= 63 {
						minImm, out1, out2, adjacent = imm2, rt2, rt1, true
					}
					if adjacent && (!isLoad || (rt1 != rt2 && rt1 != 31 && rt2 != 31 && rt1 != rn1)) {
						var base uint32
						switch kind {
						case 0xb9000000:
							base = 0x29000000 // stp w1, w2, [xn, #imm7*4]
						case 0xb9400000:
							base = 0x29400000 // ldp w1, w2, [xn, #imm7*4]
						case 0xf9000000:
							base = 0xa9000000 // stp x1, x2, [xn, #imm7*8]
						case 0xf9400000:
							base = 0xa9400000 // ldp x1, x2, [xn, #imm7*8]
						}
						binary.LittleEndian.PutUint32(a.code[prevPos:], base|minImm<<15|out2<<10|rn1<<5|out1)
						removeAt(pos)
						prevPos = -1
						continue
					}
				}
			}
		}
		prevPos = pos
	}
}

// decodeARM64StraightLine is a strict whitelist of non-branching ARM64
// instructions that cannot alias the frame arena ([x12, #off]). Unrecognized
// opcodes return safe=false so the caller conservatively flushes its cache.
func decodeARM64StraightLine(w uint32) (writes bool, rd byte, wide bool, readsFrame bool, safe bool) {
	// Data processing (immediate): bits[28:26] == 100.
	if (w>>26)&7 == 4 {
		op0 := (w >> 23) & 7
		sf := w>>31 != 0
		r := byte(w & 31)
		switch op0 {
		case 2: // ADD/ADDS/SUB/SUBS (immediate)
			setFlags := (w>>29)&1 != 0
			if r == 31 {
				if !setFlags {
					return false, 0, false, false, false // modifies SP
				}
				return false, 0, false, false, true // CMP/CMN
			}
			return true, r, sf, false, true
		case 4: // AND/ORR/EOR/ANDS (immediate)
			setFlags := (w>>29)&3 == 3
			if r == 31 {
				if !setFlags {
					return false, 0, false, false, false // modifies SP
				}
				return false, 0, false, false, true // TST
			}
			return true, r, sf, false, true
		case 5, 6, 7: // MOVN/MOVZ/MOVK, SBFM/BFM/UBFM, EXTR
			if r == 31 {
				return false, 0, false, false, true
			}
			return true, r, sf, false, true
		}
		return false, 0, false, false, false
	}
	// Data processing (register): bits[27:25] == 101.
	if (w>>25)&7 == 5 {
		sf := w>>31 != 0
		op1 := (w >> 28) & 1
		r := byte(w & 31)
		if op1 == 0 {
			// Logical shifted reg (bit24==0) or add/sub shifted/extended reg (bit24==1).
			if (w>>24)&1 == 0 {
				if r == 31 {
					return false, 0, false, false, true
				}
				return true, r, sf, false, true
			}
			if (w>>21)&1 == 1 && (w>>22)&3 != 0 {
				return false, 0, false, false, false
			}
			setFlags := (w>>29)&1 != 0
			if r == 31 {
				if !setFlags {
					return false, 0, false, false, false // modifies SP
				}
				return false, 0, false, false, true // CMP/CMN
			}
			return true, r, sf, false, true
		}
		// op1 == 1:
		// Conditional select: bits[28:21] == 1_0_1_0_1_0_0_0 (0x1a800000 masked 0x1fe00800).
		if w&0x1fe00800 == 0x1a800000 {
			if r == 31 {
				return false, 0, false, false, true
			}
			return true, r, sf, false, true
		}
		// Data-processing 2-source (udiv/sdiv/lslv/lsrv/asrv/rorv) or 1-source (rbit/rev/clz/cls).
		if w&0x1fe00000 == 0x1ac00000 {
			if r == 31 {
				return false, 0, false, false, true
			}
			return true, r, sf, false, true
		}
		// Data-processing 3-source (madd/msub/mul/umaddl/smaddl).
		if w&0x1f000000 == 0x1b000000 {
			if r == 31 {
				return false, 0, false, false, true
			}
			return true, r, sf, false, true
		}
		return false, 0, false, false, false
	}
	// Scalar loads/stores: unsigned offset (0x39000000) or register offset (0x38200800).
	if w&0x3b000000 == 0x39000000 || w&0x3b200c00 == 0x38200800 {
		rn := byte((w >> 5) & 31)
		rt := byte(w & 31)
		isVec := (w>>26)&1 != 0
		opc := (w >> 22) & 3
		size := (w >> 30) & 3
		if isVec {
			if opc&1 == 1 {
				return false, 0, false, rn == 12, true // FP/SIMD load: does not write GPR
			}
			// FP/SIMD store: safe only if base cannot alias [x12, #off].
			if rn == 16 || rn == 11 || rn == 9 || rn == 0 || rn == 31 {
				return false, 0, false, false, true
			}
			return false, 0, false, false, false
		}
		if opc == 0 {
			// GPR store: safe only if base cannot alias [x12, #off].
			if rn == 16 || rn == 11 || rn == 9 || rn == 0 || rn == 31 {
				return false, 0, false, false, true
			}
			return false, 0, false, false, false
		}
		// GPR load (non-x12 already fell through here, or non-scaled x12):
		if rt == 31 {
			return false, 0, false, rn == 12, true
		}
		return true, rt, size == 3 || opc == 2, rn == 12, true
	}
	// Stack-only STP (signed offset, no writeback): safe, writes neither GPR nor frame.
	if w&0x3bc00000 == 0x29000000 {
		rn := byte((w >> 5) & 31)
		if rn == 31 {
			return false, 0, false, false, true
		}
	}
	return false, 0, false, false, false
}
