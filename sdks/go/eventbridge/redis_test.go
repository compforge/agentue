package eventbridge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/compforge/agentue/sdks/go/ui"
	"github.com/redis/go-redis/v9"
)

func TestRedisKeySuffixes(t *testing.T) {
	for _, tc := range []struct{ prefix, id, base string }{
		{"", "opaque-id", "agentue:runner:opaque-id"},
		{"", "tenant:{conversation}/output%1", "agentue:runner:tenant:{conversation}/output%1"},
		{"example:agentue", "message/123", "example:agentue:message/123"},
	} {
		bridge := NewRedis(nil, RedisOptions{KeyPrefix: tc.prefix})
		if got := bridge.stateKey(tc.id); got != tc.base+":state" {
			t.Fatalf("state key for %q = %q", tc.id, got)
		}
		if got := bridge.streamKey(tc.id); got != tc.base+":events" {
			t.Fatalf("events key for %q = %q", tc.id, got)
		}
	}
}

func TestRedisDefaultPrefix(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	producer := NewRedis(client, RedisOptions{})
	consumer := NewRedis(client, RedisOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	const taskID = "message/123"
	const baseKey = "agentue:runner:message/123"
	start := mustEvent(t, ui.Event{
		Op: ui.OpStart, Seq: 1,
		Model: map[string]any{"version": "1.0", "biz": "chat", "meta": map[string]any{}, "blocks": []any{}},
	})
	if err := producer.Initialize(ctx, taskID, json.RawMessage(`{"version":"1.0"}`), start, 1); err != nil {
		t.Fatal(err)
	}
	if !server.Exists(baseKey+":state") || !server.Exists(baseKey+":events") || len(server.Keys()) != 2 {
		t.Fatalf("Redis keys = %v", server.Keys())
	}
	if state, err := consumer.State(ctx, taskID); err != nil || state.LastSeq != 1 {
		t.Fatalf("State = %#v, %v", state, err)
	}
	if events, err := consumer.Read(ctx, taskID, "0-0"); err != nil || len(events) != 1 {
		t.Fatalf("Read = %#v, %v", events, err)
	}
	if err := producer.Delete(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if keys := server.Keys(); len(keys) != 0 {
		t.Fatalf("keys after Delete = %v", keys)
	}
}

func TestRedisLongClient(t *testing.T) {
	server := miniredis.RunT(t)
	primary := redis.NewClient(&redis.Options{Addr: server.Addr()})
	reader := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = primary.Close() })
	t.Cleanup(func() { _ = reader.Close() })
	bridge := NewRedis(primary, RedisOptions{LongClient: reader})
	ctx := t.Context()
	const id = "task"
	if err := bridge.Initialize(ctx, id, nil, json.RawMessage(`"start"`), 0); err != nil {
		t.Fatal(err)
	}
	if events, err := bridge.Read(ctx, id, "0-0"); err != nil || len(events) != 1 {
		t.Fatalf("initial read = %v, %v", events, err)
	}

	// Losing the blocking read pool must leave the producer and replay history usable.
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.Read(ctx, id, "0-0"); !errors.Is(err, redis.ErrClosed) {
		t.Fatalf("read after closing reader = %v, want redis.ErrClosed", err)
	}
	cursor, err := bridge.Publish(ctx, id, json.RawMessage(`"delta"`), 1)
	if err != nil {
		t.Fatal(err)
	}
	if events, err := bridge.EventsThrough(ctx, id, cursor); err != nil || len(events) != 2 {
		t.Fatalf("history = %v, %v", events, err)
	}
	if state, err := bridge.State(ctx, id); err != nil || state.LastCursor != cursor {
		t.Fatalf("state = %v, %v", state, err)
	}
}

func TestRedisAcrossInstances(t *testing.T) {
	server := miniredis.RunT(t)
	clientA := redis.NewClient(&redis.Options{Addr: server.Addr()})
	clientB := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = clientA.Close() })
	t.Cleanup(func() { _ = clientB.Close() })

	options := RedisOptions{KeyPrefix: "test", ReadBlock: time.Millisecond, TaskTTL: time.Hour}
	bridgeA := NewRedis(clientA, options)
	bridgeB := NewRedis(clientB, options)
	ctx := context.Background()
	start := mustEvent(t, ui.Event{
		Op: ui.OpStart, Seq: 1,
		Model: map[string]any{"version": "1.0", "biz": "chat", "meta": map[string]any{}, "blocks": []any{}},
	})
	if err := bridgeA.Initialize(ctx, "task-1", json.RawMessage(`{"version":"1.0"}`), start, 1); err != nil {
		t.Fatal(err)
	}

	appendEvent := mustEvent(t, ui.Event{
		Op: ui.OpAppend, Seq: 2, Mask: "block.content",
		Block: map[string]any{"id": "answer", "type": "text", "content": "hello"},
	})
	cursor, err := bridgeA.Publish(ctx, "task-1", appendEvent, 2)
	if err != nil {
		t.Fatal(err)
	}
	duplicateCursor, err := bridgeB.Publish(ctx, "task-1", appendEvent, 2)
	if err != nil {
		t.Fatal(err)
	}
	if duplicateCursor != cursor {
		t.Fatalf("idempotent publish returned cursor %q, want %q", duplicateCursor, cursor)
	}
	if _, err := bridgeB.Publish(ctx, "task-1", mustEvent(t, ui.End(2)), 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate sequence error = %v, want ErrConflict", err)
	}

	events, err := bridgeB.Read(ctx, "task-1", "0-0")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Cursor != cursor {
		t.Fatalf("events = %#v, want start and append", events)
	}
	state, err := bridgeB.State(ctx, "task-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.LastSeq != 2 || state.LastCursor != cursor || state.Status != StatusRunning {
		t.Fatalf("unexpected state: %#v", state)
	}
}

