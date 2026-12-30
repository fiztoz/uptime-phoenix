import { expect, test } from "bun:test";
import {
  CONSENT_LOGIN_PATH,
  CONSENT_PATH,
  afterSignIn,
  decideConsent,
  hasConsentMarker,
  isCallbackFor,
  loginPathFor,
  parseReview,
  permissionsIn,
  rememberConsent,
  reviewConsent,
  scopeOf,
  takeConsentMarker,
  wantsConsent,
  type Decision,
  type DecisionResult,
  type Permission,
  type ReviewResult,
} from "./consent";

const wire = {
  review_id: "A".repeat(43),
  user_id: 7,
  client_id: "desktop",
  client_name: "Desktop",
  redirect_uri: "http://127.0.0.1:8001/callback",
  resource: "https://phoenix.example/api/mcp",
  scope: "mcp:read",
  expires_in: 540,
};

function memory(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
    clear: () => m.clear(),
    key: () => null,
    get length() {
      return m.size;
    },
  };
}

type Call = { url: string; init: RequestInit };
function fake(respond: () => Response | Promise<Response>) {
  const calls: Call[] = [];
  const f = async (url: string, init: RequestInit) => {
    calls.push({ url, init });
    return respond();
  };
  return { f, calls };
}
const reply = (status: number, body?: unknown) => () =>
  new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });

test("sign-in continues only to the fixed consent page", () => {
  const at = (q: string) => new URL(`https://phoenix.example/login${q}`);
  expect(wantsConsent(at("?continue=oauth-consent"))).toBe(true);
  for (const q of [
    "",
    "?continue=",
    "?continue=/oauth/consent",
    "?continue=https://evil.example",
    "?continue=OAUTH-CONSENT",
    "?continue=oauth-consent&continue=oauth-consent",
    "?next=/oauth/consent",
  ]) {
    expect(wantsConsent(at(q))).toBe(false);
  }
  expect(afterSignIn(true)).toBe(CONSENT_PATH);
  expect(afterSignIn(false)).toBe("/dashboard");
  expect(loginPathFor(CONSENT_PATH)).toBe(CONSENT_LOGIN_PATH);
  expect(loginPathFor("/oauth/consent/")).toBe("/login");
  expect(loginPathFor("/dashboard")).toBe("/login");
});

test("the SSO marker is a fixed flag that lapses with the request", () => {
  const s = memory();
  const t = 1_700_000_000_000;
  expect(hasConsentMarker(s, t)).toBe(false);
  rememberConsent(s, t);
  expect(hasConsentMarker(s, t + 599_999)).toBe(true);
  expect(hasConsentMarker(s, t + 600_000)).toBe(false);
  expect(hasConsentMarker(s, t - 1)).toBe(false);
  expect(takeConsentMarker(s, t + 1)).toBe(true);
  expect(takeConsentMarker(s, t + 2)).toBe(false);
  for (const forged of [
    "oauth-consent",
    "/oauth/consent@1",
    `https://x@${t}`,
    `oauth-consent@${t}@1`,
    "oauth-consent@1e3",
  ]) {
    s.setItem("phoenix_login_continue", forged);
    expect(hasConsentMarker(s, t)).toBe(false);
  }
  rememberConsent(s, t);
  expect(takeConsentMarker(s, t + 600_000)).toBe(false);
  expect(s.getItem("phoenix_login_continue")).toBeNull();
});

test("review parsing accepts only the documented projection", () => {
  expect(parseReview(wire)).toEqual({
    reviewId: wire.review_id,
    userId: 7,
    clientId: "desktop",
    clientName: "Desktop",
    redirectUri: wire.redirect_uri,
    resource: wire.resource,
    scope: "mcp:read",
    options: [],
    expiresIn: 540,
  });
  for (const change of [
    { review_id: "" },
    { user_id: 0 },
    { user_id: "7" },
    { user_id: 1.5 },
    { client_name: "" },
    { redirect_uri: "javascript:alert(1)" },
    { redirect_uri: "not a url" },
    { resource: "http://phoenix.example/api/mcp" },
    { expires_in: 0 },
    { expires_in: 601 },
    { expires_in: 12.5 },
    { scope: 3 },
    { options: "mcp" },
  ]) {
    expect(parseReview({ ...wire, ...change })).toBeNull();
  }
  expect(parseReview(null)).toBeNull();
  expect(parseReview([wire])).toBeNull();
});

