package codegen

import (
	"cmp"
	"math/bits"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type locKind uint8

const (
	locNone locKind = iota
	locReg
	locSpill
	locConst
)

type valLoc struct {
	kind     locKind
	isFloat  bool
	isWide   bool // true for i64/f64, false for i32/f32
	reg      byte
	spillOff uint32
	constVal uint64
}

func (l valLoc) sameStorage(o valLoc) bool {
	if l.kind != o.kind || l.isFloat != o.isFloat {
		return false
	}
	switch l.kind {
	case locReg:
		return l.reg == o.reg
	case locSpill:
		return l.spillOff == o.spillOff
	case locConst:
		return l.constVal == o.constVal
	default:
		return true
	}
}

type directInterval struct {
	val         ir.Value
	start, end  int
	priority    uint64
	isFloat     bool
	isWide      bool
	crossesCall bool
	hintReg     byte // reg + 1 (0 = no hint)
}

type directShiftFold struct {
	active  bool
	swapped bool // true when op.Args[0] is the shifted operand (for commutative ops)
	shift   byte // 0=LSL, 1=LSR, 2=ASR, 3=ROR
	amount  byte
	src     ir.Value
}

type directBicFold struct {
	active bool
	a      ir.Value
	notB   ir.Value
}

type directMemScaleFold struct {
	active   bool
	idx      ir.Value
	shift    byte   // 1, 2, or 3 (size = 2, 4, or 8)
	extraOff uint64 // folded non-wrapping constant offset added to scaled index
}

type directPinnedConst struct {
	reg     byte
	bits    uint64
	isFloat bool
	isWide  bool
}

type directPinnedGlobal struct {
	index   uint32
	reg     byte
	byValue bool // true for value-cached scalar global (immutable or single mutable in call-free fn)
	mutable bool // true when value-cached mutable global needs flush on return/trap/poll
	isFloat bool
	wide    bool
}

type directMaddFold struct {
	active bool
	isSub  bool
	mulA   ir.Value
	mulB   ir.Value
	acc    ir.Value
}

type directIRPlan struct {
	arch                   string
	f                      *ir.Function
	rpo                    []ir.BlockID
	rpoIndex               []int // BlockID -> index in rpo (-1 if unreachable)
	blockStart             []int // indexed by BlockID
	blockEnd               []int // indexed by BlockID
	blockDepth             []uint8
	isLoopHeader           []bool
	usesMemory             bool
	usesMemoryLength       bool
	guardedMemory          bool
	usesGlobals            bool
	usesIndirect           bool
	hasCalls               bool
	hasTailCall            bool
	hasTable               bool
	hasLocalFallback       bool
	globalIndices          []uint32
	uses                   []uint32
	defBlock               []int32
	defOp                  []int32 // -1 = block param, >=0 = op index in defBlock
	isConst                []bool
	constVal               []uint64
	foldedOp               []bool // indexed by ir.Value: do not emit standalone definition
	fusedIfCond            []bool // indexed by BlockID: Term.Args[0] fused into ir.If
	fusedSelect            map[uint64]bool
	shiftFolds             map[uint64]directShiftFold
	bicFolds               map[uint64]directBicFold
	maddFolds              map[uint64]directMaddFold
	memScaleFolds          map[uint64]directMemScaleFold
	siblingMemBase         map[uint64]bool
	pinnedConsts           []directPinnedConst
	pinnedGlobals          []directPinnedGlobal
	pinGlobalCell          map[uint32]byte
	pinGlobalVal           map[uint32]byte
	hasPinnedMutableGlobal bool
	pinIndirectReady       bool
	pinTableLen            byte
	pinTableBase           byte
	pinRTFirst             byte
	pinRTBase              byte
	pinRTBaseReady         bool
	pinDispatch            byte
	pinLimitsReady         bool
	pinMaxDepth            byte
	pinMaxSlots            byte
	locs                   []valLoc
	// Hardware stack frame layout (16-byte aligned):
	//   [sp + 0 .. spillBytes)                  : spilled SSA values (8B each)
	//   [sp + localBytesOff .. +localBytes)     : fallback mutable locals (only if unpromoted)
	//   [sp + gprSaveOff .. +gprSaveBytes)      : saved x30 (if hasCalls) + callee-saved GPRs
	//   [sp + fprSaveOff .. +fprSaveBytes)      : saved callee-saved FPRs (arm64 q8..q15)
	savedGPRs     []byte
	savedFPRs     []byte
	spillBytes    uint32
	localBytesOff uint32
	localBytes    uint32
	usedSaveOff   uint32
	gprSaveOff    uint32
	gprSaveBytes  uint32
	fprSaveOff    uint32
	fprSaveBytes  uint32
	totalStack    uint32
	// Incoming ABI registers for function params (for DirectCallEntry).
	paramRegs []valLoc
}

func opKey(bi, oi int) uint64 { return uint64(uint32(bi))<<32 | uint64(uint32(oi)) }

func buildDirectIRPlan(arch string, f *ir.Function, config Config) *directIRPlan {
	p := &directIRPlan{
		arch:         arch,
		f:            f,
		rpoIndex:     make([]int, len(f.Blocks)),
		blockStart:   make([]int, len(f.Blocks)),
		blockEnd:     make([]int, len(f.Blocks)),
		blockDepth:   make([]uint8, len(f.Blocks)),
		isLoopHeader: make([]bool, len(f.Blocks)),
		uses:         make([]uint32, len(f.Values)),
		defBlock:     make([]int32, len(f.Values)),
		defOp:        make([]int32, len(f.Values)),
		isConst:      make([]bool, len(f.Values)),
		constVal:     make([]uint64, len(f.Values)),
		foldedOp:     make([]bool, len(f.Values)),
		fusedIfCond:  make([]bool, len(f.Blocks)),
		locs:         make([]valLoc, len(f.Values)),
	}
	for i := range p.rpoIndex {
		p.rpoIndex[i] = -1
	}
	for i := range p.defBlock {
		p.defBlock[i] = -1
		p.defOp[i] = -1
	}

	// 1. Compute RPO ordering from Block 0, sinking pure Trap blocks to end so
	// hot paths stay contiguous and fallthroughs stay straight.
	p.computeRPO()

	// 2. Scan operations: defs, uses, constants, memory/global/call requirements.
	globalSeen := map[uint32]bool{}
	paramSeedSeen := make([]bool, len(f.Signature.Params))
	paramSeedActive := true
	hasSoftwareMem := false
	hasMemSize := false
	pos := 0
	var callPositions []int
	for _, blkID := range p.rpo {
		bi := int(blkID)
		blk := &f.Blocks[bi]
		p.blockStart[bi] = pos
		pos++ // entry slot for block params
		for _, v := range blk.Params {
			p.defBlock[v] = int32(bi)
			p.defOp[v] = -1
		}
		for oi, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			code := w.Op
			for _, a := range op.Args {
				p.uses[a]++
			}
			for _, r := range op.Results {
				p.defBlock[r] = int32(bi)
				p.defOp[r] = int32(oi)
			}
			if bi == 0 && code != 0x20 {
				paramSeedActive = false
			}
			switch {
			case code == 0x41:
				if len(op.Results) == 1 {
					p.isConst[op.Results[0]] = true
					p.constVal[op.Results[0]] = uint64(uint32(w.Bits))
				}
			case code == 0x42:
				if len(op.Results) == 1 {
					p.isConst[op.Results[0]] = true
					p.constVal[op.Results[0]] = w.Bits
				}
			case code == 0x20:
				// Only contiguous unique param local.get seeds at the top of Block 0
				// can consume incoming ABI registers directly; any other local.get
				// uses the fallback local frame on sp.
				if bi == 0 && paramSeedActive && int(w.A) < len(paramSeedSeen) && !paramSeedSeen[w.A] {
					paramSeedSeen[w.A] = true
				} else {
					p.hasLocalFallback = true
				}
			case code == 0x21 || code == 0x22:
				p.hasLocalFallback = true
			case code == 0x23 || code == 0x24:
				p.usesGlobals = true
				globalSeen[w.A] = true
			case code >= 0x28 && code <= 0x3e:
				p.usesMemory = true
				if w.MemoryOffset() > nativeabi.GuardedMemoryMaxOffset {
					hasSoftwareMem = true
				}
			case code == 0x3f:
				p.usesMemory = true
				hasMemSize = true
			case code == 0x10:
				p.hasCalls = true
				callPositions = append(callPositions, pos)
			case code == 0x11:
				p.hasCalls = true
				p.usesIndirect = true
				callPositions = append(callPositions, pos)
			}
			pos++
		}
		for _, a := range blk.Term.Args {
			p.uses[a]++
		}
		for _, e := range blk.Term.Edges {
			for _, a := range e.Args {
				p.uses[a]++
			}
		}
		if blk.Term.Kind == ir.TailCall {
			p.hasTailCall = true
		} else if blk.Term.Kind == ir.Table {
			p.hasTable = true
		}
		p.blockEnd[bi] = pos
		pos++
	}
	if len(globalSeen) != 0 {
		for idx := range globalSeen {
			p.globalIndices = append(p.globalIndices, idx)
		}
		slices.Sort(p.globalIndices)
	}
	if config.LinkedCallees != nil {
		p.globalIndices = config.LinkedGlobals
		if p.usesGlobals || p.usesIndirect {
			// Linked modules share the module global layout.
		}
	}
	p.guardedMemory = config.GuardedMemory && p.usesMemory
	p.usesMemoryLength = p.usesMemory && (!p.guardedMemory || hasMemSize || hasSoftwareMem)

	// 3. Detect backedges, loop headers, and loop nesting depth in RPO order.
	maxBackedgeEnd := make([]int, len(f.Blocks))
	for _, blkID := range p.rpo {
		bi := int(blkID)
		rpoBi := p.rpoIndex[bi]
		for _, e := range f.Blocks[bi].Term.Edges {
			ti := int(e.Target)
			rpoTi := p.rpoIndex[ti]
			if rpoTi >= 0 && rpoTi <= rpoBi {
				p.isLoopHeader[ti] = true
				if p.blockEnd[bi] > maxBackedgeEnd[ti] {
					maxBackedgeEnd[ti] = p.blockEnd[bi]
				}
				for k := rpoTi; k <= rpoBi; k++ {
					b := int(p.rpo[k])
					if p.blockDepth[b] < 3 {
						p.blockDepth[b]++
					}
				}
			}
		}
	}

	// 4. Mark SSA instruction-selection folds before liveness so folded values
	// consume zero registers!
	p.planFolds()

	// 5. Compute exact SSA live intervals + call-crossing + phi/param hints.
	intervals := p.buildIntervals(callPositions, maxBackedgeEnd)

	// 6. Linear-scan register allocation with callee-saved preference & spill reuse.
	p.allocateRegisters(intervals, config)
	return p
}

