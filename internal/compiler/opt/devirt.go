package opt

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// StaticTable0 analyzes def and returns the compile-time-constant defined
// function indices in Table 0 (or -1 for null/uninitialized entries) when
// Table 0 is private, unexported, immutable after active elem initialization,
// and small (1..8 entries). Returns nil if any assumption does not hold.
func StaticTable0(def *module.Module, features wasm.Features) []int32 {
	if def == nil || len(def.Tables) == 0 {
		return nil
	}
	for _, im := range def.Imports {
		if im.Kind == 1 { // Table 0 is imported
			return nil
		}
	}
	for _, ex := range def.Exports {
		if ex.Kind == 1 && ex.Index == 0 { // Table 0 is exported
			return nil
		}
	}
	t0 := def.Tables[0]
	if t0.Element != wasm.FuncRef || t0.Limits.Min == 0 || t0.Limits.Min > 8 {
		return nil
	}
	// Reject any table mutation instruction anywhere in the module (including lazy RawBody).
	mutatesTable := false
	scanInstr := func(_ int, ins module.Instr) error {
		switch ins.Op {
		case 0x26, 0xfc000c, 0xfc000e, 0xfc000f, 0xfc0011:
			mutatesTable = true
		}
		return nil
	}
	for i := range def.Functions {
		fn := &def.Functions[i]
		if len(fn.Body) != 0 || len(fn.RawBody) == 0 {
			for pc, ins := range fn.Body {
				_ = scanInstr(pc, ins)
			}
		} else if err := decode.DecodeBodyStream(def, fn, features, scanInstr); err != nil {
			return nil
		}
		if mutatesTable {
			return nil
		}
	}
	importedFuncs := uint32(0)
	for _, im := range def.Imports {
		if im.Kind == 0 {
			importedFuncs++
		}
	}
	table := make([]int32, t0.Limits.Min)
	for i := range table {
		table[i] = -1
	}
	isConstExpr := func(expr module.Expr, op uint32) (module.Instr, bool) {
		if len(expr) == 1 && expr[0].Op == op {
			return expr[0], true
		}
		if len(expr) == 2 && expr[0].Op == op && expr[1].Op == 0x0b {
			return expr[0], true
		}
		return module.Instr{}, false
	}
	for _, el := range def.Elements {
		if el.Mode != module.Active || el.Table != 0 {
			continue
		}
		offIns, ok := isConstExpr(el.Offset, 0x41)
		if !ok {
			return nil
		}
		off := uint64(uint32(offIns.Bits))
		if len(el.Functions) != 0 {
			if off+uint64(len(el.Functions)) > uint64(len(table)) {
				return nil
			}
			for i, fnIdx := range el.Functions {
				if fnIdx < importedFuncs {
					return nil
				}
				table[off+uint64(i)] = int32(fnIdx)
			}
		} else {
			if off+uint64(len(el.Expressions)) > uint64(len(table)) {
				return nil
			}
			for i, expr := range el.Expressions {
				if ins, ok := isConstExpr(expr, 0xd2); ok {
					if ins.A < importedFuncs {
						return nil
					}
					table[off+uint64(i)] = int32(ins.A)
				} else if _, ok := isConstExpr(expr, 0xd0); ok {
					table[off+uint64(i)] = -1
				} else {
					return nil
				}
			}
		}
	}
	return table
}

