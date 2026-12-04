// Package eventbridge stores task event timelines and replays them to readers.
package eventbridge

import (
	"context"
	"encoding/json"
	"errors"
)

var (
	ErrNotFound = errors.New("event stream not found")
	ErrConflict = errors.New("event stream conflict")
)

type Status string

const (
	StatusCancelled Status = "cancelled"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

func (status Status) Terminal() bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

type State struct {
	CancelRequested bool
	TaskID          string
	Status          Status
	LastSeq         uint64
	LastCursor      string
	InitialModel    json.RawMessage
}

type StoredEvent struct {
	Cursor string
	Data   json.RawMessage
}

type Bridge interface {
	Initialize(context.Context, string, json.RawMessage, json.RawMessage, uint64) error
	Delete(context.Context, string) error
	State(context.Context, string) (State, error)
	Publish(context.Context, string, json.RawMessage, uint64) (string, error)
	EventsThrough(context.Context, string, string) ([]StoredEvent, error)
	Read(context.Context, string, string) ([]StoredEvent, error)
	MarkTerminal(context.Context, string, Status) error
}
