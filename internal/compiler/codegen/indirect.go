package codegen

import (
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// RuntimeData is an owned uint64 array: function references in module order,
// then (element count, native base) for each table. The driver refreshes table
// bindings before every entry. Only proven matching identities enter a leaf;
// all other targets, nulls and bounds failures use the ordinary checked call.
func (e *functionEmitter) inlineIndirect(pc int, config Config) (int, uint32, bool) {
	in := e.f.Code[pc]
	sigIdx, tableIdx := e.f.SourceIndices(in.Source)
	outputs := e.f.SourceOutputTypes(in.Source)
	offset, valid := nativeabi.TablePairOffset(config.FunctionCount, tableIdx)
	if !e.unmetered || in.Count == 0 || config.FunctionCount == 0 || !valid {
		return pc, 0, false
	}
	type candidate struct {
		index     uint32
		code      []byte
		trapSites []guardTrapSite
		a         *assembler
		label     int
	}
	var candidates []candidate
	end, needed, frames := pc, uint32(0), uint32(0)
	for _, index := range config.IndirectCallees[sigIdx] {
		if len(candidates) == 4 {
			break
		}
		callee := config.DirectCallees[index]
		if index >= config.FunctionCount || callee == nil || len(callee.Signature.Results) != len(outputs) {
			continue
		}
		matching := true
		for i, typ := range outputs {
			matching = matching && callee.Signature.Results[i] == typ
		}
		if !matching {
			continue
		}
		a := assembler{arch: e.a.arch, bounded: true, limit: e.a.limit, labels: make([]int, 1, 8)}
		t := *e
		t.a = &a
		t.guardTrapSites = nil
		t.inlineSlots, t.inlineFrames = 0, 0
		last, ok := t.inlineLeaf(pc, callee, config.DirectCallees)
		if !ok || len(candidates) != 0 && last != end {
			continue
		}
		end, needed = last, max(needed, t.inlineSlots)
		frames = max(frames, t.inlineFrames)
		candidates = append(candidates, candidate{index, a.code, t.guardTrapSites, &a, e.a.label()})
	}
	if len(candidates) == 0 {
		return pc, 0, false
	}
	e.inlineSlots = max(e.inlineSlots, needed)
	e.inlineFrames = max(e.inlineFrames, frames)
	fallback, done := e.a.label(), e.a.label()
	_, lengthCached := e.runtimeRegisters[uint32(offset)]
	_, baseCached := e.runtimeRegisters[uint32(offset+8)]
	needView := !lengthCached || !baseCached
	for _, c := range candidates {
		_, cached := e.runtimeRegisters[c.index*8]
		needView = needView || !cached
	}
	if needView {
		e.contextLoad(0, nativeabi.RuntimeDataOffset)
		e.test(true)
		e.branch(fallback, "eq")
		e.registerMove(e.operandRegister(2), e.operandRegister(0), true)
	}
	indexSlot := e.f.Args[in.Extra+in.Count-1]
	e.slotLoad(indexSlot, 0, false, e.f.Slots[indexSlot] == wasm.I64)
	e.runtimeCompare(uint32(offset))
	e.branch(fallback, "hs")
	if e.a.arch == "arm64" {
		base, cached := e.runtimeRegisters[uint32(offset+8)]
		if !cached {
			e.runtimeLoad(1, uint32(offset+8))
			base = e.operandRegister(1)
		}
		e.tableElement(e.operandRegister(0), base, e.operandRegister(0), false, false)
	} else {
		e.runtimeLoad(1, uint32(offset+8))
		e.tableElement(0, 1, 0, false, false)
	}
	for _, c := range candidates {
		e.runtimeCompare(c.index * 8)
		e.branch(c.label, "eq")
	}
	e.a.branch(fallback, false, 0)
	linkedFallback := len(config.LinkedSignatures) != 0 && end == pc
	for i, c := range candidates {
		e.a.mark(c.label)
		if len(c.trapSites) == 0 {
			e.a.bytes(c.code...)
		} else {
			t := functionEmitter{guardTrapSites: c.trapSites}
			e.spliceLeafCode(c.a, &t)
		}
		if linkedFallback || i != len(candidates)-1 {
			e.a.branch(done, false, 0)
		}
	}
	if linkedFallback {
		e.a.mark(fallback)
		if !e.linkedIndirect(pc, config) {
			e.contextConst(nativeabi.SourceOffset, e.f.SourceOffset(in.Source))
			e.leave(nativeabi.Call, uint64(pc), uint64(pc+1))
		}
	} else {
		e.callExits = append(e.callExits, nativeCallExit{fallback, pc, e.f.SourceOffset(in.Source), e.currentRegisterPlan()})
	}
	e.a.mark(done)
	return end, needed, true
}

// Load a word from a trusted runtime allocation using operand scratch registers.
// Guest indexing is emitted separately and only after the length comparison.
func (e *functionEmitter) pointerLoad(dst, base byte, offset uint32) {
	if e.a.arch == "amd64" {
		e.a.bytes(0x48, 0x8b, 0x80|dst<<3|base)
		e.a.word(offset)
		return
	}
	r := uint32(e.operandRegister(base))
	if offset/8 >= 4096 {
		e.a.aconst(15, uint64(offset), false)
		e.a.word(0x8b0f000f | r<<5) // add x15, base, x15
		r, offset = 15, 0
	}
	e.a.word(0xf9400000 | (offset/8)<<10 | r<<5 | uint32(e.operandRegister(dst)))
}
