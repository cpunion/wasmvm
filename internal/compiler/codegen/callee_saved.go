package codegen

import (
	"slices"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type calleeSavedUnwindStub struct {
	label      int
	plan       *registerPlan
	coldResume int
	spillSaved bool
}

// planCalleeSavedFrame scans all register plans of a non-fast-leaf ARM64 linked
// function to determine which callee-saved registers (x19..x25, v8..v15) it
// writes, so emitCallStart saves only that exact subset (plus parent's unwind
// continuation pointer x13) on sp.
func (e *functionEmitter) planCalleeSavedFrame(regions map[int]memoryRegion) {
	var usedGPR [32]bool
	var usedFPR [32]bool
	recordPlan := func(p *registerPlan) {
		if p == nil {
			return
		}
		for _, r := range p.homes {
			if isARM64CalleeSavedGPR(r) {
				usedGPR[r] = true
			}
		}
		for _, r := range p.floats {
			if isARM64CalleeSavedFPR(r) {
				usedFPR[r] = true
			}
		}
		for _, r := range p.vectors {
			if isARM64CalleeSavedFPR(r) {
				usedFPR[r] = true
			}
		}
	}
	recordPlan(e.currentRegisterPlan())
	for _, p := range e.allocationPlans {
		recordPlan(p)
	}
	for _, r := range regions {
		if r.values != nil {
			for _, p := range r.values.plans {
				recordPlan(p)
			}
		}
	}
	for r := byte(19); r <= 25; r++ {
		if usedGPR[r] {
			e.calleeSavedGPRs = append(e.calleeSavedGPRs, r)
		}
	}
	for r := byte(8); r <= 15; r++ {
		if usedFPR[r] {
			e.calleeSavedFPRs = append(e.calleeSavedFPRs, r)
		}
	}
	// Stack frame layout on sp (16-byte aligned, always >= 16 bytes so sp < x29-208
	// uniquely identifies a linked call pushed in this native run):
	//   [sp + 0]            : parentUnwind (x13)
	//   [sp + 8 .. gprBytes): saved x19..x25
	//   [sp + gprBytes .. ) : saved q8..q15 (16B each)
	gprCount := 1 + len(e.calleeSavedGPRs)
	e.calleeSavedGPRBytes = uint32(((gprCount + 1) / 2) * 16)
	e.calleeSavedFPRBytes = uint32(len(e.calleeSavedFPRs)) * 16
	e.calleeSavedTotalStack = e.calleeSavedGPRBytes + e.calleeSavedFPRBytes
	e.calleeSavedPlanned = true
}

func (e *functionEmitter) calleeSavedRegsWithUnwind() []byte {
	regs := make([]byte, 0, 1+len(e.calleeSavedGPRs))
	regs = append(regs, 13) // x13 = parentUnwind at [sp + 0]
	regs = append(regs, e.calleeSavedGPRs...)
	return regs
}

func (e *functionEmitter) emitCalleeSavedPrologue() {
	a := e.a
	a.word(0xd10003ff | e.calleeSavedTotalStack<<10) // sub sp, sp, #totalStack
	regs := e.calleeSavedRegsWithUnwind()
	off := uint32(0)
	for i := 0; i < len(regs); i += 2 {
		if i+1 < len(regs) {
			a.word(0xa90003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i])) // stp r1, r2, [sp, #off]
			off += 16
		} else {
			a.word(0xf90003e0 | (off/8)<<10 | uint32(regs[i])) // str r1, [sp, #off]
			off += 8
		}
	}
	foff := e.calleeSavedGPRBytes
	for i := 0; i < len(e.calleeSavedFPRs); i += 2 {
		if i+1 < len(e.calleeSavedFPRs) {
			a.word(0xad0003e0 | (foff/16)<<15 | uint32(e.calleeSavedFPRs[i+1])<<10 | uint32(e.calleeSavedFPRs[i])) // stp q1, q2, [sp, #foff]
			foff += 32
		} else {
			a.word(0x3d8003e0 | (foff/16)<<10 | uint32(e.calleeSavedFPRs[i])) // str q1, [sp, #foff]
			foff += 16
		}
	}
}

