# Argon Architecture

## Overview

Argon is a Git-like version control layer for MongoDB: branch, time-travel,
merge and restore data through reviewable changes. It is built on a
write-ahead log (WAL) whose replay is **deterministic by construction**, with
branches implemented as pointers into that log.

This document describes the system as implemented today. Where a capability
is planned but not built, it says so explicitly.

## Design principles

1. **Determinism first.** Replaying the same WAL prefix any number of times
   yields the same state. Every consumer (time travel, branching, restore,
   diff) is built on this property, so it is enforced structurally, not by
   convention.
2. **Physical log, not logical log.** The WAL records outcomes (full
   document images), never expressions (filters / update operators).
   Expressions are resolved exactly once, at write time.
3. **Branches are pointers.** Creating a branch writes one metadata document
   — O(1), no data copying. State is reconstructed on demand by replaying
   the branch's ancestry chain.
4. **Ordering, never density.** LSN sequences may contain gaps (failed
   writes, migrated no-ops). Consumers rely only on order.

## System components

```
┌────────────────────────────────────────────────────────────┐
│  Clients: CLI (argonctl) · Go SDK · Python SDK · REST API  │
└──────────────────────────────┬─────────────────────────────┘
                               │
┌──────────────────────────────▼─────────────────────────────┐
│  Core services (Go, internal/)                             │
│  ├─ wal.Service          append/query the log              │
│  ├─ wal.Sequencer        distributed LSN allocation        │
│  ├─ branch.Service       branch metadata & ancestry        │
│  ├─ materializer         deterministic replay              │
│  ├─ timetravel           historical state queries          │
│  ├─ restore              reset / branch-from-history       │
│  ├─ driver (interceptor) write-time filter resolution      │
│  ├─ snapshot             image layer: bounded replay depth │
│  ├─ importer             bulk import into put entries      │
│  ├─ ingest               change streams → entries: capture │
│  │                       of checked-out branches, and      │
│  │                       following an external database    │
│  ├─ source               which database a branch follows   │
│  └─ migrate              v1 → v2 WAL migration             │
└──────────────────────────────┬─────────────────────────────┘
                               │
┌──────────────────────────────▼─────────────────────────────┐
│  MongoDB (storage)                                         │
│  wal_log · wal_branches · wal_projects · wal_counters      │
└────────────────────────────────────────────────────────────┘
```

## The WAL

### Entry format (schema v2)

Every data entry is a self-contained physical record about exactly one
document:

| Field | Meaning |
|---|---|
| `lsn` | Position in the project's sequence (unique per project) |
| `project_id`, `branch_id` | Ownership; branch IDs everywhere, including control entries |
| `operation` | `put` \| `delete` \| control ops (`create_branch`, ...) |
| `collection`, `document_id` | The document the entry is about |
| `post` | Compressed full post-image (required on every put) |
| `pre` | Compressed pre-image (puts over existing docs, deletes) — powers diff, undo, audit |
| `txn_id` | Capture/merge transaction grouping; published heads cover complete batches |
| `actor` | Explicit programmatic writer or persisted native branch label |
| `v` | Schema version (2) |

Replay is a pure fold: `put` ⇒ `state[document_id] = post`, `delete` ⇒
`delete(state, document_id)`. No filter or update operator is ever
re-executed during replay — that is what makes materialization
deterministic. `Append` validates these invariants at the write boundary.

Post/pre-images are compressed per entry (zstd by default, with gzip/snappy
variants and a "don't compress if it doesn't help" floor).

### LSN allocation

LSNs are reserved through an atomic `findOneAndUpdate($inc)` on a per-project
counter document (`wal_counters`), so any number of Argon processes can write
concurrently without collisions. Failed writes leave gaps; reservations are
never rolled back (a rollback under concurrency could hand a used LSN to a
later writer). Batches reserve one contiguous range and must be
single-project.

## Branches and ancestry

A branch is `(id, parent_id, base_lsn, head_lsn, discarded_ranges)`:

- `base_lsn` — the fork point: the parent-chain LSN this branch started from.
- `head_lsn` — the newest entry belonging to this branch. Writers advance it
  with transactional compare-and-set against the observed head; restore may lower it.
- A branch's own entries live in `(base_lsn, head_lsn]`. Everything at or
  below `base_lsn` is inherited from the ancestry chain via `parent_id`.

**Materialization** walks the chain root-first: each ancestor contributes
only its own entries up to the next fork point. Sibling branches never
appear in each other's chains — isolation falls out of the traversal.
Deleted parents still anchor their descendants' history (branch metadata is
soft-deleted).

### Reset and discarded ranges

`argon restore reset --lsn T` records the abandoned window `[T+1, M]` in the
branch's `discarded_ranges` and lowers the head. `M` is the branch's
high-water mark: the highest LSN its history has ever reached. The entries
stay in the WAL for audit; materialization skips them.

The skip rule is `segment upper bound > range end`: because the sequencer
never rewinds, any post-reset write or fork lands strictly above `M`, while
every view captured *before* the reset — a fork, a `--backup` branch, a pin —
sits at or below it. Those views therefore keep all the history they
legitimately captured, and post-reset readers never resurrect it.

Three details make that rule hold in every sequence of operations:

- **The window ends at the high-water mark, not at the head.** After two
  resets in a row the head is already below the first window. Ending the
  second window at that head would put views captured inside the first
  window "after" the second reset, and they would lose the history between
  the two targets. Releases up to 2.1.5 recorded the head; such ranges are
  read with their corrected end (`Branch.EffectiveDiscardedRanges`), so
  existing data needs no migration.
- **A reset cannot target discarded history.** An LSN inside an earlier
  window is not on the branch's timeline: as a head it would show the
  discarded writes until the next write hid them again. The reset is
  refused, and the error names the nearest valid target.
- **Discarded history stays addressable up to `M`.** It can be read
  (`time-travel query --lsn`) and forked (`restore branch`), immediately
  after the reset and later. Forking is how discarded work is recovered. A
  `--time` selector resolves to where the branch stood at that moment, so
  it can land in a discarded window: `restore branch --time` then recovers
  that state, while `restore reset --time` is refused as above.

## Snapshots (the image layer)

