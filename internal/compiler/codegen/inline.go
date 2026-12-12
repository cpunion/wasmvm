package codegen

import (
	"math/bits"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// A leaf expression has no observable work except its returned scalar values
// (and, when guarded-memory expansion is enabled, read-only default-memory
// integer loads that trap cleanly via hardware guard pages). Limit both the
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
	return canExpandLeaf(f, callees, false)
}

// CanExpandGuardedLeaf additionally admits straight-line read-only leaf helpers
// whose only side effect is default-memory integer loads under hardware guard pages.
func CanExpandGuardedLeaf(f *slots.Function, callees map[uint32]*slots.Function) bool {
	return canExpandLeaf(f, callees, true)
}

func canExpandLeaf(f *slots.Function, callees map[uint32]*slots.Function, guardedMemory bool) bool {
	if f == nil || len(f.Signature.Params) > 32 {
		return false
	}
	inputs := make([]slots.Slot, len(f.Signature.Params))
	for i := range inputs {
		inputs[i] = slots.Slot(i)
	}
	_, ok := planLeafExpressions(f, inputs, callees, guardedMemory)
	return ok
}

type leafExpansion struct {
	values        []*leafExpression
	slots, frames uint32
	visits        uint32
	memLoads      int
}

// Limit both call depth and total visited slot instructions, including repeated
// calls to a shared definition. Exhaustion only rejects optional expansion.
type leafBuilder struct {
	callees       map[uint32]*slots.Function
	active        map[*slots.Function]bool
	remaining     int
	guardedMemory bool
	memLoads      int
}