func (p *directIRPlan) computeRPO() {
	n := len(p.f.Blocks)
	seen := make([]bool, n)
	type frame struct {
		blk  ir.BlockID
		edge int
	}
	stack := make([]frame, 1, min(n, 64))
	seen[0] = true
	var post []ir.BlockID
	for len(stack) != 0 {
		top := &stack[len(stack)-1]
		edges := p.f.Blocks[top.blk].Term.Edges
		if top.edge < len(edges) {
			// For ir.If, visit the true arm first in postorder so the false
			// arm (usually fallthrough/continuation) lands right after in RPO,
			// OR for loops visit the loop body first. Standard order: visit
			// edges in reverse so edge[0] appears first in RPO.
			idx := len(edges) - 1 - top.edge
			target := edges[idx].Target
			top.edge++
			if !seen[target] {
				seen[target] = true
				stack = append(stack, frame{blk: target})
			}
			continue
		}
		post = append(post, top.blk)
		stack = stack[:len(stack)-1]
	}
	var hot, cold []ir.BlockID
	for i := len(post) - 1; i >= 0; i-- {
		blkID := post[i]
		if blkID != 0 && len(p.f.Blocks[blkID].Ops) == 0 && p.f.Blocks[blkID].Term.Kind == ir.Trap {
			cold = append(cold, blkID)
		} else {
			hot = append(hot, blkID)
		}
	}
	p.rpo = append(hot, cold...)
	for i, blkID := range p.rpo {
		p.rpoIndex[blkID] = i
	}
}

func (p *directIRPlan) canFoldConstIntoOp(op uint32, isRight bool, val uint64) bool {
	if isRight {
		switch {
		case op >= 0x46 && op <= 0x5a && op != 0x50:
			_, ok := comparisonImmediate(p.arch, integerWide(op), val)
			return ok
		case canRegisterDivRemImmediate(p.arch, op, val):
			return true
		case p.arch == "arm64":
			_, ok := armRegisterImmediate(op, 1, 1, val)
			return ok
		default:
			if _, ok := x86MultiplyShift(op, val); ok {
				return true
			}
			_, ok := x86ImmediateGroup(op, val)
			return ok || (op >= 0x74 && op <= 0x78) || (op >= 0x86 && op <= 0x8a)
		}
	}
	// Left operand constant: check negation (0 - x) on arm64 or commutative ops.
	if p.arch == "arm64" && ((op == 0x6b && uint32(val) == 0) || (op == 0x7d && val == 0)) {
		return true
	}
	if swapped, ok := commutedImmediateOp(op); ok {
		return p.canFoldConstIntoOp(swapped, true, val)
	}
	return false
}

