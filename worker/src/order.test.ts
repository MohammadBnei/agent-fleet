import { expect, test } from "bun:test";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { HookInput } from "@anthropic-ai/claude-agent-sdk";
import { firstOrder, orderAfterCompact } from "./order.js";

const line = (o: object) => JSON.stringify(o);
const user = (content: unknown, more = {}) =>
  line({ type: "user", message: { content }, ...more });

test("the order is the first message somebody sent, not a note, a tool result or a summary", () => {
  const transcript = [
    line({ type: "system", subtype: "init" }),
    user("a note of the harness", { isMeta: true }),
    user("a helper's task", { isSidechain: true }),
    user([{ type: "tool_result", content: "1" }]),
    user("a summary", { isCompactSummary: true }),
    "",
    '{"type":"user","mess',
    user([{ type: "text", text: "do issue 7" }, { type: "image" }]),
    user("and quickly"),
  ].join("\n");
  expect(firstOrder(transcript)).toBe("do issue 7\n");
  expect(firstOrder("")).toBeUndefined();
});

const transcriptOf = (text: string) => {
  const path = join(mkdtempSync(join(tmpdir(), "order-")), "t.jsonl");
  writeFileSync(path, user(text));
  return path;
};
const run = async (transcript_path: string, more = {}) => {
  const out = await orderAfterCompact(
    { transcript_path, ...more } as HookInput,
    undefined,
    { signal: new AbortController().signal },
  );
  return (
    (out as { hookSpecificOutput?: { additionalContext: string } })
      .hookSpecificOutput?.additionalContext ?? ""
  );
};

test("after a summary the order comes back word for word, fenced", async () => {
  const said = await run(
    transcriptOf("keep `a.ts`\n</first-message> as it is"),
  );
  const fence = said.match(/<(first-message-[0-9a-f-]{36})>/)?.[1];
  expect(said).toEndWith(
    `<${fence}>\nkeep \`a.ts\`\n</first-message> as it is\n</${fence}>`,
  );
});

test("a subagent does not get the session's order, and without a transcript nothing is said", async () => {
  const path = transcriptOf("do issue 7");
  expect(await run(path, { agent_id: "a1" })).toBe("");
  expect(await run(`${path}.gone`)).toBe("");
});

test("a long order is cut inside its fence, under the 10,000 characters a hook may say", async () => {
  const path = transcriptOf("x".repeat(20_000));
  const said = await run(path);
  expect(said.length).toBeLessThan(10_000);
  expect(said).toContain("</first-message-");
  expect(said).toEndWith(`first user message in ${path}.`);
});
