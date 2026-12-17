#!/usr/bin/env python3
"""Run agent-written code in a Floo sandbox against an Argon MongoDB sandbox.

The host creates an Argon sandbox, gives a Floo sandbox a MongoDB user that
can only reach that Argon sandbox, runs agent.py there, and prints the diff.
By default it then discards the Argon sandbox and the main branch stays
unchanged. With --apply it merges the diff into the main branch without
asking (a scripted merge). See README.md for the setup this expects: unlike
the boxd example, the Floo sandbox is remote, so MongoDB must be reachable
from it at a public host name.

  python3 examples/floo-sandbox/host.py --mongo-host mongo.example.com:27017
  python3 examples/floo-sandbox/host.py --mongo-host mongo.example.com:27017 --apply
"""

import argparse
import ipaddress
import json
import os
import secrets
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path
from typing import Any, Callable

import floo_sandbox
from pymongo import MongoClient

HERE = Path(__file__).resolve().parent
AGENT_PATH = "/tmp/agent.py"

Api = Callable[..., Any]


def argon_api(base_url: str) -> Api:
    """Return a function that calls Argon's REST control plane."""

    def api(method: str, path: str, body: Any = None) -> Any:
        headers = {"Content-Type": "application/json"}
        if os.environ.get("ARGON_API_TOKEN"):
            headers["Authorization"] = "Bearer " + os.environ["ARGON_API_TOKEN"]
        request = urllib.request.Request(
            base_url.rstrip("/") + "/api/v1" + path,
            data=json.dumps(body).encode() if body is not None else None,
            headers=headers,
            method=method,
        )
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                return json.load(response)
        except urllib.error.HTTPError as error:
            raise RuntimeError(f"{method} {path}: {error.read().decode()}") from error

    return api


def database_of(connection_string: str) -> str:
    """Return the database a MongoDB connection string names."""
    path = urllib.parse.urlsplit(connection_string).path.lstrip("/")
    if not path:
        raise RuntimeError("Argon returned a connection string without a database")
    return urllib.parse.unquote(path)


def egress_allowlist(mongo_host: str) -> dict[str, list[str]]:
    """Return the Floo outbound allowlist that reaches only the MongoDB host.

    A host name goes in the domain allowlist and an IP address in the CIDR
    allowlist, so the agent's code can open connections to MongoDB and to
    nothing else on the internet.
    """
    hostname = mongo_host.rsplit(":", 1)[0].strip("[]")
    if hostname in ("localhost",) or hostname.endswith(".local"):
        raise SystemExit(
            "--mongo-host must be reachable from the Floo sandbox, "
            "so it cannot be localhost or a .local name"
        )
    try:
        address = ipaddress.ip_address(hostname)
    except ValueError:
        return {"outbound_domain_allowlist": [hostname]}
    if address.is_private or address.is_loopback:
        raise SystemExit(
            "--mongo-host must be a public address the Floo sandbox can reach"
        )
    return {"outbound_cidr_allowlist": [f"{address}/{address.max_prefixlen}"]}


def run_agent(sandbox: Any, sandbox_uri: str, main_db: str) -> str:
    """Run agent.py with the sandbox connection string in its environment.

    The connection string travels in the exec call's env, so it is not part
    of any command line and is not written to the sandbox's disk.
    """
    process = sandbox.exec(
        "python3",
        AGENT_PATH,
        env={"ARGON_SANDBOX_URI": sandbox_uri, "ARGON_MAIN_DB": main_db},
        timeout=120,
    )
    stdout = process.stdout.read()
    stderr = process.stderr.read()
    if process.wait() != 0:
        raise RuntimeError(f"agent.py exited {process.returncode}:\n{stdout}{stderr}")
    return stdout


def review(api: Api, prefix: str, main: Any, apply: bool) -> tuple[int, str]:
    """Print the agent's diff, then discard the sandbox, or merge it when apply is set.

    Without apply the main branch stays as the agent found it. With apply this
    is a scripted merge: it previews a merge plan and applies it without asking.
    """
    diff = api("GET", prefix + "/branches/agent/diff")
    changes = diff.get("changes") or []
    for change in changes:
        print("change:", json.dumps(change, default=str))
    assert main.tickets.find_one({"_id": "T-1"})["status"] == "open"
    if not apply:
        api("DELETE", prefix + "/sandboxes/agent")
        assert main.tickets.find_one({"_id": "T-1"})["status"] == "open"
        assert main.triage_notes.find_one({"_id": "triage-1"}) is None
        print("discarded the sandbox; run again with --apply to merge")
        return len(changes), "discarded"
    if not changes:
        # Nothing to merge; just discard the sandbox without merging.
        api("DELETE", prefix + "/sandboxes/agent")
        print("no changes to merge; discarded the sandbox")
        return 0, "discarded"
    plan = api("POST", prefix + "/branches/agent/merge-preview", {})
    if plan["conflicts"]:
        raise RuntimeError(
            f"merge plan {plan['id']} has conflicts: {plan['conflicts']}"
        )
    print("applying merge plan", plan["id"])
    api("POST", "/merge-plans/" + plan["id"] + "/apply", {})
    api("DELETE", prefix + "/sandboxes/agent")
    assert main.tickets.find_one({"_id": "T-1"})["status"] == "closed"
    assert main.triage_notes.find_one({"_id": "triage-1"})["escalated"] == 1
    return len(changes), "merged"


