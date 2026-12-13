// Package opt implements bounded, deterministic mid-end SSA optimizations
// over verified ir.Function graphs for unmetered native compilation.
// Canonical IR for interpreter and metered execution is never mutated.
package opt

import (
	"errors"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/core/decode"
	"github.com/cpunion/wasmvm/internal/core/module"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

var errFoundStackSwitching = errors.New("found stack switching")

// Limits bounds optimizer work, inlining growth, and cross-block hoisting.
type Limits struct {
	MaxWork                  uint64
	MaxInlineNodes           uint64
	MaxInlineCalleeOps       int
	MaxInlineSingleCallerOps int
	MaxInlineCallerOps       int
	MaxInlineDepth           int
	MaxLICMHoisted           int
	MaxCrossBlockGVN         int
}

func DefaultLimits() Limits {
	return Limits{
		MaxWork:                  4 << 20,
		MaxInlineNodes:           128 << 10,
		MaxInlineCalleeOps:       48,
		MaxInlineSingleCallerOps: 128,
		MaxInlineCallerOps:       1024,
		MaxInlineDepth:           4,
		MaxLICMHoisted:           8,
		MaxCrossBlockGVN:         0,
	}
}

// ModuleInfo provides read-only module context required by intra-procedural
// and inter-procedural passes without coupling opt to validate.Module.
type ModuleInfo struct {
	ImportedFunctions uint32
	ImportedGlobals   uint32
	Globals           []module.GlobalType
}

type budget struct {
	remaining uint64
}

func (b *budget) charge(n uint64) bool {
	if n > b.remaining {
		b.remaining = 0
		return false
	}
	b.remaining -= n
	return true
}

// HasStackSwitching reports whether f contains stack-switching instructions
// or continuation prompts. Such functions stay on the canonical IR view so
// captured continuations never cross unmetered/metered boundaries.
func HasStackSwitching(f *ir.Function) bool {
	if f == nil {
		return false
	}
	if len(f.Prompts) != 0 {
		return true
	}
	for i := range f.Sources {
		op := f.Sources[i].Wasm.Op
		if op >= 0xe0 && op <= 0xe6 {
			return true
		}
	}
	return false
}

// ModuleHasStackSwitching reports whether any function body in def uses
// stack-switching opcodes (0xe0..0xe6).
func ModuleHasStackSwitching(def *module.Module) bool {
	return ModuleHasStackSwitchingWithFeatures(def, wasm.StackSwitching)
}

// ModuleHasStackSwitchingWithFeatures skips scanning when StackSwitching is
// disabled and streams RawBody functions with zero []module.Instr allocation.
func ModuleHasStackSwitchingWithFeatures(def *module.Module, features wasm.Features) bool {
	if def == nil || features&wasm.StackSwitching == 0 {
		return false
	}
	for i := range def.Functions {
		f := &def.Functions[i]
		if len(f.Body) != 0 || len(f.RawBody) == 0 {
			for _, in := range f.Body {
				if in.Op >= 0xe0 && in.Op <= 0xe6 {
					return true
				}
			}
			continue
		}
		err := decode.DecodeBodyStream(def, f, features, func(_ int, in module.Instr) error {
			if in.Op >= 0xe0 && in.Op <= 0xe6 {
				return errFoundStackSwitching
			}
			return nil
		})
		if err != nil {
			return true
		}
	}
	return false
}

// CloneFunction creates an independent deep copy of f safe for in-place
// optimization without mutating the canonical IR.
func CloneFunction(f *ir.Function) *ir.Function {
	if f == nil {
		return nil
	}
	out := &ir.Function{
		Signature:     f.Signature,
		Locals:        append([]wasm.ValueType(nil), f.Locals...),
		Values:        append([]wasm.ValueType(nil), f.Values...),
		Sources:       append([]ir.Source(nil), f.Sources...),
		Blocks:        make([]ir.Block, len(f.Blocks)),
		TypeLabels:    f.TypeLabels,
		TypeHierarchy: f.TypeHierarchy,
	}
	for bi, b := range f.Blocks {
		cb := ir.Block{
			Handler: b.Handler,
			Params:  append([]ir.Value(nil), b.Params...),
			Ops:     make([]ir.Operation, len(b.Ops)),
			Term: ir.Terminator{
				Kind:   b.Term.Kind,
				Source: b.Term.Source,
				Args:   append([]ir.Value(nil), b.Term.Args...),
				Edges:  make([]ir.Edge, len(b.Term.Edges)),
			},
		}
		for oi, op := range b.Ops {
			cb.Ops[oi] = ir.Operation{
				Source:  op.Source,
				Args:    append([]ir.Value(nil), op.Args...),
				Results: append([]ir.Value(nil), op.Results...),
			}
		}
		for ei, e := range b.Term.Edges {
			cb.Term.Edges[ei] = ir.Edge{
				Target: e.Target,
				Args:   append([]ir.Value(nil), e.Args...),
			}
		}
		out.Blocks[bi] = cb
	}
	if len(f.Handlers) != 0 {
		out.Handlers = make([]ir.Handler, len(f.Handlers))
		for hi, h := range f.Handlers {
			ch := ir.Handler{
				Parent:  h.Parent,
				Catches: make([]ir.Catch, len(h.Catches)),
			}
			copy(ch.Catches, h.Catches)
			out.Handlers[hi] = ch
		}
	}
	if len(f.Prompts) != 0 {
		out.Prompts = make(map[uint32][]ir.Catch, len(f.Prompts))
		for k, cs := range f.Prompts {
			out.Prompts[k] = append([]ir.Catch(nil), cs...)
		}
	}
	return out
}

// OptimizeIntra runs intra-procedural SSA optimizations (CFG simplification,
// dominator-tree GVN/local forwarding/constant folding/algebraic simplification,
// loop-invariant code motion, and dead-code/dead-store elimination) in place on f.
// It returns true if f was modified. The resulting IR always satisfies ir.Verify.
func OptimizeIntra(f *ir.Function, info ModuleInfo, limits Limits) bool {
	if f == nil || len(f.Blocks) == 0 || HasStackSwitching(f) {
		return false
	}
	b := budget{remaining: limits.MaxWork}
	if b.remaining == 0 {
		return false
	}
	changed := false
	for round := 0; round < 2 && b.remaining > 0; round++ {
		cfgChanged := simplifyCFG(f, &b)
		var dom *domTree
		if b.remaining > 0 {
			var ok bool
			dom, ok = buildDomTree(f, &b)
			if !ok {
				if cfgChanged {
					changed = true
				}
				break
			}
		}
		gvnChanged := b.remaining > 0 && gvnAndSimplify(f, dom, info, limits, &b)
		licmChanged := b.remaining > 0 && licm(f, dom, info, limits, &b)
		dceChanged := b.remaining > 0 && dce(f, &b)
		if !cfgChanged && !gvnChanged && !licmChanged && !dceChanged {
			break
		}
		changed = true
		if !cfgChanged && !licmChanged && !gvnChanged {
			break
		}
	}
	if changed {
		if b.remaining > 0 {
			simplifyCFG(f, &b)
		}
		compactFunction(f)
	}
	return changed
}

func addSource(f *ir.Function, src ir.Source) uint32 {
	src.Effects = ir.EffectsOf(src.Wasm.Op)
	idx := uint32(len(f.Sources))
	f.Sources = append(f.Sources, src)
	return idx
}

func newValue(f *ir.Function, typ wasm.ValueType) ir.Value {
	v := ir.Value(len(f.Values))
	f.Values = append(f.Values, typ)
	return v
}

func replaceValues(f *ir.Function, repl []ir.Value) {
	resolve := func(v ir.Value) ir.Value {
		cur := v
		for int(cur) < len(repl) && repl[cur] != cur {
			cur = repl[cur]
		}
		// Path compression
		for int(v) < len(repl) && repl[v] != cur {
			next := repl[v]
			repl[v] = cur
			v = next
		}
		return cur
	}
	for bi := range f.Blocks {
		blk := &f.Blocks[bi]
		for oi := range blk.Ops {
			args := blk.Ops[oi].Args
			for ai := range args {
				args[ai] = resolve(args[ai])
			}
		}
		for ai := range blk.Term.Args {
			blk.Term.Args[ai] = resolve(blk.Term.Args[ai])
		}
		for ei := range blk.Term.Edges {
			args := blk.Term.Edges[ei].Args
			for ai := range args {
				args[ai] = resolve(args[ai])
			}
		}
	}
}
