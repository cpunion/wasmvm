package codegen

import (
	"encoding/binary"
	"math"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// DispatchRowBytes returns the byte stride of one linked indirect dispatch row.
// ARM64 packs the branch word directly at offset 12 (16-byte rows); AMD64 uses
// 32-byte rows to keep 5-byte relative jumps aligned and padded.
func DispatchRowBytes(arch string) uint32 {
	if arch == "arm64" {
		return 16
	}
	return 32
}

func dispatchBranchOffset(arch string) uint32 {
	if arch == "arm64" {
		return 12
	}
	return 16
}

// Definitions have consecutive Store identities. Check the actual instance's
// identity after the range lookup so a different allocation layout falls back
// safely. Imports and structural subtypes use the common checked dispatcher.
func (e *functionEmitter) linkedIndirect(pc int, config Config) bool {
	count := uint32(len(config.LinkedSignatures))
	if count == 0 || count > config.FunctionCount || len(config.LinkedCallees) != int(count) {
		return false
	}
	in := e.f.Code[pc]
	source := e.f.SourceWasm(in.Source)
	if uint64(source.A) >= uint64(len(config.LinkedTypeLabels)) || in.Count == 0 {
		return false
	}
	resultsCount := e.f.SourceOutputs(in.Source)
	if uint64(in.Extra)+uint64(in.Count)+uint64(resultsCount) > uint64(len(e.f.Args)) {
		return false
	}
	first := config.FunctionCount - count
	offset, valid := nativeabi.TablePairOffset(config.FunctionCount, source.B)
	if in.Op == 0x11 && !valid {
		return false
	}
	if !e.hasLinkedDispatch {
		e.linkedDispatch, e.hasLinkedDispatch = e.a.label(), true
	}
	fallback := e.a.label()
	// On ARM64, callReg(0..7) are disjoint from all guest registers, so we keep
	// guest registers live across validation checks and spill only live non-dead
	// slots once the fast path commits (cold fallback spills out of line).
	preserveRegs := e.a.arch == "arm64"
	if !preserveRegs {
		e.spillRegisters()
	}
	e.callLoad(2, e.callContext(), uint32(nativeabi.RuntimeDataOffset))
	e.callBranchZero(2, fallback, false)
	input := e.f.Args[in.Extra+in.Count-1]
	if in.Op == 0x11 {
		narrowIdx := e.f.Slots[input] != wasm.I64
		if preserveRegs {
			if reg, ok := e.registers[e.frameRead(input)]; ok {
				e.registerMove(e.callReg(0), reg, !narrowIdx)
			} else {
				e.callMemory(0, e.callFrame(), uint32(input)*16, false, narrowIdx)
			}
			lenReg, hasLen := e.runtimeRegisters[uint32(offset)]
			baseReg, hasBase := e.runtimeRegisters[uint32(offset+8)]
			if hasLen && hasBase {
				e.a.word(0xeb00001f | uint32(lenReg)<<16 | uint32(e.callReg(0))<<5) // cmp x9, xLen
				e.branch(fallback, "hs")
				e.a.word(0xf8607800 | uint32(e.callReg(0))<<16 | uint32(baseReg)<<5 | uint32(e.callReg(0))) // ldr x9, [xBase, x9, lsl #3]
			} else {
				e.callPair(1, 3, e.callReg(2), uint32(offset), false)
				e.callCompare(0, 1)
				e.branch(fallback, "hs")
				e.a.word(0xf8607800 | uint32(e.callReg(0))<<16 | uint32(e.callReg(3))<<5 | uint32(e.callReg(0))) // ldr x9, [x14, x9, lsl #3]
			}
		} else {
			e.callMemory(0, e.callFrame(), uint32(input)*16, false, narrowIdx)
			e.callLoad(1, e.callReg(2), uint32(offset))
			e.callCompare(0, 1)
			e.branch(fallback, "hs")
			e.callLoad(1, e.callReg(2), uint32(offset+8))
			e.callIndexedLoad8(0, 1)
		}
	} else {
		if preserveRegs {
			if reg, ok := e.registers[e.frameRead(input)]; ok {
				e.registerMove(e.callReg(0), reg, true)
			} else {
				e.callLoad(0, e.callFrame(), uint32(input)*16)
			}
		} else {
			e.callLoad(0, e.callFrame(), uint32(input)*16)
		}
	}
	e.callMove(5, 0) // callReg(5) = funcref
	if r, ok := e.runtimeRegisters[first*8]; ok && preserveRegs {
		e.a.word(0xcb000000 | uint32(r)<<16 | uint32(e.callReg(0))<<5 | uint32(e.callReg(0))) // sub x9, x9, xFirst
	} else {
		e.callLoad(1, e.callReg(2), first*8)
		e.callSubtract(0, 1)
	}
	e.callMove(6, 0) // callReg(6) = delta (preserved across verification)
	e.callCompareImm(0, uint64(count))
	e.branch(fallback, "hs")
	// Verify the identity at the selected module index before trusting its row.
	if first != 0 {
		if e.a.arch == "arm64" && first <= 4095 {
			e.a.word(0x91000000 | first<<10 | uint32(e.callReg(0))<<5 | uint32(e.callReg(0)))
		} else {
			e.callConst(1, uint64(first))
			e.callAdd(0, 0, 1)
		}
	}
	e.callIndexedLoad8(0, 2)
	e.callCompare(0, 5)
	e.branch(fallback, "ne")
	if config.SharedDispatch {
		e.sharedDispatchAddress()
	} else {
		e.callAddress(e.linkedDispatch, 1)
	}
	if e.a.arch == "arm64" {
		// 16-byte rows: rowPtr = dispatchBase + delta<<4.
		e.a.word(0x8b001000 | uint32(e.callReg(6))<<16 | uint32(e.callReg(1))<<5 | uint32(e.callReg(3))) // add x14, x10, x17, lsl #4
	} else {
		e.callMove(0, 6)
		e.callShift(0, 5)
		e.callAdd(3, 0, 1)
	}
	e.callMemory(0, e.callReg(3), 8, false, true)
	e.callCompareImm(0, uint64(config.LinkedTypeLabels[source.A]))
	e.branch(fallback, "ne")
	// Load callee slot count into callReg(5) before entering linkedCall so it
	// avoids reloading Payload[0] and row.slots twice on the hot path.
	e.callMemory(5, e.callReg(3), 0, false, true)
	return e.linkedCallBody(pc, nil, fallback, preserveRegs)
}

// One immutable table per emitted function keeps lookup and frame setup
// independent of the number of possible callees. Rows contain only validated
// slot counts, structural identities and relocated compiler-owned branches.
func (e *functionEmitter) emitLinkedDispatch(config Config) {
	if !e.hasLinkedDispatch || config.SharedDispatch {
		return
	}
	e.a.mark(e.linkedDispatch)
	e.emitDispatchRows(config)
}

func (e *functionEmitter) emitDispatchRows(config Config) {
	first := config.FunctionCount - uint32(len(config.LinkedSignatures))
	arm64 := e.a.arch == "arm64"
	for i, signature := range config.LinkedSignatures {
		index := first + uint32(i)
		callee := config.LinkedCallees[index]
		if callee == nil {
			panic(&wasm.Error{Kind: wasm.ErrInvalid, Detail: "missing native indirect definition"})
		}
		e.a.word(uint32(len(callee.Slots)))
		e.a.word(index)
		e.a.word(signature)
		if !arm64 {
			e.a.word(0)
		}
		jump := e.a.label()
		e.a.mark(jump)
		start := len(e.a.code)
		e.a.branch(e.start, false, 0)
		e.linkedRelocations = append(e.linkedRelocations, linkedRelocation{jump, index})
		if !arm64 {
			for len(e.a.code)-start < 16 {
				e.a.bytes(0)
			}
		}
	}
}

// sharedDispatchAddress uses a forward image-relative address, without assuming
// page alignment of a publication inside the macOS JIT arena. Work registers
// are already spilled on AMD64; register 3 is scratch until the selected row is formed.
func (e *functionEmitter) sharedDispatchAddress() {
	label := e.a.label()
	e.a.mark(label)
	e.dispatchRelocations = append(e.dispatchRelocations, label)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0x8d, 0x0d)
		e.a.word(0)
	} else {
		e.a.word(0x1000000a) // adr x10, .
		e.a.word(0x5280000e) // movz w14, #0
		e.a.word(0x72a0000e) // movk w14, #0, lsl #16
		e.a.word(0x8b0e014a) // add x10, x10, x14
	}
}

