package codegen

import (
	"math"

	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/nativeabi"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
	"github.com/cpunion/wasmvm/pkg/wasm"
)

type directTrapStub struct {
	label  int
	code   wasm.TrapCode
	source uint64
}

type directEmitter struct {
	a                      *assembler
	fe                     functionEmitter
	f                      *ir.Function
	plan                   *directIRPlan
	config                 Config
	arch                   string
	blocks                 []int // label per BlockID
	start                  int
	exit                   int
	bad                    int
	poll                   int
	overflow               int // GrowStack (frames)
	slotOvf                int // GrowStack (slots)
	guardTrap              int
	directEntry            int
	linkedEntry            int
	traps                  []directTrapStub
	guardSites             []guardTrapSite
	directRelocs           []linkedRelocation
	dispatchRelocs         []int
	guardPending           bool
	guardSource            uint64
	hasPrecheckedLeafCalls bool
	maxLeafInlineSlots     uint32
}

// CompileDirectIR compiles a verified typed SSA ir.Function directly to native
// machine code for arch ("arm64" or "amd64"), bypassing slots.Function lowering
// and valueFlow SSA reconstruction. The caller must ensure CanCompileDirectIR
// holds (CompileDirectIR re-checks fail-closed).
func CompileDirectIR(arch string, f *ir.Function, limits Limits, config Config) (*CompiledFunction, error) {
	return compileDirectIR(arch, f, limits, config, nil)
}

// CompileDirectIR reuses Compiler's pooled assembler scratch buffers.
func (c *Compiler) CompileDirectIR(arch string, f *ir.Function, limits Limits, config Config) (*CompiledFunction, error) {
	return compileDirectIR(arch, f, limits, config, c)
}

