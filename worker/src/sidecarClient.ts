// Replaces worker/src/db.ts (direct Postgres) and worker/src/
// fleetCoreClient.ts (direct remote MCP client) — as of docs/adr/0020, core
// is the fleet's sole Postgres-credential holder and the worker talks only
// to its own pod's localhost sidecar, over the sidecar's plain HTTP/JSON
// wrapper-facing API (not MCP, not gRPC — see sidecar/internal/localapi's
// own header comment for why). The agent's own MCP tool calls (send_message,
// wait_for_messages, AskUserQuestion, request_e2e_env, kill_env, Playwright
// tools) go through the SDK's own mcpServers config pointed at the
// sidecar's separate MCP port instead — this file is only for the wrapper's
// own control-flow/housekeeping calls (docs/adr/0020 point 5's third
// responsibility).
import { log } from "./log.js";

// A function, not a module-level const: Bun's module cache is
// process-global, and worker/src/index.test.ts already documents (and
// depends on) the fact that this module gets imported for real by more
// than one test file in the same process. A const computed once at first
// import would freeze whichever SIDECAR_API_ADDR happened to be set at
// that moment — this file's own tests set it per-test, after the module
// may already be cached, so it has to be read live on every call.
function base(): string {
  return `http://${process.env.SIDECAR_API_ADDR ?? "127.0.0.1:9091"}`;
}

