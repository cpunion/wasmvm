package opt

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

const (
	maxMem2RegLocals = 256
	maxMem2RegBlocks = 4096
)

func isPromotableScalar(t wasm.ValueType) bool {
	return t == wasm.I32 || t == wasm.I64 || t == wasm.F32 || t == wasm.F64
}

// PromoteLocalsToSSA promotes scalar Wasm locals (local.get/local.set/local.tee)
// into pruned SSA block parameters directly on f. Block 0 retains at most one
// seed local.get per live-in parameter and typed zero constants for live-in
// non-parameter locals, keeping f 100% compliant with ir.Verify.
//
// Functions with exception handlers, continuation prompts, entry predecessors,
// or exceeding bounded size/work limits fail closed (return false, leaving f
// unchanged).
func PromoteLocalsToSSA(f *ir.Function, limits Limits) bool {
	if f == nil || len(f.Blocks) == 0 || len(f.Locals) == 0 ||
		len(f.Handlers) != 0 || len(f.Prompts) != 0 ||
		len(f.Locals) > maxMem2RegLocals || len(f.Blocks) > maxMem2RegBlocks ||
		HasStackSwitching(f) {
		return false
	}
	b := budget{remaining: limits.MaxWork}
	if b.remaining == 0 {
		return false
	}
	dom, ok := buildDomTree(f, &b)
	if !ok || dom.predsOff[1] > dom.predsOff[0] {
		return false
	}

	nBlocks := len(f.Blocks)
	nLocals := len(f.Locals)
	words := (nLocals + 63) / 64

	promotable := make([]bool, nLocals)
	anyPromotable := false
	for l, typ := range f.Locals {
		if isPromotableScalar(typ) {
			promotable[l] = true
			anyPromotable = true
		}
	}
	if !anyPromotable {
		return false
	}

	// Step 1: Collect per-block upward-exposed local uses, definite defs, and
	// per-local defining block lists.
	if !b.charge(uint64(nBlocks)*uint64(words)*4 + uint64(nLocals)*4) {
		return false
	}
	useBuf := make([]uint64, nBlocks*words)
	defBuf := make([]uint64, nBlocks*words)
	defBlocks := make([][]ir.BlockID, nLocals)
	hasLocalOp := false
	for _, blkID := range dom.rpo {
		bi := int(blkID)
		blk := &f.Blocks[bi]
		if !b.charge(uint64(len(blk.Ops)) * 2) {
			return false
		}
		use := useBuf[bi*words : (bi+1)*words]
		def := defBuf[bi*words : (bi+1)*words]
		for _, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			if w.Op < 0x20 || w.Op > 0x22 {
				continue
			}
			l := int(w.A)
			if l >= nLocals || !promotable[l] {
				continue
			}
			hasLocalOp = true
			wordIdx, bit := l/64, uint64(1)<<(uint(l)&63)
			if w.Op == 0x20 {
				if def[wordIdx]&bit == 0 {
					use[wordIdx] |= bit
				}
			} else {
				if def[wordIdx]&bit == 0 {
					defBlocks[l] = append(defBlocks[l], blkID)
				}
				def[wordIdx] |= bit
			}
		}
	}
	if !hasLocalOp {
		return false
	}

	// Step 2: Backward local liveness over reachable CFG for pruned SSA.
	liveBuf := make([]uint64, nBlocks*words)
	for _, blkID := range dom.rpo {
		bi := int(blkID)
		copy(liveBuf[bi*words:(bi+1)*words], useBuf[bi*words:(bi+1)*words])
	}
	outScratch := make([]uint64, words)
	for iter := 0; iter < 64; iter++ {
		if !b.charge(uint64(len(dom.rpo)) * uint64(words) * 2) {
			return false
		}
		changed := false
		for ri := len(dom.rpo) - 1; ri >= 0; ri-- {
			bi := int(dom.rpo[ri])
			clear(outScratch)
			for _, e := range f.Blocks[bi].Term.Edges {
				ti := int(e.Target)
				toIn := liveBuf[ti*words : (ti+1)*words]
				for w := 0; w < words; w++ {
					outScratch[w] |= toIn[w]
				}
			}
			use := useBuf[bi*words : (bi+1)*words]
			def := defBuf[bi*words : (bi+1)*words]
			in := liveBuf[bi*words : (bi+1)*words]
			for w := 0; w < words; w++ {
				next := use[w] | (outScratch[w] &^ def[w])
				if next != in[w] {
					in[w] = next
					changed = true
				}
			}
		}
		if !changed {
			break
		}
		if iter == 63 {
			// Conservative fallback: mark all locals live-in everywhere.
			for _, blkID := range dom.rpo {
				bi := int(blkID)
				in := liveBuf[bi*words : (bi+1)*words]
				for w := 0; w < words; w++ {
					in[w] = ^uint64(0)
				}
			}
		}
	}
	isLiveIn := func(bi, l int) bool {
		return liveBuf[bi*words+l/64]&(uint64(1)<<(uint(l)&63)) != 0
	}

	// Step 3: Compute dominance frontiers (Cooper-Harvey-Kennedy).
	df := make([][]ir.BlockID, nBlocks)
	dfSeen := make([]uint32, nBlocks)
	var dfEpoch uint32
	for _, blkID := range dom.rpo {
		if blkID == 0 {
			continue
		}
		start, end := dom.predsOff[blkID], dom.predsOff[blkID+1]
		if end-start < 2 {
			continue
		}
		idomB := dom.idom[blkID]
		dfEpoch++
		for pi := start; pi < end; pi++ {
			runner := dom.preds[pi]
			if dom.rpoNum[runner] < 0 {
				continue
			}
			for runner != idomB && runner != ^ir.BlockID(0) {
				if !b.charge(1) {
					return false
				}
				if dfSeen[runner] != dfEpoch {
					dfSeen[runner] = dfEpoch
					df[runner] = append(df[runner], blkID)
				}
				if runner == 0 {
					break
				}
				runner = dom.idom[runner]
			}
		}
	}

	// Step 4: Iterated dominance frontier phi placement (pruned by liveIn).
	type phiInfo struct {
		local int
		val   ir.Value
	}
	blockPhis := make([][]phiInfo, nBlocks)
	hasPhi := make([]uint32, nBlocks)
	inWork := make([]uint32, nBlocks)
	var worklist []ir.BlockID
	var epoch uint32
	totalPhis := 0
	for l := 0; l < nLocals; l++ {
		if len(defBlocks[l]) == 0 {
			continue
		}
		epoch++
		worklist = worklist[:0]
		for _, bi := range defBlocks[l] {
			inWork[bi] = epoch
			worklist = append(worklist, bi)
		}
		for head := 0; head < len(worklist); head++ {
			cur := worklist[head]
			for _, y := range df[cur] {
				if hasPhi[y] == epoch || !isLiveIn(int(y), l) {
					continue
				}
				if !b.charge(2) {
					return false
				}
				hasPhi[y] = epoch
				v := newValue(f, f.Locals[l])
				f.Blocks[y].Params = append(f.Blocks[y].Params, v)
				blockPhis[y] = append(blockPhis[y], phiInfo{local: l, val: v})
				totalPhis++
				if inWork[y] != epoch {
					inWork[y] = epoch
					worklist = append(worklist, y)
				}
			}
		}
	}

	// Step 5: Seed Block 0 with one local.get per live-in parameter and typed
	// zero constants for live-in non-parameter locals.
	nParams := len(f.Signature.Params)
	var entrySeeds []ir.Operation
	entryVal := make([]ir.Value, nLocals)
	hasEntryVal := make([]bool, nLocals)
	for l := 0; l < nLocals; l++ {
		if !promotable[l] || !isLiveIn(0, l) {
			continue
		}
		typ := f.Locals[l]
		v := newValue(f, typ)
		var src ir.Source
		if l < nParams {
			src = ir.Source{
				Wasm:    module.Instr{Op: 0x20, A: uint32(l)},
				Outputs: []wasm.ValueType{typ},
			}
		} else {
			var op uint32
			switch typ {
			case wasm.I32:
				op = 0x41
			case wasm.I64:
				op = 0x42
			case wasm.F32:
				op = 0x43
			case wasm.F64:
				op = 0x44
			}
			src = ir.Source{
				Wasm:    module.Instr{Op: op},
				Outputs: []wasm.ValueType{typ},
			}
		}
		srcIdx := addSource(f, src)
		entrySeeds = append(entrySeeds, ir.Operation{Source: srcIdx, Results: []ir.Value{v}})
		entryVal[l] = v
		hasEntryVal[l] = true
	}
	seedCount := len(entrySeeds)
	if seedCount != 0 {
		oldOps := f.Blocks[0].Ops
		combined := make([]ir.Operation, 0, seedCount+len(oldOps))
		combined = append(combined, entrySeeds...)
		combined = append(combined, oldOps...)
		f.Blocks[0].Ops = combined
	}

	// Step 6: Iterative dominator-tree DFS rename.
	repl := make([]ir.Value, len(f.Values))
	for i := range repl {
		repl[i] = ir.Value(i)
	}
	resolve := func(v ir.Value) ir.Value {
		cur := v
		for int(cur) < len(repl) && repl[cur] != cur {
			cur = repl[cur]
		}
		for int(v) < len(repl) && repl[v] != cur {
			next := repl[v]
			repl[v] = cur
			v = next
		}
		return cur
	}

	stacks := make([][]ir.Value, nLocals)
	for l := 0; l < nLocals; l++ {
		if hasEntryVal[l] {
			stacks[l] = []ir.Value{entryVal[l]}
		}
	}

	type renameFrame struct {
		blk     ir.BlockID
		child   int32
		entered bool
		pushed  []int
	}
	dfs := make([]renameFrame, 1, min(nBlocks, 64))
	dfs[0] = renameFrame{blk: 0, child: dom.childOff[0]}
	for len(dfs) != 0 {
		frame := &dfs[len(dfs)-1]
		bi := int(frame.blk)
		if !frame.entered {
			frame.entered = true
			blk := &f.Blocks[bi]
			for _, phi := range blockPhis[bi] {
				stacks[phi.local] = append(stacks[phi.local], phi.val)
				frame.pushed = append(frame.pushed, phi.local)
			}
			startOp := 0
			if bi == 0 {
				startOp = seedCount
			}
			kept := blk.Ops[:startOp]
			for oi := startOp; oi < len(blk.Ops); oi++ {
				op := blk.Ops[oi]
				for ai := range op.Args {
					op.Args[ai] = resolve(op.Args[ai])
				}
				w := f.Sources[op.Source].Wasm
				if w.Op >= 0x20 && w.Op <= 0x22 && int(w.A) < nLocals && promotable[w.A] {
					l := int(w.A)
					switch w.Op {
					case 0x20: // local.get
						st := stacks[l]
						val := st[len(st)-1]
						repl[op.Results[0]] = val
						continue
					case 0x21: // local.set
						stacks[l] = append(stacks[l], op.Args[0])
						frame.pushed = append(frame.pushed, l)
						continue
					case 0x22: // local.tee
						val := op.Args[0]
						repl[op.Results[0]] = val
						stacks[l] = append(stacks[l], val)
						frame.pushed = append(frame.pushed, l)
						continue
					}
				}
				kept = append(kept, op)
			}
			blk.Ops = kept
			for ai := range blk.Term.Args {
				blk.Term.Args[ai] = resolve(blk.Term.Args[ai])
			}
			for ei := range blk.Term.Edges {
				edge := &blk.Term.Edges[ei]
				for ai := range edge.Args {
					edge.Args[ai] = resolve(edge.Args[ai])
				}
				if phis := blockPhis[edge.Target]; len(phis) != 0 {
					args := make([]ir.Value, len(edge.Args), len(edge.Args)+len(phis))
					copy(args, edge.Args)
					for _, phi := range phis {
						st := stacks[phi.local]
						args = append(args, st[len(st)-1])
					}
					edge.Args = args
				}
			}
		}
		if frame.child < dom.childOff[bi+1] {
			child := dom.children[frame.child]
			frame.child++
			dfs = append(dfs, renameFrame{blk: child, child: dom.childOff[child]})
			continue
		}
		for i := len(frame.pushed) - 1; i >= 0; i-- {
			l := frame.pushed[i]
			stacks[l] = stacks[l][:len(stacks[l])-1]
		}
		dfs = dfs[:len(dfs)-1]
	}

	// Apply any replacements remaining in values referenced across dominator order
	// (none should remain after dominator-tree DFS, but compactFunction cleans up
	// unused values and unreachable blocks cleanly).
	replaceValues(f, repl)
	compactFunction(f)
	_ = totalPhis
	return true
}

// OptimizeDirectIR promotes scalar Wasm locals to pruned SSA and runs
// intra-procedural SSA optimizations with cross-block GVN and expanded LICM
// enabled (since Direct-IR native codegen does not pin cross-block SSA values
// to canonical 16-byte arena frame slots).
func OptimizeDirectIR(f *ir.Function, info ModuleInfo, limits Limits) bool {
	if f == nil || len(f.Blocks) == 0 || HasStackSwitching(f) {
		return false
	}
	promoted := PromoteLocalsToSSA(f, limits)
	directLimits := limits
	if directLimits.MaxCrossBlockGVN < 256 {
		directLimits.MaxCrossBlockGVN = 256
	}
	if directLimits.MaxLICMHoisted < 64 {
		directLimits.MaxLICMHoisted = 64
	}
	optimized := OptimizeIntra(f, info, directLimits)
	masked := eliminateRedundantPhiMasks(f)
	unrolled := unrollCountedLoops(f, directLimits)
	return promoted || optimized || masked || unrolled
}
