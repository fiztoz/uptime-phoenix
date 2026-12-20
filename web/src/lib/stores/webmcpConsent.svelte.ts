/**
 * Browser assistant (WebMCP) consent, asked once per sign-in.
 *
 * Kept only in this browser: no server operation can opt a user in. A grant
 * names the sign-in it was given for by a fingerprint of that session's token,
 * so a new sign-in, another account or a sign-out never inherits it, while
 * reloads and other tabs of the same sign-in share it. The token itself is
 * already in localStorage, so its fingerprint reveals nothing new.
 * Revoking clears it in every tab at once through the storage event.
 */

export const WEBMCP_CONSENT_KEY = "phoenix_webmcp_consent";

/** A short, stable fingerprint (cyrb53) naming one session token. */
export function sessionFingerprint(token: string): string {
  let h1 = 0xdeadbeef;
  let h2 = 0x41c6ce57;
  for (let i = 0; i < token.length; i++) {
    const ch = token.charCodeAt(i);
    h1 = Math.imul(h1 ^ ch, 2654435761);
    h2 = Math.imul(h2 ^ ch, 1597334677);
  }
  h1 =
    Math.imul(h1 ^ (h1 >>> 16), 2246822507) ^
    Math.imul(h2 ^ (h2 >>> 13), 3266489909);
  h2 =
    Math.imul(h2 ^ (h2 >>> 16), 2246822507) ^
    Math.imul(h1 ^ (h1 >>> 13), 3266489909);
  return `v1:${(4294967296 * (2097151 & h2) + (h1 >>> 0)).toString(16)}`;
}

export interface ConsentStorage {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

/** Build a consent store over the given storage and storage-event source. */
export function createWebMcpConsent(
  storage: ConsentStorage | null,
  events: EventTarget | null,
) {
  const read = (): string | null => {
    try {
      return storage?.getItem(WEBMCP_CONSENT_KEY) ?? null;
    } catch {
      return null;
    }
  };
  let stored = $state<string | null>(read());

  // Another tab granted, revoked, signed out or cleared storage.
  events?.addEventListener("storage", (event) => {
    const key = (event as StorageEvent).key;
    if (key === null || key === WEBMCP_CONSENT_KEY) stored = read();
  });

  return {
    /** Whether the user allowed browser assistant access for this sign-in. */
    grantedFor(session: string | null | undefined): boolean {
      return !!session && stored === sessionFingerprint(session);
    },
    /** Allow access for the sign-in that holds `session`, and no other. */
    grant(session: string): void {
      const value = sessionFingerprint(session);
      try {
        storage?.setItem(WEBMCP_CONSENT_KEY, value);
      } catch {
        // Storage refused: the grant still holds for this tab.
      }
      stored = value;
    },
    /** Withdraw access in every tab. Used to turn it off and on sign-out. */
    revoke(): void {
      try {
        storage?.removeItem(WEBMCP_CONSENT_KEY);
      } catch {
        // Nothing stored to remove.
      }
      stored = null;
    },
  };
}

export const webMcpConsent = createWebMcpConsent(
  typeof localStorage === "undefined" ? null : localStorage,
  typeof window === "undefined" ? null : window,
);
