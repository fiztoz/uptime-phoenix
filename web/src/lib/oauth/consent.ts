/**
 * Browser consent for external MCP clients (OAuth authorization code flow).
 *
 * `/oauth/consent` is the only page a sign-in may continue to. Login carries
 * one fixed flag, never a return URL or any client parameter: the pending
 * request itself stays in an HttpOnly cookie that only the server can read.
 */

export const CONSENT_PATH = "/oauth/consent";
export const CONTINUE_VALUE = "oauth-consent";
export const CONSENT_LOGIN_PATH = `/login?continue=${CONTINUE_VALUE}`;

/** Server request lifetime (`domain.MCPOAuthRequestLifetimeSeconds`). */
export const REQUEST_LIFETIME_SECONDS = 600;

const MARKER_KEY = "phoenix_login_continue";

/** True only for exactly one `continue=oauth-consent`; anything else is a normal sign-in. */
export function wantsConsent(url: {
  searchParams: { getAll(name: string): string[] };
}): boolean {
  const values = url.searchParams.getAll("continue");
  return values.length === 1 && values[0] === CONTINUE_VALUE;
}

/** The page a completed sign-in opens. It is chosen from the fixed flag only. */
export function afterSignIn(consent: boolean): string {
  return consent ? CONSENT_PATH : "/dashboard";
}

/** The sign-in page to use when a session ends while on `pathname`. */
export function loginPathFor(pathname: string): string {
  return pathname === CONSENT_PATH ? CONSENT_LOGIN_PATH : "/login";
}

type MarkerStore = Pick<Storage, "getItem" | "setItem" | "removeItem">;

/**
 * SSO leaves the app and returns to a fixed `/login#oidc_token=` address, so
 * the flag crosses the identity provider in this tab's session storage. It is
 * still a fixed flag, and it lapses with the server request it serves.
 */
export function rememberConsent(store: MarkerStore, now = Date.now()): void {
  store.setItem(MARKER_KEY, `${CONTINUE_VALUE}@${now}`);
}

export function forgetConsent(store: MarkerStore): void {
  store.removeItem(MARKER_KEY);
}

/** Reads without clearing. A stale, future-dated or foreign value is absent. */
export function hasConsentMarker(
  store: MarkerStore,
  now = Date.now(),
): boolean {
  const raw = store.getItem(MARKER_KEY);
  if (raw === null) return false;
  const [value, at, ...rest] = raw.split("@");
  if (
    rest.length !== 0 ||
    value !== CONTINUE_VALUE ||
    !/^\d{1,16}$/.test(at ?? "")
  )
    return false;
  const age = now - Number(at);
  return age >= 0 && age < REQUEST_LIFETIME_SECONDS * 1000;
}

/** Reads and clears, so a later ordinary sign-in in this tab goes to the dashboard. */
export function takeConsentMarker(
  store: MarkerStore,
  now = Date.now(),
): boolean {
  const found = hasConsentMarker(store, now);
  forgetConsent(store);
  return found;
}

/** What an owner can add to read-only access, named like the API key scopes. */
export type Permission = "regional:read" | "mcp";
const PERMISSIONS: Permission[] = ["regional:read", "mcp"];

/** The one spelling the server accepts and stores. */
export function scopeOf(added: Permission[]): string {
  return ["mcp:read", ...PERMISSIONS.filter((p) => added.includes(p))].join(
    " ",
  );
}

/** What a stored scope adds to read-only access, or null when it is unknown. */
export function permissionsIn(scope: string): Permission[] | null {
  const added = PERMISSIONS.filter((p) => scope.split(" ").includes(p));
  return scopeOf(added) === scope ? added : null;
}

/** What the server reviewed for this browser session. Review is not consent. */
export interface ConsentReview {
  reviewId: string;
  userId: number;
  clientId: string;
  clientName: string;
  redirectUri: string;
  resource: string;
  scope: string;
  /** What this account may add. Nothing is added unless the owner picks it. */
  options: Permission[];
  /** Whole seconds left when the server answered. */
  expiresIn: number;
}

export type ReviewResult =
  | { kind: "ok"; review: ConsentReview }
  /** 401: the session ended. Sign in again; the request cookie survives. */
  | { kind: "signed-out" }
  /** 400: expired, replaced by a newer request, already used, or missing. */
  | { kind: "unavailable" }
  /** 404/405: this server does not offer external authorization. */
  | { kind: "not-enabled" }
  /** 403: not the configured HTTPS Phoenix address. */
  | { kind: "refused" }
  /** Network failure, server error or a malformed answer. Safe to review again. */
  | { kind: "error" };

