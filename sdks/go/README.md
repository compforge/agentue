# AgentUE Go SDK

The Go SDK contains small, independently usable packages:

- `codemode` runs JavaScript against a host-supplied set of tools.
- `ui` implements AgentUE events, validation, and deterministic reduction.
- `eventbridge` stores task timelines in Redis Streams and supports resumable delivery.
- `runner` executes background callbacks and coordinates cancellation and completion.
- `storage` provides `Frame` / `Unframe` helpers for bounded physical storage of
  large logical blocks. See [storage framing](../../docs/storage.md).

The Go `runner.Runner` owns background execution. `Start` initializes the stream
and calls `PreStart` before returning; `Prepare` and `Execute` run on a
service-owned context. `Complete` commits the durable outcome before it
becomes terminal in Redis. `Cancel` can be called from another instance and
`Close` waits for local producers. Callbacks must honor context cancellation.
Applications can publish their own JSON events and use `eventbridge.Bridge.Read` for
delivery, or publish AgentUE patch events and use `eventbridge.Replayer` to reconstruct them.
Python additionally provides heartbeat scanning and takeover after process loss.

The Redis bridge accepts an existing `redis.UniversalClient`; the application
owns connection configuration and shutdown. This keeps AgentUE independent of
the host service's Redis topology while allowing separate producer and consumer
instances to share one task timeline.

To reserve connections for publishing and task control, set
`eventbridge.RedisOptions.LongClient` to a second client with its own pool pointing
to the same Redis database. Only `Read` (blocking XREAD) uses this client.
`EventsThrough` (XRANGE), state reads, and writes use the primary client.
The application closes both clients. With the option omitted, all operations
share the primary client.

```go
bridge := eventbridge.NewRedis(redisClient, eventbridge.RedisOptions{
    KeyPrefix: "myapp:agentue",
    TaskTTL:   24 * time.Hour,
})

replayer := eventbridge.Replayer{Bridge: bridge}
err := replayer.Stream(ctx, taskID, lastEventID, func(event eventbridge.Delivery) error {
    return writeSSE(event.Cursor, event.Data)
})
```

Hosts with their own executor can use the bridge directly. To run callbacks with the SDK,
pass the same bridge to `runner.New(bridge)` and call `Close` during shutdown.

Applications retain ownership of task creation, authorization, durable business
state, and HTTP routing. AgentUE owns the event protocol, Redis delivery state,
and reconstruction of a full `start` model when a client resumes.

`KeyPrefix` defaults to `agentue:runner`; a caller-supplied prefix replaces that
default. Redis keys are `<KeyPrefix>:<taskID>:state` and
`<KeyPrefix>:<taskID>:events`. The task ID is opaque and can carry a host-defined
identity such as `message/123`. Producers and consumers must use the same prefix
and task ID. The `:state` and `:events` suffixes describe this Redis implementation,
not an AgentUE protocol requirement.

## Optional stream addressing

Set `event.StreamID = "message-123"` to address a logical stream, or leave it empty
for single-stream use. When multiplexing, route by StreamID before calling
`ui.Apply`; each stream keeps its own snapshot and sequence.
Runner/Replayer still operates on one stored timeline; a host can attach StreamID
to its deliveries, including reconstructed snapshots, when aggregating them.
See [logical stream addressing](../../spec/protocol.md#42-optional-logical-stream-addressing).

## Reference blocks

Protocol 1.1 accepts a mixed ordered list of inline `{id, type, ...}` blocks and
reference `{id, ref}` blocks. Existing 1.0 inline snapshots remain readable.
`ref` is an opaque key interpreted by the application selected by `biz`; reference
blocks carry no `type` or body. Whole-block `set` creates or replaces either form.
The application must load and check the referenced block's ID before field-level
`set` or `append`; the pure reducer rejects unresolved targets without loading.
See the [protocol](../../spec/protocol.md#34-reference-blocks) for the full contract.

Use `ui.ProtocolVersion` for new models. `ui.ValidateBlock` accepts either block
form; `ui.ValidateModel` checks model versions and unique block IDs. These checks
also run when parsing or applying a `start` event; whole-block `set` validates its
block representation. Blocks remain JSON maps, as in the existing Go API.

## Code Mode

Import `github.com/compforge/agentue/sdks/go/codemode`. Call `codemode.New` once and reuse the sandbox. Each call to `Run` creates an isolated QuickJS/WASM instance. The host supplies the model's tool descriptions and binds names to its existing authorized dispatcher. A tool takes JSON arguments and returns JSON; a Go error rejects its JavaScript promise.

```go
sandbox, err := codemode.New(ctx, codemode.Limits{MaxParallel: 4})
if err != nil {
    return err
}
defer sandbox.Close(context.Background())

result, err := sandbox.Run(ctx, codemode.Request{
    CallID: "review-1",
    Tools:  map[string]codemode.Tool{"search": search, "read": read},
    Script: `const hits = await tools.search({symbol: "Retry"});
             if (!hits.length) return [];
             const lines = await tools.read(hits[0]);
             return {path: hits[0].path, lines};`,
})
```

Record `result.Calls` on success and failure. Each record identifies the parent and the host invocation, status, and elapsed time including queueing. Only `result.Output` and `result.Truncated` belong in the next model request. Output is the JSON encoding of the script's return value. An oversized return keeps a UTF-8 prefix and sets `Truncated`; treat that prefix as display text. Intermediate tool results stay inside the execution.

By default one script has 30 seconds, 64 tool calls, one active callback and 32 KiB of final output. Adjust these with `Limits`. Independent calls can overlap via `Promise.all` when the host raises `MaxParallel`; use explicit `await` for ordered operations. Each run has a 16 MiB JS heap and a 64 MiB WASM memory ceiling. Host callbacks must respect their context and bound the size of data they return. Cancellation stops guest execution and signals outstanding callbacks. Effects of completed callbacks remain the host's responsibility.