func compileDirectIR(arch string, f *ir.Function, limits Limits, config Config, scratch *Compiler) (out *CompiledFunction, err error) {
	defer func() {
		if p := recover(); p != nil {
			if e, ok := p.(*wasm.Error); ok {
				out = nil
				err = e
			} else {
				panic(p)
			}
		}
	}()
	if !CanCompileDirectIR(arch, f, config) {
		return nil, wasm.ErrUnsupported
	}
	overhead, err := nativeabi.Overhead(arch)
	if err != nil {
		return nil, err
	}
	if overhead > limits.MaxCodeBytes {
		return nil, wasm.ErrLimit
	}
	plan := buildDirectIRPlan(arch, f, config)
	directIRCheckStackBytes(plan.totalStack)

	a := assembler{
		arch:            arch,
		bounded:         true,
		limit:           limits.MaxCodeBytes - overhead,
		longBranches:    true,
		compactBranches: arch == "arm64",
		peephole:        arch == "arm64",
		align32:         arch == "arm64",
	}
	if scratch != nil {
		a.code = scratch.code[:0]
		a.labels = scratch.labels[:0]
		a.labels = append(a.labels, 0)
		a.fixups = scratch.fixups[:0]
		a.tables = scratch.tables[:0]
		a.addresses = scratch.addresses[:0]
		a.conditionalBranches = scratch.conditionalBranches[:0]
		a.layoutBlocks = scratch.layoutBlocks[:0]
		a.dataPositions = scratch.dataPositions[:0]
		a.nonBranchLabels = scratch.nonBranchLabels[:0]
		a.loopLabels = scratch.loopLabels[:0]
		a.alignBuf = scratch.alignBuf[:0]
		a.peepholeBarriers = scratch.peepholeBarriers[:0]
		a.peepholeTraps = scratch.peepholeTraps[:0]
		a.nonBranch = scratch.nonBranch[:0]
		defer func() {
			clear(a.labels)
			scratch.code = retainScratch(a.code, maxRetainedCodeBytes)
			scratch.alignBuf = retainScratch(a.alignBuf, maxRetainedCodeBytes)
			scratch.labels = retainScratch(a.labels, maxRetainedLabels)
			scratch.fixups = retainScratch(a.fixups, maxRetainedRelocations)
			scratch.tables = retainScratch(a.tables, maxRetainedRelocations)
			scratch.addresses = retainScratch(a.addresses, maxRetainedRelocations)
			scratch.conditionalBranches = retainScratch(a.conditionalBranches, maxRetainedRelocations)
			scratch.layoutBlocks = retainScratch(a.layoutBlocks, maxRetainedRelocations)
			scratch.dataPositions = retainScratch(a.dataPositions, maxRetainedRelocations)
			scratch.nonBranchLabels = retainScratch(a.nonBranchLabels, maxRetainedRelocations)
			scratch.loopLabels = retainScratch(a.loopLabels, maxRetainedRelocations)
			scratch.peepholeBarriers = retainScratch(a.peepholeBarriers, maxRetainedLabels)
			scratch.peepholeTraps = retainScratch(a.peepholeTraps, maxRetainedLabels)
			scratch.nonBranch = retainScratch(a.nonBranch, maxRetainedLabels)
		}()
	} else {
		a.labels = make([]int, 1, len(f.Blocks)*2+16)
	}

	d := directEmitter{
		a:      &a,
		f:      f,
		plan:   plan,
		config: config,
		arch:   arch,
		blocks: make([]int, len(f.Blocks)),
	}
	d.fe = functionEmitter{
		a:                &a,
		config:           config,
		unmetered:        true,
		frameRegisters:   config.NativeFrameRegisters,
		nativeFunction:   config.NativeFunction,
		guardedMemory:    plan.guardedMemory,
		usesMemory:       plan.usesMemory,
		usesMemoryLength: plan.usesMemoryLength,
		pinMemoryBase:    config.PinMemoryBase && arch == "arm64",
		memoryMinimum:    uint64(config.MemoryMinimumPages) * 65536,
		x86Features:      config.X86Features,
		arm64Features:    config.ARM64Features,
	}
	d.start = a.label()
	d.exit = a.label()
	d.bad = a.label()
	d.poll = a.label()
	d.overflow = a.label()
	d.slotOvf = a.label()
	d.directEntry = a.label()
	d.linkedEntry = a.label()
	d.fe.exit, d.fe.bad = d.exit, d.bad
	for i := range d.blocks {
		d.blocks[i] = a.label()
	}

	// Emit Ordinary C-ABI entry, LinkedEntry adapter, and DirectCallEntry.
	d.emitEntries()

	// Emit all reachable SSA blocks in RPO order.
	for ri, blkID := range plan.rpo {
		nextBlk := ir.BlockID(^uint32(0))
		if ri+1 < len(plan.rpo) {
			nextBlk = plan.rpo[ri+1]
		}
		d.emitBlock(blkID, nextBlk)
	}

	// Emit cold trap, guard-trap, poll, overflow, and bad-state stubs.
	d.emitColdExits()
	a.mark(d.exit)

	body, err := a.finish()
	if err != nil {
		return nil, err
	}
	entry, err := nativeabi.Wrap(arch, body, limits.MaxCodeBytes)
	if err != nil {
		return nil, err
	}

	directPos, _ := a.labelAt(d.directEntry)
	linkedPos, _ := a.labelAt(d.linkedEntry)

	usesRuntimeData := plan.usesGlobals || plan.usesIndirect || config.LinkedCallees != nil
	out = &CompiledFunction{
		Entry:                   entry,
		LinkedEntry:             entry.BodyOffset + uint32(linkedPos),
		DirectIR:                true,
		DirectCallEntry:         entry.BodyOffset + uint32(directPos),
		HasDirectCall:           true,
		DirectIRHasCalls:        plan.hasCalls,
		DirectIRHasLeafCalls:    d.hasPrecheckedLeafCalls,
		DirectIRLeafInlineSlots: d.maxLeafInlineSlots,
		DirectIRStackBytes:      plan.totalStack,
		UsesMemory:              plan.usesMemory,
		UsesRuntimeData:         usesRuntimeData,
		GlobalIndices:           plan.globalIndices,
	}
	// Expose FastLeafEntry for pure integer leaves so slots callers can call
	// Direct-IR leaves directly through linkedFastLeafCall / linkedFastLeafIndirect!
	if !plan.hasCalls && !plan.hasTailCall && DirectIRFastLeafCompatible(arch, f.Signature) {
		out.HasFastLeaf = true
		out.FastLeafEntry = out.DirectCallEntry
	}
	for _, r := range d.directRelocs {
		pos, _ := a.labelAt(r.label)
		out.DirectCallRelocations = append(out.DirectCallRelocations, CallRelocation{
			Offset:   entry.BodyOffset + uint32(pos),
			Function: r.target,
		})
	}
	for _, label := range d.dispatchRelocs {
		pos, _ := a.labelAt(label)
		out.DirectDispatchRelocations = append(out.DirectDispatchRelocations, entry.BodyOffset+uint32(pos))
	}
	if len(d.guardSites) != 0 {
		out.TrapSites = make([]nativeabi.TrapSite, 0, len(d.guardSites))
		for _, site := range d.guardSites {
			pcPos, _ := a.labelAt(site.pcLabel)
			hPos, _ := a.labelAt(site.handlerLabel)
			out.TrapSites = append(out.TrapSites, nativeabi.TrapSite{
				PCOffset:      entry.BodyOffset + uint32(pcPos),
				HandlerOffset: entry.BodyOffset + uint32(hPos),
				Source:        site.source,
			})
		}
	}
	return out, nil
}

