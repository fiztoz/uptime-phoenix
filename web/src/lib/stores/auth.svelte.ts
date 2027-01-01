/**
 * Auth store using runes. Manages user, JWT in localStorage, login/register/2FA flows.
 * Single source for authentication state.
 */
import { goto } from "$app/navigation";
import {
  authApi,
  normalizeUser,
  type Setup2FAResponse,
  type User,
} from "#lib/api/auth.js";
import { api } from "#lib/api/client.js";
import { monitorGroupsCatalog } from "#lib/api/monitorGroups.js";
import { tagsCatalog } from "#lib/api/tags.js";
import { dashboardInsights } from "#lib/api/insights.js";
import { clearMonitorSnapshotCache } from "#lib/monitor-snapshot-cache.js";
import { webauthnApi } from "#lib/api/webauthn.js";
import { endsSession } from "#lib/session-check.js";
import { toast } from "svelte-sonner";
import { CONSENT_LOGIN_PATH } from "#lib/oauth/consent.js";
import { webMcpConsent } from "#lib/stores/webmcpConsent.svelte.js";

function createAuthStore() {
  let user = $state<User | null>(null);
  const initialJwt =
    typeof localStorage !== "undefined"
      ? localStorage.getItem("phoenix_jwt")
      : null;
  let jwt = $state<string | null>(initialJwt);

  $effect.root(() => {
    $effect(() => {
      if (typeof localStorage === "undefined") return;
      if (jwt) {
        localStorage.setItem("phoenix_jwt", jwt);
        api.setAuthHeader(jwt);
      } else {
        localStorage.removeItem("phoenix_jwt");
        api.clearAuthHeader();
      }
    });
  });

  let isAuthenticated = $derived(user !== null);

  async function login(
    username: string,
    password: string,
  ): Promise<{ requires_2fa?: boolean; ticket?: string }> {
    try {
      const res = await authApi.login(username, password);
      if (res.requires_2fa && res.ticket) {
        return { requires_2fa: true, ticket: res.ticket };
      }
      if (res.token && res.user) {
        jwt = res.token;
        user = normalizeUser(res.user);
        toast.success("Logged in successfully");
        return {};
      }
      throw new Error("Unexpected login response");
    } catch (err: any) {
      const msg = err?.message || "Login failed";
      toast.error(msg);
      throw err;
    }
  }

  async function verify2FA(ticket: string, otp: string): Promise<void> {
    try {
      const res = await authApi.verify2FA(ticket, otp);
      if (res.token && res.user) {
        jwt = res.token;
        user = normalizeUser(res.user);
        toast.success("2FA verified");
      }
    } catch (err: any) {
      toast.error(err?.message || "2FA verification failed");
      throw err;
    }
  }

  async function passkeyLogin(username: string): Promise<void> {
    // Passwordless first-factor login: a valid passkey assertion yields a
    // session directly, reusing the same jwt/user assignment as 2FA verify.
    const res = await webauthnApi.login(username);
    if (res.token && res.user) {
      jwt = res.token;
      user = normalizeUser(res.user);
      toast.success("Signed in with passkey");
      return;
    }
    throw new Error("Unexpected passkey login response");
  }

  async function register(
    username: string,
    password: string,
    setupToken: string,
  ): Promise<void> {
    try {
      const res = await authApi.register(username, password, setupToken);
      jwt = res.token;
      user = normalizeUser(res.user);
      toast.success("Account created");
    } catch (err: any) {
      toast.error(err?.message || "Registration failed");
      throw err;
    }
  }

  /** Accept a session JWT issued by the OIDC callback handoff. */
  async function completeOIDC(token: string): Promise<void> {
    jwt = token;
    api.setAuthHeader(token);
    const res = await authApi.me();
    user = res.user;
    toast.success("Signed in with SSO");
  }

  /**
   * `after === "consent"` returns to sign-in with the fixed app-authorization
   * continuation, for switching accounts mid-review. Nothing else is accepted.
   */
  function logout(after?: "consent"): void {
    user = null;
    jwt = null;
    api.clearAuthHeader();
    // Browser assistant access ends with the sign-in, in every tab.
    webMcpConsent.revoke();
    clearMonitorSnapshotCache();
    monitorGroupsCatalog.clear();
    tagsCatalog.clear();
    dashboardInsights.clear();
    toast.info("Logged out");
    goto(after === "consent" ? CONSENT_LOGIN_PATH : "/login", {
      replace: true,
    });
  }

  /**
   * Restores the signed-in user from the stored session. Returns false when the
   * hub gave no answer about it: the session then stays as it is, and the
   * caller asks again later.
   */
  async function loadUser(): Promise<boolean> {
    if (typeof localStorage === "undefined") return true;
    const stored = localStorage.getItem("phoenix_jwt");
    if (!stored) {
      user = null;
      return true;
    }
    try {
      api.setAuthHeader(stored);
      const res = await authApi.me();
      user = res.user;
      jwt = stored;
    } catch (err) {
      if (!endsSession(err)) return false;
      user = null;
      jwt = null;
      api.clearAuthHeader();
      webMcpConsent.revoke();
      clearMonitorSnapshotCache();
      monitorGroupsCatalog.clear();
      tagsCatalog.clear();
      dashboardInsights.clear();
    }
    return true;
  }

  async function setup2FA(factorTicket: string): Promise<Setup2FAResponse> {
    return authApi.setup2FA(factorTicket);
  }

  async function enable2FA(otp: string): Promise<void> {
    await authApi.enable2FA(otp);
    if (user) {
      user.two_factor_enabled = true;
      user.totp_enabled = true;
    }
    toast.success("2FA enabled");
  }

  async function disable2FA(password: string, token: string): Promise<void> {
    await authApi.disable2FA(password, token);
    if (user) {
      user.two_factor_enabled = false;
      user.totp_enabled = false;
    }
    toast.success("2FA disabled");
  }

  if (initialJwt) {
    api.setAuthHeader(initialJwt);
  }

  return {
    get user() {
      return user;
    },
    get jwt() {
      return jwt;
    },
    get isAuthenticated() {
      return isAuthenticated;
    },
    login,
    verify2FA,
    passkeyLogin,
    completeOIDC,
    register,
    logout,
    loadUser,
    setup2FA,
    enable2FA,
    disable2FA,
  };
}

export const auth = createAuthStore();
