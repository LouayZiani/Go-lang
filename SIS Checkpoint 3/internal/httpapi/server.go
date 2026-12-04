package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"contrastchecker/internal/task"
)

const maxBodyBytes = 1 << 20

type Server struct {
	svc  *task.Service
	pool *task.Pool
	http *http.Server
}

func NewServer(svc *task.Service, pool *task.Pool) *Server {
	s := &Server{svc: svc, pool: pool}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", s.createTask)
	mux.HandleFunc("GET /tasks/{id}", s.getTask)

	s.http = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

func (s *Server) Handler() http.Handler {
	return s.http.Handler
}

func (s *Server) Serve(l net.Listener) error {
	if err := s.http.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) Shutdown(ctx context.Context) error {
	poolErr := s.pool.Shutdown(ctx)
	httpErr := s.http.Shutdown(ctx)
	if httpErr != nil {
		_ = s.http.Close()
	}
	return errors.Join(poolErr, httpErr)
}

type taskResponse struct {
	ID     string       `json:"id"`
	Status string       `json:"status"`
	Input  *task.Input  `json:"input,omitempty"`
	Result *task.Result `json:"result,omitempty"`
	Error  string       `json:"error,omitempty"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	in, err := decodeInput(w, r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "malformed JSON: "+err.Error())
		return
	}

	tk, err := s.svc.Create(in)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if err := s.pool.SubmitContext(r.Context(), tk.ID); err != nil {
		_ = s.svc.Discard(tk.ID)
		s.writeSubmitError(w, err)
		return
	}

	current, err := s.svc.Get(tk.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read task")
		return
	}
	w.Header().Set("Location", "/tasks/"+tk.ID)
	writeJSON(w, http.StatusAccepted, taskResponse{ID: current.ID, Status: status(current)})
}

func (s *Server) writeSubmitError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, task.ErrQueueFull):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "task queue is full, try again later")
	case errors.Is(err, task.ErrPoolStopped):
		writeError(w, http.StatusServiceUnavailable, "server is shutting down, not accepting new tasks")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "request canceled before the task was queued")
	default:
		writeError(w, http.StatusInternalServerError, "could not queue task")
	}
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	tk, err := s.svc.Get(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, task.ErrTaskNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read task")
		return
	}
	writeJSON(w, http.StatusOK, taskResponse{
		ID:     tk.ID,
		Status: status(tk),
		Input:  &tk.Input,
		Result: tk.Result,
		Error:  tk.Error,
	})
}

func decodeInput(w http.ResponseWriter, r *http.Request) (task.Input, error) {
	var in task.Input
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return task.Input{}, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("unexpected data after JSON body")
		}
		return task.Input{}, err
	}
	return in, nil
}

func status(t task.Task) string {
	return strings.ToLower(string(t.State))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, errorResponse{Error: msg})
}
