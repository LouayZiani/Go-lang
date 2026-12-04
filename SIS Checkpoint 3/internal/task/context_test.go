package task

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

func TestNewPoolNegativeTimeout(t *testing.T) {
	p, err := NewPool(NewService(echoProcessor), 2, 2, WithTaskTimeout(-time.Second))
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("want ErrInvalidConfig, got %v", err)
	}
	if p != nil {
		t.Error("pool must be nil on error")
	}
}

func TestTaskTimeoutMarksTaskFailed(t *testing.T) {
	svc := NewService(blockUntilDone)
	timed, err := NewPool(svc, 2, 4, WithTaskTimeout(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(timed.Stop)

	tk := mustCreate(t, svc, input(12))
	if err := timed.Submit(tk.ID); err != nil {
		t.Fatal(err)
	}
	got := waitDone(t, svc, tk.ID)
	if got.State != Failed || got.Result != nil || got.Error != "processing timed out" {
		t.Fatalf("timed out task: %+v", got)
	}
}

func TestTimedOutTaskDoesNotBlockWorker(t *testing.T) {
	svc := NewService(ctxProcessor(func(ctx context.Context, in Input) (Result, error) {
		if in.PointSize == 1 {
			<-ctx.Done()
			return Result{}, ctx.Err()
		}
		return Result{Ratio: in.PointSize}, nil
	}))
	p, err := NewPool(svc, 2, 4, WithTaskTimeout(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)

	slow := mustCreate(t, svc, input(1))
	fast := mustCreate(t, svc, input(2))
	for _, id := range []string{slow.ID, fast.ID} {
		if err := p.Submit(id); err != nil {
			t.Fatal(err)
		}
	}
	if got := waitDone(t, svc, slow.ID); got.State != Failed {
		t.Errorf("slow: %+v", got)
	}
	if got := waitDone(t, svc, fast.ID); got.State != Completed || got.Result.Ratio != 2 {
		t.Errorf("fast: %+v", got)
	}
}

func TestFastTaskCompletesWithTimeoutSet(t *testing.T) {
	svc := NewService(echoProcessor)
	p, err := NewPool(svc, 2, 4, WithTaskTimeout(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)

	tk := mustCreate(t, svc, input(7))
	if err := p.Submit(tk.ID); err != nil {
		t.Fatal(err)
	}
	if got := waitDone(t, svc, tk.ID); got.State != Completed || got.Result.Ratio != 7 {
		t.Fatalf("got %+v", got)
	}
}

func TestProcessorIgnoringContextCannotComplete(t *testing.T) {
	svc := NewService(ctxProcessor(func(ctx context.Context, in Input) (Result, error) {
		<-ctx.Done()
		return Result{Ratio: 99}, nil
	}))
	p, err := NewPool(svc, 2, 4, WithTaskTimeout(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Stop)

	tk := mustCreate(t, svc, input(12))
	if err := p.Submit(tk.ID); err != nil {
		t.Fatal(err)
	}
	got := waitDone(t, svc, tk.ID)
	if got.State != Failed || got.Result != nil || got.Error != "processing timed out" {
		t.Fatalf("late result must not complete the task: %+v", got)
	}
}

func TestSubmitContextCanceled(t *testing.T) {
	svc := NewService(echoProcessor)
	p := mustPool(t, svc, 2, 4)
	tk := mustCreate(t, svc, input(12))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.SubmitContext(ctx, tk.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if got := mustGet(t, svc, tk.ID); got.State != Pending {
		t.Fatalf("state = %s, want Pending", got.State)
	}
	if p.QueueLen() != 0 {
		t.Fatalf("QueueLen = %d, want 0", p.QueueLen())
	}
}

func TestSubmitContextDeadlineExceeded(t *testing.T) {
	svc := NewService(echoProcessor)
	p := mustPool(t, svc, 2, 4)
	tk := mustCreate(t, svc, input(12))

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := p.SubmitContext(ctx, tk.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
	if got := mustGet(t, svc, tk.ID); got.State != Pending {
		t.Fatalf("state = %s, want Pending", got.State)
	}
}

func TestSubmitContextCancelAfterSubmitDoesNotCancelTask(t *testing.T) {
	g := newGate()
	svc := NewService(g)
	p := mustPool(t, svc, 2, 4)
	t.Cleanup(g.open)

	ctx, cancel := context.WithCancel(context.Background())
	tk := mustCreate(t, svc, input(5))
	if err := p.SubmitContext(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 1)
	cancel()

	g.open()
	got := waitDone(t, svc, tk.ID)
	if got.State != Completed || got.Result == nil || got.Result.Ratio != 5 {
		t.Fatalf("canceling the submit context must not cancel the task: %+v", got)
	}
}

func TestShutdownFinishesAcceptedTasks(t *testing.T) {
	const workers, n = 2, 8
	g := newGate()
	svc := NewService(g)
	p := mustPool(t, svc, workers, n)
	t.Cleanup(g.open)

	ids := make([]string, n)
	for i := range ids {
		ids[i] = mustCreate(t, svc, input(float64(i+1))).ID
		if err := p.Submit(ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	g.waitStarted(t, workers)

	ctx, cancel := context.WithTimeout(context.Background(), guard)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.Shutdown(ctx) }()

	deadline := time.Now().Add(guard)
	for !p.Stopped() {
		if time.Now().After(deadline) {
			t.Fatal("Shutdown never started")
		}
		runtime.Gosched()
	}
	if err := p.Submit(mustCreate(t, svc, input(100)).ID); !errors.Is(err, ErrPoolStopped) {
		t.Fatalf("submit during shutdown: want ErrPoolStopped, got %v", err)
	}
	g.open()

	if err := <-result; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for i, id := range ids {
		got := mustGet(t, svc, id)
		if got.State != Completed || got.Result == nil || got.Result.Ratio != float64(i+1) {
			t.Errorf("accepted task %s: %+v", id, got)
		}
	}
	if p.Running() != 0 {
		t.Errorf("Running = %d after Shutdown, want 0", p.Running())
	}
}

func TestShutdownDeadlineCancelsTasks(t *testing.T) {
	const workers, n = 2, 4
	g := newGate()
	svc := NewService(g)
	p := mustPool(t, svc, workers, n)

	ids := make([]string, n)
	for i := range ids {
		ids[i] = mustCreate(t, svc, input(float64(i+1))).ID
		if err := p.Submit(ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	g.waitStarted(t, workers)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := p.Shutdown(ctx)
	if !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("want ErrShutdownTimeout, got %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error should wrap the context error, got %v", err)
	}
	for _, id := range ids {
		got := waitDone(t, svc, id)
		if got.State != Failed || got.Result != nil || got.Error != "processing canceled" {
			t.Errorf("task %s must be Failed, never Completed: %+v", id, got)
		}
	}
	if p.Running() != 0 {
		t.Errorf("Running = %d after Shutdown, want 0", p.Running())
	}
}

func TestShutdownTwice(t *testing.T) {
	svc := NewService(echoProcessor)
	p := mustPool(t, svc, 2, 4)

	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.Running() != 0 {
		t.Fatalf("Running = %d, want 0", p.Running())
	}
}

func TestDiscard(t *testing.T) {
	g := newGate()
	svc := NewService(g)
	p := mustPool(t, svc, 2, 4)
	t.Cleanup(g.open)

	if err := svc.Discard("nope"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("want ErrTaskNotFound, got %v", err)
	}

	keep1 := mustCreate(t, svc, input(1))
	drop := mustCreate(t, svc, input(2))
	keep2 := mustCreate(t, svc, input(3))
	if err := svc.Discard(drop.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(drop.ID); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("discarded task must be gone, got %v", err)
	}
	list := svc.List()
	if len(list) != 2 || list[0].ID != keep1.ID || list[1].ID != keep2.ID {
		t.Fatalf("List after Discard: %+v", list)
	}

	if err := p.Submit(keep1.ID); err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 1)
	if err := svc.Discard(keep1.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("discarding a running task: want ErrInvalidTransition, got %v", err)
	}
	if got := mustGet(t, svc, keep1.ID); got.State != Processing {
		t.Fatalf("state = %s, want Processing", got.State)
	}
}