func (d *directEmitter) trapStub(code wasm.TrapCode, source uint64) int {
	for _, t := range d.traps {
		if t.code == code && t.source == source {
			return t.label
		}
	}
	l := d.a.label()
	d.traps = append(d.traps, directTrapStub{label: l, code: code, source: source})
	return l
}

func (d *directEmitter) beginGuard(source uint64) {
	d.guardPending = true
	d.guardSource = source
}

func (d *directEmitter) markGuard() {
	if !d.guardPending {
		return
	}
	d.guardPending = false
	pcLabel := d.a.label()
	d.a.markNonBranch(pcLabel)
	if d.guardTrap == 0 {
		d.guardTrap = d.a.label() + 1
	}
	d.guardSites = append(d.guardSites, guardTrapSite{
		pcLabel:      pcLabel,
		handlerLabel: d.guardTrap - 1,
		source:       d.guardSource,
	})
}

func (d *directEmitter) finishGuard() {
	if d.guardPending {
		panic("codegen: direct IR guarded memory trap site not marked")
	}
}

func (d *directEmitter) canonicalReturnInfo() (retPC uint32, retSlots []slots.Slot) {
	retPC = d.config.DirectIRReturnPC
	if len(d.config.DirectIRReturnSlots) == len(d.f.Signature.Results) {
		return retPC, d.config.DirectIRReturnSlots
	}
	retSlots = make([]slots.Slot, len(d.f.Signature.Results))
	for i := range retSlots {
		retSlots[i] = slots.Slot(i)
	}
	return retPC, retSlots
}

func (d *directEmitter) frameArenaMinBytes() uint64 {
	n := uint64(max(len(d.f.Signature.Params), len(d.f.Signature.Results)))
	if uint64(d.config.DirectIRCanonicalSlots) > n {
		n = uint64(d.config.DirectIRCanonicalSlots)
	}
	for _, s := range d.config.DirectIRReturnSlots {
		if uint64(s)+1 > n {
			n = uint64(s) + 1
		}
	}
	return n * 16
}

func (d *directEmitter) emitEntries() {
	if d.arch == "arm64" {
		d.emitEntriesARM64()
	} else {
		d.emitEntriesAMD64()
	}
}

func (d *directEmitter) emitBlock(blkID, nextBlk ir.BlockID) {
	bi := int(blkID)
	blk := &d.f.Blocks[bi]
	if d.plan.isLoopHeader[bi] && d.arch == "arm64" {
		d.a.markLoopHeader(d.blocks[bi])
	} else {
		d.a.mark(d.blocks[bi])
	}
	if d.plan.isLoopHeader[bi] || (bi == 0 && (d.plan.hasCalls || d.plan.hasTailCall)) {
		d.emitStickyPoll()
	}

	limit := len(blk.Ops)
	if d.plan.fusedIfCond[bi] {
		limit--
	}
	for oi := 0; oi < limit; oi++ {
		if oi > 0 && oi%256 == 0 {
			d.emitStickyPoll()
		}
		op := blk.Ops[oi]
		if len(op.Results) == 1 && d.plan.foldedOp[op.Results[0]] {
			continue
		}
		d.emitOp(bi, oi, op)
	}
	d.emitTerminator(bi, blk.Term, nextBlk)
}

