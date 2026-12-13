package opt

import (
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
)

type naturalLoop struct {
	header ir.BlockID
	blocks []ir.BlockID
	inLoop []bool
}

// licm detects natural loops from the dominator tree and hoists strictly
// trap-safe, side-effect-free loop-invariant operations (pure ops, safe
// global.get, and non-nullable array.len) into a loop preheader while leaving
// loop-carried mutable locals intact for codegen loop proofs.
func licm(f *ir.Function, dom *domTree, info ModuleInfo, limits Limits, b *budget) bool {
	if len(f.Blocks) < 2 || limits.MaxLICMHoisted <= 0 {
		return false
	}
	if dom == nil {
		var ok bool
		dom, ok = buildDomTree(f, b)
		if !ok {
			return false
		}
	}
	prot := protectedTargets(f)

	// Discover backedges (tail -> header where header dominates tail).
	loopsByHeader := make(map[ir.BlockID]*naturalLoop)
	var headerOrder []ir.BlockID
	for bi := range f.Blocks {
		if dom.rpoNum[bi] < 0 {
			continue
		}
		tail := ir.BlockID(bi)
		for _, e := range f.Blocks[bi].Term.Edges {
			hdr := e.Target
			if hdr == 0 || prot[hdr] || !dom.dominates(hdr, tail) {
				continue
			}
			lp := loopsByHeader[hdr]
			if lp == nil {
				lp = &naturalLoop{header: hdr, inLoop: make([]bool, len(f.Blocks))}
				lp.inLoop[hdr] = true
				lp.blocks = append(lp.blocks, hdr)
				loopsByHeader[hdr] = lp
				headerOrder = append(headerOrder, hdr)
			}
			if !lp.inLoop[tail] {
				lp.inLoop[tail] = true
				lp.blocks = append(lp.blocks, tail)
				queue := []ir.BlockID{tail}
				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					for pi := dom.predsOff[cur]; pi < dom.predsOff[cur+1]; pi++ {
						p := dom.preds[pi]
						if dom.rpoNum[p] >= 0 && !lp.inLoop[p] {
							lp.inLoop[p] = true
							lp.blocks = append(lp.blocks, p)
							queue = append(queue, p)
						}
					}
				}
			}
		}
	}
	if len(headerOrder) == 0 {
		return false
	}

	// Process innermost loops first (smallest block count, deterministic tiebreak by header ID).
	slices.SortFunc(headerOrder, func(a, c ir.BlockID) int {
		la, lc := len(loopsByHeader[a].blocks), len(loopsByHeader[c].blocks)
		if la != lc {
			return la - lc
		}
		return int(a) - int(c)
	})

	// Precompute function-wide immutable locals (never written anywhere).
	funcWritten := make([]bool, len(f.Locals))
	for bi := range f.Blocks {
		for _, op := range f.Blocks[bi].Ops {
			w := f.Sources[op.Source].Wasm
			if (w.Op == 0x21 || w.Op == 0x22) && int(w.A) < len(funcWritten) {
				funcWritten[w.A] = true
			}
		}
	}

	// Map each SSA value to its defining block.
	defBlock := make([]ir.BlockID, len(f.Values))
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for _, p := range blk.Params {
			defBlock[p] = ir.BlockID(bi)
		}
		for _, op := range blk.Ops {
			for _, r := range op.Results {
				defBlock[r] = ir.BlockID(bi)
			}
		}
	}

	changed := false
	for _, hdr := range headerOrder {
		lp := loopsByHeader[hdr]
		if !b.charge(uint64(len(lp.blocks)) * 8) {
			break
		}
		// Reject irreducible loops (secondary entry into non-header block) and
		// loops containing catch/prompt targets on non-header entries.
		reducible := true
		for _, blkID := range lp.blocks {
			if blkID == hdr {
				continue
			}
			for pi := dom.predsOff[blkID]; pi < dom.predsOff[blkID+1]; pi++ {
				if !lp.inLoop[dom.preds[pi]] {
					reducible = false
					break
				}
			}
			if !reducible {
				break
			}
		}
		if !reducible {
			continue
		}

		// Collect outside predecessors of header; reject if any outside edge is IfCast/IfNull.
		var outsidePreds []ir.BlockID
		outsideSafe := true
		for pi := dom.predsOff[hdr]; pi < dom.predsOff[hdr+1]; pi++ {
			p := dom.preds[pi]
			if lp.inLoop[p] || dom.rpoNum[p] < 0 {
				continue
			}
			kind := f.Blocks[p].Term.Kind
			if kind == ir.IfCast || kind == ir.IfNull {
				outsideSafe = false
				break
			}
			outsidePreds = append(outsidePreds, p)
		}
		if !outsideSafe || len(outsidePreds) == 0 {
			continue
		}

		// Summarize loop side effects.
		hasCall := false
		hasWriteGlobal := false
		var writtenGlobals []bool
		for _, blkID := range lp.blocks {
			for _, op := range f.Blocks[blkID].Ops {
				src := &f.Sources[op.Source]
				if src.Effects&ir.MayCallHost != 0 || module.IsCall(src.Wasm.Op) {
					hasCall = true
				}
				if src.Wasm.Op == 0x24 {
					hasWriteGlobal = true
					if writtenGlobals == nil {
						writtenGlobals = make([]bool, len(info.Globals))
					}
					if int(src.Wasm.A) < len(writtenGlobals) {
						writtenGlobals[src.Wasm.A] = true
					}
				}
			}
		}

		// Identify candidate invariant ops in RPO order inside the loop.
		// Track values defined strictly outside the loop or marked for hoisting.
		isOutsideVal := func(v ir.Value) bool {
			db := defBlock[v]
			return int(db) >= len(lp.inLoop) || !lp.inLoop[db]
		}
		slices.SortFunc(lp.blocks, func(a, c ir.BlockID) int {
			return int(dom.rpoNum[a]) - int(dom.rpoNum[c])
		})

		type hoistItem struct {
			block ir.BlockID
			opIdx int
		}
		// Track loop-local constants (0x41..0x44, ref.null 0xd0, v128.const
		// 0xfd000c): never hoisted standalone (preserving codegen immediate
		// folding and loop-literal register pinning), but treated as invariant
		// operands and materialized into the preheader on demand when a
		// non-constant invariant op consumes them.
		isConstOp := func(op uint32) bool {
			return (op >= 0x41 && op <= 0x44) || op == 0xd0 || op == 0xfd000c
		}
		constDef := make(map[ir.Value]ir.Source)
		for _, blkID := range lp.blocks {
			for _, op := range f.Blocks[blkID].Ops {
				if len(op.Results) == 1 {
					src := f.Sources[op.Source]
					if isConstOp(src.Wasm.Op) {
						constDef[op.Results[0]] = src
					}
				}
			}
		}

		hoistedVal := make(map[ir.Value]bool)
		var hoisted []hoistItem
		nonConstHoisted := 0

		// Iterative fixed point (max 3 passes to pick up chains like base + offset).
		hoistedSet := make(map[hoistItem]bool)
		for pass := 0; pass < 3 && nonConstHoisted < limits.MaxLICMHoisted; pass++ {
			added := false
			for _, blkID := range lp.blocks {
				blk := &f.Blocks[blkID]
				if !b.charge(uint64(len(blk.Ops))) {
					break
				}
				for oi, op := range blk.Ops {
					item := hoistItem{block: blkID, opIdx: oi}
					if hoistedSet[item] || len(op.Results) != 1 {
						continue
					}
					src := &f.Sources[op.Source]
					w := src.Wasm
					eligible := false
					switch {
					case src.Effects == 0:
						if w.Op == 0x01 || w.Op == 0x1a || isConstOp(w.Op) {
							continue
						}
						eligible = true
					case w.Op == 0x23: // global.get
						if int(w.A) < len(info.Globals) {
							if !info.Globals[w.A].Mutable {
								eligible = true
							} else if !hasCall && (!hasWriteGlobal || (w.A >= info.ImportedGlobals && (writtenGlobals == nil || !writtenGlobals[w.A]))) {
								eligible = true
							}
						}
					case w.Op == 0x20: // local.get of function-immutable local
						if int(w.A) < len(funcWritten) && !funcWritten[w.A] {
							// Safe because slots/locals.go coalesces immutable locals back to Slot(A).
							eligible = true
						}
					case w.Op == 0xfb000f: // non-nullable array.len
						if len(op.Args) == 1 && !f.Values[op.Args[0]].Nullable() {
							eligible = true
						}
					}
					if !eligible {
						continue
					}
					argsInvariant := true
					for _, a := range op.Args {
						if !isOutsideVal(a) && !hoistedVal[a] {
							if _, isC := constDef[a]; !isC {
								argsInvariant = false
								break
							}
						}
					}
					if !argsInvariant {
						continue
					}
					hoistedSet[item] = true
					hoisted = append(hoisted, item)
					hoistedVal[op.Results[0]] = true
					if w.Op != 0x20 {
						nonConstHoisted++
					}
					added = true
					if nonConstHoisted >= limits.MaxLICMHoisted {
						break
					}
				}
				if nonConstHoisted >= limits.MaxLICMHoisted {
					break
				}
			}
			if !added {
				break
			}
		}

		// Only materialize a preheader if we hoisted at least one real computation
		// (not solely immutable local.get ops, which already coalesce in-place).
		if nonConstHoisted == 0 {
			continue
		}

		// Find or create preheader block.
		var preID ir.BlockID
		reusePred := false
		if len(outsidePreds) == 1 {
			p := outsidePreds[0]
			pb := &f.Blocks[p]
			if pb.Term.Kind == ir.Jump && len(pb.Term.Edges) == 1 && pb.Term.Edges[0].Target == hdr && pb.Handler == f.Blocks[hdr].Handler {
				preID = p
				reusePred = true
			}
		}
		if !reusePred {
			// Create a dedicated preheader block forwarding header params.
			hdrBlk := &f.Blocks[hdr]
			preParams := make([]ir.Value, len(hdrBlk.Params))
			for i, hp := range hdrBlk.Params {
				preParams[i] = newValue(f, f.Values[hp])
				defBlock = append(defBlock, ir.BlockID(len(f.Blocks)))
			}
			jumpSrc := addSource(f, ir.Source{
				Wasm: module.Instr{Op: 0xc, Offset: f.Sources[hdrBlk.Term.Source].Wasm.Offset},
			})
			preID = ir.BlockID(len(f.Blocks))
			f.Blocks = append(f.Blocks, ir.Block{
				Handler: hdrBlk.Handler,
				Params:  preParams,
				Term: ir.Terminator{
					Kind:   ir.Jump,
					Source: jumpSrc,
					Edges:  []ir.Edge{{Target: hdr, Args: append([]ir.Value(nil), preParams...)}},
				},
			})
			// Redirect all outside predecessors' edges targeting hdr to preID.
			for _, p := range outsidePreds {
				pb := &f.Blocks[p]
				for ei := range pb.Term.Edges {
					if pb.Term.Edges[ei].Target == hdr {
						pb.Term.Edges[ei].Target = preID
					}
				}
			}
		}

		// Move hoisted ops into preheader in dependency order and remove from loop blocks.
		type constKey struct {
			op   uint32
			bits uint64
		}
		preConsts := make(map[constKey]ir.Value)
		removedByBlock := make(map[ir.BlockID][]bool)
		for _, item := range hoisted {
			op := f.Blocks[item.block].Ops[item.opIdx]
			if len(op.Args) != 0 {
				clonedArgs := false
				for ai, a := range op.Args {
					if csrc, isC := constDef[a]; isC && !isOutsideVal(a) && !hoistedVal[a] {
						ck := constKey{op: csrc.Wasm.Op, bits: csrc.Wasm.Bits}
						cv, exists := preConsts[ck]
						if !exists {
							cv = newValue(f, f.Values[a])
							defBlock = append(defBlock, preID)
							cIdx := addSource(f, csrc)
							f.Blocks[preID].Ops = append(f.Blocks[preID].Ops, ir.Operation{
								Source:  cIdx,
								Results: []ir.Value{cv},
							})
							preConsts[ck] = cv
						}
						if !clonedArgs {
							op.Args = append([]ir.Value(nil), op.Args...)
							clonedArgs = true
						}
						op.Args[ai] = cv
					}
				}
			}
			f.Blocks[preID].Ops = append(f.Blocks[preID].Ops, op)
			defBlock[op.Results[0]] = preID
			rem := removedByBlock[item.block]
			if rem == nil {
				rem = make([]bool, len(f.Blocks[item.block].Ops))
				removedByBlock[item.block] = rem
			}
			rem[item.opIdx] = true
		}
		for blkID, rem := range removedByBlock {
			blk := &f.Blocks[blkID]
			kept := blk.Ops[:0]
			for oi, op := range blk.Ops {
				if !rem[oi] {
					kept = append(kept, op)
				}
			}
			blk.Ops = kept
		}
		changed = true
		if !reusePred {
			// Creating a new preheader alters the CFG and dominator tree (which may
			// affect enclosing loops' inLoop sets). Stop this pass so the next round
			// rebuilds the dominator tree cleanly.
			break
		}
	}
	return changed
}