// DevirtualizeStaticTable0 rewrites call_indirect on a proven immutable Table 0
// with 1..4 matching targets into a guarded direct-call dispatch chain with a
// cold fallback to the original call_indirect (preserving exact trap codes and
// source offsets for out-of-bounds, uninitialized, and signature-mismatch traps).
// Subsequent InlineFunction can then inline small leaf targets directly.
func DevirtualizeStaticTable0(f *ir.Function, table0 []int32, funcTypeKeys, typeKeys []uint32) bool {
	if f == nil || len(table0) == 0 || len(f.Handlers) != 0 || len(f.Prompts) != 0 {
		return false
	}
	changed := false
	origBlocks := len(f.Blocks)
	for bi := 0; bi < origBlocks; bi++ {
		blk := &f.Blocks[bi]
		// Only devirtualize at most 1 call_indirect per block to keep CFG compact.
		foundOi := -1
		var matches []struct {
			idx   uint32
			fnIdx uint32
		}
		for oi, op := range blk.Ops {
			w := f.Sources[op.Source].Wasm
			if w.Op != 0x11 || w.B != 0 || len(op.Args) == 0 || int(w.A) >= len(typeKeys) {
				continue
			}
			wantKey := typeKeys[w.A]
			matches = matches[:0]
			for ti, fn := range table0 {
				if fn >= 0 && int(fn) < len(funcTypeKeys) && funcTypeKeys[fn] == wantKey {
					matches = append(matches, struct {
						idx   uint32
						fnIdx uint32
					}{idx: uint32(ti), fnIdx: uint32(fn)})
				}
			}
			if len(matches) >= 1 && len(matches) <= 4 {
				foundOi = oi
				break
			}
		}
		if foundOi < 0 {
			continue
		}

		op := blk.Ops[foundOi]
		w := f.Sources[op.Source].Wasm
		src := f.Sources[op.Source]
		callArgs := op.Args[:len(op.Args)-1]
		idxVal := op.Args[len(op.Args)-1]
		argTypes := src.Inputs[:len(src.Inputs)-1]
		resTypes := src.Outputs

		// Split block at foundOi:
		//   preOps  = blk.Ops[:foundOi]
		//   postOps = blk.Ops[foundOi+1:] -> moved to mergeBlk (taking op.Results as params!)
		preOps := append([]ir.Operation(nil), blk.Ops[:foundOi]...)
		postOps := append([]ir.Operation(nil), blk.Ops[foundOi+1:]...)
		origTerm := blk.Term

		jmpSrc := addSource(f, ir.Source{
			Wasm: module.Instr{Op: 0x0c, Offset: w.Offset},
		})
		ifSrc := addSource(f, ir.Source{
			Wasm:   module.Instr{Op: 0x0d, Offset: w.Offset},
			Inputs: []wasm.ValueType{wasm.I32},
		})
		mergeID := ir.BlockID(len(f.Blocks))
		mergeBlk := ir.Block{
			Params:  append([]ir.Value(nil), op.Results...),
			Ops:     postOps,
			Term:    origTerm,
			Handler: blk.Handler,
		}

		// Check if idxVal is provably bounded by a bitmask M (0 <= idx <= M) where
		// every slot 0..M is covered by matches; if so, the cold fallback trap is
		// unreachable and the last match needs no extra comparison!
		exhaustive := false
		if len(matches) >= 1 && len(matches) <= 4 {
			coveredPrefix := true
			for k, m := range matches {
				if m.idx != uint32(k) {
					coveredPrefix = false
					break
				}
			}
			if coveredPrefix {
				maxCovered := uint64(len(matches) - 1)
				// Check if idxVal is defined in preOps by i32.and(_, C) with C <= maxCovered.
				for oi2 := foundOi - 1; oi2 >= 0; oi2-- {
					defOp := preOps[oi2]
					if len(defOp.Results) == 1 && defOp.Results[0] == idxVal {
						dw := f.Sources[defOp.Source].Wasm
						if dw.Op == 0x71 && len(defOp.Args) == 2 {
							isMaskOK := func(cv ir.Value) bool {
								for oi3 := oi2 - 1; oi3 >= 0; oi3-- {
									cop := preOps[oi3]
									if len(cop.Results) == 1 && cop.Results[0] == cv && f.Sources[cop.Source].Wasm.Op == 0x41 {
										return uint64(uint32(f.Sources[cop.Source].Wasm.Bits)) <= maxCovered
									}
								}
								return false
							}
							if isMaskOK(defOp.Args[1]) || isMaskOK(defOp.Args[0]) {
								exhaustive = true
							}
						}
						break
					}
				}
			}
		}

		f.Blocks = append(f.Blocks, mergeBlk)
		var coldID ir.BlockID
		if !exhaustive {
			coldID = ir.BlockID(len(f.Blocks))
			coldRes := make([]ir.Value, len(op.Results))
			for i, r := range op.Results {
				coldRes[i] = newValue(f, f.Values[r])
			}
			coldBlk := ir.Block{
				Ops: []ir.Operation{{
					Source:  op.Source,
					Args:    append([]ir.Value(nil), op.Args...),
					Results: coldRes,
				}},
				Term: ir.Terminator{
					Kind:   ir.Jump,
					Source: jmpSrc,
					Edges:  []ir.Edge{{Target: mergeID, Args: append([]ir.Value(nil), coldRes...)}},
				},
				Handler: blk.Handler,
			}
			f.Blocks = append(f.Blocks, coldBlk)
		}

		// Emit a direct-call arm block for each matching table slot.
		armIDs := make([]ir.BlockID, len(matches))
		for k, m := range matches {
			armIDs[k] = ir.BlockID(len(f.Blocks))
			callSrc := addSource(f, ir.Source{
				Wasm:    module.Instr{Op: 0x10, A: m.fnIdx, Offset: w.Offset},
				Inputs:  append([]wasm.ValueType(nil), argTypes...),
				Outputs: append([]wasm.ValueType(nil), resTypes...),
			})
			armRes := make([]ir.Value, len(op.Results))
			for i, r := range op.Results {
				armRes[i] = newValue(f, f.Values[r])
			}
			f.Blocks = append(f.Blocks, ir.Block{
				Ops: []ir.Operation{{
					Source:  callSrc,
					Args:    append([]ir.Value(nil), callArgs...),
					Results: armRes,
				}},
				Term: ir.Terminator{
					Kind:   ir.Jump,
					Source: jmpSrc,
					Edges:  []ir.Edge{{Target: mergeID, Args: append([]ir.Value(nil), armRes...)}},
				},
				Handler: blk.Handler,
			})
		}

		// Wire dispatch chain starting from blk (using preOps).
		mkEqCheck := func(slotIdx uint32) ([]ir.Operation, ir.Value) {
			cVal := newValue(f, wasm.I32)
			cSrc := addSource(f, ir.Source{
				Wasm:    module.Instr{Op: 0x41, Bits: uint64(slotIdx), Offset: w.Offset},
				Outputs: []wasm.ValueType{wasm.I32},
			})
			eqVal := newValue(f, wasm.I32)
			eqSrc := addSource(f, ir.Source{
				Wasm:    module.Instr{Op: 0x46, Offset: w.Offset},
				Inputs:  []wasm.ValueType{wasm.I32, wasm.I32},
				Outputs: []wasm.ValueType{wasm.I32},
			})
			return []ir.Operation{
				{Source: cSrc, Results: []ir.Value{cVal}},
				{Source: eqSrc, Args: []ir.Value{idxVal, cVal}, Results: []ir.Value{eqVal}},
			}, eqVal
		}

		if exhaustive && len(matches) == 1 {
			f.Blocks[bi].Ops = preOps
			f.Blocks[bi].Term = ir.Terminator{
				Kind:   ir.Jump,
				Source: jmpSrc,
				Edges:  []ir.Edge{{Target: armIDs[0]}},
			}
		} else {
			nextTarget := coldID
			lastCheck := len(matches) - 1
			if exhaustive {
				nextTarget = armIDs[len(matches)-1]
				lastCheck = len(matches) - 2
			}
			for k := lastCheck; k >= 1; k-- {
				chkID := ir.BlockID(len(f.Blocks))
				chkOps, eqVal := mkEqCheck(matches[k].idx)
				f.Blocks = append(f.Blocks, ir.Block{
					Ops: chkOps,
					Term: ir.Terminator{
						Kind:   ir.If,
						Source: ifSrc,
						Args:   []ir.Value{eqVal},
						Edges:  []ir.Edge{{Target: armIDs[k]}, {Target: nextTarget}},
					},
					Handler: blk.Handler,
				})
				nextTarget = chkID
			}
			chk0Ops, eq0Val := mkEqCheck(matches[0].idx)
			f.Blocks[bi].Ops = append(preOps, chk0Ops...)
			f.Blocks[bi].Term = ir.Terminator{
				Kind:   ir.If,
				Source: ifSrc,
				Args:   []ir.Value{eq0Val},
				Edges:  []ir.Edge{{Target: armIDs[0]}, {Target: nextTarget}},
			}
		}
		changed = true
	}
	return changed
}

