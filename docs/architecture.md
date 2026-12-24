# Hosted architecture

## Trust and data flow

```text
agent or operator
    |
    | HTTPS + bearer credential
    v
Caddy (public ports 80/443)
    |
    | private Compose network
    v
Stellar Jay server (single non-root writer)
    |                    |
    | encrypted nodes    | consistent encrypted snapshots
    v                    v
data volume          backup volume -> mandatory off-host copy

data-key file and credential hashes are mounted as separate Docker secrets
```

The service uses a single writer, which keeps every write in one ordered
history. The storage format is a linear Merkle chain with a mutable root ref.
One process serializes writes with an in-process lock and holds an
advisory volume lock at `.writer.lock`; a second process fails to open the same
store. Refs are atomically replaced only after a content-addressed node is
durable. Do not run multiple Stellar Jay replicas against one volume, including on a
shared network filesystem whose locking behavior has not been proven.

Unix-family builds use kernel-released `flock` or `fcntl` advisory locks, so an
unclean process exit does not strand ownership. The portable fallback for
non-Unix targets uses exclusive file creation; after a crash on such a target,
an operator must confirm no Stellar Jay process owns the store and remove the stale
`.writer.lock` before reopening it.

## Write contract

Every hosted write carries two independent safety controls:

1. `expected_root` implements compare-and-swap. If another writer committed
   first, the server returns `409 conflict` and the caller must reread/reconcile.
2. `Idempotency-Key` identifies one logical operation for one credential. The
   server hashes the credential ID plus key into the node. Retrying identical
   content returns the original node, even after later events; using the same key
   for different content returns `409 conflict`. The node stores the content
   check as an HMAC-SHA-256 keyed from the data key, so checking a guess at
   a payload requires the key. Retries of events recorded by earlier versions
   still replay.

The authenticated credential supplies the node's actor and role. Clients cannot
claim another identity in the request body.

## Storage and durability

Each node contains metadata, parent hashes, and an AES-256-GCM sealed JSON
payload. The SHA-256 node address covers both metadata and ciphertext. New node
files are created without overwriting an existing address, synced, and then the
root ref is written through a same-directory temporary file, rename, and
directory sync.

This ordering means a crash can leave an unreachable node, but cannot make the
root reference a partially written node. Snapshots include all encrypted nodes
and refs, so an unreachable node is retained for forensic recovery.

A batch written by an embedding program follows the same order. All of its node
files and their directory are synced first, and the root then moves once, to the
last event of the batch.

At open, Stellar Jay verifies reachable history and builds lightweight in-memory
indexes for event position and request identity. That startup work is linear in
history size. It makes idempotent replay lookup constant-time and lets the read
API load only the requested page instead of materializing the full history.

Replay separates metadata discovery from payload access. A metadata page reads
ordered identity, parent, type, actor/role, command, and timestamp fields from
the verified in-memory index without reopening, decrypting, or authenticating
sealed payloads. Clients bind subsequent pages
to the first observed root, classify domain events, then retrieve selected
payloads by opaque event identity in bounded batches. Selected reads verify the
full content address and AES-GCM authentication before returning plaintext. This
means a damaged or key-mismatched foreign payload does not block another
application's metadata scan or valid selected payloads. Full administrative
verification still authenticates every reachable node and payload.

## Permanent erasure

An erasure removes the contents of events and keeps the chain intact:

1. Stellar Jay removes leftover files of failed writes, which are outside the
   history but may hold the same data.
2. It appends a `stellarjay.erase` event. Its sealed payload names each erased
   event with a digest of what will remain of it, and marks erased entities as
   closed.
3. It rewrites each named event without its payload and request hash, then reads
   it back. If the process stops here, the next open finishes the work from the
   record.

Event hashes, parent links, named refs and pinned roots stay valid. An erased
event is verified against the digest in its record in place of its content
address, so editing one, or blanking an event that no record names, fails
verification. The record itself is sealed with the data key and has a reserved
type that no append can use.

The type, actor, role, time, entity ID, command, request ID and parents of an
erased event remain. `scrub_metadata` also blanks the entity ID and command.

Facts are folded into current state, so removing only the newest value would make
an older one current again. The plan includes every earlier fact that would
resurface this way. This applies to events that use the fact payload
conventions; an application with its own event types selects its own events.

Erasing an entity closes it: later writes to it are refused, so an import cannot
add the data back. An eraser can reopen it.

Upgrade every program that opens a store before its first erasure. Earlier
versions refuse to open a store that has one.

## Scaling boundary

The reference deployment serves any number of clients through one writer per
organization, on one durable host, with frequent off-host snapshots for
recovery.

Run each store on local disk with a single replica; the writer lock and atomic
ref updates rely on it.