// LinkedDispatchTable emits the same checked rows used by standalone bodies.
// Its branches must be resolved with LinkCalls against the matching policy.
func LinkedDispatchTable(arch string, config Config) ([]byte, []CallRelocation, error) {
	if arch != "amd64" && arch != "arm64" {
		return nil, nil, wasm.ErrUnsupported
	}
	count := uint32(len(config.LinkedSignatures))
	if count == 0 || count > config.FunctionCount || uint64(count)*uint64(DispatchRowBytes(arch)) > math.MaxUint32 {
		return nil, nil, wasm.ErrInvalid
	}
	first := config.FunctionCount - count
	for i := range config.LinkedSignatures {
		if config.LinkedCallees[first+uint32(i)] == nil {
			return nil, nil, wasm.ErrInvalid
		}
	}
	a := &assembler{arch: arch}
	e := &functionEmitter{a: a, start: a.label()}
	a.mark(e.start)
	e.emitDispatchRows(config)
	code, err := a.finish()
	if err != nil {
		return nil, nil, err
	}
	relocations := make([]CallRelocation, 0, count)
	for _, call := range e.linkedRelocations {
		position, _ := a.labelAt(call.label)
		relocations = append(relocations, CallRelocation{uint32(position), call.target})
	}
	return code, relocations, nil
}

