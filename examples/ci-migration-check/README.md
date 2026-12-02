# Test a MongoDB data migration in GitHub Actions

This example shows how to test a MongoDB data migration inside an ephemeral Argon
sandbox on every push or pull request, verify the exact document-level diff, and
discard the sandbox automatically.

```
seed data ─▶ argon import ─▶ argon sandbox create --watch ─▶ migration script
                                                                    │
argon sandbox discard ◀── assert diff in jq ◀── argon diff -o json ─┘
```

[workflow.yml](workflow.yml) runs on `ubuntu-latest` and does the following:

1. Starts a single-node `mongo:7` replica set in Docker and waits until it
   becomes a writable primary.
2. Downloads a pinned release of the Argon CLI (`v2.13.1`), verifies its
   `SHA256SUMS` digest, and runs `argon doctor`.
3. Seeds baseline documents into `app_seed.users` and imports them into a new
   Argon project (`migration-check`) with `--source-quiesced --yes`.
4. Forks a watched sandbox (`argon sandbox create --watch -o json`), runs an
   example migration (1 update, 1 insert, 1 delete) against its connection
   string, stops the watcher with `SIGTERM` so all writes flush to the WAL, and
   fails the job unless `argon diff -o json` matches the expected changes with
   zero conflicts.
5. Discards the sandbox in an `if: always()` cleanup step.

## Use it in your repository

Copy [workflow.yml](workflow.yml) into your repository's `.github/workflows/`
directory:

```bash
mkdir -p .github/workflows
cp examples/ci-migration-check/workflow.yml .github/workflows/migration-check.yml
```

> [!NOTE]
> GitHub Actions only triggers workflows placed inside `.github/workflows/`.
> `workflow.yml` lives under `examples/ci-migration-check/` as a template. If
> you test it in a fork before opening a pull request against Argon, copy it to
> `.github/workflows/` temporarily to confirm a green run, then remove that
> temporary workflow file before committing your PR.

## Point it at your own seed data

Replace the **Seed baseline data and import into Argon** step in
[workflow.yml](workflow.yml) using one of these approaches:

### Option A: Seed from your own fixture script

Run your seed script against `mongodb://localhost:27017/app_seed?replicaSet=rs0`
before importing:

```bash
node scripts/seed.js "mongodb://localhost:27017/app_seed?replicaSet=rs0"
argon import database \
  --uri "$MONGODB_URI" \
  --database app_seed \
  --project "$ARGON_PROJECT" \
  --source-quiesced \
  --yes
```

### Option B: Restore a `mongodump` archive

Restore a sanitized fixture archive into `app_seed`, then import it:

```bash
docker exec -i ci-mongo mongorestore \
  --archive \
  --gzip \
  --nsFrom='prod.*' \
  --nsTo='app_seed.*' < fixtures/seed.archive.gz
argon import database \
  --uri "$MONGODB_URI" \
  --database app_seed \
  --project "$ARGON_PROJECT" \
  --source-quiesced \
  --yes
```

### Option C: Import from an external staging database

Store the source connection string in a GitHub Actions secret (for example
`ARGON_SOURCE_URI`) and import directly without seeding locally:

```bash
argon import database \
  --uri "$ARGON_SOURCE_URI" \
  --database your_database \
  --project "$ARGON_PROJECT" \
  --online \
  --yes
```

Two rules to keep in mind for `argon import database`:

- Pass `--yes` in CI: non-interactive runs without a TTY fail otherwise.
- The source database must contain at least one non-system collection.

## Use your own migration script and diff checks

In the **Run migration in watched sandbox and verify diff** step, replace the
`mongosh` migration block with your own migration tool pointed at
`$SANDBOX_URI`:

```bash
DATABASE_URL="$SANDBOX_URI" npm run migrate
# or: python3 scripts/migrate.py --uri "$SANDBOX_URI"
```

Then update the `jq` assertion against `diff.json` produced by
`argon diff -p "$ARGON_PROJECT" -b "$SANDBOX_NAME" -o json`:

- Empty `changes` and `conflicts` arrays in `argon diff -o json` serialize as
  `null`, so guard expressions with `(.plan.changes // [])` and
  `(.plan.conflicts // [])`.
- Assert **complete `before` / `document` objects** (using `jq` object
  equality `==`, which is key-order-independent) rather than partial field
  checks, so unexpected field mutations or extra/missing fields fail the job.
- Each item in `.plan.changes[]` has `collection`, `document_id`, and
  `document_key` plus operation-specific fields:
  - **Insert:** `before` is omitted (`has("before") | not`), `delete` is omitted
    (`false`), and `document` holds the new document.
  - **Update / replace:** both `before` and `document` are objects, and
    `delete` is omitted (`false`).
  - **Delete:** `delete` is `true`, `before` holds the prior document, and
    `document` is omitted (`has("document") | not`).
- Ordinary non-empty string `_id` values stay as they are in `document_id`, and
  `ObjectID` values are formatted as 24-character hex. Every other `_id` (such
  as numeric or compound IDs, an empty string, or strings that look like a
  24-character `ObjectID` hex or start with `{` or `~argon:bson:`) becomes
  `~argon:bson:<base64url>`. Match `.document_key` (or the complete
  `.document` / `.before` objects) directly for those cases.

## Optional: Install via npm (`argonctl`)

[workflow.yml](workflow.yml) downloads the standalone Linux binary directly from
GitHub Releases so the job does not need Node.js. If your migration already uses
Node.js 24 LTS (with npm 11.16 or newer), you can install the pinned npm package
instead:

```yaml
- uses: actions/setup-node@949feb2413d6458794dcd2491c4babbbce0c15c1 # v7.1.0
  with:
    node-version: "24"
- name: Install Argon CLI
  run: |
    npm install -g "argonctl@${ARGON_VERSION}" --allow-scripts=argonctl
    argon --version
    argon doctor
```
