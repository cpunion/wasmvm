package opt

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// InlinePlan summarizes module-wide direct call relationships and identifies
// non-recursive functions eligible for SSA-level multi-block inlining.
type InlinePlan struct {
	Candidate         []bool
	SingleCaller      []bool
	CallerCount       []int
	HasInlineableCall []bool
	CalleesOf         [][]uint32 // deduplicated candidate callee def-indices per caller
}

// PlanInlining scans def.Functions once to build the direct same-module call
// graph, exclude recursive SCCs and stack-switching functions, and pick bounded
// inline candidates together with exact caller refcounts for streaming cache eviction.
func PlanInlining(def *module.Module, importedFuncs uint32, limits Limits) *InlinePlan {
	return PlanInliningWithFeatures(def, importedFuncs, 0, limits)
}

// PlanInliningWithFeatures supports both materialized Body and deferred RawBody
// functions using a single reused decode scratch buffer.
func PlanInliningWithFeatures(def *module.Module, importedFuncs uint32, features wasm.Features, limits Limits) *InlinePlan {
	n := len(def.Functions)
	plan := &InlinePlan{
		Candidate:         make([]bool, n),
		SingleCaller:      make([]bool, n),
		CallerCount:       make([]int, n),
		HasInlineableCall: make([]bool, n),
		CalleesOf:         make([][]uint32, n),
	}
	if n == 0 || limits.MaxInlineCalleeOps <= 0 {
		return plan
	}
	adj := make([][]uint32, n)
	hasStack := make([]bool, n)
	selfRec := make([]bool, n)
	totalSites := make([]int, n)
	seen := make([]uint32, n)
	for i := range def.Functions {
		epoch := uint32(i) + 1
		f := &def.Functions[i]
		scanInstr := func(_ int, in module.Instr) error {
			if in.Op >= 0xe0 && in.Op <= 0xe6 {
				hasStack[i] = true
			}
			if (in.Op == 0x10 || in.Op == 0x12) && in.A >= importedFuncs {
				callee := int(in.A - importedFuncs)
				if callee >= 0 && callee < n {
					totalSites[callee]++
					if callee == i {
						selfRec[i] = true
					}
					if seen[callee] != epoch {
						seen[callee] = epoch
						adj[i] = append(adj[i], uint32(callee))
					}
				}
			}
			return nil
		}
		if len(f.Body) != 0 || len(f.RawBody) == 0 {
			for pc, in := range f.Body {
				_ = scanInstr(pc, in)
			}
		} else if err := decode.DecodeBodyStream(def, f, features, scanInstr); err != nil {
			hasStack[i] = true
		}
	}

	// Iterative Tarjan SCC to detect mutual recursion.
	index := make([]int32, n)
	low := make([]int32, n)
	onStack := make([]bool, n)
	inCycle := make([]bool, n)
	for i := range index {
		index[i] = -1
	}
	var tarjanStack []int
	nextIdx := int32(0)
	type frame struct {
		u int
		e int
	}
	var callStack []frame
	for start := 0; start < n; start++ {
		if index[start] != -1 {
			continue
		}
		index[start], low[start] = nextIdx, nextIdx
		nextIdx++
		tarjanStack = append(tarjanStack, start)
		onStack[start] = true
		callStack = append(callStack, frame{u: start})
		for len(callStack) != 0 {
			top := &callStack[len(callStack)-1]
			u := top.u
			if top.e < len(adj[u]) {
				v := int(adj[u][top.e])
				top.e++
				if index[v] == -1 {
					index[v], low[v] = nextIdx, nextIdx
					nextIdx++
					tarjanStack = append(tarjanStack, v)
					onStack[v] = true
					callStack = append(callStack, frame{u: v})
				} else if onStack[v] && index[v] < low[u] {
					low[u] = index[v]
				}
				continue
			}
			callStack = callStack[:len(callStack)-1]
			if len(callStack) != 0 {
				parent := callStack[len(callStack)-1].u
				if low[u] < low[parent] {
					low[parent] = low[u]
				}
			}
			if low[u] == index[u] {
				count := 0
				var members []int
				for {
					w := tarjanStack[len(tarjanStack)-1]
					tarjanStack = tarjanStack[:len(tarjanStack)-1]
					onStack[w] = false
					members = append(members, w)
					count++
					if w == u {
						break
					}
				}
				if count > 1 {
					for _, m := range members {
						inCycle[m] = true
					}
				}
			}
		}
	}

	for i := 0; i < n; i++ {
		if hasStack[i] || selfRec[i] || inCycle[i] {
			continue
		}
		bodyLen := def.Functions[i].InstrCount()
		if bodyLen == 0 {
			continue
		}
		if bodyLen <= limits.MaxInlineCalleeOps || (totalSites[i] == 1 && bodyLen <= limits.MaxInlineSingleCallerOps) {
			plan.Candidate[i] = true
			if totalSites[i] == 1 {
				plan.SingleCaller[i] = true
			}
		}
	}

	// Transitive candidate reachability up to MaxInlineDepth so streaming cache
	// refcounts keep transitive callees alive until all callers finish.
	maxDepth := limits.MaxInlineDepth
	if maxDepth < 1 {
		maxDepth = 1
	}
	visited := make([]uint32, n)
	type bfsItem struct {
		node  uint32
		depth int
	}
	var queue []bfsItem
	for i := 0; i < n; i++ {
		if hasStack[i] {
			continue
		}
		epoch := uint32(i) + 1
		queue = queue[:0]
		for _, callee := range adj[i] {
			if plan.Candidate[callee] && visited[callee] != epoch {
				visited[callee] = epoch
				queue = append(queue, bfsItem{node: callee, depth: 1})
			}
		}
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			plan.HasInlineableCall[i] = true
			plan.CallerCount[cur.node]++
			plan.CalleesOf[i] = append(plan.CalleesOf[i], cur.node)
			if cur.depth < maxDepth {
				for _, sub := range adj[cur.node] {
					if plan.Candidate[sub] && visited[sub] != epoch {
						visited[sub] = epoch
						queue = append(queue, bfsItem{node: sub, depth: cur.depth + 1})
					}
				}
			}
		}
	}
	return plan
}

