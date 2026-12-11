package nativeexec

import (
	"unsafe"

	"github.com/cpunion/wasmvm/internal/engine/state"
	"github.com/cpunion/wasmvm/internal/platform/native"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type scalarBinding struct {
	storage *state.ScalarStorage
	word    int
	values  []uint64
}

type scalarAccess struct {
	index, binding int
	access         *state.ScalarAccess
}

func (e *Execution) resetScalarStorage() {
	if len(e.scalarBindings) != 0 {
		clear(e.scalarBindings)
		e.scalarBindings = e.scalarBindings[:0]
	}
	if len(e.scalarAccesses) != 0 {
		clear(e.scalarAccesses)
		e.scalarAccesses = e.scalarAccesses[:0]
	}
	e.scalarInstance = nil
}

// Every alias shares one native cell and one validity word. Bind once per
// storage per entry, then write back before any host callback or helper. Only
// native-owned addresses enter machine code; task slices stay on this side.
func (e *Execution) bindScalarStorage(in *state.Instance) (uint64, error) {
	changed := e.scalarInstance != in
	if changed {
		e.resetScalarStorage()
		// Only imports can be accessor targets. Defined functions have native
		// bodies; neither scan them nor reserve descriptor rows for them.
		imports := len(in.Functions)
		if in.Compiled != nil {
			imports -= len(in.Compiled.Functions)
		}
		if imports < 0 {
			return 0, wasm.ErrInvalid
		}
		words := uint64(imports) * 2
		var bindings map[*state.ScalarStorage]int
		if in.Owner != nil {
			for i, ref := range in.Functions[:imports] {
				fn, ok := in.Owner.Function(ref)
				if !ok {
					return 0, wasm.ErrInvalid
				}
				access, ok := fn.Host.(*state.ScalarAccess)
				if !ok {
					continue
				}
				binding, exists := 0, false
				if bindings != nil {
					binding, exists = bindings[access.Storage]
				} else {
					for j := range e.scalarBindings {
						if e.scalarBindings[j].storage == access.Storage {
							binding, exists = j, true
							break
						}
					}
				}
				if !exists {
					if words+1+uint64(access.Storage.Words) > uint64(^uint(0)>>1)/8 {
						return 0, wasm.ErrLimit
					}
					binding = len(e.scalarBindings)
					e.scalarBindings = append(e.scalarBindings, scalarBinding{storage: access.Storage, word: int(words)})
					if bindings != nil {
						bindings[access.Storage] = binding
					} else if len(e.scalarBindings) > 16 {
						bindings = make(map[*state.ScalarStorage]int, len(e.scalarBindings))
						for j := range e.scalarBindings {
							bindings[e.scalarBindings[j].storage] = j
						}
					}
					words += 1 + uint64(access.Storage.Words)
				}
				e.scalarAccesses = append(e.scalarAccesses, scalarAccess{i, binding, access})
			}
		}
		if len(e.scalarBindings) != 0 && words > uint64(len(e.scalarWords)) {
			data, err := native.NewMemory(words*8, words*8)
			if err != nil {
				return 0, err
			}
			buffer, err := data.Buffer()
			if err != nil {
				data.Close()
				return 0, err
			}
			if e.scalarData != nil {
				e.scalarData.Close()
			}
			e.scalarData = data
			e.scalarWords = unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(buffer))), int(words))
		}
		e.scalarInstance = in
	}
	if len(e.scalarBindings) == 0 {
		return 0, nil
	}
	address := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(e.scalarWords))))
	if changed {
		clear(e.scalarWords)
		for _, a := range e.scalarAccesses {
			word := e.scalarBindings[a.binding].word
			e.scalarWords[a.index*2] = address + uint64(word+1+int(a.access.Index))*8
			e.scalarWords[a.index*2+1] = address + uint64(word)*8
		}
	}
	for i := range e.scalarBindings {
		b := &e.scalarBindings[i]
		values, valid := b.storage.Bind()
		b.values = nil
		e.scalarWords[b.word] = 0
		if valid && len(values) == int(b.storage.Words) {
			b.values = values
			e.scalarWords[b.word] = 1
			copy(e.scalarWords[b.word+1:], values)
		}
	}
	return address, nil
}

func (e *Execution) flushScalarStorage() {
	for _, b := range e.scalarBindings {
		copy(b.values, e.scalarWords[b.word+1:b.word+1+len(b.values)])
	}
}
