import { useEffect, useRef, useState } from "react";
import { agentErrorText } from "../agentErrors";
import { agent, client } from "../connectClient";
import type { Character } from "../gen/agentfleet/v1/agent_pb";
import { pollVisible } from "../pollVisible";
import { useBusyAction } from "../useBusyAction";
import { ConfirmModal } from "./ConfirmModal";
import { InlineError } from "./InlineError";
import { Modal } from "./Modal";

// The owner's character rows (docs/adr/0091 step 6b): make one, start and stop it, edit or delete it. A definition's
// character is listed too, but it is a file: only its stopped session can be archived here, which frees its name
// for a row. Core refuses what is wrong (a role's name, an unknown repo) and the form shows its words.

// The roles a character is made with (presets in core/internal/roles). A mender has one target and ends, so it is
// not offered; foreman is a client.
export const ROLES = ["dev", "reviewer", "ops", "voice"] as const;

export type CharacterKind = "row" | "definition";

// A row carries its spec; a definition's character does not.
export const kindOf = (c: Character): CharacterKind =>
  c.row ? "row" : "definition";

// Stopped means a Start; anything else a Stop. "stopping" is the pod going down: neither is offered.
export function toggleOf(c: Character): "start" | "stop" | null {
  if (c.state === "stopped") return "start";
  return c.state === "stopping" ? null : "stop";
}

// A definition's stopped character that has a session left (its main thread): Archive frees the name.
export const canArchive = (c: Character): boolean =>
  kindOf(c) === "definition" && c.state === "stopped" && c.threads.length > 0;

const DOT: Record<string, string> = {
  stopped: "bg-base-content/30",
  starting: "bg-warning",
  idle: "bg-success",
  running: "bg-info animate-pulse",
  held: "bg-warning",
  stopping: "bg-warning",
};

type Draft = {
  name: string;
  role: string;
  repo: string;
  prompt: string;
  model: string;
};

// The form's draft of a row: every field Update replaces, the model included (an update that drops it resets the
// row to the role's default).
export const draftOf = (c: Character): Draft | null =>
  c.row
    ? {
        name: c.name,
        role: c.row.role,
        repo: c.row.repo,
        prompt: c.row.prompt,
        model: c.row.model,
      }
    : null;

