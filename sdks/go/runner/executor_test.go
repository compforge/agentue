package runner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/compforge/agentue/sdks/go/eventbridge"
	"github.com/redis/go-redis/v9"
)

func TestRunnerDisconnectAndCancel(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	b := eventbridge.NewRedis(client, eventbridge.RedisOptions{})
	// Give the worker only the producer operations.
	worker := New(struct{ ExecutionBridge }{b})
	defer worker.Close()
	remote := New(eventbridge.NewRedis(client, eventbridge.RedisOptions{}))
	defer remote.Close()
	req, disconnect := context.WithCancel(context.Background())
	ready := make(chan struct{})
	outcome := make(chan eventbridge.Status, 1)
	gate := make(chan struct{})
	defer close(gate)
	err := worker.Start(req, "abc", nil, json.RawMessage(`{}`), 0, Callbacks{
		Execute: func(ctx context.Context, _ func(json.RawMessage, uint64) error) error {
			close(ready)
			<-ctx.Done()
			return ctx.Err()
		},
		Complete: func(ctx context.Context, s eventbridge.Status, _ error) error {
			outcome <- s
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-ready
	disconnect()
	select {
	case <-outcome:
		t.Fatal("reader cancellation stopped execution")
	case <-time.After(20 * time.Millisecond):
	}
	if status, err := remote.Cancel(context.Background(), "abc"); err != nil || status != eventbridge.StatusRunning {
		t.Fatalf("cancel = %s, %v", status, err)
	}
	select {
	case s := <-outcome:
		if s != eventbridge.StatusCancelled {
			t.Fatal(s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel not observed")
	}
	state, err := b.State(context.Background(), "abc")
	if err != nil || state.Status.Terminal() {
		t.Fatalf("completion not yet committed: %+v, %v", state, err)
	}
	gate <- struct{}{}
	worker.Close()
	if status, err := remote.Cancel(context.Background(), "abc"); err != nil || status != eventbridge.StatusCancelled {
		t.Fatalf("repeat cancel = %s, %v", status, err)
	}
}

func TestRunnerFailedPreStart(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	b := eventbridge.NewRedis(client, eventbridge.RedisOptions{})
	r := New(b)
	defer r.Close()
	err := r.Start(context.Background(), "absent", nil, nil, 0, Callbacks{
		PreStart: func(context.Context) error { return errors.New("write failed") },
		Execute:  func(context.Context, func(json.RawMessage, uint64) error) error { t.Fatal("started"); return nil },
		Complete: func(context.Context, eventbridge.Status, error) error { t.Fatal("completed"); return nil },
	})
	if err == nil {
		t.Fatal("missing pre-start error")
	}
	if _, err = b.State(context.Background(), "absent"); !errors.Is(err, eventbridge.ErrNotFound) {
		t.Fatal(err)
	}
}
