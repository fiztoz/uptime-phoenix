import { readFileSync } from "node:fs";
import { describe, expect, test } from "bun:test";
import {
  extensionIconSrc,
  normalizeExtension,
  normalizeExtensions,
  validLaunchTicket,
} from "./extensions";

const extensionPageSource = readFileSync(
  new URL("../../routes/(admin)/extensions/[id]/+page.svelte", import.meta.url),
  "utf8",
);
const extensionFrameTag =
  extensionPageSource.match(/<iframe[\s\S]*?>/)?.[0] ?? "";
const extensionSandbox =
  extensionFrameTag.match(/\bsandbox="([^"]*)"/)?.[1].split(/\s+/) ?? [];

describe("extension frame sandbox", () => {
  test("keeps extension content off the Phoenix origin", () => {
    expect(extensionFrameTag).toContain("sandbox=");
    expect(extensionSandbox).not.toContain("allow-same-origin");
    expect(extensionSandbox).not.toContain("allow-top-navigation");
    expect(extensionSandbox).not.toContain(
      "allow-top-navigation-by-user-activation",
    );
    expect(extensionSandbox).not.toContain("allow-popups-to-escape-sandbox");
  });

  test("retains interactive behavior inside the sandbox", () => {
    expect(extensionSandbox).toEqual([
      "allow-scripts",
      "allow-forms",
      "allow-modals",
      "allow-popups",
      "allow-downloads",
    ]);
  });
});

describe("normalizeExtension", () => {
  test("keeps id, title, path, and derived icon and drops unknown fields", () => {
    expect(
      normalizeExtension({
        id: "demo",
        title: "Demo",
        path: "/ext/demo/",
        extra: "nope",
        secret: true,
      }),
    ).toEqual({
      id: "demo",
      title: "Demo",
      path: "/ext/demo/",
      icon: "/ext/demo/icon.svg",
    });
  });

  test("keeps a safe icon override", () => {
    expect(
      normalizeExtension({
        id: "demo",
        title: "Demo",
        path: "/storage",
        icon: "/storage/favicon.ico",
      }),
    ).toEqual({
      id: "demo",
      title: "Demo",
      path: "/storage",
      icon: "/storage/favicon.ico",
    });
  });

  test("rejects missing, empty, or non-string fields", () => {
    expect(normalizeExtension(null)).toBeNull();
    expect(normalizeExtension(undefined)).toBeNull();
    expect(normalizeExtension("demo")).toBeNull();
    expect(normalizeExtension({ id: "x", title: "T" })).toBeNull();
    expect(normalizeExtension({ id: 1, title: "T", path: "/" })).toBeNull();
    expect(normalizeExtension({ id: "", title: "T", path: "/x" })).toBeNull();
    expect(normalizeExtension({ id: "x", title: "", path: "/x" })).toBeNull();
    expect(normalizeExtension({ id: "x", title: "T", path: "" })).toBeNull();
  });
});

describe("extensionIconSrc", () => {
  test("defaults to {path}/icon.svg", () => {
    expect(extensionIconSrc("/storage")).toBe("/storage/icon.svg");
    expect(extensionIconSrc("/storage/")).toBe("/storage/icon.svg");
  });

  test("rejects remote and traversal icons", () => {
    expect(extensionIconSrc("/storage", "https://evil.example/x.png")).toBe(
      "/storage/icon.svg",
    );
    expect(extensionIconSrc("/storage", "//evil.example/x.png")).toBe(
      "/storage/icon.svg",
    );
    expect(extensionIconSrc("/storage", "/storage/../secret.svg")).toBe(
      "/storage/icon.svg",
    );
  });
});

describe("normalizeExtensions", () => {
  test("drops invalid entries and unknown fields", () => {
    expect(
      normalizeExtensions([
        { id: "a", title: "A", path: "/a", foo: 1 },
        { id: "", title: "B", path: "/b" },
        { not: "an extension" },
        null,
      ]),
    ).toEqual([{ id: "a", title: "A", path: "/a", icon: "/a/icon.svg" }]);
  });

  test("empty or non-array is []", () => {
    expect(normalizeExtensions(null)).toEqual([]);
    expect(normalizeExtensions(undefined)).toEqual([]);
    expect(normalizeExtensions({ id: "a" })).toEqual([]);
    expect(normalizeExtensions([])).toEqual([]);
  });
});

describe("dashboard launch tickets", () => {
  const raw = { id: "kafka", title: "Kafka", path: "/kafka" };
  const extension = normalizeExtension({ ...raw, launch_mode: "ticket-v1" })!;
  const ticket = "A".repeat(43);
  test("only enables an explicit known ticket mode for a canonical base", () => {
    expect(extension.launchMode).toEqual("ticket-v1");
    expect(
      normalizeExtension({ ...raw, launch_mode: "ingress" })?.launchMode,
    ).toBeUndefined();
    expect(normalizeExtension({ ...raw, launch_mode: "other" })).toBeNull();
    expect(
      normalizeExtension({ ...raw, launch_mode: "ticket-v1", path: "/kafka/" }),
    ).toBeNull();
  });
  test("requires the action registered by this extension", () => {
    expect(
      validLaunchTicket({ action: "/kafka/session", ticket }, extension),
    ).toBe(true);
    for (const action of [
      "/storage/session",
      "https://elsewhere.example/session",
      "/kafka/session?x=1",
    ]) {
      expect(validLaunchTicket({ action, ticket }, extension)).toBe(false);
    }
    expect(
      validLaunchTicket({ action: "/kafka/session", ticket: "" }, extension),
    ).toBe(false);
    expect(
      validLaunchTicket(
        { action: "/kafka/session", ticket },
        normalizeExtension(raw)!,
      ),
    ).toBe(false);
  });
});
