import { afterAll, describe, expect, test } from "bun:test";
import {
  chmodSync,
  mkdirSync,
  mkdtempSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

// The shim is shell; these run it for real against fake Bun binaries, so no
// network is touched. A fake prints its own name and arguments.
const SHIM = join(import.meta.dir, "..", "bun-shim.sh");
const root = mkdtempSync(join(tmpdir(), "bunshim-"));
afterAll(() => rmSync(root, { recursive: true, force: true }));

function fake(path: string, label: string, version: string, failAdd = false) {
  mkdirSync(join(path, ".."), { recursive: true });
  writeFileSync(
    path,
    `#!/bin/sh\nif [ "$1" = --version ]; then echo ${version}; exit 0; fi\n${failAdd ? 'if [ "$1" = add ]; then exit 1; fi\n' : ""}echo "${label} $*"\n`,
  );
  chmodSync(path, 0o755);
}

const real = join(root, "real", "bun");
fake(real, "real", "1.5.0");
const cache = join(root, "cache");
const arch = process.arch === "arm64" ? "aarch64" : "x64";
fake(
  join(
    cache,
    "1.4.5",
    "node_modules",
    "@oven",
    `bun-linux-${arch}`,
    "bin",
    "bun",
  ),
  "pinned",
  "1.4.5",
);

function repo(name: string, files: Record<string, string>, sub = "") {
  const dir = join(root, name);
  mkdirSync(join(dir, sub), { recursive: true });
  for (const [f, body] of Object.entries(files))
    writeFileSync(join(dir, f), body);
  return join(dir, sub);
}

async function run(cwd: string, ...args: string[]) {
  const p = Bun.spawn(["sh", SHIM, ...args], {
    cwd,
    env: {
      PATH: process.env.PATH ?? "",
      FLEET_BUN_REAL: real,
      FLEET_BUN_CACHE: cache,
      HOME: root,
    },
    stdout: "pipe",
    stderr: "pipe",
  });
  const [out, err] = await Promise.all([
    new Response(p.stdout).text(),
    new Response(p.stderr).text(),
  ]);
  await p.exited;
  return { out: out.trim(), err: err.trim() };
}

describe("bun shim", () => {
  test("no pin: the image's bun", async () => {
    expect(
      (await run(repo("none", { "package.json": "{}" }), "test")).out,
    ).toBe("real test");
  });
  test("packageManager pin: the pinned bun", async () => {
    const d = repo("pm", { "package.json": '{"packageManager": "bun@1.4.5"}' });
    expect((await run(d, "test")).out).toBe("pinned test");
  });
  test("the nearest file up the tree decides, from a subdirectory", async () => {
    const d = repo(
      "sub",
      { "package.json": '{"packageManager":"bun@1.4.5+sha512.abc"}' },
      "a/b",
    );
    expect((await run(d, "run", "x")).out).toBe("pinned run x");
  });
  test(".tool-versions and .bun-version are read", async () => {
    expect(
      (
        await run(
          repo("tv", { ".tool-versions": "golang 1.27\nbun 1.4.5\n" }),
          "x",
        )
      ).out,
    ).toBe("pinned x");
    expect(
      (await run(repo("bv", { ".bun-version": "v1.4.5\n" }), "x")).out,
    ).toBe("pinned x");
  });
  test("a pin equal to the image's bun runs the image's bun", async () => {
    expect(
      (
        await run(
          repo("same", { "package.json": '{"packageManager":"bun@1.5.0"}' }),
          "x",
        )
      ).out,
    ).toBe("real x");
  });
  test("a pin that cannot be fetched falls back to the image's bun with a note", async () => {
    const r = await run(repo("miss", { ".bun-version": "1.2.3" }), "x");
    expect(r.out).toBe("real x");
    expect(r.err).toContain("bun 1.2.3");
  });
});
