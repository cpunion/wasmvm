package opt

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
)

// dce removes dead pure SSA operations, downgrades unused local.tee to
// local.set, deletes dead local.set operations for unread locals, and deletes
// intra-block overwritten local.set stores.
func dce(f *ir.Function, b *budget) bool {
	if !b.charge(uint64(len(f.Values))*3 + uint64(len(f.Blocks))*4) {
		return false
	}
	// Step 1: Identify locals read anywhere and SSA value use counts.
	localRead := make([]bool, len(f.Locals))
	uses := make([]uint32, len(f.Values))
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for _, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			if w.Op == 0x20 && int(w.A) < len(localRead) {
				localRead[w.A] = true
			}
			for _, a := range op.Args {
				uses[a]++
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

	changed := false
	repl := make([]ir.Value, len(f.Values))
	for i := range repl {
		repl[i] = ir.Value(i)
	}
	hasRepl := false

	// Step 2: Downgrade unused local.tee -> local.set, forward unread local.tee,
	// and eliminate intra-block dead local.set stores.
	writtenInBlock := make([]uint32, len(f.Locals))
	epoch := uint32(0)
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		if !b.charge(uint64(len(blk.Ops)) * 2) {
			break
		}
		epoch++
		hasHandler := blk.Handler != 0
		deadOp := make([]bool, len(blk.Ops))
		anyDead := false
		for oi := len(blk.Ops) - 1; oi >= 0; oi-- {
			op := &blk.Ops[oi]
			src := &f.Sources[op.Source]
			w := src.Wasm
			if hasHandler && (src.Effects&ir.MayCallHost != 0 || w.Op == 0x10 || w.Op == 0x11 || w.Op == 0x14) {
				// A call inside try_table may throw to an enclosing catch handler
				// that reads locals written before the call.
				epoch++
				continue
			}
			switch w.Op {
			case 0x20: // local.get
				if int(w.A) < len(writtenInBlock) {
					writtenInBlock[w.A] = 0
				}
			case 0x21: // local.set
				if int(w.A) < len(localRead) && (!localRead[w.A] || writtenInBlock[w.A] == epoch) {
					deadOp[oi] = true
					anyDead = true
					continue
				}
				if int(w.A) < len(writtenInBlock) {
					writtenInBlock[w.A] = epoch
				}
			case 0x22: // local.tee
				if len(op.Results) == 1 && len(op.Args) == 1 {
					if int(w.A) < len(localRead) && (!localRead[w.A] || writtenInBlock[w.A] == epoch) {
						// Store is dead; forward value directly and delete tee.
						repl[op.Results[0]] = op.Args[0]
						hasRepl = true
						deadOp[oi] = true
						anyDead = true
						continue
					}
					if uses[op.Results[0]] == 0 {
						// Result is unused; downgrade local.tee -> local.set.
						op.Source = addSource(f, ir.Source{
							Wasm:   module.Instr{Op: 0x21, A: w.A, Offset: w.Offset},
							Inputs: src.Inputs,
						})
						op.Results = nil
						changed = true
					}
				}
				if int(w.A) < len(writtenInBlock) {
					writtenInBlock[w.A] = epoch
				}
			}
		}
		if anyDead {
			kept := blk.Ops[:0]
			for oi, op := range blk.Ops {
				if !deadOp[oi] {
					kept = append(kept, op)
				}
			}
			blk.Ops = kept
			changed = true
		}
	}
	if hasRepl {
		replaceValues(f, repl)
	}

	// Step 3: Backward SSA liveness worklist for pure ops (Effects == 0).
	type defSite struct {
		block int32
		op    int32
	}
	defs := make([]defSite, len(f.Values))
	for i := range defs {
		defs[i] = defSite{block: -1, op: -1}
	}
	liveOp := make([][]bool, len(f.Blocks))
	worklist := make([]ir.Value, 0, min(len(f.Values), 64))
	liveVal := make([]bool, len(f.Values))
	markVal := func(v ir.Value) {
		if !liveVal[v] {
			liveVal[v] = true
			worklist = append(worklist, v)
		}
	}

	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		live := make([]bool, len(blk.Ops))
		liveOp[bi] = live
		for oi, op := range blk.Ops {
			for _, r := range op.Results {
				defs[r] = defSite{block: int32(bi), op: int32(oi)}
			}
			src := &f.Sources[op.Source]
			// Side-effecting or trapping ops (and remaining local.set/tee) are roots.
			// Pure ops (Effects == 0), non-trapping read-only queries (local.get,
			// global.get, memory.size, table.size), and non-nullable array.len are
			// only kept if their results are live.
			const pureReadMask = ir.ReadLocal | ir.ReadGlobal | ir.ReadMemory | ir.ReadTable
			isRoot := src.Effects&^pureReadMask != 0
			if isRoot && src.Wasm.Op == 0xfb000f && len(op.Args) == 1 && !f.Values[op.Args[0]].Nullable() {
				isRoot = false
			}
			if isRoot {
				live[oi] = true
				for _, a := range op.Args {
					markVal(a)
				}
			}
		}
		for _, a := range blk.Term.Args {
			markVal(a)
		}
		for _, e := range blk.Term.Edges {
			for _, a := range e.Args {
				markVal(a)
			}
		}
	}

	for head := 0; head < len(worklist); head++ {
		v := worklist[head]
		d := defs[v]
		if d.block < 0 {
			continue
		}
		if liveOp[d.block][d.op] {
			continue
		}
		liveOp[d.block][d.op] = true
		for _, a := range f.Blocks[d.block].Ops[d.op].Args {
			markVal(a)
		}
	}

	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		live := liveOp[bi]
		kept := blk.Ops[:0]
		for oi, op := range blk.Ops {
			if live[oi] {
				kept = append(kept, op)
			} else {
				changed = true
			}
		}
		blk.Ops = kept
	}
	return changed
}
