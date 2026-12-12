import { expect, test } from "bun:test";
import { DecisionInline } from "../components/DecisionInline";
import type { Session } from "../gen/agentfleet/v1/core_pb";
import { NeedsYouCard, tapToOpen } from "./MobileSessionList";

// A finger lands mid-card, and only the ~20px label row was a button, so
// taps on the body did nothing (reported live: "clicking the card does
// nothing"). tapToOpen turns each card's container into the tap target; these
// pin its two sides — dead space opens the session, a control's own tap never
// navigates away from under it.

test("a tap on card dead space opens the session", () => {
  let opened = 0;
  const handler = tapToOpen(() => opened++);
  handler({ target: { closest: () => null } } as never);
  expect(opened).toBe(1);
});

test("a tap that lands on a control stays with the control", () => {
  let opened = 0;
  const handler = tapToOpen(() => opened++);
  // Membership, not exact string: widening the guard's selector (more
  // element kinds become controls) must not break this test, narrowing it
  // (buttons stop being controls) must.
  handler({
    target: {
      closest: (sel: string) => (sel.includes("button") ? {} : null),
    },
  } as never);
  expect(opened).toBe(0);
});

test("a target with no closest (defensive) still opens", () => {
  let opened = 0;
  const handler = tapToOpen(() => opened++);
  handler({ target: { closest: undefined } } as never);
  expect(opened).toBe(1);
});

// The needs-you card wires its HEADER only — a mis-tap near allow/deny must
// answer or miss, never navigate away from the decision it was aiming at.
// The grep guard in rowActions.test.ts sees that tapToOpen exists somewhere
// in the component; only this test pins where.
test("the needs-you card's tap target is its header, not the decision UI", () => {
  const tree = NeedsYouCard({
    session: { id: "s1", repo: "o/r", title: "t" } as Session,
    onSelect: () => {},
    onActions: () => {},
    reload: () => {},
    onAskLater: () => {},
  });
  // NotchCard's root: a handler here would make the whole card navigable.
  expect(tree.props.onClick).toBeUndefined();
  const [header, decision] = tree.props.children;
  expect(header.props.onClick).toBeInstanceOf(Function);
  expect(decision.type).toBe(DecisionInline);
  expect(decision.props.onClick).toBeUndefined();
});