// emitCalleeSavedEpilogue restores saved x19..x25/v8..v15 (and optionally x13
// parentUnwind) and pops the callee-saved stack frame.
func (e *functionEmitter) emitCalleeSavedEpilogue(restoreUnwind bool) {
	a := e.a
	foff := e.calleeSavedGPRBytes
	for i := 0; i < len(e.calleeSavedFPRs); i += 2 {
		if i+1 < len(e.calleeSavedFPRs) {
			a.word(0xad4003e0 | (foff/16)<<15 | uint32(e.calleeSavedFPRs[i+1])<<10 | uint32(e.calleeSavedFPRs[i])) // ldp q1, q2, [sp, #foff]
			foff += 32
		} else {
			a.word(0x3dc003e0 | (foff/16)<<10 | uint32(e.calleeSavedFPRs[i])) // ldr q1, [sp, #foff]
			foff += 16
		}
	}
	regs := e.calleeSavedRegsWithUnwind()
	if !restoreUnwind {
		// Skip reloading x13 on normal linkedReturn; restore only x19..x25.
		for i := 1; i < len(regs); i += 2 {
			off := uint32(i) * 8
			if i+1 < len(regs) {
				a.word(0xa94003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i]))
			} else {
				a.word(0xf94003e0 | (off/8)<<10 | uint32(regs[i]))
			}
		}
	} else {
		off := uint32(0)
		for i := 0; i < len(regs); i += 2 {
			if i+1 < len(regs) {
				a.word(0xa94003e0 | (off/8)<<15 | uint32(regs[i+1])<<10 | uint32(regs[i]))
				off += 16
			} else {
				a.word(0xf94003e0 | (off/8)<<10 | uint32(regs[i]))
				off += 8
			}
		}
	}
	a.word(0x910003ff | e.calleeSavedTotalStack<<10) // add sp, sp, #totalStack
}

// emitBranchIfAtEntrySP branches to label when sp == x29 - 208 (meaning this
// function was entered from Go rather than via emitCallStart in this native run).
func (e *functionEmitter) emitBranchIfAtEntrySP(label int) {
	// sub x9, x29, #208; cmp sp, x9; b.eq label
	e.a.word(0xd10343a9) // sub x9, x29, #208
	e.a.word(0xeb2963ff) // cmp sp, x9 (SUBS xzr, sp, x9, UXTX #0)
	e.branch(label, "eq")
}