// CalleeProvider returns a read-only IR snapshot of defined function defIdx
// together with its canonical slot count, single-caller flag, and transitive
// inline frame/slot depths.
type CalleeProvider func(defIdx uint32) (fn *ir.Function, canonicalSlots uint32, singleCaller bool, inlFrames uint32, inlSlots uint32, ok bool)

func funcOpCount(f *ir.Function) int {
	total := 0
	for bi := range f.Blocks {
		total += len(f.Blocks[bi].Ops) + 1
	}
	return total
}

func hasTailCall(f *ir.Function) bool {
	for bi := range f.Blocks {
		if f.Blocks[bi].Term.Kind == ir.TailCall {
			return true
		}
	}
	return false
}

func hasNormalReturn(f *ir.Function) bool {
	for bi := range f.Blocks {
		k := f.Blocks[bi].Term.Kind
		if k == ir.Return || k == ir.TailCall {
			return true
		}
	}
	return false
}

func isColdCallBlock(f *ir.Function, bi int) bool {
	blk := &f.Blocks[bi]
	if blk.Term.Kind == ir.Trap || blk.Term.Kind == ir.Throw {
		return true
	}
	if blk.Term.Kind == ir.Jump && len(blk.Term.Edges) == 1 {
		t := blk.Term.Edges[0].Target
		if int(t) < len(f.Blocks) {
			tb := &f.Blocks[t]
			if len(tb.Ops) <= 4 && (tb.Term.Kind == ir.Trap || tb.Term.Kind == ir.Throw) {
				return true
			}
		}
	}
	return false
}

