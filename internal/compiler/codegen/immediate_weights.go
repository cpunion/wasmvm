package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Register priorities estimate emitted hot work. Encoded right operands do not
// need a register read, and a dead literal does not need its own write. Retain
// one cold-use credit for every discounted operation. This only changes stable
// register selection; ordinary lowering and independent PCs remain unchanged.
func (e *functionEmitter) immediateRegisterCosts(weights, frequencies []uint64, regions map[int]memoryRegion) {
	if (e.a.arch != "amd64" && e.a.arch != "arm64") || !e.unmetered {
		return
	}
	scan := functionEmitter{f: e.f, guardedMemory: e.guardedMemory}
	region := memoryRegion{end: -1}
	for pc, literal := range e.f.Code {
		if next, ok := regions[pc]; ok {
			region = next
		} else if pc > region.end {
			region = memoryRegion{end: -1}
		}
		_, boundary := regions[pc+1]
		if (literal.Op != 0x41 && literal.Op != 0x42) || literal.Dst == slots.NoSlot || pc+1 >= len(e.f.Code) || boundary ||
			pc/256 != (pc+1)/256 || region.elided[pc] || region.elided[pc+1] ||
			region.end >= pc && pc+1 > region.end {
			continue
		}
		in := e.f.Code[pc+1]
		if in.B != literal.Dst || in.A == literal.Dst {
			continue
		}
		bits := e.f.Sources[literal.Source].Wasm.Bits
		if e.a.arch == "arm64" {
			var encodable bool
			if in.Op >= 0x46 && in.Op <= 0x5a && in.Op != 0x50 {
				_, encodable = comparisonImmediate("arm64", integerWide(in.Op), bits)
			} else if canRegisterDivRemImmediate("arm64", in.Op, bits) {
				encodable = true
			} else {
				_, encodable = armRegisterImmediate(in.Op, 9, 9, bits)
			}
			if !encodable {
				continue
			}
		} else {
			_, arithmetic := x86ImmediateGroup(in.Op, bits)
			if !arithmetic && !canRegisterDivRemImmediate("amd64", in.Op, bits) && !(in.Op >= 0x74 && in.Op <= 0x78 || in.Op >= 0x86 && in.Op <= 0x8a) {
				continue
			}
		}
		weights[literal.Dst] -= frequency(frequencies, pc+1) - 1
		scan.regionEnd = 0
		if region.end >= pc {
			scan.regionEnd = region.end + 1
		}
		scan.provenPCs, scan.guardPCs = region.proven, region.guards
		scan.addresses, scan.elidedPCs = region.addresses, region.elided
		if literal.Dst == in.Dst || scan.overwrittenBeforeExit(pc+2, literal.Dst) {
			weights[literal.Dst] -= frequency(frequencies, pc) - 1
		}
	}
}

// tempRegisterCosts discounts adjacent single-use expression temporaries
// (slots >= LocalCount) on ARM64 when integer register pressure exceeds the
// physical pool, so long-lived locals win permanent GPR homes while transient
// intermediates stay in dead-temp scratch registers (x13/x11) without spilling.
func (e *functionEmitter) tempRegisterCosts(weights, frequencies []uint64, regions map[int]memoryRegion) {
	if e.a.arch != "arm64" || !e.unmetered || (!e.frameRegisters && !e.guardedMemory) ||
		len(e.f.Handlers) != 0 || len(e.f.Prompts) != 0 {
		return
	}
	liveInts := 0
	for s, w := range weights {
		if w != 0 {
			t := e.f.Slots[s]
			if t != wasm.F32 && t != wasm.F64 && t != wasm.V128 {
				liveInts++
			}
		}
	}
	if liveInts <= len(e.integerRegisterPool()) {
		return
	}
	localCount := slots.Slot(e.f.LocalCount)
	region := memoryRegion{end: -1}
	for pc := 0; pc+1 < len(e.f.Code); pc++ {
		if next, ok := regions[pc]; ok {
			region = next
		} else if pc > region.end {
			region = memoryRegion{end: -1}
		}
		in := e.f.Code[pc]
		dst := in.Dst
		if dst == slots.NoSlot || dst < localCount || pc/256 != (pc+1)/256 {
			continue
		}
		if region.elided[pc] || region.elided[pc+1] {
			continue
		}
		if _, boundary := regions[pc+1]; boundary || region.end >= pc && pc+1 > region.end {
			continue
		}
		typ := e.f.Slots[dst]
		if typ != wasm.I32 && typ != wasm.I64 {
			continue
		}
		if !isInteger(in.Op) && in.Op != 0x41 && in.Op != 0x42 && !isScalarIntegerLoad(in.Op) {
			continue
		}
		nextIdx := pc + 1
		next := e.f.Code[nextIdx]
		reads := 0
		if next.A == dst {
			reads++
		}
		if next.B == dst {
			reads++
		}
		if next.C == dst {
			reads++
		}
		if reads == 0 && (next.Op == 0x41 || next.Op == 0x42) && next.Dst != dst && pc+2 < len(e.f.Code) &&
			pc/256 == (pc+2)/256 && !region.elided[pc+2] && (region.end < pc || pc+2 <= region.end) {
			if _, boundary := regions[pc+2]; !boundary {
				nextIdx = pc + 2
				next = e.f.Code[nextIdx]
				if next.A == dst {
					reads++
				}
				if next.B == dst {
					reads++
				}
				if next.C == dst {
					reads++
				}
			}
		}
		if reads != 1 {
			continue
		}
		if !isInteger(next.Op) && next.Op != 0x21 && next.Op != 0x22 && next.Op != 0x1b && !isScalarIntegerLoad(next.Op) && !isScalarIntegerStore(next.Op) {
			continue
		}
		// Discount only when dst looks immediately recycled or overwritten within
		// the next few instructions, preserving priority for multi-use temps.
		shortLived := next.Dst == dst
		if !shortLived {
			end := min(nextIdx+5, len(e.f.Code))
			for k := nextIdx + 1; k < end; k++ {
				if k/256 != pc/256 {
					break
				}
				after := e.f.Code[k]
				if after.A == dst || after.B == dst || after.C == dst {
					break
				}
				if after.Dst == dst {
					shortLived = true
					break
				}
				if after.Op >= slots.ControlBase {
					break
				}
			}
		}
		if !shortLived {
			continue
		}
		w := frequency(frequencies, pc)
		discount := w + w/2
		if weights[dst] > discount+1 {
			weights[dst] -= discount
		} else if weights[dst] > 1 {
			weights[dst] = 1
		}
	}
}
