package opt

import (
	"math"
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/internal/engine/numeric"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type gvnKey struct {
	op    uint32
	extra uint32
	a0    ir.Value
	a1    ir.Value
	a2    ir.Value
}

type gvnEntry struct {
	val   ir.Value
	block ir.BlockID
}

type gvnUndo struct {
	key    gvnKey
	prev   gvnEntry
	hadOld bool
}

type localUndo struct {
	local  uint32
	prev   ir.Value
	hadOld bool
}

type defRecord struct {
	op uint32
	a0 ir.Value
	a1 ir.Value
}

type gvnState struct {
	f                *ir.Function
	info             ModuleInfo
	limits           Limits
	dom              *domTree
	repl             []ir.Value
	constKind        []byte // 0=none, 1=i32, 2=i64, 3=f32, 4=f64
	constVal         []uint64
	defs             []defRecord
	funcWritten      []bool
	singleBlockLocal []int32 // -1=unread, >=0=read only in that block after write, -2=multi-block/live-in
	immLocalVal      []ir.Value
	immLocalHas      []bool
	table            map[gvnKey]gvnEntry
	crossBlockReuses int
	changed          bool
}

func (s *gvnState) ensureValue(v ir.Value) {
	need := int(v) + 1
	for len(s.repl) < need {
		id := ir.Value(len(s.repl))
		s.repl = append(s.repl, id)
		s.constKind = append(s.constKind, 0)
		s.constVal = append(s.constVal, 0)
		s.defs = append(s.defs, defRecord{})
	}
}

func (s *gvnState) resolve(v ir.Value) ir.Value {
	cur := v
	for int(cur) < len(s.repl) && s.repl[cur] != cur {
		cur = s.repl[cur]
	}
	for int(v) < len(s.repl) && s.repl[v] != cur {
		next := s.repl[v]
		s.repl[v] = cur
		v = next
	}
	return cur
}

func (s *gvnState) setRepl(oldV, newV ir.Value) {
	s.ensureValue(oldV)
	s.ensureValue(newV)
	newV = s.resolve(newV)
	if oldV != newV {
		s.repl[oldV] = newV
		s.changed = true
	}
}

func (s *gvnState) emitConst(ops *[]ir.Operation, typ wasm.ValueType, val uint64, offset uint64) ir.Value {
	var op uint32
	var kind byte
	switch typ {
	case wasm.I32:
		op, kind = 0x41, 1
		val = uint64(uint32(val))
	case wasm.I64:
		op, kind = 0x42, 2
	case wasm.F32:
		op, kind = 0x43, 3
		val = uint64(uint32(val))
	case wasm.F64:
		op, kind = 0x44, 4
	default:
		return ^ir.Value(0)
	}
	v := newValue(s.f, typ)
	s.ensureValue(v)
	s.constKind[v] = kind
	s.constVal[v] = val
	srcIdx := addSource(s.f, ir.Source{
		Wasm:    module.Instr{Op: op, Bits: val, Offset: offset},
		Outputs: []wasm.ValueType{typ},
	})
	*ops = append(*ops, ir.Operation{Source: srcIdx, Results: []ir.Value{v}})
	return v
}

func isNumericEvalOp(op uint32) bool {
	return (op >= 0x45 && op <= 0xc4) || (op >= 0xfc0000 && op <= 0xfc0007)
}

func isCommutativeIntOp(op uint32) bool {
	switch op {
	case 0x46, 0x47, 0x51, 0x52, // i32/i64 eq, ne
		0x6a, 0x6c, 0x71, 0x72, 0x73, // i32 add, mul, and, or, xor
		0x7c, 0x7e, 0x83, 0x84, 0x85: // i64 add, mul, and, or, xor
		return true
	}
	return false
}