func markLoopBlocks(f *ir.Function) []bool {
	inLoop := make([]bool, len(f.Blocks))
	if len(f.Blocks) < 2 {
		return inLoop
	}
	b := budget{remaining: uint64(len(f.Blocks))*32 + 1024}
	dom, ok := buildDomTree(f, &b)
	if !ok {
		return inLoop
	}
	var queue []ir.BlockID
	for bi := range f.Blocks {
		if dom.rpoNum[bi] < 0 {
			continue
		}
		tail := ir.BlockID(bi)
		for _, e := range f.Blocks[bi].Term.Edges {
			hdr := e.Target
			if !dom.dominates(hdr, tail) {
				continue
			}
			inLoop[hdr] = true
			if !inLoop[tail] {
				inLoop[tail] = true
				queue = append(queue[:0], tail)
				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					for pi := dom.predsOff[cur]; pi < dom.predsOff[cur+1]; pi++ {
						p := dom.preds[pi]
						if p != hdr && dom.rpoNum[p] >= 0 && !inLoop[p] {
							inLoop[p] = true
							queue = append(queue, p)
						}
					}
				}
			}
		}
	}
	return inLoop
}

// InlineFunction expands direct same-module call (0x10) and return_call (0x12)
// sites in caller using multi-block SSA splicing. Cold/trapping call sites and
// non-returning callees (such as panic/bounds-check helpers) are never inlined.
func InlineFunction(caller *ir.Function, info ModuleInfo, getCallee CalleeProvider, limits Limits) (changed bool, inlineFrames uint32, inlineSlots uint32) {
	if caller == nil || len(caller.Blocks) == 0 || HasStackSwitching(caller) || getCallee == nil {
		return false, 0, 0
	}
	if limits.MaxInlineDepth <= 0 || limits.MaxInlineCallerOps <= 0 {
		return false, 0, 0
	}
	origOps := funcOpCount(caller)
	totalOps := origOps
	maxCallerOps := min(limits.MaxInlineCallerOps, max(origOps*2, origOps+128))
	if totalOps >= maxCallerOps {
		return false, 0, 0
	}
	inLoop := markLoopBlocks(caller)

	// Track inline nesting depth, logical extra call frames, and logical extra
	// slot footprint per block. Iterating bi over growing caller.Blocks visits
	// continuation blocks at the same inlineDepth (handling multiple sequential
	// calls in one block) and callee blocks at inlineDepth+1 up to MaxInlineDepth.
	inlineDepth := make([]int, len(caller.Blocks))
	frameDepth := make([]uint32, len(caller.Blocks))
	slotDepth := make([]uint32, len(caller.Blocks))

	for bi := 0; bi < len(caller.Blocks) && totalOps < maxCallerOps; bi++ {
		if inlineDepth[bi] >= limits.MaxInlineDepth || isColdCallBlock(caller, bi) {
			continue
		}
		blk := &caller.Blocks[bi]
		// Detect whether bi is a tight single-block self-loop header; avoid
		// turning it multi-block so codegen's single-block nativeLoop survives.
		isSelfLoop := false
		for _, e := range blk.Term.Edges {
			if e.Target == ir.BlockID(bi) {
				isSelfLoop = true
				break
			}
		}
		hotSite := inLoop[bi]

		// 1. Check for a direct 0x10 call op inside block bi.
		inlinedOp := false
		for oi := 0; oi < len(blk.Ops); oi++ {
			op := blk.Ops[oi]
			w := caller.Sources[op.Source].Wasm
			if w.Op != 0x10 || w.A < info.ImportedFunctions {
				continue
			}
			defIdx := w.A - info.ImportedFunctions
			callee, canonSlots, singleCaller, cInlFrames, cInlSlots, ok := getCallee(defIdx)
			if !ok || callee == nil || len(callee.Blocks) == 0 || HasStackSwitching(callee) {
				continue
			}
			if hasTailCall(callee) || !hasNormalReturn(callee) {
				// Never splice TailCall into non-tail 0x10, and never inline
				// non-returning panic/trap helpers.
				continue
			}
			cOps := funcOpCount(callee)
			// Only inline at loop sites (hot), single-caller helpers, or tiny
			// single-block helpers (<= 12 ops) so cold straight-line callers do
			// not bloat frame slots or I-cache.
			tinyLeaf := len(callee.Blocks) <= 2 && cOps <= 12
			if !hotSite && !singleCaller && !tinyLeaf {
				continue
			}
			if hotSite && !singleCaller && cOps > limits.MaxInlineCalleeOps {
				continue
			}
			if !hotSite && singleCaller && cOps > limits.MaxInlineSingleCallerOps {
				continue
			}
			if totalOps+cOps > maxCallerOps {
				continue
			}
			if isSelfLoop && (len(callee.Blocks) > 1 || len(blk.Ops)+cOps > 220) {
				continue
			}
			curInl, curFrames, curSlots := inlineDepth[bi], frameDepth[bi], slotDepth[bi]
			spliceCall(caller, bi, oi, callee, false)
			// Continuation block inherits bi's depths; spliced callee blocks add +1.
			inLoop = append(inLoop, hotSite)
			inlineDepth = append(inlineDepth, curInl)
			frameDepth = append(frameDepth, curFrames)
			slotDepth = append(slotDepth, curSlots)
			childInl := curInl + 1
			childFrames := curFrames + 1
			childSlots := curSlots + canonSlots
			for range callee.Blocks {
				inLoop = append(inLoop, hotSite)
				inlineDepth = append(inlineDepth, childInl)
				frameDepth = append(frameDepth, childFrames)
				slotDepth = append(slotDepth, childSlots)
			}
			totalOps += cOps
			if fNeeded := childFrames + cInlFrames; fNeeded > inlineFrames {
				inlineFrames = fNeeded
			}
			if sNeeded := childSlots + cInlSlots; sNeeded > inlineSlots {
				inlineSlots = sNeeded
			}
			changed = true
			inlinedOp = true
			// Continuation block was appended and will be visited later in this loop.
			break
		}
		if inlinedOp {
			continue
		}

		// 2. Check for a direct 0x12 return_call terminator at end of block bi.
		blk = &caller.Blocks[bi]
		if blk.Term.Kind == ir.TailCall {
			w := caller.Sources[blk.Term.Source].Wasm
			if w.Op == 0x12 && w.A >= info.ImportedFunctions {
				defIdx := w.A - info.ImportedFunctions
				callee, canonSlots, singleCaller, cInlFrames, cInlSlots, ok := getCallee(defIdx)
				if !ok || callee == nil || len(callee.Blocks) == 0 || HasStackSwitching(callee) || !hasNormalReturn(callee) {
					continue
				}
				cOps := funcOpCount(callee)
				tinyLeaf := len(callee.Blocks) <= 2 && cOps <= 12
				if !hotSite && !singleCaller && !tinyLeaf {
					continue
				}
				if hotSite && !singleCaller && cOps > limits.MaxInlineCalleeOps {
					continue
				}
				if !hotSite && singleCaller && cOps > limits.MaxInlineSingleCallerOps {
					continue
				}
				if totalOps+cOps > maxCallerOps {
					continue
				}
				curInl, curFrames, curSlots := inlineDepth[bi], frameDepth[bi], slotDepth[bi]
				spliceCall(caller, bi, -1, callee, true)
				// Tail call replaces the current frame (no extra frame depth).
				for range callee.Blocks {
					inLoop = append(inLoop, hotSite)
					inlineDepth = append(inlineDepth, curInl+1)
					frameDepth = append(frameDepth, curFrames)
					slotDepth = append(slotDepth, curSlots+canonSlots)
				}
				totalOps += cOps
				if fNeeded := curFrames + cInlFrames; fNeeded > inlineFrames {
					inlineFrames = fNeeded
				}
				if sNeeded := curSlots + canonSlots + cInlSlots; sNeeded > inlineSlots {
					inlineSlots = sNeeded
				}
				changed = true
			}
		}
	}
	if changed {
		compactFunction(caller)
	}
	return changed, inlineFrames, inlineSlots
}

