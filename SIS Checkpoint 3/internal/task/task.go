package task

import (
	"errors"
)

var (
	ErrInvalidInput      = errors.New("invalid input")
	ErrTaskNotFound      = errors.New("task not found")
	ErrInvalidTransition = errors.New("invalid state transition")
	ErrQueueFull         = errors.New("queue is full")
	ErrPoolStopped       = errors.New("worker pool is stopped")
	ErrInvalidConfig     = errors.New("invalid pool configuration")
	ErrShutdownTimeout   = errors.New("shutdown deadline exceeded")
)

type State string

const (
	Pending    State = "Pending"
	Queued     State = "Queued"
	Processing State = "Processing"
	Completed  State = "Completed"
	Failed     State = "Failed"
)

var transitions = map[State][]State{
	Pending:    {Queued, Processing},
	Queued:     {Processing, Pending},
	Processing: {Completed, Failed},
}

func CanTransition(from, to State) bool {
	for _, next := range transitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

type Level string

const (
	LevelAAA  Level = "AAA"
	LevelAA   Level = "AA"
	LevelFail Level = "Fail"
)

type Input struct {
	Foreground string  `json:"foreground"`
	Background string  `json:"background"`
	PointSize  float64 `json:"point_size"`
	Bold       bool    `json:"bold"`
}

type Result struct {
	Ratio     float64 `json:"ratio"`
	LargeText bool    `json:"large_text"`
	PassAA    bool    `json:"pass_aa"`
	PassAAA   bool    `json:"pass_aaa"`
	Level     Level   `json:"level"`
}

type Task struct {
	ID     string
	Input  Input
	State  State
	Result *Result
	Error  string
}

func (t Task) clone() Task {
	if t.Result != nil {
		r := *t.Result
		t.Result = &r
	}
	return t
}