A snapshot captures the fully materialized state of one collection on one
branch at one LSN — including everything inherited through the ancestry
chain. Materialization then starts from the nearest usable snapshot and
replays only the delta above it, which bounds read cost regardless of how
long the branch's history grows. Reads below a snapshot, and branches
without one, fall back to full replay unchanged.

- **Storage**: content-addressed chunks (hex SHA-256 of the compressed
  bytes, ~4MB pre-compression, zstd); manifests always in `wal_snapshots`.
  Identical content stores once, so snapshots of slowly-changing
  collections share almost all their chunks. New frames store the BSON
  returned by collection replay for checkout.
- **Chunk store backends** (`ARGON_SNAPSHOT_STORE`):
  - `mongodb` (default) — chunks in `wal_snapshot_chunks`; zero
    configuration, works everywhere.
  - `s3` — recommended for cloud. `ARGON_S3_BUCKET` (required),
    `ARGON_S3_PREFIX`, and `ARGON_S3_ENDPOINT` for S3-compatible stores
    (MinIO, R2, Ceph; switches to path-style addressing). Credentials and
    region resolve through the standard AWS chain. Uploads of
    already-present content are skipped (HeadObject on the content
    address).
  - `gcs` — `ARGON_GCS_BUCKET` (required) and `ARGON_GCS_PREFIX`. Google
    Cloud Storage uses Application Default Credentials and creates chunks
    only when no live object exists at the content address.
  - `filesystem` — `ARGON_SNAPSHOT_DIR`; sharded directories, atomic
    write-then-rename. For self-hosted deployments without an object
    store.
  All four share the same contract and end-to-end snapshot tests (S3 runs
  against MinIO in CI and GCS runs against an opt-in emulator). GC reclaims
  orphaned chunks through the same interface.
- **Lookup**: materialization searches the leaf-most ancestry hop first — a
  leaf snapshot covers the entire inherited chain beneath it. Within a hop,
  the newest usable snapshot inside the segment's LSN window wins. At the
  same LSN, reads prefer ordered frames. If a chunk fails to load, reads
  try other usable manifests for the same branch, collection and LSN.
  If none can supply the snapshot, the read returns the chunk error.
- **Reset interaction**: reset never touches snapshots. A snapshot at LSN
  `S` is itself a read with upper bound `S`, so it left out a discarded
  range only if the range was already recorded when it was built (the
  manifest stores that count as `RangesApplied`) and ended below `S`. A
  reader may start from a snapshot unless some range overlaps the
  snapshot's history, was not left out by the build, and must be skipped by
  that reader. This covers a reset that happens after the snapshot was
  built and a snapshot taken at an LSN inside an already discarded window;
  both keep serving the forks, pins and historical reads that retain the
  pre-reset view. Post-reset snapshots are valid for everyone again.
- **Incremental**: `CreateSnapshot` materializes through the snapshot-aware
  path itself, so each snapshot builds from the previous one plus the delta.
  It materializes one collection at a time and keeps the compressed chunks
  until the branch is ready. Under the publication lock it writes the chunks
  and then publishes the manifests. A failed materialization gives GC no
  new coverage.
- **Automatic**: both programmatic writes and committed native capture batches notify the snapshot service;
  once a branch head advances a threshold past its newest snapshot (default
  1000 LSNs, checked at most every 64 writes per branch), a snapshot is
  taken off the write path. `argon snapshot create/list` does it manually.
- **Reclamation**: deleting a branch (which requires it to have no
  children) drops its WAL entries, its manifests and any chunks no other
  manifest references.

### Stored field order in collection replay

Checkout (including re-checkout after restore) and snapshot creation use the
same collection replay. Decoded values determine which documents exist and
what they contain at the requested position. A stored WAL post-image or
snapshot frame supplies its bytes only if it identifies the same document,
is trusted for that role and matches the decoded value under the merge
comparison, including `_id`. Its BSON must also encode identically after
decoding in stored field order, with unique names in every document,
including JavaScript code scopes and documents nested inside them. Array
indexes must start at `"0"` and be consecutive, subtype-2 binary values
must carry their inner length, and regex options must be sorted.
A post-image marked `attached_unverified` cannot supply order. A follower's
`current` image can. When an image fails these checks, replay encodes the
decoded document. Map fields use name order at each depth, and the first
top-level `_id` supplies identity, preserving compound key order. The
decoder keeps a JavaScript scope's own fields as an ordered document,
including repetitions, while embedded maps keep one value per name.
Snapshot frames include `_id` in name order. MongoDB stores it first on
checkout.

Programmatic writes look up prior document values with the single-key decoded
read. Undo uses decoded documents for restoration. Both paths can write fields
in name order.

## Agent sandboxes and the MCP server

A sandbox is a branch forked from a parent, checked out into its own
physical database and stamped with a TTL (`argon sandbox create -p proj
--ttl 1h`): hand an agent the connection string, merge what you like,
undo what you don't, and let `argon sandbox sweep` reclaim whatever is
left when the TTL passes (deletion reclaims WAL entries, snapshots and
chunks). `keep` removes the TTL; `extend` pushes it out.

`argon mcp` serves this workflow to AI agents over the Model Context
Protocol (stdio): `argon_sandbox_create` returns a connection string,
`argon_diff` / `argon_merge_preview` / `argon_merge_apply` bring the work
back, `argon_undo` reverts it, `argon_sandbox_discard` throws it away.
The MCP server supervises a change-stream ingester for every sandbox it
hands out, so agent writes become versioned history without anyone
running `argon watch` by hand. Register with an MCP client, e.g.
`claude mcp add argon -- argon mcp`.

### Dataset pins (reproducible evals)

A pin is a named, immutable reference to a branch state — Argon's tag,
whose referenced captured history is protected from garbage collection and
resets while the pin exists. `argon pin create -p proj --name eval-v1`
pins the current head (or `--lsn` / `--time`); `argon pin sandbox` forks
a TTL sandbox that starts at exactly the pinned state; `argon pin branch`
makes a durable branch instead. Pin an eval dataset once, fork a fresh
sandbox from the pin for every run, and the input state is identical no
matter what happened to the branch since — resets included, because
discarded ranges only apply to readers whose bound lies beyond them, the
same rule that keeps pre-reset backup branches intact. Deleting a branch
with pins is refused (like deleting a branch with live children); deleting
the pin releases its history to the next GC run. Pins do not replace independent
backups. The MCP server exposes
`argon_pin_create` / `argon_pin_list` / `argon_pin_sandbox`, the REST API
`/projects/:p/pins`.

