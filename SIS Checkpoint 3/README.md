# Contrast Checker (Checkpoint 3: Application Integration)

A small in-memory Go service that checks whether text is readable on a
background, following the WCAG 2.x contrast rules. A "task" is one contrast check.

- Checkpoint 1: synchronous core (validation, lifecycle, errors, tests).
- Checkpoint 2: worker pool with a bounded queue.
- Checkpoint 3 (this version): an HTTP API on top of the pool, context-based
  cancellation and timeouts, and graceful shutdown.

Everything from Checkpoints 1 and 2 still works and its tests still pass.

## Build and run

Requires Go 1.22 or newer (the API uses the method-aware patterns of `net/http`).

```
go build -o contrastchecker .
./contrastchecker
```

or simply `go run .`. The server listens on `:8080`. Stop it with Ctrl+C
(SIGINT) or SIGTERM and it shuts down gracefully.

| Flag | Default | Meaning |
|------|---------|---------|
| `-addr` | `:8080` | listen address |
| `-workers` | `4` | number of workers (minimum 2) |
| `-queue` | `16` | task queue capacity |
| `-task-timeout` | `5s` | maximum processing time per task (`0` disables it) |
| `-delay` | `300ms` | simulated extra processing time per task, so queued / processing states are visible |
| `-shutdown-timeout` | `10s` | maximum time to wait during shutdown |

## HTTP API

Input fields: `foreground` and `background` (`#RGB` or `#RRGGBB`), `point_size`
(positive number), `bold` (optional, default `false`).

### `POST /tasks`: create a task

```
curl -i -X POST localhost:8080/tasks \
  -d '{"foreground":"#777777","background":"#ffffff","point_size":12}'
```

```
HTTP/1.1 202 Accepted
Content-Type: application/json
Location: /tasks/task-1

{"id":"task-1","status":"queued"}
```

It returns right away. `status` is the state at that moment, so a fast worker may
already have moved the task to `processing`.

| Status | When |
|--------|------|
| `202 Accepted` | task created and handed to the worker pool |
| `400 Bad Request` | malformed JSON, empty body, wrong field types, unknown fields, extra data after the JSON |
| `413 Request Entity Too Large` | body larger than 1 MiB |
| `422 Unprocessable Entity` | valid JSON but invalid values (bad colour, size <= 0) |
| `503 Service Unavailable` | queue full (with `Retry-After: 1`), server shutting down, or the request was already canceled |

Errors look like `{"error":"..."}`. A rejected request leaves no task behind.

### `GET /tasks/{id}`: get a task

```
curl localhost:8080/tasks/task-1
```

```
{
  "id": "task-1",
  "status": "completed",
  "input": {"foreground":"#777777","background":"#ffffff","point_size":12,"bold":false},
  "result": {"ratio":4.478,"large_text":false,"pass_aa":false,"pass_aaa":false,"level":"Fail"}
}
```

`status` is one of `queued`, `processing`, `completed`, `failed`. `result` only
appears for completed tasks. A failed task has an `error` instead, for example
`"processing timed out"` or `"processing canceled"`. An unknown id gives `404`.
Other methods on these paths give `405`.

## How the HTTP API uses the worker pool

```
 HTTP request ─► handler ─► Service.Create ─► Pool.SubmitContext ─► queue ─► workers
      ▲                                              │ (non-blocking)          │
      └────────── 202 + id, right away ◄─────────────┘                         │
 GET /tasks/{id} ─► Service.Get ◄───────── state and result written by workers ┘
```

- The `POST` handler only decodes, validates (`Service.Create`) and queues the
  task (`Pool.SubmitContext`). It never runs the processor, so processing always
  goes through the pool's workers.
- `SubmitContext` does not block. A full queue returns `ErrQueueFull`, which the
  handler turns into `503`, and the just-created `Pending` task is removed with
  `Service.Discard` so the client never has an orphan id.
- `GET` only reads a copy of the task from the `Service`, which is protected by
  its `RWMutex`, so many requests can run concurrently with the workers.

## Cancellation and timeouts

- **Task context lives in the pool, not in the request.** The pool owns a root
  context. Each task runs under a child of it, never under `r.Context()`. So a
  client that disconnects after getting its `202` cannot cancel the task that was
  accepted.
- **Per-task timeout:** the worker runs each task with
  `context.WithTimeout(poolCtx, taskTimeout)` (`task.WithTaskTimeout`, flag
  `-task-timeout`). The processor receives this context, and `WCAGProcessor`
  waits for its simulated delay with a `select` on `ctx.Done()`, so it stops as
  soon as the deadline expires.