// emitCalleeSavedUnwindStubs emits the cold per-call-site parent materialization
// stubs and the shared per-function unwindExit dispatcher.
func (e *functionEmitter) emitCalleeSavedUnwindStubs() {
	if !e.calleeSavedCalls {
		return
	}
	a := e.a
	previous := e.currentRegisterPlan()
	defer e.useRegisterPlan(previous)
	if e.calleeSavedUnwindExit == 0 {
		e.calleeSavedUnwindExit = a.label() + 1
	}
	callerBytes := uint64(len(e.f.Slots)) * 16
	for _, stub := range e.calleeSavedStubs {
		a.mark(stub.label)
		// Recover parent frame pointer: x12 -= callerBytes (preserves x10 status, x14 unwindTop).
		if callerBytes == 0 {
		} else if callerBytes <= 4095 {
			a.word(0xd1000000 | uint32(callerBytes)<<10 | uint32(e.callFrame())<<5 | uint32(e.callFrame()))
		} else {
			e.callConst(0, callerBytes)
			a.word(0xcb000000 | uint32(e.callReg(0))<<16 | uint32(e.callFrame())<<5 | uint32(e.callFrame()))
		}
		if stub.spillSaved && stub.plan != nil {
			var toSpill []slots.Slot
			for _, s := range stub.plan.slots {
				if r, ok := stub.plan.homes[s]; ok && isARM64CalleeSavedGPR(r) {
					toSpill = append(toSpill, s)
				} else if r, ok := stub.plan.floats[s]; ok && isARM64CalleeSavedFPR(r) {
					toSpill = append(toSpill, s)
				} else if r, ok := stub.plan.vectors[s]; ok && isARM64CalleeSavedFPR(r) {
					toSpill = append(toSpill, s)
				}
			}
			if len(toSpill) != 0 {
				e.useRegisterPlan(stub.plan)
				e.spillRegisterSlots(toSpill)
			}
		}
		if stub.coldResume != 0 {
			// Redirect CallView[x14].Resume to the full-reload coldResume stub so
			// when Go resumes the child and it returns natively, this parent reloads
			// all callee-saved registers (x19..x25, v8..v15) from its arena frame.
			e.callLoad(2, e.callContext(), uint32(nativeabi.CallViewOffset))                    // ldr x11, [x0, #CallView]
			a.word(0x8b000400 | uint32(e.callReg(3))<<16 | uint32(e.callReg(3))<<5 | uint32(9)) // add x9, x14, x14, lsl #1
			a.word(0x8b000c00 | uint32(9)<<16 | uint32(e.callReg(2))<<5 | uint32(e.callReg(2))) // add x11, x11, x9, lsl #3
			e.callAddress(stub.coldResume, 7)                                                   // adr x13, coldResume
			e.callStore(7, e.callReg(2), e.callRecordOffset(nativeabi.CallResumeOffset))        // str x13, [x11, #56]
		}
		a.branch(e.calleeSavedUnwindExit-1, false, 0)
	}
	// Shared unwindExit: if sp == x29 - 208 we have reached the root of this
	// native run (publish callTop/Used/Depth without overwriting ctx.Function);
	// otherwise decrement x14 (unwindTop), pop this frame's saved regs + x13
	// (parentUnwind), and continue up the chain.
	a.mark(e.calleeSavedUnwindExit - 1)
	if e.calleeSavedRootExit == 0 {
		e.calleeSavedRootExit = a.label() + 1
	}
	e.emitBranchIfAtEntrySP(e.calleeSavedRootExit - 1)
	e.callAdvance(3, -1) // sub x14, x14, #1
	e.emitCalleeSavedEpilogue(true)
	a.word(0xd61f01a0) // br x13 (parentUnwind)
}

func (e *functionEmitter) registerCalleeSavedStub(plan *registerPlan, coldResume int, spillSaved bool) int {
	// Deduplicate identical (plan, coldResume, spillSaved) stubs within the same function.
	for _, s := range e.calleeSavedStubs {
		if s.plan == plan && s.coldResume == coldResume && s.spillSaved == spillSaved {
			return s.label
		}
	}
	label := e.a.label()
	e.calleeSavedStubs = append(e.calleeSavedStubs, calleeSavedUnwindStub{
		label:      label,
		plan:       plan,
		coldResume: coldResume,
		spillSaved: spillSaved,
	})
	return label
}