## Diff and merge

A merge goes from a branch into its parent, through a plan that is computed,
persisted for review, and applied once against the exact heads it was
computed for. `argon diff` shows the plan without persisting it.

The plan is a three-way comparison per document: base (the branch's
inherited state at its fork point), ours (the parent now) and theirs (the
branch now), by canonical BSON equality of whole documents. A document the
branch did not change is left alone; one only the branch changed is adopted;
one both changed the same way needs nothing; one both changed differently is
a conflict, resolved for the whole plan by `--strategy theirs` or `ours`.

**Cost follows the change.** The branch's state is its fork state with the
branch's own entries folded on top, so the two can differ only in documents
those entries are about. The plan is therefore built from the documents
named by the branch's own visible entries in `(base_lsn, head_lsn]`. For
each, theirs is the newest of those entries, and base and ours are point
reads along the ancestry chain: each segment is asked for the document's
newest visible entry through the `(branch_id, collection, document_id, lsn)`
index, and the first segment that has one answers. Ancestry bounds,
discarded ranges and reclaim floors apply exactly as in a full replay, and
the test suite holds this path to a reference that materializes all three
states, on randomized histories with resets, nested branches, snapshots,
garbage collection and look-alike `_id` values.

What it does not avoid:

- **Reclaimed history.** A point read that finds no entry for a document in
  a segment has shown the document unchanged there only while that segment's
  entries are all in the log. Where garbage collection has deleted some, the
  segment's snapshot is the record, and it is loaded once per collection and
  side — a read the size of the collection. Snapshot chunks are sorted by
  key but the manifest does not index them, so one document cannot be
  fetched alone. The reclaim floor says where that is the case. Releases up
  to 2.1.5 recorded none, so below the newest snapshot manifest of that time
  the log is treated as possibly incomplete as well. An entry at or below a
  floor is never used as evidence: a deletion may have removed a newer one.
- **A reclaimed branch log.** If garbage collection has deleted entries of
  the branch being merged, its log no longer names every document it
  changed, and the plan is computed by materializing the three states in
  full.
- **History from before typed document keys.** Entries written up to 2.0.x,
  and entries rewritten by the schema-v1 migration, store document keys in
  several forms, some shared between different `_id` values. They are not
  read one document at a time: where a branch's entries of a collection
  start with such an entry, the plan is computed in full, with the errors
  that path has always reported.
- **A very long branch log.** The branch's own entries are scanned once. Past
  200,000 of them the states are materialized instead, which reads each
  document once however often it was rewritten.
- **Applying.** Apply writes each change; that is proportional to the plan.
- **The drain before the plan.** Diff and merge preview first drain the
  capture of the branch and of its parent, so that completed native writes are
  in the log. Draining opens the change stream at its stored position, and
  MongoDB scans the oplog written since, whichever database it was written
  to. If a checked-out parent has a saved capture actor, checkout keeps its
  position current while it copies, so the new branch's own copy is not in
  that scan. Anything else written to the deployment since the parent was
  last drained or watched still is: keep `argon watch` or a managed process
  on a parent that sits beside heavy unrelated writes.

## Garbage collection (retention window)

`argon gc` (and `Services.RunGC`) deletes WAL entries that no reader can
ever need again. Per (branch, collection), the reclaim cutoff is

```
min( S_R,  min over live children of S_i )
```

where `S_R` is the newest snapshot that is valid for every possible reader
and lies at or below `R`, the last LSN older than the retention window
(default 7 days), and `S_i` is the newest snapshot at
or below each live child's fork point — children and all their descendants
read the parent's segment with an upper bound pinned to the fork, so they
can only be served by snapshots at or below it. Dataset pins enter the
same minimum as readers at their LSN while they exist: a pin at `P` clamps the
cutoff to the newest snapshot usable at bound `P`, and to zero — nothing
reclaimed — while no such snapshot exists. Entries at or below the
cutoff are deleted; control entries stay.

The cutoff is a snapshot rather than `R` itself because a read inside the
window starts from the newest snapshot at or below it and replays upward:
it needs the entries between that snapshot and the window, although they
are older than the window. Every LSN inside the window therefore stays
exactly readable after GC, as do forks and pins.

**Reclaimed history is refused, never misread.** Before deleting, GC
records the cutoff as the collection's reclaim floor on that branch. A
read replays from a snapshot (or from the start of a segment) upward; if
that replay would cross entries at or below the floor that the reader does
not skip as discarded, it fails with "history reclaimed by garbage
collection" instead of returning a state without those writes. The floor is
checked after the entries are read, so a GC run that completes during a
read is caught as well. Operations that would commit a branch to such a
position — `restore reset`, `restore branch`, `pin create --lsn`, an undo
range reaching into it — are refused up front. Positions that sit exactly
on a retained snapshot stay usable. GC runs performed by releases up to
2.1.5 left no floors behind; positions those runs reclaimed are not
detected.

Two consequences worth stating plainly: history without snapshot coverage
is **never** deleted, no matter how old — and reclaiming entries ends
time-travel, audit and undo below the cutoff, which is exactly what a
retention window means. With automatic snapshots every ~1000 LSNs, up to
that many entries just older than the window stay until the next snapshot
falls out of it.

Snapshots and GC bound replay and reclaim eligible history. Total storage
still grows with active branch states, existing pins and write volume inside
the retention window; retention is not a fixed disk-space quota.

## Write paths

There are exactly three ways state enters the WAL, and none reimplements
MongoDB:

1. **Checked-out branches (applications)** — writes go to the physical
   database through any MongoDB driver; the change stream feeds the WAL
   (see the ingest package). mongod evaluates every filter, update
   operator, index and pipeline.
2. **Programmatic writes (`walwriter`)** — imports, merges, undos, seeding
   and tests append explicit document states: `Put(collection, document)`
   and `Delete(collection, id)`. Pre-images are captured automatically via
   point lookups, puts batch into contiguous LSN ranges, and writes to
   live branches are rejected (their WAL is fed by the change stream).

