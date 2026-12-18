/**
 * API key management wrappers (create returns one-time plaintext key).
 */
import { api } from "./client";

import type { Extension } from "./extensions";

export type ApiKeyScope =
  | "read"
  | "write"
  | "metrics"
  | "mcp"
  | "mcp:read"
  | "regional:read"
  | `ext:${string}`;

/** Catalog levels already include wildcard grants and admin access. */
export function availableKeyScopes(
  isAdmin: boolean,
  extensions: Extension[],
): ApiKeyScope[] {
  const scopes: ApiKeyScope[] = ["read", "mcp", "mcp:read"];
  if (isAdmin) scopes.push("write", "metrics", "ext:*", "regional:read");
  for (const ext of extensions) {
    if (isAdmin || ext.level === "read" || ext.level === "write") {
      scopes.push(`ext:${ext.id}`, `ext:${ext.id}:read`);
    }
  }
  return scopes;
}

export function validSelfServiceExpiry(
  value: string,
  maxAgeDays: number,
  now = Date.now(),
): boolean {
  const expiry = new Date(value).getTime();
  return expiry > now && expiry <= now + maxAgeDays * 86_400_000;
}

export interface ApiKey {
  id: number;
  user_id?: number;
  name: string;
  active: boolean;
  scopes: ApiKeyScope[];
  expires_at?: string | null;
  last_used_at?: string | null;
  created_at: string;
}

export interface CreateApiKeyInput {
  name: string;
  scopes?: ApiKeyScope[];
  expires_at?: string | null;
}

/** Response when a key is created — plaintext shown once. */
export interface CreateApiKeyResponse {
  api_key: ApiKey;
  key: string;
}

function keyManagement(path: string) {
  return {
    async list(): Promise<ApiKey[]> {
      return api.get<ApiKey[]>(path);
    },

    async create(input: CreateApiKeyInput): Promise<CreateApiKeyResponse> {
      return api.post<CreateApiKeyResponse>(path, input);
    },

    async revoke(id: number): Promise<void> {
      return api.del(`${path}/${id}`);
    },
  };
}

export const apiKeysApi = keyManagement("/api-keys");
export const myApiKeysApi = keyManagement("/me/api-keys");
