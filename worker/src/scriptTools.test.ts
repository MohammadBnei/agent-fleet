import { expect, test } from "bun:test";
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { MAX_SCRIPT_OUTPUT, runBuiltin } from "./scriptTools.js";

const WT = mkdtempSync(join(tmpdir(), "script-"));
mkdirSync(join(WT, "src"));
mkdirSync(join(WT, "node_modules"));
writeFileSync(join(WT, "src", "a.ts"), "one\ntwo needle\nthree\n");
writeFileSync(join(WT, "node_modules", "b.ts"), "needle\n");
const env = { ...process.env, SCRIPT_TEST: "yes" };

test("bash runs in the workspace with the worker's env and reports the exit code", async () => {
  const r = await runBuiltin(
    "Bash",
    { command: "pwd; echo $SCRIPT_TEST; exit 3" },
    WT,
    env,
  );
  expect(r.text).toContain("yes");
  expect(r.text).toContain("script-");
  expect(r.text).toEndWith("[exit 3]");
});

test("bash: timeout kills it, output is capped", async () => {
  const slow = await runBuiltin(
    "Bash",
    { command: "sleep 5", timeout: 200 },
    WT,
    env,
  );
  expect(slow.text).toContain("[timed out");
  const big = await runBuiltin(
    "Bash",
    { command: "head -c 200000 /dev/zero | tr '\\0' x" },
    WT,
    env,
  );
  expect(big.text!.length).toBeLessThan(MAX_SCRIPT_OUTPUT + 200);
  expect(big.text).toContain("[truncated");
});

test("read, write, edit", async () => {
  expect(
    (
      await runBuiltin(
        "Write",
        { file_path: "src/n/c.txt", content: "a b a" },
        WT,
        env,
      )
    ).text,
  ).toBe("wrote src/n/c.txt");
  expect(
    (
      await runBuiltin(
        "Edit",
        { file_path: "src/n/c.txt", old_string: "a", new_string: "z" },
        WT,
        env,
      )
    ).error,
  ).toContain("occurs 2 times");
  await runBuiltin(
    "Edit",
    {
      file_path: "src/n/c.txt",
      old_string: "a",
      new_string: "z",
      replace_all: true,
    },
    WT,
    env,
  );
  expect(readFileSync(join(WT, "src/n/c.txt"), "utf8")).toBe("z b z");
  expect(
    (
      await runBuiltin(
        "Edit",
        { file_path: "src/n/c.txt", old_string: "q", new_string: "z" },
        WT,
        env,
      )
    ).error,
  ).toBe("old string not found");
  expect(
    (
      await runBuiltin(
        "Read",
        { file_path: "src/a.ts", offset: 2, limit: 1 },
        WT,
        env,
      )
    ).text,
  ).toBe("two needle");
  expect(
    (await runBuiltin("Read", { file_path: "nope" }, WT, env)).error,
  ).toContain("ENOENT");
});

test("grep and glob skip node_modules and answer relative paths", async () => {
  const g = await runBuiltin("Grep", { pattern: "needle" }, WT, env);
  expect(g.text).toBe("src/a.ts:2:two needle\n");
  expect((await runBuiltin("Grep", { pattern: "absent" }, WT, env)).text).toBe(
    "",
  );
  const gl = await runBuiltin("Glob", { pattern: "**/*.ts" }, WT, env);
  expect(gl.text).toBe("src/a.ts");
  expect((await runBuiltin("Task", {}, WT, env)).error).toContain(
    "not a script built-in",
  );
});

test("bash: a setsid'd child holding stdout does not outlive the timeout", async () => {
  const t0 = Date.now();
  const r = await runBuiltin(
    "Bash",
    {
      // perl's setsid: the child leaves the process group the kill reaches.
      command: "perl -MPOSIX -e 'POSIX::setsid(); sleep 30' & echo started",
      timeout: 300,
    },
    WT,
    env,
  );
  expect(Date.now() - t0).toBeLessThan(3000);
  expect(r.text).toContain("started");
});

test("glob refuses to walk out of its root", async () => {
  for (const pattern of ["../*", "/etc/*", "src/../../x"])
    expect((await runBuiltin("Glob", { pattern }, WT, env)).error).toContain(
      "no '..'",
    );
});

// The sidecar keeps every plan-mode-asking tool out of scripts (ADR-0090 §2):
// its notInScript must name each of the worker's PLAN_MODE_STILL_ASKS.
test("plan-mode-asking sidecar tools are not in scripts", async () => {
  const { PLAN_MODE_STILL_ASKS } = await import("./session.js");
  const go = readFileSync(
    join(import.meta.dir, "../../sidecar/internal/mcpserver/runcode.go"),
    "utf8",
  );
  const block = go.slice(
    go.indexOf("var notInScript"),
    go.indexOf("}", go.indexOf("var notInScript")),
  );
  for (const tool of PLAN_MODE_STILL_ASKS) {
    const name = tool.replace("mcp__agent-fleet-sidecar__", "");
    expect(block).toContain(`"${name}": true`);
    expect(go).not.toMatch(new RegExp(`scriptTools = map[^}]*"${name}"`));
  }
});
