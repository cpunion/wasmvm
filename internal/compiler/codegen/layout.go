package codegen

import (
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Each 256-byte block covers 64 arm64 words. The second word first marks labels,
// then stores the number of deletions preceding the block. The metadata contains no pointers.
type branchLayoutBlock struct{ removed, prefix uint64 }

// Compact near conditional branches with a word bitmap and block prefix sums.
// All relocation and continuation queries take constant time without maps or
// binary searches; metadata occupies one sixteenth of the reserved code size.
func (a *assembler) compact() error {
	if a.arch != "arm64" {
		return wasm.ErrInvalid
	}
	nBlocks := len(a.code)/256 + 1
	var blocks []branchLayoutBlock
	if cap(a.layoutBlocks) >= nBlocks {
		blocks = a.layoutBlocks[:nBlocks]
		clear(blocks)
	} else {
		blocks = make([]branchLayoutBlock, nBlocks)
	}
	a.layoutBlocks = blocks
	for _, encoded := range a.labels {
		if encoded == 0 {
			continue
		}
		at := encoded - 1
		if at >= 0 && at <= len(a.code) && at%4 == 0 {
			blocks[at/256].prefix |= uint64(1) << ((at / 4) % 64)
		}
	}
	for _, r := range a.conditionalBranches {
		target, ok := a.labelAt(r.label)
		if !ok {
			return wasm.ErrInvalid
		}
		at := r.position + 4
		mask := uint64(1) << ((at / 4) % 64)
		if blocks[at/256].prefix&mask != 0 {
			return wasm.ErrInvalid
		}
		delta := int64(target) - int64(r.position)
		if delta%4 == 0 && delta >= -(1<<20) && delta < 1<<20 {
			blocks[at/256].removed |= mask
			binary.LittleEndian.PutUint32(a.code[r.position:], r.instruction)
		}
	}
	for i, r := range a.addresses {
		if r.extra == 0 {
			continue
		}
		target, ok := a.labelAt(r.label)
		if !ok {
			return wasm.ErrInvalid
		}
		steps := arm64AddressSteps(int64(target) - int64(r.position))
		if steps > int(r.extra) {
			return wasm.ErrLimit
		}
		for k := steps + 1; k <= int(r.extra); k++ {
			at := r.position + k*4
			mask := uint64(1) << ((at / 4) % 64)
			if blocks[at/256].prefix&mask != 0 {
				return wasm.ErrInvalid
			}
			blocks[at/256].removed |= mask
		}
		a.addresses[i].extra = uint8(steps)
	}
	a.peepholeARM64(blocks)
	var removed uint64
	for i := range blocks {
		blocks[i].prefix = removed
		removed += uint64(bits.OnesCount64(blocks[i].removed))
	}
	position := func(old int) int {
		if old <= 0 {
			return old
		}
		if old >= len(a.code) {
			return old - 4*int(removed)
		}
		block := blocks[old/256]
		shift := (old % 256) / 4
		if old%4 != 0 {
			shift++
		}
		mask := (uint64(1) << shift) - 1
		return old - 4*int(block.prefix+uint64(bits.OnesCount64(block.removed&mask)))
	}
	erased := func(at int) bool {
		return at >= 0 && at < len(a.code) && at%4 == 0 && blocks[at/256].removed&(uint64(1)<<((at/4)%64)) != 0
	}
	for i, r := range a.fixups {
		if erased(r.position) {
			r.position -= 4
			r.conditional = true
		}
		r.position = position(r.position)
		a.fixups[i] = r
	}
	remaining := a.conditionalBranches[:0]
	for _, r := range a.conditionalBranches {
		if !erased(r.position + 4) {
			r.position = position(r.position)
			remaining = append(remaining, r)
		}
	}
	a.conditionalBranches = remaining
	for label, old := range a.labels {
		if old != 0 {
			a.labels[label] = position(old-1) + 1
		}
	}
	for i := range a.tables {
		a.tables[i].position = position(a.tables[i].position)
	}
	for i := range a.addresses {
		a.addresses[i].position = position(a.addresses[i].position)
	}
	old, code := a.code, a.code[:0]
	start := 0
	for i, block := range blocks {
		for mask := block.removed; mask != 0; mask &= mask - 1 {
			at := i*256 + 4*bits.TrailingZeros64(mask)
			code = append(code, old[start:at]...)
			start = at + 4
		}
	}
	a.code = append(code, old[start:]...)
	a.alignLoopHeaders()
	a.compactBranches = false
	if a.bounded && uint64(len(a.code)) > a.limit {
		return wasm.ErrLimit
	}
	return nil
}

type loopHeaderPad struct {
	oldPos int
	pad    int
	cumPad int
}

// alignLoopHeaders inserts ARM64 NOPs before cyclic loop headers so each loop
// starts on a 32-byte fetch boundary (accounting for the 44-byte arm64 ABI
// prologue), and pads the function tail so the wrapped image is a multiple of
// 32 bytes (preserving alignment across concatenated module bodies).
func (a *assembler) alignLoopHeaders() {
	const (
		arm64BodyOffset   = 44
		arm64WrappedExtra = 88 // 44-byte prologue + 44-byte epilogue
		alignBytes        = 32
		maxBodyForAlign   = 1 << 18
	)
	if a.arch != "arm64" || !a.align32 || len(a.code) == 0 {
		return
	}
	if a.peephole && len(a.loopLabels) != 0 && len(a.code) <= maxBodyForAlign {
		offsets := make([]int, 0, len(a.loopLabels))
		for _, label := range a.loopLabels {
			pos, ok := a.labelAt(label)
			if ok && pos > 0 && pos < len(a.code) && pos%4 == 0 {
				offsets = append(offsets, pos)
			}
		}
		if len(offsets) != 0 {
			slices.Sort(offsets)
			offsets = slices.Compact(offsets)
			inserts := make([]loopHeaderPad, 0, len(offsets))
			cumPad := 0
			for _, pos := range offsets {
				rem := (arm64BodyOffset + pos + cumPad) & (alignBytes - 1)
				if rem == 0 {
					continue
				}
				pad := alignBytes - rem
				cumPad += pad
				inserts = append(inserts, loopHeaderPad{oldPos: pos, pad: pad, cumPad: cumPad})
			}
			if len(inserts) != 0 {
				shift := func(old int) int {
					lo, hi := 0, len(inserts)
					for lo < hi {
						mid := int(uint(lo+hi) >> 1)
						if inserts[mid].oldPos <= old {
							lo = mid + 1
						} else {
							hi = mid
						}
					}
					if lo == 0 {
						return old
					}
					return old + inserts[lo-1].cumPad
				}
				for i := range a.fixups {
					a.fixups[i].position = shift(a.fixups[i].position)
				}
				for i := range a.conditionalBranches {
					a.conditionalBranches[i].position = shift(a.conditionalBranches[i].position)
				}
				for label, old := range a.labels {
					if old != 0 {
						a.labels[label] = shift(old-1) + 1
					}
				}
				for i := range a.tables {
					a.tables[i].position = shift(a.tables[i].position)
				}
				for i := range a.addresses {
					a.addresses[i].position = shift(a.addresses[i].position)
				}
				for i := range a.dataPositions {
					a.dataPositions[i] = shift(a.dataPositions[i])
				}
				old := a.code
				need := len(old) + cumPad
				var expanded []byte
				if cap(a.alignBuf) >= need {
					expanded = a.alignBuf[:0]
				} else {
					expanded = make([]byte, 0, need)
				}
				cursor := 0
				for _, ins := range inserts {
					expanded = append(expanded, old[cursor:ins.oldPos]...)
					for k := 0; k < ins.pad; k += 4 {
						expanded = binary.LittleEndian.AppendUint32(expanded, 0xd503201f) // nop
					}
					cursor = ins.oldPos
				}
				a.code = append(expanded, old[cursor:]...)
				a.alignBuf = old[:0]
			}
		}
	}
	if rem := (len(a.code) + arm64WrappedExtra) & (alignBytes - 1); rem != 0 {
		for k := alignBytes - rem; k > 0; k -= 4 {
			a.code = binary.LittleEndian.AppendUint32(a.code, 0xd503201f) // nop
		}
	}
}
