# Axon

[![CLI Tests](https://github.com/miggle711/Axon/actions/workflows/cli-tests.yml/badge.svg)](https://github.com/miggle711/Axon/actions/workflows/cli-tests.yml)
[![Engine & Worker Tests](https://github.com/miggle711/Axon/actions/workflows/engine-worker-tests.yml/badge.svg)](https://github.com/miggle711/Axon/actions/workflows/engine-worker-tests.yml)
[![Queue Tests](https://github.com/miggle711/Axon/actions/workflows/queue-tests.yml/badge.svg)](https://github.com/miggle711/Axon/actions/workflows/queue-tests.yml)
[![Go Version](https://img.shields.io/badge/go-1.26-00ADD8?logo=go)](https://go.dev/)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue)](LICENSE)

A distributed AI agent orchestration framework with a built-from-scratch task queue.

Agents are defined as JSON, not code: a DAG of steps (tool calls, LLM calls,
conditionals, sub-agent calls, and LLM-supervised loops) that the engine drives to
completion by enqueuing work and reacting to results as they come back.

## Performance

100 runs submitted at once, each a 3-step pipeline (`tool_call` → `llm_call` →
`tool_call`), against 1, 2 and 4 workers:

| Workers | Throughput | p50 run latency | p95 run latency |
|---|---|---|---|
| 1 | 8.8 runs/s | 5.7 s | 10.7 s |
| 2 | 17.8 runs/s | 2.7 s | 5.3 s |
| 4 | 34.5 runs/s | 1.5 s | 2.7 s |

Throughput scales close to linearly with workers (4 workers ≈ 3.9× one), which is
what you want from a queue: the engine and queue are not the bottleneck at this
scale, the workers are. No run failed.

How to read these: a laptop (arm64, one machine, local Redis), the LLM step uses
the worker's `stub` provider with a fixed 100 ms delay standing in for a real
model call, and workers poll every 50 ms. It measures Axon's own overhead and
scaling, not Groq's speed. Reproduce with `./bench/run.sh` (it starts its own
throwaway Redis, queue, engine and workers on private ports; `RUNS`,
`STUB_LATENCY`, `POLL_INTERVAL` and `WORKER_COUNTS` are overridable).

## Demo

With the stack running (see [Running locally](#running-locally)), no API keys needed
when the worker is started with `-llm-provider stub`:

```console
$ axon run greeter_caller world
Run created: 01a2365b-daf8-7bcb-9cd6-ce445b49e2dd

$ axon status 01a2365b-daf8-7bcb-9cd6-ce445b49e2dd
Run:    01a2365b-daf8-7bcb-9cd6-ce445b49e2dd
Agent:  greeter_caller
Status: completed

Steps:
  [x] call_greeter (completed)
        Hello, world!
  [x] after_greeting (completed)
        greeter said: Hello, world!

Result:
greeter said: Hello, world!
```

`greeter_caller` calls the `greeter` agent as a child run (`agent_call`), then uses its
result: two runs, one DAG. Asking for an agent that doesn't exist fails with a
clear error rather than a generic one:

```console
$ curl -s -X POST localhost:8000/runs -d '{"agent_name":"nope","input":"x"}'
{"error":"unknown agent \"nope\"","code":404}
```

## Architecture

Four parts:

- **queue**: a Redis-backed job queue: enqueue, dequeue, ack/nack, retries with a
  cap, then permanent failure.
- **engine**: the orchestrator. Loads agent definitions, walks the DAG, enqueues
  the next runnable step(s), and advances the run when a worker reports that a step
  finished (or failed for good, after the queue's retries ran out).
- **worker**: polls the queue, dispatches each job to a tool, an LLM, or a
  supervisor decision, then reports the result back to the engine.
- **cli**: a thin HTTP client for the engine's API (`axon run`, `axon status`).

```mermaid
sequenceDiagram
    participant Client as cli / curl
    participant Engine as engine
    participant Store as redis (run state)
    participant Queue as queue
    participant Worker as worker

    Client->>Engine: POST /runs
    Engine->>Queue: enqueue the steps with no dependencies
    Engine->>Store: save run
    Engine-->>Client: 201 + run

    loop poll
        Worker->>Queue: GET /jobs/next
    end
    Queue-->>Worker: job
    Worker->>Worker: run tool / call LLM provider

    alt step succeeded
        Worker->>Queue: ack job
        Worker->>Engine: POST /webhook/complete
        Engine->>Store: load run state
        Engine->>Queue: enqueue the step(s) this unblocked
        Engine->>Store: save what changed
    else step failed
        Worker->>Queue: nack job (queue retries, up to a cap)
        Note over Worker,Engine: only once retries are exhausted:
        Worker->>Engine: POST /webhook/failed
        Engine->>Store: mark run failed
    end

    Client->>Engine: GET /runs/:id
    Engine->>Store: load run
    Engine-->>Client: run
```

The engine never runs a step itself as it only decides what's runnable next. The
worker never knows about the DAG, it just executes one job at a time and reports
back. Run state lives in Redis alongside the queue's own data; see
[Design notes](#design-notes) for how it's laid out.

## Step types

An agent's `steps` array can mix five kinds of step:

| Type | What it does |
|---|---|
| `tool_call` | Runs a registered tool (`echo`, `tavily_search`) against `input_template`. |
| `llm_call` | Sends `prompt_template` to Groq, records the completion as output. |
| `conditional` | Evaluates `condition` (`==`, `!=`, or `contains`) against prior step output, resolved inline (no worker round trip), branches to `on_true`/`on_false`. |
| `agent_call` | Spawns another agent as a child run, waits for its `output_step`'s result. |
| `supervisor` | Sends `prompt_template` to Groq, which picks one of `options` to run next; loops until the model answers `done` or the iteration cap is hit. |

Every field can reference earlier results via `{{step_id.output}}`, the original
input via `{{user_input}}`, or (for a supervisor) its own loop count via
`{{step_id.iteration}}`.

A minimal agent (`engine/agents/greeter.json`):

```json
{
  "name": "greeter",
  "output_step": "greet",
  "steps": [
    {
      "id": "greet",
      "type": "tool_call",
      "tool": "echo",
      "input_template": "Hello, {{user_input}}!",
      "depends_on": []
    }
  ]
}
```

Every agent JSON file dropped into `engine/agents/` is loaded and validated at
engine startup; a malformed one (dangling step reference, missing required field,
unknown step type) is rejected with every problem it found, not just the first.

### Worked examples

Five real, committed agents, each exercising a step combination that isn't obvious
from the step type table alone.

**Conditional branching** (`engine/agents/greeter.json` style, as a 4-step version
used in tests): a step runs, then a `conditional` compares its output and routes to
one of two steps.

```json
{
  "id": "check",
  "type": "conditional",
  "condition": "{{step_1.output}} == success",
  "on_true": "on_true_step",
  "on_false": "on_false_step",
  "depends_on": ["step_1"]
}
```

The part that's easy to miss: `on_true`/`on_false` only say where to route. The
target steps each still need `check` in their own `depends_on`, or they'd never
become runnable. `engine/agentbuilder`'s `Conditional` function adds that second
edge automatically; writing this by hand means remembering it twice.

`condition` only supports exact string comparisons (`==`, `!=`, `contains`,
`engine/orchestrator.go`'s `evaluateCondition`). That's fine against a `tool_call`'s
predictable output, but routing on an `llm_call`'s free-form text the same way is
brittle: a model answering "Yes, it does." won't match `== yes`. The safe
convention, the same discipline every supervisor prompt in this repo already uses
("respond with exactly: done") - constrain the `llm_call`'s prompt to one exact
word, and route with `contains` rather than `==` so trailing punctuation or
capitalization in what the model actually returns doesn't break the match:

```json
{
  "id": "classify",
  "type": "llm_call",
  "prompt_template": "...\n\nRespond with exactly one word: yes or no. Nothing else."
},
{
  "id": "route",
  "type": "conditional",
  "condition": "{{classify.output}} contains yes",
  "on_true": "answer_directly",
  "on_false": "needs_lookup",
  "depends_on": ["classify"]
}
```

See `engine/agents/llm_conditional_classifier.json` for the full, real, committed
example (built with `engine/agentbuilder/examples/llm_conditional_classifier`).

**Calling a sub-agent** (`engine/agents/greeter_caller.json`): one agent calling
another as a child run.

```json
{
  "id": "call_greeter",
  "type": "agent_call",
  "agent": "greeter",
  "input_template": "{{user_input}}",
  "depends_on": []
}
```

The sub-agent (`greeter.json` here) needs `output_step` set, naming which of its
own steps becomes the result `{{call_greeter.output}}` resolves to in the caller.
An agent with no `output_step` can still run standalone, it just can't be called
this way.

**A supervisor loop** (`engine/agents/research_agent.json`): an LLM judges whether
results are good enough, looping until it says so.

```json
{
  "id": "judge",
  "type": "supervisor",
  "prompt_template": "...",
  "options": ["search"],
  "first_iteration_step": "search",
  "depends_on": []
}
```

`judge` has no `depends_on` and nothing to judge yet on its first decision, so
`first_iteration_step` forces that first move to `search` structurally instead of
asking the model to get a from-nothing decision right. From the second iteration
on, `judge` makes a real decision on `search`'s real output, until it answers
`done` or hits the iteration cap (`engine.MaxSupervisorIterations`).

**Fan-in** (`engine/agents/multi_source_research_agent.json`): two independent
steps feeding one.

```json
{
  "id": "answer",
  "type": "llm_call",
  "depends_on": ["background_search", "recent_search"]
}
```

`background_search` and `recent_search` both have `depends_on: []`, so neither
waits on the other. The engine enqueues both the moment a run starts, and they run
in parallel; nothing has to be declared "parallel" anywhere. `answer` just waits on
both, the same way any step waits on more than one dependency.

`engine/agents/agent.schema.json` is a JSON Schema for this format - most editors
(VS Code included) pick it up automatically via the `$schema` field already set in
every committed agent file, giving autocomplete and inline errors while you write
one. It's a hand-authoring aid, not the source of truth: `validateAgentDefinition`
at engine startup is what actually enforces the rules.

For a more complex agent, `engine/agentbuilder` is a typed Go API that generates
this same JSON instead of hand-writing it. A step is a `*Step` value referenced by
variable, so a typo'd reference (a dependency, an option, a conditional branch)
becomes a Go compile error instead of a silently wrong string that only surfaces
once the engine loads the file:

```go
convert := ab.Tool("convert", "pandoc_to_markdown", "{{user_input}}")
fallback := ab.Tool("fallback", "echo", "(pandoc returned nothing for this input)")
success := ab.Tool("success", "echo", ab.Output(convert))
checkEmpty := ab.Conditional("check_empty", ab.Output(convert)+" == ", fallback, success, convert)

agent := ab.New("html_to_markdown_safe", checkEmpty, convert, fallback, success).
    WithOutputStep(success)
```

`ab.Conditional` also wires `fallback`/`success` to depend on `check_empty`
automatically. In hand-written JSON that reverse edge has to be added separately
on each target step, and it's easy to forget one.

The engine itself never imports this package; you write a small Go program, run
it once, and commit the JSON it prints, same as any other agent file. See
`engine/agentbuilder/examples/html_to_markdown_safe` for the full, real example.

## Running locally

The easiest way to run all four parts together is docker-compose.

```sh
docker compose up --build
```

This starts Redis, the queue, the engine, and a worker, wired together. The engine
is reachable at `http://localhost:8000`, the queue at `http://localhost:8080`.

Tool calls that need a real API key (`tavily_search`, and any `llm_call`/`supervisor`
step, which use Groq by default) need `TAVILY_API_KEY`/`GROQ_API_KEY` set for the worker. Copy
`.env.example` to `.env` and fill in real values before starting the stack; without
it the worker still runs, it just warns and rejects jobs that need a key it doesn't
have.

Once it's up, create a run against a built-in agent (see `engine/agents/`):

```sh
curl -s -X POST http://localhost:8000/runs \
  -H "Content-Type: application/json" \
  -d '{"agent_name":"greeter","input":"world"}'
```

or use the CLI:

```sh
cd cli
go run ./cmd run greeter "world"
go run ./cmd status <run_id>
go run ./cmd list
go run ./cmd init --type conditional --name my_agent
```

### LLM providers

The worker talks to models through a small interface (`worker/llm.Client`:
`Complete` for free text, `Decide` for a constrained choice). Groq is one
implementation; a `stub` provider is another, which never touches the network and
answers deterministically after an optional delay. Pick one when starting the worker:

```sh
go run ./cmd -llm-provider groq                          # default, needs GROQ_API_KEY
go run ./cmd -llm-provider stub -stub-latency 100ms      # no key, simulated latency
```

(or set `LLM_PROVIDER`). Adding a provider means implementing the two methods and
adding a case to `llm.New`. The stub is what makes the benchmark above and the
engine's end-to-end behavior reproducible without an API key or rate limits.

### Debugging a run

`GET /runs/:id` returns a run's current snapshot (`status`, `step_results`,
`completed_steps`, and so on), but nothing on it says *when* anything happened or in
what order. `GET /runs/:id/events` returns that instead: an append-only, timestamped
list of the run's own transitions, in the order they actually happened.

```sh
curl -s http://localhost:8000/runs/<run_id>/events
```

```json
[
  { "timestamp": "2026-11-05T08:12:38.72Z", "type": "run_created" },
  { "timestamp": "2026-11-05T08:12:38.73Z", "type": "child_run_spawned", "step_id": "call_greeter", "detail": "child_run_id=01a1a90c-ebce-7338-97e4-660a36e4d763" },
  { "timestamp": "2026-11-05T08:12:39.21Z", "type": "step_completed", "step_id": "call_greeter", "detail": "Hello, world!" },
  { "timestamp": "2026-11-05T08:12:39.21Z", "type": "step_enqueued", "step_id": "after_greeting", "detail": "job_id=01a1a90c-edab-7877-8a22-6e83db907f2f" },
  { "timestamp": "2026-11-05T08:12:39.22Z", "type": "step_completed", "step_id": "after_greeting", "detail": "greeter said: Hello, world!" },
  { "timestamp": "2026-11-05T08:12:39.22Z", "type": "run_completed" }
]
```

That's the real output from running `greeter_caller` above: the child run's spawn
and completion are both visible as their own events, which is what the snapshot
alone can't show - whether a step happened before or after another, or how long
anything took. This is the tool for the actual debugging case (a race, a run stuck
mid-way, a step that completed somewhere unexpected), not something every caller
needs on the happy path.

The engine, worker, and queue all also log structured JSON with a shared
correlation ID threaded through: `run_id`/`step_id` in the engine and worker,
`job_id` tying the worker's view of a job to the queue's. Grepping one `run_id`
across the engine and worker logs, then the matching `job_id` across the queue's,
traces a single step's full lifecycle (enqueued, dequeued, acknowledged) across all
three services.

### Running without Docker

Each service is a normal Go binary if you'd rather run them directly (useful for
iterating on one service without rebuilding an image). Run each command from the
repository root, one per terminal:

```sh
redis-server --port 6379
(cd queue  && go run ./cmd/main.go -mode api -port 8080)
(cd engine && go run ./cmd --agents agents --port 8000 --queue http://localhost:8080 --redis redis://localhost:6379)
(cd worker && go run ./cmd --queue http://localhost:8080 --engine http://localhost:8000)
```

## Design notes

### How a run is stored

A run's state is split across Redis keys by how each part changes, so a step
completion only writes what actually changed instead of re-saving the whole run:

| Key | Type | Holds | Written |
|---|---|---|---|
| `run:<id>` | string (JSON) | status, parent link, supervisor state, timestamps | every save |
| `run:<id>:steps` | string (JSON) | the agent's steps, snapshotted at creation | once; cached in-process |
| `run:<id>:step_results`, `:enqueued_steps` | hash | step output / job ID per step | only new or changed entries |
| `run:<id>:completed_steps`, `:skipped_steps` | list | step IDs | appended as they happen |
| `run:<id>:events` | list | the timeline behind `GET /runs/:id/events` | appended as they happen |
| `runs:by_time`, `runs:by_agent:<name>`, `runs:by_status:<status>` | sorted sets | top-level run IDs, for `GET /runs` | every save |

The sorted sets are why `GET /runs` never needs a `KEYS` scan. Runs saved before they
existed are indexed once at engine startup, and runs saved before step results moved
into hashes are migrated the first time they are saved again.

On a linear chain of 400 steps against real Redis, finishing the whole chain went from
1337 ms to about 400 ms with this layout, and the cost per step stays roughly flat
(0.7 ms at 50 steps, 1.0 ms at 400) instead of growing several-fold.

### Known limits

- **Each webhook still reads the run's whole state back** (raw hash and list reads, no
  JSON). That is linear in the run's size, which is invisible at the size agents are
  today, but it means a run with thousands of steps would still slow down as it grows.
  Fixing that properly means loading only the dependents of the step that just finished.
- **One engine instance per run at a time.** Concurrent webhooks for the same run are
  serialized by an in-process lock, not a distributed one, so running several engine
  replicas against the same Redis is not yet safe.
- **Tools are compiled into the worker** (plus subprocess tools); agents are hand-written
  JSON. Tracked in the issues as easier tool and agent authoring.

## Tests

Each module has its own tests, run from that module's directory:

```sh
go test ./...
```