func (p *directIRPlan) planFolds() {
	f := p.f
	// Track how many uses of each constant are folded.
	constFoldedUses := make([]uint32, len(f.Values))

	for _, blkID := range p.rpo {
		bi := int(blkID)
		blk := &f.Blocks[bi]

		// 1. Check fused compare -> ir.If (last op in block is int/float compare
		// with single use feeding ir.If).
		if blk.Term.Kind == ir.If && len(blk.Term.Args) == 1 && len(blk.Ops) > 0 {
			cond := blk.Term.Args[0]
			lastIdx := len(blk.Ops) - 1
			lastOp := blk.Ops[lastIdx]
			if len(lastOp.Results) == 1 && lastOp.Results[0] == cond && p.uses[cond] == 1 {
				c := f.Sources[lastOp.Source].Wasm.Op
				if (c >= 0x45 && c <= 0x5a) || (p.arch == "arm64" && c >= 0x5b && c <= 0x66) {
					p.fusedIfCond[bi] = true
					p.foldedOp[cond] = true
				}
			}
		}

		// 2. Scan ops in block for compare->select, ARM64 shifted-ALU, MADD/MSUB,
		// and immediate constant uses.
		for oi, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			code := w.Op
			if len(op.Results) == 1 && p.foldedOp[op.Results[0]] {
				// Still check if this fused compare folds a constant operand!
				if code >= 0x46 && code <= 0x5a && code != 0x50 && len(op.Args) == 2 {
					a, b := op.Args[0], op.Args[1]
					if p.isConst[b] && p.canFoldConstIntoOp(code, true, p.constVal[b]) {
						constFoldedUses[b]++
					} else if p.isConst[a] && p.canFoldConstIntoOp(code, false, p.constVal[a]) {
						constFoldedUses[a]++
					}
				}
				continue
			}

			// Fused compare -> select (immediately preceding single-use compare;
			// ARM64 also fuses float compares into fcsel for float select!).
			if (code == 0x1b || code == 0x1c) && len(op.Args) == 3 && len(op.Results) == 1 && oi > 0 {
				resTyp := f.Values[op.Results[0]]
				cond := op.Args[2]
				prev := blk.Ops[oi-1]
				if len(prev.Results) == 1 && prev.Results[0] == cond && p.uses[cond] == 1 &&
					cond != op.Args[0] && cond != op.Args[1] {
					pc := f.Sources[prev.Source].Wasm.Op
					intSel := (resTyp == wasm.I32 || resTyp == wasm.I64) && pc >= 0x45 && pc <= 0x5a
					fpSel := p.arch == "arm64" && (resTyp == wasm.F32 || resTyp == wasm.F64) && ((pc >= 0x45 && pc <= 0x5a) || (pc >= 0x5b && pc <= 0x66))
					if intSel || fpSel {
						if p.fusedSelect == nil {
							p.fusedSelect = map[uint64]bool{}
						}
						p.fusedSelect[opKey(bi, oi)] = true
						p.foldedOp[cond] = true
						if pc >= 0x46 && pc <= 0x5a && pc != 0x50 && len(prev.Args) == 2 {
							a, b := prev.Args[0], prev.Args[1]
							if p.isConst[b] && p.canFoldConstIntoOp(pc, true, p.constVal[b]) {
								constFoldedUses[b]++
							} else if p.isConst[a] && p.canFoldConstIntoOp(pc, false, p.constVal[a]) {
								constFoldedUses[a]++
							}
						}
					}
				}
			}

			// ARM64 MADD / MSUB and shifted-operand ALU folding for single-use
			// immediately-preceding or same-block pure ops.
			if p.arch == "arm64" && len(op.Args) == 2 && len(op.Results) == 1 {
				if code == 0x6a || code == 0x6b || code == 0x7c || code == 0x7d {
					// Check MADD/MSUB: add(x, mul(a, b)), add(mul(a, b), x), sub(x, mul(a, b)).
					isSub := code == 0x6b || code == 0x7d
					mulOp := uint32(0x6c)
					if code >= 0x7c {
						mulOp = 0x7e
					}
					tryMadd := func(cand, acc ir.Value) bool {
						if p.foldedOp[cand] || p.uses[cand] != 1 || p.defBlock[cand] != int32(bi) || p.defOp[cand] < 0 {
							return false
						}
						mo := blk.Ops[p.defOp[cand]]
						if f.Sources[mo.Source].Wasm.Op != mulOp || len(mo.Args) != 2 {
							return false
						}
						// Do not fold mul-by-pow2 if we already turn it into a shift-add,
						// OR do fold generic mul(a, b) into madd/msub!
						if p.isConst[mo.Args[1]] && p.canFoldConstIntoOp(mulOp, true, p.constVal[mo.Args[1]]) {
							return false
						}
						if p.maddFolds == nil {
							p.maddFolds = map[uint64]directMaddFold{}
						}
						p.maddFolds[opKey(bi, oi)] = directMaddFold{
							active: true, isSub: isSub,
							mulA: mo.Args[0], mulB: mo.Args[1], acc: acc,
						}
						p.foldedOp[cand] = true
						return true
					}
					if tryMadd(op.Args[1], op.Args[0]) || (!isSub && tryMadd(op.Args[0], op.Args[1])) {
						continue
					}
				}

				// Check ARM64 BIC: and(a, xor(b, -1)) or and(xor(b, -1), a).
				if code == 0x71 || code == 0x83 {
					wide := code == 0x83
					tryNot := func(cand, other ir.Value) bool {
						if p.foldedOp[cand] || p.uses[cand] != 1 || p.defBlock[cand] != int32(bi) || p.defOp[cand] < 0 {
							return false
						}
						no := blk.Ops[p.defOp[cand]]
						nc := f.Sources[no.Source].Wasm.Op
						if (!wide && nc != 0x73) || (wide && nc != 0x85) || len(no.Args) != 2 {
							return false
						}
						isAllOnes := func(v ir.Value) bool {
							if !p.isConst[v] {
								return false
							}
							if wide {
								return p.constVal[v] == ^uint64(0)
							}
							return uint32(p.constVal[v]) == ^uint32(0)
						}
						var src ir.Value
						if isAllOnes(no.Args[1]) {
							src = no.Args[0]
							constFoldedUses[no.Args[1]]++
						} else if isAllOnes(no.Args[0]) {
							src = no.Args[1]
							constFoldedUses[no.Args[0]]++
						} else {
							return false
						}
						if p.bicFolds == nil {
							p.bicFolds = map[uint64]directBicFold{}
						}
						p.bicFolds[opKey(bi, oi)] = directBicFold{active: true, a: other, notB: src}
						p.foldedOp[cand] = true
						return true
					}
					if tryNot(op.Args[1], op.Args[0]) || tryNot(op.Args[0], op.Args[1]) {
						continue
					}
				}

				// Check ARM64 shifted operand: add/sub/and/or/xor with single-use
				// constant shl/shr_u/shr_s (and ror/rotl for bitwise logical ops!).
				if code == 0x6a || code == 0x6b || code == 0x71 || code == 0x72 || code == 0x73 ||
					code == 0x7c || code == 0x7d || code == 0x83 || code == 0x84 || code == 0x85 {
					wide := code >= 0x7c
					logical := code == 0x71 || code == 0x72 || code == 0x73 || code == 0x83 || code == 0x84 || code == 0x85
					commutative := code != 0x6b && code != 0x7d
					tryShift := func(cand ir.Value) (directShiftFold, bool) {
						if p.foldedOp[cand] || p.uses[cand] != 1 || p.defBlock[cand] != int32(bi) || p.defOp[cand] < 0 {
							return directShiftFold{}, false
						}
						so := blk.Ops[p.defOp[cand]]
						sc := f.Sources[so.Source].Wasm.Op
						if len(so.Args) != 2 || !p.isConst[so.Args[1]] {
							return directShiftFold{}, false
						}
						width := uint64(32)
						if wide {
							width = 64
						}
						amt := byte(p.constVal[so.Args[1]] & (width - 1))
						var shKind byte
						switch {
						case !wide && sc == 0x74, wide && sc == 0x86:
							shKind = 0 // LSL
						case !wide && sc == 0x76, wide && sc == 0x88:
							shKind = 1 // LSR
						case !wide && sc == 0x75, wide && sc == 0x87:
							shKind = 2 // ASR
						case logical && (!wide && sc == 0x78 || wide && sc == 0x8a):
							shKind = 3 // ROR
						case logical && (!wide && sc == 0x77 || wide && sc == 0x89):
							shKind = 3 // ROTL(k) == ROR(width - k)
							amt = byte((width - uint64(amt)) & (width - 1))
						default:
							return directShiftFold{}, false
						}
						if amt == 0 {
							return directShiftFold{}, false
						}
						return directShiftFold{active: true, shift: shKind, amount: amt, src: so.Args[0]}, true
					}
					if sf, ok := tryShift(op.Args[1]); ok && !p.isConst[op.Args[0]] {
						if p.shiftFolds == nil {
							p.shiftFolds = map[uint64]directShiftFold{}
						}
						p.shiftFolds[opKey(bi, oi)] = sf
						p.foldedOp[op.Args[1]] = true
						constFoldedUses[blk.Ops[p.defOp[op.Args[1]]].Args[1]]++
						continue
					}
					if commutative && !p.isConst[op.Args[1]] {
						if sf, ok := tryShift(op.Args[0]); ok {
							sf.swapped = true
							if p.shiftFolds == nil {
								p.shiftFolds = map[uint64]directShiftFold{}
							}
							p.shiftFolds[opKey(bi, oi)] = sf
							p.foldedOp[op.Args[0]] = true
							constFoldedUses[blk.Ops[p.defOp[op.Args[0]]].Args[1]]++
							continue
						}
					}
				}
			}

			// Constant-zero integer store on ARM64 uses wzr/xzr directly.
			if p.arch == "arm64" && code >= 0x36 && code <= 0x3e && code != 0x38 && code != 0x39 && len(op.Args) == 2 {
				v := op.Args[1]
				if p.isConst[v] && p.constVal[v] == 0 {
					constFoldedUses[v]++
				}
			}

			// Guarded memory scaled addressing: fold non-wrapping shl(idx, log2(size))
			// or mul(idx, size) directly into [x16, wIdx, uxtw #s] / [r10 + rIdx*size],
			// including optional +smallOff (e.g. (x & 2047)*8 + 1 for unaligned access).
			if p.guardedMemory && (code == 0x74 || code == 0x6c) && len(op.Args) == 2 && len(op.Results) == 1 &&
				!p.foldedOp[op.Results[0]] && p.isConst[op.Args[1]] {
				addr := op.Results[0]
				var shift byte
				cVal := uint64(uint32(p.constVal[op.Args[1]]))
				if code == 0x74 && cVal >= 1 && cVal <= 3 {
					shift = byte(cVal)
				} else if code == 0x6c && (cVal == 2 || cVal == 4 || cVal == 8) {
					shift = byte(bits.TrailingZeros64(cVal))
				}
				if shift != 0 && p.uses[addr] > 0 {
					size := uint32(1) << shift
					if p.isBoundedShiftIdx(op.Args[0], shift, 0) {
						var matchOps []int
						for uoi := oi + 1; uoi < len(blk.Ops); uoi++ {
							uop := blk.Ops[uoi]
							uw := f.Sources[uop.Source].Wasm
							if uw.Op >= 0x28 && uw.Op <= 0x3e && uw.MemoryOffset() == 0 && len(uop.Args) >= 1 && uop.Args[0] == addr {
								if len(uop.Args) == 2 && uop.Args[1] == addr {
									break
								}
								if _, usz := memoryAccess(uw.Op); usz == size {
									matchOps = append(matchOps, uoi)
								}
							}
						}
						if uint32(len(matchOps)) == p.uses[addr] {
							if p.memScaleFolds == nil {
								p.memScaleFolds = map[uint64]directMemScaleFold{}
							}
							for _, uoi := range matchOps {
								p.memScaleFolds[opKey(bi, uoi)] = directMemScaleFold{active: true, idx: op.Args[0], shift: shift}
							}
							p.foldedOp[addr] = true
							constFoldedUses[op.Args[1]]++
							continue
						}
					}
					// Also check single-use add(addr, smallConst) feeding memory accesses of width == size.
					if p.uses[addr] == 1 && oi+1 < len(blk.Ops) {
						nextOp := blk.Ops[oi+1]
						nw := f.Sources[nextOp.Source].Wasm
						if nw.Op == 0x6a && len(nextOp.Args) == 2 && len(nextOp.Results) == 1 && !p.foldedOp[nextOp.Results[0]] {
							var cArg ir.Value
							var hasC bool
							if nextOp.Args[0] == addr && p.isConst[nextOp.Args[1]] {
								cArg, hasC = nextOp.Args[1], true
							} else if nextOp.Args[1] == addr && p.isConst[nextOp.Args[0]] {
								cArg, hasC = nextOp.Args[0], true
							}
							if hasC {
								extraOff := uint64(uint32(p.constVal[cArg]))
								addRes := nextOp.Results[0]
								if extraOff > 0 && extraOff < 4096 && p.uses[addRes] > 0 && p.isBoundedShiftIdx(op.Args[0], shift, extraOff) {
									var matchOps []int
									for uoi := oi + 2; uoi < len(blk.Ops); uoi++ {
										uop := blk.Ops[uoi]
										uw := f.Sources[uop.Source].Wasm
										if uw.Op >= 0x28 && uw.Op <= 0x3e && uw.MemoryOffset()+extraOff < 4096 && len(uop.Args) >= 1 && uop.Args[0] == addRes {
											if len(uop.Args) == 2 && uop.Args[1] == addRes {
												break
											}
											if _, usz := memoryAccess(uw.Op); usz == size {
												matchOps = append(matchOps, uoi)
											}
										}
									}
									if uint32(len(matchOps)) == p.uses[addRes] {
										if p.memScaleFolds == nil {
											p.memScaleFolds = map[uint64]directMemScaleFold{}
										}
										for _, uoi := range matchOps {
											p.memScaleFolds[opKey(bi, uoi)] = directMemScaleFold{active: true, idx: op.Args[0], shift: shift, extraOff: extraOff}
										}
										p.foldedOp[addr] = true
										p.foldedOp[addRes] = true
										constFoldedUses[op.Args[1]]++
										constFoldedUses[cArg]++
										continue
									}
								}
							}
						}
					}
				}
			}

			// Track foldable immediate constant uses on binary integer ops.
			if len(op.Args) == 2 && (code >= 0x46 && code <= 0x5a && code != 0x50 || code >= 0x6a && code <= 0x8a) {
				a, b := op.Args[0], op.Args[1]
				if p.isConst[b] && p.canFoldConstIntoOp(code, true, p.constVal[b]) {
					constFoldedUses[b]++
				} else if p.isConst[a] && p.canFoldConstIntoOp(code, false, p.constVal[a]) {
					constFoldedUses[a]++
				}
			}
		}

		// Detect sibling guarded memory accesses sharing an address base with
		// aligned non-zero offsets on ARM64 (enables peepholeARM64 x9 CSE).
		if p.arch == "arm64" && p.guardedMemory {
			baseCount := map[ir.Value]int{}
			for _, op := range blk.Ops {
				w := f.Sources[op.Source].Wasm
				if w.Op >= 0x28 && w.Op <= 0x3e && len(op.Args) >= 1 {
					off := w.MemoryOffset()
					_, sz := memoryAccess(w.Op)
					if off != 0 && off <= nativeabi.GuardedMemoryMaxOffset && off%uint64(sz) == 0 && off/uint64(sz) < 4096 {
						baseCount[op.Args[0]]++
					}
				}
			}
			for oi, op := range blk.Ops {
				w := f.Sources[op.Source].Wasm
				if w.Op >= 0x28 && w.Op <= 0x3e && len(op.Args) >= 1 && baseCount[op.Args[0]] >= 2 {
					if p.siblingMemBase == nil {
						p.siblingMemBase = map[uint64]bool{}
					}
					p.siblingMemBase[opKey(bi, oi)] = true
				}
			}
		}
	}

	// Mark any pure dead op (zero uses, zero effects — e.g. chained adds
	// left behind after unroll folding) as folded so it emits zero instructions.
	for _, blkID := range p.rpo {
		blk := &f.Blocks[blkID]
		for oi := len(blk.Ops) - 1; oi >= 0; oi-- {
			op := blk.Ops[oi]
			if len(op.Results) == 1 && !p.foldedOp[op.Results[0]] && p.uses[op.Results[0]] == 0 && f.Sources[op.Source].Effects == 0 {
				p.foldedOp[op.Results[0]] = true
				for _, a := range op.Args {
					if p.uses[a] > 0 {
						p.uses[a]--
					}
				}
			}
		}
	}

	// Any integer constant whose EVERY use is folded does not need a register!
	for v := ir.Value(0); int(v) < len(f.Values); v++ {
		if !p.isConst[v] {
			continue
		}
		if p.uses[v] == 0 || constFoldedUses[v] >= p.uses[v] {
			p.foldedOp[v] = true
			p.locs[v] = valLoc{
				kind:     locConst,
				isWide:   f.Values[v] == wasm.I64,
				constVal: p.constVal[v],
			}
		}
	}
}

