package eventbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// RedisKeyFormat combines KeyPrefix, the opaque task ID, and a storage suffix.
	RedisKeyFormat = "%s:%s:%s"

	// RedisStateKeySuffix and RedisEventsKeySuffix identify this bridge's storage
	// purposes, not AgentUE protocol requirements. The host's stream identity is
	// opaque; the bridge does not prescribe its business fields or structure.
	RedisStateKeySuffix  = "state"
	RedisEventsKeySuffix = "events"

	defaultKeyPrefix = "agentue:runner"
	defaultTaskTTL   = 24 * time.Hour
	defaultReadBlock = time.Second
	defaultReadCount = 100
)

var initializeScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  return redis.error_reply('AGENTUE_CONFLICT')
end
local cursor = redis.call('XADD', KEYS[2], '*', 'event', ARGV[4])
redis.call('HSET', KEYS[1],
  'status', ARGV[1],
  'last_seq', ARGV[2],
  'initial_model', ARGV[3],
  'last_event', ARGV[4],
  'last_cursor', cursor)
redis.call('EXPIRE', KEYS[1], ARGV[5])
redis.call('EXPIRE', KEYS[2], ARGV[5])
return cursor
`)

var publishScript = redis.NewScript(`
local status = redis.call('HGET', KEYS[1], 'status')
if not status then
  return redis.error_reply('AGENTUE_NOT_FOUND')
end
local last_seq = tonumber(redis.call('HGET', KEYS[1], 'last_seq'))
local seq = tonumber(ARGV[2])
if seq == last_seq and redis.call('HGET', KEYS[1], 'last_event') == ARGV[3] then
  return redis.call('HGET', KEYS[1], 'last_cursor')
end
if status ~= ARGV[1] then
  return redis.error_reply('AGENTUE_CONFLICT')
end
if seq <= last_seq then
  return redis.error_reply('AGENTUE_CONFLICT')
end
local cursor = redis.call('XADD', KEYS[2], '*', 'event', ARGV[3])
redis.call('HSET', KEYS[1], 'last_seq', ARGV[2], 'last_event', ARGV[3], 'last_cursor', cursor)
redis.call('EXPIRE', KEYS[1], ARGV[4])
redis.call('EXPIRE', KEYS[2], ARGV[4])
return cursor
`)

var markTerminalScript = redis.NewScript(`
local current = redis.call('HGET', KEYS[1], 'status')
if not current then
  return redis.error_reply('AGENTUE_NOT_FOUND')
end
if current ~= ARGV[1] and current ~= ARGV[2] then
  return redis.error_reply('AGENTUE_CONFLICT')
