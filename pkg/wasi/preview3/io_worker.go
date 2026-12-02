package preview3

import (
	"sync"

	"github.com/cpunion/wasmvm/pkg/wasm"
)

type ioWorkerJob struct {
	fn   func()
	done *sync.WaitGroup
}

// Each accepted operation retains the existing active quota. Idle goroutines
// are separately bounded and cannot keep a request closure or body alive.
// A blocking operation never queues behind another operation on a busy worker.
func (p *IO) worker(fn func()) error {
	return p.workerWithDone(fn, nil)
}

func (p *IO) workerWithDone(fn func(), done *sync.WaitGroup) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return wasm.ErrClosed
	}
	if p.activeWorkers >= uint64(p.config.MaxStreams)*2 {
		p.mu.Unlock()
		return wasm.ErrLimit
	}
	p.activeWorkers++
	job := ioWorkerJob{fn: fn, done: done}
	if n := len(p.idleWorkers); n != 0 {
		jobs := p.idleWorkers[n-1]
		p.idleWorkers[n-1] = nil
		p.idleWorkers = p.idleWorkers[:n-1]
		p.mu.Unlock()
		// The one-slot channel belongs to an idle worker. Receiving its last
		// job precedes its publication here, so this send cannot block.
		jobs <- job
		return nil
	}
	jobs := make(chan ioWorkerJob, 1)
	p.workers.Add(1)
	p.mu.Unlock()
	go p.runWorker(jobs, job)
	return nil
}

func (p *IO) runWorker(jobs chan ioWorkerJob, job ioWorkerJob) {
	defer p.workers.Done()
	for {
		p.runWorkerCall(job)
		job = ioWorkerJob{}
		p.mu.Lock()
		if p.closed || uint64(len(p.idleWorkers)) >= uint64(p.config.MaxIdleWorkers) {
			p.mu.Unlock()
			return
		}
		p.idleWorkers = append(p.idleWorkers, jobs)
		p.mu.Unlock()
		var ok bool
		job, ok = <-jobs
		if !ok {
			return
		}
	}
}

func (p *IO) runWorkerCall(job ioWorkerJob) {
	defer p.finishWorkerCall(job.done)
	job.fn()
}

func (p *IO) finishWorkerCall(done *sync.WaitGroup) {
	if done != nil {
		done.Done()
	}
	p.mu.Lock()
	p.activeWorkers--
	p.mu.Unlock()
}