- **Cancellation of running work:** if a forced shutdown happens, the pool root
  context is canceled, which cancels every running task and every task still in
  the queue.
- **Request context:** `SubmitContext(r.Context(), id)` refuses to queue a task
  if the request was already canceled (the task is discarded, response `503`).
- **No wrong states:** after the processor returns, `Service.execute` checks
  `ctx.Err()` too. A timed-out or canceled task is always stored as `Failed`
  (`"processing timed out"` / `"processing canceled"`) with no result, even if a
  processor ignored the context and returned a value late.
- **No leaks:** every `WithTimeout` / `WithCancel` has its `cancel` called, the
  delay timer is stopped, and a timed-out task frees its worker for the next one.
- `Processor` implementations must honour `ctx`; that is what lets shutdown
  finish.

## Graceful shutdown

On SIGINT / SIGTERM `main` calls `Server.Shutdown(ctx)` with a timeout
(`-shutdown-timeout`):

1. `Pool.Shutdown` closes the queue. From now on `POST /tasks` answers `503`
   ("shutting down"). The HTTP server is still up, so clients can keep polling
   `GET /tasks/{id}` while the work drains.
2. Workers finish every accepted task (a closed channel still delivers what is
   buffered) and exit; `Pool.Shutdown` waits on the `WaitGroup`.
3. `http.Server.Shutdown` then stops the listener and waits for in-flight
   requests.
4. `main` waits for `Serve` to return and exits.

If the deadline expires first, `Pool.Shutdown` cancels the pool context, so the
remaining tasks end as `Failed` ("processing canceled"), waits for the workers
(which return quickly because they honour the context), and returns an error
wrapping `ErrShutdownTimeout`. `Server.Shutdown` also force-closes the HTTP
server in that case, and `main` prints the error and exits with status 1.

There are no channel panics: `Submit` sends while holding the pool's read lock
and the queue is closed under the write lock (unchanged from Checkpoint 2).
`Stop` and `Shutdown` are safe to call more than once.

## Task lifecycle (unchanged)

```
 Pending ──Submit──► Queued ──worker──► Processing ──► Completed
    ▲                  │                    │
    └── queue full ────┘                    └──────► Failed (error, timeout, cancel)
```

`Pending -> Processing` is the synchronous `Service.Process` from Checkpoint 1.
`CanTransition` is the single source of truth. `Service.Discard` can only
remove a `Pending` task.

## Layout

```
main.go                  flags, wiring, signal handling, shutdown
internal/contrast/       pure colour maths
internal/task/           Task, Service, Pool, Processor (+ tests)
internal/httpapi/        net/http handlers and Server (+ tests)
```

## Tests

```
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
```

Concurrent tests use channels and a "gate" processor that holds tasks in the
middle of processing, so they do not depend on `time.Sleep`. The only timeouts
are safety nets, and the very short task timeouts (20 ms) in the timeout tests.

| Required behaviour | Test |
|--------------------|------|
| Task creation through HTTP | `TestCreateTaskAccepted` |
| Invalid input, malformed JSON | `TestCreateTaskInvalidInput` |
| Retrieval of an existing task | `TestGetTaskReturnsResult` |
| Retrieval of a missing task | `TestGetTaskNotFound` |
| Status codes and response data | the tests above, `TestMethodNotAllowed` |
| HTTP with async processing | `TestAsyncProcessingThroughHTTP`, `TestProcessingFailureThroughHTTP` |
| Concurrent HTTP requests | `TestConcurrentRequests` |
| Full queue | `TestFullQueueReturns503AndRecovers` |
| Context cancellation | `TestRequestContextDoesNotCancelAcceptedTask`, `TestCanceledRequestIsNotQueued`, `TestSubmitContextCanceled`, `TestSubmitContextCancelAfterSubmitDoesNotCancelTask`, `TestShutdownDeadlineCancelsTasks`, `TestWCAGProcessorCanceledContext` |
| Timeouts | `TestTaskTimeoutThroughHTTP`, `TestTaskTimeoutMarksTaskFailed`, `TestTimedOutTaskDoesNotBlockWorker`, `TestProcessorIgnoringContextCannotComplete`, `TestWCAGProcessorDeadlineInterruptsDelay` |
| Graceful shutdown, worker termination | `TestGracefulShutdown`, `TestShutdownFinishesAcceptedTasks`, `TestShutdownDeadlineExpires`, `TestShutdownTwice` |
| Rejection after shutdown begins | `TestSubmissionRejectedAfterShutdown`, `TestGracefulShutdown` |
