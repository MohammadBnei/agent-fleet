import { expect, test } from "bun:test";
import { renderToStaticMarkup } from "react-dom/server";
import type { Character } from "../gen/agentfleet/v1/agent_pb";
import {
  CharacterRow,
  canArchive,
  draftOf,
  kindOf,
  ROLES,
  toggleOf,
} from "./CharactersPanel";

const ch = (o: Partial<Character> = {}): Character =>
  ({ name: "ada", state: "stopped", why: "", threads: [], ...o }) as Character;
const row = { role: "dev", repo: "wird", prompt: "" };
const noop = () => {};
const html = (c: Character) =>
  renderToStaticMarkup(
    <CharacterRow
      c={c}
      busy={false}
      onToggle={noop}
      onEdit={noop}
      onDelete={noop}
      onArchive={noop}
    />,
  );

test("start when stopped, stop when up, nothing while stopping", () => {
  expect(toggleOf(ch())).toBe("start");
  expect(toggleOf(ch({ state: "idle" }))).toBe("stop");
  expect(toggleOf(ch({ state: "stopping" }))).toBeNull();
});

test("a row can be edited and deleted, a definition cannot", () => {
  expect(kindOf(ch({ row } as Partial<Character>))).toBe("row");
  const r = html(ch({ row } as Partial<Character>));
  expect(r).toContain("edit ada");
  expect(r).toContain("delete ada");
  expect(r).not.toContain("archive ada");
  expect(html(ch())).not.toContain("delete ada");
});

test("only a stopped definition with a session can be archived", () => {
  const t = [{ key: "main" }] as Character["threads"];
  expect(canArchive(ch({ threads: t }))).toBe(true);
  expect(canArchive(ch())).toBe(false);
  expect(canArchive(ch({ threads: t, state: "idle" }))).toBe(false);
  expect(canArchive(ch({ threads: t, row } as Partial<Character>))).toBe(false);
});

test("an edit sends the row's model back, and the voice can be chosen", () => {
  const voice = {
    role: "voice",
    repo: "ukubi-game",
    prompt: "",
    model: "claude-opus-5-5",
  };
  expect(
    draftOf(ch({ name: "land-voice", row: voice } as Partial<Character>))
      ?.model,
  ).toBe("claude-opus-5-5");
  expect(draftOf(ch())).toBeNull();
  expect(ROLES).toContain("voice");
});
