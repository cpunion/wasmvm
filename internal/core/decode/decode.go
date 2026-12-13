// Package decode reads the complete Core 2.0 binary grammar. It checks encoding
// and resource bounds, not type correctness or runtime import compatibility.
package decode

import (
	"errors"
	"math"

	"github.com/cpunion/wasmvm/internal/binary"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

// Limits bounds input ownership and decoded structure. MaxNodes counts vector
// entries, instructions, and control frames in aggregate, not allocated bytes.
// Expanded locals are bounded separately without expanding local groups.
// Zero fields are literal zero limits; use DefaultLimits for normal decoding.
type Limits struct {
	MaxBytes     uint64
	MaxNodes     uint64
	MaxNameBytes uint32
	MaxNesting   uint32
	MaxLocals    uint32
}

func DefaultLimits() Limits { return Limits{32 << 20, 2 << 20, 1 << 20, 10000, 1 << 20} }

type decoder struct {
	r              binary.Reader
	limits         Limits
	features       wasm.Features
	nodes          uint64
	needsDataCount bool
	inCode         bool
	indexed        bool
	dropCustom     bool
	definition     *module.Module
}

var emptySegmentBytes = []byte{}

// Decode takes a snapshot of input. It returns no partial module on failure.
// Returned data/custom slices never alias the caller's bytes. A successful
// decode still requires complete semantic validation before use.
func Decode(input []byte, limits Limits) (*module.Module, error) {
	return DecodeWithFeatures(input, limits, 0)
}

// DecodeWithFeatures preserves the base grammar unless extensions are explicit.
func DecodeWithFeatures(input []byte, limits Limits, features wasm.Features) (result *module.Module, err error) {
	return decodeModule(input, limits, features, false)
}

// DecodeIndexedWithFeatures syntax-checks the entire binary with identical
// grammar and limit rules, but stores each function's validated raw instruction
// slice instead of retaining every decoded []module.Instr simultaneously, drops
// custom section payloads after validating their names/framing, and repacks
// data segments so the full binary buffer is released once lowering completes.
func DecodeIndexedWithFeatures(input []byte, limits Limits, features wasm.Features) (result *module.Module, err error) {
	return decodeModule(input, limits, features, true)
}

func decodeModule(input []byte, limits Limits, features wasm.Features, indexed bool) (result *module.Module, err error) {
	if features & ^wasm.SupportedFeatures != 0 {
		return nil, wasm.ErrUnsupported
	}
	defer func() {
		if failure := recover(); failure != nil {
			switch e := failure.(type) {
			case *wasm.Error:
				result, err = nil, e
			case *binary.Error:
				kind := wasm.ErrMalformed
				if errors.Is(e, binary.ErrLimit) {
					kind = wasm.ErrLimit
				}
				result, err = nil, &wasm.Error{Kind: kind, Offset: e.Offset, Detail: e.Reason.Error()}
			default:
				panic(failure)
			}
		}
	}()
	if uint64(len(input)) > limits.MaxBytes {
		return nil, &wasm.Error{Kind: wasm.ErrLimit, Detail: "module bytes"}
	}
	owned := append([]byte(nil), input...)
	d := decoder{r: binary.New(owned), limits: limits, features: features, indexed: indexed, dropCustom: indexed}
	m := d.module()
	if indexed {
		repackDataSegments(m, len(owned))
	}
	return m, nil
}

func repackDataSegments(m *module.Module, ownedLen int) {
	if len(m.Data) == 0 {
		return
	}
	total := 0
	for i := range m.Data {
		total += len(m.Data[i].Bytes)
	}
	if total == 0 {
		for i := range m.Data {
			m.Data[i].Bytes = emptySegmentBytes
		}
		return
	}
	if total >= ownedLen*3/4 {
		return
	}
	slab := make([]byte, total)
	at := 0
	for i := range m.Data {
		n := len(m.Data[i].Bytes)
		if n == 0 {
			m.Data[i].Bytes = emptySegmentBytes
			continue
		}
		copy(slab[at:at+n], m.Data[i].Bytes)
		m.Data[i].Bytes = slab[at : at+n : at+n]
		at += n
	}
}

// DecodeBodyStream streams each decoded instruction of f to visit without
// allocating a full []module.Instr slice when f is stored in f.RawBody.
// Returning a non-nil error from visit stops decoding immediately and returns
// that error.
func DecodeBodyStream(m *module.Module, f *module.Function, features wasm.Features, visit func(pc int, in module.Instr) error) (err error) {
	if len(f.Body) != 0 || len(f.RawBody) == 0 {
		for pc, in := range f.Body {
			if err := visit(pc, in); err != nil {
				return err
			}
		}
		return nil
	}
	defer func() {
		if failure := recover(); failure != nil {
			switch e := failure.(type) {
			case *wasm.Error:
				err = e
			case *binary.Error:
				kind := wasm.ErrMalformed
				if errors.Is(e, binary.ErrLimit) {
					kind = wasm.ErrLimit
				}
				err = &wasm.Error{Kind: kind, Offset: e.Offset, Detail: e.Reason.Error()}
			default:
				panic(failure)
			}
		}
	}()
	d := decoder{
		r: binary.NewAt(f.RawBody, f.RawOffset),
		limits: Limits{
			MaxNodes:   math.MaxUint64,
			MaxNesting: math.MaxUint32,
		},
		features:   features,
		inCode:     true,
		definition: m,
	}
	pc := 0
	_, err = d.scanExpr(func(in module.Instr) error {
		vErr := visit(pc, in)
		pc++
		return vErr
	})
	if err != nil {
		return err
	}
	check(d.r.Finish())
	return nil
}

func (d *decoder) module() *module.Module {
	base := d.r.Offset()
	header := d.bytes(8)
	if string(header[:4]) != "\x00asm" {
		d.failAt(base, "bad magic")
	}
	if string(header[4:]) != "\x01\x00\x00\x00" {
		d.failAt(base+4, "unknown binary version")
	}
	m := new(module.Module)
	d.definition = m
	last, codeCount := byte(0), uint32(0)
	for d.r.Remaining() != 0 {
		at := d.r.Offset()
		id := d.byte()
		if id > 13 || id == 13 && d.features&wasm.ExceptionHandling == 0 {
			d.failAt(at, "unknown section")
		}
		rank := id
		if id == 12 {
			rank = 10
		} else if id >= 10 {
			rank++
		}
		if id == 13 {
			rank = 6
		} else if rank >= 6 {
			rank++
		}
		if id != 0 {
			if rank <= last {
				d.failAt(at, "duplicate or out-of-order section")
			}
			last = rank
		}
		size := d.u32()
		sub := must(d.r.Sub(uint64(size)))
		parent := d.r
		d.r = sub
		switch id {
		case 0:
			d.charge(1)
			name := d.name()
			data := d.bytes(uint64(d.r.Remaining()))
			if !d.dropCustom {
				m.Custom = append(m.Custom, module.Custom{Name: name, Data: data})
			}
		case 1:
			d.typeSection(m)
		case 2:
			d.importSection(m)
		case 3:
			m.Functions = make([]module.Function, d.count())
			for i := range m.Functions {
				m.Functions[i].Type = d.u32()
			}
		case 4:
			m.Tables = make([]module.TableType, d.count())
			for i := range m.Tables {
				var init module.Expr
				m.Tables[i], init = d.tableDefinition()
				if init != nil {
					if m.TableInit == nil {
						m.TableInit = make([]module.Expr, len(m.Tables))
					}
					m.TableInit[i] = init
				}
			}
		case 5:
			m.Memories = make([]module.Limits, d.count())
			for i := range m.Memories {
				m.Memories[i] = d.bounds(true)
			}
		case 6:
			m.Globals = make([]module.Global, d.count())
			for i := range m.Globals {
				m.Globals[i] = module.Global{Type: d.globalType(), Init: d.expr()}
			}
		case 7:
			m.Exports = make([]module.Export, d.count())
			for i := range m.Exports {
				e := &m.Exports[i]
				e.Name, e.Kind = d.name(), d.byte()
				if e.Kind > 4 || e.Kind == 4 && d.features&wasm.ExceptionHandling == 0 {
					d.fail("unknown export kind")
				}
				e.Index = d.u32()
			}
		case 8:
			m.HasStart, m.Start = true, d.u32()
		case 9:
			m.Elements = make([]module.Element, d.count())
			for i := range m.Elements {
				m.Elements[i] = d.element()
			}
		case 10:
			codeCount = d.count()
			if uint64(codeCount) != uint64(len(m.Functions)) {
				d.fail("function/code count mismatch")
			}
			for i := range m.Functions {
				size := d.u32()
				body := must(d.r.Sub(uint64(size)))
				section := d.r
				d.r = body
				f := &m.Functions[i]
				f.Locals = make([]module.Local, d.count())
				var total uint64
				for j := range f.Locals {
					f.Locals[j] = module.Local{Count: d.u32(), Type: d.valueType()}
					total += uint64(f.Locals[j].Count)
					if total > math.MaxUint32 {
						d.fail("too many locals")
					}
				}
				if total > uint64(d.limits.MaxLocals) {
					d.limit("locals")
				}
				d.inCode = true
				f.LocalCount = uint32(total)
				if d.indexed {
					raw := d.r.PeekRemaining()
					off := d.r.Offset()
					f.BodyCount = d.skipExpr()
					f.RawBody = raw
					f.RawOffset = off
				} else {
					f.Body = d.expr()
				}
				d.inCode = false
				check(d.r.Finish())
				d.r = section
			}
		case 11:
			m.Data = make([]module.Data, d.count())
			for i := range m.Data {
				s := &m.Data[i]
				flag := d.u32()
				switch flag {
				case 0:
					s.Offset = d.expr()
				case 1:
					s.Mode = module.Passive
				case 2:
					s.Memory, s.Offset = d.u32(), d.expr()
				default:
					d.fail("unknown data segment flag")
				}
				s.Bytes = d.bytes(uint64(d.u32()))
			}
		case 13:
			m.Tags = make([]uint32, d.count())
			for i := range m.Tags {
				m.Tags[i] = d.tagType()
			}
		case 12:
			m.HasDataCount, m.DataCount = true, d.u32()
		}
		check(d.r.Finish())
		d.r = parent
	}
	if uint64(codeCount) != uint64(len(m.Functions)) {
		d.fail("function/code count mismatch")
	}
	if m.HasDataCount && uint64(m.DataCount) != uint64(len(m.Data)) {
		d.fail("data count mismatch")
	}
	if d.needsDataCount && !m.HasDataCount {
		d.fail("data count section required")
	}
	return m
}

func must[T any](v T, err error) T { check(err); return v }
func check(err error) {
	if err != nil {
		panic(err)
	}
}
func (d *decoder) failAt(at uint64, detail string) {
	panic(&wasm.Error{Kind: wasm.ErrMalformed, Offset: at, Detail: detail})
}
func (d *decoder) fail(detail string) { d.failAt(d.r.Offset(), detail) }
func (d *decoder) limit(detail string) {
	panic(&wasm.Error{Kind: wasm.ErrLimit, Offset: d.r.Offset(), Detail: detail})
}
func (d *decoder) byte() byte            { return must(d.r.Byte()) }
func (d *decoder) u32() uint32           { return must(d.r.U32()) }
func (d *decoder) bytes(n uint64) []byte { return must(d.r.Bytes(n)) }
func (d *decoder) name() string          { return must(d.r.Name(d.limits.MaxNameBytes)) }
func (d *decoder) expect(b byte) {
	at := d.r.Offset()
	if d.byte() != b {
		d.failAt(at, "unexpected reserved byte")
	}
}
func (d *decoder) charge(n uint64) {
	if n > d.limits.MaxNodes-d.nodes {
		d.limit("decoded nodes")
	}
	d.nodes += n
}
func (d *decoder) count() uint32 {
	n := d.u32()
	// Every vector element consumes at least one input byte. Reject impossible
	// claims before allocating, even if a caller selected a very large quota.
	if uint64(n) > uint64(d.r.Remaining()) {
		d.fail("vector exceeds remaining input")
	}
	d.charge(uint64(n))
	return n
}
func (d *decoder) valueType() wasm.ValueType {
	at := d.r.Offset()
	b := d.byte()
	if (b == 0x63 || b == 0x64) && d.features&(wasm.FunctionReferences|wasm.GC|wasm.ExceptionHandling) != 0 {
		return d.heapReference(b == 0x63)
	}
	t := wasm.ValueType(b)
	if !t.Valid() || !d.referenceEnabled(t) {
		d.failAt(at, "unknown value type")
	}
	return t
}
func (d *decoder) refType() wasm.ValueType {
	at := d.r.Offset()
	t := d.valueType()
	if !t.IsReference() {
		d.failAt(at, "reference type required")
	}
	return t
}

func (d *decoder) heapReference(nullable bool) wasm.ValueType {
	h := must(d.r.S33())
	var t wasm.ValueType
	switch h {
	case -24, -11:
		if d.features&wasm.StackSwitching == 0 {
			d.fail("continuation references are disabled")
		}
		t = wasm.ValueType(byte(int8(h)) & 0x7f)
	case -30:
		if d.features&wasm.CustomDescriptors == 0 {
			d.fail("exact references are disabled")
		}
		return d.definition.Reference(d.u32(), nullable).WithExact(true)
	case -16:
		t = wasm.FuncRef
	case -17:
		t = wasm.ExternRef
	case -23, -12:
		if d.features&wasm.ExceptionHandling == 0 {
			d.fail("exception references are disabled")
		}
		t = wasm.ValueType(byte(int8(h)) & 0x7f)
	case -18, -19, -20, -21, -22, -15, -14, -13:
		if d.features&wasm.GC == 0 {
			d.fail("GC heap types are disabled")
		}
		t = wasm.ValueType(byte(int8(h)) & 0x7f)
	default:
		if h < 0 || d.features&(wasm.FunctionReferences|wasm.GC) == 0 {
			d.fail("unknown heap type")
		}
		return d.definition.Reference(uint32(h), nullable)
	}
	if !nullable {
		t = t.NonNull()
	}
	return t
}
func (d *decoder) types() []wasm.ValueType {
	ts := make([]wasm.ValueType, d.count())
	for i := range ts {
		ts[i] = d.valueType()
	}
	return ts
}
func (d *decoder) indexes() []uint32 {
	xs := make([]uint32, d.count())
	for i := range xs {
		xs[i] = d.u32()
	}
	return xs
}
func (d *decoder) bounds(sharedAllowed bool) module.Limits {
	flag := d.byte()
	wide := flag&4 != 0 && d.features&wasm.Memory64 != 0
	shared := flag&2 != 0 && sharedAllowed && d.features&wasm.Threads != 0
	custom := flag&8 != 0 && sharedAllowed && d.features&wasm.CustomPageSizes != 0
	if flag&^byte(15) != 0 || flag&8 != 0 && !custom || flag&4 != 0 && !wide || flag&2 != 0 && !shared {
		d.fail("unknown limits flag")
	}
	read := func() uint64 { return uint64(d.u32()) }
	if wide || custom || d.features&wasm.Core3Rules != 0 {
		read = func() uint64 { return must(d.r.U64()) }
	}
	l := module.Limits{Min: read(), HasMax: flag&1 != 0, Index64: wide, Shared: shared}
	if l.HasMax {
		l.Max = read()
	}
	if custom {
		exponent := d.u32()
		if exponent >= 64 {
			d.fail("memory page-size exponent is too large")
		}
		l.PageSize = uint64(1) << exponent
	}
	return l
}
func (d *decoder) table() module.TableType {
	return module.TableType{Element: d.refType(), Limits: d.bounds(false)}
}

func (d *decoder) tableDefinition() (module.TableType, module.Expr) {
	saved := d.r
	if d.features&(wasm.FunctionReferences|wasm.GC) != 0 && d.byte() == 0x40 {
		d.expect(0)
		t := d.table()
		return t, d.expr()
	}
	d.r = saved
	return d.table(), nil
}
func (d *decoder) globalType() module.GlobalType {
	t := d.valueType()
	mut := d.byte()
	if mut > 1 {
		d.fail("unknown mutability")
	}
	return module.GlobalType{Value: t, Mutable: mut == 1}
}
func (d *decoder) element() module.Element {
	flag := d.u32()
	if flag > 7 {
		d.fail("unknown element segment flag")
	}
	s := module.Element{Type: wasm.FuncRef}
	if flag&1 == 0 {
		if flag&2 != 0 {
			s.Table = d.u32()
		}
		s.Offset = d.expr()
	} else if flag&2 == 0 {
		s.Mode = module.Passive
	} else {
		s.Mode = module.Declarative
	}
	if flag&4 == 0 {
		if flag != 0 {
			d.expect(0)
		}
		s.Functions = d.indexes()
		if d.features&(wasm.FunctionReferences|wasm.GC) != 0 {
			s.Type = wasm.FuncRef.NonNull()
		}
	} else {
		if flag != 4 {
			s.Type = d.refType()
		}
		s.Expressions = make([]module.Expr, d.count())
		for i := range s.Expressions {
			s.Expressions[i] = d.expr()
		}
	}
	return s
}

func (d *decoder) referenceEnabled(t wasm.ValueType) bool {
	return (!t.IsGCReference() || d.features&wasm.GC != 0) && (!t.IsExceptionReference() || d.features&wasm.ExceptionHandling != 0)
}
func (d *decoder) tagType() uint32 {
	if d.features&wasm.ExceptionHandling == 0 {
		d.fail("tags are disabled")
	}
	d.expect(0)
	return d.u32()
}