func (p *directIRPlan) isBoundedShiftOp(v ir.Value, shift byte, maxVal uint64) bool {
	if p.isConst[v] {
		return uint64(uint32(p.constVal[v])) <= maxVal
	}
	db, dop := p.defBlock[v], p.defOp[v]
	if db < 0 || dop < 0 {
		return false
	}
	def := p.f.Blocks[db].Ops[dop]
	w := p.f.Sources[def.Source].Wasm
	switch w.Op {
	case 0x71: // i32.and
		if len(def.Args) == 2 {
			if p.isConst[def.Args[1]] && uint64(uint32(p.constVal[def.Args[1]])) <= maxVal {
				return true
			}
			if p.isConst[def.Args[0]] && uint64(uint32(p.constVal[def.Args[0]])) <= maxVal {
				return true
			}
		}
	case 0x76: // i32.shr_u
		if len(def.Args) == 2 && p.isConst[def.Args[1]] && (p.constVal[def.Args[1]]&31) >= uint64(shift) {
			maxShifted := uint64(0xffffffff) >> (p.constVal[def.Args[1]] & 31)
			return maxShifted <= maxVal
		}
	case 0x2d: // i32.load8_u
		return uint64(0xff) <= maxVal
	case 0x2f: // i32.load16_u
		return uint64(0xffff) <= maxVal
	}
	return false
}

func (p *directIRPlan) isBoundedShiftIdx(v ir.Value, shift byte, extraOff uint64) bool {
	if extraOff > 0xffffffff {
		return false
	}
	maxVal := (uint64(0xffffffff) - extraOff) >> shift
	if p.isBoundedShiftOp(v, shift, maxVal) {
		return true
	}
	db, dop := p.defBlock[v], p.defOp[v]
	if db < 0 || dop >= 0 {
		return false
	}
	// Block param: bounded iff every non-self incoming edge arg is bounded.
	paramIdx := -1
	for pi, pv := range p.f.Blocks[db].Params {
		if pv == v {
			paramIdx = pi
			break
		}
	}
	if paramIdx < 0 {
		return false
	}
	any := false
	for _, blkID := range p.rpo {
		for _, e := range p.f.Blocks[blkID].Term.Edges {
			if int32(e.Target) != db || paramIdx >= len(e.Args) {
				continue
			}
			arg := e.Args[paramIdx]
			if arg == v {
				continue
			}
			if !p.isBoundedShiftOp(arg, shift, maxVal) {
				return false
			}
			any = true
		}
	}
	return any
}