func (d *directEmitter) emitOp(bi, oi int, op ir.Operation) {
	src := &d.f.Sources[op.Source]
	w := src.Wasm
	code := w.Op
	switch {
	case code == 0x01 || code == 0x1a: // nop, drop
		return
	case code == 0x20: // local.get
		dst := d.plan.locs[op.Results[0]]
		if dst.kind == locNone {
			return
		}
		if bi == 0 && !d.plan.hasLocalFallback && int(w.A) < len(d.plan.paramRegs) {
			// Already moved into dst at DirectCallEntry prologue!
			return
		}
		d.emitLocalLoad(w.A, dst)
	case code == 0x21: // local.set (fallback only if unpromoted)
		d.emitLocalStore(w.A, d.valLocation(op.Args[0]))
	case code == 0x22: // local.tee (fallback only if unpromoted)
		srcLoc := d.valLocation(op.Args[0])
		d.emitLocalStore(w.A, srcLoc)
		if len(op.Results) == 1 && d.plan.locs[op.Results[0]].kind != locNone {
			d.copyLoc(d.plan.locs[op.Results[0]], srcLoc)
		}
	case code == 0x41 || code == 0x42: // i32.const / i64.const
		dst := d.plan.locs[op.Results[0]]
		if dst.kind == locNone || dst.kind == locConst {
			return
		}
		bits := w.Bits
		if code == 0x41 {
			bits = uint64(uint32(bits))
		}
		d.emitIntConst(dst, bits, code == 0x42)
	case code == 0x43 || code == 0x44: // f32.const / f64.const
		dst := d.plan.locs[op.Results[0]]
		if dst.kind == locNone {
			return
		}
		d.emitFloatConst(dst, w.Bits, code == 0x44)
	case code == 0x1b || code == 0x1c: // select
		d.emitSelect(bi, oi, op)
	case code == 0x23 || code == 0x24: // global.get / global.set
		d.emitGlobal(code, w.A, op)
	case code >= 0x28 && code <= 0x3e: // scalar load / store
		d.emitMemory(bi, oi, code, w.MemoryOffset(), w.Offset, op)
	case code == 0x3f: // memory.size
		d.emitMemorySize(op.Results[0])
	case code == 0x10: // direct call
		d.emitDirectCall(w.A, op, false)
	case code == 0x11: // indirect call
		d.emitIndirectCall(w.A, w.Offset, op)
	case isInteger(code):
		d.emitIntegerOp(bi, oi, code, w.Offset, op)
	case isFloat(code):
		d.emitFloatOp(code, op)
	case isConversion(code):
		d.emitConversionOp(code, w.Offset, op)
	default:
		panic("codegen: unexpected direct IR opcode")
	}
}

func (d *directEmitter) valLocation(v ir.Value) valLoc {
	loc := d.plan.locs[v]
	if loc.kind == locNone && d.plan.isConst[v] {
		return valLoc{kind: locConst, isWide: d.f.Values[v] == wasm.I64, constVal: d.plan.constVal[v]}
	}
	return loc
}

func (d *directEmitter) emitEdge(edge ir.Edge, nextBlk ir.BlockID) {
	target := edge.Target
	params := d.f.Blocks[target].Params
	if len(params) != 0 && len(edge.Args) == len(params) {
		var dsts, srcs []valLoc
		for i, param := range params {
			dst := d.plan.locs[param]
			if dst.kind == locNone {
				continue
			}
			src := d.valLocation(edge.Args[i])
			if dst.sameStorage(src) {
				continue
			}
			dsts = append(dsts, dst)
			srcs = append(srcs, src)
		}
		if len(dsts) != 0 {
			d.emitParallelLocMoves(dsts, srcs)
		}
	}
	if target != nextBlk {
		d.a.branch(d.blocks[target], false, 0)
	}
}

func (d *directEmitter) edgeHasMoves(edge ir.Edge) bool {
	params := d.f.Blocks[edge.Target].Params
	for i, param := range params {
		dst := d.plan.locs[param]
		if dst.kind == locNone {
			continue
		}
		if i < len(edge.Args) && !dst.sameStorage(d.valLocation(edge.Args[i])) {
			return true
		}
	}
	return false
}