func invertIntCompare(op uint32) (uint32, bool) {
	switch op {
	case 0x46:
		return 0x47, true // eq <-> ne
	case 0x47:
		return 0x46, true
	case 0x48:
		return 0x4e, true // lt_s <-> ge_s
	case 0x49:
		return 0x4f, true // lt_u <-> ge_u
	case 0x4a:
		return 0x4c, true // gt_s <-> le_s
	case 0x4b:
		return 0x4d, true // gt_u <-> le_u
	case 0x4c:
		return 0x4a, true
	case 0x4d:
		return 0x4b, true
	case 0x4e:
		return 0x48, true
	case 0x4f:
		return 0x49, true
	case 0x51:
		return 0x52, true
	case 0x52:
		return 0x51, true
	case 0x53:
		return 0x59, true
	case 0x54:
		return 0x5a, true
	case 0x55:
		return 0x57, true
	case 0x56:
		return 0x58, true
	case 0x57:
		return 0x55, true
	case 0x58:
		return 0x56, true
	case 0x59:
		return 0x53, true
	case 0x5a:
		return 0x54, true
	}
	return 0, false
}

func isPowerOf2(v uint64) (uint64, bool) {
	if v == 0 || v&(v-1) != 0 {
		return 0, false
	}
	return uint64(bits.TrailingZeros64(v)), true
}

func gvnAndSimplify(f *ir.Function, dom *domTree, info ModuleInfo, limits Limits, b *budget) bool {
	if dom == nil {
		var ok bool
		dom, ok = buildDomTree(f, b)
		if !ok {
			return false
		}
	}
	if !b.charge(uint64(len(f.Values))*4 + uint64(len(f.Locals))*2) {
		return false
	}
	funcWritten := make([]bool, len(f.Locals))
	singleBlockLocal := make([]int32, len(f.Locals))
	for i := range singleBlockLocal {
		singleBlockLocal[i] = -1
	}
	writeStamp := make([]uint32, len(f.Locals))
	for bi := range f.Blocks {
		stamp := uint32(bi) + 1
		for _, op := range f.Blocks[bi].Ops {
			w := f.Sources[op.Source].Wasm
			if int(w.A) >= len(funcWritten) {
				continue
			}
			switch w.Op {
			case 0x20:
				if writeStamp[w.A] != stamp {
					singleBlockLocal[w.A] = -2
				} else if singleBlockLocal[w.A] == -1 {
					singleBlockLocal[w.A] = int32(bi)
				} else if singleBlockLocal[w.A] != int32(bi) {
					singleBlockLocal[w.A] = -2
				}
			case 0x21, 0x22:
				funcWritten[w.A] = true
				writeStamp[w.A] = stamp
			}
		}
	}

	s := gvnState{
		f:                f,
		info:             info,
		limits:           limits,
		dom:              dom,
		repl:             make([]ir.Value, len(f.Values)),
		constKind:        make([]byte, len(f.Values)),
		constVal:         make([]uint64, len(f.Values)),
		defs:             make([]defRecord, len(f.Values)),
		funcWritten:      funcWritten,
		singleBlockLocal: singleBlockLocal,
		immLocalVal:      make([]ir.Value, len(f.Locals)),
		immLocalHas:      make([]bool, len(f.Locals)),
		table:            make(map[gvnKey]gvnEntry, min(len(f.Values), 64)),
	}
	for i := range s.repl {
		s.repl[i] = ir.Value(i)
	}

	// Iterative dominator-tree DFS with scoped undo logs.
	type frame struct {
		blk       ir.BlockID
		childIdx  int32
		gvnMark   int
		localMark int
		entered   bool
	}
	var gvnLog []gvnUndo
	var localLog []localUndo
	blockLocalEpoch := make([]uint32, len(f.Locals))
	blockLocalVal := make([]ir.Value, len(f.Locals))
	epoch := uint32(0)

	stack := make([]frame, 1, min(len(f.Blocks), 64))
	stack[0] = frame{blk: 0, childIdx: dom.childOff[0]}

	for len(stack) != 0 {
		fr := &stack[len(stack)-1]
		if !fr.entered {
			fr.entered = true
			fr.gvnMark = len(gvnLog)
			fr.localMark = len(localLog)
			epoch++
			if !s.processBlock(fr.blk, epoch, blockLocalEpoch, blockLocalVal, &gvnLog, &localLog, b) {
				// Budget exhausted; roll back logs cleanly and finalize replacements.
				break
			}
		}
		if fr.childIdx < dom.childOff[fr.blk+1] {
			child := dom.children[fr.childIdx]
			fr.childIdx++
			stack = append(stack, frame{blk: child, childIdx: dom.childOff[child]})
			continue
		}
		// Leave block: undo scoped domtree entries.
		for len(gvnLog) > fr.gvnMark {
			u := gvnLog[len(gvnLog)-1]
			gvnLog = gvnLog[:len(gvnLog)-1]
			if u.hadOld {
				s.table[u.key] = u.prev
			} else {
				delete(s.table, u.key)
			}
		}
		for len(localLog) > fr.localMark {
			u := localLog[len(localLog)-1]
			localLog = localLog[:len(localLog)-1]
			if u.hadOld {
				s.immLocalVal[u.local] = u.prev
				s.immLocalHas[u.local] = true
			} else {
				s.immLocalHas[u.local] = false
			}
		}
		stack = stack[:len(stack)-1]
	}

	if s.changed {
		replaceValues(f, s.repl)
	}
	return s.changed
}

