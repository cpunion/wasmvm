package codegen

import (
	"math"
	"math/bits"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type heapAccess struct {
	offset                       uint32
	width                        uint32
	array, length, store, signed bool
	cacheClass                   uint64
}

type heapCache struct{ key, address byte }

// Charge both words of a checked cache to the ordinary caller budget, instead
// of assigning caches only after all literal/metadata candidates have won.
// Four saved instructions per repeated access is a conservative potential
// saving, or two per cache word. Frequency is a profitability hint, never a
// claim about actual identity reuse; every hit still checks the full handle.
func (e *functionEmitter) heapCachePrioritiesARM64(frequencies []uint64) map[uint64]uint64 {
	if !e.unmetered || e.a.arch != "arm64" || len(e.heapAccesses) == 0 {
		return nil
	}
	weights := map[uint64]uint64{}
	for pc, in := range e.f.Code {
		if access, ok := e.heapAccesses[in.Source]; ok && in.Op>>16 == 0xfb {
			weights[access.cacheClass] += frequency(frequencies, pc)
		}
	}
	for class, weight := range weights {
		if weight < 2 {
			delete(weights, class)
		} else {
			weights[class] = 2 * weight
		}
	}
	return weights
}

// Both cache words compete with other candidates in the existing inventory.
// ARM64 permits two pairs, restricted to its caller register budget; amd64
// retains one pair and its original reuse priorities.
func (e *functionEmitter) selectHeapCache(class uint64, available []byte, used *[32]bool) {
	limit := 1
	if e.a.arch == "arm64" {
		limit = 2
	}
	if len(e.heapCaches) >= limit {
		return
	}
	var pair [2]byte
	n := 0
	for _, r := range available {
		if !used[r] && (e.a.arch != "arm64" || r >= 1 && r <= 8) {
			pair[n] = r
			n++
			if n == 2 {
				break
			}
		}
	}
	if n != 2 {
		return
	}
	used[pair[0]], used[pair[1]] = true, true
	if e.heapCaches == nil {
		e.heapCaches = map[uint64]heapCache{}
	}
	e.heapCaches[class] = heapCache{pair[0], pair[1]}
}

// Cache only within one native entry. No host call, reclamation or relocation
// can occur during that interval; bounded bump allocations preserve addresses.
// Full handle equality is
// checked on every hit; each miss uses the ordinary null/index/generation
// checks. Entry resets prevent a moved address surviving a safepoint.
func (e *functionEmitter) prepareHeapCaches() {
	if !e.unmetered {
		return
	}
	keys := make([]byte, 0, len(e.heapCaches))
	for _, cache := range e.heapCaches {
		keys = append(keys, cache.key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		// A non-null reference cannot match this initial key. The address is
		// written only after all miss checks succeed, before installing a key.
		if e.a.arch == "amd64" {
			e.a.xconst(key, 0)
		} else {
			e.a.aconst(uint32(key), 0, false)
		}
	}
}

func (e *functionEmitter) prepareHeapAccesses(config Config) {
	// Cache each used struct prefix once, avoiding quadratic compilation for
	// repeated field accesses in large types. Validation owns type/mutability
	// proofs; subtypes retain exactly the same packed supertype prefix.
	layouts := map[uint32][]uint64{}
	for _, in := range e.f.Code {
		op := in.Op
		if op < 0xfb0002 || op > 0xfb0005 && (op < 0xfb000b || op > 0xfb000f) {
			continue
		}
		a := heapAccess{array: op >= 0xfb000b, length: op == 0xfb000f, store: op == 0xfb0005 || op == 0xfb000e, signed: op == 0xfb0003 || op == 0xfb000c}
		a.cacheClass = math.MaxUint64 // array.len has no concrete type immediate.
		if !a.length {
			src := e.f.Sources[in.Source].Wasm
			a.cacheClass = uint64(src.A)
			if uint64(src.A) >= uint64(len(config.HeapTypes)) {
				continue
			}
			t := config.HeapTypes[src.A]
			if a.array {
				if t.Kind != module.ArrayKind || len(t.Fields) != 1 {
					continue
				}
				a.width = uint32(t.Fields[0].HeapBytes())
			} else {
				if t.Kind != module.StructKind || uint64(src.B) >= uint64(len(t.Fields)) {
					continue
				}
				offsets := layouts[src.A]
				if offsets == nil {
					offsets = make([]uint64, len(t.Fields)+1)
					for i, f := range t.Fields {
						offsets[i+1] = offsets[i] + uint64(f.HeapBytes())
					}
					layouts[src.A] = offsets
				}
				if offsets[src.B] > math.MaxInt32 {
					continue
				}
				a.offset, a.width = uint32(offsets[src.B]), uint32(t.Fields[src.B].HeapBytes())
			}
			if a.width != 1 && a.width != 2 && a.width != 4 && a.width != 8 && a.width != 16 {
				continue
			}
		}
		if e.heapAccesses == nil {
			e.heapAccesses = map[uint32]heapAccess{}
		}
		e.heapAccesses[in.Source] = a
	}
	e.prepareHeapIndexBounds()
}

func (e *functionEmitter) heapInstruction(in slots.Instruction) bool {
	if in.Op>>16 != 0xfb || in.Op != e.f.Sources[in.Source].Wasm.Op {
		return false
	}
	a, ok := e.heapAccesses[in.Source]
	if !ok {
		return false
	}
	if e.structLoop != nil && e.isLoopStructAccess(in, e.structLoop) {
		e.emitHeapField(in, a, e.structLoop.cache.address)
		return true
	}
	cache, cached := e.heapCaches[a.cacheClass]
	reference := e.operandRegister(0)
	if r, ok := e.registers[e.frameRead(in.A)]; ok && e.unmetered && e.a.arch == "arm64" && cached && !a.array {
		reference = r
	} else {
		e.slotLoad(in.A, 0, false, true)
	}
	bound, bounded := e.heapIndexBounds[a.cacheClass]
	bounded = bounded && cached && a.array && !a.length
	ready := 0
	if cached {
		ready = e.a.label()
		if bounded {
			e.arrayCacheHit(in, cache, bound, ready)
		} else {
			// Null must miss even when an entry's cache key is initially zero.
			// ARM CCMP combines the non-null and complete-handle checks.
			if e.a.arch == "amd64" {
				e.test(true)
				miss := e.a.label()
				e.branch(miss, "eq") // A null handle must never hit the initial zero key.
				e.registerCompareFlags(0, cache.key, 0x51)
				e.branch(ready, "eq")
				e.a.mark(miss)
			} else {
				e.a.word(0xf100001f | uint32(reference)<<5)                         // cmp reference,#0
				e.a.word(0xfa401000 | uint32(cache.key)<<16 | uint32(reference)<<5) // ccmp reference,key,#0,ne
				e.branch(ready, "eq")
			}
		}
	}
	if reference != e.operandRegister(0) {
		// Only the miss path needs the constrained resolver operand. A hit
		// compares the complete reference directly in its allocated home.
		e.slotLoad(in.A, 0, false, true)
	}
	e.resolveHeapHandle(a.array, e.trapExit(wasm.TrapNullReference, e.f.Sources[in.Source].Wasm.Offset), e.badExit())
	if cached && !bounded {
		e.registerMove(cache.address, e.operandRegister(2), true)
		e.registerMove(cache.key, e.operandRegister(0), true)
		e.a.mark(ready)
	}
	base := e.operandRegister(2)
	if cached && !bounded {
		if !a.array {
			base = cache.address
		} else {
			e.registerMove(base, cache.address, true)
		}
	}
	if a.length {
		e.heapLengthLoad(0)
		e.heapResult(in.Dst)
		return true
	}
	if a.array {
		e.slotLoad(in.B, 0, false, false)
		e.heapLengthLoad(1)
		e.compare(true)
		e.branch(e.trapExit(wasm.TrapArrayBounds, e.f.Sources[in.Source].Wasm.Offset), "hs")
		e.pointerLoad(2, 2, 8)
		if bounded {
			// Only an actual successful access can promote a payload. Length
			// is immutable, and the entry cannot relocate this object.
			skip := e.a.label()
			e.constant(0, uint64(bound))
			e.compare(false) // bound versus the zero-extended length in operand 1.
			e.branch(skip, "hs")
			e.registerMove(cache.address, e.operandRegister(2), true)
			e.slotLoad(in.A, 0, false, true)
			e.registerMove(cache.key, e.operandRegister(0), true)
			e.a.mark(skip)
			e.slotLoad(in.B, 0, false, false)
			e.a.mark(ready)
		}
		shift := uint32(bits.TrailingZeros32(a.width))
		if e.a.arch == "amd64" {
			if shift != 0 {
				e.a.bytes(0x48, 0xc1, 0xe0, byte(shift))
			}
			e.a.bytes(0x48, 0x01, 0xc2) // add rdx,rax
		} else {
			e.a.word(0x8b09016b | shift<<10) // add x11,x11,x9,lsl #stride
		}
	}
	e.emitHeapField(in, a, base)
	return true
}

func (e *functionEmitter) resolveHeapHandle(array bool, null, bad int) {
	e.test(true)
	e.branch(null, "eq")
	// Validate the complete generation/tag word before loading a payload.
	// A stale or forged internal frame is a bad state, never a host address.
	if _, cached := e.runtimeRegisters[e.heapPair]; !cached {
		e.contextLoad(2, nativeabi.RuntimeDataOffset)
	}
	e.runtimeLoad(1, e.heapPair)
	e.registerMove(e.operandRegister(2), e.operandRegister(0), false)
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0x39, 0xca) // cmp rdx, rcx
	} else {
		e.a.word(0xeb0a017f) // cmp x11, x10
	}
	e.branch(bad, "hs")
	if base, cached := e.runtimeRegisters[e.heapPair+8]; cached {
		e.registerMove(e.operandRegister(1), base, true)
	} else {
		e.contextLoad(1, nativeabi.RuntimeDataOffset)
		e.pointerLoad(1, 1, e.heapPair+8)
	}
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0xc1, 0xe2, 5, 0x48, 0x01, 0xca) // shl rdx,5; add rdx,rcx
	} else {
		e.a.word(0x8b0b154b) // add x11, x10, x11, lsl #5
	}
	e.pointerLoad(1, 2, 0)
	e.compare(true)
	e.branch(bad, "ne")
	if !array {
		e.pointerLoad(2, 2, 8)
	}
}

