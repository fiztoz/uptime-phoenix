/// <reference types="bun-types" />
import { expect, test } from "bun:test";
import {
  accessRefused,
  addCustomCss,
  publicPageProblem,
  refreshDue,
} from "./public-status-page";

test("only a 404 means that the page does not exist", () => {
  expect(publicPageProblem({ message: "not found", status: 404 })).toBe(
    "not-found",
  );
  for (const error of [
    { message: "internal error", status: 500 },
    { message: "HTTP 502", status: 502 },
    { message: "too many requests", status: 429 },
    new TypeError("Failed to fetch"),
  ])
    expect(publicPageProblem(error)).toBe("unavailable");
  expect(accessRefused({ message: "access denied", status: 403 })).toBe(true);
  expect(accessRefused({ message: "too many", status: 429 })).toBe(false);
});

test("an open page refreshes every minute, a protected one every five", () => {
  const open = { hidden: false, locked: false, unlocked: false };
  expect(refreshDue({ ...open, elapsed: 59_999 })).toBe(false);
  expect(refreshDue({ ...open, elapsed: 60_000 })).toBe(true);
  expect(refreshDue({ ...open, unlocked: true, elapsed: 299_999 })).toBe(false);
  expect(refreshDue({ ...open, unlocked: true, elapsed: 300_000 })).toBe(true);
});

test("a hidden tab and a page that waits for its code do not refresh", () => {
  const due = { hidden: false, locked: false, unlocked: false, elapsed: 1e9 };
  expect(refreshDue({ ...due, hidden: true })).toBe(false);
  expect(refreshDue({ ...due, locked: true })).toBe(false);
});

test("custom CSS is added as text and can be taken out again", () => {
  const head: { textContent: string }[] = [];
  const doc = {
    createElement: () => {
      const style = {
        textContent: "",
        remove: () => void head.splice(head.indexOf(style), 1),
      };
      return style;
    },
    head: { append: (style: { textContent: string }) => void head.push(style) },
  } as unknown as Document;

  const css = ".status-page { color: red } </style><b>";
  const remove = addCustomCss(css, doc);
  expect(head.map((style) => style.textContent)).toEqual([css]);
  remove();
  expect(head).toEqual([]);

  addCustomCss("", doc)();
  addCustomCss(undefined, doc)();
  expect(head).toEqual([]);
});