function CharacterForm({
  initial,
  editing,
  repos,
  onDone,
  onCancel,
}: {
  initial: Draft;
  editing: Character | null;
  repos: string[];
  onDone: () => void;
  onCancel: () => void;
}) {
  const [d, setD] = useState(initial);
  const { run, busyKeys, error } = useBusyAction();
  const set = (k: keyof Draft) => (e: { target: { value: string } }) =>
    setD((p) => ({ ...p, [k]: e.target.value }));
  const submit = async () => {
    const ok = await run(async () => {
      // Update replaces the whole row, persona included: send back the one it has.
      if (editing)
        await agent.updateCharacter({ ...d, persona: editing.persona });
      else await agent.createCharacter({ ...d, persona: undefined });
    }, "save");
    if (ok) onDone();
  };
  return (
    <form
      className="flex flex-col gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <h3 className="font-semibold text-base">
        {editing ? `Edit ${d.name}` : "New character"}
      </h3>
      <label className="flex flex-col gap-1 text-2xs tracking-[0.12em] text-dim2">
        NAME
        <input
          value={d.name}
          onChange={set("name")}
          disabled={editing !== null}
          placeholder="ops-lead"
          autoCapitalize="none"
          className="input input-sm input-bordered text-sm text-base-content tracking-normal"
        />
      </label>
      <div className="grid grid-cols-2 gap-3">
        <label className="flex flex-col gap-1 text-2xs tracking-[0.12em] text-dim2">
          ROLE
          <select
            value={d.role}
            onChange={set("role")}
            className="select select-sm select-bordered text-sm text-base-content tracking-normal"
          >
            {ROLES.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </select>
        </label>
        <label className="flex flex-col gap-1 text-2xs tracking-[0.12em] text-dim2">
          REPO
          <select
            value={d.repo}
            onChange={set("repo")}
            className="select select-sm select-bordered text-sm text-base-content tracking-normal"
          >
            <option value="">pick one</option>
            {repos.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </select>
        </label>
      </div>
      <label className="flex flex-col gap-1 text-2xs tracking-[0.12em] text-dim2">
        MODEL
        <input
          value={d.model}
          onChange={set("model")}
          placeholder="empty: the role's default"
          autoCapitalize="none"
          className="input input-sm input-bordered text-sm text-base-content tracking-normal"
        />
      </label>
      <label className="flex flex-col gap-1 text-2xs tracking-[0.12em] text-dim2">
        PROMPT
        <textarea
          value={d.prompt}
          onChange={set("prompt")}
          rows={6}
          className="textarea textarea-bordered w-full text-sm text-base-content tracking-normal"
        />
      </label>
      <InlineError message={error} />
      <div className="flex justify-end gap-2">
        <button
          type="button"
          onClick={onCancel}
          className="btn btn-sm btn-ghost"
        >
          Cancel
        </button>
        <button
          type="submit"
          disabled={busyKeys.length > 0}
          className="btn btn-sm btn-primary"
        >
          {editing ? "Save" : "Create"}
        </button>
      </div>
    </form>
  );
}

const iconBtn =
  "btn btn-xs btn-ghost px-1.5 text-sm disabled:opacity-40 font-normal";

export function CharacterRow({
  c,
  busy,
  onToggle,
  onEdit,
  onDelete,
  onArchive,
}: {
  c: Character;
  busy: boolean;
  onToggle: () => void;
  onEdit: () => void;
  onDelete: () => void;
  onArchive: () => void;
}) {
  const row = c.row;
  const toggle = toggleOf(c);
  return (
    <div className="py-2 border-b border-base-content/5 last:border-0 flex items-center gap-2">
      <span
        role="img"
        aria-label={c.why ? `${c.state}, ${c.why}` : c.state}
        title={c.why ? `${c.state}, ${c.why}` : c.state}
        className={`size-2 rounded-full flex-none ${DOT[c.state] ?? DOT.stopped}`}
      />
      <div className="min-w-0 flex-1">
        <div className="text-sm font-medium truncate">{c.name}</div>
        <div className="text-xs text-dim truncate">
          {row ? `${row.role} · ${row.repo}` : "standing"}
        </div>
      </div>
      {toggle && (
        <button
          type="button"
          disabled={busy}
          onClick={onToggle}
          aria-label={`${toggle} ${c.name}`}
          title={toggle}
          className={iconBtn}
        >
          {toggle === "start" ? "▶" : "■"}
        </button>
      )}
      {row && (
        <>
          <button
            type="button"
            disabled={busy}
            onClick={onEdit}
            aria-label={`edit ${c.name}`}
            title="edit"
            className={iconBtn}
          >
            ✎
          </button>
          <button
            type="button"
            disabled={busy}
            onClick={onDelete}
            aria-label={`delete ${c.name}`}
            title="delete"
            className={`${iconBtn} text-error`}
          >
            ✕
          </button>
        </>
      )}
      {canArchive(c) && (
        <button
          type="button"
          disabled={busy}
          onClick={onArchive}
          aria-label={`archive ${c.name}`}
          title="archive its session"
          className={iconBtn}
        >
          ⌫
        </button>
      )}
    </div>
  );
}

const EMPTY: Draft = { name: "", role: "dev", repo: "", prompt: "", model: "" };

export function CharactersPanel() {
  const [list, setList] = useState<Character[] | null>(null);
  const [repos, setRepos] = useState<string[]>([]);
  const [loadError, setLoadError] = useState<string | null>(null);
  // null: closed; "new" or the row being edited.
  const [form, setForm] = useState<"new" | Character | null>(null);
  const [pendingDelete, setPendingDelete] = useState<string | null>(null);
  const [pendingArchive, setPendingArchive] = useState<string | null>(null);
  const { run, busyKeys, error } = useBusyAction();
  const seq = useRef(0);

  const load = () => {
    const n = ++seq.current;
    return agent.listCharacters({}).then(
      (r) => {
        if (n !== seq.current) return;
        setList(r.characters);
        setLoadError(null);
      },
      (e: unknown) => setLoadError(agentErrorText(e)),
    );
  };
  useEffect(() => pollVisible(() => void load(), 4000), []);
  useEffect(() => {
    void client.listRepos({}).then(
      (r) => setRepos(r.repos.filter((x) => x.active).map((x) => x.name)),
      () => {},
    );
  }, []);

  const act = async (key: string, call: () => Promise<unknown>) => {
    if (await run(call, key)) await load();
  };

  const editing = form !== null && form !== "new" ? form : null;
  const initial: Draft = (editing && draftOf(editing)) || EMPTY;

  return (
    <div>
      <div className="flex items-center mb-3">
        <h3 className="font-semibold text-base flex-1">Characters</h3>
        <button
          type="button"
          onClick={() => setForm("new")}
          aria-label="new character"
          title="new character"
          className="btn btn-sm btn-ghost text-lg"
        >
          +
        </button>
      </div>
      <InlineError message={loadError} />
      <InlineError message={error} />
      {list === null ? (
        <div className="text-xs text-dim">loading…</div>
      ) : list.length === 0 ? (
        <div className="text-xs text-dim">No characters.</div>
      ) : (
        list.map((c) => (
          <CharacterRow
            key={c.name}
            c={c}
            busy={busyKeys.includes(c.name)}
            onToggle={() =>
              void act(c.name, () =>
                toggleOf(c) === "start"
                  ? agent.startCharacter({ name: c.name })
                  : agent.stopCharacter({ name: c.name }),
              )
            }
            onEdit={() => setForm(c)}
            onDelete={() => setPendingDelete(c.name)}
            onArchive={() => setPendingArchive(c.name)}
          />
        ))
      )}
      <Modal open={form !== null} onClose={() => setForm(null)}>
        {form !== null && (
          <CharacterForm
            key={editing?.name ?? "new"}
            initial={initial}
            editing={editing}
            repos={repos}
            onCancel={() => setForm(null)}
            onDone={() => {
              setForm(null);
              void load();
            }}
          />
        )}
      </Modal>
      <ConfirmModal
        open={pendingDelete !== null}
        title="Delete character?"
        message={`${pendingDelete ?? ""} is stopped, its session archived and its row deleted. Its name is free again.`}
        onCancel={() => setPendingDelete(null)}
        onConfirm={() => {
          const name = pendingDelete;
          setPendingDelete(null);
          if (name) void act(name, () => agent.deleteCharacter({ name }));
        }}
      />
      <ConfirmModal
        open={pendingArchive !== null}
        title="Archive its session?"
        message={`${pendingArchive ?? ""}'s stopped session is archived: it can no longer be resumed, and its name is free for a row.`}
        confirmLabel="Archive"
        onCancel={() => setPendingArchive(null)}
        onConfirm={() => {
          const name = pendingArchive;
          setPendingArchive(null);
          if (name) void act(name, () => agent.archiveCharacter({ name }));
        }}
      />
    </div>
  );
}