func planLeafExpressions(f *slots.Function, inputs []slots.Slot, callees map[uint32]*slots.Function, guardedMemory bool) (*leafExpansion, bool) {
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
	b := leafBuilder{callees: callees, active: map[*slots.Function]bool{}, remaining: 256, guardedMemory: guardedMemory}
	plan, ok := b.build(f, values, 0)
	if ok {
		plan.visits = uint32(256 - b.remaining)
		plan.memLoads = b.memLoads
	}
	return plan, ok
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
		case op == 1 || op == 0x1a:
			continue
		case op == 0x20:
			n = get(slots.Slot(source.A))
		case op == 0x21 || op == 0x22:
			n = get(in.A)
			values[source.A] = n
		case op == 0x41 || op == 0x42:
			n = &leafExpression{op: op, bits: source.Bits}
			if op == 0x41 {
				n.bits = uint64(uint32(n.bits))
			}
		case op == 0x10:
			callee := b.callees[source.A]
			if callee == nil || int(in.Count) != len(callee.Signature.Params) ||
				uint64(in.Extra)+uint64(in.Count)+uint64(len(callee.Signature.Results)) > uint64(len(f.Args)) {
				return nil, false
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
		case op == 0x1b:
			n = &leafExpression{op: op, left: get(in.A), right: get(in.B), cond: get(in.C)}
			if n.left == nil || n.right == nil || n.cond == nil {
				return nil, false
			}
		case b.guardedMemory && isScalarIntegerLoad(op):
			if source.Memory != 0 || source.MemoryOffset() > nativeabi.GuardedMemoryMaxOffset ||
				in.A == slots.NoSlot || f.Slots[in.A] != wasm.I32 || b.memLoads >= 8 {
				return nil, false
			}
			addr := get(in.A)
			if addr == nil {
				return nil, false
			}
			b.memLoads++
			n = &leafExpression{op: op, left: addr, memOffset: source.MemoryOffset(), sourceOff: source.Offset}
		case op >= 0x45 && op <= 0x5a || op >= 0x6a && op <= 0x8a && !scalarCanTrap(op):
			n = &leafExpression{op: op, left: get(in.A), right: get(in.B)}
			if n.left == nil || n.right == nil && op != 0x45 && op != 0x50 {
				return nil, false
			}
			n = foldLeafExpression(n)
		case op == slots.ControlBase+uint32(ir.Jump) || op == slots.ControlBase+uint32(ir.If):
			index := in.Extra
			if op == slots.ControlBase+uint32(ir.If) {
				condition := get(in.A)
				if condition == nil || condition.op != 0x41 {
					return nil, false
				}
				if uint32(condition.bits) == 0 {
					index++
				}
			}
			edge := f.Edges[index]
			for _, move := range f.Moves[edge.Start : edge.Start+edge.Count] {
				if get(move.Src) == nil {
					return nil, false
				}
				values[move.Dst] = get(move.Src)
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
			return nil, false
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
	allowGuardedMem := in.Op == 0x10 && e.guardedMemory
	plan, ok := planLeafExpressions(callee, inputs, callees, allowGuardedMem)
	if !ok || uint64(in.Extra)+uint64(in.Count)+uint64(len(plan.values)) > uint64(len(e.f.Args)) {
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
	a := assembler{arch: e.a.arch, bounded: true, limit: e.a.limit, labels: make([]int, 1, 8)}
	t := functionEmitter{a: &a, f: &slots.Function{Slots: []wasm.ValueType{wasm.I64, wasm.I32}}, registers: map[slots.Slot]byte{}, unmetered: true, guardedMemory: allowGuardedMem}
	// These are ordinary allocated registers, never context, frame, SIMD,
	// memory-cache, operand scratch or immutable constant-pool registers.
	pool := e.integerRegisterPool()
	protected := map[byte]bool{}
	for slot, r := range e.registers {
		if !outputSlots[slot] && !e.overwrittenBeforeExit(end+1, slot) {
			protected[r] = true
		}
	}
	if a.arch == "arm64" && len(e.f.Slots) < 2048 {
		freePool := 0
		for _, r := range pool {
			if !protected[r] {
				freePool++
			}
		}
		if freePool > 0 {
			// x11 and x13 are never live caller homes, constant-pool, or
			// memory-base registers and are safe scratch inside inlineLeaf.
			pool = append(append([]byte(nil), pool...), 11, 13)
		}
	}
	uses, regs := map[*leafExpression]int{}, map[*leafExpression]byte{}
	seen := map[*leafExpression]bool{}
	var order []*leafExpression
	var visit func(*leafExpression)
	visit = func(n *leafExpression) {
		uses[n]++
		if seen[n] {
			return
		}
		seen[n] = true
		if n.left != nil {
			visit(n.left)
			if n.right != nil {
				if n.op != 0x1b && (n.right.op == 0x41 || n.right.op == 0x42) {
					probe := functionEmitter{a: &assembler{arch: a.arch}, registers: map[slots.Slot]byte{0: pool[0], 1: pool[1]}}
					n.immediate = probe.registerImmediate(n.op, 0, 1, n.right.bits)
				}
				if !n.immediate {
					visit(n.right)
				}
			}
			if n.cond != nil {
				visit(n.cond)
			}
		}
		order = append(order, n)
	}
	for _, result := range results {
		visit(result)
	}
	// A single-use product can feed arm64 MADD without materializing a
	// temporary. Shared products remain separate, including returned aliases.
	type multiplyAdd struct{ product, addend *leafExpression }
	fused, skipped := map[*leafExpression]multiplyAdd{}, map[*leafExpression]bool{}
	scaledLoad := map[*leafExpression]*leafExpression{}
	if a.arch == "arm64" {
		for _, n := range order {
			if isScalarIntegerLoad(n.op) && n.memOffset < 1<<24 && n.left != nil && n.left.op == 0x74 &&
				n.left.immediate && uses[n.left] == 1 && n.left.right != nil && n.left.right.op == 0x41 {
				_, size := memoryAccess(n.op)
				shift := bits.TrailingZeros32(size)
				if shift > 0 && (n.left.right.bits&31) == uint64(shift) && leafBoundedShiftInput(n.left.left, shift) {
					scaledLoad[n] = n.left.left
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
	// Install all argument locations before allocation, even if their first use
	// follows another expression. Aliased arguments share an expression node.
	for _, n := range order {
		if n.op == 0 {
			r, ok := e.registers[n.argument]
			if !ok {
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
					r, found = cand, true
					break
				}
				if !found {
					return pc, false
				}
			}
			regs[n] = r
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
		scaledIdx, isScaledLoad := scaledLoad[n]
		if combined {
			consumed[combination.product.left]++
			consumed[combination.product.right]++
			consumed[combination.addend]++
		} else if isScaledLoad {
			consumed[scaledIdx]++
		} else if n.left != nil {
			consumed[n.left]++
		}
		if !combined && !isScaledLoad && n.right != nil && !n.immediate {
			consumed[n.right]++
		}
		if n.cond != nil {
			consumed[n.cond]++
		}
		selected := false
		candidates := append([]byte(nil), pool...)
		for i, result := range results {
			if result == n {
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
			if n.left != nil && !isScaledLoad {
				t.registers[1] = regs[n.left]
			}
			if n.right != nil && !n.immediate {
				t.registers[2] = regs[n.right]
			}
			if combined {
				p := combination.product
				a.arm(integerWide(n.op), 0x1b000000|uint32(regs[p.right])<<16|uint32(regs[combination.addend])<<10|uint32(regs[p.left])<<5|uint32(r))
			} else if isScalarIntegerLoad(n.op) {
				_, size := memoryAccess(n.op)
				addrReg := regs[n.left]
				if isScaledLoad {
					addrReg = regs[scaledIdx]
				}
				offset := n.memOffset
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
					t.memoryARM64Scaled(slots.Instruction{Op: n.op, Dst: 0}, true, size, base, addrReg, 0, isScaledLoad)
					t.finishGuardTrap()
				} else {
					t.registerMove(0, addrReg, false)
					t.beginGuardTrap(n.sourceOff)
					t.memoryAMD64At(slots.Instruction{Op: n.op, Dst: 0}, true, size, 0, uint32(offset))
					t.finishGuardTrap()
				}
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
			return pc, false
		}
		for v, count := range consumed {
			uses[v] -= count
		}
	}
	// Publish simultaneous results without clobbering another pending result.
	// A register cycle is left to the ordinary native call path for now.
	pending := append([]*leafExpression(nil), results...)
	writer := *e
	writer.a = &a
	for remaining := len(pending); remaining != 0; {
		progress := false
		for i, n := range pending {
			if n == nil {
				continue
			}
			dst, register := e.registers[outputs[i]]
			busy := false
			for j, other := range pending {
				if j != i && other != nil && register && regs[other] == dst && regs[n] != dst {
					busy = true
				}
			}
			if busy {
				continue
			}
			if register {
				writer.registerMove(dst, regs[n], true)
			} else {
				writer.registerMove(writer.operandRegister(0), regs[n], true)
				writer.slotStore(outputs[i], 0, false)
			}
			pending[i], progress = nil, true
			remaining--
		}
		if !progress {
			return pc, false
		}
	}
	if len(t.guardTrapSites) == 0 {
		e.a.bytes(a.code...)
	} else {
		prev := 0
		for _, site := range t.guardTrapSites {
			at, ok := a.labelAt(site.pcLabel)
			if !ok || at < prev || at > len(a.code) {
				return pc, false
			}
			e.a.bytes(a.code[prev:at]...)
			e.beginGuardTrap(site.source)
			e.markGuardTrap()
			prev = at
		}
		e.a.bytes(a.code[prev:]...)
	}
	e.inlineSlots = max(e.inlineSlots, plan.slots)
	e.inlineFrames = max(e.inlineFrames, plan.frames)
	return end, true
}
