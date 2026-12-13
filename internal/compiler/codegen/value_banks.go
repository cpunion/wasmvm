package codegen

import (
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

var (
	arm64FloatRegisterPool = [...]byte{8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}
	amd64FloatRegisterPool = [...]byte{3, 4, 5, 6, 7, 8, 9, 10}
)

func (e *functionEmitter) floatRegisterPool() []byte {
	if e.a.arch == "arm64" {
		pool := arm64FloatRegisterPool[:]
		if e.fastLeaf {
			if e.fastLeafPlanned {
				n := copy(e.floatPoolBuf[:], arm64FastLeafFloatPool[:16])
				n += copy(e.floatPoolBuf[n:], e.fastLeafSavedFPRs)
				pool = e.floatPoolBuf[:n:n]
			} else {
				pool = arm64FastLeafFloatPool[:]
			}
		} else if e.calleeSavedPlanned {
			n := copy(e.floatPoolBuf[:], e.calleeSavedFPRs)
			n += copy(e.floatPoolBuf[n:], arm64FloatRegisterPool[8:])
			pool = e.floatPoolBuf[:n:n]
		}
		if len(e.vectorConstants) == 0 {
			return pool[:len(pool):len(pool)]
		}
		var used [32]bool
		for _, r := range e.vectorConstants {
			used[r] = true
		}
		n := 0
		for _, r := range pool {
			if !used[r] {
				e.floatPoolBuf[n] = r
				n++
			}
		}
		return e.floatPoolBuf[:n:n]
	}
	return amd64FloatRegisterPool[:len(amd64FloatRegisterPool):len(amd64FloatRegisterPool)]
}

func sameBankPlan(f *slots.Function, plan *registerPlan, integers, floats *scanBank, pinned *registerPlan) bool {
	if plan == nil {
		return false
	}
	intCount, floatCount, vecCount := 0, 0, 0
	if pinned != nil {
		for s, r := range pinned.homes {
			if other, ok := plan.homes[s]; !ok || other != r {
				return false
			}
			intCount++
		}
		for s, r := range pinned.floats {
			if other, ok := plan.floats[s]; !ok || other != r {
				return false
			}
			floatCount++
		}
		for s, r := range pinned.vectors {
			if other, ok := plan.vectors[s]; !ok || other != r {
				return false
			}
			vecCount++
		}
	}
	for i, resident := range integers.resident {
		if resident.valid {
			if other, ok := plan.homes[resident.interval.slot]; !ok || other != integers.pool[i] {
				return false
			}
			intCount++
		}
	}
	if intCount != len(plan.homes) {
		return false
	}
	for i, resident := range floats.resident {
		if resident.valid {
			s := resident.interval.slot
			if f.Slots[s] == wasm.V128 {
				if other, ok := plan.vectors[s]; !ok || other != floats.pool[i] {
					return false
				}
				vecCount++
			} else {
				if other, ok := plan.floats[s]; !ok || other != floats.pool[i] {
					return false
				}
				floatCount++
			}
		}
	}
	return floatCount == len(plan.floats) && vecCount == len(plan.vectors)
}

func registerBankPlan(f *slots.Function, integers, floats *scanBank, pinned *registerPlan) *registerPlan {
	intCount, floatCount, vecCount := 0, 0, 0
	for _, resident := range integers.resident {
		if resident.valid {
			intCount++
		}
	}
	for _, resident := range floats.resident {
		if resident.valid {
			if f.Slots[resident.interval.slot] == wasm.V128 {
				vecCount++
			} else {
				floatCount++
			}
		}
	}
	var plan *registerPlan
	if pinned != nil {
		plan = &registerPlan{
			shared: pinned.shared,
			slots:  make([]slots.Slot, len(pinned.slots), len(pinned.slots)+intCount+floatCount+vecCount),
		}
		copy(plan.slots, pinned.slots)
		if n := len(pinned.homes) + intCount; n != 0 {
			plan.homes = make(map[slots.Slot]byte, n)
			for s, r := range pinned.homes {
				plan.homes[s] = r
			}
		}
		if n := len(pinned.floats) + floatCount; n != 0 {
			plan.floats = make(map[slots.Slot]byte, n)
			for s, r := range pinned.floats {
				plan.floats[s] = r
			}
		}
		if n := len(pinned.vectors) + vecCount; n != 0 {
			plan.vectors = make(map[slots.Slot]byte, n)
			for s, r := range pinned.vectors {
				plan.vectors[s] = r
			}
		}
	} else {
		plan = &registerPlan{}
		if total := intCount + floatCount + vecCount; total != 0 {
			plan.slots = make([]slots.Slot, 0, total)
		}
		if intCount != 0 {
			plan.homes = make(map[slots.Slot]byte, intCount)
		}
		if floatCount != 0 {
			plan.floats = make(map[slots.Slot]byte, floatCount)
		}
		if vecCount != 0 {
			plan.vectors = make(map[slots.Slot]byte, vecCount)
		}
	}
	for i, resident := range integers.resident {
		if resident.valid {
			s := resident.interval.slot
			plan.homes[s] = integers.pool[i]
			plan.slots = append(plan.slots, s)
		}
	}
	for i, resident := range floats.resident {
		if resident.valid {
			s := resident.interval.slot
			if f.Slots[s] == wasm.V128 {
				plan.vectors[s] = floats.pool[i]
			} else {
				plan.floats[s] = floats.pool[i]
			}
			plan.slots = append(plan.slots, s)
		}
	}
	slices.Sort(plan.slots)
	return plan
}

// Initial residency prefers existing physical homes. Subsequent expiration
// and cost eviction use the same typed scan as ordinary global allocation.
func (b *scanBank) seed(plan *registerPlan, initial []registerInterval, floating bool) []registerInterval {
	b.resident = make([]registerResident, len(b.pool))
	pending := initial[:0]
	for _, interval := range initial {
		kind, reg := registerLocation(plan, interval.slot)
		if kind != 0 && (kind != 1) == floating {
			if index := slices.Index(b.pool, reg); index >= 0 {
				b.resident[index] = registerResident{interval: interval, valid: true}
				continue
			}
		}
		pending = append(pending, interval)
	}
	return pending
}
