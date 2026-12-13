package execute

import (
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func validFrameCode(fn *state.Function, code *slots.Function) (*slots.Function, uint8, bool) {
	if fn == nil || fn.Code == nil {
		return nil, frameCodeCanonical, false
	}
	if code == nil || code == fn.Code {
		return fn.Code, frameCodeCanonical, true
	}
	if code == fn.OptCode {
		return fn.OptCode, frameCodeOpt, true
	}
	if code == fn.InlineCode {
		return fn.InlineCode, frameCodeInline, true
	}
	return nil, frameCodeCanonical, false
}

// Keep packet construction, validation and cleanup out of the portable opcode
// dispatcher. Inlining this native-only bridge enlarges the shared hot loop.
//
//go:noinline
func (e *Execution) runBackend(backend Backend, fn *state.Function, code *slots.Function, base int, pc uint32) (uint32, error) {
	resume := e.frames[len(e.frames)-1].nativeResume
	e.frames[len(e.frames)-1].nativeResume = 0
	e.nativeFrames = state.NativeFrames{Function: fn, Code: code, Base: base, Depth: len(e.frames), PC: pc, Fuel: e.fuel,
		MaxFrames: e.config.Limits.MaxFrames, MaxSlots: e.config.Limits.MaxSlots, Values: e.values, Resume: resume}
	e.nativeResume = 0
	err := backend.RunFrames(&e.nativeFrames)
	if err == nil {
		err = e.adoptNativeFrames(&e.nativeFrames)
	}
	if err != nil && len(e.nativeFrames.Values) >= len(e.values) {
		// Preserve the current owned storage after an error or relocation.
		e.values = e.nativeFrames.Values[:len(e.values)]
	}
	pc, e.fuel = e.nativeFrames.PC, e.nativeFrames.Fuel
	if err == nil {
		e.nativeResume = e.nativeFrames.Resume
	}
	e.nativeFrames.Function = nil
	e.nativeFrames.Code = nil
	e.nativeFrames.Values = nil
	e.nativeFrames.Frames = nil
	return pc, err
}

// adoptNativeFrames validates the whole transfer before changing the shared
// stack. Native execution coalesces ordinary same-instance direct, indirect and reference
// calls; imports, cross-instance targets and tail calls retain runtime boundaries. The
// existing root destination belongs to its earlier caller and must survive.
func (e *Execution) adoptNativeFrames(batch *state.NativeFrames) error {
	if len(e.frames) == 0 {
		return wasm.ErrInvalid
	}
	if uint64(batch.Parents) >= uint64(len(e.frames)) {
		return wasm.ErrInvalid
	}
	rootIndex := len(e.frames) - 1 - int(batch.Parents)
	root := e.frames[rootIndex]
	rootCode := root.activeCode()
	frames := batch.Frames
	if len(frames) == 0 {
		if batch.Parents != 0 || len(batch.Values) != len(e.values) || uint64(batch.PC) >= uint64(len(rootCode.Code)) {
			return wasm.ErrInvalid
		}
		e.values = batch.Values
		return nil
	}
	if len(frames) == 1 && batch.Parents == 0 {
		f := frames[0]
		fCode, _, ok := validFrameCode(f.Function, f.Code)
		if !ok || f.Function != root.function || fCode != rootCode || f.Base != root.base || f.PC != batch.PC ||
			f.Base < 0 || uint64(f.PC) >= uint64(len(fCode.Code)) || (e.config.Metered && fCode != f.Function.Code) {
			return wasm.ErrInvalid
		}
		base := uint64(root.base) + uint64(len(fCode.Slots))
		if base > uint64(e.config.Limits.MaxSlots) {
			return &wasm.Error{Kind: wasm.ErrLimit, Detail: "guest frame slots"}
		}
		if base != uint64(len(batch.Values)) {
			return wasm.ErrInvalid
		}
		rf := &e.frames[rootIndex]
		rf.pc, rf.callPC, rf.suspended = f.PC, f.CallPC, false
		e.values = batch.Values
		return nil
	}
	if uint64(rootIndex)+uint64(len(frames)) > uint64(e.config.Limits.MaxFrames) {
		return &wasm.Error{Kind: wasm.ErrLimit, Detail: "guest call stack exhausted"}
	}
	firstCode, _, firstOK := validFrameCode(frames[0].Function, frames[0].Code)
	if !firstOK || frames[0].Function != root.function || firstCode != rootCode || frames[0].Base != root.base || frames[len(frames)-1].PC != batch.PC {
		return wasm.ErrInvalid
	}
	base := uint64(root.base)
	for i, f := range frames {
		code, _, ok := validFrameCode(f.Function, f.Code)
		if !ok || f.Function.Instance != root.function.Instance ||
			(e.config.Metered && code != f.Function.Code) ||
			f.Base < 0 || uint64(f.Base) != base || uint64(f.PC) >= uint64(len(code.Code)) {
			return wasm.ErrInvalid
		}
		base += uint64(len(code.Slots))
		if base > uint64(e.config.Limits.MaxSlots) {
			return &wasm.Error{Kind: wasm.ErrLimit, Detail: "guest frame slots"}
		}
		if i+1 == len(frames) {
			continue
		}
		if uint64(f.CallPC) >= uint64(len(code.Code)) || f.PC != f.CallPC+1 {
			return wasm.ErrInvalid
		}
		call := code.Code[f.CallPC]
		if uint64(call.Source) >= uint64(code.SourceCount()) {
			return wasm.ErrInvalid
		}
		index, _ := code.SourceIndices(call.Source)
		instance := f.Function.Instance
		callee := frames[i+1].Function
		if callee == nil || callee.Instance != instance {
			return wasm.ErrInvalid
		}
		count := call.Count
		switch call.Op {
		case 0x10:
			if uint64(index) >= uint64(len(instance.Functions)) {
				return wasm.ErrInvalid
			}
			target, ok := e.store.Function(instance.Functions[index])
			if !ok {
				return wasm.ErrInvalid
			}
			if f.TailChild {
				if !e.store.FunctionResultsCompatible(callee.TypeID, target.TypeID) {
					return wasm.ErrInvalid
				}
			} else if target != callee {
				return wasm.ErrInvalid
			}
		case 0x11, 0x14:
			if count == 0 || uint64(index) >= uint64(len(instance.Types)) {
				return wasm.ErrInvalid
			}
			if f.TailChild {
				if !e.store.FunctionResultsCompatible(callee.TypeID, instance.Types[index]) {
					return wasm.ErrInvalid
				}
			} else if !e.store.FunctionSubtype(callee.TypeID, instance.Types[index]) {
				return wasm.ErrInvalid
			}
			count--
		default:
			return wasm.ErrInvalid
		}
		if !f.TailChild && uint64(count) != uint64(len(callee.Signature.Params)) ||
			uint64(call.Extra)+uint64(call.Count)+uint64(len(callee.Signature.Results)) > uint64(len(code.Args)) {
			return wasm.ErrInvalid
		}
	}
	if base != uint64(len(batch.Values)) {
		return wasm.ErrInvalid
	}
	needed := rootIndex + len(frames)
	if needed < len(e.frames) {
		e.trimPrompts(needed)
		clear(e.frames[needed:])
	}
	if needed > cap(e.frames) {
		grown := make([]frame, needed)
		copy(grown, e.frames[:rootIndex+1])
		e.frames = grown
	} else {
		e.frames = e.frames[:needed]
	}
	for i, f := range frames {
		if i == 0 {
			rf := &e.frames[rootIndex]
			rf.pc, rf.callPC, rf.suspended = f.PC, f.CallPC, len(frames) > 1
			continue
		}
		parent := frames[i-1]
		parentCode, _, _ := validFrameCode(parent.Function, parent.Code)
		call := parentCode.Code[parent.CallPC]
		start := call.Extra + call.Count
		dest := parentCode.Args[start : start+uint32(len(f.Function.Signature.Results))]
		_, fKind, _ := validFrameCode(f.Function, f.Code)
		e.frames[rootIndex+i] = frame{function: f.Function, codeKind: fKind, base: f.Base, pc: f.PC,
			callPC: f.CallPC, suspended: i+1 != len(frames), dest: dest}
	}
	e.values = batch.Values
	return nil
}
