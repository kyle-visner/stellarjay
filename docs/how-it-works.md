# How Stellar Jay works

This page holds the technical detail behind the [README](../README.md). For the
full write and replay contract agents follow, read [llm.md](../llm.md).

## Why Stellar Jay exists

Traditional databases assume deterministic application code owns every read and
write. Agents make judgment calls, retry uncertain work, and sometimes behave in
unexpected ways, at machine speed. A mutable database can turn one bad decision,
runaway loop, or malicious instruction into lost source data before anyone
notices.

| Agent risk | Stellar Jay response |
| --- | --- |
| Destructive behavior or a wrong decision | Append-only writes, credential roles, throttling, and corrections that preserve evidence |
| A timeout or stale decision | Return the original retry result or reject a write based on old history |
| A changing job | Accept new JSON fields and fact types without rewriting old facts |

You can try to build these protections around a general-purpose database, but
its schema is fixed. Every new field or record type means a migration, and the
audit tables, triggers, and snapshots have to be migrated along with it. Teams
that start with "Postgres plus an audit log" end up building and maintaining an
application on top of the database just to keep history, undo, and attribution
working. Stellar Jay makes these protections part of every write, and new kinds
of facts need no migrations.

When an agent writes a bad fact, Stellar Jay keeps it visible and correctable.

## Storage model

Stellar Jay stores a linear chain of events. Each event records what happened,
who did it, an encrypted JSON payload, and the event before it. Payloads stay
flexible; the history rules do not.

The normal write flow is:

1. Read the current `root`.
2. Submit a fact with that `expected_root` and a stable `Idempotency-Key`.
3. Stellar Jay derives the actor, encrypts and hashes the event, writes it, and
   advances the root.
4. Identical retries return the original event. Stale roots and reused keys with
   different content return `409 conflict`.

Each event address depends on the event before it. Changing old content changes
the hashes that follow, so an off-host copy of the root can detect rewritten or
replaced history.

Corrections, retractions, and approvals are new events, never edits. The one
exception is a [permanent erasure](architecture.md#permanent-erasure), which
needs its own role and leaves a record. Callers cannot choose their own
identity. One writer process serializes writes for each data volume, and many agents
share that process.

## Deployment scope

Each store serves one organization: one trust boundary and one writer process.
Many agents and applications share that store, including dashboards, internal
tools, APIs, and automated workflows.

## Production setup

- One process owns each writable data volume.
- Caddy handles HTTPS; bearer credentials provide `reader`, `writer`, or `admin`
  access. An optional `operator` role manages the catalog and cannot append. An
  optional `eraser` role reads and permanently erases.
- Omitted token scopes and an unconfigured catalog preserve open writes. A
  scoped token, or an enforced catalog, rejects appends outside that boundary.
- Payloads are encrypted at rest, with the data key stored outside the volume
  and snapshots.
- Snapshots should be copied off-host.
- Containers run as non-root with a read-only root filesystem.

The [architecture](architecture.md), [security](security.md),
[API](api.md), and [operations](operations.md) guides cover each of these in
depth.

## Embedded Go library

```go
store, err := stellarjay.OpenStore(".stellarjay")
if err != nil { /* handle error */ }
defer store.Close()
root, err := store.Append(stellarjay.Context{Actor: "agent"}, stellarjay.AppendOptions{
    Type: "business.fact", Command: "fact assert", Payload: fact,
})
```

`OpenStore` is a local-development convenience that co-locates the key and data.
Production processes must use `OpenStoreWithDataKey`; the server enforces this.

### Many changes in one write

`AppendBatchAt` saves a list of events in order, all or none. An import or a sync
writes its changes in one call:

```go
root, err := store.CurrentRoot()
if err != nil { /* handle error */ }
hashes, err := store.AppendBatchAt(stellarjay.Context{Actor: "sync"}, events, root)
```

- Every event reaches the disk before the root moves to the last one, so readers
  see the whole batch or none of it, and so does a restart after a crash.
- If one event is refused, nothing is written and the error names that event.
- Each event is stored on its own, so any one can be corrected, undone or erased
  later without touching the rest.
- The write goes through only if the root is still the one passed in.
- Split a very large import into batches of a few thousand events. Other calls
  wait while a batch is written.

### Lists and search

Package `view` keeps the current state of a store in memory, so a Go program can
list, search, filter and sort it:

```go
v, err := view.Open(store)
if err != nil { /* handle error */ }
overdue, err := v.Query(view.Query{
    EntityPrefix: "business:",
    Search:       "harbor",
    Where: []view.Filter{
        {Field: "membership.status", Op: view.Is, Value: "active"},
        {Field: "dues.balance", Op: view.More, Value: 0},
    },
    Sort:  []view.Order{{Field: "details.name"}},
    Limit: 50,
})
```

- A record is one entity with the fact in force for each predicate, following the
  same correction and retraction rules as everything else. Each value carries its
  event, its author and its time.
- A field is a predicate, or a predicate and the keys inside its value:
  `membership.status`.
- Search finds every word in any order, and a phone number however it is written.
- The view reads new events before it answers, so a query sees every write that
  finished before it. Undone and erased facts leave it the same way.
- `History` lists every fact about one entity and how each one stands now.
- `Open` rebuilds the view from the store, so there is nothing extra to back up.
  The view holds decrypted values in the memory of the process that opened it.

### Undo

A view can preview an undo and then do it:

```go
request := view.UndoRequest{EventIDs: []string{eventID}, Reason: "wrong number"}
plan, err := v.PlanUndo(request)
if err != nil { /* handle error */ }
// plan.Changes holds each current value before and after.
result, err := v.Undo(stellarjay.Context{Actor: "ada"}, request, plan.PlanID)
```

- Select single events, everything one author wrote since a time, or everything
  after a checkpoint. `After` with a checkpoint's root restores that checkpoint.
- The undo does exactly what the plan showed. If a later write would change its
  effect, it is refused and nothing is written.
- Undoing many changes is one write, all or none.
- An undo is a new event with its own author and reason, so it shows in `History`
  and can be undone. Pass `result.Retractions` as the `EventIDs` to take it back.
- It follows the same rules as the `undo_changes` tool of the MCP server.
 

To erase permanently from an embedded store, call `PlanErase`, show or check the
plan, then pass its `PlanID` to `Erase`:

```go
request := stellarjay.EraseRequest{EntityIDs: []string{"person:42"}, Mentions: []string{"ada@example.com"}}
plan, err := store.PlanErase(request)
if err != nil { /* handle error */ }
result, err := store.Erase(stellarjay.Context{Actor: "kyle"}, request, plan.PlanID)
```

The library does not check roles, so the calling program decides who may erase.
Take a snapshot afterwards, discard the older ones, and keep the result of
`ExportErasures` with your backups.
