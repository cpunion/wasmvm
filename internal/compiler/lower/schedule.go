package lower

import "github.com/cpunion/wasmvm/internal/compiler/ir"

const maxScheduleHoistOps = 8

func isHighLatencyPureOp(op uint32) bool {
	switch op {
	case 0x91, 0x9f, 0xfd00e3, 0xfd00ef: // f32.sqrt, f64.sqrt, f32x4.sqrt, f64x2.sqrt
		return true
	default:
		return false
	}
}

// scheduleHighLatency hoists short, pure high-latency FP/SIMD producer chains
// (sqrt) earlier inside a contiguous pure/local-only window of a basic block so
// out-of-order hardware can overlap their latency with independent earlier work.
// It never crosses traps, memory, global, table, call, or clobbering local writes.
func scheduleHighLatency(f *ir.Function) {
	var defIdx []int
	var inSet []bool
	var scratch []ir.Operation
	for bi := range f.Blocks {
		ops := f.Blocks[bi].Ops
		if len(ops) < 3 {
			continue
		}
		hasCandidate := false
		for i := range ops {
			src := &f.Sources[ops[i].Source]
			if src.Effects == 0 && isHighLatencyPureOp(src.Wasm.Op) {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			continue
		}
		if cap(defIdx) < len(f.Values) {
			defIdx = make([]int, len(f.Values))
		} else {
			defIdx = defIdx[:len(f.Values)]
		}
		for i := range defIdx {
			defIdx[i] = -1
		}
		for i := range ops {
			for _, v := range ops[i].Results {
				defIdx[v] = i
			}
		}
		if cap(inSet) < len(ops) {
			inSet = make([]bool, len(ops))
		} else {
			inSet = inSet[:len(ops)]
		}
		winStart := 0
		for k := 0; k < len(ops); k++ {
			src := &f.Sources[ops[k].Source]
			if src.Effects&^(ir.ReadLocal|ir.WriteLocal) != 0 {
				winStart = k + 1
				continue
			}
			if src.Effects != 0 || !isHighLatencyPureOp(src.Wasm.Op) || k <= winStart {
				continue
			}
			// Collect the pure/ReadLocal backward closure of op k within [winStart, k].
			var members [maxScheduleHoistOps]int
			var readLocals [maxScheduleHoistOps]uint32
			nMembers, nLocals := 0, 0
			minPos := winStart
			ok := true
			members[nMembers] = k
			nMembers++
			inSet[k] = true
			for qi := 0; qi < nMembers && ok; qi++ {
				cur := members[qi]
				csrc := &f.Sources[ops[cur].Source]
				if csrc.Effects&ir.ReadLocal != 0 {
					loc := csrc.Wasm.A
					found := false
					for li := 0; li < nLocals; li++ {
						if readLocals[li] == loc {
							found = true
							break
						}
					}
					if !found {
						if nLocals == len(readLocals) {
							ok = false
							break
						}
						readLocals[nLocals] = loc
						nLocals++
					}
				}
				for _, arg := range ops[cur].Args {
					d := defIdx[arg]
					if d < 0 {
						continue
					}
					if d < winStart {
						if d+1 > minPos {
							minPos = d + 1
						}
						continue
					}
					if inSet[d] {
						continue
					}
					dsrc := &f.Sources[ops[d].Source]
					if dsrc.Effects&^ir.ReadLocal != 0 {
						if d+1 > minPos {
							minPos = d + 1
						}
						continue
					}
					if nMembers == len(members) {
						ok = false
						break
					}
					members[nMembers] = d
					nMembers++
					inSet[d] = true
				}
			}
			if ok {
				ins := minPos
				for j := ins; j < k; j++ {
					if inSet[j] {
						continue
					}
					jsrc := &f.Sources[ops[j].Source]
					if jsrc.Effects&ir.WriteLocal == 0 {
						continue
					}
					loc := jsrc.Wasm.A
					for li := 0; li < nLocals; li++ {
						if readLocals[li] == loc {
							ins = j + 1
							break
						}
					}
				}
				// Check whether any member in [ins, k] sits behind a non-member.
				movedCount := 0
				hasGap := false
				seenNonMember := false
				for j := ins; j <= k; j++ {
					if inSet[j] {
						movedCount++
						if seenNonMember {
							hasGap = true
						}
					} else {
						seenNonMember = true
					}
				}
				if hasGap && movedCount > 0 {
					span := k + 1 - ins
					if cap(scratch) < span {
						scratch = make([]ir.Operation, span)
					} else {
						scratch = scratch[:span]
					}
					pos := 0
					for j := ins; j <= k; j++ {
						if inSet[j] {
							scratch[pos] = ops[j]
							pos++
						}
					}
					for j := ins; j <= k; j++ {
						if !inSet[j] {
							scratch[pos] = ops[j]
							pos++
						}
					}
					copy(ops[ins:k+1], scratch)
					for j := ins; j <= k; j++ {
						for _, v := range ops[j].Results {
							defIdx[v] = j
						}
					}
				}
			}
			for mi := 0; mi < nMembers; mi++ {
				inSet[members[mi]] = false
			}
		}
	}
}
