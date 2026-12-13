package nativeexec

import (
	"unsafe"

	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

func (e *Execution) resetCalls() {
	e.resumeToken, e.resumeDepth = 0, 0
	if len(e.callFrames) != 0 {
		clear(e.callFrames)
		e.callFrames = e.callFrames[:0]
	}
	e.callEnabled = false
	if len(e.callWords) != 0 {
		e.callWords[0] = 0
	}
}

func (e *Execution) resumeCalls(in *state.NativeFrames) bool {
	if in.Resume == 0 || in.Resume != e.resumeToken || len(e.callFrames) < 2 ||
		in.Depth != e.resumeDepth || len(e.callWords) == 0 || e.callWords[0] != uint64(len(e.callFrames)-1) {
		return false
	}
	top := e.callFrames[len(e.callFrames)-1]
	return in.Function == top.Function && frameCode(in.Function, in.Code) == frameCode(top.Function, top.Code) && in.Base == top.Base && in.PC == top.PC+1
}

func (e *Execution) prepareCalls(maxSlots, maxFrames uint64) (uint64, error) {
	capacity := uint64(0)
	if len(e.callWords) != 0 {
		if len(e.callWords) < nativeabi.CallHeaderBytes/8 {
			return 0, wasm.ErrInvalid
		}
		capacity = e.callWords[1]
		if e.callWords[0] > capacity || capacity != (uint64(len(e.callWords))*8-nativeabi.CallHeaderBytes)/nativeabi.CallFrameBytes {
			return 0, wasm.ErrInvalid
		}
	}
	wanted := capacity
	if wanted == 0 {
		wanted = min(uint64(16), maxFrames)
	} else if e.callGrow {
		wanted = min(capacity*2, maxFrames)
	}
	if wanted > capacity {
		if wanted > (^uint64(0)-nativeabi.CallHeaderBytes)/nativeabi.CallFrameBytes {
			return 0, wasm.ErrLimit
		}
		bytes := uint64(nativeabi.CallHeaderBytes) + wanted*nativeabi.CallFrameBytes
		data, err := native.NewMemory(bytes, bytes)
		if err != nil {
			return 0, err
		}
		buffer, err := data.Buffer()
		if err != nil {
			data.Close()
			return 0, err
		}
		words := unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(buffer))), len(buffer)/8)
		copy(words, e.callWords)
		if e.callData != nil {
			e.callData.Close()
		}
		e.callData = data
		e.callWords = words
		e.callWords[1] = wanted
	}
	if len(e.callWords) == 0 {
		return 0, wasm.ErrLimit
	}
	if !e.metered {
		// During one native run, Depth-Top and both backing allocations are
		// invariant. Fold logical and physical limits once, not at every call.
		maxSlots = min(maxSlots, uint64(len(e.values)))
		remaining := e.callWords[1] - e.callWords[0]
		depth := e.entryState.Depth
		if remaining <= ^uint64(0)-depth {
			maxFrames = min(maxFrames, depth+remaining)
		}
	}
	if maxSlots > ^uint64(0)/16 {
		return 0, wasm.ErrLimit
	}
	e.callWords[2], e.callWords[3] = maxSlots*16, maxFrames
	e.callWords[nativeabi.CallChangedOffset/8] = e.callWords[0]
	e.callGrow = false
	return uint64(uintptr(unsafe.Pointer(unsafe.SliceData(e.callWords)))), nil
}

func linkedFunction(in *state.Instance, index uint64) (*state.Function, bool) {
	if in == nil || in.Owner == nil || index >= uint64(len(in.Functions)) {
		return nil, false
	}
	fn, ok := in.Owner.Function(in.Functions[index])
	return fn, ok && fn.Code != nil && fn.Instance == in
}

func (e *Execution) linkedFrameCode(module *Lease, fn *state.Function) (*slots.Function, bool) {
	if module == nil {
		return fn.Code, fn != nil && fn.Code != nil
	}
	entries, _, ok := module.function(fn)
	if !ok {
		return nil, false
	}
	if e.metered {
		return entries.function, true
	}
	return entries.linkedCode, true
}

