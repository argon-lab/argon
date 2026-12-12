#!/usr/bin/env bash
# Prerequisites: argon, mongosh, jq, and the disposable one-node replica set
# from CONTRIBUTING.md. From the repository root:
#   MONGODB_URI='mongodb://localhost:27017/?replicaSet=rs0' bash examples/sandbox-ttl/demo.sh
# This discards the sandbox immediately. The fresh source database and
# Argon project (including the checkout of main) remain on the replica set.
set -euo pipefail
: "${MONGODB_URI:?Set MONGODB_URI to a disposable MongoDB replica set}"

work=$(mktemp -d)
project="ttl-demo-${work##*.}"
sandbox=
watch_pid=
cleanup() {
    if [[ -n "$watch_pid" ]]; then
        kill -TERM "$watch_pid" 2>/dev/null || true
        wait "$watch_pid" || true
    fi
    if [[ -n "$sandbox" ]]; then
        argon sandbox discard -p "$project" -b "$sandbox" >/dev/null ||
            printf 'Could not confirm cleanup of %s in %s.\n' "$sandbox" "$project" >&2
    fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mongosh "$MONGODB_URI" --quiet --norc --eval "
    db.getSiblingDB('$project').orders.insertOne({ _id: 'demo-order', status: 'pending' });
"
argon import database --uri "$MONGODB_URI" --database "$project" -p "$project" --source-quiesced --yes

sandbox=ship-order
# Watched creation emits JSON only after capture is ready, then stays running.
argon sandbox create -p "$project" --name "$sandbox" --ttl 15m --watch -o json >"$work/sandbox.json" &
watch_pid=$!
ready=false
for ((attempt = 0; attempt < 90; attempt++)); do
    if jq -e '.connection_string and .expires_at' "$work/sandbox.json" >/dev/null 2>&1; then
        ready=true
        break
    fi
    if ! kill -0 "$watch_pid" 2>/dev/null; then
        wait "$watch_pid" || true
        watch_pid=
        echo 'Argon exited before sandbox capture was ready.' >&2
        exit 1
    fi
    sleep 0.5
done
if [[ "$ready" != true ]]; then
    echo 'Timed out waiting for sandbox capture to be ready.' >&2
    exit 1
fi
jq -er '"Sandbox expires at \(.expires_at | select(type == "string" and length > 0))"' "$work/sandbox.json"
sandbox_uri=$(jq -er '.connection_string | select(type == "string" and length > 0)' "$work/sandbox.json")

mongosh "$sandbox_uri" --quiet --norc --eval "
    if (db.orders.updateOne({ _id: 'demo-order' }, { \$set: { status: 'shipped' } }).modifiedCount !== 1) quit(1);
"
# Stop capture cleanly before reviewing the recorded write.
kill -TERM "$watch_pid"
wait "$watch_pid"
watch_pid=
diff=$(argon diff -p "$project" -b "$sandbox" -o json)
jq -e '
    .plan
    | select((.conflicts // [] | length) == 0 and (.changes | length) == 1)
    | .changes[0]
    | select(.collection == "orders" and .document_id == "demo-order"
        and .before.status == "pending" and .document.status == "shipped")
' <<<"$diff"

argon sandbox discard -p "$project" -b "$sandbox"
sandbox=
main_uri=$(argon checkout -p "$project" -b main -o json | jq -er '.connection_string')
mongosh "$main_uri" --quiet --norc --eval "
    if (db.orders.findOne({ _id: 'demo-order' })?.status !== 'pending') quit(1);
"
printf 'Verified that main still has the pending order in %s.\n' "$project"
