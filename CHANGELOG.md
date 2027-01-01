# Changelog

All notable changes to the Argon project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

Planned: GCS chunk-store backend; an opt-in read-your-writes barrier in
the wire proxy (hold a write's ack until the ingester confirms the WAL
entry — a synchronization barrier, not in-proxy capture).

## [2.15.0] - 2027-01-01

A one-time import keeps the field order of every document, and discarding a
sandbox can no longer delete an ordinary branch.

If you imported a database with `--source-quiesced`, check whether its
documents have an embedded document as `_id`, or whether you match on whole
embedded documents. If so, import it again into a new project: the copy made by
an earlier release can miss documents. See the first entry under Fixed.

Before you upgrade scripts:

- `argon sandbox discard` no longer deletes ordinary branches. Use
  `argon branches delete` for them, and for a sandbox that an earlier release
  kept without a credential.
- `time-travel query` fails on a `limit` or `skip` it used to replace.
- `undo --actor ingest` no longer selects the writes of an earlier undo.

### Added

- `argon time-travel query --time T` reads a branch as of an RFC 3339
  timestamp, like `restore` and `pin create`. The output gives the LSN it used.
- An undo dry run lists the affected documents over MCP and REST, too.
  `argon_undo` with `dry_run` shows the documents to restore or delete, the
  conflicts and the unrecoverable ones, up to 50 of each. The REST endpoint
  returns them in the new key `plan`, and accepts `?format=ejson` for a dry
  run. Its counts are unchanged (#347).

### Changed

- `argon status` and `argon doctor` name the project and branch of each
  capture instead of its branch ID. With `-o json`, `capture_last_reported`
  has `project` and `branch` next to `branch_id`.
- `time-travel query` refuses a `limit` outside 1–500 and a negative `skip` on
  the CLI, over REST (400) and in the MCP tool `argon_time_travel_query`. It
  used 500 and 0 instead without saying so. On the CLI, `--limit` and `--skip`
  without `--collection` are refused, too.

### Fixed

- `argon import database --source-quiesced` copies every document with the
  field order it has in the source. It shuffled the fields at random, in
  embedded documents too. MongoDB compares embedded documents with their field
  order, so in the copy a lookup by an embedded `_id`, or an equality match on
  a whole embedded document, could find nothing. Two documents whose embedded
  `_id` differs only in field order could become one, which lost the other.
  The source was never written, and `--online` imports were not affected. A
  project imported by an earlier release stays as it is: import the database
  again into a new project to correct it.
- `argon import database --source-quiesced` accepts a document whose `_id` is
  `null`, as `--online` does. It failed with `has no _id`.
- `argon pin create` and `POST /api/v1/projects/:project/pins` now reject a
  pin name that is blank after trimming.
- After capture degrades, for example because a collection was dropped, the
  history recorded before the gap can be read, pinned and forked again.
  `argon time-travel query --lsn N`, `argon pin create --lsn N`,
  `argon restore branch --lsn N` and the MCP tool `argon_time_travel_query`
  with `lsn` go on when `N` is at or below the branch's recorded head. Without
  an LSN they are still refused, and the error now says that LSNs up to the
  recorded head can still be read and forked, naming that LSN (#334).
- A checkout or sandbox contains the collections that were empty when they were
  imported, with their indexes. They were missing, so a sandbox accepted
  documents that a unique index on the source refuses. `N collection(s)` in the
  CLI and the REST response counts them. This works for existing imports made
  by 2.11.0 or later, too (#346).
- `argon sandbox discard`, `DELETE /sandboxes/{branch}` and
  `argon_sandbox_discard` refuse a branch that was never a sandbox. Before,
  they deleted any branch except `main`. Sandboxes are now marked, and the
  mark stays after `keep`. A sandbox that was kept by an earlier release and
  has no credential is not marked, so `discard` refuses it: delete it with
  `argon branches delete`, which still deletes any branch except `main` (#341).
- Checking out a branch that is already checked out no longer reports 0
  collections and 0 documents. The CLI prints `Already checked out`, and
  `argon checkout -o json` and the REST endpoint answer
  `"already_checked_out": true` without the counts.
- A branch or sandbox can be read, pinned, snapshotted and forked while the
  capture of its parent is degraded. Only `diff`, `merge preview` and
  `merge apply` need the current state of the parent, and their error now
  names it: `parent branch "main": …` (#335).
- An undo on a checked-out branch is recorded as actor `undo`, as on a
  released one, instead of the capture's own actor (`ingest`). `undo --actor
  ingest` no longer selects the writes of an earlier undo. The entries of an
  undone merge carry its plan in metadata `undone_merge_plan` (#342).
- Pinning LSN 0 (`argon pin create --lsn 0`, REST `"lsn": 0` and the MCP tool
  `argon_pin_create`) pins LSN 0. It pinned the current head instead. On a
  fork, where LSN 0 is outside the branch's range, it is refused.
- Plain JSON shows an embedded document in `_id` as an object with its fields
  in order. It was a list of `Key`/`Value` pairs in `time-travel query`,
  `diff` and `undo --dry-run` on the CLI, and in the time-travel, diff and
  merge-plan endpoints.
- `argon snapshot create -o json` prints the ID each snapshot is stored under.
  It printed zeros, so it did not match `snapshot list` (#344).

## [2.14.1] - 2026-12-28

### Fixed

- REST endpoints that decode JSON now return HTTP 400 for unknown fields
  or extra data after the first JSON value. Remove unused keys from request
  bodies. For example, sandbox creation accepts `credential` and
  `ttl_minutes`. In 2.14.0, sending `credentials` (plural) could return a
  connection string with the engine's MongoDB credentials. Use
  `"credential": true` to request a sandbox-scoped user. Check existing
  callers for `credentials` or `ttl_seconds`. Optional bodies can still
  be empty. Checkout validates its request before creating a database (#337).

## [2.14.0] - 2026-12-28

MCP tools refuse arguments they do not recognize instead of ignoring them, and
a view no longer stops a branch's capture. Projects can be deleted, agents can
list projects and read past states over MCP, and the console can undo an
applied merge and list snapshots.

If agents use Argon over MCP, upgrade the MCP server: up to 2.13.3, a call to
`argon_undo` with a misspelled `dry_run` applied the undo, and one without
`branch` acted on `main`. See the first entry under Fixed.

**Upgrading:** stored data keeps its format, and processes that share a
metadata database can be upgraded one at a time. Until all of them are
upgraded, the older ones still accept the names, TTLs and MCP arguments that
this release refuses. Check scripts that use:

- `argon time-travel query --collection … -o json`: it returned every document
  and now returns 50. `--limit` goes up to 500; use `--skip` until you have read
  `total` documents, with a fixed `--lsn` so that the pages agree.
- `argon sandbox sweep -o json`: each entry in `skipped` is now an object with
  `branch` and `reason`, not a string.
- `argon sandbox keep`: it now fails on a branch that has no TTL, which includes
  a second `keep` on the same sandbox.
- `argon release -o json`: `released` is `false` when there was nothing to drop.
- Empty lists in JSON, which are now `[]` instead of `null`, and timestamps in
  table output, which are now UTC.

### Added

- Projects can be deleted with `argon projects delete <name> --yes` or
  `DELETE /api/v1/projects/:project`. Deletion is refused, before any branch is
  removed, while a branch is checked out, has a sandbox, follows a source, or a pin
  exists; the refusal names every blocker (409 on REST). Branches are deleted
  children first, errors during deletion are reported instead of ignored, and a
  successful deletion frees the project name. The route is unavailable in
  read-only mode and on the hosted demo.
  ([#281](https://github.com/argon-lab/argon/issues/281))

- Document output from REST diff and time travel accepts `?format=ejson`.
  The CLI equivalents and `undo --dry-run` accept `--output json --extended-json`.
  Canonical Extended JSON preserves BSON types and 64-bit integers; the
  console uses it, while the existing plain JSON remains the public default.
  ([#283](https://github.com/argon-lab/argon/issues/283))

- `GET /api/v1/projects/:project/branches/:branch/snapshots` lists a branch's
  snapshots, in the shape `argon snapshot list -o json` prints.
  ([#256](https://github.com/argon-lab/argon/issues/256))

- The page of an applied merge plan in the console has an "Undo this merge"
  button. It shows what would be reverted, with any conflicts, and changes
  nothing until you confirm.
  ([#293](https://github.com/argon-lab/argon/issues/293))

- The console's branch page now lists the branch's snapshots (LSN, collection,
  document count, size and creation time, newest first) and refreshes the list
  after you create one.
  ([#292](https://github.com/argon-lab/argon/issues/292))

- The REST time-travel info endpoint now returns snake_case keys, including
  `earliest_lsn`, `latest_lsn` and `entry_count`. The console uses these
  keys. The PascalCase keys are deprecated but remain available.
  ([#282](https://github.com/argon-lab/argon/issues/282))

- `examples/mongoose-branch/demo.mjs` writes through Mongoose in a checked-out
  branch, reviews its document diff, and verifies the merge on `main`.
  ([#77](https://github.com/argon-lab/argon/issues/77))
- `examples/sandbox-ttl/demo.sh` creates a TTL sandbox, reviews one captured
  write, and verifies that discarding it leaves `main` unchanged.
  ([#77](https://github.com/argon-lab/argon/issues/77))

- `argon_undo` takes an optional `merge_plan_id` to revert exactly the
  changes an applied merge made, as REST and `argon undo --merge` already
  could; `from_lsn` is then not required. It cannot be combined with
  `from_lsn`, `to_lsn` or `actor`, and `dry_run` still previews.
  `argon_undo` now refuses wrongly typed arguments (and fractional LSNs)
  instead of reading them as absent; a JSON `null` counts as not given.
  ([#253](https://github.com/argon-lab/argon/issues/253))
- The MCP server has an `argon_time_travel_query` tool (read-only) that reads
  a collection as it was at an earlier LSN, as
  `GET .../branches/:branch/time-travel/query` does, so an agent can ask what
  a document looked like before its change without leaving MCP. Documents come
  back as relaxed Extended JSON with their keys sorted. Like `argon_diff`, it
  refuses to read a branch whose capture is incomplete.
  ([#254](https://github.com/argon-lab/argon/issues/254))
- The MCP server has an `argon_project_list` tool (read-only) that returns the
  projects, as `GET /api/v1/projects` does, so an agent that was not told a
  project name can find it.
  ([#255](https://github.com/argon-lab/argon/issues/255))
- `docs/AGENTS.md` documents MCP setup for Claude Desktop and Codex,
  including where `--read-only` and `--disable-tools` go in each client's
  config.
  ([#196](https://github.com/argon-lab/argon/issues/196))
- `docs/AGENTS.md` documents MCP setup for VS Code as well, with
  the portable `mcpServers` file (`~/.copilot/mcp-config.json` or a
  workspace-root `.mcp.json`) as the main VS Code snippet.
  ([#196](https://github.com/argon-lab/argon/issues/196))

### Changed

- New projects, branches and sandboxes can no longer have a blank name, and a
  new project, branch, sandbox or pin can no longer have a `/` in its name: the
  REST API, the console and the Python SDK could not reach it. REST answers 400.
  Existing names keep working in the CLI.
  ([#269](https://github.com/argon-lab/argon/issues/269),
  [#270](https://github.com/argon-lab/argon/issues/270))
- A sandbox TTL that is zero, negative or not a number is refused on the CLI,
  REST and MCP; it used to become one hour. A TTL of more than a year is refused
  too; use `keep` for a sandbox that should stay.
  ([#271](https://github.com/argon-lab/argon/issues/271),
  [#272](https://github.com/argon-lab/argon/issues/272))
- REST answers a request body it cannot read with a plain message, such as
  `name is required` or `ttl_minutes must be a number`, instead of the
  validator's internal text. The status is still 400.
  ([#284](https://github.com/argon-lab/argon/issues/284))
- Refusing to delete a branch with active children now lists up to five active
  child branch names sorted by name (with `and N more` when more exist),
  formatted as `cannot delete branch with active children: child-a, child-b`,
  while still matching `ErrBranchHasChildren`.
  ([#276](https://github.com/argon-lab/argon/issues/276))
- REST API and CLI JSON responses now return `[]` instead of `null` for empty
  lists (`entries`, `plans`, `snapshots`, `changes`, `conflicts`,
  `index_notes`, `projects`, `branches`, and `pins`; plus `sandboxes` in CLI
  `-o json` output).
  ([#285](https://github.com/argon-lab/argon/issues/285))
- `argon time-travel query` defaults to the branch head unless `--lsn` is
  given. With a collection, it supports `--limit` (default 50) and `--skip`
  and reports the total before pagination.
  ([#290](https://github.com/argon-lab/argon/issues/290))
- `argon sandbox sweep -o json` returns empty arrays instead of `null` for
  `reaped` and `skipped`. Each skipped sandbox now has separate `branch` and
  `reason` fields instead of a single string. Table output is unchanged.
  ([#275](https://github.com/argon-lab/argon/issues/275))

- CLI tables and messages, including errors resolving `--time`, now show
  timestamps in UTC using RFC 3339 (for example, `2026-12-11T23:18:14Z`).
  `-o json` output is unchanged.
  ([#287](https://github.com/argon-lab/argon/issues/287))

- `argon sandbox extend -p P -b S --ttl 2h` sets a sandbox's expiry to now
  plus the TTL, as REST and `argon_sandbox_extend` already could. It refuses
  a branch that is not a sandbox and a non-positive `--ttl`, and supports
  `-o json`.
  ([#251](https://github.com/argon-lab/argon/issues/251))

- The console's sandbox list has a Copy button when a connection string is
  available, including in read-only mode.
  ([#197](https://github.com/argon-lab/argon/issues/197))

- `argon import status` supports `-o table|json` and reports the `importing`
  flag, including unfinished imports hidden from ordinary project listings.
  Text output uses the command's output writer and points to `import cleanup`
  for unfinished imports, after stopping the original importer.
  ([#242](https://github.com/argon-lab/argon/issues/242))

### Fixed

- MCP tools now refuse arguments that do not fit their schema, before they touch
  the database: an unknown name, a required argument that is missing or blank,
  and a value of the wrong type. These used to be read as "not given", so
  `argon_undo` without `branch` reverted writes on `main`, a misspelled
  `dry_run` applied the undo, and `argon_connect` without `branch` returned a
  writable connection string for `main`. The published schemas now say
  `additionalProperties: false`.
  ([#338](https://github.com/argon-lab/argon/issues/338))
- New projects, branches, sandboxes and pins can no longer be named `.` or
  `..`. HTTP clients resolve those path segments, so deleting a branch named
  `..` over REST or from the Python SDK became a request to delete its project.
  `DELETE /api/v1/projects/<name>/`, with a trailing slash, now returns 404
  instead of redirecting to project deletion, which also protects projects
  that already contain such a name. Delete those branches, sandboxes and pins
  with the CLI. No release was affected: project deletion is new in this one.
  ([#332](https://github.com/argon-lab/argon/issues/332))
- An expired sandbox that has a child branch is no longer kept forever. The
  sweep releases its physical database and revokes its credential, keeps the
  branch record and history its children read, and reports it as skipped with
  the reason and the child names (`children` in the JSON output). A later sweep
  does not release it again.
  ([#274](https://github.com/argon-lab/argon/issues/274))

- `argon sandbox keep`, `POST /sandboxes/{branch}/keep` and
  `argon_sandbox_keep` now refuse a branch without a TTL with
  `branch <name> is not a sandbox (no TTL)` (409 over REST), as `extend`
  does. Before, they reported success on an ordinary branch. This changes
  what a repeated call returns: the first keep removes the TTL, so a second
  keep on the same sandbox, such as a retry after a timeout, now fails with
  that error. Read the branch to check that `expires_at` is gone.
  ([#273](https://github.com/argon-lab/argon/issues/273))
- Releasing a branch that is not checked out now says so instead of
  reporting a release. The CLI prints
  `branch <name> is not checked out; nothing to release` and exits 0; REST
  (still 200) and `--output json` return `"released": false` with that
  `message`. ([#273](https://github.com/argon-lab/argon/issues/273))

- CLI diff, merge preview and undo previews, and the MCP diff and merge
  preview tools, show readable non-string document IDs instead of internal
  keys. JSON responses are unchanged. The MCP merge preview now also
  lists each change and conflict.
  ([#278](https://github.com/argon-lab/argon/issues/278))

- `argon time-travel query -c COLLECTION` prints one JSON document per line
  in storage-key order instead of listing internal keys. `-o json` is unchanged.
  ([#277](https://github.com/argon-lab/argon/issues/277))
- CLI errors for something that is not there read as one sentence:
  `merge plan 000000000000000000000000 not found` instead of
  `merge plan not found: mongo: no documents in result`, and
  `branch "nosuch" not found` instead of
  `branch "nosuch" not found: branch not found`. The same holds for
  projects and for the branch lookups in merge, pin and snapshot.
  `errors.Is` still matches the original error.
  ([#288](https://github.com/argon-lab/argon/issues/288))
- `GET /api/v1/status/ingesters` leaves out `last_captured_at`,
  `last_event_at` and `waiting_since` until they have a value, instead of
  reporting `0001-01-01T00:00:00Z`, and writes every timestamp in UTC.
  ([#286](https://github.com/argon-lab/argon/issues/286))
- `argon source status -o json` leaves out `last_captured_at` and
  `last_event_at` until they have a value, instead of reporting
  `0001-01-01T00:00:00Z`, the same fix
  [#286](https://github.com/argon-lab/argon/issues/286) made for
  `GET /api/v1/status/ingesters`.
- Creating or dropping a view in a checked-out branch or a sandbox no longer
  stops its capture. A branch that stopped for this reason resumes from where
  it stopped, as long as the oplog still holds that position. Views are not
  recorded, so forks and later checkouts do not have them. A time-series
  collection is still unsupported, and the error now says so.
  ([#333](https://github.com/argon-lab/argon/issues/333))
- `argon gc` prints `Nothing to reclaim.` when no branch has a cutoff, instead of
  pointing to cutoffs it did not print.
  ([#279](https://github.com/argon-lab/argon/issues/279))
- The copy button on the console's branch page reports when the browser refuses
  access to the clipboard, instead of failing without a message.
  ([#257](https://github.com/argon-lab/argon/issues/257))
- `--help` describes `--output` the same way in every command, prints the default
  of `--branch` once, and no longer marks `--from-lsn` of `argon undo` as
  required when `--merge` is given.
  ([#289](https://github.com/argon-lab/argon/issues/289))

### Security

- Argon is now built with Go 1.26.12 and `golang.org/x/net` 0.64.0, which clears
  the vulnerabilities `govulncheck` reported in 2.13.3's Go version and
  GO-2026-7052 in `golang.org/x/net`. Building from source needs Go 1.26.12.
  ([#268](https://github.com/argon-lab/argon/pull/268))
- The console is now built with Vite 8.3.8, which fixes GHSA-p4f5-76q4-ffq7,
  a vulnerability in Vite's development server when it is exposed to the
  network. Vite only builds the console, so released binaries are not affected.

## [2.13.3] - 2026-12-02

### Security

- The embedded console now uses react-router 7.18.5, which fixes
  GHSA-2rq8-3rm6-2w8f, GHSA-mjj8-rxh9-q8f5 and GHSA-qhgm-jj2j-75wj. The
  console is a client-side app with no server rendering, but the
  dependency audit refuses any advisory that reaches a production install
  ([#240](https://github.com/argon-lab/argon/pull/240)).

### Added

- `examples/ci-migration-check/`: a GitHub Actions workflow that runs a
  data migration in a sandbox, checks the exact `argon diff -o json`
  result, and discards the sandbox. Thanks @isyanpcr
  ([#234](https://github.com/argon-lab/argon/pull/234)).

### Changed

- `README.md` and `docs/OPERATIONS.md` now say sharded sources are
  unsupported (refused), not untested. Thanks @arpitgoswami
  ([#239](https://github.com/argon-lab/argon/pull/239)).

Engine, CLI, REST and MCP behavior are unchanged from 2.13.2, so
processes that share a metadata database can be upgraded one at a time.


## [2.13.2] - 2026-11-30

### Fixed

- Creating a child branch and deleting its parent now serialize through
  the parent record. A concurrent delete refuses a committed child, and
  a fork refuses a deleted parent, so a successful fork retains its
  inherited history. Supplied branch metadata uses the same guard.
  Deletion and its WAL record commit together before reclamation runs.
  ([#225](https://github.com/argon-lab/argon/issues/225))

**Upgrading:** update every Argon process that shares a metadata database
together. Parent/child serialization requires updated fork and delete
writers.


## [2.13.1] - 2026-11-23

### Fixed

- The wire proxy disables compression in legacy handshakes as well as
  OP_MSG handshakes. Clients requesting zlib, zstd or snappy keep their
  writes routed to the branch. Unexpected compressed frames close the
  connection before reaching MongoDB. ([#228](https://github.com/argon-lab/argon/issues/228))


## [2.13.0] - 2026-11-22

Argon can sit behind a hosted control plane: the MCP tools are served over
HTTP with a bearer token, the console can be mounted under a path, and a
merge into a checked-out branch can be undone exactly. The engine itself is
now tested on an Atlas M0, not only Atlas as a source. Creating a branch,
sandbox or project is safe when two creates of one name arrive together,
and the name of a deleted branch can be used again.

**Upgrading:** this release replaces the index on branch names in the
metadata database. Upgrade every process that shares a metadata database
together; see the second entry under Fixed.

### Added

- `argon source status` shows a `Waiting:` line (`waiting_since` in JSON
  output) while a change has been read from the source and is stored only
  when the source writes again, which on an idle source takes 10 to 20
  seconds. An unmoved head is no longer mistaken for a stuck follower.
  ([#205](https://github.com/argon-lab/argon/pull/205))
- `argon console --base-path /p/acme` (or `ARGON_CONSOLE_BASE_PATH`) serves
  the console behind a reverse proxy that mounts it under a path: the page
  names the path in `<base href>`, and its assets, client routes and API
  calls resolve under it. The server answers with or without the prefix, so
  a proxy may strip it or forward it, and redirects keep the prefix. A base
  path starting with `/api`, `/assets` or `/health` is refused. The console
  now loads its assets by relative URL.
- MCP tool `argon_sandbox_extend` (`project`, `branch`, `ttl_minutes`) pushes
  a sandbox's expiry to `ttl_minutes` (at most a year) from now, with the
  name, arguments and reply Argon Cloud's control plane uses for its own tool
  of that name.
- A merge into a checked-out branch can be undone exactly. Capture records
  the merge's writes as actor `merge:<source>`, as a merge into a branch that
  is not checked out already does, with the plan in metadata `merge_plan`;
  the merge marks its transaction for this in `__argon_merge_markers` and
  removes the marker in the same transaction. An applied plan records
  `merge_lsn`, `merge_from_lsn` and `merge_changes`. `argon undo --merge
  <plan-id>` and REST `POST …/undo {"merge_plan_id": …}` revert exactly that
  merge, reporting later writes to its documents as conflicts, and refuse
  while capture has not recorded all of it. Plans applied by earlier
  releases have no recorded position and are undone by LSN range as before.
- `argon mcp --http <addr>` serves the MCP tools over the Streamable HTTP
  transport at `/mcp`, with a bearer token from `ARGON_MCP_TOKEN` (required
  on any non-loopback address), an Origin check against DNS rebinding, and
  the same restrictions and capture supervision as stdio. The Go package
  gains `Server.HTTPHandler`, `Server.ServeHTTP` and `Server.Close`.
  ([#213](https://github.com/argon-lab/argon/issues/213))
- `argon mcp` over stdio now answers a line that is not JSON, or not a
  JSON-RPC message, with JSON-RPC's parse or invalid-request error instead
  of dropping it, and answers 2025-03-26 batches. A client's own responses
  are ignored rather than answered with "method not found". A panic in
  opening the engine is reported as a failed attempt.

- `argon migrate-wal` accepts `-o json` and prints one object with
  `project`, `project_id`, `branches_visited`, `entries_rewritten` and
  `entries_removed`. Its progress line now goes to stderr.
  ([#201](https://github.com/argon-lab/argon/pull/201), thanks @prascli)

### Changed

- `argon doctor` no longer leaves its `argon_doctor_<id>` probe database
  behind when the engine's user may not drop databases: it drops the
  probe's collections instead, and still reports the refused `dropDatabase`
  as the failure. Whatever it cannot remove, the database or its collection
  in the metadata database, is named in the error for removal by hand, and
  nothing that was never created is. Each cleanup step has its own timeout,
  the two drops run side by side, and closing the probe's change stream is
  bounded too, so a deployment that stops answering holds `argon doctor`
  about 10 seconds past `--timeout` at most, not 40.
- When MongoDB refuses `argon doctor`'s capture probe for lack of a
  privilege, the failure names the roles the engine's user needs:
  `readWriteAnyDatabase` and `dbAdminAnyDatabase`, with Atlas instructions
  (or Atlas admin) when the deployment is MongoDB Atlas, where a missing
  privilege is reported as AtlasError 8000.
  ([#214](https://github.com/argon-lab/argon/issues/214))
- On MongoDB Atlas, a checkout that the free or Flex tier refuses
  (AtlasError 8000) now explains the tier limits and how to free space, and
  `argon doctor` adds an `atlas_usage` line: databases, collections and data
  plus index size, next to the M0 caps.
  ([#215](https://github.com/argon-lab/argon/issues/215))
- `argon projects` and `argon branches` no longer describe branching as
  instant in their help and output, and drop the "Features: ✅ …" lines from
  their listings. A branch is a metadata write that copies no documents;
  the README and CLI reference now say that instead.
- `argon import` no longer prints "Ready for time travel and branching" or
  "Your data now has time travel capabilities!", and `branches create` drops
  its ⚡. Import, source and sandbox help now say that index definitions are
  recorded and built by checkouts, that an Atlas M0/Flex source is identified
  by a verified TLS connection instead of a replica-set ID, and describe
  `--credential`. The refusal for a source without a replica-set ID names the
  Atlas alternative.
- Documentation brought up to date with 2.12.0: Atlas identities in the CLI,
  operations and architecture guides, `merge check` in the write-back steps,
  `--credential` in SECURITY.md, indexes in the CLI and agents guides, the
  `wal_index_specs` collection, and removed references to `migrate-wal
  --dry-run`, `argon ingest` and `ARGON_LOG_LEVEL`, none of which exist.
  The unused `internal/config` package is removed and `pkg/config` is marked
  deprecated.

### Fixed

- Creating a branch or sandbox under a name that is in use always answers
  "branch already exists". Creates of one name that arrived together (two
  agents over `argon mcp --http` or REST, or a client that retried) used to
  give all but one a raw MongoDB `E11000 duplicate key` error naming the
  metadata database, and each left a `create_branch` record in the WAL for
  a branch that was never made. The record and the branch are now written
  in one transaction, and a create that loses reserves no LSN. Creating a
  project had the same race one level up, and left a `main` branch behind
  for each create that lost; a create that loses now removes what it made
  and answers "project already exists", or says that an unfinished import
  holds the name and how to remove it.
  ([#220](https://github.com/argon-lab/argon/issues/220))
- The name of a deleted branch or discarded sandbox can be used again. It
  failed with the same `E11000` error, because the name index also covered
  deleted branches. The index now covers live branches only
  (`project_id_1_name_1_live`), and the old one (`project_id_1_name_1`) is
  dropped when a metadata database is opened. Upgrade every process that
  shares a metadata database: a release up to 2.12.0 that connects
  afterwards creates the old index again, or fails to start with a
  duplicate-key error once a name has been reused. This release drops the
  old index again when a create runs into it. With names reusable:
  - a sandbox is discarded, and a failed sandbox create is cleaned up, by
    branch ID, so neither can remove a later sandbox of the same name;
  - the wire proxy checks a cached `project~branch` target against its
    branch on every command (one read by ID), so the alias follows a reused
    name at once instead of sending commands to the discarded sandbox's
    database for up to five seconds; a command already in flight while a
    discard runs can still do that
    ([#227](https://github.com/argon-lab/argon/issues/227)). When the proxy
    cannot read its metadata it now fails the command with `HostUnreachable`
    instead of answering `NamespaceNotFound`, which drivers take as success
    for a `drop`;
  - a branch made by `argon restore --as`, or from a pin, records its
    `created_lsn` and keys its `create_branch` record by branch ID, like
    every other branch, so the record is reclaimed with the branch.
- `argon restore preview` no longer counts a branch's own `create_branch`
  record among the operations a reset would discard.
- Discarding a sandbox that another discard, or the sweeper, removed at the
  same moment answers "branch not found" instead of the driver's "no
  documents in result".
- The wire proxy no longer answers an unacknowledged (`w: 0`) write that it
  refuses. The reply nobody read was taken for the answer to the client's
  next command, and every answer on that connection after it was one late.

- `argon import` dropped the engine's `index_notes`, so an import whose
  source user lacked `listIndexes` gave no sign that checkouts would get
  only `_id`; table and JSON output now show the notes. `argon pin sandbox`
  JSON now reports `indexes` and `index_notes`, its table output prints the
  index count and notes, and the MCP `argon_pin_sandbox` reply lists the
  notes, as sandbox creation already did.
- The npm launcher (`argonctl`) now passes SIGINT, SIGTERM and SIGHUP on to
  the Argon binary and exits with its status, or with the same signal.
  Before, a signal sent only to the launcher's process (by a supervisor, or
  a script's `send_signal`) ended the launcher and left the binary running:
  `argon source follow` went on holding its source lease and `argon source
  status` still showed `State: running`. Ctrl-C in a terminal was not
  affected.

## [2.12.0] - 2026-11-21

MongoDB Atlas is a supported source, including the free tier: an Atlas
cluster can be imported online, followed, checked and written back to, with
the engine and its sandboxes on a deployment you run. Tested against an
Atlas M0 and M10 running MongoDB 8.0, with least-privilege custom roles.

### Added

- On Atlas tiers that refuse `replSetGetConfig` (M0, Flex), a connection that
  reaches only `*.mongodb.net` hosts with full TLS verification, every
  handshake of it also verified against the Mozilla root program that Argon
  ships, identifies the source in place of the replica-set ID, so merge
  check and write-back work there. Any option that weakens TLS (including
  `tlsDisableOCSPEndpointCheck` and a custom `tlsCAFile`), a private root the
  machine trusts, or a host outside `mongodb.net` disqualifies it, and once
  identified the client refuses a handshake that does not verify publicly.
  `argon source status` shows the identity. The operations guide lists the
  Atlas custom-role actions per command.
  ([#202](https://github.com/argon-lab/argon/pull/202))

### Fixed

- Atlas's shared tiers report a missing privilege as AtlasError 8000 rather
  than Unauthorized. An import without `listIndexes` now notes it and
  continues instead of failing, a follower without `changeStream` stops at
  once instead of retrying and blocking write-back, and a refused write-back
  names the missing `insert`, `update` or `remove` action.
  ([#202](https://github.com/argon-lab/argon/pull/202))
- `--credential` on an engine whose deployment is Atlas explains that Atlas
  does not allow `createUser`. ([#202](https://github.com/argon-lab/argon/pull/202))
- `argon metrics` always printed zeros: its operation counters and
  latencies were never recorded by any operation, and its project, branch
  and LSN figures were never filled in. It now reads the metadata database
  and reports, for each project, its branches, the sandboxes and
  checked-out branches among them, and the newest allocated LSN, with
  `-o json`. The background monitor that logged these empty counters is
  gone, so CLI commands no longer print "WAL Monitor: Started/Stopped
  health monitoring" to stderr. `walcli.Services.Monitor` remains as a
  deprecated no-op. ([#199](https://github.com/argon-lab/argon/pull/199))

### Changed

- The fuzz step in CI runs a fixed number of inputs instead of a duration,
  which sometimes failed on its own deadline.
  ([#203](https://github.com/argon-lab/argon/pull/203))

### Known limitations

- Running the engine itself on Atlas, Atlas failover during following, the
  Flex tier and sharded Atlas clusters are not tested.
- Behind a TLS-inspecting proxy, a shared-tier Atlas source can be read and
  followed but not written to.

## [2.11.1] - 2026-11-21

### Fixed

- `POST /api/v1/projects/{project}/sandboxes` returned HTTP 500 for every
  refusal. A taken sandbox name now returns 409, and `credential: true` on a
  deployment that does not enforce authentication, or whose engine may not
  create users, returns 422 with the same message as before. Found by the
  Python SDK's integration tests.
  ([#193](https://github.com/argon-lab/argon/pull/193))

## [2.11.0] - 2026-11-21

Checkouts and sandboxes now build each collection's secondary indexes, so a
sandbox enforces the source's unique constraints. Garbage collection deletes
oldest first in transactions, which removes the cause of
[#155](https://github.com/argon-lab/argon/issues/155) and
[#168](https://github.com/argon-lab/argon/issues/168) and repairs histories
already affected on its next run. MongoDB now refuses WAL appends from
releases up to 2.0.1 ([#183](https://github.com/argon-lab/argon/issues/183)).

### Added

- A checkout builds the secondary indexes recorded for its branch, or for its
  nearest ancestor, after loading each collection. Import records the
  source's definitions; following and resync keep them current; capture
  records index builds and drops made through a branch's checkout, which
  then apply to that branch and its descendants. A TTL index is built
  without its expiry. An index the branch's data violates is skipped and
  reported. Checkout, sandbox and pin-sandbox results report `indexes` and
  `index_notes`. A source user without `listIndexes` still imports, and
  `index_notes` names the collections whose checkouts get only `_id`.
  Indexes are not versioned and a merge does not carry index changes.
  ([#190](https://github.com/argon-lab/argon/pull/190))

### Changed

- The engine installs a validator on `wal_log` that refuses data entries
  without a typed document key, which only releases up to 2.0.1 write. An
  old capture process left running after an upgrade now fails with
  `DocumentValidationFailure` instead of appending rows that made the
  indexed diff read a stale parent value. Installing it needs `collMod` on
  the metadata database; without it the engine logs that the guard is
  missing and starts anyway. ([#188](https://github.com/argon-lab/argon/pull/188))
- Garbage collection deletes a collection's reclaimable entries in ascending
  LSN order, up to 5,000 per transaction. Deleting 200,000 entries took about
  1.3 times as long as before. ([#189](https://github.com/argon-lab/argon/pull/189))

### Fixed

- An interrupted garbage collection could delete a document's newer entry
  and keep an older one, which single-document reads, a programmatic
  writer's pre-image and undo then used as the current state, while the
  collection read answered from the snapshot. Whatever survives an
  interruption is now the newest part of the range, and the next run
  finishes it. A run on 2.11.0 also deletes such leftovers from earlier
  releases where its cutoff covers them; run `argon gc` once after
  upgrading. ([#155](https://github.com/argon-lab/argon/issues/155),
  [#168](https://github.com/argon-lab/argon/issues/168),
  [#189](https://github.com/argon-lab/argon/pull/189))

### Known limitations

- Until garbage collection runs, a history already left in the state of #155
  or #168 still reads the older row; the reader is unchanged.
- History in which a 2.0.1-or-earlier process already wrote after a newer
  release keeps the stale indexed diff of #183; the guard only stops new
  appends.
- Undo on some old histories keeps the limit of
  [#154](https://github.com/argon-lab/argon/issues/154).

## [2.10.0] - 2026-11-20

Adds an optional MongoDB credential per sandbox that only reaches that
sandbox's database and is revoked when the sandbox is discarded or swept.
Import, follow and write-back are now tested against sources with access
control and TLS, three-member replica sets with primary elections, and
MongoDB 6.0 and 8.0. A model-based correctness suite and fault-injection
tests run in CI. Undo on some old histories still has the limits listed
under 2.9.0 ([#154](https://github.com/argon-lab/argon/issues/154),
[#155](https://github.com/argon-lab/argon/issues/155),
[#168](https://github.com/argon-lab/argon/issues/168)).

### Added

- `argon sandbox create --credential` issues a MongoDB user with read/write
  access only to the new sandbox; its database is the user's `authSource`
  and the password is returned once. REST and MCP sandbox creation accept
  `credential: true` too. Discard, a sweep of the expired sandbox and
  cleanup after a failed create revoke the user before the database is
  dropped. The flag is refused when the engine's own connection is not
  authenticated. An expired sandbox's credential stays valid until a sweep
  runs. ([#182](https://github.com/argon-lab/argon/pull/182))
- Source deployment tests for custom least-privilege roles, a non-root
  engine account and TLS with a private CA; primary elections on a
  three-member source during follow, online import and write-back; and CI
  runs with MongoDB 6.0 and 8.0 sources and an 8.0 engine. The operations
  guide lists the source roles per command as `createRole` commands.
  Atlas itself and sharded sources remain untested.
  ([#185](https://github.com/argon-lab/argon/pull/185))
- A seeded model-based test that checks WAL writes, branches, native
  capture, snapshots, GC, undo, time travel, diff and merge against an
  independent model, and fault-injection tests that interrupt capture,
  checkout, snapshot creation, GC and write-back.
  ([#184](https://github.com/argon-lab/argon/pull/184))

### Fixed

- An unauthorized source change stream now names both required MongoDB
  actions, `find` and `changeStream`. A denied write-back delete names
  the `remove` action used in a MongoDB role.
  ([#185](https://github.com/argon-lab/argon/pull/185))
- Write-back preflight explains why it refuses a capped collection on
  MongoDB 8.0, where snapshot reads can succeed and transactional writes
  are prohibited. ([#185](https://github.com/argon-lab/argon/pull/185))

### Known limitations

- `--enable-source-images` runs one `collMod` per collection. If a later
  collection is denied, earlier ones keep images enabled; nothing is
  published and the error names both. Grant `collMod` on every collection.
- The indexed diff can report a stale parent value when an old-format
  (2.0.1 or earlier) row is written after a typed row on the same branch
  and collection, for example by an old capture process left running
  after an upgrade ([#183](https://github.com/argon-lab/argon/issues/183)).

## [2.9.0] - 2026-11-20

Adds `argon merge check`, which reports unique-index collisions with the
followed source before a write-back. A sandbox edit inside a document whose
JavaScript code scope holds nested documents can now be written back, and a
batch that writes the same document twice records the right pre-image for
the second write. Undo on some old histories still has the limits listed
below ([#154](https://github.com/argon-lab/argon/issues/154),
[#155](https://github.com/argon-lab/argon/issues/155),
[#168](https://github.com/argon-lab/argon/issues/168)); a fix for #155 was
tried and withdrawn before release because snapshots built on older
releases can hold wrong contents.

### Added

- `argon merge check <plan-id>` reports unique-index collisions with the
  followed source and between documents in a saved plan before write-back.
  Table and JSON output identify skipped indexes and key paths.
  [#170](https://github.com/argon-lab/argon/issues/170)

### Changed

- Within one `PutMany`, a repeated write to a document whose earlier image in
  the batch cannot be decoded is now refused before anything is appended.
  2.8.1 committed such a batch, and undo of the later write then failed.

### Fixed

- Sandbox edits can now be written back when a JavaScript code scope contains
  nested documents. Merge preview previously reported a conflict even when
  only the sandbox had changed.
- When `PutMany` writes the same document more than once, each later write
  now records the previous value as a reader sees it. A repeated nested field
  appears once in the pre-image, with its last value.
  [#160](https://github.com/argon-lab/argon/issues/160)

### Known limitations

- A programmatic write on a document whose only earlier row is stored under
  a key the single-document read does not find records no pre-image, and
  undo deletes the document.
  [#154](https://github.com/argon-lab/argon/issues/154)
- When garbage collection removed a newer row but an older row of the same
  document remains, a programmatic write can record the older row as its
  pre-image and undo restores it, with or without a recorded reclaim floor.
  [#155](https://github.com/argon-lab/argon/issues/155),
  [#168](https://github.com/argon-lab/argon/issues/168)

## [2.8.1] - 2026-11-19

A sandbox now holds each document with the field order it has in the
source, so writing back a one-field change no longer reorders the other
fields of that document ([#150](https://github.com/argon-lab/argon/issues/150)).
This applies to a database imported online and followed by this version:
checkout and snapshots reuse the stored bytes when they are trusted and
canonical, and otherwise encode the decoded document as 2.8.0 did.
Programmatic writes and undo are unchanged from 2.8.0. The release also
carries the stricter handling of pre-2.8.0 snapshots after garbage
collection, two sandbox fixes and a `doctor` check.

### Changed

- A read that depends on a snapshot written before 2.8.0 is refused when
  garbage collection reclaimed the WAL the snapshot covers and the
  collection shows a BSON binary subtype-2 `_id` in a snapshot, the retained
  WAL or a checked-out branch. The error names the branch, the collection
  and the range of positions that cannot be established. On a followed
  branch, stop following and run `argon source resync -p <project> --force`;
  reads from the new baseline onward succeed and earlier positions stay
  refused. Collections without such an `_id` read as before.
- Known limitation: if a collection held both an empty and a four-zero-byte
  subtype-2 `_id`, one was deleted without a pre-image, and garbage
  collection then removed every trace of both, reads at positions before a
  resync can lack the surviving row. A forced resync repairs the current
  state. See the upgrade notes in `docs/OPERATIONS.md`.
- The ambiguous-history error for a branch that does not follow a source
  now names steps that exist: check an earlier position with
  `argon time-travel query`, fork there with `argon restore branch` or
  rewind with `argon restore reset`, or copy the database into a new
  project with `argon import database`.

### Fixed

- Listing a project's sandboxes over REST no longer fails with 503 when one
  sandbox's capture cannot run. That sandbox is listed with `capture_error`
  and no connection string, and the console marks it so it can be discarded
  there.
- A sandbox create, or a sandbox from a pin, that fails at checkout no longer
  leaves its branch and a partly filled `argon_br_*` database behind. Checkout
  drops a database it had started to fill when it fails, also when the
  caller's context was cancelled, and the sandbox's branch is removed. If that
  cleanup fails, the error names what is left.
- Checkout, re-checkout (including after restore) and snapshots preserve stored
  BSON field order, including inside arrays, when a trusted, canonical image
  matches the decoded document. A follower's last inexact read can supply that
  order. Repeated names (including in code scopes), nonsequential array indexes,
  short subtype-2 binaries and unsorted regex options cause the whole document
  to be encoded from its decoded value. Map fields use name order, and MongoDB
  places `_id` first on checkout.
- Snapshot creation writes chunks for every collection before publishing
  manifests, so a materialization failure cannot give GC new coverage.
  If a chunk fails to load, reads can use only another copy of the snapshot
  at the same LSN. Once a snapshot loads, older manifest contents
  cannot block the read.
- The startup check of snapshots written by earlier versions scans each
  WAL prefix once for all snapshots that share it, reads index keys only,
  and runs under one five-second deadline that covers every query it makes.
  Checks completed on demand are saved with the snapshot, so each snapshot
  is checked once.
- `argon doctor` now runs the `hello` call that checkout uses to take its
  capture boundary. A deployment whose reply has no `operationTime` fails
  the `capture_permissions` check with a message naming it, instead of
  passing doctor and failing at the first `argon checkout`. `argon status`
  still makes no writes.

### Known limitations

- As in 2.8.0, programmatic writes can record pre-image fields in name order,
  and undo can restore fields in name order.
- Field order is kept only while the history that holds it is retained. After
  garbage collection has reclaimed a collection's WAL, a snapshot rebuilt at
  or below the reclaimed position stores fields in name order, as 2.8.0 does.
  Values are not affected.
- If a document's only prior WAL row is stored under a key the single-key read
  misses, a programmatic write records no pre-image and undo deletes the
  document. [#154](https://github.com/argon-lab/argon/issues/154)
- If a snapshot covers a reclaimed WAL row but an older row remains, a
  programmatic write can record the older row as its pre-image and undo
  restores that older value. [#155](https://github.com/argon-lab/argon/issues/155)

## [2.8.0] - 2026-11-19

Write-back to a followed source database is available by default. Applying
a plan to the source requires the plan's approval digest, compares every
before-image byte for byte inside the source transaction and reads each
written document back before commit. Automatic resync and enabling images
on the source stay experimental behind `ARGON_EXPERIMENTAL_SOURCE=1`.
Merge plans saved by 2.7.0 need a fresh preview before they can be written
back. CLI JSON output for merge plans now uses canonical Extended JSON.

### Changed

- As of this release, `merge apply --write-back` no longer requires
  `ARGON_EXPERIMENTAL_SOURCE=1`. The experimental options `--auto-resync`
  and `--enable-source-images` remain off by default and still require it.
- Format-3 merge plans store ordered BSON images. CLI preview and list
  identify literal documents with dollar-prefixed fields, unverified images
  and exact BSON bytes that canonical Extended JSON cannot represent.
  Table output reports how many paths require exact bytes.
- Write-back requires a verified, saved before-image for every
  replacement or delete and compares it byte for byte in the source transaction.
  Inserts require an absent key. Inserts and replacements write the saved
  after-image. After all writes, the transaction reads each key once more
  before commit to verify the exact stored BSON or confirm deletion. A
  mismatch rolls back the batch and leaves the plan pending.
- Write-back checks the raw BSON type and bytes of every selected key.
  Followed plans save after-images with `_id` first. Selected images with
  unverified bytes, duplicate fields or inconsistent keys require a fresh
  preview. A selected after-image with a top-level zero timestamp outside
  `_id` is refused because MongoDB replaces it with the current time.
- `merge apply --write-back` requires `--approve <digest>`, including for
  empty plans. CLI JSON preview and list provide the digest alongside the
  saved images. The claim verifies the approved contents and records the
  digest. A plan needs an assigned ID to receive a digest. An explicit BSON
  null auxiliary key survives reload. Plans saved by older writers require a fresh preview.
- Ordinary merge preview refuses a compound `_id` that repeats a field name.
  Version 2.7.0 merged it.
- Source detach refuses recent write-back claims and reports older unsettled
  plan IDs for inspection. Source transaction and commit retries share a
  two-minute writer deadline.

- CLI JSON output for `merge preview` and `merge list` uses canonical
  Extended JSON v2 for document IDs and images. For example, an int64
  field formerly printed as `"n":1` now prints as `"n":{"$numberLong":"1"}`.
  NaN and infinities can be previewed and listed.
- New programmatic WAL writes sort fields supplied in Go maps, including
  nested maps, and preserve caller-supplied BSON order. Existing entries
  retain their stored bytes.

### Fixed

- Reads that depend on a historical image-less delete under the shared
  empty/four-zero subtype-2 key now fail with the branch, collection and
  key. A forced source resync restores the collection at its consistent LSN.
  Re-import the collection on an ordinary branch. Snapshots that may have
  collapsed those IDs are skipped.
- Write-back refuses a capped target or a byte-identical replacement before
  claim. A replacement that modifies zero rows aborts the transaction. A
  capped-collection snapshot error ends retries and reports the server error.
- Following attributes and settles separate write-backs on one source client
  by session ID and transaction number.
- Stored BSON subtype-2 values with conflicting inner and outer lengths
  now fail document decoding, ordinary merge and quiesced import. Version
  2.7.0 could reject them or truncate the binary and interpret trailing
  bytes as another field. Raw WAL reads, online import and capture preserve
  the original bytes of non-key fields. Short historical lengthless values
  remain readable. The wire proxy reports a malformed command when it
  encounters conflicting full subtype-2 lengths.

- Ordinary merges into WAL-backed and checked-out branches collapse repeated
  names in documents and embedded documents, including array elements. The
  last value occupies the data field's first position in the raw image.
  The first top-level `_id` supplies document identity. JavaScript
  code scopes preserve their field order and repeated names.
- Reads of old BSON binary (subtype 2) preserve the stored payload length.
  A WAL image with an empty payload now decodes to zero bytes. Version
  2.7.0 decoded those same bytes as four zeros and could persist the four
  zeros during an ordinary merge. Images that already store four payload
  bytes still read as four. Historical lookups distinguish empty and
  four-byte IDs by their image when an older index key matches both.
  CLI merge JSON now renders a valid empty subtype-2 value without an
  `exact_bytes` annotation.
- REST merge preview, list, get and branch diff render non-finite doubles
  as Extended JSON `$numberDouble` values. A plan encoding error returns a
  JSON error body with HTTP 500.

- Ordinary merges preserve verified BSON order for current documents in a
  collection that also contains older WAL keys.
- CLI merge JSON escapes legacy DBPointer namespaces, including quotes.
- Source resync recaptures unverified documents even when their bytes match
  the source, allowing a fresh preview to record verified before-images.

- Saved plans use the stored BSON key for compound IDs on both apply paths.
  Preview gives target-specific apply guidance and identifies plans too
  large to leave space for claim and outcome records under MongoDB's 16 MiB limit.
- Both apply paths reject unknown strategies up front. Empty write-backs
  complete in metadata, and a new attempt clears the previous write-back error.
- Write-back verifies capture health in the claim transaction and refuses
  unverified sandbox replacements. The follower reads claims from the
  metadata primary and looks again for each new source transaction.

- Source and deployment status stay healthy while a follower reopens its
  stream from a verified exact checkpoint. Write-back still requires
  `exact`. Status confirms apparent lease expiry in a fresh snapshot.
- Followed checkpoints record a digest of the complete resume position so
  status and follow detect a replaced token even at the same cluster time.
- Deployment health skips unpublished imports before loading their checkpoints.
- Documentation now gives the default wait for the last change on an idle
  source as ten to twenty seconds. The reported time to store it includes
  that wait.

### Known limitations

- If a collection on a followed branch used deprecated BSON binary subtype 2
  for both an empty `_id` and one containing four zero bytes, a read at an old
  position can omit a surviving row after history written by 2.7.0 has been
  garbage-collected. Stop the follower and run
  `argon source resync -p <project> --force` to repair the current state.

## [2.7.0] - 2026-11-18

Online import and following a source database are available by default.
Write-back, automatic resync and enabling images on the source stay
experimental behind `ARGON_EXPERIMENTAL_SOURCE=1`. Projects that use none of
them have no data format changes since 2.6.0.

### Changed

- Online import and following no longer require `ARGON_EXPERIMENTAL_SOURCE=1`
  in this release. Source status, manual resync and detach are also available
  by default. Three options remain experimental and off by default behind
  that switch. `--write-back` writes reviewed changes to the source,
  `--enable-source-images` alters its collections, and `--auto-resync` can
  start a full comparison and record an inexact history range automatically.
- One follower or resync per project. A run takes a lease in Argon's
  metadata, judged by the metadata deployment's clock, and every write it
  makes is conditional on still holding it. A second `source follow` or
  `source resync` ends at once and names the run that holds the lease
  instead of marking the project degraded. Expiry revokes the lease even
  if no other run has taken over. The owner stops, and `argon source status`
  shows the expired lease and the last saved position.
- A write-back claim is settled only on evidence: the writer knows its
  transaction's outcome, or following sees the transaction. The follower no
  longer returns a claimed plan to pending after a waiting time. A plan that
  stays `writing_back` is not written again; check the source, let following
  catch up and preview a new plan, which finds nothing left to write if the
  earlier transaction committed. `merge list` prints this guidance.
- The source identity recorded at import is kept. A project bound by set name
  and member hosts is no longer upgraded to a replica-set ID by a later
  connection. Such a project can be followed and resynced, but write-back
  and `--enable-source-images` are refused for it: import as a user allowed
  to run `replSetGetConfig` (for example with the `clusterMonitor` role).
- `import database --online --dry-run` runs the online import's own checks
  (replica set, collection rules, the change stream the replay will open) and
  lists what an online import would copy. `import preview` skips views, and
  `import preview --online` applies the online collection rules.
- `source follow --auto-resync` checks the switch at startup and completes
  any interrupted resync. During following it resyncs only when the source's
  stream can no longer be followed. A head moved by something other than
  the follower needs an explicit `source resync`.
- Resync bounds document batches and both metadata and source lookup
  selectors by encoded size as well as by count.
- `connect` returns a connection string only for the branch's own physical
  database, and the console omits it for a sandbox whose record names
  another database.
- Operators can enable `changeStreamPreAndPostImages` directly on MongoDB
  or use the experimental `--enable-source-images` on online import or follow.
- Source status reports a stable health reason, the evidence for it and the
  next action in table and JSON output. Deployment status, doctor,
  write-back preflight and follow and resync admission use the same verdict.

### Fixed

- A second resync started while one was running replaced the first one's
  replay position; the first could then finish as exact with changes
  missing.
- A committed write-back whose record was not updated could be returned to
  pending after a resync or a long pause and applied a second time. A
  successful write-back that could not mark its plan now returns an error.
- A deployment presenting the same set name and member host strings as the
  source could be adopted as the project's identity, after which the real
  source was refused.
- Dropping, creating or modifying a view on the source ended following as
  degraded. Views are ignored. A resync now removes from `main` the
  documents of a collection the source has replaced by a view of the same
  name.
- A second follower left the project reported as degraded while the first
  kept following correctly. A resync that failed its first checks reset a
  degraded state to stopped, which allowed write-back again.
- A followed `main` checked out by Argon 2.5.0 was reported as healthy while
  following could not continue. It is reported as degraded; release its
  physical database, then resync.
- `source follow --enable-source-images` altered the source's collections
  before refusals it could have known beforehand. It alters nothing until
  following can start.
- Write-back reordered the fields of untouched array elements when an element
  before them was added or removed.
- The check of the change stream before an online import's copy did not use
  the replay's options, so a source that rejects them failed only after the
  copy.
- Repeated updates to a capped collection pushed the import's and resyncs'
  inexact ranges off the list `source status` shows. A recurring cause now
  displaces its own oldest range first.
- A status write from a follower or resync could recreate the state of a
  project that had been detached, or change the capture status of a branch
  checked out afterwards.
- A branch head moved outside the follower is reported as degraded by
  source and deployment status. An ordinary resync can repair it, and
  write-back refuses it.
- Deployment status also fails for unfinished resyncs and expired source
  leases.
- Write-back requires majority acknowledgment for plan claim transitions.
  A failed before-image history read aborts before the plan is claimed.
- Write-back preserves exact matches among equal-valued array elements
  with different BSON field order.
- Online import and resync accept documents with an explicit BSON null
  `_id`. Following tracks inserts, updates and deletes of those documents.
- The follower checks its lease before enabling images on each collection.
  If its lease expires, the error identifies which collections changed.
- Taking over an expired lease keeps source and deployment health failing
  and blocks write-back until the replacement verifies a checkpoint. Status
  retains the last saved position and consistent point during recovery.
- Resync and online import verify the head written by the preceding batch
  before replay. A head moved by another process fails the handoff.
- Source and deployment health fail while following reports a retry with a
  capture error. The follower keeps retrying from the saved position.
- Deployment capture health skips projects until their imports publish.
- A stopped follower with an open catch-up range or a stored capture
  error now reports unhealthy. A clean stop at a verified exact checkpoint
  still exits zero. Canceling a stream open or retry keeps its stored error
  visible until the stream reopens.
- Lease expiry is detected in every follower state, including when resync
  preflight acquired the lease while the previous report still said stopped.
- Each online copy batch checks the head left by its predecessor, starting
  at the branch creation LSN. An unexpected head aborts the unpublished import.

## [2.6.0] - 2026-11-18

The first diff after a checkout no longer scans the copy, and three experimental
features arrive switched off: online import, following a source database, and
write-back. No data format changes since 2.5.0 for projects that do not use
them.

### Added

- Online import is experimental and off by default behind
  `ARGON_EXPERIMENTAL_SOURCE=1`. `argon import database --online` imports a
  replica-set database while it is being written. The copy is followed by the
  source's change stream until the project equals the source at one cluster
  time, which the command reports with the LSN it corresponds to. Writes made
  during the import are not lost and not blocked. `--source-quiesced`
  imports are unchanged.
- The `argon source` commands are experimental and off by default behind
  `ARGON_EXPERIMENTAL_SOURCE=1`. A project imported online keeps its `main`
  branch tied to the source. `argon source follow` applies the source's
  changes and resumes from its saved position after a restart without
  skipping or repeating one. `argon source status` reports the position, the
  newest point at which `main` equalled the source, and which ranges of its
  history are not exact.
  `argon source detach` ends the tie. Nothing is written to the source.
  Updates are stored as the source held them, read back at their own cluster
  time. A position the oplog no longer holds, a dropped or renamed
  collection, and an update older than MongoDB's snapshot history are
  reported as degraded; `--allow-inexact` converges past the last of these
  and records the range, and has to be given on each run. The source may be a
  different deployment from the Argon metadata. Following also ends as
  degraded, instead of retrying without end or carrying on, when the source
  keeps answering one position with an error (an event too large to return,
  a missing privilege), when a time-series collection is created on the
  source, and when something other than the follower wrote to `main`. A
  follower's writes are conditional on the branch still following its source,
  so `source detach` stops a follower in another process as well.
- The source commands, write-back and `--enable-source-images` are
  experimental and off by default behind `ARGON_EXPERIMENTAL_SOURCE=1`. A
  source is identified by its replica-set ID when the importing user may
  read it, and otherwise by its set name together with its member hosts; a
  matching set name alone is never accepted, for following, resync,
  write-back or `--enable-source-images`. `argon source status` shows which
  applies.
- Resync is experimental and off by default behind
  `ARGON_EXPERIMENTAL_SOURCE=1`. `argon source resync` repairs a project whose follower ended as
  degraded, in place, instead of importing the database again: after a
  collection was dropped or renamed on the source, after the database was
  dropped, or when the oplog no longer holds the saved position. It compares
  the source with `main` in batches, stores what differs, deletes what the
  source no longer has, replays the changes made meanwhile and reports the
  cluster time at which `main` equals the source again. Nothing is written to
  the source; the LSNs it writes are recorded as an inexact range; an
  interrupted resync is reported as unfinished, blocks `source follow`, and
  is completed by running it again. `argon source follow --auto-resync` runs
  it when following ends as degraded and continues. Before it writes
  anything it opens the source's change stream once, so a source user who
  may not read it is told at the start, and it records its start only while
  the project still follows the source, so a detach in that instant leaves
  nothing behind.
  The consistent point reported on a source nobody is writing to is now the
  source's current cluster time; it could be one tick later, a time a later
  write might still be given. Dropping a collection Argon does not follow
  (`system.*`) no longer ends following.
- Write-back is experimental and off by default behind
  `ARGON_EXPERIMENTAL_SOURCE=1`. `argon merge apply <plan> --write-back` writes
  a reviewed plan to the database its target follows, in one transaction that
  compares every document with the plan's before-image and writes nothing if
  one differs.
  It happens only when the flag is given on the call; the MCP server and the
  REST API do not offer it. It writes single documents into collections the
  source already has and never creates one; a replaced document keeps the
  field order production gave it; a document whose fields were reordered
  since the review counts as changed; and it is refused while following is
  degraded. A plan whose write-back was interrupted before it committed is
  pending again.
- `--enable-source-images` is experimental and off by default behind
  `ARGON_EXPERIMENTAL_SOURCE=1`. `--enable-source-images` on `import database
  --online` and `source follow` switches on `changeStreamPreAndPostImages` for
  the source's collections.
  Argon does not alter a source's collections without it, makes the change
  only once the import or the follower can actually start, and names the
  altered collections in the error if the import then fails.
- Online import is experimental and off by default behind
  `ARGON_EXPERIMENTAL_SOURCE=1`. An online import copies and follows every
  collection of the source except `system.*`, including ones named `config.*`,
  `admin.*` or `local.*`. It skips views and refuses time-series collections.
  A failed or cancelled import, and `argon import cleanup`, remove the
  snapshots taken of the unpublished project as well as its rows.

### Changed

- The first `argon diff` or `argon merge preview` of a new branch no longer
  takes time that grows with the database when the parent is checked out,
  has a saved capture actor and nothing is watching it. Both drain the
  parent's capture first, and the parent's stream position was from before
  the branch's checkout, so MongoDB scanned the oplog of that whole copy.
  A checkout (and a sandbox, which includes one) now reads a checked-out
  parent's stream while it copies and leaves the parent's position after the
  copy. A parent that is not checked out, or whose capture cannot start, is
  left as before (#120).
- A branch that follows an external database accepts changes only from its
  source: `merge apply` without `--write-back`, `undo`, `restore reset`,
  `checkout` and programmatic writes on it are refused, with the alternatives
  named. Projects imported with `--source-quiesced` or created empty are not
  affected.
- Database drops go through one function that accepts only the database
  Argon created for the branch. Release, discard, the sandbox sweep, capture,
  live merge and undo, and the wire proxy refuse a branch record that names
  any other database as its physical database.
- Source connection strings are removed from import errors before they are
  printed, and `--uri` may be given as `ARGON_SOURCE_URI`.
- `checkout` of an already checked-out branch whose record names a database
  other than the one Argon created for it is refused instead of returning
  that database's connection string.
- The README, the npm package description and the MCP Registry description
  name what is underneath a sandbox as Git for MongoDB. The README sets seven
  Git commands beside the Argon command that does the same job and says where
  the comparison stops. "MongoDB sandboxes for AI agents" remains the first
  line everywhere.

### Fixed

- Checking out a child branch no longer assigns the default capture actor to
  a parent without a saved actor. A later `argon watch -b main --actor etl`
  can choose its actor and capture the parent's pending writes under that
  label.

## [2.5.0] - 2026-11-17

Diff and merge preview do work in proportion to what a branch changed. No
data format changes since 2.4.1.

### Changed

- `argon diff` and `argon merge preview` do work in proportion to what the
  branch changed, not to the size of the database. A plan used to rebuild
  three complete states (the fork point, the branch and its parent) and compare
  every document. Only a document the branch wrote since its fork can be part
  of a plan, so the plan is now built from those documents: their state at the
  fork, on the branch and on the parent is read from each document's own
  history. The plans are the same, and the REST API, the MCP tools and the
  console use the same path. Two cases still read a whole collection. When
  `argon gc` has deleted the parent's entries, the state of a changed document
  at the fork and on the parent comes from the parent's snapshot, which is
  loaded for each. When it has deleted entries of the branch itself, or the
  history holds entries from before 2.1 that do not identify their document,
  or the branch holds more than 200,000 entries of its own, the plan is
  computed the previous way.

## [2.4.1] - 2026-11-17

Sandboxes and checkouts work on MongoDB Atlas free clusters. No data format
changes since 2.4.0.

### Fixed

- Sandboxes and checkouts work on MongoDB Atlas free (M0) clusters. Checkout
  read its capture boundary from the reply to `ping`, which a free cluster
  answers without `operationTime`, so `argon sandbox create` and
  `argon checkout` failed with "missing operationTime" although `argon doctor`
  passed. The boundary now comes from `hello`.
- `examples/boxd-sandbox`: the host script reviews a sandbox the agent wrote
  nothing to instead of stopping with a TypeError.
- Engine warnings go to stderr. A failed storage reclaim after a branch was
  deleted, a failed post-import snapshot and a branch that could not be deleted
  with its project were reported on stdout. Under `argon mcp` stdout is the
  protocol stream, and with `--output json` it is the JSON value, so such a
  warning corrupted both.

### Added

- `examples/boxd-sandbox`: agent-written code runs in an isolated boxd machine
  and writes to an Argon sandbox through a MongoDB user restricted to that
  sandbox's database; the host prints the diff and discards the sandbox, or
  merges it with `--apply`.
- `examples/openai_agents_sandbox.py`: an OpenAI Agents SDK agent changes one
  account in an Argon sandbox through `argon-agents`; the script prints the diff
  and discards the sandbox, or merges it with `--apply`. `--no-llm` runs it
  without an API key.

### Changed

- CI's audit of the console's dependencies can excuse an advisory by name. The
  whole tree is still audited, a production install must be clean, and an
  exception ends as soon as npm offers a compatible fix. One exception is
  recorded: GHSA-fc5q-39xc-vjpf in picomatch, a build-time dependency of vite
  for which no patched release exists.

## [2.4.0] - 2026-11-16

JSON output for `gc` and `restore`, and a restarted MCP server resumes capture.
No data format changes since 2.3.3.

### Added

- `argon gc` and `argon restore preview|reset|branch` accept `-o json`.

### Fixed

- A restarted `argon mcp` resumes capture for the branches an earlier server
  left checked out, as soon as it connects. Before, capture resumed only when a
  tool next drained the branch, for example `argon_diff`. Writes made in
  between were caught up then, but a change to a collection the agent had
  created could by that time be outside MongoDB's snapshot history (five
  minutes by default), and the drain reported the history as incomplete. The
  REST API already re-attached capture at startup; the MCP server now does the
  same.

## [2.3.3] - 2026-11-12

Fixes a regression in 2.3.2. No data format changes since 2.3.2.

### Fixed

- `argon mcp` sweeps expired sandboxes again when no tool is called. 2.3.2 made
  the server connect to MongoDB on the first tool call so that it could start
  without a database; a server that was restarted and then only listed its
  tools, or sat idle, therefore never connected and never swept. It now reaches
  for the database in the background from the moment it starts and keeps
  trying until it answers. Starting without a database, and listing tools
  without one, work as in 2.3.2.

## [2.3.2] - 2026-11-12

The MCP server starts without a database, and capture corrects a post-image
MongoDB attaches wrongly. No data format changes since 2.3.1.

### Changed

- `argon mcp` starts without a reachable MongoDB. The handshake, `ping` and
  `tools/list` no longer need a connection, so an MCP client or a directory
  that only lists the server's tools can start it anywhere. The server connects
  when a tool is first called. If MongoDB is not reachable then, the call
  returns a tool error that names `MONGODB_URI` and the replica-set
  requirement, the server stays up, and the next call tries again; an attempt
  waits at most ten seconds for MongoDB to answer. Capture for the sandboxes it
  hands out and the sweep of expired ones begin with that first connection.
  Until now the command exited at startup with `failed to connect`, before
  answering any request. With MongoDB reachable nothing changes except that the
  connection is made on the first tool call. For Go embedders this is
  `mcpserver.NewLazy` with `walcli.Connect`; `mcpserver.New` is unchanged.

### Fixed

- On MongoDB 7.0 and 8.x, the post-image attached to an update that moves a
  field names that field twice: at its old position with the old value and at
  the end with the new one. Capture stored that image as it came. It now reads
  the stored document back in its place and marks the entry `capture_images:
  snapshot`. Inside a transaction, or when MongoDB's snapshot history no longer
  covers the change, the attached image is kept as before and marked
  `capture_images: attached_unverified`; decoded values were and remain
  correct, because the newer occurrence comes last.

## [2.3.1] - 2026-11-12

Collections an agent creates are captured exactly. No data format changes
since 2.3.0; recovered entries carry one extra metadata field.

### Fixed

- A collection created by the application no longer breaks capture when one of
  its documents is updated or deleted before capture has enabled images on the
  collection. Such a sandbox previously stopped with `exact post-image
  unavailable` and could not be reviewed. Capture now reads the missing states
  back from MongoDB at the event's cluster time, so the recorded images are the
  stored documents byte for byte; the entry is marked `capture_images:
  snapshot`. Deletes and replaces in that interval gain their pre-images the
  same way, which makes them undoable. Two cases still stop capture with a
  reported gap: an update older than MongoDB's snapshot history (five minutes by
  default) when it is captured, and an update that is followed by another change
  to the same document in the same transaction, before images were enabled.

## [2.3.0] - 2026-11-12

A sandbox in one command. No data format changes since 2.2.0.

### Added

- `argon sandbox create --watch [--actor <label>]` creates a sandbox and
  captures its writes in the same command. Capture is running before the
  connection string is printed, and the command stays in the foreground until
  interrupted. With `--output json` it reports `capture_managed: true`.
  Without `--watch` the command behaves as before.

### Changed

- The README, quick start and agents guide lead with the sandbox workflow and
  state two limits next to it: a collection the agent creates needs
  `argon collections prepare` before its first update or delete, and a sandbox
  is a full physical copy whose readiness time the benchmark suite measures.
- The npm package description and keywords describe Argon as MongoDB
  sandboxes for AI agents.

## [2.2.0] - 2026-11-11

MCP tool restrictions and annotations, a verified npm install, and lighter
checkout and history reads. No data format changes since 2.1.6.

### Added

- `argon mcp --disable-tools` and `--read-only` restrict what an agent can do
  through the MCP server. `--disable-tools argon_merge_apply` keeps applying a
  merge plan a human step; a withheld tool is neither listed nor callable.
- MCP tools declare titles and behaviour annotations (read-only, destructive,
  idempotent), so clients can ask before `argon_merge_apply`, `argon_undo` and
  `argon_sandbox_discard`.

### Changed

- `argon checkout` (and sandbox creation) materializes and loads one
  collection at a time instead of holding the whole branch in memory. The
  database is the same state at the same LSN; peak memory is the largest
  collection rather than the sum of all of them.
- Time-travel info — shown whenever the console opens a branch — is read from
  the index instead of loading every WAL entry of the branch with its
  document images.

### Fixed

- The MCP server reported its version as `2.0` and always answered the
  handshake with protocol revision 2024-11-05. It now reports the real
  version and negotiates 2024-11-05, 2025-03-26 or 2025-06-18.

### Security

- The npm installer verifies the binary it downloads. Each published package
  now carries the SHA-256 digests of that release's binaries, and
  `argonctl`'s install script refuses to run a download that does not match.
  Until now the binary was fetched from the GitHub release and executed with
  no integrity check beyond TLS, so the registry's own package integrity did
  not extend to it.
- The release workflow installs the exact tarball it is about to publish —
  downloading and verifying the real binary — before publishing it, and its
  actions are pinned to commit SHAs like the rest of CI.

## [2.1.6] - 2026-11-11

Security and data-correctness fixes. Read the upgrade notes marked below if
you run `argon proxy` for remote clients, reach the console under a
non-loopback hostname, or use `restore reset` together with GC.

### Security

- `argon proxy` now listens on `127.0.0.1:27018` by default instead of every
  interface. The proxy does not authenticate clients, so the previous default
  exposed the upstream MongoDB — typically an unauthenticated development
  instance — to the local network. A non-loopback `--listen` address is refused
  unless `--allow-remote` is passed. **Upgrade note:** remote clients of the
  proxy need `--listen <addr> --allow-remote`, with authentication enabled on
  the upstream deployment.
- Reject malformed wire-protocol frames in the proxy instead of crashing. A
  16-byte message from any client that could connect ended the process;
  frames are now length-checked before parsing, a bad frame closes only its
  own connection, and the parser is covered by a fuzz test.
- A control plane without `ARGON_API_TOKEN` (the `argon console` default)
  validates the `Host` header and answers only to `localhost`, `*.localhost`
  and loopback addresses, closing a DNS-rebinding path through which a web
  page could drive the local API. Set `ARGON_ALLOWED_HOSTS` for tunnels or
  reverse proxies that use another hostname.
- Ignore `X-Forwarded-For` unless `ARGON_TRUSTED_PROXIES` lists the proxies
  allowed to set it, so the demo write budget cannot be reset by forging the
  header.
- Build with Go 1.26.11 to address
  [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859): an HTTP/1 server
  using `MaxBytesReader` can panic when a handler reads the request body while
  the response header is being written. The API server limits request bodies
  this way, so the scanner reports the fix as reachable; Argon's handlers read
  the body before responding, and no crash was reproduced. Source builds on
  the Go 1.27 line require 1.27.4 or newer.

### Fixed

- **Backup branches and pins survive repeated resets.** Resetting a branch
  twice with no write in between ended the second discarded range at the
  already rewound head. Views captured before the first reset — a `--backup`
  branch, a fork, a pin — then silently lost the history between the two
  reset targets. A range now ends at the branch's high-water mark. Ranges
  recorded by earlier releases are read with the corrected end, so affected
  backups and pins read correctly again after upgrading; no migration is
  needed.
- **A reset can no longer land inside discarded history.** Resetting to an
  LSN (or `--time`) that an earlier reset had discarded showed the discarded
  writes at the head until the next write hid them again, and the
  snapshot-accelerated read path could keep returning them. Such a reset is
  now refused with the nearest valid target. Discarded history remains
  readable and forkable up to the high-water mark — also immediately after a
  reset, which previously required a later write — so `argon restore branch`
  recovers it. If you reset into discarded history with an earlier release
  and still need those documents, fork that LSN.
- **Snapshots taken inside a discarded window serve only readers of that
  window.** A snapshot at an LSN inside an already discarded range holds the
  pre-reset history, but was treated as valid for everyone and could
  resurrect discarded documents; GC could then reclaim the entries that
  proved otherwise. Usability is now decided from what the snapshot actually
  left out.
- **GC keeps every LSN inside the retention window readable.** The reclaim
  cutoff was the retention boundary itself. A read just above it replays from
  the newest snapshot below, across entries GC had deleted, and returned a
  state missing those writes without an error. The cutoff is now the newest
  generally valid snapshot at or below the boundary, and the boundary accounts
  for entries whose timestamps are slightly out of LSN order.
- **Positions GC has reclaimed past are refused instead of misread.** A
  time-travel query, reset, fork, pin or undo that needed entries GC had
  deleted replayed across the gap and produced a state without those writes
  — after `restore reset`, as the branch's new head. GC now records how far it
  reclaimed per branch and collection (`wal_reclaim_floors`), reads that
  would cross that floor fail with `history reclaimed by garbage collection`,
  and those commands check before changing anything. Heads, forks, pins,
  positions on a retained snapshot and everything inside the retention
  window are unaffected. Floors are recorded from this release on.
- `argon restore reset --backup` validates the target before creating the
  backup branch, `restore preview` fails the way the reset would and no longer
  counts entries an earlier reset already discarded, and `time-travel query`
  without `--collection` rejects an LSN beyond the branch's history like the
  single-collection form.

### Changed

- Resolving `--time` reads one index entry instead of loading every WAL entry
  of the project up to that time.

### Removed

- A 14 MB `cli/argon` executable that had been committed to the repository by
  mistake. It was a development build of the long-superseded v1 CLI (July 2025,
  Go 1.24) and was never part of a release, but it shipped in every source
  archive. Released binaries come only from the release workflow.

## [2.1.5] - 2026-11-09

### Security

- Update `github.com/klauspost/compress` to v1.20.2 for
  [GO-2026-6865](https://pkg.go.dev/vuln/GO-2026-6865), a decoder panic on
  crafted Zstandard frames. The Go toolchain requirement is unchanged.

### Fixed

- Accept an explicit `--lsn 0` for restore preview, branch, and reset when the
  branch permits that target, and reject requests that also supply `--time`.

## [2.1.4] - 2026-11-02

### Fixed

- Reject zero or negative sandbox TTL extensions before changing expiry. The REST
  endpoint returns HTTP 400 for invalid durations, preventing an invalid extension
  from making the sandbox eligible for the next cleanup sweep.

### Security

- Build with Go 1.26.10 to address
  [GO-2026-6809](https://pkg.go.dev/vuln/GO-2026-6809), which adds distrust
  of known compromised intermediate certificates in `crypto/x509`.
  Source builds on the Go 1.27 line require 1.27.3 or newer.
- Update the console build tool to Vite 8.3.5, removing the development-server
  and editor-launch advisories affecting Vite 8.3.0–8.3.2. Rebuild the embedded
  assets from the public source and lockfile; application source behavior and
  the CSS theme are unchanged.
- Run the required reachable Go scans with official govulncheck 1.9.0.

## [2.1.3] - 2026-10-19

### Security

- Build with Go 1.26.9 and update the API/CLI HTTP dependencies to
  `golang.org/x/net` 0.60.0, addressing the October 2026 reachable
  standard-library and HTTP vulnerabilities. Source builds on the Go 1.27
  line require 1.27.2 or newer.
- Remove vulnerable Tailwind 3 build dependencies and update source-map-js
  to 1.2.2. Full npm auditing and reachable Go vulnerability gates remain
  required.

### Changed

- The embedded console uses Tailwind CSS 4.3.3 with the existing brand theme,
  button affordances and keyboard focus styling. Its browser baseline is
  Safari 16.4+, Chrome 111+, and Firefox 128+.
- CI uses the same immutable MongoDB 7.0.45 image for every replica-set
  fixture and records container logs when startup fails.

## [2.1.2] - 2026-09-24

### Fixed

- REST branch creation drains the live parent's capture before fixing its fork
  point and refuses degraded history; omitted `from` defaults to `main`.
- Concurrent engine/CLI startup preserves the current unique WAL index instead
  of dropping and rebuilding it on every connection. Legacy definitions still
  migrate when needed.
- Canceling capture while enabling images for a new collection preserves the
  resumable boundary and stops cleanly instead of marking a permanent history gap.
- Go consumers use valid `github.com/argon-lab/argon/v2` and
  `github.com/argon-lab/argon/api/v2` modules, with separate matching release tags.
- Console Undo applies the exact actor and bounded LSN range just reviewed;
  changing scope invalidates review, including delayed preview responses.
- Expired/reset demo sessions offer a fresh start, clear stale queries and
  recover old deep links. Late old-session failures cannot end a renewed session.

### Import and release hardening

- Real imports require `--source-quiesced`: stop source writes and DDL for the
  entire copy. Preflight rejects unreadable/unsupported collections before
  creating target data. Imports remain hidden until successful completion.
- Failed or canceled imports remove their unpublished project/history so the
  name can be retried. `argon import cleanup --project P --yes` recovers an
  unfinished import after a killed process; completed projects are protected.
- Release publication depends on the complete CI suite for the exact tagged
  source, consistent committed version metadata and matching root/API tags.
  CI also compiles an external Go consumer of both v2 modules.
- The MIT console source is public in `web/`. Locked builds reproduce the
  embedded assets; browser regressions run against the same engine commit.
  Release provenance records engine/UI source and every binary checksum.
- Publishing and performance documentation now describes the actual release
  flow, source-quiescence contract and completed small-scale benchmark evidence.

## [2.1.1] - 2026-09-07

### Fixed

- Fix a monitor mutex deadlock that could leave `argon console` hanging on
  shutdown after its first health check. Alert updates now reuse the lock
  held by the health loop. Regression tests cover ticker shutdown, repeated
  failures and recovery.

## [2.1.0] - 2026-09-07

Correctness and workflow hardening for native MongoDB writes, reviewed
merges and undo. See the [release notes](docs/RELEASE_2_1.md) for regression
coverage and operating requirements.

### Added

- `argon doctor` checks connectivity, replica-set readiness, capture
  permissions, exact document images and transactions with temporary probes.
- `argon collections prepare` enables the document images needed to capture
  updates to new collections before application writes begin.
- Capture status includes persisted health, the last captured event and its
  observed delay. The delay is an event sample, not a live queue-lag estimate.
- Executable CLI and Python examples for pinned agent runs and native writes.

### Fixed

- Preserve BSON types in document keys. Repair legacy keys from authoritative
  document images and refuse ambiguous historical deletes.
- Capture exact document images for replay and undo. Missing update images or
  unsupported collection drop/rename operations mark history as degraded.
- Wait for durable capture readiness, retry transient failures, resume capture
  and drain acknowledged writes before release. Persist branch actor labels
  and trigger snapshots from native capture.
- Apply merge and undo changes transactionally with head and version checks.
  Reject stale plans and incomplete undo history before partial data changes.
- Coordinate snapshot publication and garbage collection across processes,
  and refuse reset while a branch is checked out.
- Make CLI JSON output usable by callers and validate installer behavior
  against published release assets.

### Security

- Disable native MongoDB checkout and sandbox credentials in the anonymous
  demo. Keep native-driver examples on the local deployment path.
- Bind control-plane listeners to loopback by default. Public listeners
  require explicit authentication outside restricted demo mode; cross-origin
  requests require an allowed origin.

### Changed

- Use one version source for the CLI, npm package and MCP manifest. Release
  automation publishes binaries before npm and the MCP Registry.
- Expand CI coverage for native-driver capture and undo, all Go modules,
  release metadata, installers and reachable dependency vulnerabilities.
  Source builds require Go 1.26.6 or newer.
- Document physical sandbox copying costs, retained-history requirements,
  branch/run actor attribution and capture lifecycle constraints. Benchmark
  reports distinguish metadata creation from full sandbox readiness.

## [2.0.1] - 2026-07-09

### Added

- `argon console` with an embedded browser UI, REST read endpoints and
  configurable server options.
- A scoped anonymous demo mode with request limits and sandbox cleanup.
- MCP Registry metadata and a GitHub OIDC publishing workflow. The npm
  package includes the server's `mcpName`.

### Fixed

- Recover managed capture after a control-plane restart.
- Include npm executable entry points in the published package and select
  the `.exe` release asset on Windows.
- Serve the console HTML without caching while caching hashed assets.

## [2.0.0] - 2026-07-07

The v2 engine: a ground-up rebuild around a deterministic physical WAL.
Every milestone of the rebuild plan shipped, each merged only with CI
green. See docs/ARCHITECTURE.md for the full design.

### Added
- **Deterministic replay** — WAL entries carry full document images
  (zstd-compressed); replay is a pure fold, property-tested (repeated,
  cross-instance, historical, cross-database convergence)
- **Distributed LSN sequencer** — per-project counters; correct under
  concurrent writers across processes
- **Snapshots** — content-addressed, deduplicated chunk layers that bound
  replay depth; automatic (per ~1000 entries and post-import) and manual;
  parallel chunk decode; MongoDB, S3 (MinIO/R2) and filesystem backends
- **Retention-window GC** — reclaims covered, out-of-window entries;
  respects live children's fork points and pins; full reclamation of
  deleted branches
- **Checkout: real MongoDB per branch** — `argon checkout` materializes a
  branch into a physical database any driver can use; `argon connect`,
  `argon release`
- **Change-stream capture** — `argon watch` turns direct driver writes
  into versioned history (resume tokens, transaction grouping, per-actor
  attribution); real-driver workloads (pymongo, mongoose) verified against
  WAL convergence in CI
- **Undo** — `argon undo` reverts LSN ranges or a single actor's writes
  with append-only compensations and conflict detection
- **Restore** — `argon restore preview/reset/branch`; resets record
  discarded ranges (recorded, not destructive), `--backup` forks first
- **Merge & diff** — three-way merges as persisted, reviewable plans
  (`argon diff`, `argon merge preview/apply`); exactly-once apply, stale
  heads refused, conflicts never silent
- **Agent sandboxes** — `argon sandbox`: fork + checkout + TTL in one
  step; sweep reaps expired sandboxes
- **Dataset pins** — `argon pin`: named immutable branch states that
  survive GC and resets forever; branch or sandbox from a pin for
  reproducible evals
- **MCP server** — `argon mcp`: 13 tools over stdio with supervised
  ingesters
- **REST control plane** — `api/`: projects, branches, checkout,
  sandboxes, diff/merge, undo, snapshots, pins; supervised ingesters
- **Wire-protocol proxy** — `argon proxy`: stable
  `mongodb://host/<project>~<branch>` connection strings
- **Import** — `argon import` brings existing databases in with automatic
  post-import snapshots
- **v1→v2 migration** — `argon migrate-wal` rewrites expression entries
  into deterministic document images, idempotently
- **argon-agents** (separate package) — LangGraph checkpointer with
  whole-store fork, Mem0 sandbox factory, REST client

### Changed
- All external performance claims now come exclusively from the
  reproducible public benchmark suite (argon-lab/benchmarks)
- Documentation rewritten around what is implemented and verified

### Removed
- In-process Mongo emulation (filter/update evaluation in Go) — mongod is
  the only query engine; expression evaluation survives solely for v1
  migration
- Unverifiable performance claims throughout docs and CLI output

## [1.0.0] - 2025-07-17, [1.0.1] - 2025-07-20

The v1 engine. Superseded wholesale by v2.0.0 and no longer supported;
`argon migrate-wal` converts v1 WAL data to v2. Published to Homebrew,
npm and (as `argon-mongodb`, now frozen) PyPI.

Earlier changelog entries claiming a 2024 release history, and the
performance/benchmark tables that accompanied them, were inaccurate — the
project's first commit is 2025-05-27 — and have been removed. Performance
numbers now live only in the reproducible benchmark suite
(https://github.com/argon-lab/benchmarks).

[Unreleased]: https://github.com/argon-lab/argon/compare/v2.15.0...HEAD
[2.15.0]: https://github.com/argon-lab/argon/releases/tag/v2.15.0
[2.14.1]: https://github.com/argon-lab/argon/releases/tag/v2.14.1
[2.14.0]: https://github.com/argon-lab/argon/releases/tag/v2.14.0
[2.4.1]: https://github.com/argon-lab/argon/releases/tag/v2.4.1
[2.4.0]: https://github.com/argon-lab/argon/releases/tag/v2.4.0
[2.3.3]: https://github.com/argon-lab/argon/releases/tag/v2.3.3
[2.3.2]: https://github.com/argon-lab/argon/releases/tag/v2.3.2
[2.3.1]: https://github.com/argon-lab/argon/releases/tag/v2.3.1
[2.3.0]: https://github.com/argon-lab/argon/releases/tag/v2.3.0
[2.2.0]: https://github.com/argon-lab/argon/releases/tag/v2.2.0
[2.1.6]: https://github.com/argon-lab/argon/releases/tag/v2.1.6
[2.1.5]: https://github.com/argon-lab/argon/releases/tag/v2.1.5
[2.1.4]: https://github.com/argon-lab/argon/releases/tag/v2.1.4
[2.1.3]: https://github.com/argon-lab/argon/releases/tag/v2.1.3
[2.1.2]: https://github.com/argon-lab/argon/releases/tag/v2.1.2
[2.1.1]: https://github.com/argon-lab/argon/releases/tag/v2.1.1
[2.1.0]: https://github.com/argon-lab/argon/releases/tag/v2.1.0
[2.0.1]: https://github.com/argon-lab/argon/releases/tag/v2.0.1
[2.0.0]: https://github.com/argon-lab/argon/releases/tag/v2.0.0