func (d *directEmitter) emitTerminator(bi int, term ir.Terminator, nextBlk ir.BlockID) {
	switch term.Kind {
	case ir.Jump:
		d.emitEdge(term.Edges[0], nextBlk)
	case ir.Trap:
		off := d.f.Sources[term.Source].Wasm.Offset
		d.a.branch(d.trapStub(wasm.TrapUnreachable, off), false, 0)
	case ir.Return:
		d.emitReturn(term.Args)
	case ir.TailCall:
		w := d.f.Sources[term.Source].Wasm
		d.emitDirectCall(w.A, ir.Operation{Source: term.Source, Args: term.Args}, true)
	case ir.If:
		yes, no := term.Edges[0], term.Edges[1]
		yesMoves := d.edgeHasMoves(yes)
		noMoves := d.edgeHasMoves(no)
		if !yesMoves && (no.Target == nextBlk || noMoves || yes.Target != nextBlk) {
			d.emitIfBranch(bi, term.Args[0], d.blocks[yes.Target], true)
			d.emitEdge(no, nextBlk)
		} else if !noMoves {
			d.emitIfBranch(bi, term.Args[0], d.blocks[no.Target], false)
			d.emitEdge(yes, nextBlk)
		} else {
			other := d.a.label()
			d.emitIfBranch(bi, term.Args[0], other, false)
			d.emitEdge(yes, ir.BlockID(^uint32(0)))
			d.a.mark(other)
			d.emitEdge(no, nextBlk)
		}
	case ir.Table:
		edges := term.Edges
		targets := make([]int, len(edges))
		direct := make([]bool, len(edges))
		for i, edge := range edges {
			if !d.edgeHasMoves(edge) {
				targets[i] = d.blocks[edge.Target]
				direct[i] = true
			} else {
				targets[i] = d.a.label()
			}
		}
		d.emitTableDispatch(term.Args[0], targets)
		for i, l := range targets {
			if direct[i] {
				continue
			}
			d.a.mark(l)
			d.emitEdge(edges[i], ir.BlockID(^uint32(0)))
		}
	default:
		panic("codegen: unsupported direct IR terminator")
	}
}

// emitParallelLocMoves executes dsts[i] <- srcs[i] simultaneously across both
// registers and stack spill slots using cycle-safe scratch registers disjoint
// from copyLoc's own scratch.
func (d *directEmitter) emitParallelLocMoves(dsts, srcs []valLoc) {
	// Separate integer and float moves cleanly so each bank uses its own
	// cycle-breaker scratch (x10 / v1 on arm64; rcx / xmm1 on amd64).
	d.emitParallelBankMoves(dsts, srcs, false)
	d.emitParallelBankMoves(dsts, srcs, true)
}

func (d *directEmitter) emitParallelBankMoves(allDsts, allSrcs []valLoc, isFloat bool) {
	var dsts, srcs []valLoc
	for i := range allDsts {
		if allDsts[i].isFloat != isFloat || allDsts[i].sameStorage(allSrcs[i]) {
			continue
		}
		dsts = append(dsts, allDsts[i])
		srcs = append(srcs, allSrcs[i])
	}
	n := len(dsts)
	if n == 0 {
		return
	}
	var cycleScratch valLoc
	if d.arch == "arm64" {
		if isFloat {
			cycleScratch = valLoc{kind: locReg, isFloat: true, isWide: true, reg: 1}
		} else {
			cycleScratch = valLoc{kind: locReg, isWide: true, reg: 10}
		}
	} else {
		if isFloat {
			cycleScratch = valLoc{kind: locReg, isFloat: true, isWide: true, reg: 1}
		} else {
			// Pick the first scratch register among rcx(1), rdx(2), rax(0) not
			// referenced by any move endpoint. On CFG edges rcx(1) is free;
			// on call/prologue/return moves rax(0) is always free.
			chosen := byte(0)
			for _, cand := range [...]byte{1, 2, 0} {
				used := false
				for i := range dsts {
					if (dsts[i].kind == locReg && dsts[i].reg == cand) ||
						(srcs[i].kind == locReg && srcs[i].reg == cand) {
						used = true
						break
					}
				}
				if !used {
					chosen = cand
					break
				}
			}
			cycleScratch = valLoc{kind: locReg, isWide: true, reg: chosen}
		}
	}
	for n > 0 {
		moved := false
		for i := 0; i < n; i++ {
			blocked := false
			for j := 0; j < n; j++ {
				if j != i && srcs[j].sameStorage(dsts[i]) {
					blocked = true
					break
				}
			}
			if !blocked {
				d.copyLoc(dsts[i], srcs[i])
				n--
				dsts[i], srcs[i] = dsts[n], srcs[n]
				moved = true
				break
			}
		}
		if !moved {
			cycleDst := dsts[0]
			tmp := cycleScratch
			tmp.isWide = cycleDst.isWide
			d.copyLoc(tmp, cycleDst)
			for j := 0; j < n; j++ {
				if srcs[j].sameStorage(cycleDst) {
					srcs[j] = tmp
				}
			}
		}
	}
}