// LinkDispatchChunks resolves compiler-owned forward table addresses across
// fixed-size code chunks (each full chunk of size 1<<chunkShift).
func LinkDispatchChunks(arch string, chunks [][]byte, chunkShift uint, totalLen uint64, sites []uint32, target uint32) error {
	for _, site := range sites {
		pos := uint64(site)
		if target <= site || uint64(target) >= totalLen {
			return wasm.ErrInvalid
		}
		switch arch {
		case "amd64":
			if pos+7 > totalLen || chunkByte(chunks, chunkShift, pos) != 0x48 || chunkByte(chunks, chunkShift, pos+1) != 0x8d || chunkByte(chunks, chunkShift, pos+2) != 0x0d {
				return wasm.ErrInvalid
			}
			if int64(target)-int64(site)-7 > math.MaxInt32 {
				return wasm.ErrLimit
			}
		case "arm64":
			if site%4 != 0 || target%4 != 0 || pos+16 > totalLen {
				return wasm.ErrInvalid
			}
			for i, word := range []uint32{0x1000000a, 0x5280000e, 0x72a0000e, 0x8b0e014a} {
				if chunkUint32(chunks, chunkShift, pos+uint64(i*4)) != word {
					return wasm.ErrInvalid
				}
			}
		default:
			return wasm.ErrUnsupported
		}
	}
	for _, site := range sites {
		pos := uint64(site)
		delta := target - site
		if arch == "amd64" {
			chunkPutUint32(chunks, chunkShift, pos+3, delta-7)
		} else {
			chunkPutUint32(chunks, chunkShift, pos+4, 0x5280000e|(delta&0xffff)<<5)
			chunkPutUint32(chunks, chunkShift, pos+8, 0x72a0000e|(delta>>16)<<5)
		}
	}
	return nil
}

// LinkDispatch resolves only compiler-owned forward table addresses. Validate
// all sites before touching the unpublished image, including the full arm64
// template; neither an entry address nor a mutable runtime pointer is exposed.
func LinkDispatch(arch string, code []byte, sites []uint32, target uint32) error {
	for _, site := range sites {
		pos := uint64(site)
		if target <= site || uint64(target) >= uint64(len(code)) {
			return wasm.ErrInvalid
		}
		switch arch {
		case "amd64":
			if pos+7 > uint64(len(code)) || code[pos] != 0x48 || code[pos+1] != 0x8d || code[pos+2] != 0x0d {
				return wasm.ErrInvalid
			}
			if int64(target)-int64(site)-7 > math.MaxInt32 {
				return wasm.ErrLimit
			}
		case "arm64":
			if site%4 != 0 || target%4 != 0 || pos+16 > uint64(len(code)) {
				return wasm.ErrInvalid
			}
			for i, word := range []uint32{0x1000000a, 0x5280000e, 0x72a0000e, 0x8b0e014a} {
				if binary.LittleEndian.Uint32(code[pos+uint64(i*4):]) != word {
					return wasm.ErrInvalid
				}
			}
		default:
			return wasm.ErrUnsupported
		}
	}
	for _, site := range sites {
		delta := target - site
		if arch == "amd64" {
			binary.LittleEndian.PutUint32(code[site+3:], delta-7)
		} else {
			binary.LittleEndian.PutUint32(code[site+4:], 0x5280000e|(delta&0xffff)<<5)
			binary.LittleEndian.PutUint32(code[site+8:], 0x72a0000e|(delta>>16)<<5)
		}
	}
	return nil
}
