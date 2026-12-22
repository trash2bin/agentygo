# agentygo

![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![direct dependencies](https://img.shields.io/badge/direct%20deps-5-blue)
![license](https://img.shields.io/badge/license-Apache--2.0-blue)

A Go kernel for one conversational agent. One process holds many sessions; each
session runs a loop that talks to an LLM provider, calls tools and accounts for
turns, tool calls, cost and time. The model client, the stores and the tools are
injected, so the kernel itself is a library.

## How it fits together

The diagram covers the kernel at package level: what you import, what the compiler
keeps private, and which packages are contracts rather than code. Only the facade
and the boundary are drawn in detail; the chips inside `internal/agentengine` name
the machinery without expanding it.

![package layers and the import boundary](docs/diagrams/01-layers.svg)

You import `agent` and call `NewService`. Everything the kernel can't know — the
model client, the stores, the tool provider, the input guard, the meter — arrives
as an interface you satisfy. `internal/` is closed by the compiler, so the FSM, the
loop and the parking logic can change without touching your call site. `core` sits
underneath as the shared vocabulary: an event, a session state or a message is the
same struct on both sides of the boundary.

## Session lifecycle

The diagram follows the transition table in
[`internal/agentengine/fsm.go`](internal/agentengine/fsm.go), which is the source of
truth for every phase change; `cancel-request` is the one event left out, because it
cancels the owning turn's context and leaves the phase alone.

![session phases and transitions](docs/diagrams/02-lifecycle.svg)

A session alternates between two phases that are easy to conflate. `active` means a
goroutine is working; `paused` means the goroutine is gone and the state sits in the
store. Everything in between — `pausing`, `captured` — exists so
a pause is never visible half-written, and so a resume and a cancellation can't
both claim the same session. Phases live in memory, only the status is persisted:
after a restart the engine knows what a session was doing, not whether a goroutine
still exists, and `Attach` rebuilds it from the store.

## Many sessions in one process

The diagram follows three sessions through one engine. The left column is state
that exists once per process, the middle is what each session carries, the bottom
is what outlives them all. One of the three is parked on purpose.

![shared and per-session state](docs/diagrams/03-sessions.svg)

`Dependencies` is process-wide, and so is the router inside it: cooldowns, rate
limits and pinned provider chains are shared, because they describe the provider rather
than the conversation. A running session has a goroutine, an event channel and a
history buffer; parking gives back the goroutine and the history, and keeps a
shell — the channel and the mutex — so a reply has somewhere to land, with the
messages left in the store until then. `Attach` doesn't need that shell: it rebuilds
one from the store when the process that held it is gone. Fronts are not sessions:
`front A` covers two of them, because a front id is registered once per process and
`Start` only checks that the id is known. Roles that differ in behaviour live in the
same process as separate sessions, not as a second service: a start request carries its
own `Options` group (`StartRequest.Options`), so an ops session can keep `ask_user`
while a verify session in the same process never gets the tool.

## Integration

The kernel is a library, so wiring is the whole integration. One error check stands
in for the rest; every constructor here returns an error. `openai.NewClient` builds
the SDK client from the API key and base URL — an empty base URL means the
provider's default endpoint — and leaves retries to the router, because the retry
policy comes from the registry. `openai.New(*sdk.Client)` stays available when the
caller needs custom SDK options.

```go
mem := store.NewMemory(core.Budget{
	Model: modelID, Pool: "paid", // pool name declared in the registry
	MaxTurns: 20, MaxDurationMillis: 10 * 60 * 1000,
})

metrics := meter.NewMemory()

client, err := openai.NewClient(apiKey, baseURL)

registry, err := llm.LoadRegistry(modelsPath)
router, err := llm.NewRouter(
	registry,
	map[string]llm.Client{"openai": client},
	mem, metrics, logger,
)
if err != nil {
	return
}

service, err := agent.NewService(agent.Dependencies{
	LLM: router,
	Tools: func(core.SessionRef) tools.ToolProvider {
		registry := tools.NewRegistry()
		if err := tools.Register(registry, tools.Typed[SearchIn, SearchOut]{
			Name:          "search_offers",
			Description:   "Find offers by query.",
			TimeoutMillis: 30_000,
			CallLimit:     5,
			Handler: func(ctx context.Context, callID string, in SearchIn) (SearchOut, error) {
				return SearchOut{}, nil
			},
		}); err != nil {
			return nil
		}
		return tools.NewProvider(registry)
	},
	Sessions:      mem,
	Plans:         mem,
	SessionSink:   mem,
	UsageSink:     mem,
	Conversations: mem,
	Guard:         agent.NilGuard{},
	Meter:         metrics,
	Logger:        logger,
})

service.RegisterFront("web")
session, err := service.Start(ctx, agent.StartRequest{
	FrontID: "web", UserID: "u1", Text: text,
})
for event := range session.Events {
	switch event.Kind {
	case core.EventText, core.EventThinking:
		// stream it to the user
	case core.EventFinalText:
		// the whole answer, sent once when the run succeeds
	case core.EventToolStarted:
		// a tool is running
	case core.EventToolFinished:
		// the call closed; event.Failure names the cause when it failed
	case core.EventInteraction:
		// ask_user paused the session; answer with Reply
	case core.EventCompleted, core.EventFailed:
		return
	}
}
```

A tool call is a pair of events: `tool_started` names the call, `tool_finished` closes
it with an empty `failure` on success and the call output in `output` — a verbatim
copy of the result recorded in the dialogue history. The field is a mirror, not a
record: delivery is not guaranteed (a send timeout drops the event, metric
`events_dropped` accounts for it), so on a lost event read the history; the kernel
does not parse, rewrite or size-limit the output, only the tool provider bounds it.
A failed call closes with diagnostics in `error` and the cause in `failure`, and its
`output` is empty: `unknown_tool`, `arguments_too_large`,
`arguments_invalid_json`, `schema_violation`, `call_limit`, `budget`, `timeout`,
`cancelled`, `interrupted`, `unavailable`, `tool_error`. The last one is whatever
the tool handler returned: the kernel does not classify domain errors. `warning` is
not a failure: it means the input was not accepted, which today is a rejected
`Reply`; its typed reason is in `warning_code` (`reply_not_waiting`). A `budget`
event carries `budget: {resource, limit, used}` next to its display text. The prose
the model receives stays in the tool result in the history; `Text` on an event is
display text and never that prose.

The clients map is keyed by provider name, so one router can carry several: `openai`
here, `nvidia` for the NVIDIA NIM adapter, which speaks Chat Completions. Both ship
in `llm/`, and the registry decides which model goes to which provider. Provider
pools are declared in the registry under `pools` as named ordered chains
(`{"smart": ["openai", "polza"]}`); the budget's pool name selects a chain, any
non-empty name is allowed, and every provider must appear in at least one chain.
There is no implicit fallback between pools — list the backup providers in the same
chain. An unknown pool name fails the call with the pool name.

Every session ends with a result that carries a typed stop reason next to the status:
`completed` (the model answered), `budget` (a budget resource ran out, named separately
in `budget_resource`: `turns`, `tool_calls`, `cost`, `duration`), `cancelled` (stopped
by the caller), `llm_error` (the model call failed), `storage_error` (a store read or
commit failed) and `internal_error` (everything else, including a panic or a broken
tool set). The reason is classified where the failure happened, travels in the result
record and in the terminal event, and an old record without it reads as an empty,
unclassified reason.

Tools you have in the process need no provider of their own: `tools.Register` puts a
`tools.Typed` tool into a `tools.Registry`, and `tools.NewProvider` hands that
registry to the kernel as a `tools.ToolProvider` (another name for `core.ToolProvider`). `Discover` then returns the
descriptions sorted by name (sources are ignored: the set is whoever built the
registry) and `Execute` runs the call by name and arguments, so schema, decoding and
sorting stay in the kernel. Build the registry per session: the factory is called once
per session and a second registration in the same registry is rejected. `Typed` takes
the schema from `In` reflectively, `TimeoutMillis`, `MaxArgumentsBytes` and
`CallLimit` — a `CallLimit` of zero or less means "not declared", and the session
turn limit applies instead.

Write your own `ToolProvider` — `Discover(ctx, sources)` returning the definitions and
`Execute(ctx, name, args)` running one call — when the tools live somewhere else, for
example behind an MCP wrapper.

There are two ways to hand a provider to a session, and the rule is one line: a
provider built for the run travels in `StartRequest.Tools`; the `Dependencies.Tools`
factory serves sessions that have no request. When the request field is set, the
kernel takes it for the session's tool set and caches it for the lifetime of the
session — the factory is never called, and a pause resumed in the same process keeps
the same instance. Sessions with no request are a resume after a process restart
and an attach to an interrupted run: for those the factory is called once, with a
`core.SessionRef` — session, user and conversation — so a stateful provider keeps
that address and uses it in `Execute`; that is what lets it write to the right user.
The factory is a required dependency and returning nil from it is an error: the
consumer is responsible for handing it a provider usable for request-less sessions.
The engine builds a per-session registry from those definitions, so schema validation,
timeouts and per-tool rate limits stay inside the kernel and the provider only
executes. Every non-control definition has to declare `timeout_millis`; a provider
tool that is invalid — broken schema, missing `timeout_millis`, a name taken by a
control tool, or a control tool in an ephemeral session — refuses the start of the
session, so the model never silently gets a set that lost a tool. `Options: agent.Options{SkipInvalidProviderTools: true}` restores the old
behaviour: the tool is logged and skipped, the session runs with the rest.

A control tool of your own parks the session the same way `ask_user` does. Mark it
with `Control: true` in `tools.Typed` — the mark travels in the tool description
(`core.ToolDef.Control`), so a tool coming from a provider keeps it — and return
`tools.Park(core.Interaction{...})` from the handler. `Interaction.Kind` names the
request for the front: the built-in questionnaire uses `question` and is described
by its `free_text`/`choices` lists; any other kind is yours, and the opaque
`Payload` carries whatever the card needs. The handler writes nothing into the
session state: the pending input appears only when the engine actually parks, so a
handler that returns another error parks nothing, and the request id is assigned by
the runtime from the call id. Only a control tool may park: a plain tool returning
`tools.Park` closes with a `tool_error`, and control tools take no call quota, usage
record, declared timeout or rate limit. The answer arrives as
`core.Reply{Payload: ...}` — the parked call is closed with its own name from the
history and the payload becomes the tool output verbatim (the built-in questionnaire
keeps the old JSON `Reply` output), a decline closes it with an error, and the tool
handler is not called again on resume. A `Reply` names exactly one outcome:
`Declined: true` (optional `Text` is the user message), `Answers`, `Payload` or
`Cancel: true`. Mixing outcomes, an empty `Reply`, `Cancel` with other fields and
`Payload` on a questionnaire fail with `agent.ErrInvalidReply` before the session
state changes. `Text` without `Declined`, `Answers` and `Payload` answers the single
free-text question of a questionnaire that has no choice questions; the kernel fills
its `question_id`. With choices or several questions use `Answers`.

`Guard` has no default on purpose: `agent.NilGuard{}` disables input checking
visibly instead of by omission. `Options: agent.Options{DisableAskUser: true}`
does the same for the built-in `ask_user` tool: the tool leaves the session
registry entirely, so the model never sees its description, sessions never park,
and `Reply` with answers fails like any reply without a pending call. The name
`ask_user` is reserved by registering the control tool, so with the tool disabled
a provider may claim that name.

`Options` is process default, not a process verdict: `Dependencies.Options` is the
group every session gets unless its start request carries `StartRequest.Options` —
a pointer, so an explicit empty `&core.Options{}` is a choice ("switches off") and
overrides a build that disabled something. The effective group is snapshotted into
the session state on start (`SessionState.Options`) and travels with it, so a paused
session, a resume after a restart and an attach to an interrupted run rebuild the
tool set from the session's own group, not from the build of the new process. A
session never inherits the group of the pause it supersedes in its conversation.
The state of an older version has no snapshot and reads as the build group; the JSON
field names (`disable_ask_user`, `skip_invalid_provider_tools`) are now part of the
state shape. The budget is
resolved per user from `Plans`, unless the start request carries one: a ready
`StartRequest.Budget` is used as is and the resolver is never asked. Either way the
budget has to name a model, a pool, a turn limit and a duration limit; cost and
tool-call limits are optional, zero meaning no limit. `model_fallbacks` and an
unknown pool name are rejected by the router at call time, which fails the session
rather than the config: the engine does not hold the registry. A `thinking` level the model doesn't
declare is dropped silently.

A session can be declared ephemeral with `StartRequest.Ephemeral`: it creates no
conversation, reads no history and writes no session state, so nothing of it lands
in the store except the result record and the usage records. Its conversation id is
still filled in `SessionRef` and in the model requests for logs, but it exists only
inside the run; `ask_user` is never in its tool set, so it cannot park. `Ephemeral`
together with a non-empty `ConversationID` is rejected by the start.

Occupancy is counted per conversation, not per user: two dialogues of the same user
run in parallel, and a parked session is superseded only by a start in its own
conversation. `service.State(ctx, sessionID, userID)` returns the live state from
memory for a session of this process and the stored snapshot otherwise, without
rebinding the event channel or resuming anything; `service.Active(conversationID, userID)`
tells whether a loop of that owner is running in the conversation right now — a pause
is not active.

Every door addresses the session by its owner: `Attach(ctx, sessionID, userID)`,
`Reply(ctx, sessionID, userID, reply)`, `Stop(ctx, sessionID, userID)`,
`State(ctx, sessionID, userID)` and `Active(conversationID, userID)`. The owner named
by the caller is checked against the live session or the stored `SessionState.UserID`
before anything else (in `Reply` even before the input guard); a mismatch is
`agent.ErrSessionOwned` and changes nothing, while `Active` just answers `false`.
This is an addressing invariant, not authentication: the kernel sees no cookies and
authenticates nobody — the application authenticates the caller, passes its user id
and keeps the id out of foreign hands.

`SystemPrompt` in the start request is the run's instruction, not a dialogue
message: it goes into `SessionState.SystemPrompt` (so a pause resumed after a
restart keeps it) and travels to the model as `llm.Request.SystemPrompt` — the
Responses adapter sends it as `instructions`, the Chat Completions adapter opens
with a system message. The message history never contains it.

`SessionStore` has two reads of a dialogue: `LoadHistory` is the raw append-only log
that checks, dangling-call repair and the front read, and `LoadContext` is what goes
to the model, which a consumer may shorten or summarise. Both built-in stores return
the same messages from `LoadContext`; repair records and new turn messages are
appended to both. Stale dangling calls are closed before pause validation, and a
start in a dialogue supersedes a stored pause when `Dependencies.Index` is wired
(`store.Memory` and `filestore` implement `store.SessionIndex`); a failed
preparation leaves the pause untouched.

A dropped front channel is not repaired by the kernel: events that nobody read are
not replayed, and text deltas cannot be recovered from the store — buffering the
stream and catching up is the transport's job. From the store a front re-reads the
outcome: status, pending questionnaire, counters, usage and the dialogue. Frames the
transport needs for itself (a stream-break marker, a forced state reload) are sent by
the transport: the kernel lists its event kinds and neither emits nor interprets
frames outside that list.

`Attach` to a live session rebinds the channel and closes the previous one: buffered
events of the previous channel are lost, counted in `events_discarded_on_rebind` and
logged. A parked session — live or restored after a restart — gets its pending
`Interaction` redelivered to the new channel; the front keeps the questionnaire
idempotent by `Interaction.ID`. `Stop` also closes a session that has no executor in
this process — an orphaned running session from a dead process or a pause without a
channel: the state turns `cancelled`, one result record with the stored counters and
usage is written, and a finished session rejects the call with `ErrSessionFinished`.

The questionnaire a session parks on is a `core.Interaction` of kind `question` with
two lists: `free_text` for questions the user answers in their own words, and
`choices` for questions answered from `options`, where `multiple` marks a
multi-select. Question ids are unique across both lists; `core.Reply.Answers`
references them by `question_id` and carries `values` for a selection or `text` for
free-form words. A lone free-text question accepts `Reply.Text` directly; a decline
is only `Declined: true`. A request saved before the kind existed reads as
`question`. Upgrading across
a parked session is not supported: `pending_input` written by an older version
decodes silently and loses its choices, so finish or cancel parked sessions before
the upgrade.

A runnable version of this wiring, with a front that answers `ask_user` from
stdin, is in [`examples/basic`](examples/basic/main.go):

```sh
OPENAI_API_KEY=... go run ./examples/basic "why is the sky blue?"
```

The in-memory store is a working default, not a fixture: one type implements all
five store contracts — session, session record, usage, plan and conversation — and
replacing it with a database changes only the wiring lines above. Contracts,
invariants and the replacement points are in
[`openspec/specs/kernel-architecture/spec.md`](openspec/specs/kernel-architecture/spec.md).

## Why

I built this after hitting the same wall twice: an agent that works fine with one
user stops being a backend when a lot of conversations are alive at once. These
are the reasons for the shape of the kernel.

- **One process, many live sessions.** In a single Python asyncio or Node worker,
  every session shares the same event loop; a CPU-bound step — serialization, token
  counting, parsing — stalls all streams in that worker. Python's GIL means threads
  don't buy CPU parallelism either. Go gives goroutines in the language and `context`
  in the standard library, so deadlines and cancellation reach through the HTTP call
  and the stream without extra plumbing.
- **Memory under load.** A parked session drops its history buffer and its admission
  slot; the shell keeps the event channel and the mutex, and the history lives in the
  store. A process with many paused conversations doesn't hold every message on the
  heap.
- **Streaming and serialization.** Deltas, tool calls and tool results are typed
  events; the front never parses prose. One session streaming a long answer doesn't
  hold up another session's turn.
- **Go over C/C++/Rust.** C and C++ give control, but I'd be building and verifying
  the concurrency layer myself. Rust would work for the kernel; the application
  around it would be Rust too or a second language at the boundary, which didn't look
  like a good trade for what Go already ships.
- **Direct provider APIs.** No separate proxy process or cross-language SDK sits
  between the loop and the model. The router here is in-process Go code: it plans
  targets, applies retries, cooldowns and rate limits, and calls the provider
  adapters directly. LiteLLM was the candidate for that gateway; the kernel doesn't
  carry one.
- **A kernel, not a framework.** The module is separate so it can be dropped into
  another binary. `ask_user` stays inside the session pipeline because the FSM has
  to own the pause. Everything else is injected through `Dependencies`: LLM client,
  stores, tool provider, guard, meter. External tools come from the provider; an
  MCP wrapper is just another `ToolProvider`, so the kernel doesn't carry an MCP
  client.
- **Budgets are part of the loop.** Turns, tool calls, cost and active loop time are
  counted where the turn runs; a paused session spends none of its duration. Every
  attempt goes to usage records and metrics labelled by provider and model. The model
  registry and the retry/cooldown rules are JSON; the budget arrives from the
  injected resolver; the sinks are injected too.
- **Current model APIs only.** One turn carries thinking, text and tool calls, with
  streaming, reasoning levels, cache-token accounting and provider affinity that
  prefers the conversation's last successful provider×model. The adapters here are
  OpenAI
  (Responses API) and NVIDIA NIM (Chat Completions). Legacy completion APIs are out
  of scope.
- **Deliberately small.** One agent, one model call per turn, one control tool for
  now: `ask_user`. No multi-agent orchestration and no MCP client. My reading of the
  current models is that prompt tweaks buy little: the behaviour comes from the state
  machine, the budgets and the tool results. Build multi-agent on top with the same
  primitives. If your use case is a demo for a handful of users, most of this
  machinery is overkill.

## Versioning

The module is pre-1.0, and Go defines what that means: a v0 release carries no
stability promise. A breaking change therefore lands in a minor bump — no matter how
small it looks — and a patch bump stays compatible. The release under development is
declared in `VERSION`, and the gate compares the exported surface against the last tag
with `apidiff` (`./scripts/check.sh api`), so a patch that drops a name fails here
instead of in your build. The single exception is a fix to the contract itself: such a
patch ships only with a `BREAKING` marker naming that version, and the marker is
removed with the next release.

Pin the exact version, because `go get -u` walks straight across v0 minor bumps:

```
go get github.com/trash2bin/agentygo@v0.1.0
```

- `v0.2.0` may remove or rename a package, type or field, shrink the surface,
  change the meaning of a config field, change `tools.Register` behaviour, change
  the model registry JSON shape, or raise the `go` directive.
- `v0.1.1` is the declared exception above: it fixes the tool-provider contract, so
  `Dependencies.ToolProvider` becomes the per-session factory `Tools`. Pin `v0.1.0`
  if you cannot move yet. Other patches only add API and fix bugs, and an addition
  leaves exported interfaces alone: a new method breaks every implementer.
- A release candidate carries a pre-release suffix (`v0.2.0-rc.1`) and is never
  picked up by `@latest`; you have to ask for it by name.

Published tags are immutable, because Go authenticates a download against the first
copy it saw: a broken release is retracted in the next patch, never re-tagged.
Crossing to `v1.0.0` freezes the surface — after that, a breaking change needs a
`/v2` module path. The tag annotation is the release note, and the archived changes
under [`openspec/changes/archive/`](openspec/changes/archive/) are the changelog.

## Specs

Requirements live in [`openspec/specs/`](openspec/specs/), one directory per
capability, and they are the source of truth: the code follows them, not the other
way round. Every change that landed sits in
[`openspec/changes/archive/`](openspec/changes/archive/) with its proposal and
design notes, so the reason behind a decision stays in the repository. The workflow
itself is [OpenSpec](https://github.com/Fission-AI/OpenSpec).

## Checks

`./scripts/check.sh` runs the gate locally and in CI: formatting, vet, staticcheck,
golangci-lint, module tidiness, the API diff against the last tag and `go test -race`.
The script installs the tools it needs, so tool versions live there; only the linter
image tag is pinned in CI.

## License

Apache License 2.0 — see [`LICENSE`](LICENSE).