func (e *functionEmitter) emitHeapField(in slots.Instruction, a heapAccess, base byte) {
	offset := uint32(0)
	if !a.array {
		offset = a.offset
	}
	// Struct caches retain the payload base. Encode its field displacement in
	// the access itself; large unaligned ARM64 fields use the scratch fallback.
	if e.a.arch == "arm64" && offset > 255 && (offset%a.width != 0 || offset/a.width >= 4096) {
		e.constant(0, uint64(offset))
		e.a.word(0x8b09000b | uint32(base)<<5) // add x11,base,x9
		base, offset = 11, 0
	}
	if a.width == 16 {
		slot := in.Dst
		if a.store {
			slot = in.B
			if a.array {
				slot = e.f.Args[in.Extra+2]
			}
		}
		var reg byte
		if a.store {
			reg = e.vectorOperand(slot, 0)
		} else {
			reg = e.vectorDestination(slot)
		}
		if e.a.arch == "amd64" {
			e.a.bytes(0xf3)
			e.a.xheapPrefix(false, reg, base)
			op := byte(0x6f)
			if a.store {
				op = 0x7f
			}
			e.a.bytes(0x0f, op)
			e.a.xheapAddress(reg, base, offset) // movdqu xmm,[base+offset] / store
		} else {
			op := uint32(0x3dc00000)
			if a.store {
				op = 0x3d800000
			}
			e.a.word(heapAddressARM64(op, reg, base, offset, a.width))
		}
		if !a.store {
			e.vectorStore(slot, reg)
		}
	} else if a.store {
		operand := in.B
		if a.array {
			operand = e.f.Args[in.Extra+2]
		}
		reg, direct := e.registers[e.frameRead(operand)]
		if !e.unmetered || e.a.arch != "arm64" || !direct {
			e.slotLoad(operand, 0, false, true)
			reg = e.operandRegister(0)
		}
		e.heapStore(a.width, base, offset, reg)
	} else {
		reg, direct := e.registers[in.Dst]
		direct = direct && e.unmetered && e.a.arch == "arm64"
		if !direct {
			reg = e.operandRegister(0)
		}
		e.heapLoad(a.width, a.signed, base, offset, reg)
		if !direct {
			e.heapResult(in.Dst)
		}
	}
}

