package task

import (
	"context"
	"sync"
	"testing"
	"time"
)

const guard = 5 * time.Second

type fakeProcessor func(Input) (Result, error)

func (f fakeProcessor) Process(_ context.Context, in Input) (Result, error) { return f(in) }

type ctxProcessor func(context.Context, Input) (Result, error)

func (f ctxProcessor) Process(ctx context.Context, in Input) (Result, error) { return f(ctx, in) }

var blockUntilDone = ctxProcessor(func(ctx context.Context, in Input) (Result, error) {
	<-ctx.Done()
	return Result{}, ctx.Err()
})

var echoProcessor = fakeProcessor(func(in Input) (Result, error) {
	return Result{Ratio: in.PointSize}, nil
})

func input(size float64) Input {
	return Input{Foreground: "#000000", Background: "#ffffff", PointSize: size}
}

func mustCreate(t *testing.T, svc *Service, in Input) Task {
	t.Helper()
	tk, err := svc.Create(in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return tk
}

func mustPool(t *testing.T, svc *Service, workers, capacity int) *Pool {
	t.Helper()
	p, err := NewPool(svc, workers, capacity)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(p.Stop)
	return p
}

func waitDone(t *testing.T, svc *Service, id string) Task {
	t.Helper()
	done, err := svc.Done(id)
	if err != nil {
		t.Fatalf("Done(%s): %v", id, err)
	}
	select {
	case <-done:
	case <-time.After(guard):
		t.Fatalf("task %s did not finish in time", id)
	}
	tk, err := svc.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return tk
}

func mustGet(t *testing.T, svc *Service, id string) Task {
	t.Helper()
	tk, err := svc.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return tk
}

type gate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{started: make(chan struct{}, 1024), release: make(chan struct{})}
}

func (g *gate) Process(ctx context.Context, in Input) (Result, error) {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return Result{Ratio: in.PointSize}, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) waitStarted(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-g.started:
		case <-time.After(guard):
			t.Fatalf("only %d of %d tasks started processing", i, n)
		}
	}
}