func emitZeroLocal(f *ir.Function, ops *[]ir.Operation, localIdx uint32, typ wasm.ValueType, offset uint64) {
	if typ.IsReference() && !typ.Nullable() {
		// Non-nullable reference locals are guaranteed definite-assigned before read.
		return
	}
	var src ir.Source
	switch {
	case typ == wasm.I32:
		src = ir.Source{Wasm: module.Instr{Op: 0x41, Bits: 0, Offset: offset}, Outputs: []wasm.ValueType{typ}}
	case typ == wasm.I64:
		src = ir.Source{Wasm: module.Instr{Op: 0x42, Bits: 0, Offset: offset}, Outputs: []wasm.ValueType{typ}}
	case typ == wasm.F32:
		src = ir.Source{Wasm: module.Instr{Op: 0x43, Bits: 0, Offset: offset}, Outputs: []wasm.ValueType{typ}}
	case typ == wasm.F64:
		src = ir.Source{Wasm: module.Instr{Op: 0x44, Bits: 0, Offset: offset}, Outputs: []wasm.ValueType{typ}}
	case typ == wasm.V128:
		src = ir.Source{Wasm: module.Instr{Op: 0xfd000c, Offset: offset}, Outputs: []wasm.ValueType{typ}}
	case typ.IsReference():
		src = ir.Source{Wasm: module.Instr{Op: 0xd0, A: uint32(typ), Bits: uint64(typ), Offset: offset}, Outputs: []wasm.ValueType{typ}}
	default:
		return
	}
	zeroVal := newValue(f, typ)
	zeroSrc := addSource(f, src)
	*ops = append(*ops, ir.Operation{Source: zeroSrc, Results: []ir.Value{zeroVal}})
	setSrc := addSource(f, ir.Source{
		Wasm:   module.Instr{Op: 0x21, A: localIdx, Offset: offset},
		Inputs: []wasm.ValueType{typ},
	})
	*ops = append(*ops, ir.Operation{Source: setSrc, Args: []ir.Value{zeroVal}})
}

