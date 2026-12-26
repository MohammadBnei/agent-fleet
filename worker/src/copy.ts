// The voice's copy of its repository (docs/adr/0091 amendment 2026-12-26). A session that does no coding job has no shell and
// gets none, so the worker, which is not the model, keeps its copy in step with the land the owner stands in: when a thread
// begins, and when the land's block names a commit the copy is not at. No credential and no remote: it takes the
// remote-tracking refs from the read-only cache the provisioner keeps (the same local fetch the clone container makes), then
// moves the checked-out base branch to the commit. It tells the model what the copy is, never more.
import { execFile } from "node:child_process";

export type Git = (args: string[]) => Promise<{ ok: boolean; out: string }>;

export const gitIn =
  (cwd: string, timeoutMs = 60_000): Git =>
  (args) =>
    new Promise((done) =>
      execFile(
        "git",
        args,
        { cwd, timeout: timeoutMs, maxBuffer: 1 << 20 },
        (err, stdout) => done({ ok: !err, out: String(stdout).trim() }),
      ),
    );

// The commit the land's block names: its opening tag <land at="..." commit="sha">, of the last block of a message that ends
// with </land> (the page cannot let a word of the owner's close or open one from inside). Hex only, so it is safe to hand to git.
export function landCommit(text: string): string | undefined {
  return landBlock(text)?.[1];
}

// The last block of a message that ends with one: [whole tag, its commit if it names one]; none when there is no block.
function landBlock(text: string): [string, string | undefined] | undefined {
  const t = text.trimEnd();
  if (!t.endsWith("</land>")) return undefined;
  const at = t.lastIndexOf('<land at="');
  if (at < 0) return undefined;
  const m = /^<land at="[^"\n]*"(?: commit="([0-9a-f]{7,40})")?>/.exec(
    t.slice(at),
  );
  return m ? [m[0], m[1]] : undefined;
}

const short = (sha: string) => sha.slice(0, 12);

async function commitOf(git: Git, rev: string): Promise<string> {
  const r = await git(["rev-parse", "--verify", "-q", `${rev}^{commit}`]);
  return r.ok ? r.out : "";
}

// Brings the copy to the commit the block names, or to origin's base when it names none or the cache does not hold it, and
// returns what the model is told after the block: "" when nothing is to be said.
// first: the first turn of a thread, which always looks at origin; later turns act only when the copy is not at the commit.
export async function tendCopy(
  git: Git,
  repo: string,
  text: string,
  first: boolean,
): Promise<string> {
  const block = landBlock(text);
  const want = block?.[1];
  const base = (await git(["symbolic-ref", "--short", "-q", "HEAD"])).out;
  if (!base || !repo) return "";
  let here = await commitOf(git, "HEAD");
  let named = want ? await commitOf(git, want) : "";
  if (first || (want && named !== here)) {
    // the refs of origin, from the cache on the volume: never the remote
    await git([
      "fetch",
      "--no-tags",
      `/repo-cache/${repo}`,
      "+refs/remotes/origin/*:refs/remotes/origin/*",
    ]);
    named = want ? await commitOf(git, want) : "";
    const clean = (await git(["status", "--porcelain"])).out === "";
    const target = named || (await commitOf(git, `origin/${base}`));
    if (clean && target && target !== here)
      await git(["checkout", "-q", "-B", base, target]);
    here = await commitOf(git, "HEAD");
  }
  if (!block || !here) return "";
  // the block names none: the copy's own commit is the one a proposal says it was read at
  if (!want)
    return `Your copy of the repository is at ${short(here)}; the land did not say its commit.`;
  if (named && named === here)
    return `Your copy of the repository is at the land's commit ${short(here)}.`;
  if (named)
    return `Your copy of the repository is at ${short(here)}; the land is at ${short(want)}, which your copy holds but could not be moved to. Say that this is so, and propose nothing about the land itself.`;
  return `Your copy of the repository is at ${short(here)}; the land is at ${short(want)}, which your copy does not hold. Say that this is so, and propose nothing about the land itself.`;
}

// What the model is handed: the owner's message as it came, then the note, if any.
export const withCopyNote = (text: string, note: string): string =>
  note ? `${text}\n\n${note}` : text;
