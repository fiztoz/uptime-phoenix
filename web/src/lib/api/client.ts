/**
 * Typed API client for Phoenix backend.
 * Base URL from env (default /api). Attaches auth header automatically.
 * A 401 that ends the session clears auth and redirects to login. Structured error handling.
 */

import { loginPathFor } from "#lib/oauth/consent.js";

const API_BASE = import.meta.env.VITE_API_BASE || "/api";

interface ApiError {
  message: string;
  /** HTTP status. Absent when no answer arrived (network error). */
  status?: number;
  code?: string;
  details?: unknown;
}

/**
 * Code of a 401 that refuses the password, code or passkey in the request
 * (credentialRejected in internal/adapters/http/handlers/auth.go). The session
 * is still good, so the caller shows the error.
 */
const CREDENTIAL_REJECTED = "credential_rejected";

class ApiClient {
  private getAuth(): string | null {
    return localStorage.getItem("phoenix_jwt");
  }

  private setAuth(val: string): void {
    localStorage.setItem("phoenix_jwt", val);
  }

  private clearAuth(): void {
    localStorage.removeItem("phoenix_jwt");
  }

  private getHeaders(extra?: Record<string, string>): HeadersInit {
    const headers: HeadersInit = {
      "Content-Type": "application/json",
      ...extra,
    };
    const auth = this.getAuth();
    if (auth) {
      (headers as Record<string, string>).Authorization = `Bearer ${auth}`;
    }
    return headers;
  }

  private async handleResponse<T>(response: Response): Promise<T> {
    if (response.status === 204) return undefined as T;

    const ct = response.headers.get("content-type");
    const data = ct?.includes("json")
      ? await response.json()
      : await response.text();

    if (!response.ok) {
      const body = data as Record<string, unknown>;
      const err: ApiError = {
        message:
          (typeof body?.message === "string" && body.message) ||
          (typeof body?.error === "string" && body.error) ||
          `HTTP ${response.status}`,
        status: response.status,
        code: typeof body?.code === "string" ? body.code : undefined,
        details: data,
      };
      if (response.status === 401 && err.code !== CREDENTIAL_REJECTED) {
        this.clearAuth();
        if (
          typeof window !== "undefined" &&
          !location.pathname.startsWith("/login")
        ) {
          // Keep a pending app authorization on its fixed continuation.
          location.href = loginPathFor(location.pathname);
        }
      }
      throw err;
    }
    return data as T;
  }

  async get<T>(
    path: string,
    params?: Record<string, string | number | boolean>,
    signal?: AbortSignal,
  ): Promise<T> {
    let url = `${API_BASE}${path}`;
    if (params) {
      const qs = new URLSearchParams();
      for (const [k, v] of Object.entries(params))
        if (v != null) qs.append(k, String(v));
      if (qs.toString()) url += `?${qs}`;
    }
    const res = await fetch(url, {
      method: "GET",
      headers: this.getHeaders(),
      signal,
    });
    return this.handleResponse<T>(res);
  }

  async post<T>(
    path: string,
    body?: unknown,
    headers?: Record<string, string>,
    signal?: AbortSignal,
  ): Promise<T> {
    const res = await fetch(`${API_BASE}${path}`, {
      method: "POST",
      signal,
      headers: this.getHeaders(headers),
      body: body ? JSON.stringify(body) : undefined,
    });
    return this.handleResponse<T>(res);
  }

  async put<T>(path: string, body?: unknown): Promise<T> {
    const res = await fetch(`${API_BASE}${path}`, {
      method: "PUT",
      headers: this.getHeaders(),
      body: body ? JSON.stringify(body) : undefined,
    });
    return this.handleResponse<T>(res);
  }

  async patch<T>(path: string, body: unknown): Promise<T> {
    const res = await fetch(`${API_BASE}${path}`, {
      method: "PATCH",
      headers: this.getHeaders(),
      body: JSON.stringify(body),
    });
    return this.handleResponse<T>(res);
  }

  async del<T = void>(
    path: string,
    headers?: Record<string, string>,
  ): Promise<T> {
    const res = await fetch(`${API_BASE}${path}`, {
      method: "DELETE",
      headers: this.getHeaders(headers),
    });
    return this.handleResponse<T>(res);
  }

  setAuthHeader(val: string) {
    this.setAuth(val);
  }
  clearAuthHeader() {
    this.clearAuth();
  }
  getAuthHeader() {
    return this.getAuth();
  }
}

export const api = new ApiClient();
export type { ApiError };