async function postJSON<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(`${base()}${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!res.ok)
    throw new Error(
      `sidecar ${path} failed: ${res.status} ${await res.text()}`,
    );
  return res.json() as Promise<T>;
}

// heartbeat() and setStatus() used to live here. Both are gone in
// docs/adr/0048 along with the endpoints they posted to — POST /heartbeat and
// POST /status no longer exist on the sidecar, so leaving these exported would
// have handed a future caller a function that 404s. There is no status to set
// (pod_phase is the lifecycle) and nothing to beat toward (the provisioner's
// Job list is the liveness signal).

export async function appendJournal(
  repo: string,
  actor: string,
  eventType: string,
  payload: Record<string, unknown> = {},
): Promise<void> {
  await postJSON("/journal", { repo, actor, eventType, payload });
}

// Lease-checked by core (docs/adr/0041): the session id is what the next
// resume reads, so a dead pod setting it would resume the wrong conversation.
// The sidecar attaches its own lease (docs/adr/0064); the worker sends none.
//
// threadKey names the thread of a standing character the id belongs to (docs/adr/0084
// §4); absent is the session's own, main's.
export async function saveSessionId(
  sessionId: string,
  model: string,
  threadKey?: string,
): Promise<void> {
  await postJSON("/session-id", { sessionId, model, threadKey });
}

// Names the thread and entry the worker's one running turn answers (docs/adr/0084 §4):
// the sidecar then files every entry and effect call it makes in that thread. An empty
// thread ends the turn.
export async function setTurn(thread: string, seq: number): Promise<void> {
  await postJSON("/turn", { thread, seq });
}

// getSession reads the session row fresh at startup.
//
// It survives docs/adr/0048's cull of this API for exactly one reason:
// permission_mode must be RESTORED on a warm. Without it, resuming a session
// a human put into acceptEdits/plan/auto silently reverts it to
// "default" — and the only way to notice is to watch it start asking for
// permission again.
//
// `description` comes back too but is a label, not an instruction: the
// session's actual instruction is its first transcript entry. `guidance` and
// `baseBranch` are gone with the columns.
//
// A definition session also carries its AgentSpec and that spec's sha
// (docs/adr/0067 §4); a repo session carries neither.
export async function getSession(): Promise<{
  description: string;
  permissionMode?: string;
  model?: string;
  // docs/adr/0077: a repo session's chosen effort level; absent = the CLI's.
  effort?: string;
  // Gateway ids only: the model's context window, from core's table.
  contextTokens?: number;
  agentSpec?: AgentSpec;
  agentSpecSha?: string;
  // The agent-fleet commit the definition is pinned at, for the hook's
  // Agent-Definition trailer. Not agentSpecSha, which hashes the spec.
  definitionSha?: string;
  grants?: string[];
  // docs/adr/0082 §5: how long the gate waits on a decision before answering
  // "pending". 0 or absent (an older core or sidecar) keeps the gate blocking.
  decisionWaitMs?: number;
  // docs/adr/0084 §4: a standing character's open threads other than main, and the SDK
  // session id each resumes with.
  threadSessionIds?: Record<string, string>;
}> {
  const res = await fetch(`${base()}/task`);
  if (!res.ok)
    throw new Error(`sidecar /task failed: ${res.status} ${await res.text()}`);
  return res.json();
}

// Spends one of this session's one-time grants (docs/adr/0082 §5) for this
// exact call, if a human approved one: core compares the input canonically and
// hands each grant out once. decisionId is the decision it answered. Throws on
// any failure, which the caller reads as not granted.
export async function consumeGrant(
  tool: string,
  input: Record<string, unknown>,
): Promise<{ granted: boolean; decisionId: string }> {
  return postJSON("/grant/consume", { tool, input });
}

// A finished turn's spans (worker/src/spans.ts, docs/adr/0081 §7). The sidecar
// forwards them to core and drops them when core is down; a failure here only
// loses timings, so callers log and move on.
export async function exportSpans(spans: unknown[]): Promise<void> {
  await postJSON("/spans", { spans });
}

export async function savePermissionMode(mode: string): Promise<void> {
  await postJSON("/permission-mode", { mode });
}

// stillHoldsLease used to live here, alongside heartbeat() and setStatus().
// All three are gone with the reclaim loop whose races they guarded
// (docs/adr/0048), and the sidecar no longer serves any of their endpoints —
// so leaving this exported would hand a future caller a function that 404s.
//
// The lease itself survives, and still does its one job: SaveAgentSessionID is
// lease-scoped server-side, so a torn-down pod finishing its shutdown cannot
// overwrite the resume identity of the pod that replaced it. Nothing needs to
// ASK whether it still holds the lease — the write simply does nothing if it
// doesn't.

// pushMessage lets the wrapper post directly into the transcript — the
// round-cap checkpoint text, the agent's raw assistant narration (today
// relayed to Discord by the now-deleted discord.ts; both now route through
// core's own relay loop, uniformly with the agent's own send_message posts),
// and canUseTool's own permission_request entries, which need the returned
// seq back to correlate the eventual permission_response reply.
// `replyTo` correlates this entry to an earlier one — used when the wrapper
// records a permission it resolved itself, so the entry points at the
// request it answers exactly like the dashboard's own response entries do.
export async function pushMessage(
  from: string,
  text: string,
  type?: string,
  replyTo?: number,
  idempotencyKey?: string,
  threadKey?: string,
): Promise<number> {
  const res = await postJSON<{ seq: number }>("/message", {
    from,
    text,
    type,
    replyTo,
    idempotencyKey,
    threadKey,
  });
  return res.seq;
}

// core.proto's AgentSpec, as the sidecar's /task serializes it (protojson,
// every field present).
export type AgentSpec = {
  toolsAllow: string[];
  toolsDeny: string[];
  sidecarTools: string[];
  modelAllow: string[];
  thinkingDefault: string;
  modeAllow: string[];
  systemPromptAppend: string;
  maxTurns: number;
  lifecycle: string;
  // docs/adr/0070 §3: the definition's output.schema as compact JSON, set by
  // core for a single-shot session only. Absent from an older sidecar's JSON.
  outputSchema?: string;
  // docs/adr/0068 §4: the workspace is served to an island host. Absent from
  // an older sidecar's JSON, which reads as false.
  scriptAsk?: boolean;
};

// authorName: who wrote a human entry (docs/adr/0067 §3), set by core from the
// transcript's author column; empty for console entries.
export type TranscriptEntry = {
  seq: number;
  from: string;
  text: string;
  type?: string;
  replyTo?: number;
  authorName?: string;
  // docs/adr/0084 §4: the standing thread the entry belongs to; absent is main.
  threadKey?: string;
};

const RECONNECT_DELAY_MS = 2000;

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const timer = setTimeout(resolve, ms);
    signal.addEventListener(
      "abort",
      () => {
        clearTimeout(timer);
        resolve();
      },
      { once: true },
    );
  });
}

// streamHumanMessages consumes the sidecar's SSE feed — the mechanism that
// lets a human reply reach the running session live, for streamInput()
// (docs/adr/0021 point 2), instead of the agent having to proactively poll
// for it. Runs until aborted via signal; onEntry is awaited serially so
// callers don't need their own queueing.
//
// Reconnects automatically instead of ever giving up — confirmed live in
// prod: this feed can go quiet at the wire level for as long as there's
// simply nothing new to deliver, and once something upstream eventually
// closes that idle connection (a redeploy, an idle-connection reaper,
// anything), the old version of this function just returned or threw once
// and was never called again — permanently ending the task's ability to
// receive another human message (a permission decision, Discuss, even Abort) for the
// rest of its life, with nothing but one easy-to-miss log line as
// evidence. nextSeq tracks how far we've actually delivered so a
// reconnect resumes exactly there via the sidecar's sinceSeq query param
// — no replayed or skipped messages.
//
// sinceSeq is the first *unread* seq, not the last read one: core's
// ReadSince is `WHERE seq >= $1` (internal/transcript/postgres.go) and
// hands back `nextSeq = lastEntry.Seq + 1`, the same convention the
// dispatch path (LatestSeq -> RESUME_FROM_SEQ) and the dashboard's own
// cursor use. Storing entry.seq here instead re-delivered the newest
// human message on every single reconnect, and the SDK takes a repeated
// streamed input as a fresh user turn — so the agent visibly answered the
// same question twice, minutes apart, with nothing in the transcript
// explaining why.
//
// startSeq seeds the initial cursor (default 0, a brand-new task's
// natural starting point) — a resumed/warmed pod must pass its own
// dispatch-time RESUME_FROM_SEQ instead, or this replays every
// pre-existing human directive from task history, including a stale
// Stop's "abort" entry, which self-aborts the new session immediately.
//
// agentSpecSha is the spec sha this worker applied (docs/adr/0066 §8). Sent on
// every connect, and the sidecar keeps it for the agent's wait_for_messages:
// core delivers a definition session nothing without it.
export async function streamHumanMessages(
  onEntry: (entry: TranscriptEntry) => void | Promise<void>,
  signal: AbortSignal,
  startSeq = 0,
  agentSpecSha = "",
): Promise<void> {
  let nextSeq = startSeq;
  while (!signal.aborted) {
    try {
      await streamOnce(
        nextSeq,
        agentSpecSha,
        async (entry) => {
          await onEntry(entry);
          nextSeq = entry.seq + 1;
        },
        signal,
      );
      if (signal.aborted) return;
      log("warn", "human-messages stream ended, reconnecting", { nextSeq });
    } catch (err) {
      if (signal.aborted) return;
      log("warn", "human-messages stream failed, reconnecting", {
        nextSeq,
        error: String(err),
      });
    }
    await sleep(RECONNECT_DELAY_MS, signal);
  }
}

// Runs one SSE connection until the server ends it (returns) or something
// goes wrong (throws) — the caller loop above is what actually reconnects.
// Comment-only lines (the sidecar's keep-alive pings) have no "data: "
// line and are silently skipped, same as before.
async function streamOnce(
  sinceSeq: number,
  agentSpecSha: string,
  onEntry: (entry: TranscriptEntry) => void | Promise<void>,
  signal: AbortSignal,
): Promise<void> {
  const sha = agentSpecSha
    ? `&agentSpecSha=${encodeURIComponent(agentSpecSha)}`
    : "";
  const res = await fetch(
    `${base()}/human-messages?sinceSeq=${sinceSeq}${sha}`,
    { signal },
  );
  if (!res.ok || !res.body)
    throw new Error(`sidecar human-messages stream failed: ${res.status}`);

  const reader = res.body.getReader();
  // Belt-and-suspenders: fetch()'s own `signal` should cancel an in-flight
  // reader.read() once aborted, but that's not reliably immediate across
  // every runtime/timing — an abort fired synchronously from inside
  // onEntry (exactly what every caller does to end a session cleanly) can
  // leave a *subsequent* reader.read() call hanging indefinitely, since
  // nothing forces that read to settle. Explicitly cancelling the reader
  // guarantees any pending/future read() rejects promptly regardless of
  // whether the fetch-level signal wiring caught it in time.
  const onAbort = () => void reader.cancel().catch(() => {});
  signal.addEventListener("abort", onAbort, { once: true });
  const decoder = new TextDecoder();
  let buffer = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return;
      buffer += decoder.decode(value, { stream: true });
      for (
        let idx = buffer.indexOf("\n\n");
        idx !== -1;
        idx = buffer.indexOf("\n\n")
      ) {
        const chunk = buffer.slice(0, idx);
        buffer = buffer.slice(idx + 2);
        const line = chunk.split("\n").find((l) => l.startsWith("data: "));
        if (!line) continue;
        const entry = JSON.parse(
          line.slice("data: ".length),
        ) as TranscriptEntry;
        await onEntry(entry);
        // Don't wait on another read() at all once aborted — that's the
        // exact hang this is guarding against, not just a fallback for it.
        if (signal.aborted) return;
      }
    }
  } catch (err) {
    if (signal.aborted) return; // expected on shutdown, not a real failure
    throw err;
  } finally {
    signal.removeEventListener("abort", onAbort);
    reader.releaseLock();
  }
}

// A built-in call a run_code script made (docs/adr/0090 §2b), in Claude
// Code's tool and input shape. check: a sidecar tool the sidecar will run,
// asking only for the gate's answer.
export type ScriptCall = {
  id: string;
  tool: string;
  input: Record<string, unknown>;
  check?: boolean;
};
export type ScriptAnswer = { text?: string; error?: string };

// serveScriptCalls long-polls the sidecar for script calls and posts each
// answer back, until signal aborts. The worker decides and runs every call:
// the sidecar only relays (docs/adr/0048 §6). An older sidecar has no route
// (404): then there is nothing to serve.
export async function serveScriptCalls(
  handle: (call: ScriptCall) => Promise<ScriptAnswer>,
  signal: AbortSignal,
): Promise<void> {
  while (!signal.aborted) {
    try {
      const res = await fetch(`${base()}/script-calls`, { signal });
      if (res.status === 404) {
        log("info", "sidecar has no script-calls route; built-ins off");
        return;
      }
      if (res.status !== 200) {
        await res.body?.cancel();
        if (res.status !== 204) await sleep(RECONNECT_DELAY_MS, signal);
        continue;
      }
      const call = (await res.json()) as ScriptCall;
      // Not awaited: a long bash must not hold up the next call's poll.
      void handle(call)
        .catch((err): ScriptAnswer => ({ error: String(err) }))
        .then((answer) =>
          postJSONNoBody(
            `/script-calls/${encodeURIComponent(call.id)}`,
            answer,
          ),
        )
        .catch((err) =>
          log("warn", "script call answer failed", { error: String(err) }),
        );
    } catch (err) {
      if (signal.aborted) return;
      log("warn", "script-calls poll failed", { error: String(err) });
      await sleep(RECONNECT_DELAY_MS, signal);
    }
  }
}

async function postJSONNoBody(path: string, body: unknown): Promise<void> {
  const res = await fetch(`${base()}${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!res.ok)
    throw new Error(
      `sidecar ${path} failed: ${res.status} ${await res.text()}`,
    );
}