func TestReplayerResumesWithSnapshotAcrossInstances(t *testing.T) {
	server := miniredis.RunT(t)
	clientA := redis.NewClient(&redis.Options{Addr: server.Addr()})
	clientB := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = clientA.Close() })
	t.Cleanup(func() { _ = clientB.Close() })

	options := RedisOptions{KeyPrefix: "test", ReadBlock: time.Millisecond}
	producer := NewRedis(clientA, options)
	consumer := NewRedis(clientB, options)
	ctx := context.Background()
	start := mustEvent(t, ui.Event{
		Op: ui.OpStart, Seq: 1,
		Model: map[string]any{"version": "1.0", "biz": "chat", "meta": map[string]any{}, "blocks": []any{}},
	})
	if err := producer.Initialize(ctx, "task-1", json.RawMessage(`{"version":"1.0"}`), start, 1); err != nil {
		t.Fatal(err)
	}
	set := mustEvent(t, ui.Event{
		Op: ui.OpSet, Seq: 2,
		Block: map[string]any{"id": "answer", "type": "text", "content": "hello"},
	})
	resumeCursor, err := producer.Publish(ctx, "task-1", set, 2)
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := mustEvent(t, ui.Event{
		Op: ui.OpAppend, Seq: 3, Mask: "block.content",
		Block: map[string]any{"id": "answer", "type": "text", "content": " world"},
	})
	if _, err := producer.Publish(ctx, "task-1", appendEvent, 3); err != nil {
		t.Fatal(err)
	}
	end := mustEvent(t, ui.End(4))
	if _, err := producer.Publish(ctx, "task-1", end, 4); err != nil {
		t.Fatal(err)
	}
	if err := producer.MarkTerminal(ctx, "task-1", StatusCompleted); err != nil {
		t.Fatal(err)
	}
	if duplicateCursor, err := producer.Publish(ctx, "task-1", end, 4); err != nil || duplicateCursor == "" {
		t.Fatalf("terminal event retry: cursor=%q error=%v", duplicateCursor, err)
	}

	var deliveries []Delivery
	err = (Replayer{Bridge: consumer, PingInterval: time.Millisecond}).Stream(
		ctx, "task-1", resumeCursor,
		func(delivery Delivery) error {
			deliveries = append(deliveries, delivery)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 3 {
		t.Fatalf("got %d deliveries, want reconstructed start, append, and end", len(deliveries))
	}
	first, err := ui.Parse(deliveries[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	if first.Op != ui.OpStart || first.Seq != 2 || first.Model["blocks"].([]any)[0].(map[string]any)["content"] != "hello" {
		t.Fatalf("unexpected reconstructed start: %#v", first)
	}
	last, err := ui.Parse(deliveries[len(deliveries)-1].Data)
	if err != nil {
		t.Fatal(err)
	}
	if last.Op != ui.OpEnd {
		t.Fatalf("last event = %q, want end", last.Op)
	}
}

func mustEvent(t *testing.T, event ui.Event) json.RawMessage {
	t.Helper()
	data, err := event.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// An invalid proposal must leave both cancellation and later completion available.
func TestBeginCompletionValidatesOutcome(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	b := NewRedis(client, RedisOptions{})
	ctx := t.Context()
	if err := b.Initialize(ctx, "task", nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := b.BeginCompletion(ctx, "task", StatusRunning); err == nil {
		t.Fatal("accepted a nonterminal outcome")
	}
	if _, err := b.RequestCancel(ctx, "task"); err != nil {
		t.Fatal(err)
	}
	for _, proposal := range []Status{StatusCompleted, StatusFailed} {
		status, err := b.BeginCompletion(ctx, "task", proposal)
		if err != nil || status != StatusCancelled {
			t.Fatalf("BeginCompletion = %q, %v", status, err)
		}
	}
	state, err := b.State(ctx, "task")
	if err != nil || state.Status != StatusRunning {
		t.Fatalf("before durable completion: %+v, %v", state, err)
	}
}
