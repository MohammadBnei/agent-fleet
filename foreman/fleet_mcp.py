#!/usr/bin/env python3
"""The foreman's `fleet` MCP server (docs/adr/0089 §2): stdio JSON-RPC, local to the foreman pod.

It calls core's AgentService on :9091 as the client `foreman` (Connect JSON). Workers are single-shot
`dev` role runs on a fleet repo, so the path is Invoke + WaitForResult; a follow-up is a new Invoke. The client file sets
answers: none, so core refuses gate answers anyway; none are offered here either.

No dependencies beyond the standard library. `--selftest` checks the protocol offline (run at image build).
"""
import json
import os
import sys
import urllib.error
import urllib.request
import uuid

CORE = os.environ.get("FLEET_CORE", "http://agent-fleet-core.agent-fleet.svc.cluster.local:9091")
TOKEN_FILE = os.environ.get("FLEET_CLIENT_TOKEN_FILE", "/run/secrets/foreman/FLEET_CLIENT_TOKEN")


# A transport failure, distinct from a run's own `error` Status (a finished, failed run is not a tool error).
RPC_ERROR = "_rpc_error"
# Who the current wake is for, set by entrypoint.sh (FOREMAN_WAKE_ACTOR, docs/adr/0091 step 5b). Never a tool argument:
# the model cannot pick it. Empty: Invoke sends no actor and core runs it AB (step 5c).
WAKE_ACTOR = os.environ.get("FOREMAN_WAKE_ACTOR", "")
# Core refuses WaitForResult above 60 s (core/internal/agentsvc/invoke.go).
MAX_WAIT = 60


def wait_seconds(a):
    return max(0, min(int(a.get("wait_seconds", MAX_WAIT)), MAX_WAIT))


