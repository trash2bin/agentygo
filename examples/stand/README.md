# Interactive stand

A CLI front over the public `agent.NewService` wiring: one process, an in-memory store
and a real model. It exists to exercise the v0.1.5 contracts by hand and to show what
comes out of the kernel on the wire.

```sh
LLM_API_KEY=... LLM_BASE_URL=https://polza.ai/api/v1 \
  go run ./examples/stand -model deepseek/deepseek-v4.1-flash-1214

# OpenAI default:
OPENAI_API_KEY=... go run ./examples/stand
```

Environment fallbacks: `LLM_API_KEY` (then `OPENAI_API_KEY`), `LLM_BASE_URL`,
`LLM_MODEL` (then `gpt-6-luna`). Flags: `-models`, `-base-url`, `-model`, `-pool`,
`-user`, `-system` (system prompt passed outside history; empty disables it),
`-event-timeout` (ms before an undelivered event is dropped), `-parking-ttl`,
`-invalid-tool` (adds a broken provider tool), `-skip-invalid`
(`Options.SkipInvalidProviderTools`).

## Commands

| Command | What it shows |
| --- | --- |
| `<text>` / `/start <text>` | start a session with `SystemPrompt`, ToolProvider registry and `ask_user` |
| `/ephemeral <text>` | ephemeral session: no conversation, history or stored state |
| `/continue <conv-id> <text>` | continue a dialogue; supersedes its stored pause |
| `/attach <session-id>` | live channel rebind or restore from store after `/restart` |
| `/reply <text>`, `/decline` | answer the pending `ask_user` interaction |
| `/pause` | stop draining the channel (front stopped reading); events buffer then drop |
| `/stop <session-id>` | stop a live session, a stored pause or an orphaned running session |
| `/state <session-id>`, `/list` | `Service.State` and `Service.Active` views |
| `/dump <session-id>` | state, `LoadHistory` vs `LoadContext`, result and usage records |
| `/metrics` | `events_dropped`, `events_discarded_on_rebind`, admission counters |
| `/restart` | rebuild the service over the same store (parked pauses survive) |
| `/orphan` | seed a stored `running` session as if its process had died |
| `/help`, `/quit` | usage and exit |

Demo tools: `count_words` (`CallLimit: 3`), `divide` (fails with `failure=tool_error`
on zero), plus `broken_tool` when `-invalid-tool` is set.

## Walkthrough

1. **Typed tool failure.** Ask: `Call divide with a=10 and b=0, then tell me what
   happened.` The stream prints `tool_finished divide call=... failure=tool_error`
   followed by a normal `completed`.
2. **Live pause redelivery.** Ask the model to `ask_user` one question; `/list` shows
   `status=waiting active=false`. `/pause`, then `/attach <session-id>`: the new channel
   receives the pending `interaction` again, `/reply blue` finishes the run.
3. **Context split.** After the run, `/dump <session-id>`: `system_prompt` sits in the
   state, history carries only dialogue messages, `LoadHistory` and `LoadContext` show
   the two reads, the result record and usage records are printed.
4. **Restart over the store.** Park a session, `/pause`, `/restart`, `/list` still shows
   it `waiting`; `/attach <session-id>` restores it from the store (new process) and
   redelivers `interaction`; `/reply` continues.
5. **Stop without executor.** Park a session, `/restart`, `/stop <session-id>`: the state
   becomes `cancelled`, one result record with the stored counters is written; a second
   `/stop` fails with `session is already finished`. `/orphan` + `/state` + `/stop`
   shows the same for an orphaned `running` session.
6. **Ephemeral.** `/ephemeral Say ok in one word.` completes; `/dump` shows no stored
   state and no history while the result and usage records exist.
7. **Buffer loss on rebind.** Start a long answer, `/pause` after the first text event,
   wait a moment, `/attach <session-id>`; `/metrics` shows a non-zero
   `events_discarded_on_rebind` (and `events_dropped` once the buffer filled).
8. **Invalid provider tool.** Run with `-invalid-tool`: the start is refused with the
   schema error; add `-skip-invalid` and the session starts with the broken tool skipped.