func (p *directIRPlan) buildIntervals(callPositions []int, maxBackedgeEnd []int) []directInterval {
	f := p.f
	nVals := len(f.Values)
	first := make([]int, nVals)
	last := make([]int, nVals)
	priority := make([]uint64, nVals)
	hint := make([]byte, nVals)
	for i := range first {
		first[i] = -1
		last[i] = -1
	}

	touch := func(v ir.Value, pos int, w uint64) {
		if int(v) >= nVals || p.foldedOp[v] {
			return
		}
		if first[v] < 0 || pos < first[v] {
			first[v] = pos
		}
		if pos > last[v] {
			last[v] = pos
		}
		priority[v] += w
	}

	// Assign ABI param registers for DirectCallEntry so Block 0 local.get seeds
	// coalesce directly onto their incoming argument register!
	p.paramRegs = make([]valLoc, len(f.Signature.Params))
	intArgRegs := directIRIntArgRegs(p.arch)
	fpArgRegs := directIRFPArgRegs(p.arch)
	iArg, fArg := 0, 0
	for i, typ := range f.Signature.Params {
		if typ == wasm.F32 || typ == wasm.F64 {
			if fArg < len(fpArgRegs) {
				p.paramRegs[i] = valLoc{kind: locReg, isFloat: true, isWide: typ == wasm.F64, reg: fpArgRegs[fArg]}
				fArg++
			}
		} else {
			if iArg < len(intArgRegs) {
				p.paramRegs[i] = valLoc{kind: locReg, isWide: typ == wasm.I64, reg: intArgRegs[iArg]}
				iArg++
			}
		}
	}

	intRetRegs := directIRIntRetRegs(p.arch)
	fpRetRegs := directIRFPRetRegs(p.arch)

	for _, blkID := range p.rpo {
		bi := int(blkID)
		blk := &f.Blocks[bi]
		w := uint64(1) << (uint(p.blockDepth[bi]) * 3)
		pos := p.blockStart[bi]
		for _, v := range blk.Params {
			touch(v, pos, w)
		}
		pos++
		for oi, op := range blk.Ops {
			srcW := f.Sources[op.Source].Wasm
			if len(op.Results) == 1 && p.foldedOp[op.Results[0]] {
				// Folded op's operands are actually read at its consumer (later in
				// the same block); touch them at both op pos and blockEnd conservatively
				// or at consumer below. Touching at op pos ensures def <= use.
				for _, a := range op.Args {
					touch(a, pos, w)
				}
				pos++
				continue
			}
			// If this op consumes a folded op (madd/bic/shift/memScale/select),
			// also touch the folded op's operands at this consumer position!
			if mf, ok := p.maddFolds[opKey(bi, oi)]; ok && mf.active {
				touch(mf.mulA, pos, w)
				touch(mf.mulB, pos, w)
				touch(mf.acc, pos, w)
			} else if bf, ok := p.bicFolds[opKey(bi, oi)]; ok && bf.active {
				touch(bf.a, pos, w)
				touch(bf.notB, pos, w)
			} else if sf, ok := p.shiftFolds[opKey(bi, oi)]; ok && sf.active {
				if sf.swapped {
					touch(op.Args[1], pos, w)
				} else {
					touch(op.Args[0], pos, w)
				}
				touch(sf.src, pos, w)
			} else if ms, ok := p.memScaleFolds[opKey(bi, oi)]; ok && ms.active {
				touch(ms.idx, pos, w)
				if len(op.Args) > 1 {
					touch(op.Args[1], pos, w)
				}
			} else {
				for _, a := range op.Args {
					touch(a, pos, w)
				}
				if p.fusedSelect[opKey(bi, oi)] {
					prev := blk.Ops[oi-1]
					for _, a := range prev.Args {
						touch(a, pos, w)
					}
				}
			}
			for _, r := range op.Results {
				touch(r, pos, w)
				// Hint Block 0 param seed local.get to incoming ABI register.
				if bi == 0 && srcW.Op == 0x20 && int(srcW.A) < len(p.paramRegs) && p.paramRegs[srcW.A].kind == locReg {
					hint[r] = p.paramRegs[srcW.A].reg + 1
				}
			}
			pos++
		}
		termPos := p.blockEnd[bi]
		if p.fusedIfCond[bi] {
			prev := blk.Ops[len(blk.Ops)-1]
			for _, a := range prev.Args {
				touch(a, termPos, w)
			}
		} else {
			for _, a := range blk.Term.Args {
				touch(a, termPos, w)
			}
		}
		if blk.Term.Kind == ir.Return {
			iR, fR := 0, 0
			for _, a := range blk.Term.Args {
				if p.foldedOp[a] {
					continue
				}
				t := f.Values[a]
				if t == wasm.F32 || t == wasm.F64 {
					if fR < len(fpRetRegs) && hint[a] == 0 {
						hint[a] = fpRetRegs[fR] + 1
					}
					fR++
				} else {
					if iR < len(intRetRegs) && hint[a] == 0 {
						hint[a] = intRetRegs[iR] + 1
					}
					iR++
				}
			}
		}
		for _, e := range blk.Term.Edges {
			for _, a := range e.Args {
				touch(a, termPos, w)
			}
		}
	}

	// Backward SSA liveness for exact cross-block live ranges (bounded cleanly).
	nBlocks := len(f.Blocks)
	if nVals > 0 && nVals <= 4096 && nBlocks <= 1024 {
		words := (nVals + 63) / 64
		liveIn := make([]uint64, nBlocks*words)
		liveOut := make([]uint64, nBlocks*words)
		useBlk := make([]uint64, nBlocks*words)
		defBlk := make([]uint64, nBlocks*words)
		setBit := func(bs []uint64, v ir.Value) {
			if int(v) < nVals && !p.foldedOp[v] {
				bs[int(v)/64] |= uint64(1) << (uint(v) & 63)
			}
		}
		for _, blkID := range p.rpo {
			bi := int(blkID)
			blk := &f.Blocks[bi]
			u := useBlk[bi*words : (bi+1)*words]
			d := defBlk[bi*words : (bi+1)*words]
			for _, v := range blk.Params {
				setBit(d, v)
			}
			for _, op := range blk.Ops {
				for _, a := range op.Args {
					if int(a) < nVals && !p.foldedOp[a] && d[int(a)/64]&(uint64(1)<<(uint(a)&63)) == 0 {
						setBit(u, a)
					}
				}
				for _, r := range op.Results {
					setBit(d, r)
				}
			}
			for _, a := range blk.Term.Args {
				if int(a) < nVals && !p.foldedOp[a] && d[int(a)/64]&(uint64(1)<<(uint(a)&63)) == 0 {
					setBit(u, a)
				}
			}
			for _, e := range blk.Term.Edges {
				for _, a := range e.Args {
					if int(a) < nVals && !p.foldedOp[a] && d[int(a)/64]&(uint64(1)<<(uint(a)&63)) == 0 {
						setBit(u, a)
					}
				}
			}
			copy(liveIn[bi*words:(bi+1)*words], u)
		}
		for iter := 0; iter < 64; iter++ {
			changed := false
			for ri := len(p.rpo) - 1; ri >= 0; ri-- {
				bi := int(p.rpo[ri])
				out := liveOut[bi*words : (bi+1)*words]
				clear(out)
				for _, e := range f.Blocks[bi].Term.Edges {
					ti := int(e.Target)
					tin := liveIn[ti*words : (ti+1)*words]
					tdef := defBlk[ti*words : (ti+1)*words]
					// Target's Params are defined on entry, so exclude them from predecessor liveOut.
					// Other liveIn of target must survive out of bi!
					_ = tdef
					for w := 0; w < words; w++ {
						out[w] |= tin[w]
					}
				}
				in := liveIn[bi*words : (bi+1)*words]
				u := useBlk[bi*words : (bi+1)*words]
				d := defBlk[bi*words : (bi+1)*words]
				for w := 0; w < words; w++ {
					next := u[w] | (out[w] &^ d[w])
					if next != in[w] {
						in[w] = next
						changed = true
					}
				}
			}
			if !changed {
				break
			}
		}
		// Extend intervals across every block where v is liveIn or liveOut:
		// ONLY liveIn extends first[v] back to bStart; liveOut extends last[v]
		// to bEnd without pulling first[v] before v's actual definition!
		for _, blkID := range p.rpo {
			bi := int(blkID)
			in := liveIn[bi*words : (bi+1)*words]
			out := liveOut[bi*words : (bi+1)*words]
			bStart, bEnd := p.blockStart[bi], p.blockEnd[bi]
			for w := 0; w < words; w++ {
				for mask := in[w]; mask != 0; {
					tz := bits.TrailingZeros64(mask)
					mask &= mask - 1
					v := w*64 + tz
					if first[v] < 0 || bStart < first[v] {
						first[v] = bStart
					}
					if bStart > last[v] {
						last[v] = bStart
					}
				}
				for mask := out[w]; mask != 0; {
					tz := bits.TrailingZeros64(mask)
					mask &= mask - 1
					v := w*64 + tz
					if first[v] < 0 {
						first[v] = bStart
					}
					if bEnd > last[v] {
						last[v] = bEnd
					}
				}
			}
		}
	} else {
		// Fast conservative loop-hole extension for very large functions.
		for _, blkID := range p.rpo {
			bi := int(blkID)
			if !p.isLoopHeader[bi] {
				continue
			}
			hStart, hEnd := p.blockStart[bi], maxBackedgeEnd[bi]
			for v := 0; v < nVals; v++ {
				if first[v] >= 0 && first[v] <= hStart && last[v] >= hStart && last[v] < hEnd {
					last[v] = hEnd
				}
			}
		}
	}

	// Build sorted intervals and detect call-crossing spans.
	intervals := make([]directInterval, 0, nVals)
	for v := 0; v < nVals; v++ {
		if first[v] < 0 || p.foldedOp[v] {
			continue
		}
		typ := f.Values[v]
		crosses := false
		if len(callPositions) != 0 {
			idx, _ := slices.BinarySearch(callPositions, first[v]+1)
			if idx < len(callPositions) && callPositions[idx] < last[v] {
				crosses = true
			}
		}
		intervals = append(intervals, directInterval{
			val:         ir.Value(v),
			start:       first[v],
			end:         last[v],
			priority:    priority[v],
			isFloat:     typ == wasm.F32 || typ == wasm.F64,
			isWide:      typ == wasm.I64 || typ == wasm.F64,
			crossesCall: crosses,
			hintReg:     hint[v],
		})
	}
	slices.SortFunc(intervals, func(a, b directInterval) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		if c := cmp.Compare(b.priority, a.priority); c != 0 {
			return c
		}
		return cmp.Compare(a.val, b.val)
	})
	return intervals
}