end
redis.call('HSET', KEYS[1], 'status', ARGV[2])
redis.call('EXPIRE', KEYS[1], ARGV[3])
redis.call('EXPIRE', KEYS[2], ARGV[3])
return 'OK'
`)

type RedisOptions struct {
	// KeyPrefix namespaces task keys. Empty defaults to "agentue:runner".
	// Redis keys are KeyPrefix + ":" + taskID + ":state" or ":events".
	KeyPrefix string
	TaskTTL   time.Duration
	ReadBlock time.Duration
	ReadCount int64
	// LongClient optionally isolates XREAD BLOCK on a separate pool.
	// Both clients must address the same Redis data and are owned by the caller.
	// When nil, Read uses the client passed to NewRedis.
	LongClient redis.UniversalClient
}

// Redis stores task events and stream state without owning the Redis client.
type Redis struct {
	client  redis.UniversalClient
	options RedisOptions
}

func NewRedis(client redis.UniversalClient, options RedisOptions) *Redis {
	if options.KeyPrefix == "" {
		options.KeyPrefix = defaultKeyPrefix
	}
	if options.TaskTTL <= 0 {
		options.TaskTTL = defaultTaskTTL
	}
	if options.ReadBlock <= 0 {
		options.ReadBlock = defaultReadBlock
	}
	if options.ReadCount <= 0 {
		options.ReadCount = defaultReadCount
	}
	if options.LongClient == nil {
		options.LongClient = client
	}
	return &Redis{client: client, options: options}
}

func (bridge *Redis) Initialize(
	ctx context.Context,
	taskID string,
	initialModel json.RawMessage,
	startEvent json.RawMessage,
	seq uint64,
) error {
	_, err := initializeScript.Run(ctx, bridge.client,
		[]string{bridge.stateKey(taskID), bridge.streamKey(taskID)},
		string(StatusRunning),
		seq,
		string(initialModel),
		string(startEvent),
		bridge.ttlSeconds(),
	).Result()
	if err != nil {
		if containsRedisError(err, "AGENTUE_CONFLICT") {
			return fmt.Errorf("%w: task %q already exists", ErrConflict, taskID)
		}
		return fmt.Errorf("initialize event stream %q: %w", taskID, err)
	}
	return nil
}

func (bridge *Redis) Delete(ctx context.Context, taskID string) error {
	if err := bridge.client.Del(ctx, bridge.stateKey(taskID), bridge.streamKey(taskID)).Err(); err != nil {
		return fmt.Errorf("delete event stream %q: %w", taskID, err)
	}
	return nil
}

func (bridge *Redis) State(ctx context.Context, taskID string) (State, error) {
	values, err := bridge.client.HGetAll(ctx, bridge.stateKey(taskID)).Result()
	if err != nil {
		return State{}, fmt.Errorf("read event stream %q: %w", taskID, err)
	}
	if len(values) == 0 {
		return State{}, fmt.Errorf("%w: task %q", ErrNotFound, taskID)
	}
	lastSeq, err := strconv.ParseUint(values["last_seq"], 10, 64)
	if err != nil {
		return State{}, fmt.Errorf("decode event stream %q sequence: %w", taskID, err)
	}
	return State{
		CancelRequested: values["cancel_requested"] == "1",
		TaskID:          taskID, Status: Status(values["status"]), LastSeq: lastSeq,
		LastCursor: values["last_cursor"], InitialModel: json.RawMessage(values["initial_model"]),
	}, nil
}

func (bridge *Redis) Publish(
	ctx context.Context,
	taskID string,
	event json.RawMessage,
	seq uint64,
) (string, error) {
	value, err := publishScript.Run(ctx, bridge.client,
		[]string{bridge.stateKey(taskID), bridge.streamKey(taskID)},
		string(StatusRunning),
		seq,
		string(event),
		bridge.ttlSeconds(),
	).Result()
	if err != nil {
		switch {
		case containsRedisError(err, "AGENTUE_NOT_FOUND"):
			return "", fmt.Errorf("%w: task %q", ErrNotFound, taskID)
		case containsRedisError(err, "AGENTUE_CONFLICT"):
			return "", fmt.Errorf("%w: task %q sequence %d", ErrConflict, taskID, seq)
		default:
			return "", fmt.Errorf("publish event for task %q: %w", taskID, err)
		}
	}
	return text(value), nil
}

func (bridge *Redis) EventsThrough(ctx context.Context, taskID, end string) ([]StoredEvent, error) {
	if end == "" {
		end = "+"
	}
	values, err := bridge.client.XRange(ctx, bridge.streamKey(taskID), "-", end).Result()
	if err != nil {
		return nil, fmt.Errorf("range events for task %q: %w", taskID, err)
	}
	return storedEvents(values), nil
}

func (bridge *Redis) Read(ctx context.Context, taskID, after string) ([]StoredEvent, error) {
	if after == "" {
		after = "0-0"
	}
	values, err := bridge.options.LongClient.XRead(ctx, &redis.XReadArgs{
		Streams: []string{bridge.streamKey(taskID), after},
		Count:   bridge.options.ReadCount, Block: bridge.options.ReadBlock,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read events for task %q: %w", taskID, err)
	}
	var result []StoredEvent
	for _, stream := range values {
		result = append(result, storedEvents(stream.Messages)...)
	}
	return result, nil
}

func (bridge *Redis) MarkTerminal(ctx context.Context, taskID string, status Status) error {
	if !status.Terminal() {
		return fmt.Errorf("invalid terminal status %q", status)
	}
	_, err := markTerminalScript.Run(ctx, bridge.client,
		[]string{bridge.stateKey(taskID), bridge.streamKey(taskID)},
		string(StatusRunning),
		string(status),
		bridge.ttlSeconds(),
	).Result()
	if err != nil {
		switch {
		case containsRedisError(err, "AGENTUE_NOT_FOUND"):
			return fmt.Errorf("%w: task %q", ErrNotFound, taskID)
		case containsRedisError(err, "AGENTUE_CONFLICT"):
			return fmt.Errorf("%w: task %q is already terminal", ErrConflict, taskID)
		default:
			return fmt.Errorf("mark task %q terminal: %w", taskID, err)
		}
	}
	return nil
}

func (bridge *Redis) stateKey(taskID string) string {
	return bridge.redisKey(taskID, RedisStateKeySuffix)
}

func (bridge *Redis) streamKey(taskID string) string {
	return bridge.redisKey(taskID, RedisEventsKeySuffix)
}

func (bridge *Redis) redisKey(taskID, suffix string) string {
	return fmt.Sprintf(RedisKeyFormat, bridge.options.KeyPrefix, taskID, suffix)
}

func (bridge *Redis) ttlSeconds() int64 {
	seconds := int64(bridge.options.TaskTTL / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func storedEvents(values []redis.XMessage) []StoredEvent {
	result := make([]StoredEvent, 0, len(values))
	for _, value := range values {
		data, exists := value.Values["event"]
		if !exists {
			continue
		}
		result = append(result, StoredEvent{Cursor: value.ID, Data: json.RawMessage(text(data))})
	}
	return result
}

func text(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case []byte:
		return string(value)
	default:
		return fmt.Sprint(value)
	}
}

func containsRedisError(err error, value string) bool {
	return err != nil && strings.Contains(err.Error(), value)
}

// Serialize cancellation and outcome selection across instances. Completion
// remains invisible to readers until the host's durable callback succeeds.
var executionControlScript = redis.NewScript(`
local status = redis.call('HGET', KEYS[1], 'status')
if not status then return redis.error_reply('AGENTUE_NOT_FOUND') end
if status ~= 'running' then return status end
local finishing = redis.call('HGET', KEYS[1], 'finishing')
if ARGV[1] == 'cancel' then
  if not finishing then redis.call('HSET', KEYS[1], 'cancel_requested', '1') end
  return status
end
if finishing then return finishing end
local outcome = ARGV[2]
if redis.call('HGET', KEYS[1], 'cancel_requested') == '1' then outcome = 'cancelled' end
redis.call('HSET', KEYS[1], 'finishing', outcome)
return outcome
`)

func (b *Redis) executionControl(ctx context.Context, id, operation string, status Status) (Status, error) {
	s, err := executionControlScript.Run(ctx, b.client, []string{b.stateKey(id)}, operation, string(status)).Text()
	if err != nil && containsRedisError(err, "AGENTUE_NOT_FOUND") {
		return "", ErrNotFound
	}
	return Status(s), err
}

// RequestCancel records a cooperative stop if completion has not begun.
func (b *Redis) RequestCancel(ctx context.Context, id string) (Status, error) {
	return b.executionControl(ctx, id, "cancel", "")
}

// BeginCompletion atomically chooses the terminal outcome, honoring an earlier
// cancellation. Readers observe that outcome once the host calls MarkTerminal.
func (b *Redis) BeginCompletion(ctx context.Context, id string, status Status) (Status, error) {
	if !status.Terminal() {
		return "", fmt.Errorf("invalid terminal status %q", status)
	}
	return b.executionControl(ctx, id, "complete", status)
}
