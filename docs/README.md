# Argon documentation

Argon versions MongoDB the way Git versions code: branch → work with any
driver → diff → merge or undo, with real MongoDB databases as the working
surface and versioned history underneath.

Reading order:

1. **[QUICK_START.md](QUICK_START.md)** — install → first merge, step by
   step.
2. **[CLI.md](CLI.md)** — every command.
3. **[AGENTS.md](AGENTS.md)** — the agent flow: TTL sandboxes, dataset
   pins for reproducible evals, MCP server, REST API + web console,
   [argon-agents](https://github.com/argon-lab/argon-agents) (LangGraph,
   Mem0), wire proxy.
4. **[ARCHITECTURE.md](ARCHITECTURE.md)** — how the engine works: the
   WAL, branches, snapshots, GC, merge, the consistency model stated
   honestly, known limitations.
5. **[OPERATIONS.md](OPERATIONS.md)** — running it: replica-set
   requirement, importing and following a source (including MongoDB
   Atlas), write-back, sandbox credentials, indexes in checkouts, snapshot
   chunk stores (MongoDB/S3/filesystem), retention and GC, migrating v1
   data.
6. **[PERFORMANCE.md](PERFORMANCE.md)** — a pointer, deliberately: every
   number lives in the reproducible
   [benchmark suite](https://github.com/argon-lab/benchmarks), nowhere
   else.

For a Node.js driver example, see the [Mongoose branch and merge demo](../examples/mongoose-branch/demo.mjs).

Contributing? Start with [CONTRIBUTING.md](../CONTRIBUTING.md).

For a CLI-only example, see the [TTL sandbox demo](../examples/sandbox-ttl/demo.sh).
