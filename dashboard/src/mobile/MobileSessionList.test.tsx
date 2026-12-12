import { expect, test } from "bun:test";
import { tapToOpen } from "./MobileSessionList";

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
  // The ⋯, allow/deny, archive, a card option's label: closest() finds a
  // control up the branch, so the card must not navigate.
  handler({
    target: {
      closest: (sel: string) =>
        sel === "button, a, input, textarea, select" ? {} : null,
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
