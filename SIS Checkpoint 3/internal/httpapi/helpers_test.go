package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"contrastchecker/internal/task"
)

const guard = 5 * time.Second

const validBody = `{"foreground":"#000000","background":"#ffffff","point_size":12}`

type procFunc func(context.Context, task.Input) (task.Result, error)

func (f procFunc) Process(ctx context.Context, in task.Input) (task.Result, error) {
	return f(ctx, in)
}

var echo = procFunc(func(_ context.Context, in task.Input) (task.Result, error) {
	return task.Result{Ratio: in.PointSize}, nil
})

var blockUntilDone = procFunc(func(ctx context.Context, _ task.Input) (task.Result, error) {
	<-ctx.Done()
	return task.Result{}, ctx.Err()
})

type gate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{started: make(chan struct{}, 1024), release: make(chan struct{})}
}

func (g *gate) Process(ctx context.Context, in task.Input) (task.Result, error) {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return task.Result{Ratio: in.PointSize}, nil
	case <-ctx.Done():
		return task.Result{}, ctx.Err()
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

type fixture struct {
	svc  *task.Service
	pool *task.Pool
	srv  *Server
	ts   *httptest.Server
}

func newFixture(t *testing.T, proc task.Processor, workers, capacity int, opts ...task.PoolOption) *fixture {
	t.Helper()
	svc := task.NewService(proc)
	pool, err := task.NewPool(svc, workers, capacity, opts...)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Stop)
	srv := NewServer(svc, pool)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &fixture{svc: svc, pool: pool, srv: srv, ts: ts}
}

func (f *fixture) do(t *testing.T, method, path, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	return resp, data
}

func (f *fixture) create(t *testing.T, body string) taskResponse {
	t.Helper()
	resp, data := f.do(t, http.MethodPost, "/tasks", body)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /tasks: status %d, body %s", resp.StatusCode, data)
	}
	return decodeTask(t, data)
}

func (f *fixture) get(t *testing.T, id string) taskResponse {
	t.Helper()
	resp, data := f.do(t, http.MethodGet, "/tasks/"+id, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /tasks/%s: status %d, body %s", id, resp.StatusCode, data)
	}
	return decodeTask(t, data)
}

func (f *fixture) waitDone(t *testing.T, id string) {
	t.Helper()
	done, err := f.svc.Done(id)
	if err != nil {
		t.Fatalf("Done(%s): %v", id, err)
	}
	select {
	case <-done:
	case <-time.After(guard):
		t.Fatalf("task %s did not finish in time", id)
	}
}

func decodeTask(t *testing.T, data []byte) taskResponse {
	t.Helper()
	var tr taskResponse
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatalf("invalid task JSON %q: %v", data, err)
	}
	return tr
}

func decodeError(t *testing.T, data []byte) string {
	t.Helper()
	var er errorResponse
	if err := json.Unmarshal(data, &er); err != nil {
		t.Fatalf("invalid error JSON %q: %v", data, err)
	}
	return er.Error
}