func (d *directEmitter) emitReturn(args []ir.Value) {
	d.emitFlushPinnedGlobals()
	intRets := directIRIntRetRegs(d.arch)
	fpRets := directIRFPRetRegs(d.arch)
	var dsts, srcs []valLoc
	iR, fR := 0, 0
	for i, arg := range args {
		typ := d.f.Signature.Results[i]
		src := d.valLocation(arg)
		var dst valLoc
		if typ == wasm.F32 || typ == wasm.F64 {
			dst = valLoc{kind: locReg, isFloat: true, isWide: typ == wasm.F64, reg: fpRets[fR]}
			fR++
		} else {
			dst = valLoc{kind: locReg, isWide: typ == wasm.I64, reg: intRets[iR]}
			iR++
		}
		dsts = append(dsts, dst)
		srcs = append(srcs, src)
	}
	if len(dsts) != 0 {
		d.emitParallelLocMoves(dsts, srcs)
	}
	d.emitEpilogue(true)
}

func (d *directEmitter) emitColdExits() {
	// Include any traps queued via d.fe.trapExit (e.g. checked float truncations).
	for _, t := range d.fe.trapExits {
		d.a.mark(t.label)
		d.emitTrapReturn(t.code, t.source)
	}
	for _, t := range d.traps {
		d.a.mark(t.label)
		d.emitTrapReturn(t.code, t.source)
	}
	if d.guardTrap != 0 {
		d.a.mark(d.guardTrap - 1)
		d.emitGuardTrapReturn()
	}
	d.a.mark(d.poll)
	d.emitAbortReturn(nativeabi.Poll, 0, true)
	d.a.mark(d.overflow)
	d.emitAbortReturn(nativeabi.GrowStack, 0, false)
	d.a.mark(d.slotOvf)
	d.emitAbortReturn(nativeabi.GrowStack, 1, false)
	d.a.mark(d.bad)
	d.emitBadReturn()
}

func directIRCheckStackBytes(total uint32) {
	if uint64(total) > math.MaxInt32/2 {
		panic(&wasm.Error{Kind: wasm.ErrLimit, Detail: "direct IR stack frame"})
	}
}

func (d *directEmitter) emitEpilogue(ret bool) {
	if d.arch == "arm64" {
		d.emitEpilogueARM64(ret)
	} else {
		d.emitEpilogueAMD64(ret)
	}
}

func (d *directEmitter) emitStickyPoll() {
	if d.arch == "arm64" {
		d.emitStickyPollARM64()
	} else {
		d.emitStickyPollAMD64()
	}
}

func (d *directEmitter) copyLoc(dst, src valLoc) {
	if dst.sameStorage(src) || dst.kind == locNone {
		return
	}
	if d.arch == "arm64" {
		d.copyLocARM64(dst, src)
	} else {
		d.copyLocAMD64(dst, src)
	}
}

func (d *directEmitter) emitLocalLoad(idx uint32, dst valLoc) {
	src := valLoc{kind: locSpill, isFloat: dst.isFloat, isWide: dst.isWide, spillOff: d.plan.localBytesOff + idx*8}
	d.copyLoc(dst, src)
}

func (d *directEmitter) emitLocalStore(idx uint32, src valLoc) {
	typ := d.f.Locals[idx]
	dst := valLoc{
		kind:     locSpill,
		isFloat:  typ == wasm.F32 || typ == wasm.F64,
		isWide:   typ == wasm.I64 || typ == wasm.F64,
		spillOff: d.plan.localBytesOff + idx*8,
	}
	d.copyLoc(dst, src)
}

func (d *directEmitter) emitIntConst(dst valLoc, bits uint64, wide bool) {
	d.copyLoc(dst, valLoc{kind: locConst, isWide: wide, constVal: bits})
}

