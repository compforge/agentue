package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

type entry struct {
	CallRecord
	start time.Time
}

type callTrace struct {
	parent  string
	slots   chan struct{}
	mu      sync.Mutex
	entries []*entry
	closed  bool
}

func newCallTrace(parent string, parallel int) *callTrace {
	return &callTrace{parent: parent, slots: make(chan struct{}, parallel)}
}

func (t *callTrace) invoke(ctx context.Context, name string, tool Tool, args json.RawMessage) (value json.RawMessage, err error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, context.Canceled
	}
	e := &entry{start: time.Now(), CallRecord: CallRecord{Call: Call{ParentID: t.parent, ID: len(t.entries) + 1, Name: name}}}
	t.entries = append(t.entries, e)
	t.mu.Unlock()
	status := "error"
	defer func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if e.Status == "" {
			e.Status = status
			e.Duration = time.Since(e.start)
		}
	}()
	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-ctx.Done():
		status = "canceled"
		return nil, ctx.Err()
	}
	if err = ctx.Err(); err != nil {
		status = "canceled"
		return nil, err
	}
	value, err = tool(ctx, e.Call, args)
	switch {
	case ctx.Err() != nil:
		status = "canceled"
		return nil, ctx.Err()
	case err != nil:
		return nil, err
	case value != nil && !json.Valid(value):
		return nil, errors.New("codemode tool returned invalid JSON")
	}
	status = "ok"
	return value, nil
}

// Late callbacks can observe cancellation after the VM has already stopped.
// Freeze the host-visible snapshot without waiting for an uncooperative tool.
func (t *callTrace) finish() []CallRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	records := make([]CallRecord, 0, len(t.entries))
	for _, e := range t.entries {
		if e.Status == "" {
			e.Status = "canceled"
			e.Duration = time.Since(e.start)
		}
		records = append(records, e.CallRecord)
	}
	return records
}