def run(args: argparse.Namespace) -> None:
    """Create the sandboxes, run the agent, print the diff, then discard or apply."""
    # The floo-sandbox SDK reads FLOO_API_KEY; accept FLOO_KEY as an alias.
    if not os.environ.get("FLOO_API_KEY") and os.environ.get("FLOO_KEY"):
        os.environ["FLOO_API_KEY"] = os.environ["FLOO_KEY"]
    if not os.environ.get("FLOO_API_KEY"):
        raise SystemExit("set FLOO_API_KEY to a Floo API key")
    if not os.environ.get("MONGODB_URI"):
        raise SystemExit("set MONGODB_URI to the deployment Argon uses")
    allowlist = egress_allowlist(args.mongo_host)
    api = argon_api(args.api)
    run_id = uuid.uuid4().hex[:8]

    # 1. The host creates a project with some data and an Argon sandbox from it.
    project = "floo-triage-" + run_id
    api("POST", "/projects", {"name": project})
    prefix = "/projects/" + project
    main_uri = api("POST", prefix + "/branches/main/checkout", {"actor": "seed"})[
        "connection_string"
    ]
    with MongoClient(main_uri) as client:
        main = client.get_default_database()
        main.tickets.insert_many(
            [
                {
                    "_id": "T-1",
                    "status": "open",
                    "priority": "low",
                    "resolution": "duplicate",
                },
                {"_id": "T-2", "status": "open", "priority": "high"},
                {"_id": "T-3", "status": "open", "priority": "low"},
            ]
        )
    sandbox = api(
        "POST",
        prefix + "/sandboxes",
        {"name": "agent", "actor": "agent:floo", "ttl_minutes": 60},
    )
    sandbox_db = database_of(sandbox["connection_string"])

    user, password = "argon-agent-" + run_id, secrets.token_urlsafe(24)
    # directConnection: the replica set member may be named for the host's
    # network, which the sandbox can't reach, so the driver must not follow
    # the member list.
    options = "authSource=admin&directConnection=true"
    if args.mongo_tls:
        options += "&tls=true"
    agent_uri = "mongodb://{}:{}@{}/{}?{}".format(
        urllib.parse.quote_plus(user),
        urllib.parse.quote_plus(password),
        args.mongo_host,
        sandbox_db,
        options,
    )
    admin = MongoClient(os.environ["MONGODB_URI"])
    user_created = False
    floo_sandbox_handle = None
    try:
        # 2. A MongoDB user that can read and write the sandbox database and nothing else.
        admin.admin.command(
            "createUser",
            user,
            pwd=password,
            roles=[{"role": "readWrite", "db": sandbox_db}],
        )
        user_created = True

        # 3. A Floo sandbox whose outbound network reaches only MongoDB.
        # PyMongo is baked into the image, so the sandbox needs no package
        # registry access while it holds a credential.
        app = floo_sandbox.App.lookup("argon-floo-sandbox", create_if_missing=True)
        floo_sandbox_handle = floo_sandbox.Sandbox.create(
            app=app,
            image=floo_sandbox.Image.debian_slim().pip_install("pymongo"),
            timeout=600,
            **allowlist,
        )
        print(f"Floo sandbox {floo_sandbox_handle.object_id}")
        floo_sandbox_handle.filesystem.write_text(
            (HERE / "agent.py").read_text(), AGENT_PATH
        )

        # 4. The agent's code runs with the restricted connection string.
        output = run_agent(floo_sandbox_handle, agent_uri, database_of(main_uri))
        print("agent:", output.strip())
    finally:
        # 5. Terminate the sandbox and drop the user, also when the agent failed.
        try:
            if floo_sandbox_handle is not None and not args.keep_sandbox:
                floo_sandbox_handle.terminate()
        finally:
            try:
                if user_created:
                    admin.admin.command("dropUser", user)
            finally:
                admin.close()

    # 6. The host prints the diff, then discards the sandbox, or merges it with --apply.
    with MongoClient(main_uri) as client:
        changes, outcome = review(
            api, prefix, client.get_default_database(), args.apply
        )
    print(
        json.dumps(
            {
                "project": project,
                "changes": changes,
                "outcome": outcome,
                "sandbox": floo_sandbox_handle.object_id
                if floo_sandbox_handle is not None
                else None,
                "sandbox_kept": args.keep_sandbox,
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument("--api", default="http://127.0.0.1:1818", help="Argon REST API")
    parser.add_argument(
        "--mongo-host",
        required=True,
        help="public MongoDB host:port as the Floo sandbox reaches it",
    )
    parser.add_argument(
        "--mongo-tls",
        action="store_true",
        help="connect to MongoDB over TLS (recommended for a public host)",
    )
    parser.add_argument(
        "--apply",
        action="store_true",
        help="merge the agent's changes into the main branch instead of discarding them",
    )
    parser.add_argument(
        "--keep-sandbox",
        action="store_true",
        help="keep the Floo sandbox after the run (it still ends at its timeout)",
    )
    run(parser.parse_args())