func (s *gvnState) processBlock(
	bi ir.BlockID,
	epoch uint32,
	blockLocalEpoch []uint32,
	blockLocalVal []ir.Value,
	gvnLog *[]gvnUndo,
	localLog *[]localUndo,
	b *budget,
) bool {
	blk := &s.f.Blocks[bi]
	if !b.charge(uint64(len(blk.Ops))*2 + 2) {
		return false
	}
	if len(blk.Ops) == 0 {
		return true
	}
	// Identify local.set/local.tee stores that are dead at block exit (either
	// overwritten later in the same block, or followed by Return/Trap/TailCall
	// with no intervening potentially-throwing call inside a try_table).
	// Forwarding reads of dead stores eliminates the store in DCE without
	// splitting live ranges; live-out non-constant stores keep their local home
	// slot so slots/locals.go coalesces them without extra registers.
	termExits := blk.Term.Kind == ir.Return || blk.Term.Kind == ir.Trap || blk.Term.Kind == ir.TailCall
	hasHandler := blk.Handler != 0
	storeDead := make([]bool, len(blk.Ops))
	var seenWrite []uint32
	writeEpoch := uint32(1)
	if len(s.funcWritten) != 0 {
		seenWrite = make([]uint32, len(s.funcWritten))
	}
	exitDead := termExits
	hasHandlerCallAfter := false
	for oi := len(blk.Ops) - 1; oi >= 0; oi-- {
		src := &s.f.Sources[blk.Ops[oi].Source]
		w := src.Wasm
		if hasHandler && (src.Effects&ir.MayCallHost != 0 || w.Op == 0x10 || w.Op == 0x11 || w.Op == 0x14) {
			exitDead = false
			hasHandlerCallAfter = true
			writeEpoch++
			continue
		}
		if (w.Op == 0x21 || w.Op == 0x22) && int(w.A) < len(seenWrite) {
			sb := s.singleBlockLocal[w.A]
			if exitDead || seenWrite[w.A] == writeEpoch || (!hasHandlerCallAfter && (sb == int32(bi) || sb == -1)) {
				storeDead[oi] = true
			}
			seenWrite[w.A] = writeEpoch
		}
	}

	newOps := make([]ir.Operation, 0, len(blk.Ops))
	for oi := range blk.Ops {
		op := blk.Ops[oi]
		for ai := range op.Args {
			op.Args[ai] = s.resolve(op.Args[ai])
		}
		src := s.f.Sources[op.Source]
		w := src.Wasm

		// 1. Local value forwarding (local.get / local.set / local.tee).
		switch w.Op {
		case 0x20: // local.get
			if len(op.Results) == 1 && int(w.A) < len(s.funcWritten) {
				res := op.Results[0]
				if !s.funcWritten[w.A] {
					if s.immLocalHas[w.A] {
						s.setRepl(res, s.immLocalVal[w.A])
						continue
					}
					*localLog = append(*localLog, localUndo{local: w.A, hadOld: false})
					s.immLocalVal[w.A] = res
					s.immLocalHas[w.A] = true
					newOps = append(newOps, op)
					continue
				}
				if blockLocalEpoch[w.A] == epoch {
					s.setRepl(res, blockLocalVal[w.A])
					continue
				}
				newOps = append(newOps, op)
				continue
			}
		case 0x21: // local.set
			if len(op.Args) == 1 && int(w.A) < len(blockLocalEpoch) {
				v := op.Args[0]
				if storeDead[oi] || s.constKind[v] != 0 {
					blockLocalEpoch[w.A] = epoch
					blockLocalVal[w.A] = v
				} else {
					blockLocalEpoch[w.A] = 0
				}
			}
			newOps = append(newOps, op)
			continue
		case 0x22: // local.tee
			if len(op.Args) == 1 && len(op.Results) == 1 && int(w.A) < len(blockLocalEpoch) {
				v := op.Args[0]
				if storeDead[oi] {
					// Store is dead before block exit; forward directly and drop the tee.
					s.setRepl(op.Results[0], v)
					blockLocalEpoch[w.A] = epoch
					blockLocalVal[w.A] = v
					continue
				}
				if s.constKind[v] != 0 {
					s.setRepl(op.Results[0], v)
					blockLocalEpoch[w.A] = epoch
					blockLocalVal[w.A] = v
					setSrc := addSource(s.f, ir.Source{
						Wasm:   module.Instr{Op: 0x21, A: w.A, Offset: w.Offset},
						Inputs: src.Inputs,
					})
					newOps = append(newOps, ir.Operation{Source: setSrc, Args: op.Args})
					continue
				}
				// Live-out non-constant local.tee: preserve local home slot coalescing.
				blockLocalEpoch[w.A] = 0
				newOps = append(newOps, op)
				continue
			}
		case 0x41, 0x42, 0x43, 0x44:
			if len(op.Results) == 1 {
				res := op.Results[0]
				s.ensureValue(res)
				switch w.Op {
				case 0x41:
					s.constKind[res], s.constVal[res] = 1, uint64(uint32(w.Bits))
				case 0x42:
					s.constKind[res], s.constVal[res] = 2, w.Bits
				case 0x43:
					s.constKind[res], s.constVal[res] = 3, uint64(uint32(w.Bits))
				case 0x44:
					s.constKind[res], s.constVal[res] = 4, w.Bits
				}
			}
			newOps = append(newOps, op)
			continue
		case 0x01, 0x1a: // nop, drop (pure, 0 results)
			if src.Effects == 0 && len(op.Results) == 0 {
				s.changed = true
				continue
			}
		}

		// 2. Canonicalize commutative integer ops: constant on RHS.
		if isCommutativeIntOp(w.Op) && len(op.Args) == 2 {
			if s.constKind[op.Args[0]] != 0 && s.constKind[op.Args[1]] == 0 {
				op.Args[0], op.Args[1] = op.Args[1], op.Args[0]
				s.changed = true
			}
		}

		// 3. Constant folding via numeric.Eval.
		if len(op.Results) == 1 && isNumericEvalOp(w.Op) && (len(op.Args) == 1 || len(op.Args) == 2) {
			a0 := op.Args[0]
			var a1 ir.Value
			allConst := s.constKind[a0] != 0
			if len(op.Args) == 2 {
				a1 = op.Args[1]
				allConst = allConst && s.constKind[a1] != 0
			}
			if allConst {
				resVal, trap := numeric.Eval(w.Op, s.constVal[a0], s.constVal[a1])
				if trap == wasm.NoTrap {
					resTyp := s.f.Values[op.Results[0]]
					skipFPNaN := (resTyp == wasm.F32 && math.IsNaN(float64(math.Float32frombits(uint32(resVal))))) ||
						(resTyp == wasm.F64 && math.IsNaN(math.Float64frombits(resVal)))
					if !skipFPNaN {
						cVal := s.emitConst(&newOps, resTyp, resVal, w.Offset)
						if cVal != ^ir.Value(0) {
							s.setRepl(op.Results[0], cVal)
							continue
						}
					}
				}
			}
		}

		// 4. Algebraic simplification & strength reduction (integer & select).
		if len(op.Results) == 1 {
			if done := s.simplifyOp(&newOps, &op, &src, w); done {
				continue
			}
			// Re-fetch src/w in case simplifyOp mutated op in place (e.g. strength reduction).
			src = s.f.Sources[op.Source]
			w = src.Wasm
		}

		// 5. Scoped GVN / CSE for pure non-constant single-result ops and immutable global.get.
		gvnEligible := false
		var key gvnKey
		if len(op.Results) == 1 && len(op.Args) <= 3 {
			if src.Effects == 0 && w.Op != 0x41 && w.Op != 0x42 && w.Op != 0x43 && w.Op != 0x44 && w.Op != 0xfd000c && w.Op != 0xd0 {
				// Pure SSA op (exclude vector shuffle/lane ops that carry extra lane/vector immediates unless zero).
				if w.Op>>16 != 0xfd || (w.Vector == [16]byte{} && w.Lane == 0) {
					gvnEligible = true
					key = gvnKey{op: w.Op, extra: w.A}
					if len(op.Args) > 0 {
						key.a0 = op.Args[0]
					}
					if len(op.Args) > 1 {
						key.a1 = op.Args[1]
					}
					if len(op.Args) > 2 {
						key.a2 = op.Args[2]
					}
					if isCommutativeIntOp(w.Op) && key.a0 > key.a1 {
						key.a0, key.a1 = key.a1, key.a0
					}
				}
			} else if w.Op == 0x23 && int(w.A) < len(s.info.Globals) && !s.info.Globals[w.A].Mutable {
				// Immutable global.get.
				gvnEligible = true
				key = gvnKey{op: 0x23, extra: w.A}
			} else if w.Op == 0xfb000f && len(op.Args) == 1 && !s.f.Values[op.Args[0]].Nullable() {
				// Non-nullable array.len is pure and immutable.
				gvnEligible = true
				key = gvnKey{op: 0xfb000f, a0: op.Args[0]}
			}
		}
		if gvnEligible {
			if prev, ok := s.table[key]; ok {
				if prev.block == bi || s.crossBlockReuses < s.limits.MaxCrossBlockGVN {
					if prev.block != bi {
						s.crossBlockReuses++
					}
					s.setRepl(op.Results[0], prev.val)
					continue
				}
			} else {
				*gvnLog = append(*gvnLog, gvnUndo{key: key, hadOld: false})
				s.table[key] = gvnEntry{val: op.Results[0], block: bi}
			}
		}

		// Record def for 2-step pattern matching.
		if len(op.Results) == 1 {
			res := op.Results[0]
			s.ensureValue(res)
			rec := defRecord{op: w.Op}
			if len(op.Args) > 0 {
				rec.a0 = op.Args[0]
			}
			if len(op.Args) > 1 {
				rec.a1 = op.Args[1]
			}
			s.defs[res] = rec
		}
		newOps = append(newOps, op)
	}
	blk.Ops = newOps
	return true
}

