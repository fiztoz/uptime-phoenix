import { expect, test } from "bun:test";
import {
  APPLICATIONS_PAGE_SIZE,
  isGrantId,
  listApplications,
  parsePage,
  revokeApplication,
  type ListResult,
  type RevokeResult,
} from "./applications";

const item = (id: string, overrides: Record<string, unknown> = {}) => ({
  grant_id: id,
  client_id: "desktop",
  client_name: "Desktop",
  effective_scope: "mcp:read",
  issued_at: "2026-12-01T08:00:00Z",
  expires_at: "2026-12-31T08:00:00Z",
  last_used_at: null,
  ...overrides,
});

/** A full page of descending IDs from `top`, with an optional cursor. */
function fullPage(top: number, next?: string) {
  const applications = Array.from({ length: APPLICATIONS_PAGE_SIZE }, (_, i) =>
    item(String(top - i)),
  );
  return next === undefined
    ? { applications }
    : { applications, next_before_id: next };
}

function respond(status: number, body?: unknown) {
  const calls: { url: string; init: RequestInit }[] = [];
  const f = async (url: string, init: RequestInit) => {
    calls.push({ url, init });
    return new Response(body === undefined ? null : JSON.stringify(body), {
      status,
    });
  };
  return { calls, f };
}

test("grant IDs are canonical positive int64 decimals", () => {
  for (const ok of ["1", "42", "9223372036854775807"]) {
    expect(isGrantId(ok)).toBe(true);
  }
  for (const bad of [
    "0",
    "01",
    "-1",
    "1.0",
    " 1",
    "1e3",
    "9223372036854775808",
    "",
    1,
    null,
  ]) {
    expect(isGrantId(bad)).toBe(false);
  }
});

test("a page parses strictly and keeps unavailable registrations revocable", () => {
  const page = parsePage(
    {
      applications: [
        item("9", { last_used_at: "2026-12-18T10:00:00Z" }),
        item("4", { client_name: null, effective_scope: null }),
      ],
    },
    null,
  );
  expect(page).toEqual({
    applications: [
      {
        grantId: "9",
        clientId: "desktop",
        clientName: "Desktop",
        scope: "mcp:read",
        issuedAt: "2026-12-01T08:00:00Z",
        expiresAt: "2026-12-31T08:00:00Z",
        lastUsedAt: "2026-12-18T10:00:00Z",
      },
      {
        grantId: "4",
        clientId: "desktop",
        clientName: null,
        scope: null,
        issuedAt: "2026-12-01T08:00:00Z",
        expiresAt: "2026-12-31T08:00:00Z",
        lastUsedAt: null,
      },
    ],
    nextBeforeId: null,
  });
  expect(parsePage({ applications: [] }, null)).toEqual({
    applications: [],
    nextBeforeId: null,
  });

  for (const bad of [
    null,
    {},
    { applications: {} },
    { applications: [item("9", { grant_id: 9 })] },
    { applications: [item("9", { client_id: "" })] },
    { applications: [item("9", { issued_at: "yesterday" })] },
    { applications: [item("9", { last_used_at: "2026-13-45T00:00:00Z" })] },
    // Name and scope only come and go together.
    { applications: [item("9", { client_name: null })] },
    { applications: [item("9", { effective_scope: null })] },
    { applications: [item("9", { client_name: "" })] },
  ]) {
    expect(parsePage(bad, null)).toBeNull();
  }
});

test("order and cursor rules stop repeated rows and endless paging", () => {
  // Strictly descending within a page, and strictly below the requested cursor.
  expect(parsePage({ applications: [item("4"), item("9")] }, null)).toBeNull();
  expect(parsePage({ applications: [item("4"), item("4")] }, null)).toBeNull();
  expect(parsePage({ applications: [item("50")] }, "50")).toBeNull();
  expect(parsePage({ applications: [item("49")] }, "50")).not.toBeNull();

  // A cursor only on a full page, and only equal to its last grant ID.
  expect(parsePage(fullPage(100, "51"), null)?.nextBeforeId).toBe("51");
  expect(parsePage(fullPage(100, "50"), null)).toBeNull();
  expect(parsePage(fullPage(100, "52"), null)).toBeNull();
  expect(
    parsePage({ applications: [item("9")], next_before_id: "9" }, null),
  ).toBeNull();
  expect(parsePage(fullPage(100, ""), null)).toBeNull();

  const tooMany = fullPage(100);
  tooMany.applications.push(item("1"));
  expect(parsePage(tooMany, null)).toBeNull();
});

test("listing sends one session-only GET and maps every status", async () => {
  const ok = respond(200, fullPage(100, "51"));
  const first = await listApplications("jwt", null, ok.f);
  expect(first.kind).toBe("ok");
  expect(ok.calls).toHaveLength(1);
  expect(ok.calls[0].url).toBe("/api/auth/connected-applications");
  expect(ok.calls[0].init).toMatchObject({
    method: "GET",
    headers: { Authorization: "Bearer jwt" },
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  expect(ok.calls[0].init.body).toBeUndefined();

  const next = respond(200, { applications: [item("50")] });
  expect((await listApplications("jwt", "51", next.f)).kind).toBe("ok");
  expect(next.calls[0].url).toBe(
    "/api/auth/connected-applications?before_id=51",
  );

  // A cursor that is not a canonical ID is never sent.
  const unsent = respond(200, { applications: [] });
  expect((await listApplications("jwt", "5&x=1", unsent.f)).kind).toBe("error");
  expect(unsent.calls).toHaveLength(0);

  const cases: [number, ListResult["kind"]][] = [
    [401, "signed-out"],
    [403, "refused"],
    [404, "not-enabled"],
    [405, "not-enabled"],
    [400, "error"],
    [500, "error"],
    [503, "error"],
  ];
  for (const [status, kind] of cases) {
    expect((await listApplications("jwt", null, respond(status).f)).kind).toBe(
      kind,
    );
  }
  expect(
    (await listApplications("jwt", null, respond(200, { nope: 1 }).f)).kind,
  ).toBe("error");
  const offline = async () => {
    throw new TypeError("network");
  };
  expect((await listApplications("jwt", null, offline)).kind).toBe("error");
});

test("revoking sends one DELETE for exactly one grant", async () => {
  const ok = respond(204);
  expect((await revokeApplication("jwt", "42", ok.f)).kind).toBe("revoked");
  expect(ok.calls).toHaveLength(1);
  expect(ok.calls[0].url).toBe("/api/auth/connected-applications/42");
  expect(ok.calls[0].init).toMatchObject({
    method: "DELETE",
    headers: { Authorization: "Bearer jwt" },
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  });
  expect(ok.calls[0].init.body).toBeUndefined();

  for (const bad of ["0", "4/2", "../users", "42?x=1"]) {
    const unsent = respond(204);
    expect((await revokeApplication("jwt", bad, unsent.f)).kind).toBe("error");
    expect(unsent.calls).toHaveLength(0);
  }

  const cases: [number, RevokeResult["kind"]][] = [
    [404, "gone"],
    [401, "signed-out"],
    [403, "refused"],
    [200, "error"],
    [400, "error"],
    [503, "error"],
  ];
  for (const [status, kind] of cases) {
    expect((await revokeApplication("jwt", "42", respond(status).f)).kind).toBe(
      kind,
    );
  }
  const offline = async () => {
    throw new TypeError("network");
  };
  expect((await revokeApplication("jwt", "42", offline)).kind).toBe("error");
});
