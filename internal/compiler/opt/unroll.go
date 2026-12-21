package opt

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// eliminateRedundantPhiMasks removes i32.and / i64.and masks whose input is
// already proven to have zeros outside the mask across all incoming SSA edges
// (e.g. pointer-chasing loops masking a loop-carried index already masked on
// entry and before every backedge).
func eliminateRedundantPhiMasks(f *ir.Function) bool {
	nVals := len(f.Values)
	if nVals == 0 {
		return false
	}
	defBlock := make([]int32, nVals)
	defOp := make([]int32, nVals)
	isConst := make([]bool, nVals)
	constVal := make([]uint64, nVals)
	for i := range defBlock {
		defBlock[i] = -1
		defOp[i] = -1
	}
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for _, v := range blk.Params {
			defBlock[v] = int32(bi)
			defOp[v] = -1
		}
		for oi, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			for _, r := range op.Results {
				defBlock[r] = int32(bi)
				defOp[r] = int32(oi)
			}
			if len(op.Results) == 1 {
				if w.Op == 0x41 {
					isConst[op.Results[0]] = true
					constVal[op.Results[0]] = uint64(uint32(w.Bits))
				} else if w.Op == 0x42 {
					isConst[op.Results[0]] = true
					constVal[op.Results[0]] = w.Bits
				}
			}
		}
	}

	// Collect incoming edge arguments for block parameters.
	type paramEdgeList []ir.Value
	var incoming map[ir.Value]paramEdgeList
	for bi := range f.Blocks {
		for _, e := range f.Blocks[bi].Term.Edges {
			params := f.Blocks[e.Target].Params
			for i, p := range params {
				if i >= len(e.Args) {
					continue
				}
				if incoming == nil {
					incoming = make(map[ir.Value]paramEdgeList)
				}
				incoming[p] = append(incoming[p], e.Args[i])
			}
		}
	}

	opPossibleBits := func(v ir.Value, wide bool) (uint64, bool) {
		allOnes := uint64(0xffffffff)
		if wide {
			allOnes = ^uint64(0)
		}
		if isConst[v] {
			return constVal[v] & allOnes, true
		}
		db, dop := defBlock[v], defOp[v]
		if db < 0 || dop < 0 {
			return allOnes, false
		}
		op := f.Blocks[db].Ops[dop]
		w := f.Sources[op.Source].Wasm
		switch w.Op {
		case 0x71: // i32.and
			if len(op.Args) == 2 {
				if isConst[op.Args[1]] {
					return constVal[op.Args[1]] & allOnes, true
				}
				if isConst[op.Args[0]] {
					return constVal[op.Args[0]] & allOnes, true
				}
			}
		case 0x83: // i64.and
			if len(op.Args) == 2 {
				if isConst[op.Args[1]] {
					return constVal[op.Args[1]], true
				}
				if isConst[op.Args[0]] {
					return constVal[op.Args[0]], true
				}
			}
		case 0x76: // i32.shr_u
			if len(op.Args) == 2 && isConst[op.Args[1]] {
				return uint64(0xffffffff) >> (constVal[op.Args[1]] & 31), true
			}
		case 0x88: // i64.shr_u
			if len(op.Args) == 2 && isConst[op.Args[1]] {
				return ^uint64(0) >> (constVal[op.Args[1]] & 63), true
			}
		case 0x2d, 0x31: // i32/i64.load8_u
			return 0xff, true
		case 0x2f, 0x33: // i32/i64.load16_u
			return 0xffff, true
		case 0x35, 0xad: // i64.load32_u, i64.extend_i32_u
			return 0xffffffff, true
		}
		return allOnes, false
	}

	possibleBits := func(v ir.Value, wide bool) (uint64, bool) {
		if m, ok := opPossibleBits(v, wide); ok {
			return m, true
		}
		db, dop := defBlock[v], defOp[v]
		if db < 0 || dop >= 0 {
			return 0, false
		}
		args := incoming[v]
		if len(args) == 0 {
			return 0, false
		}
		var union uint64
		any := false
		for _, a := range args {
			if a == v {
				continue
			}
			m, ok := opPossibleBits(a, wide)
			if !ok {
				return 0, false
			}
			union |= m
			any = true
		}
		return union, any
	}

	repl := make([]ir.Value, nVals)
	for i := range repl {
		repl[i] = ir.Value(i)
	}
	changed := false
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for _, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			if (w.Op != 0x71 && w.Op != 0x83) || len(op.Args) != 2 || len(op.Results) != 1 {
				continue
			}
			wide := w.Op == 0x83
			var x ir.Value
			var mask uint64
			if isConst[op.Args[1]] {
				x, mask = op.Args[0], constVal[op.Args[1]]
			} else if isConst[op.Args[0]] {
				x, mask = op.Args[1], constVal[op.Args[0]]
			} else {
				continue
			}
			if !wide {
				mask &= 0xffffffff
			}
			if m, ok := possibleBits(x, wide); ok && (m&^mask) == 0 {
				repl[op.Results[0]] = x
				changed = true
			}
		}
	}
	if changed {
		replaceValues(f, repl)
		compactFunction(f)
	}
	return changed
}

