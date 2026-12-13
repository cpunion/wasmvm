package slots

import (
	"context"
	"math"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type sourceSpan struct{ start, count uint32 }

const (
	srcFlagBits32  uint16 = 1 << 8  // uint32 Bits stored inline in aux
	srcFlagBits64  uint16 = 1 << 9  // uint64 Bits stored in image.bits[aux]
	srcFlagVector  uint16 = 1 << 10 // [16]byte Vector stored in image.vectors[aux]
	srcFlagOutputs uint16 = 1 << 11 // Outputs span in image.types[aux : aux+outputs]
	srcFlagHasAux  uint16 = 1 << 12 // Cold full record stored in image.aux[aux]
)

// Published native code and compact slot storage need immediate/source metadata,
// not a graph of slice headers for every decoded operation. Every backing array
// in this image is pointer-free Go storage. No addresses or Go pointers are
// hidden in integers.
//
// sourceRecord is 24 bytes (zero GC pointers). Common scalar, branch, local,
// global, memory0, and call operations avoid allocating a cold sourceAux entry.
type sourceRecord struct {
	op      uint32
	offset  uint32
	a, b    uint32
	aux     uint32
	outputs uint16
	flags   uint16
}

type sourceAux struct {
	offset                                      uint64
	memory, memoryOffsetHigh                    uint32
	block                                       int64
	bits                                        uint64
	vector                                      [16]byte
	labels, types, catches, on, inputs, outputs sourceSpan
	effects                                     ir.Effects
}

type sourceImage struct {
	records []sourceRecord
	bits    []uint64
	vectors [][16]byte
	aux     []sourceAux
	labels  []uint32
	types   []wasm.ValueType
	catches []module.Catch
}

// FreezeSources converts Sources into a pointer-free compact sourceImage while
// preserving every field losslessly. Readers reconstruct a view in
// execution-owned scratch, so shared artifacts stay immutable.
func (f *Function) FreezeSources(ctx context.Context) error {
	return f.freezeSources(ctx, false, nil, len(f.Sources))
}

// FreezeCompactSources drops unreferenced source schemas and dead post-lowering
// metadata (Inputs, non-tuple Outputs, Labels, Catches, On, Block) in a single
// pass and freezes directly into the compact 24-byte pointer-free sourceImage,
// releasing f.Sources immediately.
func (f *Function) FreezeCompactSources(ctx context.Context) error {
	if f == nil || f.image != nil || len(f.Sources) == 0 {
		return nil
	}
	remap := make([]uint32, len(f.Sources))
	for _, in := range f.Code {
		if int(in.Source) < len(remap) {
			remap[in.Source] = 1
		}
	}
	for src := range f.Prompts {
		if int(src) < len(remap) {
			remap[src] = 1
		}
	}
	var used uint32
	for i, keep := range remap {
		if keep != 0 {
			used++
			remap[i] = used
		}
	}
	if int(used) == len(f.Sources) {
		return f.freezeSources(ctx, true, nil, len(f.Sources))
	}
	if err := f.freezeSources(ctx, true, remap, int(used)); err != nil {
		return err
	}
	for i := range f.Code {
		if int(f.Code[i].Source) < len(remap) && remap[f.Code[i].Source] != 0 {
			f.Code[i].Source = remap[f.Code[i].Source] - 1
		}
	}
	if len(f.Prompts) != 0 {
		rebuilt := make(map[uint32][]Catch, len(f.Prompts))
		for src, catches := range f.Prompts {
			if int(src) < len(remap) && remap[src] != 0 {
				rebuilt[remap[src]-1] = catches
			} else {
				rebuilt[src] = catches
			}
		}
		f.Prompts = rebuilt
	}
	return nil
}

func keepsOutputTypes(op uint32) bool {
	return op == 0x10 || op == 0x11 || op == 0x14 || op>>16 == 0xfb || (op >= 0xe0 && op <= 0xe6) || module.IsWideArithmetic(op)
}

func (f *Function) freezeSources(ctx context.Context, stripDead bool, remap []uint32, recordCount int) error {
	if f.image != nil {
		return nil
	}
	var labels, types, catches, bitsCount, vecCount, auxCount uint64
	var zeroVec [16]byte
	for i, source := range f.Sources {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if remap != nil && remap[i] == 0 {
			continue
		}
		in := source.Wasm
		sLabels := in.Labels
		sCatches := in.Catches
		sOn := in.On
		sInputs := source.Inputs
		sOutputs := source.Outputs
		sBlock := in.Block
		sTypes := in.Types
		if stripDead {
			sLabels, sCatches, sOn, sInputs, sBlock = nil, nil, nil, nil, 0
			if !keepsOutputTypes(in.Op) {
				sOutputs = nil
			}
			if in.Op != 0x1c && in.Op>>16 != 0xfb {
				sTypes = nil
			}
		}
		labels += uint64(len(sLabels))
		types += uint64(len(sTypes)) + uint64(len(sInputs)) + uint64(len(sOutputs))
		catches += uint64(len(sCatches)) + uint64(len(sOn))
		if labels > math.MaxUint32 || types > math.MaxUint32 || catches > math.MaxUint32 {
			return &wasm.Error{Kind: wasm.ErrLimit, Detail: "runtime source image spans"}
		}
		needsAux := in.Offset > math.MaxUint32 || in.Memory != 0 || in.MemoryOffsetHigh != 0 ||
			sBlock != 0 || len(sLabels) != 0 || len(sTypes) != 0 || len(sCatches) != 0 || len(sOn) != 0 ||
			len(sInputs) != 0 || len(sOutputs) > math.MaxUint16 ||
			(!stripDead && source.Effects != ir.EffectsOf(in.Op))
		hasBits := in.Bits != 0
		hasVec := in.Vector != zeroVec
		hasOut := len(sOutputs) != 0
		kinds := 0
		if hasBits {
			kinds++
		}
		if hasVec {
			kinds++
		}
		if hasOut {
			kinds++
		}
		if needsAux || kinds > 1 {
			auxCount++
		} else if hasBits && in.Bits > math.MaxUint32 {
			bitsCount++
		} else if hasVec {
			vecCount++
		}
	}
	image := &sourceImage{
		records: make([]sourceRecord, recordCount),
	}
	if bitsCount != 0 {
		image.bits = make([]uint64, 0, int(bitsCount))
	}
	if vecCount != 0 {
		image.vectors = make([][16]byte, 0, int(vecCount))
	}
	if auxCount != 0 {
		image.aux = make([]sourceAux, 0, int(auxCount))
	}
	if labels != 0 {
		image.labels = make([]uint32, 0, int(labels))
	}
	if types != 0 {
		image.types = make([]wasm.ValueType, 0, int(types))
	}
	if catches != 0 {
		image.catches = make([]module.Catch, 0, int(catches))
	}
	addTypes := func(ts []wasm.ValueType) sourceSpan {
		if len(ts) == 0 {
			return sourceSpan{}
		}
		span := sourceSpan{uint32(len(image.types)), uint32(len(ts))}
		image.types = append(image.types, ts...)
		return span
	}
	addCatches := func(cs []module.Catch) sourceSpan {
		if len(cs) == 0 {
			return sourceSpan{}
		}
		span := sourceSpan{uint32(len(image.catches)), uint32(len(cs))}
		image.catches = append(image.catches, cs...)
		return span
	}
	for i, source := range f.Sources {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		outIdx := i
		if remap != nil {
			if remap[i] == 0 {
				continue
			}
			outIdx = int(remap[i] - 1)
		}
		in := source.Wasm
		sLabels := in.Labels
		sCatches := in.Catches
		sOn := in.On
		sInputs := source.Inputs
		sOutputs := source.Outputs
		sBlock := in.Block
		sTypes := in.Types
		sEffects := source.Effects
		if stripDead {
			sLabels, sCatches, sOn, sInputs, sBlock = nil, nil, nil, nil, 0
			if !keepsOutputTypes(in.Op) {
				sOutputs = nil
			}
			if in.Op != 0x1c && in.Op>>16 != 0xfb {
				sTypes = nil
			}
			sEffects = ir.EffectsOf(in.Op)
		}
		rec := sourceRecord{
			op:     in.Op,
			offset: uint32(in.Offset),
			a:      in.A,
			b:      in.B,
			flags:  uint16(in.Lane),
		}
		needsAux := in.Offset > math.MaxUint32 || in.Memory != 0 || in.MemoryOffsetHigh != 0 ||
			sBlock != 0 || len(sLabels) != 0 || len(sTypes) != 0 || len(sCatches) != 0 || len(sOn) != 0 ||
			len(sInputs) != 0 || len(sOutputs) > math.MaxUint16 || sEffects != ir.EffectsOf(in.Op)
		hasBits := in.Bits != 0
		hasVec := in.Vector != zeroVec
		hasOut := len(sOutputs) != 0
		kinds := 0
		if hasBits {
			kinds++
		}
		if hasVec {
			kinds++
		}
		if hasOut {
			kinds++
		}
		if needsAux || kinds > 1 {
			var lSpan sourceSpan
			if len(sLabels) != 0 {
				lSpan = sourceSpan{uint32(len(image.labels)), uint32(len(sLabels))}
				image.labels = append(image.labels, sLabels...)
			}
			outSpan := addTypes(sOutputs)
			rec.aux = uint32(len(image.aux))
			rec.flags |= srcFlagHasAux
			if len(sOutputs) <= math.MaxUint16 {
				rec.outputs = uint16(len(sOutputs))
			} else {
				rec.outputs = math.MaxUint16
			}
			image.aux = append(image.aux, sourceAux{
				offset:           in.Offset,
				memory:           in.Memory,
				memoryOffsetHigh: in.MemoryOffsetHigh,
				block:            sBlock,
				bits:             in.Bits,
				vector:           in.Vector,
				labels:           lSpan,
				types:            addTypes(sTypes),
				catches:          addCatches(sCatches),
				on:               addCatches(sOn),
				inputs:           addTypes(sInputs),
				outputs:          outSpan,
				effects:          sEffects,
			})
		} else if hasBits {
			if in.Bits <= math.MaxUint32 {
				rec.aux = uint32(in.Bits)
				rec.flags |= srcFlagBits32
			} else {
				rec.aux = uint32(len(image.bits))
				rec.flags |= srcFlagBits64
				image.bits = append(image.bits, in.Bits)
			}
		} else if hasVec {
			rec.aux = uint32(len(image.vectors))
			rec.flags |= srcFlagVector
			image.vectors = append(image.vectors, in.Vector)
		} else if hasOut {
			span := addTypes(sOutputs)
			rec.aux = span.start
			rec.outputs = uint16(span.count)
			rec.flags |= srcFlagOutputs
		}
		image.records[outIdx] = rec
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.image, f.Sources = image, nil
	return nil
}

func (f *Function) SourceCount() int {
	if f.image != nil {
		return len(f.image.records)
	}
	return len(f.Sources)
}

func (f *Function) SourceOp(index uint32) uint32 {
	if f.image != nil {
		return f.image.records[index].op
	}
	return f.Sources[index].Wasm.Op
}

func (f *Function) SourceOffset(index uint32) uint64 {
	if f.image != nil {
		r := &f.image.records[index]
		if r.flags&srcFlagHasAux != 0 {
			return f.image.aux[r.aux].offset
		}
		return uint64(r.offset)
	}
	return f.Sources[index].Wasm.Offset
}

func (f *Function) SourceA(index uint32) uint32 {
	if f.image != nil {
		return f.image.records[index].a
	}
	return f.Sources[index].Wasm.A
}

func (f *Function) SourceB(index uint32) uint32 {
	if f.image != nil {
		return f.image.records[index].b
	}
	return f.Sources[index].Wasm.B
}

// SourceIndices reads the common call/type/table immediates without rebuilding
// the slice-bearing compiler view on every native call boundary.
func (f *Function) SourceIndices(index uint32) (uint32, uint32) {
	if f.image != nil {
		r := &f.image.records[index]
		return r.a, r.b
	}
	r := &f.Sources[index].Wasm
	return r.A, r.B
}

func (f *Function) SourceMemory(index uint32) uint32 {
	if f.image != nil {
		r := &f.image.records[index]
		if r.flags&srcFlagHasAux != 0 {
			return f.image.aux[r.aux].memory
		}
		return 0
	}
	return f.Sources[index].Wasm.Memory
}

func (f *Function) SourceMemoryOffset(index uint32) uint64 {
	if f.image != nil {
		r := &f.image.records[index]
		if r.flags&srcFlagHasAux != 0 {
			return uint64(f.image.aux[r.aux].memoryOffsetHigh)<<32 | uint64(r.b)
		}
		return uint64(r.b)
	}
	return f.Sources[index].Wasm.MemoryOffset()
}

func (f *Function) SourceMemoryOffsetHigh(index uint32) uint32 {
	if f.image != nil {
		r := &f.image.records[index]
		if r.flags&srcFlagHasAux != 0 {
			return f.image.aux[r.aux].memoryOffsetHigh
		}
		return 0
	}
	return f.Sources[index].Wasm.MemoryOffsetHigh
}

func (f *Function) SourceFuel(index uint32) uint64 {
	op := f.SourceOp(index)
	if op == 5 || op == 0xb {
		return 0
	}
	return 1
}

func (f *Function) SourceBits(index uint32) uint64 {
	if f.image != nil {
		r := &f.image.records[index]
		switch {
		case r.flags&srcFlagBits32 != 0:
			return uint64(r.aux)
		case r.flags&srcFlagBits64 != 0:
			return f.image.bits[r.aux]
		case r.flags&srcFlagHasAux != 0:
			return f.image.aux[r.aux].bits
		default:
			return 0
		}
	}
	return f.Sources[index].Wasm.Bits
}

func (f *Function) SourceVector(index uint32) [16]byte {
	if f.image != nil {
		r := &f.image.records[index]
		if r.flags&srcFlagVector != 0 {
			return f.image.vectors[r.aux]
		}
		if r.flags&srcFlagHasAux != 0 {
			return f.image.aux[r.aux].vector
		}
		return [16]byte{}
	}
	return f.Sources[index].Wasm.Vector
}

func (f *Function) SourceLane(index uint32) byte {
	if f.image != nil {
		return byte(f.image.records[index].flags)
	}
	return f.Sources[index].Wasm.Lane
}

func (f *Function) SourceOutputs(index uint32) int {
	if f.image != nil {
		r := &f.image.records[index]
		if r.outputs == math.MaxUint16 && r.flags&srcFlagHasAux != 0 {
			return int(f.image.aux[r.aux].outputs.count)
		}
		return int(r.outputs)
	}
	return len(f.Sources[index].Outputs)
}

func (f *Function) SourceOutputTypes(index uint32) []wasm.ValueType {
	if f.image != nil {
		r := &f.image.records[index]
		if r.flags&srcFlagOutputs != 0 {
			return f.image.types[r.aux : r.aux+uint32(r.outputs)]
		}
		if r.flags&srcFlagHasAux != 0 {
			s := f.image.aux[r.aux].outputs
			if s.count != 0 {
				return f.image.types[s.start : s.start+s.count]
			}
		}
		return nil
	}
	return f.Sources[index].Outputs
}

func (f *Function) SourceWasm(index uint32) module.Instr {
	if f.image == nil {
		return f.Sources[index].Wasm
	}
	var s ir.Source
	return f.ReadSource(index, &s).Wasm
}

func (f *Function) ReadSource(index uint32, scratch *ir.Source) *ir.Source {
	image := f.image
	if image == nil {
		return &f.Sources[index]
	}
	r := &image.records[index]
	if r.flags&srcFlagHasAux == 0 {
		var bits uint64
		var vec [16]byte
		var outs []wasm.ValueType
		switch {
		case r.flags&srcFlagBits32 != 0:
			bits = uint64(r.aux)
		case r.flags&srcFlagBits64 != 0:
			bits = image.bits[r.aux]
		case r.flags&srcFlagVector != 0:
			vec = image.vectors[r.aux]
		case r.flags&srcFlagOutputs != 0:
			outs = image.types[r.aux : r.aux+uint32(r.outputs)]
		}
		*scratch = ir.Source{
			Wasm: module.Instr{
				Op:     r.op,
				Offset: uint64(r.offset),
				A:      r.a,
				B:      r.b,
				Bits:   bits,
				Vector: vec,
				Lane:   byte(r.flags),
			},
			Outputs: outs,
			Effects: ir.EffectsOf(r.op),
		}
		return scratch
	}
	aux := &image.aux[r.aux]
	*scratch = ir.Source{
		Wasm: module.Instr{
			Op:               r.op,
			Offset:           aux.offset,
			A:                r.a,
			B:                r.b,
			Memory:           aux.memory,
			MemoryOffsetHigh: aux.memoryOffsetHigh,
			Block:            aux.block,
			Bits:             aux.bits,
			Vector:           aux.vector,
			Lane:             byte(r.flags),
		},
		Effects: aux.effects,
	}
	if s := aux.labels; s.count != 0 {
		scratch.Wasm.Labels = image.labels[s.start : s.start+s.count]
	}
	if s := aux.types; s.count != 0 {
		scratch.Wasm.Types = image.types[s.start : s.start+s.count]
	}
	if s := aux.catches; s.count != 0 {
		scratch.Wasm.Catches = image.catches[s.start : s.start+s.count]
	}
	if s := aux.on; s.count != 0 {
		scratch.Wasm.On = image.catches[s.start : s.start+s.count]
	}
	if s := aux.inputs; s.count != 0 {
		scratch.Inputs = image.types[s.start : s.start+s.count]
	}
	if s := aux.outputs; s.count != 0 {
		scratch.Outputs = image.types[s.start : s.start+s.count]
	}
	return scratch
}
