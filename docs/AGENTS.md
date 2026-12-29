# Argon for AI agents

Give the agent a real MongoDB database that is secretly a disposable
branch. Review what it did as a diff. Merge the good, undo the bad,
repeat runs from the same pinned document state.

```
pin ──▶ sandbox (TTL) ──▶ agent writes via any driver ──▶ diff
                                                           │
                              merge (data PR) ◀────────────┴──▶ undo / discard
```

Four surfaces, one engine — pick by integration point:

| Surface | Start it | For |
|---|---|---|
| CLI | `argon sandbox`, `argon pin`, … | humans, scripts, CI |
| MCP server | `argon mcp` (stdio, or `--http` for Streamable HTTP) | Claude / Cursor / any MCP client |
| REST API + console | `argon console` (or `(cd api && go run .)`) | language SDKs, browsers |
| Wire proxy | `argon proxy` | stable per-branch connection strings |

## Sandboxes

Fork + checkout + TTL, one step:

```bash
argon sandbox create -p myapp --ttl 1h
```

By default, the URI uses the engine's MongoDB credentials. On an
authenticated deployment, add `--credential` to create a user with read/write
access only to this sandbox. Set `"credential": true` in the
`argon_sandbox_create` MCP tool arguments or the REST sandbox create body
for the same result. Save the URI from the create response. Argon returns
the password once. See [required MongoDB roles](OPERATIONS.md#exposure-and-credentials).

When creating a sandbox over REST, send a single JSON object such as
`{"credential":true,"ttl_minutes":10}`. Check the response before sharing
the URI. Unknown fields return HTTP 400. On 2.14.0 and earlier, a misspelling
such as `credentials` is silently ignored and the URI can carry the engine's
own access.

MCP and REST sandboxes wait for capture readiness and drain before returning
URIs. Their server processes also sweep expired sandboxes every minute. With
the bare CLI, add `--watch --actor <run-label>` to `sandbox create` (or keep
`argon watch --actor <run-label>` running) and explicitly schedule
`argon sandbox sweep`. Expiry alone does not revoke access. A sweep can
revoke the credential while keeping a branch for its children. Check the
[sweep report](CLI.md#sandbox-cleanup) for the reason a branch was skipped.
Keeping the sandbox removes its TTL and leaves the credential valid until
discard. Actor labels persist for the entire branch. Use a new sandbox for
a different run label.

Collections inherited from the parent are ready for exact capture. A collection
the agent creates is captured exactly as well (2.3.1 and newer): Argon reads the
states of its first writes back from MongoDB, which keeps them for five minutes
by default, so capture has to be running or a `diff` has to follow within that
time. Two cases still need `argon collections prepare` (or
`changeStreamPreAndPostImages: {enabled: true}` at creation): older versions,
and a document that is updated and then changed again inside one transaction on
a collection created moments earlier. A sandbox is a full physical copy, and
its checkout builds the parent's recorded secondary indexes, so unique
constraints hold as on the source; a TTL index is built without its expiry,
and results list skipped indexes in `index_notes`
([indexes in checkouts](OPERATIONS.md#indexes-in-checkouts)); the
[benchmarks](https://github.com/argon-lab/benchmarks) measure how long one takes
to be ready as `sandbox_capture_ready_ms`. Then:

```bash
argon diff -p myapp -b <sandbox>              # review supported document changes
argon merge preview/apply …                   # adopt it — a reviewable data PR
argon undo … --actor <agent>                  # filter the branch actor label, conflict-aware
argon undo --merge <plan-id>                  # revert exactly one applied merge
argon sandbox discard …                       # or let the managed server sweep it
```

## Pins — reproducible evals

A pin is a named, immutable reference to a captured branch state. Its
referenced history is protected from GC and resets while the pin exists:

```bash
argon pin create  -p myapp --name eval-v1 --note "golden dataset"
argon pin sandbox -p myapp --name eval-v1     # fresh sandbox per run
```

Pin once, fork per run: identical input state every time, no matter what
happened to the branch since. Delete the pin to release its history.
Pins are not independent backups, and matching input data does not make an
agent's output deterministic.

## MCP server

```bash
claude mcp add argon -- argon mcp
```

Sixteen tools: sandbox create/discard/keep/extend · project list · branch
list · connect · diff · merge preview/apply · undo · snapshot create · pin
create/list/sandbox · time_travel_query. The server runs a capture ingester
for every sandbox it hands out — no extra process.

`argon_time_travel_query` reads one collection as it was at an earlier `lsn`
(default: the branch head), paged with `skip` and `limit`. Like `argon_diff`,
it refuses to read a branch whose capture is incomplete, unless the call names
an `lsn` at or below the branch's recorded head: the history up to that head
is still complete, so that read goes ahead. Documents come back as relaxed
Extended JSON with their keys in sorted order at every level, so the same
read gives the same bytes.

`argon_undo` reverts an LSN range (`from_lsn`, optional `to_lsn` and `actor`)
or, with `merge_plan_id` (the plan ID `argon_merge_preview` returns and
`argon_merge_apply` takes), exactly the changes that merge made on the branch
it was applied to; pass that branch as `branch`. `merge_plan_id` cannot be
combined with `from_lsn`, `to_lsn` or `actor`; `dry_run` previews either form:
it lists the documents to restore or delete, the conflicts with who changed
them later, and the unrecoverable ones, up to 50 of each.

A tool refuses arguments that do not fit its schema: an unknown name, a
missing or blank required argument, or a value of the wrong type. The call
returns a tool error that names the argument, and nothing is changed. Up to
2.13.3 such arguments were ignored, so a misspelled `dry_run` applied the undo.

The server starts without a database (releases after 2.3.1; up to 2.3.1 it
exits at startup when MongoDB is unreachable). The handshake and `tools/list`
need no connection, so a client or a directory can start it just to see what it
offers. It reaches for `MONGODB_URI` in the background from the start (2.3.3; in 2.3.2 only when a tool was first called), so expired sandboxes are swept even if no tool is ever called. If MongoDB is
not reachable when a tool is called, that call returns a tool error that says so, the server
keeps running, and the next call tries again. Capture and the sweep of expired
sandboxes begin as soon as the database answers.

A restarted server resumes capture for the branches an earlier server left
checked out, as soon as it connects and without a tool call (2.4.0 and
newer). Writes made while no server ran are caught up from the stored
position. Up to 2.3.3 capture resumed only when a tool such as `argon_diff`
next drained the branch; a collection the agent created and changed in between
could by then be outside MongoDB's snapshot history, and that `diff` reported
the history as incomplete.

Every tool declares how it behaves (MCP tool annotations): `argon_branch_list`,
`argon_diff`, `argon_pin_list`, `argon_project_list` and
`argon_time_travel_query` are read-only; `argon_merge_apply`,
`argon_undo` and `argon_sandbox_discard` are marked destructive, so clients
that ask before destructive calls will ask before those.

By default the agent can apply a merge plan it prepared itself: a preview is
a reviewable artifact, not an approval gate. To keep the decision with a
person, withhold the tool and apply reviewed plans from the CLI:

```bash
claude mcp add argon -- argon mcp --disable-tools argon_merge_apply
argon merge apply <plan-id>          # after you have read the plan
```

`--disable-tools` takes a comma-separated list. `argon mcp --read-only`
offers only the five read-only tools. A withheld tool is neither listed nor
callable.

### Client config files

Claude Code is registered with `claude mcp add` as shown above. These clients
read a config file instead. Each snippet starts `argon mcp` and sets
`MONGODB_URI`. Replace the `mongodb://localhost:27017/?replicaSet=rs0` value
with the URI of your MongoDB replica set; that localhost URI is only a local
default. A URI for an authenticated deployment can contain credentials. Do
not commit that value in a project file (`.codex/config.toml`,
`.cursor/mcp.json` or `.mcp.json`). Put it in a user-level file instead:
`~/.codex/config.toml`, `~/.cursor/mcp.json`, `~/.copilot/mcp-config.json` or
the Claude Desktop config. Install Argon first
(`brew install argon-lab/tap/argonctl` or
`npm install -g argonctl --allow-scripts=argonctl`) so `argon` is on the
`PATH`. A GUI client may not inherit a shell `PATH`; if it cannot start the
server, set `command` to the absolute path from `which argon`.

Put `--read-only` or `--disable-tools argon_merge_apply` in `args` after
`mcp`:

```json
"args": ["mcp", "--disable-tools", "argon_merge_apply"]
```

```json
"args": ["mcp", "--read-only"]
```

Restart the client after saving the file.

#### Claude Desktop

`claude_desktop_config.json` lives at
`~/Library/Application Support/Claude/claude_desktop_config.json` on macOS
and `%APPDATA%\Claude\claude_desktop_config.json` on Windows. Settings →
Developer → Edit Config opens it.

```json
{
  "mcpServers": {
    "argon": {
      "command": "argon",
      "args": ["mcp"],
      "env": {
        "MONGODB_URI": "mongodb://localhost:27017/?replicaSet=rs0"
      }
    }
  }
}
```

#### Codex

User-wide: `~/.codex/config.toml`. Project: `.codex/config.toml`.

```toml
[mcp_servers.argon]
command = "argon"
args = ["mcp"]
env = { "MONGODB_URI" = "mongodb://localhost:27017/?replicaSet=rs0" }
```

The same `args` forms as above work here, for example
`args = ["mcp", "--disable-tools", "argon_merge_apply"]`.

#### VS Code

VS Code reads a portable `mcpServers` file. For a personal setup use
`~/.copilot/mcp-config.json` (or `$COPILOT_HOME/mcp-config.json` when that
variable is set). To share the server with a team, put `.mcp.json` at the
workspace root instead. VS Code picks the file up without a restart: the
server appears under MCP Servers in the Extensions view (and on the
Customizations page), and Configure Tools in Chat lists its tools.

```json
{
  "mcpServers": {
    "argon": {
      "type": "stdio",
      "command": "argon",
      "args": ["mcp"],
      "env": {
        "MONGODB_URI": "mongodb://localhost:27017/?replicaSet=rs0"
      }
    }
  }
}
```

`.vscode/mcp.json` still works for an existing setup, but it is a different
shape: the entries sit under a top-level `servers` object instead of
`mcpServers`. VS Code calls that the older Local-harness format and says it
will remove it in February 2027, so use one of the portable files above for a
new setup. The same `args` forms as above work here too, for example
`"args": ["mcp", "--disable-tools", "argon_merge_apply"]`.

Online import, the `argon source` commands and CLI write-back are available
by default. The experimental options `--auto-resync` and
`--enable-source-images` are off by default and each requires
`ARGON_EXPERIMENTAL_SOURCE=1`. For known issues and limits, see
[following a source](OPERATIONS.md#following-a-source-database).

When a project follows an external database (`argon import database
--online`, releases after 2.5.0), an agent cannot change that database
through the server at all. `argon_merge_apply` is refused for a plan whose
target follows a source, and no tool takes a write-back option or a source
connection string. A person reviews the plan and its `approval_digest` in
CLI JSON preview or list output, then runs
`argon merge apply <plan-id> --write-back --approve <digest>`. The REST
endpoint `POST /merge-plans/:id/apply` also refuses a followed target.
REST, MCP and the web console omit the approval digest.

The server speaks the handshake-based MCP revisions 2024-11-05, 2025-03-26
and 2025-06-18 and answers with the client's revision when it is one of
them. The per-request protocol introduced in 2026-07-28 (`server/discover`,
no `initialize`) is not supported and not currently planned; clients that
support both fall back to the handshake.

### Over HTTP

`argon mcp --http <addr>` serves the same tools over MCP's Streamable HTTP
transport at `http://<addr>/mcp`, for a client on another machine or a
hosted control plane in front of the engine:

```bash
export ARGON_MCP_TOKEN=$(openssl rand -hex 32)
argon mcp --http 127.0.0.1:8765 --disable-tools argon_merge_apply
claude mcp add --transport http argon http://127.0.0.1:8765/mcp \
  --header "Authorization: Bearer $ARGON_MCP_TOKEN"
```

- **Token.** With `ARGON_MCP_TOKEN` set, a request without
  `Authorization: Bearer <token>` gets 401. A token must be at least 32
  characters. A loopback address may run without one. Any other address,
  including `:8765` and `0.0.0.0`, needs one, and the server will not start
  without it. The token is read from the environment, not a flag, so it
  does not show in `ps`.
- **TLS.** The server speaks plain HTTP. Off this machine, put it behind a
  TLS-terminating proxy; the bearer token is only as private as the
  connection.
- **Browsers.** Requests with an `Origin` header are accepted only from
  loopback origins and those named with `--allow-origin`, which guards a
  local server against DNS rebinding. An allowed origin gets CORS headers.
  `--allow-origin` takes an http or https origin, or an extension or webview
  origin (`chrome-extension://…`, `vscode-webview://…`); give an
  internationalised host in its punycode form, as browsers send it.
- **Behaviour.** The tools, restrictions (`--read-only`,
  `--disable-tools`) and capture supervision are the same as over stdio.
  Ingesters belong to the server process, not to the request that started
  them. Each POST is answered with one `application/json` body. JSON-RPC
  batches are accepted for 2025-03-26 clients. The server keeps no sessions
  (no `Mcp-Session-Id`) and offers no server-initiated stream, so `GET`
  gets 405. On SIGINT or SIGTERM new requests get 503, calls in flight have
  10 seconds before their context is canceled and their connection closed,
  and capture stops after the last one returns; a second signal exits at
  once. Idle connections close after 10 seconds, and a request body must
  arrive within a minute (408 otherwise).

## REST control plane

`argon console` serves the REST API plus a web UI locally (binds
127.0.0.1, opens your browser); `(cd api && go run .)` serves the API alone
(default `127.0.0.1:8080`, `PORT`/`HOST` to change). Control plane only — data flows
through the MongoDB connection strings it returns.

```
POST   /api/v1/projects                                {name}
GET    /api/v1/projects
DELETE /api/v1/projects/:p                             204; 409 while branches are checked out, sandboxes, pins or followers
GET    /api/v1/projects/:p/branches
POST   /api/v1/projects/:p/branches                    {name, from}
GET    /api/v1/projects/:p/branches/:b
DELETE /api/v1/projects/:p/branches/:b
POST   /api/v1/projects/:p/branches/:b/checkout
POST   /api/v1/projects/:p/branches/:b/release
POST   /api/v1/projects/:p/sandboxes                   {name?, from?, ttl_minutes?, actor?, credential?}
GET    /api/v1/projects/:p/sandboxes
DELETE /api/v1/projects/:p/sandboxes/:b
POST   /api/v1/projects/:p/sandboxes/:b/extend         {ttl_minutes}
POST   /api/v1/projects/:p/sandboxes/:b/keep
GET    /api/v1/projects/:p/branches/:b/diff
POST   /api/v1/projects/:p/branches/:b/merge-preview
GET    /api/v1/merge-plans?project=:p
GET    /api/v1/merge-plans/:id
POST   /api/v1/merge-plans/:id/apply                   {strategy?}
POST   /api/v1/projects/:p/branches/:b/undo            {from_lsn, to_lsn?, actor?, dry_run?} or {merge_plan_id, dry_run?}; ?format=ejson with dry_run
GET    /api/v1/projects/:p/branches/:b/entries         ?from_lsn&to_lsn&actor&collection&order&limit
GET    /api/v1/projects/:p/branches/:b/time-travel
GET    /api/v1/projects/:p/branches/:b/time-travel/query  ?lsn&collection&skip&limit
GET    /api/v1/projects/:p/branches/:b/snapshots
POST   /api/v1/projects/:p/branches/:b/snapshots
GET    /api/v1/projects/:p/pins
POST   /api/v1/projects/:p/pins                        {name, branch?, lsn?, note?}
DELETE /api/v1/projects/:p/pins/:name
POST   /api/v1/projects/:p/pins/:name/branches         {name}
POST   /api/v1/projects/:p/pins/:name/sandboxes        {name?, ttl_minutes?, actor?}
GET    /api/v1/meta
GET    /api/v1/status/ingesters
```

An undo with `dry_run` also returns `plan`, in the shape of `argon undo
--dry-run -o json`: `compensations` with each document before and after,
`conflicts` and `unrecoverable`. The three counts stay beside it. Add
`?format=ejson` for lossless values.

`GET /api/v1/projects/:p/branches/:b/time-travel` returns `branch_id`,
`branch_name`, `earliest_lsn`, `latest_lsn`, `earliest_time`, `latest_time`
and `entry_count`. The PascalCase keys are deprecated but still return the
same values for existing clients.

Sandbox-creating endpoints start a supervised ingester. Errors return
`{"error": "..."}` with a meaningful status. Listing sandboxes omits
`connection_string` for a sandbox created with `credential: true`.
For other live sandboxes, the list includes the usual URI. A sandbox whose
capture cannot run, for example after a collection drop, is listed with
`capture_error` and can still be discarded. Optional switches, all off
by default: `ARGON_API_TOKEN` (Bearer auth on every `/api` endpoint
except `/meta`), `ARGON_READ_ONLY=1`, `ARGON_CORS_ORIGINS`,
`ARGON_ALLOWED_HOSTS` (extra hostnames a token-less local server answers
to; by default only `localhost` and loopback addresses), and
`ARGON_DEMO_MODE=1` — a restricted anonymous hosted playground with no native URIs/checkout:
one ephemeral
seeded project per visitor, requests scoped to it, writes rate-limited,
everything reclaimed after `ARGON_DEMO_TTL_MINUTES` (default 60).

## Python — argon-agents

Install SDK v0.6.0 from PyPI, with `[langgraph]` for the checkpointer:

```bash
python3 -m pip install 'argon-agents[langgraph]==0.6.0'
```

Start `argon console --no-browser` in another terminal. It listens on port
1818; use port 8080 instead if you started the standalone API with `go run .`.

```python
from argon_agents import ArgonClient, ArgonCheckpointSaver

argon = ArgonClient("http://127.0.0.1:1818")
argon.get_or_create_project("myapp")

# LangGraph: the official MongoDB checkpointer on a sandboxed branch
saver = ArgonCheckpointSaver.from_sandbox(argon, "myapp", ttl_minutes=60)
# Compile and run your graph with checkpointer=saver.
# Optional: forked_saver = saver.fork(argon) branches its checkpoint history.
plan = argon.merge_preview("myapp", saver.sandbox.branch)
print(plan)           # inspect document changes and conflicts
# After reviewing this exact plan:
# argon.merge_apply(plan["id"])
# Or reject the run: saver.discard()

# Mem0: sandboxed agent memory
from argon_agents import sandboxed_mem0_config
config, sandbox = sandboxed_mem0_config(argon, "myapp")

# Reproducible evals
argon.create_pin("myapp", "eval-v1")
run = argon.sandbox_from_pin("myapp", "eval-v1")
```

LangGraph's checkpoint ids rewind steps *within* a thread; Argon adds
fork/merge/undo/audit *across* the whole store.
The `saver.merge()`, `sandbox.merge()` and `argon.merge()` convenience methods
preview and apply immediately, without an approval pause. Use separate preview
and apply calls for reviewed changes. The running API manages capture and TTL
sweeps; materializing a sandbox copies data into a physical MongoDB database.
Mem0 semantic vector retrieval also requires Atlas Search or a compatible
MongoDB Search deployment and separately provisioned search indexes.

## Wire proxy

Checked-out branches get machine-named physical databases. `argon proxy`
serves stable, human-readable URIs instead:

```
mongodb://127.0.0.1:27018/<project>~<branch>?directConnection=true
```

It listens on loopback unless you pass `--listen <addr> --allow-remote`; the
proxy does not authenticate clients, so only do that in front of a MongoDB
that requires authentication.

The proxy rewrites each command's `$db` to the branch's physical database;
mongod still evaluates every query. Constraints: `directConnection=true`
required, compression negotiated away in both legacy and OP_MSG handshakes,
`authSource=admin` with auth,
unresolvable aliases return a clean command error. A client that still sends
compressed frames has its connection closed before any command is forwarded. Capture stays
asynchronous — run `argon watch` (or use API/MCP sandboxes) behind it.

## Complete business-data example

[examples/pinned_agents.py](../examples/pinned_agents.py) runs two deterministic
agent proposals against one pin, writes through PyMongo, checks isolation,
reviews both diffs, merges the approved discount and discards the rejected
proposal. [examples/openai_agents_sandbox.py](../examples/openai_agents_sandbox.py)
runs an OpenAI Agents SDK agent against a sandbox the same way.
Start `argon console --no-browser`, install `pymongo`, then run:

```bash
python3 examples/pinned_agents.py --api http://127.0.0.1:1818
```

Set `ARGON_API_TOKEN` in the example's environment when the local server uses
a bearer token. This requires your own engine. For code that should only access its sandbox,
use a URI issued by `sandbox create --credential` or provision a restricted
MongoDB user yourself.

[examples/boxd-sandbox](../examples/boxd-sandbox/) does that for agent-written
code running in a separate code sandbox: a boxd machine gets a MongoDB user
that can only read and write its Argon sandbox, then the host prints the diff
and discards the sandbox, or merges it with `--apply`.

A newly materialized collection is already prepared by checkout, and from
2.3.1 capture reads back the exact states of writes that reach a new collection
before its images are enabled. Preparing a collection first, with
`argon collections prepare` or the MongoDB driver's
`changeStreamPreAndPostImages: {enabled:true}` option, avoids those reads and
is required on older versions.