3. **A followed source database** — a branch that follows an
   external database receives that database's change stream as entries (see
   [Following an external database](#following-an-external-database)).
   It is the branch's only writer.

The in-process Mongo emulation that once backed an SDK write path — filter
matching, update-operator application, a mongo-like Collection surface —
is gone. Expression evaluation survives only as a migration artifact
(`internal/mongoexpr`): the v1→v2 WAL migration must resolve legacy
expression entries one final time, and canonical BSON
comparison/serialization lives there for snapshots and diffs.

### The wire-protocol proxy (`argon proxy`)

Checked-out branches have machine-generated physical database names
(`argon_br_<id>`). The proxy (`internal/wireproxy`) gives them stable,
human-readable connection strings instead:

```
mongodb://proxy-host:27018/<project>~<branch>?directConnection=true
```

It is a TCP proxy that parses OP_MSG frames from the client, rewrites the
`$db` field of commands addressed to a branch alias (`project~branch`) to
the branch's physical database, and forwards everything else byte-for-byte
— responses are a raw copy in the other direction. mongod still evaluates
every query; the proxy only routes.

Honest constraints: compression is negotiated away (the proxy blanks the
handshake's `compression` field so OP_COMPRESSED never appears);
`directConnection=true` is required (topology discovery would hand clients
the upstream's own address); with auth, `authSource=admin` must be
explicit because the URI database is the alias. Aliases that don't resolve
(unknown project/branch, or a branch that isn't checked out) get a
synthesized `{ok: 0}` command error naming the proxy, not a dropped
connection. The proxy is a router, not a security boundary: it listens on
loopback by default, forwards non-alias traffic untouched, and relies on
the upstream deployment for authentication. Frames are length-checked
before parsing and a malformed one ends only its own connection. Capture
stays asynchronous through the change-stream ingester
— the proxy is deliberately only the routing layer. It is the natural
place to one day close the ingest-lag window (see the roadmap), but not
by parsing writes: the change stream already hands the ingester
before/after images, transaction resolution and mongod's commit order for
free, and re-deriving those in the proxy would mean reimplementing
MongoDB write semantics — the one thing this design refuses to do.

## Following an external database

Online import, the `argon source` commands and write-back are available by
default. The experimental options `--auto-resync` and `--enable-source-images`
are off by default and each requires
`ARGON_EXPERIMENTAL_SOURCE=1`. A followed branch keeps its write and
checkout restrictions regardless of the switch. See [Limits](#limits).

`argon import database --online` imports a database that is in use and leaves
the new project's `main` following it. Use
`argon merge apply <plan-id> --write-back --approve <digest>` to write a
reviewed plan to that source. Both rest on one decision.

### The decision: copy and follow, not adopt in place

`main` stays what every branch is, a pointer into the WAL. The source
database is copied into it and then followed through its change stream. The
source is never a branch's physical database.

The alternative was to adopt the source in place: record it as `main`'s
physical database and run ordinary capture on it. That would have reused the
capture path unchanged and made a merge into `main` a write to the source for
free. It was not chosen, for three reasons:

- **Every destructive path would have had to learn an exception.** Checkout
  refresh, release, discard and the sandbox sweep all drop "the branch's
  physical database". With the source in that role, its safety would depend
  on each of them remembering not to. With copy-and-follow no branch record
  ever names the source, and the drop function accepts only databases Argon
  created.
- **Capture is allowed to change the database it watches.** It enables pre-
  and post-images on every collection and inserts marker documents to prove
  that a transaction's events are complete. Both are right for a database
  Argon made and wrong for one it did not.
- **It only works on one deployment.** A physical database lives next to the
  metadata. A production database usually does not.

The price of the decision is one copy of the data in the WAL, and a follower
that needed its own answers to the two things capture does by writing.

### Online import

A copy made with ordinary cursors while the source is written reads different
documents at different moments. It becomes a state of the source through the
source's own change stream:

1. Take the primary's cluster time `T0`, and only then list the collections.
   A collection created before `T0` is in the list; one created later
   arrives through the stream. Open and read a change stream with the replay's
   options and start position to check that the source can serve it. Online
   dry-run stops after preflight and estimates document counts without
   reserving a project.
2. Start a causally consistent session at `T0` and copy every listed collection
   into put entries with majority read concern. The document key preserves
   the BSON type of `_id`, including an explicit null. Each batch commits
   its entries and a conditional head update in one metadata transaction.
   The first expects the creation LSN. Later batches expect the head the
   preceding batch committed, including across collection boundaries.
   A mismatch fails the import before publication.
3. Verify that the branch still has the head written by the copy, then
   replay the change stream from just after `T0` on top of the copy. Each
   entry is a whole document, so applying a change the copy already contained
   leaves the same document.
4. Stop when the stream's position has passed the primary's cluster time
   taken after the last read. The branch now holds what the source held at
   that position, and that pair (LSN, cluster time) is published. Deployment
   capture health checks publication in the same metadata snapshot as the
   branch and checkpoint.

A write made during the import is in the copy, in the replayed stream, or in
both; it cannot be in neither, because the reads cannot show less than `T0`
and the stream starts there. Majority reads matter for the opposite error: a
read must not show a write that later rolls back, since no event would ever
correct it.

The copy has to finish while `T0` is still in the source's oplog. That is the
same bound MongoDB's own initial sync has, and exceeding it fails the import
rather than publishing something unproven.

### Following

The follower (`internal/ingest/follow.go`) turns each change event into a
physical entry, as capture does, and differs where the source is not Argon's:

- **Completeness without markers.** Entries are grouped by cluster time and a
  group is published once the stream has moved past its cluster time: either
  a later event arrived, or the stream's resume token, which advances with
  the oplog even when nothing concerns this database, stands at a later time.
  The cluster time is read from the token. MongoDB documents resume tokens as
  opaque; their encoding has begun with the cluster time since 4.0.7, the
  follower verifies the decoded value against the server's clock before
  relying on it and refuses to run if it cannot, and a test pins the property
  against the server in use.
- **Exact documents without images.** An update without an attached
  post-image is read from the source with a snapshot read at the update's
  cluster time, the same read capture uses for writes that reach a new
  collection early. It is exact, and it is only available inside MongoDB's
  snapshot history window. Outside it the follower stops as degraded, unless
  the operator allowed an inexact catch-up, which is the import's replay
  again: store the document's current state, and declare the branch
  consistent once the stream has passed every such read. The range in between
  is recorded in the capture status as inexact.
- **Two deployments.** Entries, head and resume token commit together on the
  metadata deployment, so exactly-once does not depend on where the source
  is.

A follower and a resync take the same per-branch lease in `wal_ingest_state`.
The metadata primary's clock determines acquisition, heartbeat timestamps
and expiry. The owner releases a fresh lease on exit. Once the heartbeat
expires, the owner loses the lease and another run can take over.
Renewals, capture status writes and transactions that publish the log,
branch head and stream position require a fresh lease. Those transactions
also check the branch's source and checkout state. Detach removes the
saved state and a previous owner cannot write into a recreated record.
A follower stops after a full lease period without a successful renewal.
Lease acquisition records an expired owner or an orphaned live report in
the same metadata update as the new owner. The replacement clears the
unverified marker in the exact checkpoint transaction once replay reaches
the source primary's cluster time observed after acquisition. Resync clears
it in the transaction that completes replay.

A single metadata snapshot joins the branch, project and saved checkpoint,
with lease freshness evaluated by the metadata server's `$$NOW`. Outside a
transaction, an expired heartbeat triggers one reread of the whole result
in a fresh snapshot independent of the caller's session. Lease acquisition
and resync admission use the transaction's own snapshot. Deployment status
filters out importing projects after the project join, before loading their
checkpoints.

The loader in `internal/ingest/source_status.go` derives the stored follower state,
source mode, capture error, owner freshness, takeover and unfinished-resync
markers, checkout, publication, saved head, source position and evidence
for an exact checkpoint at the current branch head. It also checks the
stored beginning and reason of any open inexact range. Head comparisons
distinguish a missing LSN from an explicit zero. The token time must match
the saved source time, except when an idle stream returns its stored opening
boundary one tick ahead of the time the primary has confirmed. Each position
write stores a SHA-256 digest of the raw resume token or, when there is no
token, the BSON timestamp value of `start_at`. The digest is part of
`capture_status.source`, which older position writers replace in full.

`ingest.Evaluate` returns the verdict kind, stable reason, message and next
action. Only a published, released branch at a verified exact checkpoint
with a usable position, a live owner or a clean stop, and no outstanding
error, marker or inexact range can be healthy. A live follower opening its
stream from a checkpoint admitted as healthy reports `restarting` until the
stream opens. Source status and deployment health accept this verdict.
Write-back preflight requires `exact`. A single-branch read of an unpublished
project reports `importing`. Follow and resync admission map the same reasons
to the work each command can perform. The operator table documents their
order of precedence in
[the operations guide](OPERATIONS.md#what-argon-source-status-reports-and-what-to-do).

A subsequent ordinary resync uses its stream preflight to check whether
the saved position can still be resumed. A confirmed stream gap allows the
comparison, after the usual preflight on the new boundary.
A head that moved without the follower, or a saved position another process
replaced, ends following as degraded and requires a manual resync. Automatic
resync checks its own experimental gate at follow entry and handles gaps in
the source stream and unfinished resyncs.

The source binding in `wal_sources` keeps the identity from import. Every
connection to an ID-bound source must prove the same replica-set ID. A
binding by set name and member hosts supports following and resync when
the set name and at least one recorded member still match. Write-back and
enabling source images require a recorded ID, or a binding that recorded a
TLS-verified MongoDB Atlas connection (`atlas_tls`), since distinct
deployments can report the same name and hosts. A network failure during
`replSetGetConfig` stops the identity check with an error.

A snapshot read at a cluster time shows a document after everything that
committed at that time. Within a multi-document transaction an earlier change
to a document may therefore be stored with the document's state at the end of
the transaction. Published heads are unaffected, because a head never falls
inside a cluster time.

Collection drops and renames stop the follower as degraded, as they stop
capture: the WAL has no operation for them. They are repaired by a resync
rather than handled in the stream, for three reasons. A drop or rename
happens at one cluster time, so its effect on the branch (a delete per
document, and for a rename a put per document as well) would have to be
published as one group, whose size is the collection's; publishing it in
pieces would be an inexact range nobody asked for. Derived from the branch's
own state it is only right while that state is exact: during a catch-up the
branch may hold a later state of a document than the one the rename moved,
and nothing would correct it afterwards. And the same machinery is needed
anyway for a position the oplog no longer holds, where there is no event to
derive anything from.

### Resync

`internal/ingest/resync.go` brings a followed branch whose follower ended as
degraded back to the source, in place. It is the import's copy-then-replay
with the copy replaced by a comparison, because the branch already has
documents:

1. Acquire the branch's lease, take the source primary's cluster time `T0`,
   probe the change stream with the replay's options and start position,
   then list the source's collections.
2. Record mode `catch_up`, the LSN the inexact range starts at, the resync
   marker and the stream's start position before writing any branch entries.
   Clear the previous resume token in the same transaction. If a preflight
   check fails, the previous capture status is preserved.
3. Source to branch: read every source document with majority reads in a
   causally consistent session that starts at `T0`; append a put unless the
   branch's newest entry for the document is a put of the same bytes.
   Flush each batch at the document-count, raw BSON or encoded selector
   byte limit.
4. Branch to source: walk the branch's document keys, look each batch up on
   the source by `_id` in the same session, and append a delete for every
   document the source does not have. A dropped collection has none of its
   documents on the source; a renamed one is that plus step 3's puts under
   the new name. Collection-level changes thus become the document-level
   operations the WAL has.
5. Check that the branch still has the head from the comparison's last
   batch. A mismatch leaves the resync unfinished. Replay the change stream
   from the `T0` boundary held in memory until it has passed every read.
   The transaction that stores the first head proven equal to the source
   also clears the marker and records the range.

The deletes are covered by the import's argument. A document found missing in
step 4 was either removed before `T0` (the delete is the only record of it)
or after (its event is replayed on top, harmlessly), and one that is inserted
after being found missing is put back by its insert event, which is stored
after the delete.

Step 4 does not hold a collection in memory. The keys come from the WAL's
`(branch, collection, document, lsn)` index, read in key order with one key
at a time. Each batch is resolved to the branch's live documents with the
materializer's point read. For an ordinary collection in the source catalog,
`$in` queries check the batch against the source. Both lookups budget the
encoded selector size, including expansion for typed metadata keys. A name
outside that catalog, including a name now used by a view, is pruned as absent. Where
garbage collection has reclaimed part of a collection's history
the log no longer names every document, and the collection is listed from its
snapshot instead, loaded whole as every reader of reclaimed history does.
Step 3 counts a document as unchanged when its newest visible WAL entry
contains verified bytes that match the source and is above the collection's
reclaim floor. Otherwise it records the bytes read from the source.

The branch is visible throughout, and each batch moves its head. What keeps a
half-compared branch from passing for a healthy one is the status written in
step 2: the follower refuses to open a stream while the marker is set, and
the saved position is only meaningful on top of a finished comparison. A
resync that dies is run again by `source resync` or `source follow --auto-resync`.
It takes a new `T0` and compares whatever the branch holds.

A drop or rename that arrives during step 5 fails the resync as it fails the
follower, with the marker left in place.

### Write-back

Each plan fits in one BSON document, including space reserved for the
largest claim, outcome or bounded failure text. Its lossless document ID
supplies the lookup key and replacement `_id` after reload. Format 3 stores
ordered BSON in the existing change and conflict fields. Preview selects the
newest visible verified WAL image at each side's LSN, including inherited
history. If a collection contains older untyped keys, lookup falls back to
the history of each planned key. An unavailable or unverified image gets a
deterministic encoding and its name in `sorted_images`. Ordinary merges
collapse repeated document fields, including inside arrays, keeping the last
value at the first occurrence in the raw image. The first top-level `_id`
supplies document identity. JavaScript code scopes retain
their stored order and repeated names. Plans for followed
targets retain the full verified BSON so every occurrence can be inspected.
Ordinary apply can recover
replacement order from history for older plans. Programmatic puts sort Go
maps and retain the supplied order of BSON documents.

CLI preview and list preserve field order and annotate literal Extended JSON
documents. Their `exact_bytes` entries supply original BSON type and value
bytes when Extended JSON is lossy. Current saves record a provenance version and the followed
database and replica-set identity. Earlier plans, including format 3, require
a fresh preview before write-back. Only CLI JSON preview and list render
`approval_digest` alongside all images of an eligible pending plan with an
assigned ID. A present BSON null `document_key` contributes its type byte
to the digest. REST diff, preview, list and get use Extended JSON
`$numberDouble` for NaN and both infinities in their decoded plan views.

Digest scheme 1 hashes the following fields with SHA-256, in order.

1. The domain string `argon.merge.write-back`, scheme version, plan format and
   provenance version, 12-byte plan ID and project ID.
2. Target branch ID and name, source branch ID and name, source head, target
   head, fork LSN, source and target mutation versions, followed database and
   bound replica-set ID.
3. Changes in stored order. Each carries the collection, type-preserving WAL
   key, optional BSON `document_key` (type byte and value bytes), operation
   (`insert`, `replace` or `delete`), optional before- and after-images, and
   `sorted_images` in stored order.
4. Conflicts in stored order. Each carries the collection, type-preserving WAL
   key, optional base, ours and theirs images, and `sorted_images` in stored order.

Numbers, byte lengths and list counts occupy eight bytes, big-endian. Byte
fields carry their length, lists carry their count, and an optional field
begins with a zero or one byte indicating absence or presence. Present images
contribute their complete stored BSON. CLI JSON represents the resulting
32 bytes as 64 lowercase hex digits.

The claim transaction
reads the pending plan in its snapshot and compares its digest in constant
time with the explicit approval. The writer uses changes from a plan with
that same digest. The metadata claim retains `write_back.approved_digest`
for audit. Status, the apply-time conflict strategy, claim and outcome fields,
errors, and timestamps are outside the digest.

An empty write-back completes in one majority-acknowledged metadata
transaction. For a nonempty plan, admission checks image provenance and field
uniqueness. Each raw image key must match the saved key in BSON type and
bytes. Each selected after-image must start with `_id` and have a nonzero
value for any other top-level timestamp. Admission rejects byte-identical
replacements and capped collections. A replacement must modify exactly one
row. A capped-collection snapshot error ends retries. The source
transaction checks typed-key absence for an insert, or compares the live
document with the plan's verified before-image byte for byte for a replacement
or delete. Inserts and replacements write the plan's saved after-image. After
all batch writes, the same transaction reads each raw key once more before
commit. A stored image must match every approved byte, and a deleted key
must be absent. A mismatch aborts the batch and releases the claim.
Reclaiming history after preview has no effect on those checks. A collection
that existed at preflight can still be dropped before an insert. The follower
delivers committed changes to `main`.

The writer claims the plan with the source session ID and the transaction
number observed before the first attempt. Each retry has a higher number.
An acknowledged commit records the actual number. An unresolved claim
retires its session from the client pool.
The claim checks the checkpoint, updates the follower binding and transitions
the pending plan in one majority-acknowledged metadata transaction. Detach
deletes that binding and checks for recent claims in its own transaction.
Concurrent writes to the binding serialize the two operations. A two-minute
deadline starts before claim acquisition and bounds source attempts and
commit retries. Detach blocks for five minutes from the metadata server's
claim timestamp, allowing time for an already-sent commit to finish. It lists
older unsettled claims for inspection. The writer uses majority
acknowledgment to record the outcome.
The follower looks up claims on the metadata primary. A miss is remembered
only for the rest of that source transaction, since a claim is acknowledged
before its transaction starts.
For an event from a reused session, the follower selects the claim with
the highest claimed starting number below the event's transaction number and checks
the recorded commit number when present. Older claims use session identity.
The follower attributes matching entries to the merge, appends the `merge`
record and marks the plan applied in the transaction that stores them.
An acknowledged source commit also lets the writer mark the plan applied.
The writer returns a claim to pending only when it knows the transaction
aborted or the commit was never sent. A claim whose outcome remains unknown
stays `writing_back` and cannot be reused.

### Limits

- Replica-set sources only. Sharded clusters are refused.
- Write-back is tested with access control, TLS, three-member elections,
  MongoDB 6.0, 7.0 and 8.0, and MongoDB Atlas M0 and M10 (from 2.12.0).
  Sharded sources are not tested.
- Validators and collection options are not followed. Index builds and
  drops on the source are recorded for checkouts (from 2.11.0). Collection
  drops and renames end following until `argon source resync` is run; a
  source that drops or renames collections as a matter of routine (`$out`,
  temporary collections) needs a resync each time.
- Following runs through `argon source follow`. The MCP server and the REST
  control plane do not supervise it, and neither offers write-back.
- The source-images option has its own experimental gate. Operators can
  enable `changeStreamPreAndPostImages` directly on MongoDB. To enable it
  through Argon, the follower first checks the binding, lease and saved
  position and opens the change stream. If the saved position is degraded,
  replay must clear the gap or a resync must finish before the
  follower issues `collMod`. The follower checks its lease before each
  collection, and an error after a change lists the collections it altered.
  The metadata check and source alteration run separately, so a source
  alteration on another deployment can finish after lease loss.
- A resync restores the source's current state, not its history: the
  changes between the last applied one and the resync are recorded as their
  outcome only, inside a range marked inexact. A write-back that committed in
  that gap is not attributed to its merge. If the writer had not marked its
  plan applied, the plan stays `writing_back`.
- A resync reads every source document once and needs the oplog to cover its
  duration. It is not incremental.
- A resync that is interrupted leaves `main` between two states, marked as
  unfinished, until it is run again; `main` is not held at its old state
  while a resync runs.
- An update event that MongoDB cannot return because it exceeds 16 MB with
  its images ends following as degraded at that position, as does any error
  the source answers with repeatedly while nothing can be stored. A resync
  gets past it.
- A source with a time-series collection cannot be followed: its
  measurements never reach a change stream as documents. Importing one is
  refused, and creating one on a followed source ends following as degraded.
  Online import copies ordinary collections and ignores view creation,
  modification and removal during replay and following.
- A collection MongoDB does not serve at a past cluster time (a capped one
  up to 7.0; on 6.0 also any collection altered after the update) can only
  be followed exactly through attached images.
- A saved stream position that is a high-water mark is not verified by the
  server on resume. A source restored to an earlier state under the same
  replica-set ID, with an oplog that still covers the position, is followed
  on from there without the rewind being noticed.
- Processes older than this feature do not know a followed branch is
  read-only. Status reports a legacy checkout of a followed branch as
  degraded. Following, resync and write-back refuse that state. Release
  can drop the branch's own physical database through the normal drop
  guard, after which resync rebuilds the source position. The follower
  also detects a head moved by another process and stops as degraded.
- Write-back refuses an insert or replacement targeting a missing collection
  at preflight. An insert can recreate a collection dropped after preflight.

## Migration from schema v1

v1 logged updates/deletes as expressions and re-executed them on replay —
which was not deterministic (Go map iteration order). The materializer
refuses v1 data entries with an error; `argon migrate-wal --project <name>`
rewrites them in place (parents before children, LSNs preserved, no-op
entries removed). Migration is idempotent.

## Consistency model

- **Deterministic replay:** full BSON outcomes are logged. Typed IDs remain
  distinct, including ObjectID versus a same-looking string and ordered
  composite IDs. Legacy image-backed IDs are normalized when read. Some
  older WAL entries indexed an empty subtype-2 binary as four zero payload
  bytes. New entries with subtype 2 in the document key store `key_v: 2`.
  A historical put supplies its post-image and a delete its pre-image.
  A shared-key delete with no pre-image raises an ambiguous-history error.
  Current snapshot manifests attest to exact keys. Old snapshots with a
  shared key in a frame or a visible ambiguous delete cannot cover replay
  or GC. A reclaimed WAL prefix also disqualifies an old snapshot if the
  collection's snapshot frames, retained WAL or current branch state show a
  subtype-2 `_id`. Startup shares ordered WAL scans across manifests and
  their inherited prefixes. One five-second deadline covers the pending
  manifest index and the checks. The regular snapshot lookup indexes are
  built synchronously if missing. An earlier boolean-only decision is
  checked once more. Pending manifests are checked on demand or at a later
  start. Both paths persist the result. Coverage checks can then use the
  manifest alone.
  Resync copies the affected collection into the WAL from a new collection
  marker. The final checkpoint publishes its first LSN and consistent LSN
  together. Reads before that checkpoint keep their original ancestry.
- **Atomic publication:** metadata writer batches, merge data/audit/plan state,
  capture WAL/head/resume token and reset metadata are transactionally
  published. Concurrent writers compare the observed branch head/incarnation.
- **Live conflict checks:** physical merge/undo compare each current document
  with the previewed before-image inside the write transaction. A stale
  document aborts the entire batch even if capture has not advanced the head.
  Write-back compares the entire saved BSON before-image by bytes inside the
  source transaction.
- **Followed branches:** a branch that follows an external database is
  written only by its follower. Its published heads are the source at one
  cluster time, except inside ranges its capture status lists as inexact.
- **Asynchronous native capture:** completed driver writes initially exist in
  mongod. Managed API/MCP URI creation waits for readiness and a durable barrier;
  versioned CLI/API/MCP operations drain completed native writes before reading.
  Direct Go service consumers must call `Services.SyncBranch` when they need
  that synchronization. The wire proxy does not delay native acknowledgements.
- **Recovery:** checkout persists the first stream boundary, later capture
  commits resume tokens with WAL batches, and transient failures retry. This
  requires MongoDB to retain the oplog/change-stream history and exact images.
  Expired history or missing post-images becomes degraded capture, not success.
- **Transaction bounds:** native transaction events are published as complete
  batches at the branch head, including groups larger than a server cursor batch.
  An empty cursor batch alone does not prove a transaction ended: capture waits
  for a subsequent database marker or a different transaction. Cancellation
  leaves an unproven trailing group behind the saved resume boundary for replay.
  An arbitrary historical LSN inside a transaction
  is still a document-history prefix, not a transaction-consistent snapshot.
- **Undo:** compensations contain their own before-images. Missing required
  images and any later unselected document writes are reported and skipped.
  Actor filtering uses recorded labels; MongoDB change streams do not identify
  each application or user. A native branch keeps one persisted actor label.

## Capture and lifecycle prerequisites

Use MongoDB 6+ as a writable replica set; the regression environment is MongoDB
7.0.45, and CI also runs MongoDB 6.0 and 8.0 sources and an 8.0 engine. `argon doctor` checks real image/transaction permissions. Checkout
prepares materialized collections itself, and capture enables images on a
collection the application creates as soon as it sees it.

Writes that reach a new collection before then arrive without images. Capture
does not reconstruct them from the update description, which cannot convey
field order or tell a moved field from an updated one. It asks MongoDB for the
document as of the event's cluster time, and as of the cluster time just
before it, with a snapshot read. A recovered image is therefore the stored
document, byte for byte, and the entry records `capture_images: snapshot`.
This has two limits. MongoDB keeps snapshot history for a bounded time
(`minSnapshotHistoryWindowInSeconds`, five minutes by default), so the event
has to be captured within it. And a snapshot shows a document only before or
after everything that commits at one cluster time. Inside a transaction that
gives a change's pre-image when the change is the document's first and its
post-image when it is the last; a change that follows one whose event carried
the document takes that document as its pre-image. What cannot be read is the
state after an update that is followed by another change to the same document
in the same transaction, and that stops capture with a reported gap. Running
`argon collections prepare <collection> -p <project> -b <branch>`, or creating
the collection with `changeStreamPreAndPostImages: {enabled:true}`, before the
first write avoids both.

The same read corrects one image MongoDB attaches wrongly. On MongoDB 7.0 and
8.x, after an update that moves a field, the attached post-image names that
field twice: once where it was, with the old value, and once at the end with
the new one. Capture detects a repeated field name and stores the document read
back from the snapshot instead. Inside a transaction, or outside the snapshot
history, it keeps the attached image and records
`capture_images: attached_unverified`; materialization decodes images into
maps, where the later value wins, so the state is correct either way.

Document insert/update/replace/delete operations are versioned. Collection
rename/drop/database-drop is unsupported and produces persisted `degraded`
health, and so does creating a time-series collection. Views can be created,
changed and dropped freely. They hold no documents, so they are not recorded,
and a fork or a later checkout does not have them. Validators and collection
options are executed by mongod but are not versioned or reproduced by a later
checkout. Index builds and drops are recorded for the branch and built by its
later checkouts and its descendants' (from 2.11.0); they are not versioned.
Missing delete pre-images make undo unrecoverable for those documents. Observe
the capture health rather than assuming a running process implies complete
history.

Repeated checkout returns an existing live database without rebuilding it, and
says so with `already_checked_out` in JSON instead of the counts.
Before release, stop application writers; release drains through a durable
marker before dropping the physical database. Writes after that marker are
outside the guarantee. Explicit discard intentionally removes the branch and
its history, after pin/child preflight checks. Coordinate destructive lifecycle
operations through one control-plane owner: checkout serialization is local
to a Service, not a distributed lease for simultaneous first checkout across
processes. Native URIs carry the engine's deployment credentials unless the
sandbox was created with `--credential`, which issues a user scoped to its
database.

## Known limitations and roadmap

Current limitations (deliberate scope):

- Time-travel and metadata-only branch reads materialize in memory (no
  indexes or aggregation on that path); live branches checked out to a
  physical database get real mongod reads with everything that implies.
- WAL entries live in MongoDB and are reclaimed by retention-window GC once
  snapshots cover them; snapshot chunks can additionally live in an
  S3-compatible, GCS or filesystem chunk store (see "Chunk store backends"
  above).
- The published small-scale benchmark matrix includes native capture delay,
  end-to-end sandbox readiness and divergence storage categories. Expanded
  dataset/concurrency/depth matrices and longer recovery runs remain separate
  evidence: do not generalize small runs or twenty-sample p99 values into
  production latency guarantees. The public `WriterFor` API is available.

Performance characteristics are measured by the public benchmark suite at
https://github.com/argon-lab/benchmarks — reproducible with
`docker compose up`, results recorded with pinned engine refs.

Recently closed from this list: driver compatibility is now exercised in
CI on every push (pymongo and mongoose harnesses writing through a live
ingester, plus WAL-convergence verification), and the LangGraph
checkpointer / Mem0 factory ship as the `argon-agents` Python package on
top of the REST API.

Planned next:

- **A read-your-writes barrier in the wire proxy** — an opt-in mode where
  the proxy holds a write's acknowledgement until the change-stream
  ingester confirms the entry has landed in the WAL, giving callers zero
  effective ingest lag (immediate `diff`/materialize after a write) and
  strict "no write exists that isn't logged" semantics. This is
  deliberately a *synchronization barrier*, not synchronous capture: the
  proxy still never parses writes or owns images — the ingester remains
  the single capture path — so it stays cheap and keeps mongod as the only
  query engine. It does not remove the replica-set requirement (change
  streams still do the capturing); dropping that would require true
  in-proxy capture, which we are not planning.

## Storage collections

| Collection | Contents |
|---|---|
| `wal_log` | The log itself (entries as above) |
| `wal_branches` | Branch metadata: pointers, ancestry, discarded ranges |
| `wal_projects` | Project metadata |
| `wal_counters` | Per-project LSN counters |
| `wal_snapshots` | Snapshot manifests |
| `wal_pins` | Dataset pins (named immutable branch states) |
| `wal_snapshot_chunks` | Content-addressed snapshot data |
| `wal_ingest_state` | Durable capture boundary, actor, resume token and last health report; for a followed branch also its source position, consistent point and inexact ranges |
| `wal_sources` | Which external database a branch follows: database, hosts, replica-set name and ID, or `atlas_tls`. No credentials |
| `wal_index_specs` | Secondary-index definitions recorded per branch and collection, built by checkouts |
| `wal_merge_plans` | Merge plans; a written-back plan also records its source session and commit |
| `wal_snapshot_locks` | Persistent publication/GC locks; see operations recovery |
| `wal_reclaim_floors` | Per (branch, collection): the LSN at or below which GC has deleted entries |

Indexes on `wal_log`: unique `(project_id, lsn)`;
`(branch_id, collection, lsn)`; `(branch_id, collection, document_id, lsn)`;
`timestamp`.
