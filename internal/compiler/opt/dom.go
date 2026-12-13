package opt

import "github.com/cpunion/wasmvm/internal/compiler/ir"

type domTree struct {
	rpo      []ir.BlockID
	rpoNum   []int32
	idom     []ir.BlockID
	predsOff []int32
	preds    []ir.BlockID
	childOff []int32
	children []ir.BlockID
}

type dfsCursor struct {
	block ir.BlockID
	next  int32
}

// buildDomTree computes reachability, RPO, predecessors, immediate dominators
// (Cooper-Harvey-Kennedy), and dominator-tree children iteratively.
func buildDomTree(f *ir.Function, b *budget) (*domTree, bool) {
	n := len(f.Blocks)
	if n == 0 || !b.charge(uint64(n)*6) {
		return nil, false
	}
	// Build CSR successor and predecessor lists via f.Successors.
	succCount := make([]int32, n)
	predCount := make([]int32, n)
	totalEdges := int32(0)
	for bi := range f.Blocks {
		f.Successors(f.Blocks[bi], func(target ir.BlockID) {
			succCount[bi]++
			predCount[target]++
			totalEdges++
		})
	}
	if !b.charge(uint64(totalEdges) * 4) {
		return nil, false
	}
	succOff := make([]int32, n+1)
	predsOff := make([]int32, n+1)
	for i := 0; i < n; i++ {
		succOff[i+1] = succOff[i] + succCount[i]
		predsOff[i+1] = predsOff[i] + predCount[i]
	}
	succs := make([]ir.BlockID, totalEdges)
	preds := make([]ir.BlockID, totalEdges)
	succPos := make([]int32, n)
	predPos := make([]int32, n)
	copy(succPos, succOff[:n])
	copy(predPos, predsOff[:n])
	for bi := range f.Blocks {
		f.Successors(f.Blocks[bi], func(target ir.BlockID) {
			succs[succPos[bi]] = target
			succPos[bi]++
			preds[predPos[target]] = ir.BlockID(bi)
			predPos[target]++
		})
	}

	// Iterative DFS for reverse postorder from block 0.
	seen := make([]bool, n)
	seen[0] = true
	stack := make([]dfsCursor, 1, min(n, 64))
	stack[0] = dfsCursor{block: 0, next: succOff[0]}
	post := make([]ir.BlockID, 0, n)
	for len(stack) != 0 {
		top := &stack[len(stack)-1]
		end := succOff[top.block+1]
		if top.next < end {
			target := succs[top.next]
			top.next++
			if !seen[target] {
				seen[target] = true
				stack = append(stack, dfsCursor{block: target, next: succOff[target]})
			}
			continue
		}
		post = append(post, top.block)
		stack = stack[:len(stack)-1]
	}
	rpo := make([]ir.BlockID, len(post))
	rpoNum := make([]int32, n)
	for i := range rpoNum {
		rpoNum[i] = -1
	}
	for i := range post {
		blk := post[len(post)-1-i]
		rpo[i] = blk
		rpoNum[blk] = int32(i)
	}

	// Cooper-Harvey-Kennedy iterative dominators.
	const undef = ^ir.BlockID(0)
	idom := make([]ir.BlockID, n)
	for i := range idom {
		idom[i] = undef
	}
	idom[0] = 0

	intersect := func(a, c ir.BlockID) ir.BlockID {
		for a != c {
			for rpoNum[a] > rpoNum[c] {
				a = idom[a]
			}
			for rpoNum[c] > rpoNum[a] {
				c = idom[c]
			}
		}
		return a
	}

	changed := true
	for changed {
		changed = false
		if !b.charge(uint64(len(rpo))) {
			return nil, false
		}
		for _, blk := range rpo[1:] {
			newIDom := undef
			for pi := predsOff[blk]; pi < predsOff[blk+1]; pi++ {
				p := preds[pi]
				if rpoNum[p] < 0 || idom[p] == undef {
					continue
				}
				if newIDom == undef {
					newIDom = p
				} else {
					newIDom = intersect(p, newIDom)
				}
			}
			if newIDom != undef && idom[blk] != newIDom {
				idom[blk] = newIDom
				changed = true
			}
		}
	}

	// Build dominator-tree children CSR.
	childCount := make([]int32, n)
	totalChildren := int32(0)
	for _, blk := range rpo[1:] {
		if d := idom[blk]; d != undef && d != blk {
			childCount[d]++
			totalChildren++
		}
	}
	childOff := make([]int32, n+1)
	for i := 0; i < n; i++ {
		childOff[i+1] = childOff[i] + childCount[i]
	}
	children := make([]ir.BlockID, totalChildren)
	childPos := make([]int32, n)
	copy(childPos, childOff[:n])
	for _, blk := range rpo[1:] {
		if d := idom[blk]; d != undef && d != blk {
			children[childPos[d]] = blk
			childPos[d]++
		}
	}

	return &domTree{
		rpo:      rpo,
		rpoNum:   rpoNum,
		idom:     idom,
		predsOff: predsOff,
		preds:    preds,
		childOff: childOff,
		children: children,
	}, true
}

func (d *domTree) dominates(a, b ir.BlockID) bool {
	if a == b {
		return true
	}
	ra := d.rpoNum[a]
	if ra < 0 || d.rpoNum[b] < 0 {
		return false
	}
	cur := b
	for d.rpoNum[cur] > ra {
		next := d.idom[cur]
		if next == cur || next == ^ir.BlockID(0) {
			return false
		}
		cur = next
	}
	return cur == a
}
