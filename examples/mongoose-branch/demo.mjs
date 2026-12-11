// Prerequisites: Node.js 24, argon on PATH, and the disposable one-node MongoDB
// replica set from CONTRIBUTING.md. Run from the repository root:
//   npm install --prefix examples/mongoose-branch --no-save --package-lock=false mongoose@8
//   MONGODB_URI='mongodb://localhost:27017/?replicaSet=rs0' node examples/mongoose-branch/demo.mjs
// Each run creates a fresh source database and Argon project on that replica set.
// The project and source database are left in place after the demo finishes.

import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import mongoose from "mongoose";

const uri = process.env.MONGODB_URI;
assert(uri, "Set MONGODB_URI to the disposable MongoDB replica set");
const project = `mongoose-demo-${randomUUID().slice(0, 8)}`;
const branch = "ship-order";
const schema = new mongoose.Schema({ _id: String, status: String }, { versionKey: false });

function argon(...args) {
  return JSON.parse(execFileSync("argon", [...args, "-o", "json"], { encoding: "utf8" }));
}

async function orders(connectionString, operation, dbName) {
  const connection = mongoose.createConnection(connectionString, { dbName });
  try {
    await connection.asPromise();
    return await operation(connection.model("Order", schema));
  } finally {
    await connection.close();
  }
}

await orders(uri, Order => Order.create({ _id: "demo-order", status: "pending" }), project);
argon("import", "database", "--uri", uri, "--database", project, "-p", project, "--source-quiesced", "--yes");
argon("branches", "create", branch, "-p", project);

const onBranch = ["-p", project, "-b", branch];
const checkout = argon("checkout", ...onBranch);
await orders(checkout.connection_string, async Order => {
  const result = await Order.updateOne({ _id: "demo-order" }, { status: "shipped" });
  assert.equal(result.modifiedCount, 1);
});

// Diff drains completed driver writes, then reports what a merge would change.
const { plan: diff } = argon("diff", ...onBranch);
const { plan } = argon("merge", "preview", ...onBranch);
for (const candidate of [diff, plan]) {
  assert.deepEqual(candidate.conflicts ?? [], []);
  assert.equal(candidate.changes?.length, 1);
  const { collection, before, document } = candidate.changes[0];
  assert.equal(collection, "orders");
  assert.deepEqual(before, { _id: "demo-order", status: "pending" });
  assert.deepEqual(document, { _id: "demo-order", status: "shipped" });
}
console.log("Reviewed change:", diff.changes[0]);
argon("merge", "apply", plan.id);

const main = argon("checkout", "-p", project, "-b", "main");
await orders(main.connection_string, async Order => {
  assert.equal((await Order.findById("demo-order"))?.status, "shipped");
});
console.log(`Verified shipped order on main in ${project}`);