export type DecisionResult =
  /** Committed. Navigate here to return the outcome to the client. */
  | { kind: "redirect"; url: string }
  /** 401: refused before any decision was considered. */
  | { kind: "signed-out" }
  /** 400/403/415: this submission recorded nothing. */
  | { kind: "rejected" }
  /** Anything else. It may have been recorded: never submit again. */
  | { kind: "unknown" };

export type Decision = "allow" | "deny";

type Fetcher = (input: string, init: RequestInit) => Promise<Response>;

const BASE = "/api/auth/mcp-consent";

function request(token: string, init: RequestInit): RequestInit {
  return {
    ...init,
    method: "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      ...(init.headers as Record<string, string>),
    },
    credentials: "same-origin",
    cache: "no-store",
    // The server answers with JSON, never a redirect for fetch to follow.
    redirect: "error",
  };
}

async function json(res: Response): Promise<unknown> {
  try {
    return await res.json();
  } catch {
    return null;
  }
}

function isText(v: unknown, max = 4096): v is string {
  return typeof v === "string" && v.length > 0 && v.length <= max;
}

function isURL(v: unknown, protocols: string[]): v is string {
  if (!isText(v)) return false;
  try {
    return protocols.includes(new URL(v).protocol);
  } catch {
    return false;
  }
}

/** Accepts only the documented projection, so a changed server fails closed. */
export function parseReview(body: unknown): ConsentReview | null {
  if (typeof body !== "object" || body === null || Array.isArray(body))
    return null;
  const b = body as Record<string, unknown>;
  const ok =
    isText(b.review_id, 128) &&
    Number.isSafeInteger(b.user_id) &&
    (b.user_id as number) > 0 &&
    isText(b.client_id, 128) &&
    isText(b.client_name, 256) &&
    isURL(b.redirect_uri, ["https:", "http:"]) &&
    isURL(b.resource, ["https:"]) &&
    isText(b.scope, 128) &&
    (b.options === undefined || Array.isArray(b.options)) &&
    Number.isSafeInteger(b.expires_in) &&
    (b.expires_in as number) >= 1 &&
    (b.expires_in as number) <= REQUEST_LIFETIME_SECONDS;
  if (!ok) return null;
  return {
    reviewId: b.review_id as string,
    userId: b.user_id as number,
    clientId: b.client_id as string,
    clientName: b.client_name as string,
    redirectUri: b.redirect_uri as string,
    resource: b.resource as string,
    scope: b.scope as string,
    options: PERMISSIONS.filter((p) =>
      ((b.options as unknown[]) ?? []).includes(p),
    ),
    expiresIn: b.expires_in as number,
  };
}

/** Reviewing has no side effects; repeating it is always safe. */
export async function reviewConsent(
  token: string,
  f: Fetcher = fetch,
): Promise<ReviewResult> {
  let res: Response;
  try {
    res = await f(`${BASE}/review`, request(token, {}));
  } catch {
    return { kind: "error" };
  }
  switch (res.status) {
    case 200: {
      const review = parseReview(await json(res));
      return review ? { kind: "ok", review } : { kind: "error" };
    }
    case 400:
      return { kind: "unavailable" };
    case 401:
      return { kind: "signed-out" };
    case 403:
      return { kind: "refused" };
    case 404:
    case 405:
      return { kind: "not-enabled" };
    default:
      return { kind: "error" };
  }
}

/** The server appends `?code|error, state, iss` to the exact registered callback. */
export function isCallbackFor(url: string, registered: string): boolean {
  return (
    url.length > registered.length + 1 &&
    url.startsWith(`${registered}?`) &&
    isURL(url, ["https:", "http:"])
  );
}

/**
 * Submits one explicit decision. A missing or unexpected answer is `unknown`:
 * the request is consumed at most once, but the browser cannot tell whether
 * this attempt was the one, so the caller must not submit again.
 */
export async function decideConsent(
  token: string,
  review: Pick<ConsentReview, "reviewId" | "redirectUri">,
  decision: Decision,
  added: Permission[] = [],
  f: Fetcher = fetch,
): Promise<DecisionResult> {
  let res: Response;
  try {
    res = await f(
      `${BASE}/decision`,
      request(token, {
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          review_id: review.reviewId,
          decision,
          ...(decision === "allow" && added.length > 0
            ? { scope: scopeOf(added) }
            : {}),
        }),
      }),
    );
  } catch {
    return { kind: "unknown" };
  }
  switch (res.status) {
    case 200: {
      const body = await json(res);
      const url =
        typeof body === "object" && body !== null
          ? (body as Record<string, unknown>).redirect_uri
          : undefined;
      return typeof url === "string" && isCallbackFor(url, review.redirectUri)
        ? { kind: "redirect", url }
        : { kind: "unknown" };
    }
    case 401:
      return { kind: "signed-out" };
    case 400:
    case 403:
    case 415:
      return { kind: "rejected" };
    default:
      return { kind: "unknown" };
  }
}
