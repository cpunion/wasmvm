package opt

import (
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func protectedTargets(f *ir.Function) []bool {
	prot := make([]bool, len(f.Blocks))
	for _, h := range f.Handlers {
		for _, c := range h.Catches {
			if int(c.Target) < len(prot) {
				prot[c.Target] = true
			}
		}
	}
	for _, cs := range f.Prompts {
		for _, c := range cs {
			if c.Kind == 0 && int(c.Target) < len(prot) {
				prot[c.Target] = true
			}
		}
	}
	return prot
}

func simplifyCFG(f *ir.Function, b *budget) bool {
	changed := false
	for iter := 0; iter < 4 && b.remaining > 0; iter++ {
		step := false
		if foldConstantBranches(f, b) {
			step = true
		}
		if step {
			compactFunction(f)
		}
		prot := protectedTargets(f)
		if b.remaining > 0 && eliminateTrivialParams(f, prot, b) {
			step = true
		}
		if b.remaining > 0 && threadEmptyJumps(f, prot, b) {
			step = true
			compactFunction(f)
			prot = protectedTargets(f)
		}
		if b.remaining > 0 && mergeLinearBlocks(f, prot, b) {
			step = true
			compactFunction(f)
		}
		if !step {
			break
		}
		changed = true
	}
	return changed
}

func foldConstantBranches(f *ir.Function, b *budget) bool {
	if !b.charge(uint64(len(f.Values)) + uint64(len(f.Blocks))*2) {
		return false
	}
	constKind := make([]byte, len(f.Values)) // 1 = i32.const, 2 = ref.null
	constVal := make([]uint64, len(f.Values))
	for bi := range f.Blocks {
		for _, op := range f.Blocks[bi].Ops {
			if len(op.Results) != 1 {
				continue
			}
			w := f.Sources[op.Source].Wasm
			switch w.Op {
			case 0x41:
				constKind[op.Results[0]] = 1
				constVal[op.Results[0]] = uint64(uint32(w.Bits))
			case 0xd0:
				constKind[op.Results[0]] = 2
			}
		}
	}
	changed := false
	jumpSrc := func(orig uint32) uint32 {
		return addSource(f, ir.Source{
			Wasm: module.Instr{Op: 0xc, Offset: f.Sources[orig].Wasm.Offset},
		})
	}
	for bi := range f.Blocks {
		t := &f.Blocks[bi].Term
		switch t.Kind {
		case ir.If:
			if len(t.Args) == 1 && len(t.Edges) == 2 {
				cond := t.Args[0]
				if constKind[cond] == 1 {
					edge := t.Edges[1]
					if uint32(constVal[cond]) != 0 {
						edge = t.Edges[0]
					}
					*t = ir.Terminator{Kind: ir.Jump, Source: jumpSrc(t.Source), Edges: []ir.Edge{edge}}
					changed = true
				} else if t.Edges[0].Target == t.Edges[1].Target && slices.Equal(t.Edges[0].Args, t.Edges[1].Args) {
					*t = ir.Terminator{Kind: ir.Jump, Source: jumpSrc(t.Source), Edges: []ir.Edge{t.Edges[0]}}
					changed = true
				}
			}
		case ir.Table:
			if len(t.Args) == 1 && len(t.Edges) > 0 && constKind[t.Args[0]] == 1 {
				idx := uint32(constVal[t.Args[0]])
				if int(idx) >= len(t.Edges) {
					idx = uint32(len(t.Edges) - 1)
				}
				*t = ir.Terminator{Kind: ir.Jump, Source: jumpSrc(t.Source), Edges: []ir.Edge{t.Edges[idx]}}
				changed = true
			}
		case ir.IfNull:
			if len(t.Args) == 1 && len(t.Edges) == 2 {
				arg := t.Args[0]
				if constKind[arg] == 2 {
					*t = ir.Terminator{Kind: ir.Jump, Source: jumpSrc(t.Source), Edges: []ir.Edge{t.Edges[0]}}
					changed = true
				} else if !f.Values[arg].Nullable() {
					// Value is already non-null; verify edge target param types match.
					edge := t.Edges[1]
					target := &f.Blocks[edge.Target]
					typesOK := len(edge.Args) == len(target.Params)
					for i := 0; typesOK && i < len(edge.Args); i++ {
						if f.Values[edge.Args[i]] != f.Values[target.Params[i]] {
							typesOK = false
						}
					}
					if typesOK {
						*t = ir.Terminator{Kind: ir.Jump, Source: jumpSrc(t.Source), Edges: []ir.Edge{edge}}
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func eliminateTrivialParams(f *ir.Function, protected []bool, b *budget) bool {
	hasParams := false
	for bi := 1; bi < len(f.Blocks); bi++ {
		if !protected[bi] && len(f.Blocks[bi].Params) != 0 {
			hasParams = true
			break
		}
	}
	if !hasParams {
		return false
	}
	dom, ok := buildDomTree(f, b)
	if !ok {
		return false
	}
	if !b.charge(uint64(len(f.Values))*3 + uint64(len(f.Blocks))*2) {
		return false
	}
	defBlock := make([]ir.BlockID, len(f.Values))
	uses := make([]uint32, len(f.Values))
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for _, p := range blk.Params {
			defBlock[p] = ir.BlockID(bi)
		}
		for _, op := range blk.Ops {
			for _, a := range op.Args {
				uses[a]++
			}
			for _, r := range op.Results {
				defBlock[r] = ir.BlockID(bi)
			}
		}
		for _, a := range blk.Term.Args {
			uses[a]++
		}
		for _, e := range blk.Term.Edges {
			for _, a := range e.Args {
				uses[a]++
			}
		}
	}

	// Collect incoming normal edges per block.
	type edgeRef struct {
		block ir.BlockID
		edge  int
	}
	inEdges := make([][]edgeRef, len(f.Blocks))
	for bi := range f.Blocks {
		if dom.rpoNum[bi] < 0 {
			continue
		}
		for ei, e := range f.Blocks[bi].Term.Edges {
			inEdges[e.Target] = append(inEdges[e.Target], edgeRef{block: ir.BlockID(bi), edge: ei})
		}
	}

	repl := make([]ir.Value, len(f.Values))
	for i := range repl {
		repl[i] = ir.Value(i)
	}
	changed := false
	for bi := 1; bi < len(f.Blocks); bi++ {
		if protected[bi] || dom.rpoNum[bi] < 0 {
			continue
		}
		blk := &f.Blocks[bi]
		if len(blk.Params) == 0 || len(inEdges[bi]) == 0 {
			continue
		}
		var keep []bool
		for pi, p := range blk.Params {
			drop := false
			if uses[p] == 0 {
				drop = true
			} else {
				const unset = ^ir.Value(0)
				same := unset
				uniform := true
				for _, ref := range inEdges[bi] {
					arg := f.Blocks[ref.block].Term.Edges[ref.edge].Args[pi]
					if arg == p {
						continue
					}
					if same == unset {
						same = arg
					} else if same != arg {
						uniform = false
						break
					}
				}
				if uniform && same != unset && f.Values[same] == f.Values[p] && dom.dominates(defBlock[same], ir.BlockID(bi)) {
					repl[p] = same
					drop = true
				}
			}
			if drop {
				if keep == nil {
					keep = make([]bool, len(blk.Params))
					for k := 0; k < pi; k++ {
						keep[k] = true
					}
				}
				changed = true
			} else if keep != nil {
				keep[pi] = true
			}
		}
		if keep != nil {
			newParams := blk.Params[:0]
			for pi, p := range blk.Params {
				if keep[pi] {
					newParams = append(newParams, p)
				}
			}
			blk.Params = newParams
			for _, ref := range inEdges[bi] {
				e := &f.Blocks[ref.block].Term.Edges[ref.edge]
				newArgs := e.Args[:0]
				for pi, a := range e.Args {
					if keep[pi] {
						newArgs = append(newArgs, a)
					}
				}
				e.Args = newArgs
			}
		}
	}
	if changed {
		replaceValues(f, repl)
	}
	return changed
}

func threadEmptyJumps(f *ir.Function, protected []bool, b *budget) bool {
	if !b.charge(uint64(len(f.Blocks))*4 + uint64(len(f.Values))) {
		return false
	}
	// Count total uses of every value so we never bypass a jump block whose
	// block parameters are referenced directly in dominated blocks.
	totalUses := make([]uint32, len(f.Values))
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for _, op := range blk.Ops {
			for _, a := range op.Args {
				totalUses[a]++
			}
		}
		for _, a := range blk.Term.Args {
			totalUses[a]++
		}
		for _, e := range blk.Term.Edges {
			for _, a := range e.Args {
				totalUses[a]++
			}
		}
	}
	isEmptyJump := make([]bool, len(f.Blocks))
	anyEmpty := false
	for bi := 1; bi < len(f.Blocks); bi++ {
		blk := &f.Blocks[bi]
		if protected[bi] || len(blk.Ops) != 0 || blk.Term.Kind != ir.Jump || len(blk.Term.Edges) != 1 || blk.Term.Edges[0].Target == ir.BlockID(bi) {
			continue
		}
		if len(blk.Params) != 0 {
			edgeArgs := blk.Term.Edges[0].Args
			paramsOnlyInEdge := true
			for _, mp := range blk.Params {
				inEdge := uint32(0)
				for _, ea := range edgeArgs {
					if ea == mp {
						inEdge++
					}
				}
				if totalUses[mp] != inEdge {
					paramsOnlyInEdge = false
					break
				}
			}
			if !paramsOnlyInEdge {
				continue
			}
		}
		isEmptyJump[bi] = true
		anyEmpty = true
	}
	if !anyEmpty {
		return false
	}
	changed := false
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		// Do not thread through IfCast/IfNull whose edges perform type refinement.
		if blk.Term.Kind == ir.IfCast || blk.Term.Kind == ir.IfNull {
			continue
		}
		for ei := range blk.Term.Edges {
			e := &blk.Term.Edges[ei]
			if !isEmptyJump[e.Target] {
				continue
			}
			// Walk at most 8 hops to avoid cycles of empty jump blocks.
			curTarget := e.Target
			curArgs := e.Args
			hops := 0
			for hops < 8 && isEmptyJump[curTarget] {
				mid := &f.Blocks[curTarget]
				next := mid.Term.Edges[0]
				if next.Target == curTarget {
					break
				}
				var mapped []ir.Value
				if len(next.Args) != 0 {
					mapped = make([]ir.Value, len(next.Args))
					for ai, na := range next.Args {
						mapped[ai] = na
						for pi, mp := range mid.Params {
							if na == mp {
								mapped[ai] = curArgs[pi]
								break
							}
						}
					}
				}
				curTarget = next.Target
				curArgs = mapped
				hops++
			}
			if hops > 0 && curTarget != e.Target {
				e.Target = curTarget
				e.Args = curArgs
				changed = true
			}
		}
	}
	return changed
}

func mergeLinearBlocks(f *ir.Function, protected []bool, b *budget) bool {
	if !b.charge(uint64(len(f.Blocks)) * 4) {
		return false
	}
	predCount := make([]uint32, len(f.Blocks))
	for bi := range f.Blocks {
		f.Successors(f.Blocks[bi], func(target ir.BlockID) {
			predCount[target]++
		})
	}
	merged := make([]bool, len(f.Blocks))
	repl := make([]ir.Value, len(f.Values))
	for i := range repl {
		repl[i] = ir.Value(i)
	}
	changed := false
	for bi := range f.Blocks {
		if merged[bi] {
			continue
		}
		for {
			b1 := &f.Blocks[bi]
			if b1.Term.Kind != ir.Jump || len(b1.Term.Edges) != 1 {
				break
			}
			edge := b1.Term.Edges[0]
			target := edge.Target
			if target == 0 || int(target) == bi || merged[target] || protected[target] || predCount[target] != 1 {
				break
			}
			b2 := &f.Blocks[target]
			if b1.Handler != b2.Handler {
				break
			}
			typesOK := len(edge.Args) == len(b2.Params)
			for i := 0; typesOK && i < len(edge.Args); i++ {
				if f.Values[edge.Args[i]] != f.Values[b2.Params[i]] {
					typesOK = false
				}
			}
			if !typesOK {
				break
			}
			for i, p := range b2.Params {
				repl[p] = edge.Args[i]
			}
			b1.Ops = append(b1.Ops, b2.Ops...)
			b1.Term = b2.Term
			b2.Params = nil
			b2.Ops = nil
			b2.Term = ir.Terminator{}
			merged[target] = true
			changed = true
		}
	}
	if changed {
		replaceValues(f, repl)
	}
	return changed
}

// compactFunction removes unreachable blocks, prunes dead values and remaps
// block IDs, value IDs, handlers, and prompts densely so f satisfies ir.Verify.
func compactFunction(f *ir.Function) {
	nBlocks := len(f.Blocks)
	if nBlocks == 0 {
		return
	}
	seen := make([]bool, nBlocks)
	seen[0] = true
	queue := make([]ir.BlockID, 1, min(nBlocks, 64))
	queue[0] = 0
	for head := 0; head < len(queue); head++ {
		blk := f.Blocks[queue[head]]
		f.Successors(blk, func(target ir.BlockID) {
			if !seen[target] {
				seen[target] = true
				queue = append(queue, target)
			}
		})
	}

	blockMap := make([]ir.BlockID, nBlocks)
	const invalidBlock = ^ir.BlockID(0)
	for i := range blockMap {
		blockMap[i] = invalidBlock
	}
	newBlocks := make([]ir.Block, 0, len(queue))
	for bi := 0; bi < nBlocks; bi++ {
		if seen[bi] {
			blockMap[bi] = ir.BlockID(len(newBlocks))
			newBlocks = append(newBlocks, f.Blocks[bi])
		}
	}

	// Compact handlers reachable from surviving blocks and their parent chains.
	if len(f.Handlers) != 0 {
		usedH := make([]bool, len(f.Handlers))
		for bi := range newBlocks {
			for h := newBlocks[bi].Handler; h != 0; h = f.Handlers[h-1].Parent {
				if usedH[h-1] {
					break
				}
				usedH[h-1] = true
			}
		}
		hMap := make([]uint32, len(f.Handlers))
		newHandlers := make([]ir.Handler, 0, len(f.Handlers))
		for hi, h := range f.Handlers {
			if !usedH[hi] {
				continue
			}
			ch := ir.Handler{
				Catches: make([]ir.Catch, len(h.Catches)),
			}
			if h.Parent != 0 {
				ch.Parent = hMap[h.Parent-1]
			}
			for ci, c := range h.Catches {
				c.Target = blockMap[c.Target]
				ch.Catches[ci] = c
			}
			newHandlers = append(newHandlers, ch)
			hMap[hi] = uint32(len(newHandlers))
		}
		for bi := range newBlocks {
			if newBlocks[bi].Handler != 0 {
				newBlocks[bi].Handler = hMap[newBlocks[bi].Handler-1]
			}
		}
		f.Handlers = newHandlers
	}

	// Remap edge targets and compute dense value numbering in a single pass.
	valMap := make([]ir.Value, len(f.Values))
	const invalidVal = ^ir.Value(0)
	for i := range valMap {
		valMap[i] = invalidVal
	}
	newValues := make([]wasm.ValueType, 0, len(f.Values))
	allocVal := func(old ir.Value) ir.Value {
		if valMap[old] == invalidVal {
			valMap[old] = ir.Value(len(newValues))
			newValues = append(newValues, f.Values[old])
		}
		return valMap[old]
	}
	for bi := range newBlocks {
		blk := &newBlocks[bi]
		for pi, p := range blk.Params {
			blk.Params[pi] = allocVal(p)
		}
		for oi := range blk.Ops {
			for ri, r := range blk.Ops[oi].Results {
				blk.Ops[oi].Results[ri] = allocVal(r)
			}
		}
		for ei := range blk.Term.Edges {
			blk.Term.Edges[ei].Target = blockMap[blk.Term.Edges[ei].Target]
		}
	}
	for bi := range newBlocks {
		blk := &newBlocks[bi]
		for oi := range blk.Ops {
			for ai, a := range blk.Ops[oi].Args {
				blk.Ops[oi].Args[ai] = valMap[a]
			}
		}
		for ai, a := range blk.Term.Args {
			blk.Term.Args[ai] = valMap[a]
		}
		for ei := range blk.Term.Edges {
			for ai, a := range blk.Term.Edges[ei].Args {
				blk.Term.Edges[ei].Args[ai] = valMap[a]
			}
		}
	}
	f.Blocks = newBlocks
	f.Values = newValues
	compactLocals(f)
}

// compactLocals removes unused non-parameter locals and densely remaps
// local.get/local.set/local.tee indices so dead locals (especially after
// inlining and dead-store elimination) do not inflate frame slot counts.
func compactLocals(f *ir.Function) {
	nParams := len(f.Signature.Params)
	nLocals := len(f.Locals)
	if nLocals <= nParams {
		return
	}
	used := make([]bool, nLocals)
	for i := 0; i < nParams; i++ {
		used[i] = true
	}
	for bi := range f.Blocks {
		for _, op := range f.Blocks[bi].Ops {
			w := f.Sources[op.Source].Wasm
			if (w.Op == 0x20 || w.Op == 0x21 || w.Op == 0x22) && int(w.A) < nLocals {
				used[w.A] = true
			}
		}
	}
	keptCount := nParams
	for i := nParams; i < nLocals; i++ {
		if used[i] {
			keptCount++
		}
	}
	if keptCount == nLocals {
		return
	}
	remap := make([]uint32, nLocals)
	newLocals := make([]wasm.ValueType, 0, keptCount)
	for i := 0; i < nLocals; i++ {
		if used[i] {
			remap[i] = uint32(len(newLocals))
			newLocals = append(newLocals, f.Locals[i])
		}
	}
	newSources := append([]ir.Source(nil), f.Sources...)
	remappedSrc := make([]bool, len(newSources))
	for bi := range f.Blocks {
		for _, op := range f.Blocks[bi].Ops {
			srcIdx := op.Source
			if remappedSrc[srcIdx] {
				continue
			}
			w := &newSources[srcIdx].Wasm
			if (w.Op == 0x20 || w.Op == 0x21 || w.Op == 0x22) && int(w.A) < nLocals {
				w.A = remap[w.A]
				remappedSrc[srcIdx] = true
			}
		}
	}
	f.Sources = newSources
	f.Locals = newLocals
}
