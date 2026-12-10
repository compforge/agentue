package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testSandbox(t *testing.T, limits Limits) *Sandbox {
	t.Helper()
	s, err := New(t.Context(), limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestDependentCalls(t *testing.T) {
	s := testSandbox(t, Limits{})
	result, err := s.Run(t.Context(), Request{CallID: "review-1", Script: `
const matches = await tools.search({});
const evidence = await tools.read({line: matches[0].line});
return evidence.text;`, Tools: map[string]Tool{
		"search": func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`[{"line":9,"debug":"private intermediate"}]`), nil
		},
		"read": func(_ context.Context, call Call, args json.RawMessage) (json.RawMessage, error) {
			if string(args) != `{"line":9}` || call.ParentID != "review-1" {
				return nil, errors.New("bad dispatch")
			}
			return json.RawMessage(`{"text":"evidence"}`), nil
		},
	}})
	if err != nil || result.Output != `"evidence"` || result.Truncated || len(result.Calls) != 2 {
		t.Fatalf("%+v %v", result, err)
	}
	for i, c := range result.Calls {
		if c.ID != i+1 || c.ParentID != "review-1" || c.Status != "ok" || c.Name != []string{"search", "read"}[i] {
			t.Fatal(c)
		}
	}
}

func TestIsolationLimitsAndErrors(t *testing.T) {
	s := testSandbox(t, Limits{MaxCalls: 1, MaxOutputBytes: 6})
	fail := func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("lookup failed")
	}
	res, err := s.Run(t.Context(), Request{Tools: map[string]Tool{"read": fail}, Script: `
globalThis.seen = 1;
try { await tools.read({}); } catch (e) { if (!String(e).includes("lookup failed")) throw e; }
await tools.read({});`})
	if err == nil || !strings.Contains(err.Error(), "call limit") || len(res.Calls) != 1 || res.Calls[0].Status != "error" {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = s.Run(t.Context(), Request{Script: `
if (typeof host !== "undefined" || typeof seen !== "undefined" || tools.read) throw new Error("leaked");
return "文文文";`})
	if err != nil || !res.Truncated || res.Output != "\"文" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestCancellation(t *testing.T) {
	s := testSandbox(t, Limits{Timeout: 120 * time.Millisecond})
	_, err := s.Run(t.Context(), Request{Script: "while (true) {}"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("loop: %v", err)
	}
	stopped := make(chan struct{})
	res, err := s.Run(t.Context(), Request{Script: `return await tools.wait({})`, Tools: map[string]Tool{
		"wait": func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		},
	}})
	if !errors.Is(err, context.DeadlineExceeded) || len(res.Calls) != 1 || res.Calls[0].Status != "canceled" {
		t.Fatalf("%+v %v", res, err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("tool context remained live")
	}
}

func TestParallelCalls(t *testing.T) {
	s := testSandbox(t, Limits{MaxParallel: 2})
	var active, peak atomic.Int32
	both := make(chan struct{})
	result, err := s.Run(t.Context(), Request{Tools: map[string]Tool{
		"read": func(ctx context.Context, _ Call, args json.RawMessage) (json.RawMessage, error) {
			n := active.Add(1)
			defer active.Add(-1)
			if n == 2 && peak.CompareAndSwap(0, 2) {
				close(both)
			}
			if n > 2 {
				return nil, errors.New("too many active calls")
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-both:
				return args, nil
			}
		}}, Script: `return await Promise.all([1,2,3].map(x => tools.read(x)));`})
	if err != nil || result.Output != "[1,2,3]" || peak.Load() != 2 || len(result.Calls) != 3 {
		t.Fatalf("%+v %v", result, err)
	}
}