// Header word two packs length below the local/canonical type. Always
// zero-extend just its low 32 bits, including array bounds comparisons.
func (e *functionEmitter) heapLengthLoad(dst byte) {
	if e.a.arch == "amd64" {
		e.a.bytes(0x8b, 0x42|dst<<3, 16) // mov r32, [rdx+16]
	} else {
		e.a.word(0xb9401160 | uint32(e.operandRegister(dst))) // ldr wN, [x11,#16]
	}
}

func (e *functionEmitter) heapResult(dst slots.Slot) {
	e.slotStore(dst, 0, false)
	if !e.unmetered {
		e.constant(0, 0)
		e.slotStore(dst, 0, true)
	}
}

func (e *functionEmitter) heapLoad(width uint32, signed bool, base byte, offset uint32, reg byte) {
	if e.a.arch == "amd64" {
		e.a.xheapPrefix(width == 8, 0, base)
		if width >= 4 {
			e.a.bytes(0x8b)
		} else {
			op := byte(0xb6)
			if width == 2 {
				op++
			}
			if signed {
				op += 8
			}
			e.a.bytes(0x0f, op)
		}
		e.a.xheapAddress(0, base, offset)
	} else {
		op := uint32(0x39400000) | uint32(bits.TrailingZeros32(width))<<30
		if signed && width < 4 {
			op |= 1 << 23
		}
		e.a.word(heapAddressARM64(op, reg, base, offset, width))
	}
}