func isDirectIRUnrollSafeOp(op uint32) bool {
	switch {
	case op == 0x01 || op == 0x1a || op == 0x1b || op == 0x1c:
		return true
	case op >= 0x20 && op <= 0x24:
		return true
	case op >= 0x28 && op <= 0x3f:
		return true
	case op >= 0x41 && op <= 0xc4:
		return true
	case op >= 0xfc0000 && op <= 0xfc0007:
		return true
	}
	return false
}

// unrollCountedLoops unrolls single-block counted i32 loops in Direct-IR SSA:
//   - Case 1 (exact constant trip count): replaces the loop body in-place by
//     factor 8 or 4 with zero remainder loop (eliminating state-rotation copies
//     in SHA-256 and cutting polls/branches by 75-87.5%).
//   - Case 2 (runtime bound i <u limit or stride-1 i != limit): emits a 4x
//     unrolled main loop with a single-branch backedge and retains the original
//     scalar loop for the 0..3 remainder iterations and wraparound edge cases.
func unrollCountedLoops(f *ir.Function, limits Limits) bool {
	if f == nil || len(f.Handlers) != 0 || len(f.Prompts) != 0 ||
		len(f.Blocks) == 0 || len(f.Blocks) > 128 || len(f.Values) > 4096 {
		return false
	}
	if limits.MaxWork == 0 {
		return false
	}
	origBlocks := len(f.Blocks)
	changed := false

	for bi := 0; bi < origBlocks; bi++ {
		if len(f.Blocks) > 192 || len(f.Values) > 8192 {
			break
		}
		blk := &f.Blocks[bi]
		if blk.Term.Kind != ir.If || len(blk.Term.Args) != 1 || len(blk.Term.Edges) != 2 {
			continue
		}
		if len(blk.Ops) < 2 || len(blk.Ops) > 48 || len(blk.Params) == 0 {
			continue
		}
		backIdx := -1
		if blk.Term.Edges[0].Target == ir.BlockID(bi) && blk.Term.Edges[1].Target != ir.BlockID(bi) {
			backIdx = 0
		} else if blk.Term.Edges[1].Target == ir.BlockID(bi) && blk.Term.Edges[0].Target != ir.BlockID(bi) {
			backIdx = 1
		} else {
			continue
		}
		exitIdx := 1 - backIdx
		backEdge := blk.Term.Edges[backIdx]
		if len(backEdge.Args) != len(blk.Params) {
			continue
		}

		// Verify all ops in blk are scalar Direct-IR-safe (no calls, no memory.grow).
		safe := true
		for _, op := range blk.Ops {
			if !isDirectIRUnrollSafeOp(f.Sources[op.Source].Wasm.Op) {
				safe = false
				break
			}
		}
		if !safe {
			continue
		}

		// Build def map and constant map across current function.
		nVals := len(f.Values)
		defBlock := make([]int32, nVals)
		defOp := make([]int32, nVals)
		isConst32 := make([]bool, nVals)
		const32 := make([]uint32, nVals)
		for i := range defBlock {
			defBlock[i] = -1
			defOp[i] = -1
		}
		for b2 := range f.Blocks {
			for _, v := range f.Blocks[b2].Params {
				defBlock[v] = int32(b2)
				defOp[v] = -1
			}
			for oi, op := range f.Blocks[b2].Ops {
				for _, r := range op.Results {
					defBlock[r] = int32(b2)
					defOp[r] = int32(oi)
				}
				w := f.Sources[op.Source].Wasm
				if w.Op == 0x41 && len(op.Results) == 1 {
					isConst32[op.Results[0]] = true
					const32[op.Results[0]] = uint32(w.Bits)
				}
			}
		}

		cond := blk.Term.Args[0]
		if defBlock[cond] != int32(bi) || defOp[cond] < 0 {
			continue
		}
		cmpOi := int(defOp[cond])
		cmpOp := blk.Ops[cmpOi]
		if len(cmpOp.Args) != 2 {
			continue
		}
		cmpCode := f.Sources[cmpOp.Source].Wasm.Op
		var candLHS, candRHS ir.Value
		isNe := false
		if backIdx == 0 {
			switch cmpCode {
			case 0x49: // lhs <u rhs
				candLHS, candRHS = cmpOp.Args[0], cmpOp.Args[1]
			case 0x4b: // lhs >u rhs
				candLHS, candRHS = cmpOp.Args[1], cmpOp.Args[0]
			case 0x47: // lhs != rhs
				candLHS, candRHS = cmpOp.Args[0], cmpOp.Args[1]
				isNe = true
			default:
				continue
			}
		} else {
			switch cmpCode {
			case 0x4f: // !(lhs >=u rhs)
				candLHS, candRHS = cmpOp.Args[0], cmpOp.Args[1]
			case 0x4d: // !(lhs <=u rhs)
				candLHS, candRHS = cmpOp.Args[1], cmpOp.Args[0]
			case 0x46: // !(lhs == rhs)
				candLHS, candRHS = cmpOp.Args[0], cmpOp.Args[1]
				isNe = true
			default:
				continue
			}
		}

		// Match ivNext = i32.add(blk.Params[ivParamIdx], stride) with backEdge.Args[ivParamIdx] == ivNext.
		matchIV := func(ivNext, limit ir.Value) (ivParamIdx int, stride uint32, ok bool) {
			if defBlock[ivNext] != int32(bi) || defOp[ivNext] < 0 {
				return -1, 0, false
			}
			addOp := blk.Ops[defOp[ivNext]]
			if f.Sources[addOp.Source].Wasm.Op != 0x6a || len(addOp.Args) != 2 {
				return -1, 0, false
			}
			var ivBase ir.Value
			var s uint32
			if isConst32[addOp.Args[1]] {
				ivBase, s = addOp.Args[0], const32[addOp.Args[1]]
			} else if isConst32[addOp.Args[0]] {
				ivBase, s = addOp.Args[1], const32[addOp.Args[0]]
			} else {
				return -1, 0, false
			}
			if s == 0 || s > 64 {
				return -1, 0, false
			}
			idx := -1
			for pi, p := range blk.Params {
				if p == ivBase && backEdge.Args[pi] == ivNext && f.Values[p] == wasm.I32 {
					idx = pi
					break
				}
			}
			if idx < 0 {
				return -1, 0, false
			}
			// Limit must be loop-invariant (constant or defined strictly outside bi).
			if !isConst32[limit] && defBlock[limit] == int32(bi) {
				return -1, 0, false
			}
			if f.Values[limit] != wasm.I32 {
				return -1, 0, false
			}
			return idx, s, true
		}

		ivParamIdx, stride, ok := matchIV(candLHS, candRHS)
		limitVal := candRHS
		if !ok && isNe {
			ivParamIdx, stride, ok = matchIV(candRHS, candLHS)
			limitVal = candLHS
		}
		if !ok {
			continue
		}

		// Collect values defined inside bi that are used outside bi (or on exitEdge).
		inBlk := make([]bool, nVals)
		for _, p := range blk.Params {
			inBlk[p] = true
		}
		for _, op := range blk.Ops {
			for _, r := range op.Results {
				inBlk[r] = true
			}
		}
		extUsed := make([]bool, nVals)
		var extVals []ir.Value
		markExt := func(v ir.Value) {
			if int(v) < nVals && inBlk[v] && !extUsed[v] {
				extUsed[v] = true
				extVals = append(extVals, v)
			}
		}
		for _, a := range blk.Term.Edges[exitIdx].Args {
			markExt(a)
		}
		for b2 := range f.Blocks {
			if b2 == bi {
				continue
			}
			b := &f.Blocks[b2]
			for _, op := range b.Ops {
				for _, a := range op.Args {
					markExt(a)
				}
			}
			for _, a := range b.Term.Args {
				markExt(a)
			}
			for _, e := range b.Term.Edges {
				for _, a := range e.Args {
					markExt(a)
				}
			}
		}

		// Count uses of cond inside blk to know whether intermediate copies can omit cmpOp.
		condUsesInBlk := 0
		for _, op := range blk.Ops {
			for _, a := range op.Args {
				if a == cond {
					condUsesInBlk++
				}
			}
		}
		for _, a := range backEdge.Args {
			if a == cond {
				condUsesInBlk++
			}
		}
		canSkipMidCmp := condUsesInBlk == 0 && !extUsed[cond]

		// Helper to emit K chained SSA copies of blk.Ops starting from startParams.
		emitUnrolledBody := func(startParams []ir.Value, k int, skipLastCmp bool) (ops []ir.Operation, finalBackArgs []ir.Value, finalMap map[ir.Value]ir.Value) {
			curParams := append([]ir.Value(nil), startParams...)
			origOps := blk.Ops
			ops = make([]ir.Operation, 0, len(origOps)*k)
			for iter := 0; iter < k; iter++ {
				vmap := make(map[ir.Value]ir.Value, len(blk.Params)+len(origOps))
				for pi, p := range blk.Params {
					vmap[p] = curParams[pi]
				}
				mapVal := func(v ir.Value) ir.Value {
					if m, ok := vmap[v]; ok {
						return m
					}
					return v
				}
				for oi, op := range origOps {
					if oi == cmpOi && canSkipMidCmp && (iter < k-1 || skipLastCmp) {
						continue
					}
					newArgs := make([]ir.Value, len(op.Args))
					for ai, a := range op.Args {
						newArgs[ai] = mapVal(a)
					}
					newRes := make([]ir.Value, len(op.Results))
					for ri, r := range op.Results {
						nv := newValue(f, f.Values[r])
						vmap[r] = nv
						newRes[ri] = nv
					}
					ops = append(ops, ir.Operation{
						Source:  op.Source,
						Args:    newArgs,
						Results: newRes,
					})
				}
				nextParams := make([]ir.Value, len(backEdge.Args))
				for pi, a := range backEdge.Args {
					nextParams[pi] = mapVal(a)
				}
				curParams = nextParams
				if iter == k-1 {
					finalBackArgs = nextParams
					finalMap = vmap
				}
			}
			return ops, finalBackArgs, finalMap
		}

		// Check Case 1: Exact constant trip count (zero remainder loop!).
		exactK := 0
		if isConst32[limitVal] {
			lim := const32[limitVal]
			var initVal uint32
			hasEntry := false
			constEntry := true
			for b2 := range f.Blocks {
				if b2 == bi {
					continue
				}
				for _, e := range f.Blocks[b2].Term.Edges {
					if e.Target != ir.BlockID(bi) {
						continue
					}
					if ivParamIdx >= len(e.Args) || !isConst32[e.Args[ivParamIdx]] {
						constEntry = false
						break
					}
					v := const32[e.Args[ivParamIdx]]
					if !hasEntry {
						initVal = v
						hasEntry = true
					} else if initVal != v {
						constEntry = false
						break
					}
				}
				if !constEntry {
					break
				}
			}
			if hasEntry && constEntry && initVal < lim && (lim-initVal)%stride == 0 {
				trips := (lim - initVal) / stride
				max8Ops := 320
				if len(blk.Params) >= 6 {
					// Cyclic multi-register state rotations (e.g. SHA-256's 8-word state)
					// eliminate ALL backedge rotation copies at K=8!
					max8Ops = 480
				}
				for _, cand := range [...]int{8, 4} {
					maxOps := 320
					if cand == 8 {
						maxOps = max8Ops
					}
					if trips >= uint32(cand) && trips%uint32(cand) == 0 && cand*len(blk.Ops) <= maxOps {
						exactK = cand
						break
					}
				}
			}
		}

		if exactK > 0 {
			ops, finalBackArgs, finalMap := emitUnrolledBody(blk.Params, exactK, false)
			blk.Ops = ops
			blk.Term.Args[0] = finalMap[cond]
			blk.Term.Edges[backIdx].Args = finalBackArgs
			for ai, a := range blk.Term.Edges[exitIdx].Args {
				if mv, ok := finalMap[a]; ok {
					blk.Term.Edges[exitIdx].Args[ai] = mv
				}
			}
			if len(extVals) != 0 {
				repl := make([]ir.Value, len(f.Values))
				for i := range repl {
					repl[i] = ir.Value(i)
				}
				for _, ev := range extVals {
					if mv, ok := finalMap[ev]; ok {
						repl[ev] = mv
					}
				}
				for b2 := range f.Blocks {
					if b2 == bi {
						continue
					}
					b := &f.Blocks[b2]
					for oi := range b.Ops {
						for ai, a := range b.Ops[oi].Args {
							b.Ops[oi].Args[ai] = repl[a]
						}
					}
					for ai, a := range b.Term.Args {
						b.Term.Args[ai] = repl[a]
					}
					for ei := range b.Term.Edges {
						for ai, a := range b.Term.Edges[ei].Args {
							b.Term.Edges[ei].Args[ai] = repl[a]
						}
					}
				}
			}
			changed = true
			continue
		}

		// Case 2: Runtime-bound counted loop (4x unroll with exact scalar epilogue).
		// Only profitable for (a) independent-address memory loops (overlapping
		// loads/stores across iterations) or (b) tiny loops (<= 8 ops, e.g. globals)
		// where backedge poll+branch is a large share of iteration cost.
		if isNe && stride != 1 {
			continue
		}
		const runtimeK = 4
		if runtimeK*len(blk.Ops) > 160 {
			continue
		}
		if uint64(runtimeK)*uint64(stride) >= 0x80000000 {
			continue
		}
		hasMem := false
		memAddressDependsOnLoad := false
		// Track which values in blk are derived solely from iv and loop-invariants
		// (i.e. NOT from a loaded value or another loop-carried phi!).
		indep := make([]bool, nVals)
		for v := 0; v < nVals; v++ {
			if defBlock[v] != int32(bi) {
				indep[v] = true
			}
		}
		indep[blk.Params[ivParamIdx]] = true
		for _, op := range blk.Ops {
			wop := f.Sources[op.Source].Wasm.Op
			if wop >= 0x28 && wop <= 0x3e {
				hasMem = true
				if len(op.Args) > 0 && !indep[op.Args[0]] {
					memAddressDependsOnLoad = true
				}
				continue
			}
			allIndep := true
			for _, a := range op.Args {
				if !indep[a] {
					allIndep = false
					break
				}
			}
			if allIndep && wop != 0x23 {
				for _, r := range op.Results {
					indep[r] = true
				}
			}
		}
		profitable := (hasMem && !memAddressDependsOnLoad) || len(blk.Ops) <= 8
		if !profitable {
			continue
		}
		// Require at least one external entry edge (skip dead loops).
		hasExternalPred := false
		for b2 := range f.Blocks {
			if b2 == bi {
				continue
			}
			for _, e := range f.Blocks[b2].Term.Edges {
				if e.Target == ir.BlockID(bi) {
					hasExternalPred = true
					break
				}
			}
			if hasExternalPred {
				break
			}
		}
		if !hasExternalPred {
			continue
		}

		// Helper to create synthetic i32 ops with verified Effects.
		srcOff := f.Sources[blk.Term.Source].Wasm.Offset
		mkConst32 := func(val uint32) (ir.Operation, ir.Value) {
			res := newValue(f, wasm.I32)
			s := addSource(f, ir.Source{
				Wasm:    module.Instr{Op: 0x41, Bits: uint64(val), Offset: srcOff},
				Outputs: []wasm.ValueType{wasm.I32},
			})
			return ir.Operation{Source: s, Results: []ir.Value{res}}, res
		}
		mkBin32 := func(opCode uint32, a, b ir.Value) (ir.Operation, ir.Value) {
			res := newValue(f, wasm.I32)
			s := addSource(f, ir.Source{
				Wasm:    module.Instr{Op: opCode, Offset: srcOff},
				Inputs:  []wasm.ValueType{wasm.I32, wasm.I32},
				Outputs: []wasm.ValueType{wasm.I32},
			})
			return ir.Operation{Source: s, Args: []ir.Value{a, b}, Results: []ir.Value{res}}, res
		}
		mkEqz32 := func(a ir.Value) (ir.Operation, ir.Value) {
			res := newValue(f, wasm.I32)
			s := addSource(f, ir.Source{
				Wasm:    module.Instr{Op: 0x45, Offset: srcOff},
				Inputs:  []wasm.ValueType{wasm.I32},
				Outputs: []wasm.ValueType{wasm.I32},
			})
			return ir.Operation{Source: s, Args: []ir.Value{a}, Results: []ir.Value{res}}, res
		}

		// Allocate new blocks: guard1, (optional guard2), unroll, tailCheck, join.
		guard1ID := ir.BlockID(len(f.Blocks))
		guardParams := make([]ir.Value, len(blk.Params))
		for pi, p := range blk.Params {
			guardParams[pi] = newValue(f, f.Values[p])
		}
		unrollParams := make([]ir.Value, len(blk.Params))
		for pi, p := range blk.Params {
			unrollParams[pi] = newValue(f, f.Values[p])
		}
		joinParams := make([]ir.Value, len(extVals))
		joinParamOf := make(map[ir.Value]ir.Value, len(extVals))
		for ei, ev := range extVals {
			jp := newValue(f, f.Values[ev])
			joinParams[ei] = jp
			joinParamOf[ev] = jp
		}

		// If limitVal was an i32.const defined inside blk, materialize it in guard1
		// so it dominates guard1, guard2, unroll, and tailCheck.
		var guard1Ops []ir.Operation
		domLimit := limitVal
		if isConst32[limitVal] && defBlock[limitVal] == int32(bi) {
			cop, cv := mkConst32(const32[limitVal])
			guard1Ops = append(guard1Ops, cop)
			domLimit = cv
		}

		need := uint32(runtimeK) * stride
		var guard2ID ir.BlockID
		var unrollID ir.BlockID
		if !isNe {
			guard2ID = guard1ID + 1
			unrollID = guard1ID + 2
		} else {
			unrollID = guard1ID + 1
		}
		tailCheckID := unrollID + 1
		joinID := tailCheckID + 1

		// Build unrolled body (omit cmpOp on copy K-1 too iff cond is not externally used).
		unrollOps, unrollBackArgs, unrollFinalMap := emitUnrolledBody(unrollParams, runtimeK, canSkipMidCmp)

		// Redirect all external incoming edges to bi -> guard1ID.
		for b2 := range f.Blocks {
			if b2 == bi {
				continue
			}
			for ei := range f.Blocks[b2].Term.Edges {
				if f.Blocks[b2].Term.Edges[ei].Target == ir.BlockID(bi) {
					f.Blocks[b2].Term.Edges[ei].Target = guard1ID
				}
			}
		}

		// Build guard1 (+ guard2 for <u).
		termSrc := blk.Term.Source
		if !isNe {
			ltOp, ltVal := mkBin32(0x49, guardParams[ivParamIdx], domLimit)
			guard1Ops = append(guard1Ops, ltOp)
			g1 := ir.Block{
				Params: guardParams,
				Ops:    guard1Ops,
				Term: ir.Terminator{
					Kind:   ir.If,
					Source: termSrc,
					Args:   []ir.Value{ltVal},
					Edges: []ir.Edge{
						{Target: guard2ID},
						{Target: ir.BlockID(bi), Args: append([]ir.Value(nil), guardParams...)},
					},
				},
			}
			subOp, remVal := mkBin32(0x6b, domLimit, guardParams[ivParamIdx])
			needOp, needVal := mkConst32(need)
			geOp, geVal := mkBin32(0x4f, remVal, needVal)
			g2 := ir.Block{
				Ops: []ir.Operation{subOp, needOp, geOp},
				Term: ir.Terminator{
					Kind:   ir.If,
					Source: termSrc,
					Args:   []ir.Value{geVal},
					Edges: []ir.Edge{
						{Target: unrollID, Args: append([]ir.Value(nil), guardParams...)},
						{Target: ir.BlockID(bi), Args: append([]ir.Value(nil), guardParams...)},
					},
				},
			}
			f.Blocks = append(f.Blocks, g1, g2)
		} else {
			subOp, remVal := mkBin32(0x6b, domLimit, guardParams[ivParamIdx])
			needOp, needVal := mkConst32(need)
			geOp, geVal := mkBin32(0x4f, remVal, needVal)
			guard1Ops = append(guard1Ops, subOp, needOp, geOp)
			g1 := ir.Block{
				Params: guardParams,
				Ops:    guard1Ops,
				Term: ir.Terminator{
					Kind:   ir.If,
					Source: termSrc,
					Args:   []ir.Value{geVal},
					Edges: []ir.Edge{
						{Target: unrollID, Args: append([]ir.Value(nil), guardParams...)},
						{Target: ir.BlockID(bi), Args: append([]ir.Value(nil), guardParams...)},
					},
				},
			}
			f.Blocks = append(f.Blocks, g1)
		}

		// Build unroll block: backedge checks (domLimit - iv_K) >=u need in one branch!
		remKOp, remKVal := mkBin32(0x6b, domLimit, unrollBackArgs[ivParamIdx])
		needKOp, needKVal := mkConst32(need)
		moreOp, moreVal := mkBin32(0x4f, remKVal, needKVal)
		unrollOps = append(unrollOps, remKOp, needKOp, moreOp)
		unrollBlk := ir.Block{
			Params: unrollParams,
			Ops:    unrollOps,
			Term: ir.Terminator{
				Kind:   ir.If,
				Source: termSrc,
				Args:   []ir.Value{moreVal},
				Edges: []ir.Edge{
					{Target: unrollID, Args: unrollBackArgs},
					{Target: tailCheckID},
				},
			},
		}

		// Build tailCheck block: if remK == 0 -> join(unrollExitVals), else -> scalar(unrollBackArgs).
		eqzOp, doneVal := mkEqz32(remKVal)
		unrollExitArgs := make([]ir.Value, len(extVals))
		for ei, ev := range extVals {
			if mv, ok := unrollFinalMap[ev]; ok {
				unrollExitArgs[ei] = mv
			} else {
				unrollExitArgs[ei] = ev
			}
		}
		tailCheckBlk := ir.Block{
			Ops: []ir.Operation{eqzOp},
			Term: ir.Terminator{
				Kind:   ir.If,
				Source: termSrc,
				Args:   []ir.Value{doneVal},
				Edges: []ir.Edge{
					{Target: joinID, Args: unrollExitArgs},
					{Target: ir.BlockID(bi), Args: append([]ir.Value(nil), unrollBackArgs...)},
				},
			},
		}

		// Build join block jumping to original exit edge target with rewritten args.
		origExitEdge := f.Blocks[bi].Term.Edges[exitIdx]
		joinOutArgs := make([]ir.Value, len(origExitEdge.Args))
		for ai, a := range origExitEdge.Args {
			if jp, ok := joinParamOf[a]; ok {
				joinOutArgs[ai] = jp
			} else {
				joinOutArgs[ai] = a
			}
		}
		joinSrc := addSource(f, ir.Source{
			Wasm: module.Instr{Op: 0x0c, Offset: srcOff},
		})
		joinBlk := ir.Block{
			Params: joinParams,
			Term: ir.Terminator{
				Kind:   ir.Jump,
				Source: joinSrc,
				Edges:  []ir.Edge{{Target: origExitEdge.Target, Args: joinOutArgs}},
			},
		}

		// Redirect scalar loop's exit edge to joinID(extVals).
		f.Blocks[bi].Term.Edges[exitIdx] = ir.Edge{
			Target: joinID,
			Args:   append([]ir.Value(nil), extVals...),
		}

		// Rewrite all external uses of extVals (in blocks other than bi and the newly added blocks).
		if len(extVals) != 0 {
			for b2 := 0; b2 < int(guard1ID); b2++ {
				if b2 == bi {
					continue
				}
				b := &f.Blocks[b2]
				for oi := range b.Ops {
					for ai, a := range b.Ops[oi].Args {
						if jp, ok := joinParamOf[a]; ok {
							b.Ops[oi].Args[ai] = jp
						}
					}
				}
				for ai, a := range b.Term.Args {
					if jp, ok := joinParamOf[a]; ok {
						b.Term.Args[ai] = jp
					}
				}
				for ei := range b.Term.Edges {
					for ai, a := range b.Term.Edges[ei].Args {
						if jp, ok := joinParamOf[a]; ok {
							b.Term.Edges[ei].Args[ai] = jp
						}
					}
				}
			}
		}

		f.Blocks = append(f.Blocks, unrollBlk, tailCheckBlk, joinBlk)
		changed = true
	}

	if changed {
		foldChainedAddConsts(f)
		compactFunction(f)
	}
	return changed
}

