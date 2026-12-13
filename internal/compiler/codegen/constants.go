package codegen

import (
	"math"
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

// arm64ConstWords returns the exact instruction count emitted by a.aconst for
// v (with wide = v > math.MaxUint32) without allocating a scratch assembler.
func arm64ConstWords(v uint64) uint64 {
	count := 2
	if v > math.MaxUint32 {
		count = 4
	}
	zeros, ones := 0, 0
	for i := 0; i < count; i++ {
		part := uint16(v >> (16 * i))
		if part == 0 {
			zeros++
		}
		if part == 0xffff {
			ones++
		}
	}
	skip := zeros
	if ones > zeros {
		skip = ones
	}
	words := count - skip
	if words <= 1 {
		return 1
	}
	if _, ok := armLogicalImmediate(v, v > math.MaxUint32); ok {
		return 1
	}
	return uint64(words)
}

// Score literal materialization savings in native instructions. Leaf analysis
// is bounded separately; exhausting it only loses optional cache candidates.
func (e *functionEmitter) constantPriorities(config Config, frequencies []uint64) map[uint64]uint64 {
	weights := map[uint64]uint64{}
	add := func(op uint32, v, w uint64) {
		if op != 0x41 && op != 0x42 {
			return
		}
		if op == 0x41 {
			v = uint64(uint32(v))
		}
		if words := arm64ConstWords(v); words > 1 {
			weights[v] += (words - 1) * w
		}
	}
	for pc, in := range e.f.Code {
		if in.Op == 0x41 || in.Op == 0x42 {
			add(in.Op, e.f.Sources[in.Source].Wasm.Bits, frequency(frequencies, pc))
		}
	}
	work := uint64(len(e.f.Code)) * 8
	score := func(plan *leafExpansion, weight uint64) bool {
		if uint64(plan.visits) > work {
			return false
		}
		work -= uint64(plan.visits)
		// Expansion can synthesize literals absent from the original bodies.
		// Charge all original visits, including nested calls and repeated loop
		// bodies. Each visit constructs only a bounded number of DAG nodes.
		expressions := append([]*leafExpression(nil), plan.values...)
		seen := map[*leafExpression]bool{}
		for len(expressions) != 0 {
			n := expressions[len(expressions)-1]
			expressions = expressions[:len(expressions)-1]
			if n == nil || seen[n] {
				continue
			}
			seen[n] = true
			add(n.op, n.bits, weight)
			expressions = append(expressions, n.left, n.right, n.cond)
		}
		return true
	}
	for pc, in := range e.f.Code {
		if in.Op == 0x10 || in.Op == 0x12 {
			callee := config.DirectCallees[e.f.Sources[in.Source].Wasm.A]
			if plan, ok := planLeafExpressions(callee, e.f.Args[in.Extra:in.Extra+in.Count], config.DirectCallees, e.guardedMemory, e.guardedMemory); ok && !score(plan, frequency(frequencies, pc)) {
				return weights
			}
		} else if in.Op == 0x11 {
			targets := config.IndirectCallees[e.f.Sources[in.Source].Wasm.A]
			for _, index := range targets[:min(4, len(targets))] {
				callee := config.DirectCallees[index]
				if callee == nil || len(callee.Signature.Params) > 32 {
					continue
				}
				inputs := make([]slots.Slot, len(callee.Signature.Params))
				for i := range inputs {
					inputs[i] = slots.Slot(i)
				}
				if plan, ok := planLeafExpressions(callee, inputs, config.DirectCallees, e.guardedMemory, false); ok && !score(plan, frequency(frequencies, pc)) {
					return weights
				}
			}
		}
	}
	return weights
}

// Planned literals are immutable and reload on every independent entry.
func (e *functionEmitter) prepareConstants() {
	values := make([]uint64, 0, len(e.constantRegisters))
	for value := range e.constantRegisters {
		values = append(values, value)
	}
	slices.Sort(values)
	for _, value := range values {
		e.a.aconst(uint32(e.constantRegisters[value]), value, value > math.MaxUint32)
	}
}

// Select an immutable constant operand without changing the permanent slot
// allocation. The caller proves the constant's old slot is dead on this path.
func (e *functionEmitter) pooledInteger(in slots.Instruction, v uint64) bool {
	if !integerWide(in.Op) {
		v = uint64(uint32(v))
	}
	r, ok := e.constantRegisters[v]
	if !ok || in.Dst == in.B || in.A == in.B {
		return false
	}
	old, had := e.registers[in.B]
	e.registers[in.B] = r
	defer func() {
		if had {
			e.registers[in.B] = old
		} else {
			delete(e.registers, in.B)
		}
	}()
	return e.registerInteger(in.Op, in.Dst, in.A, in.B)
}

func (e *functionEmitter) literalRegister(in slots.Instruction) (byte, bool) {
	v := e.f.Sources[in.Source].Wasm.Bits
	if in.Op == 0x41 {
		v = uint64(uint32(v))
	}
	r, ok := e.constantRegisters[v]
	return r, ok
}
