package functions

import (
	"errors"
	"time"
)

var (
	// ErrNotFound means that there is no such function, version, secret or execution.
	ErrNotFound = errors.New("not found")
	// ErrConflict means that the active version is no longer the one the change was made against.
	ErrConflict = errors.New("the active version changed")
	// ErrFull means that too many calls of the function already wait.
	ErrFull = errors.New("too many calls wait")
)

// Function is a function as the administration sees it.
type Function struct {
	Name string `json:"name"`
	// ActiveVersion is nil for a function that only has secrets yet.
	ActiveVersion *int      `json:"active_version"`
	Enabled       bool      `json:"enabled"`
	Settings      *Settings `json:"settings"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	Revision      int64     `json:"-"`
}

// Runs tells whether calls of the function are accepted.
func (function Function) Runs() bool { return function.Enabled && function.ActiveVersion != nil }

// Version is one upload.
type Version struct {
	Number    int       `json:"version"`
	Digest    string    `json:"digest"`
	Settings  Settings  `json:"settings"`
	Size      int       `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// Secret is what can be shown of a secret.
type Secret struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// What makes a call.
const (
	TriggerRequest  = "request"
	TriggerAsync    = "async"
	TriggerSchedule = "schedule"
	TriggerEvent    = "event"
)

// The states of an execution.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

// Execution is one recorded call.
type Execution struct {
	ID             string     `json:"id"`
	Function       string     `json:"function"`
	Trigger        string     `json:"trigger"`
	Status         string     `json:"status"`
	Version        *int       `json:"version"`
	Failure        *string    `json:"error"`
	ResponseStatus *int       `json:"response_status"`
	UserID         *string    `json:"user_id"`
	RequestID      *string    `json:"request_id"`
	Cold           *bool      `json:"cold"`
	WaitedMS       *float64   `json:"waited_ms"`
	DurationMS     *float64   `json:"duration_ms"`
	CPUMS          *float64   `json:"cpu_ms"`
	MemoryBytes    *int64     `json:"memory_bytes"`
	Output         *string    `json:"output,omitempty"`
	RunAt          time.Time  `json:"run_at"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at"`
}