// TrimDirectIRSources compacts f.Sources to only entries referenced by live
// ops/terminators and drops Source.Inputs/Source.Outputs slices (which Direct-IR
// native codegen never reads), cutting retained *ir.Function heap footprint by ~4x.
func TrimDirectIRSources(f *ir.Function) {
	if f == nil || len(f.Sources) == 0 {
		return
	}
	const invalidSrc = ^uint32(0)
	srcMap := make([]uint32, len(f.Sources))
	for i := range srcMap {
		srcMap[i] = invalidSrc
	}
	kept := make([]ir.Source, 0, min(len(f.Sources), 64))
	remap := func(id uint32) uint32 {
		if int(id) >= len(srcMap) {
			return id
		}
		if srcMap[id] == invalidSrc {
			s := f.Sources[id]
			s.Inputs, s.Outputs = nil, nil
			srcMap[id] = uint32(len(kept))
			kept = append(kept, s)
		}
		return srcMap[id]
	}
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for oi := range blk.Ops {
			blk.Ops[oi].Source = remap(blk.Ops[oi].Source)
		}
		blk.Term.Source = remap(blk.Term.Source)
	}
	f.Sources = kept
}

// PrecheckDirectIRModule computes a fast single-pass bytecode pre-closure over
// def.Functions before IR lowering so functions that cannot enter the Direct-IR
// closure (e.g. WASI host callers or memory.grow callers) skip SSA mem2reg and
// never retain *ir.Function graphs in memory.
func PrecheckDirectIRModule(
	arch string,
	def *module.Module,
	importedFuncs uint32,
	features wasm.Features,
	typeLabels []uint32,
	globals []module.GlobalType,
) ([]bool, bool) {
	n := len(def.Functions)
	if n == 0 || (arch != "arm64" && arch != "amd64") {
		return nil, false
	}
	maxIntA, maxFPA, maxIntR, maxFPR := 4, 4, 4, 4
	if arch == "arm64" {
		maxIntA, maxFPA, maxIntR, maxFPR = 8, 8, 8, 8
	}
	isScalar := func(t wasm.ValueType) bool {
		return t == wasm.I32 || t == wasm.I64 || t == wasm.F32 || t == wasm.F64
	}
	sigFits := func(ft module.FuncType) bool {
		if len(ft.Params) > 64 || len(ft.Results) > 64 {
			return false
		}
		ia, fa, irC, frC := 0, 0, 0, 0
		for _, t := range ft.Params {
			if !isScalar(t) {
				return false
			}
			if t == wasm.F32 || t == wasm.F64 {
				fa++
			} else {
				ia++
			}
		}
		for _, t := range ft.Results {
			if !isScalar(t) {
				return false
			}
			if t == wasm.F32 || t == wasm.F64 {
				frC++
			} else {
				irC++
			}
		}
		return ia <= maxIntA && fa <= maxFPA && irC <= maxIntR && frC <= maxFPR
	}

	closed := make([]bool, n)
	directCallees := make([][]uint32, n)
	indirectTypes := make([][]uint32, n)
	table0Pure := len(def.Tables) > 0 && len(typeLabels) != 0
	for _, im := range def.Imports {
		if im.Kind == 1 {
			table0Pure = false
		}
	}
	for _, ex := range def.Exports {
		if ex.Kind == 1 && ex.Index == 0 {
			table0Pure = false
		}
	}
	if table0Pure {
		for _, el := range def.Elements {
			if el.Mode != module.Active || el.Table != 0 {
				continue
			}
			for _, idx := range el.Functions {
				if idx < importedFuncs {
					table0Pure = false
					break
				}
			}
			for _, expr := range el.Expressions {
				for _, ins := range expr {
					if ins.Op == 0xd2 && ins.A < importedFuncs {
						table0Pure = false
						break
					}
				}
			}
		}
	}
	totalFuncs := importedFuncs + uint32(n)
	anyEligible := false
	for i := range def.Functions {
		fn := &def.Functions[i]
		ok := sigFits(def.Types[fn.Type])
		if ok {
			lCount := len(def.Types[fn.Type].Params)
			for _, l := range fn.Locals {
				lCount += int(l.Count)
				if !isScalar(l.Type) || lCount > 512 {
					ok = false
					break
				}
			}
		}
		var dc, ic []uint32
		scan := func(_ int, ins module.Instr) error {
			op := ins.Op
			if op == 0x26 || op == 0xfc000c || op == 0xfc000e || op == 0xfc000f || op == 0xfc0011 {
				table0Pure = false
			}
			if !ok {
				return nil
			}
			switch {
			case op <= 0x05 || (op >= 0x0b && op <= 0x0f) || op == 0x1a || op == 0x1b || op == 0x1c:
			case op == 0x10 || op == 0x12:
				if ins.A < importedFuncs || ins.A >= totalFuncs {
					ok = false
				} else {
					dc = append(dc, ins.A-importedFuncs)
				}
			case op == 0x11:
				if ins.B != 0 || int(ins.A) >= len(typeLabels) {
					ok = false
				} else {
					ic = append(ic, ins.A)
				}
			case op >= 0x20 && op <= 0x22:
			case op == 0x23 || op == 0x24:
				if int(ins.A) >= len(globals) || !isScalar(globals[ins.A].Value) {
					ok = false
				}
			case op >= 0x28 && op <= 0x3e:
				if ins.Memory != 0 || ins.MemoryOffsetHigh != 0 {
					ok = false
				}
			case op == 0x3f:
				if ins.A != 0 {
					ok = false
				}
			case (op >= 0x41 && op <= 0xc4) || (op >= 0xfc0000 && op <= 0xfc0007):
			default:
				ok = false
			}
			return nil
		}
		if len(fn.Body) != 0 || len(fn.RawBody) == 0 {
			for pc, ins := range fn.Body {
				_ = scan(pc, ins)
			}
		} else if err := decode.DecodeBodyStream(def, fn, features, scan); err != nil {
			ok = false
		}
		if ok {
			closed[i] = true
			directCallees[i] = dc
			indirectTypes[i] = ic
			anyEligible = true
		}
	}
	if !anyEligible {
		return nil, false
	}

	importedSigKeys := map[uint32]bool{}
	if table0Pure {
		for _, im := range def.Imports {
			if im.Kind == 0 && int(im.Type) < len(typeLabels) {
				importedSigKeys[typeLabels[im.Type]] = true
			}
		}
	}
	var indirectSigs []bool
	for changed := true; changed; {
		changed = false
		if table0Pure {
			if indirectSigs == nil {
				indirectSigs = make([]bool, len(typeLabels))
			}
			for typeIdx, key := range typeLabels {
				ok := !importedSigKeys[key] && sigFits(def.Types[typeIdx])
				if ok {
					for i, fnDef := range def.Functions {
						if typeLabels[fnDef.Type] == key && !closed[i] {
							ok = false
							break
						}
					}
				}
				indirectSigs[typeIdx] = ok
			}
		}
		for i := 0; i < n; i++ {
			if !closed[i] {
				continue
			}
			for _, target := range directCallees[i] {
				if !closed[target] {
					closed[i] = false
					changed = true
					break
				}
			}
			if !closed[i] {
				continue
			}
			for _, typeIdx := range indirectTypes[i] {
				if !table0Pure || int(typeIdx) >= len(indirectSigs) || !indirectSigs[typeIdx] {
					closed[i] = false
					changed = true
					break
				}
			}
		}
	}
	anyClosed := false
	for _, c := range closed {
		if c {
			anyClosed = true
			break
		}
	}
	if !anyClosed {
		return nil, false
	}
	return closed, true
}