// installCalleeSavedResult builds the surviving callee-saved register plan
// after a call, spilling any other callee-saved slot displaced by resultReg
// before moving resultCarrier into resultReg.
func (e *functionEmitter) installCalleeSavedResult(callerPlan, resumePlan *registerPlan, result slots.Slot, resultCarrier byte, storeIfUnresident bool, targetPC int) *registerPlan {
	var surviving registerPlan
	if callerPlan != nil {
		for _, s := range callerPlan.slots {
			if s == result {
				continue
			}
			if r, ok := callerPlan.homes[s]; ok && isARM64CalleeSavedGPR(r) {
				if surviving.homes == nil {
					surviving.homes = map[slots.Slot]byte{}
				}
				surviving.homes[s] = r
				surviving.slots = append(surviving.slots, s)
			} else if r, ok := callerPlan.floats[s]; ok && isARM64CalleeSavedFPR(r) {
				if surviving.floats == nil {
					surviving.floats = map[slots.Slot]byte{}
				}
				surviving.floats[s] = r
				surviving.slots = append(surviving.slots, s)
			} else if r, ok := callerPlan.vectors[s]; ok && isARM64CalleeSavedFPR(r) {
				if surviving.vectors == nil {
					surviving.vectors = map[slots.Slot]byte{}
				}
				surviving.vectors[s] = r
				surviving.slots = append(surviving.slots, s)
			}
		}
	}
	if result != slots.NoSlot {
		installed := false
		if resumePlan != nil {
			if reg, ok := resumePlan.homes[result]; ok && slices.Contains(e.integerRegisterPool(), reg) {
				// If a different live callee-saved slot currently occupies reg,
				// spill it to its frame slot before writing result into reg.
				for i, s := range surviving.slots {
					if r, inGPR := surviving.homes[s]; inGPR && r == reg {
						if !e.deadAtTarget(targetPC, s) {
							e.frameRegister(s, reg, false, true)
						}
						delete(surviving.homes, s)
						surviving.slots = slices.Delete(surviving.slots, i, i+1)
						break
					}
				}
				e.registerMove(reg, resultCarrier, true)
				if surviving.homes == nil {
					surviving.homes = map[slots.Slot]byte{}
				}
				surviving.homes[result] = reg
				surviving.slots = append(surviving.slots, result)
				installed = true
			}
		}
		if storeIfUnresident {
			typ := e.f.Slots[result]
			off := uint32(result) * 16
			if typ != wasm.I32 && typ != wasm.I64 {
				// Reference result: keep canonical 16-byte pair in frame.
				e.callPair(1, 2, e.callFrame(), off, true)
			} else if !installed {
				if e.a.arch == "arm64" && off <= 504 {
					e.a.word(0xa9007c00 | (off/8)<<15 | uint32(e.callFrame())<<5 | uint32(resultCarrier)) // stp xCarrier, xzr, [x12, #off]
				} else {
					if resultCarrier != e.callReg(1) {
						e.registerMove(e.callReg(0), resultCarrier, true)
						e.callStore(0, e.callFrame(), off)
					} else {
						e.callStore(1, e.callFrame(), off)
					}
					e.callConst(0, 0)
					e.callStore(0, e.callFrame(), off+8)
				}
			}
		}
	}
	if len(surviving.slots) == 0 {
		return nil
	}
	return &surviving
}

func (e *functionEmitter) emitCalleeSavedStatusExits() {
	a := e.a
	if e.calleeSavedTrapExit != 0 {
		a.mark(e.calleeSavedTrapExit - 1)
		a.word(0xd10343bf) // sub sp, x29, #208 (non-resumable Trap: skip unwind)
		e.publishStatusState(true)
		e.registerMove(0, e.callReg(1), false)
		a.branch(e.exit, false, 0)
	}
	if e.statusExit != 0 {
		a.mark(e.statusExit - 1)
		// Publish innermost exiting function identity and seed x14 = callTop
		// before walking sp back to root.
		if e.nativeFunction != 0 {
			e.contextConst(nativeabi.FunctionOffset, e.nativeFunction-1)
		}
		e.callMove(3, callTop) // mov x14, x26 (unwindTop)
		if e.calleeSavedUnwindExit == 0 {
			e.calleeSavedUnwindExit = a.label() + 1
		}
		a.branch(e.calleeSavedUnwindExit-1, false, 0)
	}
	e.emitCalleeSavedUnwindStubs()
	if e.calleeSavedRootExit != 0 {
		a.mark(e.calleeSavedRootExit - 1)
		e.publishStatusState(false)
		e.registerMove(0, e.callReg(1), false)
	}
}
