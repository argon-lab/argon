# A Floo code sandbox and an Argon data sandbox together

Agent-written code runs in a [Floo](https://getfloo.com/) sandbox and
writes to an Argon MongoDB sandbox. The host then prints the diff and discards
the Argon sandbox, so you can review the changes before anything reaches the
main branch. A second run with `--apply` merges them as a scripted merge. No
LLM account is needed: `agent.py` stands in for the code an agent would write.

This is the Floo counterpart of [the boxd example](../boxd-sandbox/). The
difference is where the code runs: a Floo sandbox is remote, so it cannot
join a private network with your MongoDB host the way an isolated boxd
machine can. MongoDB has to be reachable from the sandbox at a public host
name, and the sandbox's outbound allowlist is what keeps the agent's code
from reaching anything else.

```
host (your machine)                              Floo sandbox (isolated)
  argon console, host.py                    ──▶   agent.py
  1. Argon sandbox + restricted user              2. writes through PyMongo
  3. diff, then discard (or --apply)          ◀── egress: MongoDB host only
```

`host.py` does this:

1. Creates an Argon project with three tickets and an Argon sandbox from it.
2. Creates a MongoDB user with `readWrite` on the sandbox's database only.
3. Creates a Floo sandbox from a Debian image with PyMongo baked in, with an
   outbound allowlist naming only the MongoDB host (a domain allowlist for a
   host name, a CIDR allowlist for an IP address).
4. Uploads `agent.py` and runs it with the restricted connection string in
   its environment. The agent closes one ticket, escalates another, creates a
   `triage_notes` collection, and checks that it cannot read the main branch.
5. Terminates the Floo sandbox and drops the MongoDB user.
6. Prints the diff, then discards the Argon sandbox. The main branch stays
   unchanged. With `--apply` it previews a merge plan and applies it to the
   main branch without asking. That is a scripted merge: run it only after
   you reviewed the diff of a default run.

## How the sandbox reaches MongoDB

The Floo sandbox runs outside your network, so `--mongo-host` must be a
public `host:port` that reaches the MongoDB deployment Argon uses, and your
MongoDB firewall or cloud access list must accept connections from the
sandbox. `host.py` refuses `localhost`, `.local` names, and private IP
addresses, since the sandbox could never reach them. A MongoDB that only
listens on your laptop will not work here; use the
[boxd example](../boxd-sandbox/) for that setup, or put MongoDB somewhere
public first.

Because the connection crosses the public internet, run MongoDB with
authentication (the example creates its own restricted user, but the
deployment itself must require auth) and pass `--mongo-tls` when the
deployment serves TLS, so the restricted credential is not sent in clear
text.

PyMongo is installed into the sandbox image before the sandbox starts, so
the sandbox never needs PyPI access. Its outbound allowlist names only the
MongoDB host, so the agent's code can open connections to MongoDB and to
nothing else on the internet. Floo enforces the allowlist outside the
sandbox, so code running inside cannot widen it.

## Credentials

A sandbox connection string from Argon carries the engine's MongoDB
credentials. It is a deployment credential, not a security boundary between
mutually untrusted agents. So the agent never gets it. `host.py` creates a user
for each run with `readWrite` on that sandbox's database only and drops it when
the run ends, also when the agent fails. The user's connection string goes to
the one `exec` call that runs `agent.py`, in that call's environment as
`ARGON_SANDBOX_URI`. It is not part of a command line, and it is not written
to the sandbox's disk or to this repository.

`readWrite` still lets the agent drop or rename collections in its own sandbox,
which Argon reports as degraded capture. See
[operations](../../docs/OPERATIONS.md#exposure-and-credentials).

`FLOO_API_KEY` and `MONGODB_URI` stay on the host. The
[`floo-sandbox`](https://pypi.org/project/floo-sandbox/) SDK reads
`FLOO_API_KEY` (a key for one org acts in it; for a person's key, also set
`FLOO_ORG_ID`). `host.py` also accepts `FLOO_KEY` as an alias.

## Run it

You need a Floo account and API key, Argon 2.3.1 or newer running against a
MongoDB deployment the Floo sandbox can reach, and Python 3.10 or newer on
the host. From 2.3.1, the collection the agent creates is captured exactly
without `argon collections prepare`.

Floo charges your account for the sandbox this example creates. It is
terminated at the end of the run and ends at its 600-second timeout even
with `--keep-sandbox`.

Start Argon against your MongoDB deployment and its console, then run the
example:

```bash
export MONGODB_URI="mongodb://argon:<password>@mongo.example.com:27017/?replicaSet=rs0&authSource=admin"
argon doctor
argon console --no-browser > ~/argon-console.log 2>&1 &

git clone https://github.com/argon-lab/argon.git && cd argon
python3 -m venv ~/argon-example && ~/argon-example/bin/pip install floo-sandbox pymongo
read -rs FLOO_API_KEY && export FLOO_API_KEY   # paste your Floo API key
~/argon-example/bin/python examples/floo-sandbox/host.py --mongo-host mongo.example.com:27017 --mongo-tls
```

It prints the Floo sandbox id, the agent's output and the three changes it
made, then discards the Argon sandbox. The main branch is unchanged. When you
have reviewed the diff and want the changes in the main branch, run the
scripted merge:

```bash
~/argon-example/bin/python examples/floo-sandbox/host.py --mongo-host mongo.example.com:27017 --mongo-tls --apply
```

Each run starts a new project, Floo sandbox and Argon sandbox, so `--apply`
merges the diff of its own run. The agent's code is deterministic, so that
diff has the same three changes. With a real agent two runs can differ, and
`--apply` merges whatever its own run produced.

When you replace `agent.py` with code of your own, replace the checks at the
end of `review()` in `host.py` with it. After the merge they expect what the
stock agent does, ticket `T-1` closed and the note `triage-1`, and a run with
`--apply` stops on them after it has merged other changes.

## Clean up

The run terminates its Floo sandbox and drops its MongoDB user itself, also
when the agent fails. With `--keep-sandbox` the sandbox stays until its
timeout; terminate it from your Floo account if you do not want to wait. The
Argon project each run creates (`floo-triage-<run>`) stays behind for you to
inspect; delete it through the console or API when you are done.
