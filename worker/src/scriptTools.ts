// Claude Code's built-ins as a run_code script calls them (docs/adr/0090 §2b),
// run in this worker's own container, after session.ts's gate allowed the
// call. Small re-implementations, not Claude Code's own tools: same inputs,
// same cwd and env, capped outputs.
import { spawn } from "node:child_process";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, isAbsolute, relative, resolve } from "node:path";
import type { ScriptAnswer } from "./sidecarClient.js";

export const MAX_SCRIPT_OUTPUT = 64 << 10;
const MAX_BASH_TIMEOUT_MS = 120_000;
const DEFAULT_BASH_TIMEOUT_MS = 60_000;
const MAX_READ_LINES = 2000;
const MAX_GLOB = 1000;
// Never walked by grep or glob: what Claude Code's own search skips by default.
const SKIP = ["node_modules", ".git"];

function cap(s: string, max = MAX_SCRIPT_OUTPUT): string {
  return s.length <= max
    ? s
    : `${s.slice(0, max)}\n[truncated: ${s.length} bytes, first ${max} shown]`;
}

const str = (v: unknown) => (typeof v === "string" ? v : undefined);

export async function runBuiltin(
  tool: string,
  input: Record<string, unknown>,
  cwd: string,
  env: Record<string, string | undefined>,
): Promise<ScriptAnswer> {
  const at = (p: unknown) => resolve(cwd, str(p) ?? ".");
  try {
    switch (tool) {
      case "Bash":
        return await bash(
          str(input.command) ?? "",
          Number(input.timeout) || DEFAULT_BASH_TIMEOUT_MS,
          cwd,
          env,
        );
      case "Read": {
        const lines = readFileSync(at(input.file_path), "utf8").split("\n");
        const from = Math.max(Number(input.offset) || 1, 1) - 1;
        const n = Math.min(
          Number(input.limit) || MAX_READ_LINES,
          MAX_READ_LINES,
        );
        return { text: cap(lines.slice(from, from + n).join("\n")) };
      }
      case "Write": {
        const p = at(input.file_path);
        mkdirSync(dirname(p), { recursive: true });
        writeFileSync(p, str(input.content) ?? "");
        return { text: `wrote ${relative(cwd, p)}` };
      }
      case "Edit": {
        const p = at(input.file_path);
        const before = readFileSync(p, "utf8");
        const oldS = str(input.old_string) ?? "";
        const newS = str(input.new_string) ?? "";
        const count = oldS ? before.split(oldS).length - 1 : 0;
        if (count === 0) return { error: "old string not found" };
        if (count > 1 && input.replace_all !== true)
          return {
            error: `old string occurs ${count} times; make it unique or pass replace_all=True`,
          };
        writeFileSync(
          p,
          input.replace_all === true
            ? before.split(oldS).join(newS)
            : before.replace(oldS, () => newS),
        );
        return { text: `edited ${relative(cwd, p)}` };
      }
      case "Grep": {
        const args = ["-rnI", "-E", ...SKIP.map((d) => `--exclude-dir=${d}`)];
        if (str(input.glob)) args.push(`--include=${input.glob}`);
        args.push("-e", str(input.pattern) ?? "", "--", at(input.path));
        const r = await run("grep", args, cwd, env, 30_000);
        // grep exits 1 for no match, which is an answer, not an error.
        if (r.code !== 0 && r.code !== 1) return { error: cap(r.out, 2000) };
        return { text: cap(r.out.split(`${cwd}/`).join("")) };
      }
      case "Glob": {
        const pattern = str(input.pattern) ?? "";
        // Bun.Glob would walk out of root on either: use path for another root.
        if (pattern.startsWith("/") || pattern.split("/").includes(".."))
          return {
            error:
              "glob: a pattern is relative, with no '..'; set path instead",
          };
        const root = at(input.path);
        const out: string[] = [];
        for (const f of new Bun.Glob(pattern).scanSync({
          cwd: root,
          dot: true,
        })) {
          if (f.split("/").some((s) => SKIP.includes(s))) continue;
          out.push(isAbsolute(f) ? f : relative(cwd, resolve(root, f)));
          if (out.length >= MAX_GLOB) break;
        }
        return { text: out.sort().join("\n") };
      }
    }
    return { error: `${tool} is not a script built-in` };
  } catch (err) {
    return { error: String((err as Error).message ?? err) };
  }
}

async function bash(
  command: string,
  timeoutMs: number,
  cwd: string,
  env: Record<string, string | undefined>,
): Promise<ScriptAnswer> {
  const r = await run(
    "bash",
    ["-c", command],
    cwd,
    env,
    Math.min(timeoutMs, MAX_BASH_TIMEOUT_MS),
  );
  const tail = r.timedOut
    ? `[timed out after ${Math.round(timeoutMs / 1000)} s]`
    : `[exit ${r.code}]`;
  return { text: `${cap(r.out)}${r.out.endsWith("\n") ? "" : "\n"}${tail}` };
}

// run starts cmd in its own process group, collects stdout and stderr (at most
// a bit over the cap), and kills the whole group at the timeout.
function run(
  cmd: string,
  args: string[],
  cwd: string,
  env: Record<string, string | undefined>,
  timeoutMs: number,
): Promise<{ out: string; code: number | null; timedOut: boolean }> {
  return new Promise((done) => {
    const child = spawn(cmd, args, {
      cwd,
      env,
      detached: true,
      stdio: ["ignore", "pipe", "pipe"],
    });
    let out = "";
    let settled = false;
    const finish = (code: number | null, timedOut: boolean) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      done({ out, code, timedOut });
    };
    const take = (b: Buffer) => {
      if (out.length <= MAX_SCRIPT_OUTPUT) out += b.toString("utf8");
    };
    child.stdout.on("data", take);
    child.stderr.on("data", take);
    // At the timeout: kill the group, and stop waiting for the pipes, which a
    // setsid'd grandchild outside the group may still hold open.
    const timer = setTimeout(() => {
      try {
        if (child.pid) process.kill(-child.pid, "SIGKILL");
      } catch {}
      child.stdout.destroy();
      child.stderr.destroy();
      finish(null, true);
    }, timeoutMs);
    child.on("error", (err) => {
      out = String(err);
      finish(null, false);
    });
    child.on("close", (code) => finish(code, false));
  });
}
