package render

import (
	"log/slog"
	"runtime"
	"sync"
)

// WorkerPool manages a pool of worker goroutines for parallel task execution.
// Tasks are submitted to a shared queue and executed by available workers.
type WorkerPool struct {
	workers   int
	taskQueue chan func()
	wg        sync.WaitGroup // tracks in-flight tasks within a batch
	workerWg  sync.WaitGroup // tracks worker goroutine lifetimes
	stopOnce  sync.Once
}

// NewWorkerPool creates a new worker pool with GOMAXPROCS workers.
// Call Start() to spawn the worker goroutines.
func NewWorkerPool() *WorkerPool {
	return &WorkerPool{
		workers:   runtime.GOMAXPROCS(0),
		taskQueue: make(chan func(), 256), // Buffered to reduce contention
	}
}

// Start spawns the worker goroutines. Call this once at initialization.
func (p *WorkerPool) Start() {
	for i := 0; i < p.workers; i++ {
		p.workerWg.Add(1)
		go p.worker()
	}
}

// worker is the main loop for each worker goroutine.
func (p *WorkerPool) worker() {
	defer p.workerWg.Done()
	for task := range p.taskQueue {
		p.safeExecute(task)
		p.wg.Done()
	}
}

// safeExecute runs a task with panic recovery to prevent deadlocks.
func (p *WorkerPool) safeExecute(task func()) {
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 4096)
			n := runtime.Stack(buf, false)
			slog.Error("worker panic recovered", "error", r, "stack", string(buf[:n]))
		}
	}()
	task()
}

// Submit adds a task to the work queue. The task will be executed by
// an available worker. Call Wait() to block until all submitted tasks complete.
func (p *WorkerPool) Submit(task func()) {
	p.wg.Add(1)
	p.taskQueue <- task
}

// Wait blocks until all submitted tasks have completed.
func (p *WorkerPool) Wait() {
	p.wg.Wait()
}

// Stop shuts down the worker pool. All queued tasks are drained and workers
// exit before Stop returns. This method is safe to call multiple times.
func (p *WorkerPool) Stop() {
	p.stopOnce.Do(func() {
		close(p.taskQueue)
	})
	p.workerWg.Wait()
}

// Workers returns the number of workers in the pool.
func (p *WorkerPool) Workers() int {
	return p.workers
}
