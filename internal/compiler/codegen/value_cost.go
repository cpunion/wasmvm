package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// inlineRegisterOpcode reports whether in executes inline without spilling
// allocated registers on its normal path.
func (e *functionEmitter) inlineRegisterOpcode(in slots.Instruction) bool {
	op := in.Op
	if plainOpcode(op) || module.IsWideArithmetic(op) {
		return true
	}
	if op == 0x23 || op == 0x24 {
		_, _, ok := globalCell(e.f, in, e.config)
		return ok
	}
	if op == 0x25 || op == 0x26 || op == 0xd2 {
		_, ok := referenceCell(e.f, in, e.config)
		return ok
	}
	if op>>16 == 0xfb && e.heapAccesses != nil && int(in.Source) < len(e.f.Sources) && in.Op == e.f.Sources[in.Source].Wasm.Op {
		_, ok := e.heapAccesses[in.Source]
		return ok
	}
	return false
}

func (e *functionEmitter) callSpillMode(in slots.Instruction) (all, callerOnly bool) {
	if in.Op == slots.ControlBase+uint32(ir.Return) {
		return e.config.LinkedCallees == nil, false
	}
	if in.Op >= slots.ControlBase || e.inlineRegisterOpcode(in) {
		return false, false
	}
	if in.Op == 0x10 && e.config.DirectCallees != nil {
		if callee := e.config.DirectCallees[e.f.Sources[in.Source].Wasm.A]; callee != nil &&
			(CanExpandLeaf(callee, e.config.DirectCallees) || e.guardedMemory && CanExpandGuardedLeaf(callee, e.config.DirectCallees)) {
			return false, false
		}
	}
	if e.a.arch == "arm64" && e.unmetered && e.frameRegisters {
		if in.Op == 0x10 && e.config.FastLeafCallees != nil && e.config.FastLeafCallees[e.f.Sources[in.Source].Wasm.A] != nil {
			return false, true
		}
		if (in.Op == 0x11 || in.Op == 0x14) && e.config.SharedFastDispatch {
			sig := e.f.Sources[in.Source].Wasm.A
			if uint64(sig) < uint64(len(e.config.FastLeafIndirectSigs)) && e.config.FastLeafIndirectSigs[sig] {
				return false, true
			}
		}
		if e.calleeSavedCalls && (in.Op == 0x10 || in.Op == 0x11 || in.Op == 0x14) {
			outputs := e.f.Sources[in.Source].Outputs
			if len(outputs) == 0 || (len(outputs) == 1 && outputs[0] != wasm.F32 && outputs[0] != wasm.F64 && outputs[0] != wasm.V128) {
				return false, true
			}
		}
	}
	return true, false
}

func valuePlanCallerSavedCost(plan *registerPlan) uint64 {
	if plan == nil {
		return 0
	}
	var cost uint64
	for _, s := range plan.slots {
		if r, ok := plan.homes[s]; ok {
			if !isARM64CalleeSavedGPR(r) {
				cost++
			}
		} else if r, ok := plan.floats[s]; ok {
			if !isARM64CalleeSavedFPR(r) {
				cost++
			}
		} else if r, ok := plan.vectors[s]; ok {
			if !isARM64CalleeSavedFPR(r) {
				cost++
			}
		}
	}
	return cost
}

// Compare the complete ordinary CFG, not just shorter interval lengths. Both
// candidates use the same physical maps and selector boundaries. Transfers
// include spill/reload shuffles as well as frame traffic. This is a bounded
// selection heuristic; actual elapsed acceptance remains a separate gate.
func (e *functionEmitter) valueAllocationCost(plans []*registerPlan, regions map[int]memoryRegion, frequencies []uint64) uint64 {
	defaultPlan := e.currentRegisterPlan()
	at := func(pc int) *registerPlan {
		if plans != nil {
			return plans[pc]
		}
		return defaultPlan
	}
	cost := 2 * valuePlanTransitionCost(defaultPlan, at(0))
	region := memoryRegion{end: -1}
	for pc, in := range e.f.Code {
		if next, ok := regions[pc]; ok {
			region = next
		} else if pc > region.end {
			region = memoryRegion{end: -1}
		}
		weight := frequency(frequencies, pc)
		plan := at(pc)
		cost += weight * e.valuePlanAccessCost(pc, plan, region)
		if pc != 0 {
			op := e.f.Code[pc-1].Op
			if op < slots.ControlBase && op != 8 && op != 10 && op != 0x12 && op != 0x13 && op != 0x15 {
				cost += weight * 2 * valuePlanTransitionCost(at(pc-1), plan)
			}
		}
		all, callerOnly := e.callSpillMode(in)
		if all {
			cost += weight * 2 * valuePlanTransitionCost(plan, nil)
		} else if callerOnly {
			cost += weight * 2 * valuePlanCallerSavedCost(plan)
		}
	}
	for _, edge := range e.valueFlow.edges {
		pc := int(e.valueFlow.blocks[edge.from].end) - 1
		to := int(e.valueFlow.blocks[edge.to].first)
		// Fallthrough transfers were counted in the instruction walk.
		if to == pc+1 && !registerBranch(e.f.Code[pc].Op) {
			continue
		}
		cost += frequency(frequencies, pc) * 2 * valuePlanTransitionCost(at(pc), at(to))
	}
	return cost
}