func (e *Execution) publishCallFrames(out *state.NativeFrames) error {
	top := e.callWords[0]
	changed := e.callWords[nativeabi.CallChangedOffset/8]
	if out.Depth < 1 || top > e.callWords[1] || top > uint64(out.MaxFrames) ||
		uint64(out.Depth) > uint64(out.MaxFrames)-top ||
		top > (uint64(len(e.callWords))*8-nativeabi.CallHeaderBytes)/nativeabi.CallFrameBytes ||
		e.entryState.Depth != uint64(out.Depth)+top || changed > top || changed > uint64(out.Parents) ||
		changed != 0 && changed >= uint64(len(e.callFrames)) {
		return wasm.ErrInvalid
	}
	if changed == top && len(e.callFrames) != 0 && changed == uint64(out.Parents) && top == uint64(len(e.callFrames)-1) {
		topFrame := &e.callFrames[top]
		if e.entryState.Function == uint64(topFrame.Function.Index) && e.entryState.Used == uint64(topFrame.Base)*16 {
			topCode := frameCode(topFrame.Function, topFrame.Code)
			end := uint64(topFrame.Base) + uint64(len(topCode.Slots))
			if end > uint64(len(e.values)) || end > uint64(out.MaxSlots) {
				return wasm.ErrInvalid
			}
			topFrame.PC = out.PC
			out.Frames, out.Values = e.callFrames[top:], e.values[:int(end)]
			out.Parents = 0
			out.Function, out.Code, out.Base = topFrame.Function, topCode, topFrame.Base
			out.Depth += int(changed)
			return nil
		}
	}
	var module *Lease
	if out.Function != nil && out.Function.Instance != nil {
		module = e.modules[out.Function.Instance.Compiled]
	}
	rootCode := frameCode(out.Function, out.Code)
	count := int(top) + 1
	if cap(e.callFrames) < count {
		frames := make([]state.NativeFrame, count)
		copy(frames, e.callFrames[:int(changed)])
		e.callFrames = frames
	} else {
		if count < len(e.callFrames) {
			clear(e.callFrames[count:])
		}
		e.callFrames = e.callFrames[:count]
	}
	for i := changed; i < top; i++ {
		word := (nativeabi.CallHeaderBytes + i*nativeabi.CallFrameBytes) / 8
		site := e.callWords[word+nativeabi.CallFunctionOffset/8]
		fn, ok := linkedFunction(out.Function.Instance, uint64(uint32(site)))
		if !ok {
			return wasm.ErrInvalid
		}
		var code *slots.Function
		if i == 0 {
			code = rootCode
		} else {
			code, ok = e.linkedFrameCode(module, fn)
			if !ok {
				return wasm.ErrInvalid
			}
		}
		tail := site>>63 != 0
		used, pc := e.callWords[word+nativeabi.CallUsedOffset/8], (site>>32)&0x7fffffff
		if used%16 != 0 || used/16 > uint64(len(e.values)) || pc >= uint64(len(code.Code)) {
			return wasm.ErrInvalid
		}
		e.callFrames[i] = state.NativeFrame{Function: fn, Code: code, Base: int(used / 16), PC: uint32(pc + 1), CallPC: uint32(pc), TailChild: tail}
	}
	fn, ok := linkedFunction(out.Function.Instance, e.entryState.Function)
	used := e.entryState.Used
	if !ok || used%16 != 0 {
		return wasm.ErrInvalid
	}
	var topCode *slots.Function
	if top == 0 {
		topCode = rootCode
	} else {
		topCode, ok = e.linkedFrameCode(module, fn)
		if !ok {
			return wasm.ErrInvalid
		}
	}
	end := used/16 + uint64(len(topCode.Slots))
	if end > uint64(len(e.values)) || end > uint64(out.MaxSlots) {
		return wasm.ErrInvalid
	}
	e.callFrames[top] = state.NativeFrame{Function: fn, Code: topCode, Base: int(used / 16), PC: out.PC}
	out.Frames, out.Values = e.callFrames[changed:], e.values[:int(end)]
	out.Parents -= uint32(changed)
	out.Function, out.Code, out.Base = out.Frames[0].Function, out.Frames[0].Code, out.Frames[0].Base
	out.Depth += int(changed)
	return nil
}
