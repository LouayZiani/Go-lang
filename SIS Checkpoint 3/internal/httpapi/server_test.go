package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"contrastchecker/internal/task"
)

func TestCreateTaskAccepted(t *testing.T) {
	g := newGate()
	f := newFixture(t, g, 2, 4)
	t.Cleanup(g.open)

	resp, data := f.do(t, http.MethodPost, "/tasks", validBody)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202, body %s", resp.StatusCode, data)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	tr := decodeTask(t, data)
	if tr.ID == "" {
		t.Fatal("response has no task id")
	}
	if want := "/tasks/" + tr.ID; resp.Header.Get("Location") != want {
		t.Errorf("Location = %q, want %q", resp.Header.Get("Location"), want)
	}
	if tr.Status != "queued" && tr.Status != "processing" {
		t.Errorf("status = %q, want queued or processing", tr.Status)
	}
	if tr.Result != nil {
		t.Errorf("result must not be present yet: %+v", tr.Result)
	}

	stored, err := f.svc.Get(tr.ID)
	if err != nil {
		t.Fatalf("task was not stored: %v", err)
	}
	if stored.Input.Foreground != "#000000" || stored.Input.Background != "#ffffff" || stored.Input.PointSize != 12 {
		t.Errorf("stored input = %+v", stored.Input)
	}
}

func TestCreateTaskInvalidInput(t *testing.T) {
	big := `{"foreground":"` + strings.Repeat("a", maxBodyBytes+10) + `","background":"#fff","point_size":12}`
	tests := []struct {
		name string
		body string
		want int
	}{
		{"truncated json", `{`, http.StatusBadRequest},
		{"empty body", ``, http.StatusBadRequest},
		{"not json", `hello`, http.StatusBadRequest},
		{"array instead of object", `[]`, http.StatusBadRequest},
		{"wrong field type", `{"foreground":123,"background":"#fff","point_size":12}`, http.StatusBadRequest},
		{"unknown field", `{"foreground":"#000","background":"#fff","point_size":12,"extra":1}`, http.StatusBadRequest},
		{"trailing data", validBody + validBody, http.StatusBadRequest},
		{"bad colour", `{"foreground":"red","background":"#fff","point_size":12}`, http.StatusUnprocessableEntity},
		{"missing fields", `{}`, http.StatusUnprocessableEntity},
		{"negative size", `{"foreground":"#000","background":"#fff","point_size":-1}`, http.StatusUnprocessableEntity},
		{"zero size", `{"foreground":"#000","background":"#fff","point_size":0}`, http.StatusUnprocessableEntity},
		{"body too large", big, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, echo, 2, 4)
			resp, data := f.do(t, http.MethodPost, "/tasks", tt.body)
			if resp.StatusCode != tt.want {
				t.Fatalf("status = %d, want %d, body %s", resp.StatusCode, tt.want, data)
			}
			if msg := decodeError(t, data); msg == "" {
				t.Error("error response must carry a message")
			}
			if n := len(f.svc.List()); n != 0 {
				t.Errorf("rejected input created %d tasks", n)
			}
		})
	}
}

