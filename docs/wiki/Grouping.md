# Grouping (event batching)

By default every event is its own run, dispatched immediately. A trigger may
set `group:` to batch a burst of related events into one run:

```yaml
- on: gh.new_comment
  group: { key: "{{.repo}}#{{.pr}}", window: 15s }
  steps:
    - id: handle
      type: agent
      name: fixer
      prompt: |
        Address the comments on {{.group.key}}:
        {{range .group.events}}- {{.comment_body}}
        {{end}}
    - id: reply
      uses: gh.comment
      options: { repo: "{{.repo}}", number: "{{.pr}}", body: "Addressed {{.group.count}} comment(s)." }
```

## Semantics

- **`key`** — the grouping expression (templated). Default: the event's own
  dedup id, so each event stays its own run. Set it to batch — a poster, a
  PR, a label. A key that fails to render — or renders EMPTY (a typo'd
  template path) — degrades to per-event batching (logged once per trigger)
  rather than collapsing every event into one cross-entity batch.
- **`window`** — the debounce window, default `15s`: it resets on each new
  event and the batch fires once the group goes quiet.
- **`max_wait`** — caps how long a never-quiet group can defer, default 4 ×
  `window`.
- **At most one run per key is in flight.** Events arriving while a key's run
  is going buffer into the next batch, which starts its own debounce cycle
  when the run completes. `group: { key: "{{.pr}}" }` therefore gives
  one-agent-per-PR (no branch collisions) as a natural consequence.
- Distinct keys run independently. `policy.concurrency.max_agents` remains
  the only global cap; exact-duplicate events are still dropped by dedup.
- **Dedup is consumed when the batch FIRES, not when an event buffers.** The
  buffer is in-memory: if conductor restarts mid-window the buffered events
  are lost from memory, but nothing was recorded for them, so the source's
  redelivery (a poll, a webhook redelivery) re-buffers them instead of being
  silently suppressed. A redelivery while the batch is still buffered is
  dropped at flush by signature — the batch never doubles an event.
- One key's buffer holds at most 1000 events; past that the OLDEST drop, so
  a hot key under a stuck run keeps the freshest context instead of growing
  without bound. A panicking batch run is recovered and logged — the key
  keeps batching afterwards.

## The batch in templates

The run's representative context is the LAST event's (freshest tokens and
facts); the whole burst is under `{{.group.*}}`:

| ref | value |
|---|---|
| `{{.group.key}}` | the resolved key |
| `{{.group.events}}` | the list (each entry is that event's context) |
| `{{.group.count}}` | how many |
| `{{.group.first}}` / `{{.group.last}}` | the boundary events |

Code steps see the same under `ctx.group`.

Related: [[Configuration]] · [[Policy]] · [[Workflows]]

## Serializing runs across triggers

`group:` batches one trigger's events. To keep the runs of *different* triggers
apart, give them the same `serialize:` key:

```yaml
triggers:
  - on: gh.changes_requested
    serialize: { key: "{{.repo}}#{{.pr}}" }
    steps: [...]
  - on: gh.new_comment
    serialize: { key: "{{.repo}}#{{.pr}}" }
    steps: [...]
```

The key is a template over the run's data, like `group.key`. While a run holding
a rendered key is in flight, a run of any trigger whose key renders the same
waits, first in first out, and then runs. The wait is logged as
`waiting on <key> (held by <trigger>)`. Runs with different keys never wait on
each other. While a trigger's run is waiting, a redelivery of the same event
(same cursor id, else same dedup signature), or a newer state of a
level-triggered condition, folds into it and the newest delivery is kept. A
different event (another comment or review) is queued behind it and gets its
own run, in arrival order. At most 32 runs queue per trigger and target; one
past that is dropped and logged, unrecorded, so a sweep or a redelivery brings
it back. A run still waiting
when the daemon stops is re-queued at the next start, after the run that held
the key has resumed. The key is taken before `policy.concurrency.max_runs` and
the agent slot (`max_agents`).

A run that waited starts long after its event. So each agent step works on
the target's head as it is when the step dispatches, read through the
connector's `reads_revision` verb, not on the head its event saw. This is
true of every run, including resumed and re-queued ones. A run on the same
target as an earlier run's push starts from that push, so its own push is a
fast-forward. A connector that declares no such read keeps the event's head.

A pack trigger's key ships with the pack. The operator replaces it in the
trigger's arm (`packs: <inst>: triggers: <name>: serialize: { key: … }`), or
turns it off with `serialize: { key: "" }`. A key that renders empty is logged
once and serializes nothing.
