// Connected Applications: the signed-in user's own MCP OAuth grants.
//
// The endpoints are session-only and same-origin. They are mounted in test
// routers only until the OAuth runtime ships, so a production server answers
// 404 and the settings section stays hidden. Every status is mapped here, and
// none of them goes through the generic API client's 401 redirect.

export const APPLICATIONS_PATH = "/api/auth/connected-applications";
/** The server's page size; a page with a cursor is always exactly this long. */
export const APPLICATIONS_PAGE_SIZE = 50;

export interface ConnectedApplication {
  /** Decimal string: grant IDs are int64 and must not round in JavaScript. */
  grantId: string;
  clientId: string;
  /** Null when the registration changed or was removed; still revocable. */
  clientName: string | null;
  scope: string | null;
  issuedAt: string;
  expiresAt: string;
  /** Null until an access token for this grant is accepted. */
  lastUsedAt: string | null;
}

export interface ApplicationsPage {
  applications: ConnectedApplication[];
  nextBeforeId: string | null;
}

export type ListResult =
  | { kind: "ok"; page: ApplicationsPage }
  | { kind: "not-enabled" | "signed-out" | "refused" | "error" };

export type RevokeResult = {
  kind: "revoked" | "gone" | "signed-out" | "refused" | "error";
};

type Fetch = (input: string, init: RequestInit) => Promise<Response>;

const GRANT_ID = /^[1-9][0-9]{0,18}$/;
const INT64_MAX = 9223372036854775807n;

/** A canonical positive int64 in decimal, as the server emits it. */
export function isGrantId(value: unknown): value is string {
  return (
    typeof value === "string" &&
    GRANT_ID.test(value) &&
    BigInt(value) <= INT64_MAX
  );
}

function isTime(value: unknown): value is string {
  return (
    typeof value === "string" &&
    /^\d{4}-\d{2}-\d{2}T/.test(value) &&
    !Number.isNaN(Date.parse(value))
  );
}

function nonEmpty(value: unknown, max: number): value is string {
  return typeof value === "string" && value.length > 0 && value.length <= max;
}

function parseApplication(raw: unknown): ConnectedApplication | null {
  if (typeof raw !== "object" || raw === null) return null;
  const a = raw as Record<string, unknown>;
  const named = a.client_name !== null || a.effective_scope !== null;
  if (
    !isGrantId(a.grant_id) ||
    !nonEmpty(a.client_id, 255) ||
    !isTime(a.issued_at) ||
    !isTime(a.expires_at) ||
    (a.last_used_at !== null && !isTime(a.last_used_at)) ||
    // Name and scope come and go together with the current registration.
    (named &&
      (!nonEmpty(a.client_name, 255) || !nonEmpty(a.effective_scope, 255)))
  ) {
    return null;
  }
  return {
    grantId: a.grant_id,
    clientId: a.client_id,
    clientName: named ? (a.client_name as string) : null,
    scope: named ? (a.effective_scope as string) : null,
    issuedAt: a.issued_at,
    expiresAt: a.expires_at,
    lastUsedAt: a.last_used_at as string | null,
  };
}

/**
 * Parse one page strictly. IDs must fall strictly below the requested cursor
 * and each other, and a next cursor must equal the last ID of a full page, so
 * a malformed answer can never repeat rows or page forever.
 */
export function parsePage(
  body: unknown,
  before: string | null,
): ApplicationsPage | null {
  if (typeof body !== "object" || body === null) return null;
  const b = body as Record<string, unknown>;
  if (!Array.isArray(b.applications)) return null;
  if (b.applications.length > APPLICATIONS_PAGE_SIZE) return null;
  const applications: ConnectedApplication[] = [];
  let bound = before === null ? null : BigInt(before);
  for (const raw of b.applications) {
    const app = parseApplication(raw);
    if (!app) return null;
    const id = BigInt(app.grantId);
    if (bound !== null && id >= bound) return null;
    bound = id;
    applications.push(app);
  }
  const next = b.next_before_id;
  if (next === undefined) return { applications, nextBeforeId: null };
  if (
    !isGrantId(next) ||
    applications.length !== APPLICATIONS_PAGE_SIZE ||
    next !== applications[applications.length - 1].grantId
  ) {
    return null;
  }
  return { applications, nextBeforeId: next };
}

function init(token: string, method: "GET" | "DELETE"): RequestInit {
  return {
    method,
    headers: { Authorization: `Bearer ${token}`, Accept: "application/json" },
    credentials: "same-origin",
    cache: "no-store",
    redirect: "error",
  };
}

/** List one page of the caller's own connections. Never throws. */
export async function listApplications(
  token: string,
  before: string | null = null,
  f: Fetch = fetch,
): Promise<ListResult> {
  if (before !== null && !isGrantId(before)) return { kind: "error" };
  const url =
    before === null
      ? APPLICATIONS_PATH
      : `${APPLICATIONS_PATH}?before_id=${before}`;
  let res: Response;
  try {
    res = await f(url, init(token, "GET"));
  } catch {
    return { kind: "error" };
  }
  switch (res.status) {
    case 200: {
      let body: unknown;
      try {
        body = await res.json();
      } catch {
        return { kind: "error" };
      }
      const page = parsePage(body, before);
      return page ? { kind: "ok", page } : { kind: "error" };
    }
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

/**
 * Revoke exactly one of the caller's connections. Revocation is idempotent:
 * a repeat after an unclear answer reports "gone", so the user may retry by
 * hand. Nothing here retries on its own.
 */
export async function revokeApplication(
  token: string,
  grantId: string,
  f: Fetch = fetch,
): Promise<RevokeResult> {
  if (!isGrantId(grantId)) return { kind: "error" };
  let res: Response;
  try {
    res = await f(`${APPLICATIONS_PATH}/${grantId}`, init(token, "DELETE"));
  } catch {
    return { kind: "error" };
  }
  switch (res.status) {
    case 204:
      return { kind: "revoked" };
    case 404:
      return { kind: "gone" };
    case 401:
      return { kind: "signed-out" };
    case 403:
      return { kind: "refused" };
    default:
      return { kind: "error" };
  }
}