func directIRIntArgRegs(arch string) []byte {
	if arch == "arm64" {
		return []byte{1, 2, 3, 4, 5, 6, 7, 8}
	}
	return []byte{8, 9, 1, 2}
}

func directIRFPArgRegs(arch string) []byte {
	if arch == "arm64" {
		return []byte{0, 1, 2, 3, 4, 5, 6, 7}
	}
	return []byte{3, 4, 5, 6}
}

func directIRIntRetRegs(arch string) []byte {
	if arch == "arm64" {
		return []byte{1, 2, 3, 4, 5, 6, 7, 8}
	}
	return []byte{2, 1, 8, 9}
}

func directIRFPRetRegs(arch string) []byte {
	if arch == "arm64" {
		return []byte{0, 1, 2, 3, 4, 5, 6, 7}
	}
	return []byte{3, 4, 5, 6}
}

func (p *directIRPlan) allocatableIntPool(config Config) (callerSaved, calleeSaved []byte) {
	if p.arch == "arm64" {
		callerSaved = []byte{1, 2, 3, 4, 5, 6, 7, 8}
		if !p.hasTable {
			callerSaved = append(callerSaved, 13)
		}
		if !p.usesIndirect {
			callerSaved = append(callerSaved, 14)
		}
		callerSaved = append(callerSaved, 15)
		if !p.usesMemory && !config.PinMemoryBase {
			callerSaved = append(callerSaved, 16)
		}
		if !p.usesMemoryLength {
			callerSaved = append(callerSaved, 17)
		}
		if p.hasCalls || p.hasTailCall {
			// x27=callDepth, x28=callUsed reserved for quota tracking across calls.
			calleeSaved = []byte{19, 20, 21, 22, 23, 24, 25, 26}
		} else {
			calleeSaved = []byte{19, 20, 21, 22, 23, 24, 25, 26, 27, 28}
		}
		return callerSaved, calleeSaved
	}
	// amd64: r8, r9 (+ r10 if !usesMemory, + r11 if !usesMemoryLength);
	// callee-saved: rbx(3), r12..r15.
	callerSaved = []byte{8, 9}
	if !p.usesMemory {
		callerSaved = append(callerSaved, 10)
	}
	if !p.usesMemoryLength {
		callerSaved = append(callerSaved, 11)
	}
	calleeSaved = []byte{3, 12, 13, 14, 15}
	return callerSaved, calleeSaved
}