// simplifyOp attempts algebraic identities, 2-step reassociations, select
// folding, eqz(cmp) inversion, wrap(extend) elimination, and power-of-2
// strength reduction. Returns true if op was completely eliminated (replaced).
func (s *gvnState) simplifyOp(newOps *[]ir.Operation, op *ir.Operation, src *ir.Source, w module.Instr) bool {
	res := op.Results[0]
	resTyp := s.f.Values[res]

	// Select (0x1b, 0x1c): args = [valTrue, valFalse, cond]
	if (w.Op == 0x1b || w.Op == 0x1c) && len(op.Args) == 3 {
		a, b, c := op.Args[0], op.Args[1], op.Args[2]
		if a == b {
			s.setRepl(res, a)
			return true
		}
		if s.constKind[c] == 1 {
			if uint32(s.constVal[c]) != 0 {
				s.setRepl(res, a)
			} else {
				s.setRepl(res, b)
			}
			return true
		}
		return false
	}

	// Unary integer patterns
	if len(op.Args) == 1 {
		a0 := op.Args[0]
		switch w.Op {
		case 0xa7: // i32.wrap_i64(i64.extend_i32_s/u(x)) -> x
			if d := s.defs[a0]; d.op == 0xac || d.op == 0xad {
				s.setRepl(res, s.resolve(d.a0))
				return true
			}
		case 0x45: // i32.eqz(int_cmp(x, y)) -> inverted_cmp(x, y)
			if d := s.defs[a0]; d.op != 0 {
				if inv, ok := invertIntCompare(d.op); ok {
					da0, da1 := s.resolve(d.a0), s.resolve(d.a1)
					t0 := s.f.Values[da0]
					invSrc := addSource(s.f, ir.Source{
						Wasm:    module.Instr{Op: inv, Offset: w.Offset},
						Inputs:  []wasm.ValueType{t0, t0},
						Outputs: []wasm.ValueType{wasm.I32},
					})
					op.Source = invSrc
					op.Args = []ir.Value{da0, da1}
					s.changed = true
					return false
				}
			}
		}
		return false
	}

	if len(op.Args) != 2 {
		return false
	}
	a0, a1 := op.Args[0], op.Args[1]
	c1Known := s.constKind[a1] == 1 || s.constKind[a1] == 2
	c1 := s.constVal[a1]

	// Self identities (a0 == a1)
	if a0 == a1 {
		switch w.Op {
		case 0x6b, 0x73, 0x7d, 0x85: // sub, xor -> 0
			c := s.emitConst(newOps, resTyp, 0, w.Offset)
			s.setRepl(res, c)
			return true
		case 0x71, 0x72, 0x83, 0x84: // and, or -> a0
			s.setRepl(res, a0)
			return true
		case 0x46, 0x4c, 0x4d, 0x4e, 0x4f, 0x51, 0x57, 0x58, 0x59, 0x5a: // eq, le, ge -> 1
			c := s.emitConst(newOps, wasm.I32, 1, w.Offset)
			s.setRepl(res, c)
			return true
		case 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x52, 0x53, 0x54, 0x55, 0x56: // ne, lt, gt -> 0
			c := s.emitConst(newOps, wasm.I32, 0, w.Offset)
			s.setRepl(res, c)
			return true
		}
	}

	if !c1Known {
		return false
	}

	is64 := resTyp == wasm.I64
	width := uint64(32)
	allOnes := uint64(0xffffffff)
	if is64 {
		width = 64
		allOnes = ^uint64(0)
	}
	shiftMask := width - 1

	switch w.Op {
	case 0x6a, 0x7c: // add(x, c1)
		if c1 == 0 {
			s.setRepl(res, a0)
			return true
		}
		// (x + c0) + c1 -> x + (c0 + c1); (x - c0) + c1 -> x + (c1 - c0)
		d := s.defs[a0]
		da1 := s.resolve(d.a1)
		if (d.op == w.Op || d.op == w.Op+1) && (s.constKind[da1] == 1 || s.constKind[da1] == 2) {
			da0 := s.resolve(d.a0)
			c0 := s.constVal[da1]
			var comb uint64
			if d.op == w.Op {
				comb = (c0 + c1) & allOnes
			} else {
				comb = (c1 - c0) & allOnes
			}
			if comb == 0 {
				s.setRepl(res, da0)
				return true
			}
			cv := s.emitConst(newOps, resTyp, comb, w.Offset)
			op.Args[0], op.Args[1] = da0, cv
			s.changed = true
		}
	case 0x6b, 0x7d: // sub(x, c1)
		if c1 == 0 {
			s.setRepl(res, a0)
			return true
		}
		// (x - c0) - c1 -> x - (c0 + c1); (x + c0) - c1 -> x + (c0 - c1)
		d := s.defs[a0]
		da1 := s.resolve(d.a1)
		if d.op == w.Op && (s.constKind[da1] == 1 || s.constKind[da1] == 2) {
			da0 := s.resolve(d.a0)
			comb := (s.constVal[da1] + c1) & allOnes
			if comb == 0 {
				s.setRepl(res, da0)
				return true
			}
			cv := s.emitConst(newOps, resTyp, comb, w.Offset)
			op.Args[0], op.Args[1] = da0, cv
			s.changed = true
		} else if d.op == w.Op-1 && (s.constKind[da1] == 1 || s.constKind[da1] == 2) {
			da0 := s.resolve(d.a0)
			comb := (s.constVal[da1] - c1) & allOnes
			if comb == 0 {
				s.setRepl(res, da0)
				return true
			}
			cv := s.emitConst(newOps, resTyp, comb, w.Offset)
			addOp := w.Op - 1
			op.Source = addSource(s.f, ir.Source{
				Wasm:    module.Instr{Op: addOp, Offset: w.Offset},
				Inputs:  src.Inputs,
				Outputs: src.Outputs,
			})
			op.Args[0], op.Args[1] = da0, cv
			s.changed = true
		}
	case 0x6c, 0x7e: // mul(x, c1)
		if c1 == 0 {
			c := s.emitConst(newOps, resTyp, 0, w.Offset)
			s.setRepl(res, c)
			return true
		}
		if c1 == 1 {
			s.setRepl(res, a0)
			return true
		}
		if k, ok := isPowerOf2(c1); ok && k > 0 {
			shlOp := uint32(0x74)
			if is64 {
				shlOp = 0x86
			}
			cv := s.emitConst(newOps, resTyp, k, w.Offset)
			op.Source = addSource(s.f, ir.Source{
				Wasm:    module.Instr{Op: shlOp, Offset: w.Offset},
				Inputs:  src.Inputs,
				Outputs: src.Outputs,
			})
			op.Args[1] = cv
			s.changed = true
		}
	case 0x6d, 0x7f: // div_s(x, c1): ONLY c1 == 1 is non-trapping identity
		if c1 == 1 {
			s.setRepl(res, a0)
			return true
		}
	case 0x6e, 0x80: // div_u(x, c1)
		if c1 == 1 {
			s.setRepl(res, a0)
			return true
		}
		if k, ok := isPowerOf2(c1); ok && k > 0 {
			shrOp := uint32(0x76)
			if is64 {
				shrOp = 0x88
			}
			cv := s.emitConst(newOps, resTyp, k, w.Offset)
			op.Source = addSource(s.f, ir.Source{
				Wasm:    module.Instr{Op: shrOp, Offset: w.Offset},
				Inputs:  src.Inputs,
				Outputs: src.Outputs,
			})
			op.Args[1] = cv
			s.changed = true
		}
	case 0x6f, 0x81: // rem_s(x, c1): c1 == 1 -> 0 (non-trapping; note c1 == -1 also 0 in Wasm)
		if c1 == 1 || c1 == allOnes {
			c := s.emitConst(newOps, resTyp, 0, w.Offset)
			s.setRepl(res, c)
			return true
		}
	case 0x70, 0x82: // rem_u(x, c1)
		if c1 == 1 {
			c := s.emitConst(newOps, resTyp, 0, w.Offset)
			s.setRepl(res, c)
			return true
		}
		if k, ok := isPowerOf2(c1); ok && k > 0 {
			andOp := uint32(0x71)
			if is64 {
				andOp = 0x83
			}
			cv := s.emitConst(newOps, resTyp, (uint64(1)<<k)-1, w.Offset)
			op.Source = addSource(s.f, ir.Source{
				Wasm:    module.Instr{Op: andOp, Offset: w.Offset},
				Inputs:  src.Inputs,
				Outputs: src.Outputs,
			})
			op.Args[1] = cv
			s.changed = true
		}
	case 0x71, 0x83: // and(x, c1)
		if c1 == 0 {
			c := s.emitConst(newOps, resTyp, 0, w.Offset)
			s.setRepl(res, c)
			return true
		}
		if c1 == allOnes {
			s.setRepl(res, a0)
			return true
		}
		if d := s.defs[a0]; d.op == w.Op {
			if da1 := s.resolve(d.a1); s.constKind[da1] == 1 || s.constKind[da1] == 2 {
				comb := s.constVal[da1] & c1
				if comb == 0 {
					c := s.emitConst(newOps, resTyp, 0, w.Offset)
					s.setRepl(res, c)
					return true
				}
				cv := s.emitConst(newOps, resTyp, comb, w.Offset)
				op.Args[0], op.Args[1] = s.resolve(d.a0), cv
				s.changed = true
			}
		}
	case 0x72, 0x84: // or(x, c1)
		if c1 == 0 {
			s.setRepl(res, a0)
			return true
		}
		if c1 == allOnes {
			c := s.emitConst(newOps, resTyp, allOnes, w.Offset)
			s.setRepl(res, c)
			return true
		}
		if d := s.defs[a0]; d.op == w.Op {
			if da1 := s.resolve(d.a1); s.constKind[da1] == 1 || s.constKind[da1] == 2 {
				comb := (s.constVal[da1] | c1) & allOnes
				if comb == allOnes {
					c := s.emitConst(newOps, resTyp, allOnes, w.Offset)
					s.setRepl(res, c)
					return true
				}
				cv := s.emitConst(newOps, resTyp, comb, w.Offset)
				op.Args[0], op.Args[1] = s.resolve(d.a0), cv
				s.changed = true
			}
		}
	case 0x73, 0x85: // xor(x, c1)
		if c1 == 0 {
			s.setRepl(res, a0)
			return true
		}
		if d := s.defs[a0]; d.op == w.Op {
			if da1 := s.resolve(d.a1); s.constKind[da1] == 1 || s.constKind[da1] == 2 {
				comb := (s.constVal[da1] ^ c1) & allOnes
				if comb == 0 {
					s.setRepl(res, s.resolve(d.a0))
					return true
				}
				cv := s.emitConst(newOps, resTyp, comb, w.Offset)
				op.Args[0], op.Args[1] = s.resolve(d.a0), cv
				s.changed = true
			}
		}
	case 0x74, 0x75, 0x76, 0x77, 0x78, 0x86, 0x87, 0x88, 0x89, 0x8a: // shifts & rotates
		amt := c1 & shiftMask
		if amt == 0 {
			s.setRepl(res, a0)
			return true
		}
		// Combine consecutive shl/shr_u when total shift < width.
		if w.Op == 0x74 || w.Op == 0x76 || w.Op == 0x86 || w.Op == 0x88 {
			if d := s.defs[a0]; d.op == w.Op {
				if da1 := s.resolve(d.a1); s.constKind[da1] == 1 || s.constKind[da1] == 2 {
					amt0 := s.constVal[da1] & shiftMask
					if amt0+amt < width {
						cv := s.emitConst(newOps, resTyp, amt0+amt, w.Offset)
						op.Args[0], op.Args[1] = s.resolve(d.a0), cv
						s.changed = true
					}
				}
			}
		}
	}
	return false
}