// spliceCall splices callee's IR into caller at block bi (either at op index oi
// for 0x10 call, or replacing the terminator for 0x12 return_call when tail==true).
func spliceCall(caller *ir.Function, bi, oi int, callee *ir.Function, tail bool) {
	callerBlk := caller.Blocks[bi]
	callerHandler := callerBlk.Handler

	var callArgs []ir.Value
	var callResults []ir.Value
	var callOffset uint64
	if tail {
		callArgs = append([]ir.Value(nil), callerBlk.Term.Args...)
		callOffset = caller.Sources[callerBlk.Term.Source].Wasm.Offset
	} else {
		callOp := callerBlk.Ops[oi]
		callArgs = append([]ir.Value(nil), callOp.Args...)
		callResults = append([]ir.Value(nil), callOp.Results...)
		callOffset = caller.Sources[callOp.Source].Wasm.Offset
	}

	// 1. Append callee locals.
	localBase := uint32(len(caller.Locals))
	caller.Locals = append(caller.Locals, callee.Locals...)

	// 2. Append cloned callee sources with local indices remapped by +localBase.
	srcBase := uint32(len(caller.Sources))
	for _, s := range callee.Sources {
		if s.Wasm.Op == 0x20 || s.Wasm.Op == 0x21 || s.Wasm.Op == 0x22 {
			s.Wasm.A += localBase
		}
		caller.Sources = append(caller.Sources, s)
	}

	// 3. Append callee SSA value types.
	valBase := ir.Value(len(caller.Values))
	caller.Values = append(caller.Values, callee.Values...)

	// 4. Allocate block IDs: [contID (if !tail), calleeBlocks...].
	var contID ir.BlockID
	if !tail {
		contID = ir.BlockID(len(caller.Blocks))
		afterOps := append([]ir.Operation(nil), callerBlk.Ops[oi+1:]...)
		caller.Blocks = append(caller.Blocks, ir.Block{
			Handler: callerHandler,
			Params:  callResults,
			Ops:     afterOps,
			Term:    callerBlk.Term,
		})
	}
	calleeEntry := ir.BlockID(len(caller.Blocks))

	// 5. Append callee Handlers chained onto baseHandler (0 for tail calls since
	// return_call exits the caller's try_table handlers before entering callee).
	baseHandler := callerHandler
	if tail {
		baseHandler = 0
	}
	handlerBase := uint32(len(caller.Handlers))
	for _, h := range callee.Handlers {
		ch := ir.Handler{
			Parent:  baseHandler,
			Catches: make([]ir.Catch, len(h.Catches)),
		}
		if h.Parent != 0 {
			ch.Parent = h.Parent + handlerBase
		}
		for ci, c := range h.Catches {
			c.Target += calleeEntry
			ch.Catches[ci] = c
		}
		caller.Handlers = append(caller.Handlers, ch)
	}

	// 6. Append cloned & remapped callee blocks.
	retJumpSrc := uint32(0)
	if !tail {
		retJumpSrc = addSource(caller, ir.Source{
			Wasm: module.Instr{Op: 0xc, Offset: callOffset},
		})
	}
	for _, cb := range callee.Blocks {
		nb := ir.Block{
			Handler: baseHandler,
			Params:  make([]ir.Value, len(cb.Params)),
			Ops:     make([]ir.Operation, len(cb.Ops)),
		}
		if cb.Handler != 0 {
			nb.Handler = cb.Handler + handlerBase
		}
		for pi, p := range cb.Params {
			nb.Params[pi] = p + valBase
		}
		for k, op := range cb.Ops {
			args := make([]ir.Value, len(op.Args))
			for ai, a := range op.Args {
				args[ai] = a + valBase
			}
			results := make([]ir.Value, len(op.Results))
			for ri, r := range op.Results {
				results[ri] = r + valBase
			}
			nb.Ops[k] = ir.Operation{
				Source:  op.Source + srcBase,
				Args:    args,
				Results: results,
			}
		}
		if !tail && cb.Term.Kind == ir.Return {
			retArgs := make([]ir.Value, len(cb.Term.Args))
			for ai, a := range cb.Term.Args {
				retArgs[ai] = a + valBase
			}
			nb.Term = ir.Terminator{
				Kind:   ir.Jump,
				Source: retJumpSrc,
				Edges:  []ir.Edge{{Target: contID, Args: retArgs}},
			}
		} else {
			tArgs := make([]ir.Value, len(cb.Term.Args))
			for ai, a := range cb.Term.Args {
				tArgs[ai] = a + valBase
			}
			tEdges := make([]ir.Edge, len(cb.Term.Edges))
			for ei, e := range cb.Term.Edges {
				eArgs := make([]ir.Value, len(e.Args))
				for ai, a := range e.Args {
					eArgs[ai] = a + valBase
				}
				tEdges[ei] = ir.Edge{
					Target: e.Target + calleeEntry,
					Args:   eArgs,
				}
			}
			nb.Term = ir.Terminator{
				Kind:   cb.Term.Kind,
				Source: cb.Term.Source + srcBase,
				Args:   tArgs,
				Edges:  tEdges,
			}
		}
		caller.Blocks = append(caller.Blocks, nb)
	}

	// 7. Rewrite pre-block: ops before call + param binds + non-param local zero-init + Jump(calleeEntry).
	var preOps []ir.Operation
	if tail {
		preOps = caller.Blocks[bi].Ops
	} else {
		preOps = append([]ir.Operation(nil), caller.Blocks[bi].Ops[:oi]...)
	}
	for k, arg := range callArgs {
		setSrc := addSource(caller, ir.Source{
			Wasm:   module.Instr{Op: 0x21, A: localBase + uint32(k), Offset: callOffset},
			Inputs: []wasm.ValueType{callee.Locals[k]},
		})
		preOps = append(preOps, ir.Operation{Source: setSrc, Args: []ir.Value{arg}})
	}
	for k := len(callArgs); k < len(callee.Locals); k++ {
		emitZeroLocal(caller, &preOps, localBase+uint32(k), callee.Locals[k], callOffset)
	}
	entryJumpSrc := addSource(caller, ir.Source{
		Wasm: module.Instr{Op: 0xc, Offset: callOffset},
	})
	caller.Blocks[bi].Ops = preOps
	caller.Blocks[bi].Term = ir.Terminator{
		Kind:   ir.Jump,
		Source: entryJumpSrc,
		Edges:  []ir.Edge{{Target: calleeEntry}},
	}
}
