package component

import (
	"github.com/cpunion/wasmvm/internal/component/canonical"
	"github.com/cpunion/wasmvm/internal/component/model"
	"github.com/cpunion/wasmvm/internal/component/validate"
	"github.com/cpunion/wasmvm/pkg/vm"
	"github.com/cpunion/wasmvm/pkg/wasm"
	"math"
)

// A parked buffer retains immutable options and a memory capability. Every
// actual transfer rebuilds Caller-bound codecs in the currently active session.
type guestBuffer struct {
	in               *Instance
	n                *namespace
	plan             *validate.CanonicalFunction
	scope            *namespace
	batch            *model.Type
	data             Value
	typ              *model.Type
	ptr, stride      uint64
	length, progress uint32
	hooks            *readBufferHooks
	rejected         error
}

// Ordinary guest transfers keep their existing buffer footprint. Checked reads
// and caller destinations add callback state only to their own host buffer.
type readBufferHooks struct {
	check           func(ReadResult) error
	into            ByteDestination
	rejectIntoError bool
}
type hostReadBuffer struct {
	buffer guestBuffer
	hooks  readBufferHooks
}

func (in *Instance) initHostReadBuffer(storage *hostReadBuffer, e *asyncEnd, batch *model.Type, limit uint32, check func(ReadResult) error, into ByteDestination, rejectIntoError bool) *guestBuffer {
	var hooks *readBufferHooks
	if check != nil || into != nil {
		storage.hooks = readBufferHooks{check: check, into: into, rejectIntoError: rejectIntoError}
		hooks = &storage.hooks
	}
	storage.buffer = guestBuffer{in: in, scope: e.scope, typ: e.typ.Element, batch: batch, length: limit, hooks: hooks}
	return &storage.buffer
}

func (in *Instance) hostReadBuffer(e *asyncEnd, batch *model.Type, limit uint32, check func(ReadResult) error, into ByteDestination) *guestBuffer {
	if check != nil || into != nil {
		return in.initHostReadBuffer(&hostReadBuffer{}, e, batch, limit, check, into, false)
	}
	return &guestBuffer{in: in, scope: e.scope, typ: e.typ.Element, batch: batch, length: limit}
}

func (b *guestBuffer) remain() uint32 { return b.length - b.progress }
func (in *Instance) guestBuffer(c *vm.Caller, n *namespace, p *validate.CanonicalFunction, ptr, length uint64) (*guestBuffer, error) {
	b := &guestBuffer{}
	if err := in.initGuestBuffer(b, c, n, p, ptr, length); err != nil {
		return nil, err
	}
	return b, nil
}

func (in *Instance) initGuestBuffer(b *guestBuffer, c *vm.Caller, n *namespace, p *validate.CanonicalFunction, ptr, length uint64) error {
	if length >= 1<<28 {
		return wasm.ErrTrap
	}
	*b = guestBuffer{in: in, n: n, plan: p, typ: p.Type.Value.Element, ptr: ptr, length: uint32(length)}
	if b.typ != nil {
		l, err := in.canonicalLayouts(n, p).Build(b.typ)
		if err != nil {
			return err
		}
		if ptr&(l.Align-1) != 0 || l.Size != 0 && length > (math.MaxUint64-ptr)/l.Size {
			return wasm.ErrTrap
		}
		b.stride = l.Size
		if err := c.ReadExternalMemory(n.items[model.CoreMemorySort][*p.Memory].core, ptr+length*l.Size, nil); err != nil {
			return err
		}
	}
	return nil
}
func copyGuestBuffers(c *vm.Caller, src, dst *guestBuffer, count uint32) (err error) {
	if src.typ == nil {
		src.progress += count
		dst.progress += count
		return nil
	}
	frame := src.in.acquireFrame()
	defer src.in.releaseCanonicalFrame(frame)
	read := src.in.initBufferCodec(frame.primaryState(), c, src.n, src.plan, src.typ)
	complete := false
	var write *canonical.Codec
	defer func() {
		guard := cleanupGuard{panicked: recover()}
		if write != nil {
			err = guard.finishCodec(write, complete, err)
		}
		err = guard.finishCodec(read, complete, err)
		guard.finish()
	}()

	if dst.hooks != nil && dst.hooks.into != nil {
		err = read.ReadBufferInto(src.ptr, uint64(count), func() ([]byte, error) {
			var target []byte
			write, target, err = dst.prepareInto(c, uint64(count), frame.aux())
			if err != nil {
				return nil, err
			}
			return target[dst.progress : dst.progress+count], nil
		})
	} else {
		var values Value
		values, err = read.LoadBuffer(src.typ, src.ptr, uint64(count))
		if err == nil {
			write, err = dst.storeCodecOwned(c, values, frame.aux(), true)
		}
	}
	if err != nil {
		return err
	}

	src.ptr += uint64(count) * src.stride
	dst.ptr += uint64(count) * dst.stride
	src.progress += count
	dst.progress += count

	complete = true
	return nil
}

type bufferRejection struct{ error }

