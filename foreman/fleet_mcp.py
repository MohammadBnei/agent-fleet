#!/usr/bin/env python3
"""The foreman's `fleet` MCP server (docs/adr/0089 §2): stdio JSON-RPC, local to the foreman pod.

It calls core's AgentService on :9091 as the client `foreman` (Connect JSON). Workers are single-shot
definitions, so the path is Invoke + WaitForResult; a follow-up is a new Invoke. The client file sets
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

TOOLS = {
    "list_definitions": (
        "List the worker definitions this foreman may invoke.",
        obj([]),
        lambda a: rpc("ListDefinitions", {}),
    ),
    "invoke": (
        "Start a single-shot worker run. input is the whole task; for a follow-up, invoke again with the earlier "
        "result folded into input. Pass the same idempotency_key when retrying a call that timed out, so no "
        "duplicate run starts. Returns thread_id.",
        obj(["definition", "input"], definition=S, input=S, title=S, idempotency_key=S),
        lambda a: rpc("Invoke", {"definition": a["definition"], "input": a["input"], "title": a.get("title", ""),
                                 "idempotencyKey": a.get("idempotency_key") or uuid.uuid4().hex}),
    ),
    "wait_for_result": (
        f"Wait up to wait_seconds (max {MAX_WAIT}) for a run's result. state tells whether it finished, parked on "
        "the owner's decision, or is still running; call again to keep waiting.",
        obj(["thread_id"], thread_id=S, wait_seconds=I),
        lambda a: rpc("WaitForResult", {"threadId": a["thread_id"], "waitSeconds": wait_seconds(a)},
                      timeout=wait_seconds(a) + 30),
    ),
    "transcript": (
        "Read a run's transcript from since_seq.",
        obj(["thread_id"], thread_id=S, since_seq=I),
        lambda a: rpc("GetTranscript", {"threadId": a["thread_id"], "sinceSeq": a.get("since_seq", 0), "limit": 50}),
    ),
    "status": (
        "A run's status.",
        obj(["thread_id"], thread_id=S),
        lambda a: rpc("GetStatus", {"threadId": a["thread_id"]}),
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
        except (KeyError, ValueError, OSError) as e:
            return i, {"isError": True, "content": [{"type": "text", "text": f"{type(e).__name__}: {e}"}]}
        return i, {"isError": RPC_ERROR in out, "content": [{"type": "text", "text": json.dumps(out)[:20000]}]}
    return i, {}


def selftest():
    _, r = handle({"id": 1, "method": "initialize", "params": {"protocolVersion": "x"}})
    assert r["serverInfo"]["name"] == "fleet" and r["protocolVersion"] == "x"
    _, r = handle({"id": 2, "method": "tools/list"})
    names = {t["name"] for t in r["tools"]}
    assert names == {"list_definitions", "invoke", "wait_for_result", "transcript", "status"}, names
    assert not names & {"open", "post", "respond", "answer", "approve"}  # no gate answers, ADR-0089 §2
    _, r = handle({"id": 3, "method": "tools/call", "params": {"name": "nope"}})
    assert r["isError"]
    _, r = handle({"id": 4, "method": "tools/call", "params": {"name": "invoke", "arguments": {}}})
    assert r["isError"] and "KeyError" in r["content"][0]["text"]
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
