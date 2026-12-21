package nativeexec

import (
	"context"
	"runtime"
	"sync"

	"github.com/cpunion/wasmvm/internal/compiler/codegen"
	"github.com/cpunion/wasmvm/internal/compiler/ir"
	"github.com/cpunion/wasmvm/internal/compiler/slots"
)

type functionCompileResult struct {
	body       *codegen.CompiledFunction
	err        error
	panicked   bool
	panicValue any
}

func compileFunction(ctx context.Context, compiler *codegen.Compiler, f *slots.Function, directIR *ir.Function, limits codegen.Limits, config codegen.Config) (result functionCompileResult) {
	panicking := true
	defer func() {
		if panicking {
			result.panicValue = recover()
			result.panicked = true
		}
	}()
	if result.err = ctx.Err(); result.err == nil {
		if directIR != nil {
			result.body, result.err = compiler.CompileDirectIR(runtime.GOARCH, directIR, limits, config)
		} else {
			result.body, result.err = compiler.CompileFunction(runtime.GOARCH, f, limits, config)
		}
	}
	panicking = false
	return
}

type compilationJob struct {
	index   int
	maximum uint64
	result  chan functionCompileResult
}

const parallelInstructionThreshold = 512
const parallelFunctionThreshold = 8

// At most four bodies can be running or awaiting ordered publication. The ring
// grants a new job only after the preceding result in that slot was consumed.
// Persistent workers avoid per-function goroutines and all close paths join them.
type functionCompiler struct {
	ctx           context.Context
	cancel        context.CancelFunc
	functions     []*slots.Function
	canonFuncs    []*slots.Function
	directIRs     []*ir.Function
	limits        codegen.Limits
	config        codegen.Config
	indices       []int
	queued, taken int
	jobs          chan compilationJob
	results       []chan functionCompileResult
	serial        *codegen.Compiler
	joined        sync.WaitGroup
	once          sync.Once
}

func (p *functionCompiler) functionConfig(index int) codegen.Config {
	config := p.config
	if config.NativeFrameRegisters || (p.directIRs != nil && p.directIRs[index] != nil && len(config.DirectIRCallees) != 0) {
		config.NativeFunction = uint64(config.ScalarImports) + uint64(index) + 1
	}
	if p.directIRs != nil && p.directIRs[index] != nil && p.canonFuncs != nil && index < len(p.canonFuncs) {
		retPC, retSlots, canonSlots, _ := codegen.ExtractCanonicalReturn(p.canonFuncs[index])
		config.DirectIRReturnPC = retPC
		config.DirectIRReturnSlots = retSlots
		config.DirectIRCanonicalSlots = canonSlots
		config.DirectIRLeafQuotaPrechecked = index < len(config.DirectIRLeafPrecheck) && config.DirectIRLeafPrecheck[index]
	}
	return config
}

func newFunctionCompiler(ctx context.Context, functions []*slots.Function, limits codegen.Limits, config codegen.Config, optional bool, wanted map[*slots.Function]bool, compilers ...*codegen.Compiler) *functionCompiler {
	return newFunctionCompilerWithIR(ctx, functions, nil, nil, limits, config, optional, wanted, compilers...)
}

func newFunctionCompilerWithIR(ctx context.Context, functions, canonFuncs []*slots.Function, directIRs []*ir.Function, limits codegen.Limits, config codegen.Config, optional bool, wanted map[*slots.Function]bool, compilers ...*codegen.Compiler) *functionCompiler {
	p := &functionCompiler{ctx: ctx, functions: functions, canonFuncs: canonFuncs, directIRs: directIRs, limits: limits, config: config}
	var totalInstrs int
	for i, f := range functions {
		if !optional || wanted[f] {
			p.indices = append(p.indices, i)
			if f != nil {
				totalInstrs += len(f.Code)
			}
		}
	}
	workers := min(4, runtime.GOMAXPROCS(0), len(p.indices))
	if totalInstrs < 16384 && workers > 2 {
		workers = 2
	}
	getCompiler := func(slot int) *codegen.Compiler {
		if slot < len(compilers) && compilers[slot] != nil {
			return compilers[slot]
		}
		return new(codegen.Compiler)
	}
	if workers <= 1 || (len(p.indices) < parallelFunctionThreshold && totalInstrs < parallelInstructionThreshold) {
		if len(p.indices) != 0 {
			p.serial = getCompiler(0)
		}
		return p
	}
	p.ctx, p.cancel = context.WithCancel(ctx)
	p.jobs = make(chan compilationJob, workers)
	p.results = make([]chan functionCompileResult, workers)
	for i := range p.results {
		p.results[i] = make(chan functionCompileResult, 1)
	}
	p.joined.Add(workers)
	for i := 0; i < workers; i++ {
		compiler := getCompiler(i)
		go func() {
			defer p.joined.Done()
			for job := range p.jobs {
				bounded := p.limits
				bounded.MaxCodeBytes = job.maximum
				var dir *ir.Function
				if p.directIRs != nil {
					dir = p.directIRs[job.index]
				}
				job.result <- compileFunction(p.ctx, compiler, p.functions[job.index], dir, bounded, p.functionConfig(job.index))
			}
		}()
	}
	return p
}
func (p *functionCompiler) next(maximum uint64) functionCompileResult {
	if p.jobs == nil {
		i := p.indices[p.taken]
		p.taken++
		bounded := p.limits
		bounded.MaxCodeBytes = maximum
		var dir *ir.Function
		if p.directIRs != nil {
			dir = p.directIRs[i]
		}
		return compileFunction(p.ctx, p.serial, p.functions[i], dir, bounded, p.functionConfig(i))
	}
	for p.queued < len(p.indices) && p.queued-p.taken < len(p.results) {
		slot := p.queued % len(p.results)
		p.jobs <- compilationJob{p.indices[p.queued], maximum, p.results[slot]}
		p.queued++
	}
	slot := p.taken % len(p.results)
	result := <-p.results[slot]
	p.taken++
	return result
}
func (p *functionCompiler) close() {
	p.once.Do(func() {
		if p.jobs != nil {
			p.cancel()
			close(p.jobs)
			p.joined.Wait()
		}
		p.serial = nil
	})
}
