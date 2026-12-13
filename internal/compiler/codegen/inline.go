package codegen

import (
	"math/bits"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// A leaf expression has no observable work except its returned scalar values
// (and, when guarded-memory expansion is enabled, default-memory integer
// loads/stores that trap cleanly via hardware guard pages). Limit both the
// input and the expansion; shared expressions are emitted once.
type leafExpression struct {
	op                uint32
	bits              uint64
	argument          slots.Slot
	left, right, cond *leafExpression
	memOffset         uint64
	sourceOff         uint64
	immediate         bool
}

func isScalarIntegerLoad(op uint32) bool {
	return op == 0x28 || op == 0x29 || op >= 0x2c && op <= 0x35
}

func isScalarIntegerStore(op uint32) bool {
	return op == 0x36 || op == 0x37 || op >= 0x3a && op <= 0x3e
}

func isLeafIntegerUnary(op uint32) bool {
	return op == 0x45 || op == 0x50 || armIntegerUnary(op)
}

func leafBoundedShiftInput(n *leafExpression, shift int) bool {
	if n == nil || shift <= 0 || shift >= 32 {
		return false
	}
	if n.op == 0x71 { // i32.and
		limit := uint64(1) << (32 - shift)
		if n.right != nil && n.right.op == 0x41 && uint64(uint32(n.right.bits)) < limit {
			return true
		}
		if n.left != nil && n.left.op == 0x41 && uint64(uint32(n.left.bits)) < limit {
			return true
		}
	}
	if n.op == 0x76 && n.right != nil && n.right.op == 0x41 && (n.right.bits&31) >= uint64(shift) {
		return true
	}
	return false
}

// CanExpandLeaf bounds optional call expansion before building a target index.
func CanExpandLeaf(f *slots.Function, callees map[uint32]*slots.Function) bool {
	return canExpandLeaf(f, callees, false, false)
}

// CanExpandGuardedReadOnlyLeaf admits straight-line read-only leaf helpers
// whose only side effect is default-memory integer loads under guard pages.
func CanExpandGuardedReadOnlyLeaf(f *slots.Function, callees map[uint32]*slots.Function) bool {
	return canExpandLeaf(f, callees, true, false)
}

// CanExpandGuardedLeaf additionally admits leaf helpers with default-memory
// integer loads and stores under hardware guard pages.
func CanExpandGuardedLeaf(f *slots.Function, callees map[uint32]*slots.Function) bool {
	return canExpandLeaf(f, callees, true, true)
}

func canExpandLeaf(f *slots.Function, callees map[uint32]*slots.Function, guardedMemory, allowStores bool) bool {
	if f == nil || len(f.Signature.Params) > 32 {
		return false
	}
	inputs := make([]slots.Slot, len(f.Signature.Params))
	for i := range inputs {
		inputs[i] = slots.Slot(i)
	}
	_, ok := planLeafExpressions(f, inputs, callees, guardedMemory, allowStores)
	return ok
}

type leafExpansion struct {
	values        []*leafExpression
	effects       []*leafExpression
	slots, frames uint32
	visits        uint32
	memLoads      int
	memStores     int
}

// Limit both call depth and total visited slot instructions, including repeated
// calls to a shared definition. Exhaustion only rejects optional expansion.
type leafBuilder struct {
	callees       map[uint32]*slots.Function
	active        map[*slots.Function]bool
	remaining     int
	guardedMemory bool
	allowStores   bool
	memLoads      int
	memStores     int
}

func planLeafExpressions(f *slots.Function, inputs []slots.Slot, callees map[uint32]*slots.Function, guardedMemory, allowStores bool) (*leafExpansion, bool) {
	maxOps := 32
	if guardedMemory {
		maxOps = 64
	}
	if f == nil || len(inputs) > 32 || len(inputs) != len(f.Signature.Params) || len(f.Code) == 0 || len(f.Code) > maxOps || len(f.Slots) > 32 {
		return nil, false
	}
	arguments := make(map[slots.Slot]*leafExpression, len(inputs))
	values := make([]*leafExpression, len(inputs))
	for i, slot := range inputs {
		n := arguments[slot]
		if n == nil {
			n = &leafExpression{argument: slot}
			arguments[slot] = n
		}
		values[i] = n
	}
	b := leafBuilder{callees: callees, active: map[*slots.Function]bool{}, remaining: 256, guardedMemory: guardedMemory, allowStores: guardedMemory && allowStores}
	plan, ok := b.build(f, values, 0)
	if ok {
		plan.visits = uint32(256 - b.remaining)
		plan.memLoads = b.memLoads
		plan.memStores = b.memStores
	}
	return plan, ok
}

type pureArmOutcome struct {
	returned bool
	joinPC   int
	values   []*leafExpression
	results  []*leafExpression
}

func applyLeafEdgeMoves(f *slots.Function, edge slots.Edge, values []*leafExpression) bool {
	for _, move := range f.Moves[edge.Start : edge.Start+edge.Count] {
		if move.Src == slots.NoSlot || values[move.Src] == nil {
			return false
		}
		values[move.Dst] = values[move.Src]
	}
	return true
}

func mergeLeafSlots(cond *leafExpression, trueVals, falseVals []*leafExpression) []*leafExpression {
	merged := make([]*leafExpression, len(trueVals))
	for i := range trueVals {
		tv, fv := trueVals[i], falseVals[i]
		if tv == fv {
			merged[i] = tv
		} else if tv != nil && fv != nil {
			merged[i] = &leafExpression{op: 0x1b, left: tv, right: fv, cond: cond}
		}
	}
	return merged
}

func mergeLeafResults(cond *leafExpression, trueRes, falseRes []*leafExpression) ([]*leafExpression, bool) {
	if len(trueRes) != len(falseRes) {
		return nil, false
	}
	out := make([]*leafExpression, len(trueRes))
	for i := range trueRes {
		if trueRes[i] == nil || falseRes[i] == nil {
			return nil, false
		}
		if trueRes[i] == falseRes[i] {
			out[i] = trueRes[i]
		} else {
			out[i] = &leafExpression{op: 0x1b, left: trueRes[i], right: falseRes[i], cond: cond}
		}
	}
	return out, true
}

func evalLeafPureOp(f *slots.Function, in slots.Instruction, values []*leafExpression) (*leafExpression, bool, bool) {
	get := func(s slots.Slot) *leafExpression {
		if s == slots.NoSlot {
			return nil
		}
		return values[s]
	}
	source := f.Sources[in.Source].Wasm
	switch op := in.Op; {
	case op == 1 || op == 0x1a:
		return nil, true, true
	case op == 0x20:
		n := get(slots.Slot(source.A))
		return n, false, n != nil
	case op == 0x21 || op == 0x22:
		n := get(in.A)
		if n == nil {
			return nil, false, false
		}
		values[source.A] = n
		return n, false, true
	case op == 0x41 || op == 0x42:
		bitsVal := source.Bits
		if op == 0x41 {
			bitsVal = uint64(uint32(bitsVal))
		}
		return &leafExpression{op: op, bits: bitsVal}, false, true
	case op == 0x1b:
		n := &leafExpression{op: op, left: get(in.A), right: get(in.B), cond: get(in.C)}
		return n, false, n.left != nil && n.right != nil && n.cond != nil
	case isLeafIntegerUnary(op):
		n := &leafExpression{op: op, left: get(in.A)}
		if n.left == nil {
			return nil, false, false
		}
		return foldLeafExpression(n), false, true
	case op >= 0x45 && op <= 0x5a || op >= 0x6a && op <= 0x8a && !scalarCanTrap(op):
		n := &leafExpression{op: op, left: get(in.A), right: get(in.B)}
		if n.left == nil || n.right == nil {
			return nil, false, false
		}
		return foldLeafExpression(n), false, true
	default:
		return nil, false, false
	}
}

// evalPureArm symbolically evaluates a short, strictly-forward, side-effect-free
// branch arm so pure diamond control flow can be if-converted into select ops.
func (b *leafBuilder) evalPureArm(f *slots.Function, startPC int, initial []*leafExpression, stopAt int, diamondDepth int) (pureArmOutcome, bool) {
	vals := append([]*leafExpression(nil), initial...)
	steps := 0
	for cur := startPC; cur < len(f.Code); cur++ {
		if stopAt >= 0 && cur == stopAt {
			return pureArmOutcome{joinPC: cur, values: vals}, true
		}
		if steps >= 16 || b.remaining == 0 {
			return pureArmOutcome{}, false
		}
		steps++
		b.remaining--
		in := f.Code[cur]
		switch op := in.Op; {
		case op == slots.ControlBase+uint32(ir.Jump):
			edge := f.Edges[in.Extra]
			if int(edge.PC) <= cur || !applyLeafEdgeMoves(f, edge, vals) {
				return pureArmOutcome{}, false
			}
			if stopAt < 0 || int(edge.PC) == stopAt {
				return pureArmOutcome{joinPC: int(edge.PC), values: vals}, true
			}
			if int(edge.PC) > stopAt {
				return pureArmOutcome{}, false
			}
			cur = int(edge.PC) - 1
		case op == slots.ControlBase+uint32(ir.If):
			cond := vals[in.A]
			if cond == nil {
				return pureArmOutcome{}, false
			}
			if cond.op == 0x41 {
				idx := in.Extra
				if uint32(cond.bits) == 0 {
					idx++
				}
				edge := f.Edges[idx]
				if int(edge.PC) <= cur || !applyLeafEdgeMoves(f, edge, vals) {
					return pureArmOutcome{}, false
				}
				if stopAt >= 0 && int(edge.PC) > stopAt {
					return pureArmOutcome{}, false
				}
				cur = int(edge.PC) - 1
				continue
			}
			if diamondDepth >= 2 {
				return pureArmOutcome{}, false
			}
			out, ok := b.evalPureDiamond(f, cur, cond, vals, diamondDepth+1)
			if !ok {
				return pureArmOutcome{}, false
			}
			if out.returned {
				return out, true
			}
			vals = out.values
			if stopAt >= 0 && out.joinPC > stopAt {
				return pureArmOutcome{}, false
			}
			cur = out.joinPC - 1
		case op == slots.ControlBase+uint32(ir.Return):
			if int(in.Count) != len(f.Signature.Results) {
				return pureArmOutcome{}, false
			}
			res := make([]*leafExpression, in.Count)
			for i, slot := range f.Args[in.Extra : in.Extra+in.Count] {
				res[i] = vals[slot]
				if res[i] == nil {
					return pureArmOutcome{}, false
				}
			}
			return pureArmOutcome{returned: true, results: res}, true
		default:
			n, noop, ok := evalLeafPureOp(f, in, vals)
			if !ok {
				return pureArmOutcome{}, false
			}
			if !noop && in.Dst != slots.NoSlot {
				vals[in.Dst] = n
			}
		}
	}
	return pureArmOutcome{}, false
}

func (b *leafBuilder) evalPureDiamond(f *slots.Function, pc int, cond *leafExpression, baseValues []*leafExpression, diamondDepth int) (pureArmOutcome, bool) {
	in := f.Code[pc]
	eTrue, eFalse := f.Edges[in.Extra], f.Edges[in.Extra+1]
	if int(eTrue.PC) <= pc || int(eFalse.PC) <= pc {
		return pureArmOutcome{}, false
	}
	trueSeed := append([]*leafExpression(nil), baseValues...)
	falseSeed := append([]*leafExpression(nil), baseValues...)
	if !applyLeafEdgeMoves(f, eTrue, trueSeed) || !applyLeafEdgeMoves(f, eFalse, falseSeed) {
		return pureArmOutcome{}, false
	}
	if eTrue.PC == eFalse.PC {
		return pureArmOutcome{joinPC: int(eTrue.PC), values: mergeLeafSlots(cond, trueSeed, falseSeed)}, true
	}
	// Check 1-sided diamonds first (the common `if (cond) { ... }` form).
	if eTrue.PC < eFalse.PC {
		if arm, ok := b.evalPureArm(f, int(eTrue.PC), trueSeed, int(eFalse.PC), diamondDepth); ok && !arm.returned && arm.joinPC == int(eFalse.PC) {
			return pureArmOutcome{joinPC: int(eFalse.PC), values: mergeLeafSlots(cond, arm.values, falseSeed)}, true
		}
	} else {
		if arm, ok := b.evalPureArm(f, int(eFalse.PC), falseSeed, int(eTrue.PC), diamondDepth); ok && !arm.returned && arm.joinPC == int(eTrue.PC) {
			return pureArmOutcome{joinPC: int(eTrue.PC), values: mergeLeafSlots(cond, trueSeed, arm.values)}, true
		}
	}
	// General 2-sided diamond or dual-return diamond.
	tArm, tOK := b.evalPureArm(f, int(eTrue.PC), trueSeed, -1, diamondDepth)
	fArm, fOK := b.evalPureArm(f, int(eFalse.PC), falseSeed, -1, diamondDepth)
	if !tOK || !fOK {
		return pureArmOutcome{}, false
	}
	if tArm.returned && fArm.returned {
		res, ok := mergeLeafResults(cond, tArm.results, fArm.results)
		if !ok {
			return pureArmOutcome{}, false
		}
		return pureArmOutcome{returned: true, results: res}, true
	}
	if tArm.returned || fArm.returned {
		return pureArmOutcome{}, false
	}
	if tArm.joinPC < fArm.joinPC {
		adv, ok := b.evalPureArm(f, tArm.joinPC, tArm.values, fArm.joinPC, diamondDepth)
		if !ok || adv.returned || adv.joinPC != fArm.joinPC {
			return pureArmOutcome{}, false
		}
		tArm = adv
	} else if fArm.joinPC < tArm.joinPC {
		adv, ok := b.evalPureArm(f, fArm.joinPC, fArm.values, tArm.joinPC, diamondDepth)
		if !ok || adv.returned || adv.joinPC != tArm.joinPC {
			return pureArmOutcome{}, false
		}
		fArm = adv
	}
	if tArm.joinPC != fArm.joinPC || tArm.joinPC <= pc {
		return pureArmOutcome{}, false
	}
	return pureArmOutcome{joinPC: tArm.joinPC, values: mergeLeafSlots(cond, tArm.values, fArm.values)}, true
}

func (b *leafBuilder) build(f *slots.Function, inputs []*leafExpression, depth int) (*leafExpansion, bool) {
	maxOps := 32
	if b.guardedMemory {
		maxOps = 64
	}
	if f == nil || depth == 8 || b.active[f] || len(f.Code) == 0 || len(f.Code) > maxOps || len(f.Slots) > 32 ||
		len(f.Slots) < int(f.LocalCount) || len(inputs) > int(f.LocalCount) ||
		len(inputs) != len(f.Signature.Params) || len(f.Signature.Results) > 8 || len(f.Code) > b.remaining || checkFunction(f) != nil {
		return nil, false
	}
	b.active[f] = true
	defer delete(b.active, f)
	plan := &leafExpansion{slots: uint32(len(f.Slots)), frames: 1}
	values := make([]*leafExpression, len(f.Slots))
	for i, typ := range f.Slots {
		if typ != wasm.I32 && typ != wasm.I64 {
			return nil, false
		}
		if i < len(inputs) {
			values[i] = inputs[i]
		} else if i < int(f.LocalCount) {
			values[i] = &leafExpression{op: 0x41}
			if typ == wasm.I64 {
				values[i].op = 0x42
			}
		}
	}
	get := func(s slots.Slot) *leafExpression {
		if s == slots.NoSlot {
			return nil
		}
		return values[s]
	}
	for pc := 0; pc < len(f.Code); pc++ {
		if b.remaining == 0 {
			return nil, false
		}
		b.remaining--
		in := f.Code[pc]
		source := f.Sources[in.Source].Wasm
		var n *leafExpression
		switch op := in.Op; {
		case op == 0x10 || op == 0x12:
			callee := b.callees[source.A]
			if callee == nil || int(in.Count) != len(callee.Signature.Params) {
				return nil, false
			}
			if op == 0x10 {
				if uint64(in.Extra)+uint64(in.Count)+uint64(len(callee.Signature.Results)) > uint64(len(f.Args)) {
					return nil, false
				}
			} else {
				if uint64(in.Extra)+uint64(in.Count) > uint64(len(f.Args)) || !slices.Equal(callee.Signature.Results, f.Signature.Results) {
					return nil, false
				}
			}
			args := make([]*leafExpression, in.Count)
			for i, slot := range f.Args[in.Extra : in.Extra+in.Count] {
				args[i] = get(slot)
				if args[i] == nil || f.Slots[slot] != callee.Signature.Params[i] {
					return nil, false
				}
			}
			child, ok := b.build(callee, args, depth+1)
			if !ok {
				return nil, false
			}
			plan.effects = append(plan.effects, child.effects...)
			if op == 0x12 {
				plan.slots = max(plan.slots, child.slots)
				plan.frames = max(plan.frames, child.frames)
				plan.values = child.values
				return plan, true
			}
			for i, value := range child.values {
				slot := f.Args[in.Extra+in.Count+uint32(i)]
				if f.Slots[slot] != callee.Signature.Results[i] {
					return nil, false
				}
				values[slot] = value
			}
			// Sequential children share frame space; only the deepest active
			// chain contributes to the original logical stack requirement.
			plan.slots = max(plan.slots, uint32(len(f.Slots))+child.slots)
			plan.frames = max(plan.frames, 1+child.frames)
			continue
		case b.guardedMemory && isScalarIntegerLoad(op):
			if source.Memory != 0 || source.MemoryOffset() > nativeabi.GuardedMemoryMaxOffset ||
				in.A == slots.NoSlot || f.Slots[in.A] != wasm.I32 || b.memLoads >= 8 || b.memLoads+b.memStores >= 12 {
				return nil, false
			}
			addr := get(in.A)
			if addr == nil {
				return nil, false
			}
			b.memLoads++
			n = &leafExpression{op: op, left: addr, memOffset: source.MemoryOffset(), sourceOff: source.Offset}
			plan.effects = append(plan.effects, n)
		case b.allowStores && isScalarIntegerStore(op):
			if source.Memory != 0 || source.MemoryOffset() > nativeabi.GuardedMemoryMaxOffset ||
				in.A == slots.NoSlot || in.B == slots.NoSlot || f.Slots[in.A] != wasm.I32 ||
				b.memStores >= 8 || b.memLoads+b.memStores >= 12 {
				return nil, false
			}
			addr, val := get(in.A), get(in.B)
			if addr == nil || val == nil {
				return nil, false
			}
			b.memStores++
			plan.effects = append(plan.effects, &leafExpression{op: op, left: addr, right: val, memOffset: source.MemoryOffset(), sourceOff: source.Offset})
			continue
		case op == slots.ControlBase+uint32(ir.Jump) || op == slots.ControlBase+uint32(ir.If):
			index := in.Extra
			if op == slots.ControlBase+uint32(ir.If) {
				condition := get(in.A)
				if condition == nil {
					return nil, false
				}
				if condition.op != 0x41 {
					out, ok := b.evalPureDiamond(f, pc, condition, values, 1)
					if !ok {
						return nil, false
					}
					if out.returned {
						plan.values = out.results
						return plan, true
					}
					values = out.values
					pc = out.joinPC - 1
					continue
				}
				if uint32(condition.bits) == 0 {
					index++
				}
			}
			edge := f.Edges[index]
			if !applyLeafEdgeMoves(f, edge, values) {
				return nil, false
			}
			pc = int(edge.PC) - 1
			continue
		case op == slots.ControlBase+uint32(ir.Return):
			if int(in.Count) != len(f.Signature.Results) {
				return nil, false
			}
			plan.values = make([]*leafExpression, in.Count)
			for i, slot := range f.Args[in.Extra : in.Extra+in.Count] {
				plan.values[i] = get(slot)
				if plan.values[i] == nil {
					return nil, false
				}
			}
			return plan, true
		default:
			var noop, ok bool
			n, noop, ok = evalLeafPureOp(f, in, values)
			if !ok {
				return nil, false
			}
			if noop {
				continue
			}
		}
		if n == nil {
			return nil, false
		}
		if in.Dst != slots.NoSlot {
			values[in.Dst] = n
		}
	}
	return nil, false
}

func (e *functionEmitter) leafCodeBudget(plan *leafExpansion) bool {
	limit := max(uint32(512), uint32(len(e.f.Code))*6)
	return e.inlinedOps+plan.visits <= limit
}

// emitLeafBody emits the planned leaf effects and expressions into a temporary
// assembler buffer, returning the register holding each result expression.
func (e *functionEmitter) emitLeafBody(plan *leafExpansion, results []*leafExpression, outputs []slots.Slot, protected map[byte]bool, allowGuardedMem bool) (*assembler, *functionEmitter, map[*leafExpression]byte, bool) {
	a := assembler{arch: e.a.arch, bounded: true, limit: e.a.limit, labels: make([]int, 1, 8)}
	t := functionEmitter{a: &a, f: &slots.Function{Slots: []wasm.ValueType{wasm.I64, wasm.I32, wasm.I64}}, registers: map[slots.Slot]byte{}, unmetered: true, guardedMemory: allowGuardedMem}
	// These are ordinary allocated registers, never context, frame, SIMD,
	// memory-cache, operand scratch or immutable constant-pool registers.
	pool := e.integerRegisterPool()
	freePool := 0
	for _, r := range pool {
		if !protected[r] {
			freePool++
		}
	}
	if freePool > 0 {
		if a.arch == "arm64" && len(e.f.Slots) < 2048 {
			// x11 and x13 are never live caller homes, constant-pool, or
			// memory-base registers and are safe scratch inside inlineLeaf.
			pool = append(append([]byte(nil), pool...), 11, 13)
		} else if a.arch == "amd64" {
			// r8 is never a caller home, operand scratch, or memory base.
			pool = append(append([]byte(nil), pool...), 8)
		}
	}
	uses, regs := map[*leafExpression]int{}, map[*leafExpression]byte{}
	seen := map[*leafExpression]bool{}
	var order []*leafExpression
	var visit func(*leafExpression, bool)
	visit = func(n *leafExpression, countUse bool) {
		if countUse {
			uses[n]++
		}
		if seen[n] {
			return
		}
		seen[n] = true
		if n.left != nil {
			visit(n.left, true)
			if n.right != nil {
				if n.op != 0x1b && !isScalarIntegerStore(n.op) && (n.right.op == 0x41 || n.right.op == 0x42) && len(pool) >= 2 {
					probe := functionEmitter{a: &assembler{arch: a.arch}, registers: map[slots.Slot]byte{0: pool[0], 1: pool[1]}}
					n.immediate = probe.registerImmediate(n.op, 0, 1, n.right.bits)
				}
				if !n.immediate {
					visit(n.right, true)
				}
			}
			if n.cond != nil {
				visit(n.cond, true)
			}
		}
		order = append(order, n)
	}
	for _, eff := range plan.effects {
		visit(eff, false)
	}
	for _, result := range results {
		visit(result, true)
	}
	// A single-use product can feed arm64 MADD without materializing a
	// temporary. Shared products remain separate, including returned aliases.
	type multiplyAdd struct{ product, addend *leafExpression }
	fused, skipped := map[*leafExpression]multiplyAdd{}, map[*leafExpression]bool{}
	scaledMem := map[*leafExpression]*leafExpression{}
	if a.arch == "arm64" {
		for _, n := range order {
			if (isScalarIntegerLoad(n.op) || isScalarIntegerStore(n.op)) && n.memOffset < 1<<24 && n.left != nil && n.left.op == 0x74 &&
				n.left.immediate && uses[n.left] == 1 && n.left.right != nil && n.left.right.op == 0x41 {
				_, size := memoryAccess(n.op)
				shift := bits.TrailingZeros32(size)
				if shift > 0 && (n.left.right.bits&31) == uint64(shift) && leafBoundedShiftInput(n.left.left, shift) {
					scaledMem[n] = n.left.left
					skipped[n.left] = true
					continue
				}
			}
			if n.op != 0x6a && n.op != 0x7c || n.immediate {
				continue
			}
			for _, pair := range [][2]*leafExpression{{n.left, n.right}, {n.right, n.left}} {
				product := pair[0]
				if product != nil && product.op == n.op+2 && !product.immediate && uses[product] == 1 {
					fused[n], skipped[product] = multiplyAdd{product, pair[1]}, true
					break
				}
			}
		}
	}
	// Install all register-resident arguments before loading any spilled
	// argument so a spilled load never clobbers a non-protected caller
	// argument register that appears later in evaluation order.
	for _, n := range order {
		if n.op == 0 {
			if r, ok := e.registers[e.frameRead(n.argument)]; ok {
				regs[n] = r
			}
		}
	}
	for _, n := range order {
		if n.op == 0 {
			if _, ok := regs[n]; ok {
				continue
			}
			// Load a spilled caller argument into any free non-protected pool register.
			found := false
			for _, cand := range pool {
				if protected[cand] {
					continue
				}
				busy := false
				for _, vr := range regs {
					if vr == cand {
						busy = true
						break
					}
				}
				if busy {
					continue
				}
				loader := *e
				loader.a = &a
				loader.registers = nil
				loader.frameRegister(n.argument, cand, false, false)
				regs[n], found = cand, true
				break
			}
			if !found {
				return nil, nil, nil, false
			}
		}
	}
	emitGuardedAccess := func(n *leafExpression, load bool, dstReg, valReg byte, scaledIdx *leafExpression, isScaled bool) {
		_, size := memoryAccess(n.op)
		addrReg := regs[n.left]
		if isScaled {
			addrReg = regs[scaledIdx]
		}
		offset := n.memOffset
		if load {
			t.registers = map[slots.Slot]byte{0: dstReg}
		} else {
			t.registers = map[slots.Slot]byte{2: valReg}
		}
		inOp := slots.Instruction{Op: n.op, Dst: 0}
		if !load {
			inOp = slots.Instruction{Op: n.op, B: 2}
		}
		if a.arch == "arm64" {
			base := byte(16)
			if offset != 0 {
				if offset < 4096 {
					a.word(0x91000209 | uint32(offset)<<10)
					base = 9
				} else if offset < 1<<24 {
					a.word(0x91400209 | uint32(offset>>12)<<10)
					if lo := uint32(offset & 4095); lo != 0 {
						a.word(0x91000129 | lo<<10)
					}
					base = 9
				} else {
					a.word(0x8b204209 | uint32(addrReg)<<16)
					t.memoryOffsetARM64(offset)
					base, addrReg = 9, 31
				}
			}
			t.beginGuardTrap(n.sourceOff)
			t.memoryARM64Scaled(inOp, load, size, base, addrReg, 0, isScaled)
			t.finishGuardTrap()
		} else {
			t.registerMove(0, addrReg, false)
			t.beginGuardTrap(n.sourceOff)
			t.memoryAMD64At(inOp, load, size, 0, uint32(offset))
			t.finishGuardTrap()
		}
	}
	for _, n := range order {
		if n.op == 0 || skipped[n] {
			continue
		}
		if n.op == 0x41 || n.op == 0x42 {
			if r, ok := e.constantRegisters[n.bits]; ok {
				regs[n] = r
				continue
			}
		}
		consumed := map[*leafExpression]int{}
		combination, combined := fused[n]
		scaledIdx, isScaled := scaledMem[n]
		if combined {
			consumed[combination.product.left]++
			consumed[combination.product.right]++
			consumed[combination.addend]++
		} else if isScaled {
			consumed[scaledIdx]++
		} else if n.left != nil {
			consumed[n.left]++
		}
		if !combined && !isScaled && n.right != nil && !n.immediate {
			consumed[n.right]++
		} else if isScaled && n.right != nil {
			consumed[n.right]++
		}
		if n.cond != nil {
			consumed[n.cond]++
		}
		if isScalarIntegerStore(n.op) {
			emitGuardedAccess(n, false, 0, regs[n.right], scaledIdx, isScaled)
			for v, count := range consumed {
				uses[v] -= count
			}
			continue
		}
		selected := false
		candidates := append([]byte(nil), pool...)
		for i, result := range results {
			if result == n && i < len(outputs) {
				if r, ok := e.registers[outputs[i]]; ok {
					candidates = append([]byte{r}, candidates...)
				}
			}
		}
		for _, r := range candidates {
			if protected[r] {
				continue
			}
			busy := false
			for v, vr := range regs {
				if vr == r && uses[v] > consumed[v] {
					busy = true
				}
			}
			if busy {
				continue
			}
			t.registers = map[slots.Slot]byte{0: r}
			if n.left != nil && !isScaled {
				t.registers[1] = regs[n.left]
			}
			if n.right != nil && !n.immediate {
				t.registers[2] = regs[n.right]
			}
			if combined {
				p := combination.product
				a.arm(integerWide(n.op), 0x1b000000|uint32(regs[p.right])<<16|uint32(regs[combination.addend])<<10|uint32(regs[p.left])<<5|uint32(r))
			} else if isScalarIntegerLoad(n.op) {
				emitGuardedAccess(n, true, r, 0, scaledIdx, isScaled)
			} else if n.op == 0x1b {
				t.selectCondition(regs[n.cond])
				t.selectBits(r, regs[n.left], regs[n.right])
			} else if n.op == 0x41 || n.op == 0x42 {
				if a.arch == "arm64" {
					a.aconst(uint32(r), n.bits, n.bits > 0xffffffff)
				} else {
					a.xconst(r, n.bits)
				}
			} else if n.immediate {
				if !t.registerImmediate(n.op, 0, 1, n.right.bits) {
					continue
				}
			} else if !t.registerInteger(n.op, 0, 1, 2) {
				continue
			}
			regs[n], selected = r, true
			break
		}
		if !selected {
			return nil, nil, nil, false
		}
		for v, count := range consumed {
			uses[v] -= count
		}
	}
	return &a, &t, regs, true
}

func (e *functionEmitter) spliceLeafCode(a *assembler, t *functionEmitter) bool {
	if len(t.guardTrapSites) == 0 {
		e.a.bytes(a.code...)
		return true
	}
	prev := 0
	for _, site := range t.guardTrapSites {
		at, ok := a.labelAt(site.pcLabel)
		if !ok || at < prev || at > len(a.code) {
			return false
		}
		e.a.bytes(a.code[prev:at]...)
		e.beginGuardTrap(site.source)
		e.markGuardTrap()
		prev = at
	}
	e.a.bytes(a.code[prev:]...)
	return true
}

// inlineLeaf emits into a temporary buffer first: register pressure or an
// unsupported instruction leaves the original native call completely intact.
// All original continuations, call polls and caller slots remain authoritative.
func (e *functionEmitter) inlineLeaf(pc int, callee *slots.Function, callees map[uint32]*slots.Function) (int, bool) {
	if !e.unmetered || callee == nil {
		return pc, false
	}
	in := e.f.Code[pc]
	if in.Op != 0x10 && in.Op != 0x11 {
		return pc, false
	}
	inputs := e.f.Args[in.Extra : in.Extra+in.Count]
	if in.Op == 0x11 {
		if len(inputs) == 0 {
			return pc, false
		}
		inputs = inputs[:len(inputs)-1]
	}
	allowGuardedMem := e.guardedMemory && (in.Op == 0x10 || in.Op == 0x11)
	allowStores := in.Op == 0x10 && e.guardedMemory
	plan, ok := planLeafExpressions(callee, inputs, callees, allowGuardedMem, allowStores)
	if !ok || !e.leafCodeBudget(plan) || uint64(in.Extra)+uint64(in.Count)+uint64(len(plan.values)) > uint64(len(e.f.Args)) {
		return pc, false
	}
	for i, slot := range inputs {
		if e.f.Slots[slot] != callee.Signature.Params[i] {
			return pc, false
		}
	}
	results := plan.values
	outputs := append([]slots.Slot(nil), e.f.Args[in.Extra+in.Count:in.Extra+in.Count+uint32(len(results))]...)
	outputTypes := append([]wasm.ValueType(nil), callee.Signature.Results...)
	end := pc
	if len(outputs) == 1 && pc+1 < e.codeLimit() && pc/256 == (pc+1)/256 {
		next := e.f.Code[pc+1]
		if (next.Op == 0x21 || next.Op == 0x22) && next.A == outputs[0] {
			local := slots.Slot(e.f.Sources[next.Source].Wasm.A)
			original := outputs[0]
			outputs[0], end = local, pc+1
			for _, slot := range []slots.Slot{original, next.Dst} {
				if slot != slots.NoSlot && slot != local && !e.overwrittenBeforeExit(end+1, slot) {
					duplicate := false
					for _, existing := range outputs {
						duplicate = duplicate || existing == slot
					}
					if !duplicate {
						outputs = append(outputs, slot)
						results = append(results, results[0])
						outputTypes = append(outputTypes, outputTypes[0])
					}
				}
			}
		}
	}
	outputSlots := map[slots.Slot]bool{}
	for i, slot := range outputs {
		if outputSlots[slot] || e.f.Slots[slot] != outputTypes[i] {
			return pc, false
		}
		outputSlots[slot] = true
	}
	protected := map[byte]bool{}
	for slot, r := range e.registers {
		if !outputSlots[slot] && !e.overwrittenBeforeExit(end+1, slot) {
			protected[r] = true
		}
	}
	a, t, regs, ok := e.emitLeafBody(plan, results, outputs, protected, allowGuardedMem)
	if !ok {
		return pc, false
	}
	// Publish simultaneous results without clobbering another pending result,
	// breaking register swap cycles via operandRegister(0).
	pending := make([]bool, len(results))
	sources := make([]byte, len(results))
	for i, n := range results {
		pending[i], sources[i] = true, regs[n]
	}
	writer := *e
	writer.a = a
	for remaining := len(results); remaining != 0; {
		progress := false
		for i := range results {
			if !pending[i] {
				continue
			}
			dst, register := e.registers[outputs[i]]
			busy := false
			for j := range results {
				if j != i && pending[j] && register && sources[j] == dst && sources[i] != dst {
					busy = true
					break
				}
			}
			if busy {
				continue
			}
			if register {
				writer.registerMove(dst, sources[i], true)
			} else {
				writer.registerMove(writer.operandRegister(0), sources[i], true)
				writer.slotStore(outputs[i], 0, false)
			}
			pending[i], progress = false, true
			remaining--
		}
		if !progress {
			// Every remaining pending output is in a pure register-to-register cycle.
			// Save one cycle element into operandRegister(0) to break the cycle.
			for i := range results {
				if !pending[i] {
					continue
				}
				dst := e.registers[outputs[i]]
				tmp := writer.operandRegister(0)
				writer.registerMove(tmp, dst, true)
				for j := range results {
					if pending[j] && sources[j] == dst {
						sources[j] = tmp
					}
				}
				break
			}
		}
	}
	if !e.spliceLeafCode(a, t) {
		return pc, false
	}
	e.inlineSlots = max(e.inlineSlots, plan.slots)
	e.inlineFrames = max(e.inlineFrames, plan.frames)
	e.inlinedOps += plan.visits
	return end, true
}

// inlineTailLeaf expands a direct return_call (0x12) to an eligible leaf callee
// on ARM64 fast linked-return frames, avoiding child frame setup and transfer.
func (e *functionEmitter) inlineTailLeaf(pc int, callee *slots.Function, callees map[uint32]*slots.Function) bool {
	if !e.fastCallRecord() || callee == nil || len(callee.Signature.Results) > 1 {
		return false
	}
	in := e.f.Code[pc]
	if in.Op != 0x12 || uint64(in.Extra)+uint64(in.Count) > uint64(len(e.f.Args)) ||
		!slices.Equal(callee.Signature.Results, e.f.Signature.Results) {
		return false
	}
	for _, r := range callee.Signature.Results {
		if r != wasm.I32 && r != wasm.I64 {
			return false
		}
	}
	inputs := e.f.Args[in.Extra : in.Extra+in.Count]
	for i, slot := range inputs {
		if i >= len(callee.Signature.Params) || e.f.Slots[slot] != callee.Signature.Params[i] {
			return false
		}
	}
	plan, ok := planLeafExpressions(callee, inputs, callees, e.guardedMemory, e.guardedMemory)
	if !ok || !e.leafCodeBudget(plan) {
		return false
	}
	// After passing the callView/callTop guard below, execution never returns
	// to this function, so no caller register needs preservation past its inputs.
	a, t, regs, ok := e.emitLeafBody(plan, plan.values, nil, map[byte]bool{}, e.guardedMemory)
	if !ok {
		return false
	}
	if len(plan.values) == 1 {
		writer := *e
		writer.a = a
		writer.registerMove(e.callReg(7), regs[plan.values[0]], true)
	}
	fallback := e.a.label()
	e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))
	e.callBranchZero(2, fallback, false)
	e.callBranchZero(callTop, fallback, false)
	if !e.spliceLeafCode(a, t) {
		return false
	}
	e.callMeta(true, false)
	if len(plan.values) == 1 {
		e.callMove(1, 7)
	}
	if e.nativeFunction == 0 {
		e.callMemory(0, e.callReg(3), e.callRecordOffset(nativeabi.CallFunctionOffset), false, true)
		e.callStore(0, e.callContext(), uint32(nativeabi.FunctionOffset))
	}
	e.a.word(0xa9400000 | (e.callRecordOffset(nativeabi.CallUsedOffset)/8)<<15 | 30<<10 | uint32(e.callReg(3))<<5 | uint32(e.callReg(callUsed))) // ldp x28, x30, [x14, #48]
	e.callAdvance(callDepth, -1)
	e.callAdvance(callTop, -1)
	if e.calleeSavedCalls {
		skipPop := e.a.label()
		e.emitBranchIfAtEntrySP(skipPop)
		e.emitCalleeSavedEpilogue(false)
		e.a.mark(skipPop)
	}
	e.a.word(0xd65f03c0) // ret
	e.linkedCallExits = append(e.linkedCallExits, linkedCallExit{
		label: fallback, pc: uint32(pc), cont: uint32(pc),
		source: e.f.Sources[in.Source].Wasm.Offset, status: nativeabi.Call,
		registers: e.currentRegisterPlan(),
	})
	e.inlineSlots = max(e.inlineSlots, plan.slots)
	e.inlineFrames = max(e.inlineFrames, plan.frames)
	e.inlinedOps += plan.visits
	return true
}
