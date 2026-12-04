package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/compforge/agentue/sdks/go/eventbridge"
)

// Callbacks bind an execution to the host's durable state and event format.
// PreStart finishes before Start returns. Execute runs on the runner's context.
// Complete must persist the final outcome before the bridge is marked terminal.
type Callbacks struct {
	PreStart func(context.Context) error
	Prepare  func(context.Context) error
	Execute  func(context.Context, func(json.RawMessage, uint64) error) error
	Complete func(context.Context, eventbridge.Status, error) error
}

// ExecutionBridge provides the producer operations used by Runner.
type ExecutionBridge interface {
	Initialize(context.Context, string, json.RawMessage, json.RawMessage, uint64) error
	Delete(context.Context, string) error
	State(context.Context, string) (eventbridge.State, error)
	Publish(context.Context, string, json.RawMessage, uint64) (string, error)
	RequestCancel(context.Context, string) (eventbridge.Status, error)
	BeginCompletion(context.Context, string, eventbridge.Status) (eventbridge.Status, error)
	MarkTerminal(context.Context, string, eventbridge.Status) error
}

type Runner struct {
	bridge  ExecutionBridge
	ctx     context.Context
	stop    context.CancelFunc
	mu      sync.Mutex
	closed  bool
	workers sync.WaitGroup
}

func New(bridge ExecutionBridge) *Runner {
	ctx, stop := context.WithCancel(context.Background())
	return &Runner{bridge: bridge, ctx: ctx, stop: stop}
}

// Close stops local producers and waits for their completion callbacks. A reader
// leaving a stream does not call Close or cancel the producer.
func (r *Runner) Close() {
	r.mu.Lock()
	r.closed = true
	r.stop()
	r.mu.Unlock()
	r.workers.Wait()
}

func (r *Runner) Start(ctx context.Context, id string, model, start json.RawMessage, seq uint64, cb Callbacks) error {
	if id == "" || cb.Execute == nil || cb.Complete == nil {
		return errors.New("task ID, Execute and Complete are required")
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("runner closed")
	}
	r.workers.Add(1)
	r.mu.Unlock()
	if err := r.bridge.Initialize(ctx, id, model, start, seq); err != nil {
		r.workers.Done()
		return err
	}
	if cb.PreStart != nil {
		if err := callPhase(func() error { return cb.PreStart(ctx) }); err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			defer r.workers.Done()
			return errors.Join(err, r.bridge.Delete(cleanup, id))
		}
	}
	go func() {
		defer r.workers.Done()
		if err := r.execute(id, cb); err != nil {
			slog.Error("event runner failed", "task_id", id, "error", err)
		}
	}()
	return nil
}

func (r *Runner) execute(id string, cb Callbacks) error {
	ctx, cancel := context.WithCancel(r.ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				state, err := r.bridge.State(ctx, id)
				if err != nil || state.CancelRequested {
					cancel()
					return
				}
			}
		}
	}()
	err := callPhase(func() error {
		if cb.Prepare != nil {
			if err := cb.Prepare(ctx); err != nil {
				return err
			}
		}
		return cb.Execute(ctx, func(data json.RawMessage, seq uint64) error {
			_, err := r.bridge.Publish(ctx, id, data, seq)
			return err
		})
	})
	cancel()
	<-watched
	status := eventbridge.StatusCompleted
	if err != nil {
		status = eventbridge.StatusFailed
	}
	final, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	chosen, claimErr := r.bridge.BeginCompletion(final, id, status)
	if claimErr != nil {
		chosen = eventbridge.StatusFailed
	}
	if finishErr := callPhase(func() error { return cb.Complete(final, chosen, errors.Join(err, claimErr)) }); finishErr != nil {
		return errors.Join(claimErr, finishErr)
	}
	return errors.Join(claimErr, r.bridge.MarkTerminal(final, id, chosen))
}

func callPhase(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("execution callback panic: %v", p)
		}
	}()
	return f()
}

// Cancel is cooperative. A running result means the producer is finalizing or
// will observe the request. Only a terminal result guarantees completion.
func (r *Runner) Cancel(ctx context.Context, id string) (eventbridge.Status, error) {
	return r.bridge.RequestCancel(ctx, id)
}
