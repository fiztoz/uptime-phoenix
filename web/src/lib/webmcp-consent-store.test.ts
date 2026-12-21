/// <reference types="bun-types" />
import { describe, expect, test } from "bun:test";

const { createWebMcpConsent, sessionFingerprint, WEBMCP_CONSENT_KEY } =
  await import("./stores/webmcpConsent.svelte");

class MemoryStorage {
  #items = new Map<string, string>();
  getItem(key: string) {
    return this.#items.get(key) ?? null;
  }
  setItem(key: string, value: string) {
    this.#items.set(key, value);
  }
  removeItem(key: string) {
    this.#items.delete(key);
  }
}

function storageEvent(key: string | null): Event {
  return Object.assign(new Event("storage"), { key });
}

const SIGN_IN_A = "header.eyJzdWIiOjEsImlhdCI6MX0.signature-a";
const SIGN_IN_B = "header.eyJzdWIiOjEsImlhdCI6Mn0.signature-b";

describe("WebMCP consent store", () => {
  test("starts withdrawn and never grants a missing session", () => {
    const consent = createWebMcpConsent(new MemoryStorage(), new EventTarget());
    expect(consent.grantedFor(SIGN_IN_A)).toBe(false);
    expect(consent.grantedFor(null)).toBe(false);
    expect(consent.grantedFor("")).toBe(false);
  });

  test("a grant holds for its own sign-in only", () => {
    const consent = createWebMcpConsent(new MemoryStorage(), new EventTarget());
    consent.grant(SIGN_IN_A);
    expect(consent.grantedFor(SIGN_IN_A)).toBe(true);
    expect(consent.grantedFor(SIGN_IN_B)).toBe(false);
  });

  test("reloads and other tabs of the same sign-in share the grant", () => {
    const storage = new MemoryStorage();
    createWebMcpConsent(storage, new EventTarget()).grant(SIGN_IN_A);
    const reloaded = createWebMcpConsent(storage, new EventTarget());
    expect(reloaded.grantedFor(SIGN_IN_A)).toBe(true);
    expect(reloaded.grantedFor(SIGN_IN_B)).toBe(false);
  });

  test("revoke withdraws it and clears storage", () => {
    const storage = new MemoryStorage();
    const consent = createWebMcpConsent(storage, new EventTarget());
    consent.grant(SIGN_IN_A);
    consent.revoke();
    expect(consent.grantedFor(SIGN_IN_A)).toBe(false);
    expect(storage.getItem(WEBMCP_CONSENT_KEY)).toBeNull();
  });

  test("another tab turning it off, signing out or clearing storage withdraws it here", () => {
    const storage = new MemoryStorage();
    const events = new EventTarget();
    const here = createWebMcpConsent(storage, events);
    here.grant(SIGN_IN_A);

    storage.removeItem(WEBMCP_CONSENT_KEY);
    events.dispatchEvent(storageEvent(WEBMCP_CONSENT_KEY));
    expect(here.grantedFor(SIGN_IN_A)).toBe(false);

    here.grant(SIGN_IN_A);
    storage.removeItem(WEBMCP_CONSENT_KEY);
    events.dispatchEvent(storageEvent(null));
    expect(here.grantedFor(SIGN_IN_A)).toBe(false);
  });

  test("another tab's grant for this sign-in applies here; unrelated keys change nothing", () => {
    const storage = new MemoryStorage();
    const events = new EventTarget();
    const here = createWebMcpConsent(storage, events);

    storage.setItem(WEBMCP_CONSENT_KEY, sessionFingerprint(SIGN_IN_A));
    events.dispatchEvent(storageEvent("phoenix_theme"));
    expect(here.grantedFor(SIGN_IN_A)).toBe(false);
    events.dispatchEvent(storageEvent(WEBMCP_CONSENT_KEY));
    expect(here.grantedFor(SIGN_IN_A)).toBe(true);
  });

  test("the fingerprint is stable, distinct per sign-in and does not contain the token", () => {
    expect(sessionFingerprint(SIGN_IN_A)).toBe(sessionFingerprint(SIGN_IN_A));
    expect(sessionFingerprint(SIGN_IN_A)).not.toBe(
      sessionFingerprint(SIGN_IN_B),
    );
    expect(sessionFingerprint(SIGN_IN_A)).not.toContain("signature");
    expect(sessionFingerprint(SIGN_IN_A)).toMatch(/^v1:[0-9a-f]+$/);
  });

  test("storage that refuses writes still grants for this tab, and never throws", () => {
    const refusing = {
      getItem: () => {
        throw new Error("blocked");
      },
      setItem: () => {
        throw new Error("blocked");
      },
      removeItem: () => {
        throw new Error("blocked");
      },
    };
    const consent = createWebMcpConsent(refusing, new EventTarget());
    expect(consent.grantedFor(SIGN_IN_A)).toBe(false);
    consent.grant(SIGN_IN_A);
    expect(consent.grantedFor(SIGN_IN_A)).toBe(true);
    consent.revoke();
    expect(consent.grantedFor(SIGN_IN_A)).toBe(false);
  });
});