func (e *functionEmitter) heapStore(width uint32, base byte, offset uint32, reg byte) {
	if e.a.arch == "amd64" {
		if width == 2 {
			e.a.bytes(0x66)
		}
		e.a.xheapPrefix(width == 8, 0, base)
		op := byte(0x89)
		if width == 1 {
			op = 0x88
		}
		e.a.bytes(op)
		e.a.xheapAddress(0, base, offset)
	} else {
		op := uint32(0x39000000) | uint32(bits.TrailingZeros32(width))<<30
		e.a.word(heapAddressARM64(op, reg, base, offset, width))
	}
}

// Scaled imm12 covers aligned fields; unscaled imm9 also admits small packed
// fields at arbitrary byte offsets. The caller normalizes other addresses.
func heapAddressARM64(op uint32, reg, base byte, offset, width uint32) uint32 {
	if offset%width == 0 {
		op |= offset / width << 10
	} else {
		op = op&^0x01000000 | offset<<12
	}
	return op | uint32(base)<<5 | uint32(reg)
}

// A checked heap payload can occupy any guest GPR, including a SIB base or
// RBP/R13, whose zero displacement still requires the disp8 encoding.
func (a *assembler) xheapAddress(reg, base byte, offset uint32) {
	mode := byte(0)
	if offset != 0 || base&7 == 5 {
		mode = 0x40
		if offset >= 128 {
			mode = 0x80
		}
	}
	a.bytes(mode | (reg&7)<<3 | base&7)
	if base&7 == 4 {
		a.bytes(0x24)
	}
	if mode == 0x40 {
		a.bytes(byte(offset))
	} else if mode == 0x80 {
		a.word(offset)
	}
}

func (a *assembler) xheapPrefix(wide bool, reg, base byte) {
	prefix := byte(0x40) | reg>>3<<2 | base>>3
	if wide {
		prefix |= 8
	}
	if prefix != 0x40 {
		a.bytes(prefix)
	}
}