func (p *directIRPlan) allocatableFPPool() (callerSaved, calleeSaved []byte) {
	if p.arch == "arm64" {
		// v0..v7 reserved for scratch (v0..v2) and FP call args/results (v0..v7).
		callerSaved = []byte{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}
		calleeSaved = []byte{8, 9, 10, 11, 12, 13, 14, 15}
		return callerSaved, calleeSaved
	}
	// amd64: xmm3..xmm15 are all caller-saved on System V ABI.
	return []byte{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, nil
}

type linearScanPool struct {
	callerSaved []byte
	calleeSaved []byte
	isFloat     bool
	active      []directInterval
	activeReg   []byte
	usedReg     [32]bool
	usedEver    [32]bool
	usedCS      [32]bool
	spillActive []directInterval
	spillSlot   []uint32
	freeSpills  []uint32
	nextSpill   uint32
}

func (s *linearScanPool) expire(pos int) {
	out := 0
	for i := 0; i < len(s.active); i++ {
		if s.active[i].end <= pos && s.active[i].start < pos {
			s.usedReg[s.activeReg[i]] = false
			continue
		}
		s.active[out] = s.active[i]
		s.activeReg[out] = s.activeReg[i]
		out++
	}
	s.active = s.active[:out]
	s.activeReg = s.activeReg[:out]

	sout := 0
	for i := 0; i < len(s.spillActive); i++ {
		if s.spillActive[i].end <= pos && s.spillActive[i].start < pos {
			s.freeSpills = append(s.freeSpills, s.spillSlot[i])
			continue
		}
		s.spillActive[sout] = s.spillActive[i]
		s.spillSlot[sout] = s.spillSlot[i]
		sout++
	}
	s.spillActive = s.spillActive[:sout]
	s.spillSlot = s.spillSlot[:sout]
}

func (s *linearScanPool) allocSpill(iv directInterval) uint32 {
	var slot uint32
	if n := len(s.freeSpills); n > 0 {
		slot = s.freeSpills[n-1]
		s.freeSpills = s.freeSpills[:n-1]
	} else {
		slot = s.nextSpill
		s.nextSpill++
	}
	s.spillActive = append(s.spillActive, iv)
	s.spillSlot = append(s.spillSlot, slot)
	return slot
}

func (s *linearScanPool) isCS(reg byte) bool {
	for _, r := range s.calleeSaved {
		if r == reg {
			return true
		}
	}
	return false
}

func (s *linearScanPool) alloc(iv directInterval, locs []valLoc) {
	s.expire(iv.start)

	// Allowed pool: call-crossing values MUST live in callee-saved regs (or spill).
	// Non-call-crossing values prefer caller-saved regs first (zero prologue cost),
	// then callee-saved regs.
	pickFree := func(pool []byte) (byte, bool) {
		if iv.hintReg != 0 {
			h := iv.hintReg - 1
			for _, r := range pool {
				if r == h && !s.usedReg[r] {
					return r, true
				}
			}
		}
		for _, r := range pool {
			if !s.usedReg[r] {
				return r, true
			}
		}
		return 0, false
	}

	var reg byte
	var ok bool
	if iv.crossesCall {
		reg, ok = pickFree(s.calleeSaved)
	} else {
		// If a loop backedge or phi hints an already-saved callee-saved reg
		// (zero extra prologue cost!) that is currently free, take it directly
		// to eliminate backedge moves!
		if iv.hintReg != 0 {
			h := iv.hintReg - 1
			if !s.usedReg[h] && s.usedCS[h] {
				reg, ok = h, true
			}
		}
		if !ok {
			reg, ok = pickFree(s.callerSaved)
		}
		if !ok {
			reg, ok = pickFree(s.calleeSaved)
		}
	}
	if ok {
		s.usedReg[reg] = true
		s.usedEver[reg] = true
		if s.isCS(reg) {
			s.usedCS[reg] = true
		}
		s.active = append(s.active, iv)
		s.activeReg = append(s.activeReg, reg)
		locs[iv.val] = valLoc{kind: locReg, isFloat: iv.isFloat, isWide: iv.isWide, reg: reg}
		return
	}

	// No free register in allowed pool: try evicting a lower-priority (or
	// furthest-ending) active interval in the allowed pool.
	victim := -1
	for i, a := range s.active {
		if iv.crossesCall && !s.isCS(s.activeReg[i]) {
			continue
		}
		if a.priority > iv.priority {
			continue
		}
		if a.priority == iv.priority && a.end <= iv.end {
			continue
		}
		if victim < 0 || a.priority < s.active[victim].priority ||
			(a.priority == s.active[victim].priority && a.end > s.active[victim].end) {
			victim = i
		}
	}
	if victim >= 0 {
		vIv := s.active[victim]
		vReg := s.activeReg[victim]
		slot := s.allocSpill(vIv)
		locs[vIv.val] = valLoc{kind: locSpill, isFloat: vIv.isFloat, isWide: vIv.isWide, spillOff: slot * 8}
		s.active[victim] = iv
		if s.isCS(vReg) {
			s.usedCS[vReg] = true
		}
		locs[iv.val] = valLoc{kind: locReg, isFloat: iv.isFloat, isWide: iv.isWide, reg: vReg}
		return
	}

	slot := s.allocSpill(iv)
	locs[iv.val] = valLoc{kind: locSpill, isFloat: iv.isFloat, isWide: iv.isWide, spillOff: slot * 8}
}

func (p *directIRPlan) allocateRegisters(intervals []directInterval, config Config) {
	intCaller, intCallee := p.allocatableIntPool(config)
	fpCaller, fpCallee := p.allocatableFPPool()

	// Pre-populate phi-coalescing hints: when an edge passes arg A to param P,
	// we propagate P's assigned register as hint for A (and vice versa when A
	// starts earlier).
	intPool := linearScanPool{callerSaved: intCaller, calleeSaved: intCallee}
	fpPool := linearScanPool{callerSaved: fpCaller, calleeSaved: fpCallee, isFloat: true}

	// Map SSA values to phi coalescing peers:
	// 1. Backedge args (arg -> header param) have highest priority and override
	//    one-shot Return hints so loop updates coalesce into header params
	//    (zero backedge moves, single conditional branch!).
	// 2. Block params inherit their dominating pre-header edge arg if no other hint.
	backPeer := make([]ir.Value, len(p.f.Values))
	paramPeer := make([]ir.Value, len(p.f.Values))
	for i := range paramPeer {
		backPeer[i] = ^ir.Value(0)
		paramPeer[i] = ^ir.Value(0)
	}
	for _, blkID := range p.rpo {
		bi := int(blkID)
		blk := &p.f.Blocks[bi]
		rpoBi := p.rpoIndex[bi]
		for _, e := range blk.Term.Edges {
			ti := int(e.Target)
			isBack := p.rpoIndex[ti] >= 0 && p.rpoIndex[ti] <= rpoBi
			params := p.f.Blocks[ti].Params
			for i, param := range params {
				if i >= len(e.Args) {
					continue
				}
				arg := e.Args[i]
				if arg == param {
					continue
				}
				if isBack {
					// Header param starts BEFORE backedge arg, so when linear scan
					// reaches arg, p.locs[param] is already assigned!
					backPeer[arg] = param
				} else if paramPeer[param] == ^ir.Value(0) {
					paramPeer[param] = arg
				}
			}
		}
	}

	// Propagate backedge peer one hop through forward diamond merges inside loops
	// (e.g. arm0/arm1 -> merge(p_m) -> header(p_h)) so both diamond arms write
	// directly into the loop header register with zero merge moves!
	for _, blkID := range p.rpo {
		bi := int(blkID)
		rpoBi := p.rpoIndex[bi]
		for _, e := range p.f.Blocks[bi].Term.Edges {
			ti := int(e.Target)
			if p.rpoIndex[ti] <= rpoBi {
				continue
			}
			params := p.f.Blocks[ti].Params
			for i, param := range params {
				if i >= len(e.Args) || backPeer[param] == ^ir.Value(0) {
					continue
				}
				arg := e.Args[i]
				if arg != param && backPeer[arg] == ^ir.Value(0) {
					backPeer[arg] = backPeer[param]
				}
			}
		}
	}

	for i := range intervals {
		iv := intervals[i]
		if peer := backPeer[iv.val]; peer != ^ir.Value(0) && int(peer) < len(p.locs) && p.locs[peer].kind == locReg {
			iv.hintReg = p.locs[peer].reg + 1
		} else if iv.hintReg == 0 {
			if peer := paramPeer[iv.val]; peer != ^ir.Value(0) && int(peer) < len(p.locs) && p.locs[peer].kind == locReg {
				iv.hintReg = p.locs[peer].reg + 1
			}
		}
		if iv.isFloat {
			fpPool.alloc(iv, p.locs)
		} else {
			intPool.alloc(iv, p.locs)
		}
	}

	// Pin loop-invariant metadata, global cell pointers, and large/FP constants
	// into completely unused registers (zero spills, zero conflict with intervals!).
	p.pinLoopInvariants(&intPool, &fpPool, config)

	// Compact spill offsets: integer spills occupy [0 .. intSpills*8),
	// float spills occupy [intSpills*8 .. (intSpills+fpSpills)*8).
	intSpillBytes := intPool.nextSpill * 8
	for v := range p.locs {
		if p.locs[v].kind == locSpill && p.locs[v].isFloat {
			p.locs[v].spillOff += intSpillBytes
		}
	}
	p.spillBytes = ((intSpillBytes + fpPool.nextSpill*8 + 15) / 16) * 16

	if p.hasLocalFallback {
		p.localBytesOff = p.spillBytes
		p.localBytes = ((uint32(len(p.f.Locals))*8 + 15) / 16) * 16
	}

	for _, r := range intCallee {
		if intPool.usedCS[r] {
			p.savedGPRs = append(p.savedGPRs, r)
		}
	}
	for _, r := range fpCallee {
		if fpPool.usedCS[r] {
			p.savedFPRs = append(p.savedFPRs, r)
		}
	}

	p.gprSaveOff = p.spillBytes + p.localBytes
	if p.hasCalls {
		p.usedSaveOff = p.gprSaveOff
		p.gprSaveOff += 16
	}
	gprSaveCount := len(p.savedGPRs)
	if p.arch == "arm64" && p.hasCalls {
		gprSaveCount++ // save x30 (LR) at [sp + gprSaveOff]
	}
	p.gprSaveBytes = uint32(((gprSaveCount + 1) / 2) * 16)
	p.fprSaveOff = p.gprSaveOff + p.gprSaveBytes
	p.fprSaveBytes = uint32(len(p.savedFPRs)) * 16
	p.totalStack = p.fprSaveOff + p.fprSaveBytes
	if p.arch == "amd64" {
		// On AMD64, `call` pushes an 8-byte return address; ensure (totalStack + 8)
		// is 16-byte aligned before any nested `call` (so totalStack % 16 == 8
		// when totalStack > 0 || hasCalls!).
		if p.totalStack != 0 || p.hasCalls {
			if p.totalStack%16 == 0 {
				p.totalStack += 8
			}
		}
	}
}

func (p *directIRPlan) pinLoopInvariants(intPool, fpPool *linearScanPool, config Config) {
	f := p.f
	hasLoop := false
	hasLoopCall := false
	hasLoopIndirect := false
	for _, blkID := range p.rpo {
		bi := int(blkID)
		if p.blockDepth[bi] == 0 {
			continue
		}
		hasLoop = true
		for _, op := range f.Blocks[bi].Ops {
			code := f.Sources[op.Source].Wasm.Op
			if code == 0x10 {
				hasLoopCall = true
			} else if code == 0x11 {
				hasLoopCall = true
				hasLoopIndirect = true
			}
		}
	}
	if !hasLoop {
		return
	}

	needCS := p.hasCalls
	countFreeIntCS := func() int {
		n := 0
		for _, r := range intPool.calleeSaved {
			if !intPool.usedEver[r] {
				n++
			}
		}
		return n
	}
	allocPinInt := func(mustCS, allowCS bool) (byte, bool) {
		if !mustCS {
			for _, r := range intPool.callerSaved {
				if !intPool.usedEver[r] {
					intPool.usedEver[r] = true
					return r, true
				}
			}
		}
		if mustCS || allowCS {
			for _, r := range intPool.calleeSaved {
				if !intPool.usedEver[r] {
					intPool.usedEver[r] = true
					intPool.usedCS[r] = true
					return r, true
				}
			}
		}
		return 0, false
	}
	allocPinFP := func(mustCS, allowCS bool) (byte, bool) {
		if !mustCS {
			for _, r := range fpPool.callerSaved {
				if !fpPool.usedEver[r] {
					fpPool.usedEver[r] = true
					return r, true
				}
			}
		}
		if mustCS || allowCS {
			for _, r := range fpPool.calleeSaved {
				if !fpPool.usedEver[r] {
					fpPool.usedEver[r] = true
					fpPool.usedCS[r] = true
					return r, true
				}
			}
		}
		return 0, false
	}

	// 1. ARM64 loop indirect-call metadata pinning (tableLen, tableBase,
	//    RuntimeData[first], SharedDirectDispatch base, and optionally RuntimeData+first*8).
	if p.arch == "arm64" && p.usesIndirect && hasLoopIndirect && countFreeIntCS() >= 4 {
		p.pinTableLen, _ = allocPinInt(true, true)
		p.pinTableBase, _ = allocPinInt(true, true)
		p.pinRTFirst, _ = allocPinInt(true, true)
		p.pinDispatch, _ = allocPinInt(true, true)
		p.pinIndirectReady = true
		if !config.DirectIRContiguousFuncIDs && countFreeIntCS() >= 1 {
			p.pinRTBase, _ = allocPinInt(true, true)
			p.pinRTBaseReady = true
		}
	}

	// 2. ARM64 loop call quota limits pinning (ResultLo=maxDepth, ResultHi=maxSlotsBytes).
	//    Skip if every loop call has its leaf quota prechecked by selectUnmeteredEntry.
	needsLoopQuotaCheck := false
	if p.arch == "arm64" && p.hasCalls && hasLoopCall {
		if !config.DirectIRLeafQuotaPrechecked {
			needsLoopQuotaCheck = true
		} else {
			for _, blkID := range p.rpo {
				bi := int(blkID)
				if p.blockDepth[bi] == 0 {
					continue
				}
				for _, op := range f.Blocks[bi].Ops {
					ws := f.Sources[op.Source].Wasm
					if ws.Op == 0x10 && !config.DirectIRCallees[ws.A].IsLeaf {
						needsLoopQuotaCheck = true
					} else if ws.Op == 0x11 && (int(ws.A) >= len(config.DirectIRIndirectAllLeaf) || !config.DirectIRIndirectAllLeaf[ws.A]) {
						needsLoopQuotaCheck = true
					}
				}
			}
		}
	}
	if needsLoopQuotaCheck && countFreeIntCS() >= 2 {
		p.pinMaxDepth, _ = allocPinInt(true, true)
		p.pinMaxSlots, _ = allocPinInt(true, true)
		p.pinLimitsReady = true
	}

	// 3. Pin loop-accessed globals (by value when safe, else by cell pointer).
	if p.usesGlobals {
		type globalStat struct {
			index   uint32
			weight  uint64
			inLoop  bool
			written bool
		}
		stats := map[uint32]*globalStat{}
		mutableCount := 0
		mutableSeen := map[uint32]bool{}
		for _, blkID := range p.rpo {
			bi := int(blkID)
			w := uint64(1) << (uint(p.blockDepth[bi]) * 3)
			for _, op := range f.Blocks[bi].Ops {
				ws := f.Sources[op.Source].Wasm
				if ws.Op != 0x23 && ws.Op != 0x24 {
					continue
				}
				idx := ws.A
				st := stats[idx]
				if st == nil {
					st = &globalStat{index: idx}
					stats[idx] = st
				}
				st.weight += w
				if p.blockDepth[bi] > 0 {
					st.inLoop = true
				}
				if ws.Op == 0x24 {
					st.written = true
				}
				if int(idx) < len(config.Globals) && config.Globals[idx].Mutable && !mutableSeen[idx] {
					mutableSeen[idx] = true
					mutableCount++
				}
			}
		}
		var list []*globalStat
		for _, st := range stats {
			if st.inLoop {
				list = append(list, st)
			}
		}
		slices.SortFunc(list, func(a, b *globalStat) int {
			if c := cmp.Compare(b.weight, a.weight); c != 0 {
				return c
			}
			return cmp.Compare(a.index, b.index)
		})
		for _, st := range list {
			_, typ, ok := directIRGlobalOffset(st.index, st.written, config)
			if !ok {
				continue
			}
			isFloat := typ == wasm.F32 || typ == wasm.F64
			wide := typ == wasm.I64 || typ == wasm.F64
			mutable := config.Globals[st.index].Mutable
			canValueCache := !mutable ||
				(!p.hasCalls && !p.hasTailCall && (!st.written || mutableCount == 1))
			if canValueCache {
				var reg byte
				var got bool
				if isFloat {
					reg, got = allocPinFP(needCS, true)
				} else {
					reg, got = allocPinInt(needCS, true)
				}
				if got {
					if p.pinGlobalVal == nil {
						p.pinGlobalVal = map[uint32]byte{}
					}
					p.pinGlobalVal[st.index] = reg
					flush := mutable && st.written
					p.pinnedGlobals = append(p.pinnedGlobals, directPinnedGlobal{
						index:   st.index,
						reg:     reg,
						byValue: true,
						mutable: flush,
						isFloat: isFloat,
						wide:    wide,
					})
					if flush {
						p.hasPinnedMutableGlobal = true
					}
					continue
				}
			}
			if reg, got := allocPinInt(needCS, true); got {
				if p.pinGlobalCell == nil {
					p.pinGlobalCell = map[uint32]byte{}
				}
				p.pinGlobalCell[st.index] = reg
				p.pinnedGlobals = append(p.pinnedGlobals, directPinnedGlobal{
					index:   st.index,
					reg:     reg,
					byValue: false,
					isFloat: isFloat,
					wide:    wide,
				})
			}
		}
	}

	// 3b. Zero-copy direct reads and in-place writes for value-cached globals
	//     (eliminates mov/fmov in and out of valReg on every loop iteration!).
	for _, pg := range p.pinnedGlobals {
		if !pg.byValue {
			continue
		}
		valLocReg := valLoc{kind: locReg, isFloat: pg.isFloat, isWide: pg.wide, reg: pg.reg}
		for _, blkID := range p.rpo {
			bi := int(blkID)
			blk := &f.Blocks[bi]
			for oi, op := range blk.Ops {
				ws := f.Sources[op.Source].Wasm
				if ws.Op == 0x23 && ws.A == pg.index && len(op.Results) == 1 {
					v := op.Results[0]
					if p.foldedOp[v] || p.locs[v].kind == locNone {
						continue
					}
					if !pg.mutable {
						p.foldedOp[v] = true
						p.locs[v] = valLocReg
						continue
					}
					// Check that every use of v occurs in this block strictly before
					// any global.set of pg.index.
					stop := len(blk.Ops)
					hasLaterSet := false
					for k := oi + 1; k < len(blk.Ops); k++ {
						kw := f.Sources[blk.Ops[k].Source].Wasm
						if kw.Op == 0x24 && kw.A == pg.index {
							stop = k
							hasLaterSet = true
							break
						}
					}
					seenUses := uint32(0)
					for k := oi + 1; k < stop; k++ {
						for _, a := range blk.Ops[k].Args {
							if a == v {
								seenUses++
							}
						}
					}
					if !hasLaterSet {
						for _, a := range blk.Term.Args {
							if a == v {
								seenUses++
							}
						}
						for _, e := range blk.Term.Edges {
							for _, a := range e.Args {
								if a == v {
									seenUses++
								}
							}
						}
					}
					if seenUses == p.uses[v] {
						p.foldedOp[v] = true
						p.locs[v] = valLocReg
					}
				} else if ws.Op == 0x24 && ws.A == pg.index && oi > 0 && len(op.Args) == 1 {
					src := op.Args[0]
					if p.foldedOp[src] || p.uses[src] != 1 || p.defBlock[src] != int32(bi) || int(p.defOp[src]) != oi-1 {
						continue
					}
					prevOp := blk.Ops[oi-1]
					pc := f.Sources[prevOp.Source].Wasm.Op
					// Pure non-trapping arithmetic/float/convert op immediately before global.set:
					// write directly into valReg!
					if !isDivRemOp(pc) && !(pc >= 0x28 && pc <= 0x3e) && !(pc >= 0xa8 && pc <= 0xb1) && pc != 0x10 && pc != 0x11 {
						p.locs[src] = valLocReg
					}
				}
			}
		}
	}

	// 4. Pin non-folded constants defined inside loops into spare unused registers
	//    so movz/movk/fmov never repeat on loop iterations.
	type constKey struct {
		isFloat bool
		isWide  bool
		bits    uint64
	}
	type constEntry struct {
		key    constKey
		weight uint64
		vals   []ir.Value
	}
	constMap := map[constKey]*constEntry{}
	for _, blkID := range p.rpo {
		bi := int(blkID)
		if p.blockDepth[bi] == 0 {
			continue
		}
		w := uint64(1) << (uint(p.blockDepth[bi]) * 3)
		for _, op := range f.Blocks[bi].Ops {
			if len(op.Results) != 1 {
				continue
			}
			v := op.Results[0]
			if p.foldedOp[v] || p.locs[v].kind == locNone || p.locs[v].kind == locConst {
				continue
			}
			ws := f.Sources[op.Source].Wasm
			var ck constKey
			switch ws.Op {
			case 0x41:
				ck = constKey{isFloat: false, isWide: false, bits: uint64(uint32(ws.Bits))}
			case 0x42:
				ck = constKey{isFloat: false, isWide: true, bits: ws.Bits}
			case 0x43:
				ck = constKey{isFloat: true, isWide: false, bits: uint64(uint32(ws.Bits))}
			case 0x44:
				ck = constKey{isFloat: true, isWide: true, bits: ws.Bits}
			default:
				continue
			}
			ce := constMap[ck]
			if ce == nil {
				ce = &constEntry{key: ck}
				constMap[ck] = ce
			}
			cost := uint64(1)
			if !ck.isFloat && ck.bits > 0xffff {
				cost = 3
			} else if ck.isFloat && ck.bits != 0 {
				if _, ok := floatImmediate(ck.bits, ck.isWide); !ok {
					cost = 4
				}
			}
			ce.weight += w * cost
			ce.vals = append(ce.vals, v)
		}
	}
	if len(constMap) != 0 {
		entries := make([]*constEntry, 0, len(constMap))
		for _, ce := range constMap {
			entries = append(entries, ce)
		}
		slices.SortFunc(entries, func(a, b *constEntry) int {
			if c := cmp.Compare(b.weight, a.weight); c != 0 {
				return c
			}
			if a.key.isFloat != b.key.isFloat {
				if a.key.isFloat {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.key.bits, b.key.bits)
		})
		for _, ce := range entries {
			var reg byte
			var got bool
			if ce.key.isFloat {
				reg, got = allocPinFP(needCS, true)
			} else {
				reg, got = allocPinInt(needCS, true)
			}
			if !got {
				continue
			}
			p.pinnedConsts = append(p.pinnedConsts, directPinnedConst{
				reg:     reg,
				bits:    ce.key.bits,
				isFloat: ce.key.isFloat,
				isWide:  ce.key.isWide,
			})
			for _, v := range ce.vals {
				p.foldedOp[v] = true
				p.locs[v] = valLoc{
					kind:    locReg,
					isFloat: ce.key.isFloat,
					isWide:  ce.key.isWide,
					reg:     reg,
				}
			}
		}
	}
}