test("review sends the session and no parameters, and maps every status", async () => {
  const ok = fake(reply(200, wire));
  const result = await reviewConsent("jwt-1", ok.f);
  expect(result).toEqual({ kind: "ok", review: parseReview(wire)! });
  const [{ url, init }] = ok.calls;
  expect(url).toBe("/api/auth/mcp-consent/review");
  expect(init.method).toBe("POST");
  expect(init.body).toBeUndefined();
  expect(init.headers).toEqual({ Authorization: "Bearer jwt-1" });
  expect(init.credentials).toBe("same-origin");
  expect(init.redirect).toBe("error");
  expect(init.cache).toBe("no-store");

  const cases: [number, ReviewResult["kind"]][] = [
    [400, "unavailable"],
    [401, "signed-out"],
    [403, "refused"],
    [404, "not-enabled"],
    [405, "not-enabled"],
    [500, "error"],
    [503, "error"],
  ];
  for (const [status, kind] of cases) {
    expect((await reviewConsent("jwt", fake(reply(status)).f)).kind).toBe(kind);
  }
  expect(
    (await reviewConsent("jwt", fake(reply(200, { ...wire, user_id: -1 })).f))
      .kind,
  ).toBe("error");
  const offline = fake(() => Promise.reject(new TypeError("offline")));
  expect((await reviewConsent("jwt", offline.f)).kind).toBe("error");
});

test("the returned callback must extend the exact reviewed registration", () => {
  const cb = wire.redirect_uri;
  expect(
    isCallbackFor(`${cb}?code=x&state=s&iss=https%3A%2F%2Fphoenix.example`, cb),
  ).toBe(true);
  for (const url of [
    cb,
    `${cb}?`,
    `${cb}/other?code=x`,
    `${cb}#?code=x`,
    `http://127.0.0.1:8002/callback?code=x`,
    `https://evil.example/?${cb}`,
  ]) {
    expect(isCallbackFor(url, cb)).toBe(false);
  }
});

test("a decision is one exact JSON object and only a valid callback counts as success", async () => {
  const review = parseReview(wire)!;
  const callback = `${wire.redirect_uri}?error=access_denied&iss=https%3A%2F%2Fphoenix.example&state=s`;
  const ok = fake(reply(200, { redirect_uri: callback }));
  expect(await decideConsent("jwt-2", review, "deny", ["mcp"], ok.f)).toEqual({
    kind: "redirect",
    url: callback,
  });
  const [{ url, init }] = ok.calls;
  expect(url).toBe("/api/auth/mcp-consent/decision");
  expect(init.method).toBe("POST");
  expect(init.body).toBe(`{"review_id":"${wire.review_id}","decision":"deny"}`);
  expect(init.headers).toEqual({
    Authorization: "Bearer jwt-2",
    "Content-Type": "application/json",
  });
  expect(init.redirect).toBe("error");
  expect(init.credentials).toBe("same-origin");

  const cases: [number, DecisionResult["kind"]][] = [
    [400, "rejected"],
    [403, "rejected"],
    [415, "rejected"],
    [401, "signed-out"],
    [500, "unknown"],
    [502, "unknown"],
    [503, "unknown"],
    [504, "unknown"],
  ];
  for (const [status, kind] of cases) {
    expect(
      (await decideConsent("jwt", review, "allow", [], fake(reply(status)).f))
        .kind,
    ).toBe(kind);
  }
  // A committed answer that cannot be delivered is still not a success.
  for (const body of [
    {},
    { redirect_uri: "https://evil.example/?code=x" },
    "text",
    null,
  ]) {
    expect(
      (
        await decideConsent(
          "jwt",
          review,
          "allow",
          [],
          fake(reply(200, body)).f,
        )
      ).kind,
    ).toBe("unknown");
  }
  const lost = fake(() => Promise.reject(new TypeError("connection reset")));
  expect((await decideConsent("jwt", review, "allow", [], lost.f)).kind).toBe(
    "unknown",
  );
  expect(lost.calls).toHaveLength(1);
});

test("the owner's choice has one spelling and starts at read only", async () => {
  expect(scopeOf([])).toBe("mcp:read");
  expect(scopeOf(["mcp", "regional:read"])).toBe("mcp:read regional:read mcp");
  expect(permissionsIn("mcp:read")).toEqual([]);
  expect(permissionsIn("mcp:read mcp")).toEqual(["mcp"]);
  for (const unknown of ["", "mcp", "mcp:read mcp regional:read", "write"]) {
    expect(permissionsIn(unknown)).toBeNull();
  }
  // Offers this page does not know are not shown.
  expect(
    parseReview({ ...wire, options: ["mcp", "ext:*", 4] })?.options,
  ).toEqual(["mcp"]);

  const review = parseReview(wire)!;
  const sent = async (...args: [Decision, Permission[]?]) => {
    const server = fake(reply(400));
    await decideConsent("jwt", review, args[0], args[1], server.f);
    return JSON.parse(server.calls[0].init.body as string);
  };
  const id = { review_id: wire.review_id };
  expect(await sent("allow")).toEqual({ ...id, decision: "allow" });
  expect(await sent("allow", ["mcp"])).toEqual({
    ...id,
    decision: "allow",
    scope: "mcp:read mcp",
  });
  expect(await sent("deny", ["mcp"])).toEqual({ ...id, decision: "deny" });
});
