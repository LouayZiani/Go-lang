package task

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultWorkers       = 4
	DefaultQueueCapacity = 16
	minWorkers           = 2
)

type PoolOption func(*Pool)

func WithTaskTimeout(d time.Duration) PoolOption {
	return func(p *Pool) { p.taskTimeout = d }
}

type Pool struct {
	svc         *Service
	queue       chan string
	workers     int
	capacity    int
	taskTimeout time.Duration
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	running     atomic.Int32
	mu          sync.RWMutex
	stopped     bool
}

func NewPool(svc *Service, workers, queueCapacity int, opts ...PoolOption) (*Pool, error) {
	if svc == nil {
		return nil, fmt.Errorf("%w: service is nil", ErrInvalidConfig)
	}
	if workers < minWorkers {
		return nil, fmt.Errorf("%w: need at least %d workers, got %d", ErrInvalidConfig, minWorkers, workers)
	}
	if queueCapacity < 1 {
		return nil, fmt.Errorf("%w: queue capacity must be at least 1, got %d", ErrInvalidConfig, queueCapacity)
	}

	p := &Pool{
		svc:      svc,
		queue:    make(chan string, queueCapacity),
		workers:  workers,
		capacity: queueCapacity,
	}
	for _, opt := range opts {
		opt(p)
	}
	if p.taskTimeout < 0 {
		return nil, fmt.Errorf("%w: task timeout must not be negative, got %v", ErrInvalidConfig, p.taskTimeout)
	}

	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.wg.Add(workers)
	for i := 0; i < workers; i++ {
		p.running.Add(1)
		go p.worker()
	}
	return p, nil
}

func (p *Pool) worker() {
	defer p.wg.Done()
	defer p.running.Add(-1)
	for id := range p.queue {
		p.run(id)
	}
}

func (p *Pool) run(id string) {
	ctx, cancel := p.taskContext()
	defer cancel()
	p.svc.runQueued(ctx, id)
}

func (p *Pool) taskContext() (context.Context, context.CancelFunc) {
	if p.taskTimeout > 0 {
		return context.WithTimeout(p.ctx, p.taskTimeout)
	}
	return context.WithCancel(p.ctx)
}

func (p *Pool) Submit(id string) error {
	return p.SubmitContext(context.Background(), id)
}

func (p *Pool) SubmitContext(ctx context.Context, id string) error {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.stopped {
		return ErrPoolStopped
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if _, err := p.svc.move(id, Pending, Queued); err != nil {
		return err
	}

	select {
	case p.queue <- id:
		return nil
	default:
		if _, err := p.svc.move(id, Queued, Pending); err != nil {
			return fmt.Errorf("rolling back after full queue: %w", err)
		}
		return ErrQueueFull
	}
}

func (p *Pool) closeQueue() {
	p.mu.Lock()
	if !p.stopped {
		p.stopped = true
		close(p.queue)
	}
	p.mu.Unlock()
}

func (p *Pool) Stop() {
	p.closeQueue()
	p.wg.Wait()
	p.cancel()
}

func (p *Pool) Shutdown(ctx context.Context) error {
	p.closeQueue()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		p.cancel()
		return nil
	case <-ctx.Done():
		p.cancel()
		<-done
		return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
	}
}

func (p *Pool) Stopped() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.stopped
}

func (p *Pool) Workers() int { return p.workers }

func (p *Pool) QueueCapacity() int { return p.capacity }

func (p *Pool) QueueLen() int { return len(p.queue) }

func (p *Pool) Running() int { return int(p.running.Load()) }