func (b *guestBuffer) store(c *vm.Caller, values Value) (*canonical.Codec, error) {
	return b.storeCodec(c, values, nil)
}

func (b *guestBuffer) storeCodec(c *vm.Caller, values Value, scratch *resourceCodecState) (*canonical.Codec, error) {
	return b.storeCodecOwned(c, values, scratch, false)
}

func (b *guestBuffer) storeCodecOwned(c *vm.Caller, values Value, scratch *resourceCodecState, freshOwned bool) (*canonical.Codec, error) {
	if b.hooks != nil && b.hooks.check != nil {
		data := values.Text
		if values.Elements != nil {
			var err error
			data, err = values.ByteString()
			if err != nil {
				return nil, err
			}
		}
		result := ReadResult{Bytes: data, Count: uint32(len(data))}
		if err := b.hooks.check(result); err != nil {
			b.rejected = err
			return nil, &bufferRejection{err}
		}
	}
	if b.hooks != nil && b.hooks.into != nil {
		if values.Elements != nil {
			return nil, vm.ErrType
		}
		codec, target, err := b.prepareInto(c, uint64(len(values.Text)), scratch)
		if err == nil {
			copy(target[b.progress:], values.Text)
		}
		return codec, err
	}

	n, plan := b.n, b.plan
	if n == nil {
		n = b.scope
	}
	codec := b.in.initBufferCodec(scratch, c, n, plan, b.typ)
	var err error
	if b.n != nil {
		err = codec.StoreBuffer(b.typ, b.ptr, values)
	} else {
		// A producer may complete several writes before the consumer observes its
		// event. Preserve every copied chunk and the cumulative budget/ownership.
		if b.progress != 0 {
			if values.Elements == nil && b.typ.Kind == model.U8 {
				if uint64(len(b.data.Text))+uint64(len(values.Text)) > b.in.config.MaxBytes-b.in.heldBytes {
					return codec, wasm.ErrLimit
				}
				values.Text = b.data.Text + values.Text
			} else {
				if uint64(len(b.data.Elements))+uint64(len(values.Elements))+1 > b.in.config.MaxValues-b.in.heldValues {
					return codec, wasm.ErrLimit
				}
				values.Elements = append(append([]Value(nil), b.data.Elements...), values.Elements...)
			}
		}
		if freshOwned {
			err = codec.Retain(b.batch, values)
			if err == nil {
				b.data = values
				err = codec.AcceptResult(b.batch, &b.data)
			}
		} else {
			b.data, err = codec.Clone(b.batch, values)
			if err == nil {
				err = codec.AcceptResult(b.batch, &b.data)
			}
		}
	}
	return codec, err
}

func (b *guestBuffer) storeByteSliceCodec(c *vm.Caller, data []byte, scratch *resourceCodecState) (*canonical.Codec, error) {
	if b.hooks != nil && b.hooks.into != nil {
		if b.hooks.check != nil {
			result := ReadResult{Bytes: string(data), Count: uint32(len(data))}
			if err := b.hooks.check(result); err != nil {
				b.rejected = err
				return nil, &bufferRejection{err}
			}
		}
		codec, target, err := b.prepareInto(c, uint64(len(data)), scratch)
		if err == nil {
			copy(target[b.progress:], data)
		}
		return codec, err
	}
	if b.n != nil {
		if b.hooks != nil && b.hooks.check != nil {
			result := ReadResult{Bytes: string(data), Count: uint32(len(data))}
			if err := b.hooks.check(result); err != nil {
				b.rejected = err
				return nil, &bufferRejection{err}
			}
		}
		codec := b.in.initBufferCodec(scratch, c, b.n, b.plan, b.typ)
		return codec, codec.StoreByteSlice(b.typ, b.ptr, data)
	}
	// Host ReadAsync / AwaitReadChecked path: convert once to an owned string
	// and let storeCodec run hooks.check and cloning once.
	return b.storeCodec(c, Value{Text: string(data)}, scratch)
}

func (b *guestBuffer) prepareInto(c *vm.Caller, count uint64, scratch *resourceCodecState) (*canonical.Codec, []byte, error) {
	total := uint64(b.progress) + count
	if b.n != nil || b.typ == nil || b.typ.Kind != model.U8 || total > uint64(b.length) {
		return nil, nil, wasm.ErrTrap
	}
	if b.progress != 0 && total > b.in.config.MaxBytes-b.in.heldBytes {
		return nil, nil, wasm.ErrLimit
	}
	codec := b.in.initBufferCodec(scratch, c, b.scope, nil, b.typ)
	if err := codec.ReserveByteBuffer(b.batch, total); err != nil {
		return codec, nil, err
	}
	target, err := b.hooks.into(uint32(total))
	if err != nil {
		if b.hooks.rejectIntoError {
			b.rejected = err
			return codec, nil, &bufferRejection{err}
		}
		return codec, nil, err
	}
	if uint64(len(target)) < total {
		return codec, nil, vm.ErrType
	}
	return codec, target, nil
}