func (d *directEmitter) emitFloatConst(dst valLoc, bits uint64, wide bool) {
	if d.arch == "arm64" {
		d.emitFloatConstARM64(dst, bits, wide)
	} else {
		d.emitFloatConstAMD64(dst, bits, wide)
	}
}

func (d *directEmitter) emitSelect(bi, oi int, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitSelectARM64(bi, oi, op)
	} else {
		d.emitSelectAMD64(bi, oi, op)
	}
}

func (d *directEmitter) emitGlobal(code, idx uint32, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitGlobalARM64(code, idx, op)
	} else {
		d.emitGlobalAMD64(code, idx, op)
	}
}

func (d *directEmitter) emitMemory(bi, oi int, code uint32, memOff, wasmOff uint64, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitMemoryARM64(bi, oi, code, memOff, wasmOff, op)
	} else {
		d.emitMemoryAMD64(bi, oi, code, memOff, wasmOff, op)
	}
}

func (d *directEmitter) emitFlushPinnedGlobals() {
	if !d.plan.hasPinnedMutableGlobal {
		return
	}
	if d.arch == "arm64" {
		d.emitFlushPinnedGlobalsARM64()
	} else {
		d.emitFlushPinnedGlobalsAMD64()
	}
}

func (d *directEmitter) emitMemorySize(dst ir.Value) {
	if d.arch == "arm64" {
		d.emitMemorySizeARM64(dst)
	} else {
		d.emitMemorySizeAMD64(dst)
	}
}

func (d *directEmitter) emitDirectCall(target uint32, op ir.Operation, tail bool) {
	if d.arch == "arm64" {
		d.emitDirectCallARM64(target, op, tail)
	} else {
		d.emitDirectCallAMD64(target, op, tail)
	}
}

func (d *directEmitter) emitIndirectCall(typeIdx uint32, wasmOff uint64, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitIndirectCallARM64(typeIdx, wasmOff, op)
	} else {
		d.emitIndirectCallAMD64(typeIdx, wasmOff, op)
	}
}

func (d *directEmitter) emitIntegerOp(bi, oi int, code uint32, wasmOff uint64, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitIntegerOpARM64(bi, oi, code, wasmOff, op)
	} else {
		d.emitIntegerOpAMD64(bi, oi, code, wasmOff, op)
	}
}

func (d *directEmitter) emitFloatOp(code uint32, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitFloatOpARM64(code, op)
	} else {
		d.emitFloatOpAMD64(code, op)
	}
}

func (d *directEmitter) emitConversionOp(code uint32, wasmOff uint64, op ir.Operation) {
	if d.arch == "arm64" {
		d.emitConversionOpARM64(code, wasmOff, op)
	} else {
		d.emitConversionOpAMD64(code, wasmOff, op)
	}
}

func (d *directEmitter) emitIfBranch(bi int, condVal ir.Value, targetLabel int, nonzero bool) {
	if d.arch == "arm64" {
		d.emitIfBranchARM64(bi, condVal, targetLabel, nonzero)
	} else {
		d.emitIfBranchAMD64(bi, condVal, targetLabel, nonzero)
	}
}

func (d *directEmitter) emitTableDispatch(idxVal ir.Value, targets []int) {
	if d.arch == "arm64" {
		d.emitTableDispatchARM64(idxVal, targets)
	} else {
		d.emitTableDispatchAMD64(idxVal, targets)
	}
}

func (d *directEmitter) emitTrapReturn(code wasm.TrapCode, source uint64) {
	if d.arch == "arm64" {
		d.emitTrapReturnARM64(code, source)
	} else {
		d.emitTrapReturnAMD64(code, source)
	}
}

func (d *directEmitter) emitGuardTrapReturn() {
	if d.arch == "arm64" {
		d.emitGuardTrapReturnARM64()
	} else {
		d.emitGuardTrapReturnAMD64()
	}
}

func (d *directEmitter) emitAbortReturn(status nativeabi.Exit, payload uint64, fence bool) {
	if d.arch == "arm64" {
		d.emitAbortReturnARM64(status, payload, fence)
	} else {
		d.emitAbortReturnAMD64(status, payload)
	}
}

func (d *directEmitter) emitBadReturn() {
	if d.arch == "arm64" {
		d.emitBadReturnARM64()
	} else {
		d.emitBadReturnAMD64()
	}
}