func TestGetTaskReturnsResult(t *testing.T) {
	f := newFixture(t, task.WCAGProcessor{}, 2, 4)

	created := f.create(t, validBody)
	f.waitDone(t, created.ID)

	resp, data := f.do(t, http.MethodGet, "/tasks/"+created.ID, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	tr := decodeTask(t, data)
	if tr.ID != created.ID || tr.Status != "completed" || tr.Error != "" {
		t.Fatalf("unexpected task: %+v", tr)
	}
	if tr.Input == nil || tr.Input.PointSize != 12 {
		t.Errorf("input = %+v", tr.Input)
	}
	if tr.Result == nil {
		t.Fatal("missing result")
	}
	if math.Abs(tr.Result.Ratio-21) > 0.01 || tr.Result.Level != task.LevelAAA || !tr.Result.PassAA || !tr.Result.PassAAA || tr.Result.LargeText {
		t.Errorf("result = %+v", tr.Result)
	}
}

func TestGetTaskNotFound(t *testing.T) {
	f := newFixture(t, echo, 2, 4)
	resp, data := f.do(t, http.MethodGet, "/tasks/task-404", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if msg := decodeError(t, data); !strings.Contains(msg, "task-404") {
		t.Errorf("error message = %q", msg)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	f := newFixture(t, echo, 2, 4)
	tests := []struct{ method, path string }{
		{http.MethodPut, "/tasks"},
		{http.MethodGet, "/tasks"},
		{http.MethodPost, "/tasks/task-1"},
		{http.MethodDelete, "/tasks/task-1"},
	}
	for _, tt := range tests {
		resp, _ := f.do(t, tt.method, tt.path, "")
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: status = %d, want 405", tt.method, tt.path, resp.StatusCode)
		}
	}
}

func TestAsyncProcessingThroughHTTP(t *testing.T) {
	g := newGate()
	f := newFixture(t, g, 2, 4)
	t.Cleanup(g.open)

	created := f.create(t, validBody)
	g.waitStarted(t, 1)

	mid := f.get(t, created.ID)
	if mid.Status != "processing" || mid.Result != nil {
		t.Fatalf("while the worker holds the task: %+v", mid)
	}

	g.open()
	f.waitDone(t, created.ID)

	end := f.get(t, created.ID)
	if end.Status != "completed" || end.Result == nil || end.Result.Ratio != 12 {
		t.Fatalf("after processing: %+v", end)
	}
}

func TestProcessingFailureThroughHTTP(t *testing.T) {
	proc := procFunc(func(context.Context, task.Input) (task.Result, error) {
		return task.Result{}, errors.New("boom")
	})
	f := newFixture(t, proc, 2, 4)

	created := f.create(t, validBody)
	f.waitDone(t, created.ID)

	got := f.get(t, created.ID)
	if got.Status != "failed" || got.Error != "boom" || got.Result != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestConcurrentRequests(t *testing.T) {
	const n = 40
	f := newFixture(t, echo, 4, n)

	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"foreground":"#000","background":"#fff","point_size":%d}`, i+1)
			resp, data := f.do(t, http.MethodPost, "/tasks", body)
			if resp.StatusCode != http.StatusAccepted {
				t.Errorf("request %d: status %d, body %s", i, resp.StatusCode, data)
				return
			}
			ids[i] = decodeTask(t, data).ID
			f.do(t, http.MethodGet, "/tasks/"+ids[i], "")
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	for i, id := range ids {
		if id == "" || seen[id] {
			t.Fatalf("missing or duplicate id %q", id)
		}
		seen[id] = true
		f.waitDone(t, id)
		got := f.get(t, id)
		if got.Status != "completed" || got.Result == nil || got.Result.Ratio != float64(i+1) {
			t.Errorf("task %s: %+v (result landed in the wrong task?)", id, got)
		}
	}
	if got := len(f.svc.List()); got != n {
		t.Fatalf("stored %d tasks, want %d", got, n)
	}
}

func TestFullQueueReturns503AndRecovers(t *testing.T) {
	const workers, capacity = 2, 1
	g := newGate()
	f := newFixture(t, g, workers, capacity)
	t.Cleanup(g.open)

	var accepted []string
	for i := 0; i < workers; i++ {
		accepted = append(accepted, f.create(t, validBody).ID)
	}
	g.waitStarted(t, workers)
	accepted = append(accepted, f.create(t, validBody).ID)

	resp, data := f.do(t, http.MethodPost, "/tasks", validBody)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body %s", resp.StatusCode, data)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("missing Retry-After header")
	}
	if msg := decodeError(t, data); !strings.Contains(msg, "full") {
		t.Errorf("error message = %q", msg)
	}
	if got := len(f.svc.List()); got != len(accepted) {
		t.Fatalf("rejected request left a task behind: %d stored, want %d", got, len(accepted))
	}

	g.open()
	for _, id := range accepted {
		f.waitDone(t, id)
		if got := f.get(t, id); got.Status != "completed" {
			t.Errorf("%s: %+v", id, got)
		}
	}
	if again := f.create(t, validBody); again.ID == "" {
		t.Fatal("queue did not recover")
	}
}

func TestRequestContextDoesNotCancelAcceptedTask(t *testing.T) {
	g := newGate()
	f := newFixture(t, g, 2, 4)
	t.Cleanup(g.open)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader(validBody)).WithContext(ctx)
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	id := decodeTask(t, rec.Body.Bytes()).ID

	g.waitStarted(t, 1)
	cancel()
	g.open()
	f.waitDone(t, id)

	got := f.get(t, id)
	if got.Status != "completed" || got.Result == nil {
		t.Fatalf("a finished request must not cancel its task: %+v", got)
	}
}

func TestCanceledRequestIsNotQueued(t *testing.T) {
	f := newFixture(t, echo, 2, 4)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader(validBody)).WithContext(ctx)
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body %s", rec.Code, rec.Body.String())
	}
	if n := len(f.svc.List()); n != 0 {
		t.Fatalf("canceled request left %d tasks behind", n)
	}
	if f.pool.QueueLen() != 0 {
		t.Fatalf("QueueLen = %d, want 0", f.pool.QueueLen())
	}
}

func TestTaskTimeoutThroughHTTP(t *testing.T) {
	f := newFixture(t, blockUntilDone, 2, 4, task.WithTaskTimeout(20*time.Millisecond))

	created := f.create(t, validBody)
	f.waitDone(t, created.ID)

	got := f.get(t, created.ID)
	if got.Status != "failed" || got.Error != "processing timed out" || got.Result != nil {
		t.Fatalf("timed out task: %+v", got)
	}
}

type liveServer struct {
	svc    *task.Service
	pool   *task.Pool
	srv    *Server
	base   string
	client *http.Client
	served chan error
}

func startLive(t *testing.T, proc task.Processor, workers, capacity int) *liveServer {
	t.Helper()
	svc := task.NewService(proc)
	pool, err := task.NewPool(svc, workers, capacity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Stop)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(svc, pool)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()

	return &liveServer{
		svc:    svc,
		pool:   pool,
		srv:    srv,
		base:   "http://" + listener.Addr().String(),
		client: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: guard},
		served: served,
	}
}

func (l *liveServer) post(t *testing.T) (int, taskResponse) {
	t.Helper()
	resp, err := l.client.Post(l.base+"/tasks", "application/json", strings.NewReader(validBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	var tr taskResponse
	if resp.StatusCode == http.StatusAccepted {
		tr = decodeTask(t, data)
	}
	return resp.StatusCode, tr
}

func waitStopped(t *testing.T, p *task.Pool) {
	t.Helper()
	deadline := time.Now().Add(guard)
	for !p.Stopped() {
		if time.Now().After(deadline) {
			t.Fatal("shutdown never started")
		}
		runtime.Gosched()
	}
}

func TestGracefulShutdown(t *testing.T) {
	const workers, n = 2, 5
	g := newGate()
	live := startLive(t, g, workers, 8)
	t.Cleanup(g.open)

	ids := make([]string, n)
	for i := range ids {
		code, tr := live.post(t)
		if code != http.StatusAccepted {
			t.Fatalf("POST %d: status %d", i, code)
		}
		ids[i] = tr.ID
	}
	g.waitStarted(t, workers)

	ctx, cancel := context.WithTimeout(context.Background(), guard)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- live.srv.Shutdown(ctx) }()
	waitStopped(t, live.pool)

	if code, _ := live.post(t); code != http.StatusServiceUnavailable {
		t.Errorf("POST during shutdown: status %d, want 503", code)
	}
	resp, err := live.client.Get(live.base + "/tasks/" + ids[0])
	if err != nil {
		t.Fatalf("GET during shutdown: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET during shutdown: status %d, want 200", resp.StatusCode)
	}

	g.open()
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := <-live.served; err != nil {
		t.Fatalf("Serve: %v", err)
	}

	for i, id := range ids {
		got, err := live.svc.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != task.Completed || got.Result == nil {
			t.Errorf("accepted task %d (%s) was lost: %+v", i, id, got)
		}
	}
	if got := len(live.svc.List()); got != n {
		t.Errorf("stored %d tasks, want %d (rejected request must leave nothing)", got, n)
	}
	if live.pool.Running() != 0 {
		t.Errorf("Running = %d after Shutdown, want 0", live.pool.Running())
	}
	if resp, err := live.client.Get(live.base + "/tasks/" + ids[0]); err == nil {
		resp.Body.Close()
		t.Error("server still accepts connections after Shutdown")
	}
}

func TestShutdownDeadlineExpires(t *testing.T) {
	const workers, n = 2, 3
	g := newGate()
	live := startLive(t, g, workers, 8)

	ids := make([]string, n)
	for i := range ids {
		code, tr := live.post(t)
		if code != http.StatusAccepted {
			t.Fatalf("POST %d: status %d", i, code)
		}
		ids[i] = tr.ID
	}
	g.waitStarted(t, workers)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := live.srv.Shutdown(ctx)
	if !errors.Is(err, task.ErrShutdownTimeout) {
		t.Fatalf("want ErrShutdownTimeout, got %v", err)
	}
	if err := <-live.served; err != nil {
		t.Fatalf("Serve: %v", err)
	}

	for _, id := range ids {
		got, err := live.svc.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != task.Failed || got.Result != nil || got.Error != "processing canceled" {
			t.Errorf("task %s must be Failed after a forced shutdown: %+v", id, got)
		}
	}
	if live.pool.Running() != 0 {
		t.Errorf("Running = %d, want 0", live.pool.Running())
	}
}

func TestSubmissionRejectedAfterShutdown(t *testing.T) {
	f := newFixture(t, echo, 2, 4)

	if err := f.srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader(validBody))
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body %s", rec.Code, rec.Body.String())
	}
	if msg := decodeError(t, rec.Body.Bytes()); !strings.Contains(msg, "shutting down") {
		t.Errorf("error message = %q", msg)
	}
	if n := len(f.svc.List()); n != 0 {
		t.Errorf("%d tasks stored after shutdown, want 0", n)
	}
}