def rpc(method, body, timeout=30):
    with open(TOKEN_FILE) as f:
        token = f.read().strip()
    req = urllib.request.Request(
        f"{CORE}/agentfleet.v1.AgentService/{method}",
        data=json.dumps(body).encode(),
        method="POST",
        headers={"Content-Type": "application/json", "Authorization": f"Bearer {token}"},
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        return {RPC_ERROR: e.code, "body": e.read().decode()[:2000]}
    except urllib.error.URLError as e:
        return {RPC_ERROR: "unreachable", "body": str(e.reason)}


def obj(required, **props):
    return {"type": "object", "required": required, "properties": props}


S, I = {"type": "string"}, {"type": "integer"}

# What list_roles returns. Fixed: the roles are core's presets (core/internal/roles), not a list core serves.
ROLES = {
    "dev": "Builds a change on any fleet repo: works on a feature branch and opens a PR; merges it only when the required checks are green and a fresh review approves it. invoke runs this role.",
    "reviewer": "Reads a PR and posts the verdict. The owner's review path starts it, not this foreman; invoke does not offer it.",
}

# `run` is core's thread id, passed through unchanged. This set only remembers the runs invoked since the bridge
# started, to name them when core says a run is unknown; core stays the judge, so a run from before a bridge restart
# still works.
RUNS = set()


class BadRun(Exception):
    pass


def thread(a):
    run = a.get("run")
    if not isinstance(run, str) or not run:
        raise BadRun(f"missing field `run`: pass the `run` value that invoke returned. Runs since this bridge started: {sorted(RUNS)}")
    return run


def invoke(a):
    # Role dev, the repo from the args, no model (the preset's default), no definition (docs/adr/0091 step 6c).
    body = {"role": "dev", "repo": a["repo"], "input": a["input"], "title": a.get("title", ""),
            "idempotencyKey": a.get("idempotency_key") or uuid.uuid4().hex}
    if WAKE_ACTOR:
        body["actor"] = WAKE_ACTOR
    out = rpc("Invoke", body)
    tid = out.get("threadId")
    if RPC_ERROR in out or not tid:
        return out
    RUNS.add(tid)
    return {"run": tid, "next": f"call wait_for_result(run={tid!r})"}


def follow(method, build, timeout=lambda a: 30):
    def call(a):
        out = rpc(method, build(a, thread(a)), timeout=timeout(a))
        if out.get(RPC_ERROR) == 404:
            # A normal result, not a tool error: Hermes pauses a client after repeated errors.
            return {"ok": False, "reason": f"unknown run {a['run']!r}: use the run value invoke returned",
                    "known_runs": sorted(RUNS)}
        return out
    return call


TOOLS = {
    "list_roles": (
        "Describe the roles a run can have. Fixed text, no call to core.",
        obj([]),
        lambda a: ROLES,
    ),
    "invoke": (
        "Start a single-shot `dev` run on `repo` (any fleet repo, by name) and return its `run` handle; every other tool takes that same `run`. input "
        "is the whole task; for a follow-up, invoke again with the earlier result folded into input. Pass the same "
        "idempotency_key when retrying a call that timed out, so no duplicate run starts.",
        obj(["repo", "input"], repo=S, input=S, title=S, idempotency_key=S),
        invoke,
    ),
    "wait_for_result": (
        f"Wait up to wait_seconds (max {MAX_WAIT}) for the result of `run` (the value invoke returned). state tells "
        "whether it finished, parked on the owner's decision, or is still running; call again to keep waiting.",
        obj(["run"], run=S, wait_seconds=I),
        follow("WaitForResult", lambda a, t: {"threadId": t, "waitSeconds": wait_seconds(a)},
               lambda a: wait_seconds(a) + 30),
    ),
    "transcript": (
        "Read the transcript of `run` (the value invoke returned) from since_seq.",
        obj(["run"], run=S, since_seq=I),
        follow("GetTranscript", lambda a, t: {"threadId": t, "sinceSeq": a.get("since_seq", 0), "limit": 50}),
    ),
    "status": (
        "The status of `run` (the value invoke returned).",
        obj(["run"], run=S),
        follow("GetStatus", lambda a, t: {"threadId": t}),
    ),
}


def handle(m):
    i, meth = m.get("id"), m.get("method")
    if meth == "initialize":
        return i, {"protocolVersion": m.get("params", {}).get("protocolVersion", "2025-06-18"),
                   "capabilities": {"tools": {}}, "serverInfo": {"name": "fleet", "version": "1"}}
    if meth == "tools/list":
        return i, {"tools": [{"name": n, "description": d, "inputSchema": s} for n, (d, s, _) in TOOLS.items()]}
    if meth == "tools/call":
        p = m.get("params", {})
        tool = TOOLS.get(p.get("name"))
        if tool is None:
            return i, {"isError": True, "content": [{"type": "text", "text": f"unknown tool {p.get('name')!r}"}]}
        try:
            out = tool[2](p.get("arguments") or {})
        except BadRun as e:
            return i, {"isError": True, "content": [{"type": "text", "text": str(e)}]}
        except (KeyError, ValueError, OSError) as e:
            return i, {"isError": True, "content": [{"type": "text", "text": f"{type(e).__name__}: {e}"}]}
        return i, {"isError": RPC_ERROR in out, "content": [{"type": "text", "text": json.dumps(out)[:20000]}]}
    return i, {}


def selftest():
    _, r = handle({"id": 1, "method": "initialize", "params": {"protocolVersion": "x"}})
    assert r["serverInfo"]["name"] == "fleet" and r["protocolVersion"] == "x"
    _, r = handle({"id": 2, "method": "tools/list"})
    names = {t["name"] for t in r["tools"]}
    assert names == {"list_roles", "invoke", "wait_for_result", "transcript", "status"}, names
    assert not names & {"open", "post", "respond", "answer", "approve"}  # no gate answers, ADR-0089 §2
    _, r = handle({"id": 3, "method": "tools/call", "params": {"name": "nope"}})
    assert r["isError"]
    _, r = handle({"id": 4, "method": "tools/call", "params": {"name": "invoke", "arguments": {}}})
    assert r["isError"] and "KeyError" in r["content"][0]["text"]
    # ids: one handle name everywhere; `run` reaches core as threadId; a 404 is a result naming the known runs
    for n in ("wait_for_result", "transcript", "status"):
        assert TOOLS[n][1]["required"] == ["run"], n
    global rpc, WAKE_ACTOR
    real, seen = rpc, []

    def stub(m, b, timeout=30):
        seen.append((m, b))
        if m == "Invoke":
            return {"threadId": "T1"}
        return {} if b["threadId"] in ("T1", "OLD") else {RPC_ERROR: 404, "body": "no such thread"}

    def call(name, args):
        _, r = handle({"id": 9, "method": "tools/call", "params": {"name": name, "arguments": args}})
        return r, None if r["isError"] else json.loads(r["content"][0]["text"])

    rpc = stub
    try:
        r, _ = call("invoke", {"repo": "r", "input": "i"})
        assert json.loads(r["content"][0]["text"])["run"] == "T1" and not r["isError"]
        assert "actor" not in seen[-1][1], seen[-1]  # env unset: no actor key
        b = seen[-1][1]
        assert b["role"] == "dev" and b["repo"] == "r" and "definition" not in b and "model" not in b, b
        assert "actor" not in TOOLS["invoke"][1]["properties"]  # the model never names the actor
        call("invoke", {"repo": "r", "input": "i", "role": "foreman", "definition": "x"})
        assert seen[-1][1]["role"] == "dev" and "definition" not in seen[-1][1], seen[-1]  # model-supplied role/definition ignored
        call("invoke", {"repo": "r", "input": "i", "actor": "mallory"})
        assert "actor" not in seen[-1][1]  # a model-supplied actor is ignored
        WAKE_ACTOR = "owner"
        try:
            call("invoke", {"repo": "r", "input": "i", "actor": "mallory"})
            assert seen[-1][1]["actor"] == "owner", seen[-1]
        finally:
            WAKE_ACTOR = ""
        for name, method in (("wait_for_result", "WaitForResult"), ("transcript", "GetTranscript"), ("status", "GetStatus")):
            seen.clear()
            r, _ = call(name, {"run": "OLD"})  # from before a bridge restart: still passed to core
            assert not r["isError"] and seen[0][0] == method and seen[0][1]["threadId"] == "OLD", (name, seen)
        r, out = call("status", {"run": "T9"})
        assert not r["isError"] and out["ok"] is False and out["known_runs"] == ["T1"] and "T9" in out["reason"], out
        r, _ = call("status", {"thread_id": "T1"})  # missing `run` is a local error
        assert r["isError"] and "T1" in r["content"][0]["text"]
    finally:
        rpc = real
    assert wait_seconds({"wait_seconds": 300}) == 60 and wait_seconds({"wait_seconds": -5}) == 0
    print("fleet_mcp selftest ok")


def main():
    if sys.argv[1:] == ["--selftest"]:
        return selftest()
    for line in sys.stdin:
        if not line.strip():
            continue
        try:
            m = json.loads(line)
        except json.JSONDecodeError:
            continue  # not a JSON-RPC message; nothing to answer
        i, result = handle(m)
        if i is not None:
            sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": i, "result": result}) + "\n")
            sys.stdout.flush()


if __name__ == "__main__":
    main()
