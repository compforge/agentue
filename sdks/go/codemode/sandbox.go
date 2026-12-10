// Package codemode runs JavaScript that can compose a host's explicitly granted tools.
package codemode

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/iota-uz/kafig/kafig-go"
)

// Limits apply to each Run. Zero selects the documented default.
type Limits struct {
	Timeout        time.Duration // default 30s, including tool calls
	MaxParallel    int           // default 1 active host tool
	MaxCalls       int           // default 64 per script, including failures
	MaxOutputBytes int           // default 32 KiB of model-visible output
}

// Sandbox shares the compiled engine across runs. Each Run owns a fresh JS heap.
type Sandbox struct {
	engine *kafig.Runtime
	limits Limits
}

func New(ctx context.Context, limits Limits) (*Sandbox, error) {
	if limits.Timeout < 0 || limits.MaxParallel < 0 || limits.MaxCalls < 0 || limits.MaxOutputBytes < 0 {
		return nil, errors.New("codemode limits must be non-negative")
	}
	if limits.Timeout == 0 {
		limits.Timeout = 30 * time.Second
	}
	if limits.MaxParallel == 0 {
		limits.MaxParallel = 1
	}
	if limits.MaxCalls == 0 {
		limits.MaxCalls = 64
	}
	if limits.MaxOutputBytes == 0 {
		limits.MaxOutputBytes = 32 << 10
	}
	engine, err := kafig.New(ctx, kafig.WithWASMMemoryLimitPages(1024))
	if err != nil {
		return nil, err
	}
	return &Sandbox{engine: engine, limits: limits}, nil
}

// Close releases the compiled engine after all runs have finished.
func (s *Sandbox) Close(ctx context.Context) error { return s.engine.Close(ctx) }

// Tool is the host's normal authorized dispatch path. It must honor ctx and
// return valid JSON (nil denotes null). The host owns validation and policy.
type Tool func(ctx context.Context, call Call, args json.RawMessage) (json.RawMessage, error)

type Request struct {
	CallID string // outer tool-call ID, supplied by the caller for tracing
	Script string // async function body; return the JSON value the model should see
	Tools  map[string]Tool
}

// Call identifies one invocation within its parent, including parallel invocations of the same tool.
type Call struct {
	ParentID string
	ID       int
	Name     string
}

type CallRecord struct {
	Call
	Status   string // ok, error, or canceled
	Duration time.Duration
}

type Result struct {
	Output    string // serialized JSON, or a UTF-8 prefix when Truncated
	Truncated bool
	Calls     []CallRecord `json:"-"` // host-only; includes calls from failed scripts
}

//go:embed tools.js
var bootstrap string

// Run evaluates the script with a bounded lifetime. Only its return value enters Output.
// +spec=Nested calls use the supplied host dispatch. Tool results remain private to the script until returned.
func (s *Sandbox) Run(ctx context.Context, req Request) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.Timeout)
	defer cancel()
	trace := newCallTrace(req.CallID, min(s.limits.MaxCalls, s.limits.MaxParallel))
	router := kafig.NewRPCRouter()
	names := make([]string, 0, len(req.Tools))
	for name, tool := range req.Tools {
		if tool == nil || name == "" {
			return Result{}, fmt.Errorf("invalid codemode tool %q", name)
		}
		names = append(names, name)
		router.WithAsync(name, func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
			return trace.invoke(ctx, name, tool, args)
		})
	}
	slices.Sort(names)
	instance, err := s.engine.Instance(ctx, kafig.WithRouter(router), kafig.WithJSMemoryLimit(16<<20))
	if err != nil {
		return Result{}, err
	}
	defer instance.Close(context.WithoutCancel(ctx))
	toolNames, _ := json.Marshal(names)
	setup := fmt.Sprintf("(%s)(%s, %d)", bootstrap, toolNames, s.limits.MaxCalls)
	if _, err := instance.Eval(ctx, setup); err != nil {
		return Result{}, err
	}
	// A function body isolates declarations and supports early return and top-level await.
	raw, err := instance.Eval(ctx, "await (async () => {\n"+req.Script+"\n})()", kafig.WithAsync())
	cancel()
	result := Result{Calls: trace.finish()}
	if err != nil {
		return result, err
	}
	if raw == nil {
		return result, errors.New("codemode script ended without settling its result")
	}
	result.Truncated = len(raw) > s.limits.MaxOutputBytes
	if result.Truncated {
		raw = raw[:s.limits.MaxOutputBytes]
	}
	result.Output = strings.ToValidUTF8(string(raw), "")
	return result, nil
}