// foldChainedAddConsts performs a single O(N) pass folding i32.add(i32.add(x, c1), c2)
// into i32.add(x, c1+c2) so unrolled induction-variable updates break serial
// carry chains without re-running full OptimizeIntra.
func foldChainedAddConsts(f *ir.Function) {
	nVals := len(f.Values)
	type addConst struct {
		base ir.Value
		imm  uint32
		ok   bool
	}
	isConst32 := make([]bool, nVals)
	const32 := make([]uint32, nVals)
	adds := make([]addConst, nVals)
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for oi := 0; oi < len(blk.Ops); oi++ {
			op := blk.Ops[oi]
			w := f.Sources[op.Source].Wasm
			if w.Op == 0x41 && len(op.Results) == 1 {
				r := op.Results[0]
				if int(r) < len(isConst32) {
					isConst32[r] = true
					const32[r] = uint32(w.Bits)
				}
				continue
			}
			if w.Op != 0x6a || len(op.Args) != 2 || len(op.Results) != 1 {
				continue
			}
			r := op.Results[0]
			var x ir.Value
			var c uint32
			var hasC bool
			if int(op.Args[1]) < len(isConst32) && isConst32[op.Args[1]] {
				x, c, hasC = op.Args[0], const32[op.Args[1]], true
			} else if int(op.Args[0]) < len(isConst32) && isConst32[op.Args[0]] {
				x, c, hasC = op.Args[1], const32[op.Args[0]], true
			}
			if !hasC {
				continue
			}
			if int(x) < len(adds) && adds[x].ok {
				sum := adds[x].imm + c
				cRes := newValue(f, wasm.I32)
				cSrc := addSource(f, ir.Source{
					Wasm:    module.Instr{Op: 0x41, Bits: uint64(sum), Offset: w.Offset},
					Outputs: []wasm.ValueType{wasm.I32},
				})
				blk.Ops = append(blk.Ops, ir.Operation{})
				copy(blk.Ops[oi+1:], blk.Ops[oi:])
				blk.Ops[oi] = ir.Operation{Source: cSrc, Results: []ir.Value{cRes}}
				oi++
				blk.Ops[oi].Args = []ir.Value{adds[x].base, cRes}
				if int(r) < len(adds) {
					adds[r] = addConst{base: adds[x].base, imm: sum, ok: true}
				}
			} else if int(r) < len(adds) {
				adds[r] = addConst{base: x, imm: c, ok: true}
			}
		}
	}
}
