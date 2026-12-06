/**
 * Permission-scoped extension catalog. GET /api/extensions returns iframe
 * plugins the current user may launch; an empty list is a valid response.
 */
import { api } from "./client";

export type ExtensionLevel = "view" | "read" | "write";

export interface Extension {
  level?: ExtensionLevel;
  id: string;
  launchMode?: "ticket-v1";
  title: string;
  path: string;
  /** Same-origin path the plugin image serves (default `{path}/icon.svg`). */
  icon: string;
}

/** Same-host path only — no scheme, protocol-relative URL, or `..`. */
export function isSafeExtensionIconPath(icon: string): boolean {
  return (
    icon.startsWith("/") &&
    !icon.startsWith("//") &&
    !icon.includes(":") &&
    !icon.includes("\\") &&
    !icon.includes("..")
  );
}

/** Plugin convention: `{path}/icon.svg` unless a safe `icon` override is set. */
export function extensionIconSrc(path: string, icon?: unknown): string {
  if (typeof icon === "string" && isSafeExtensionIconPath(icon.trim())) {
    return icon.trim();
  }
  return `${path.replace(/\/+$/, "")}/icon.svg`;
}

/** Only expose fields used by the dashboard. Reject unknown launch modes. */
export function normalizeExtension(raw: unknown): Extension | null {
  if (raw == null || typeof raw !== "object" || Array.isArray(raw)) {
    return null;
  }
  const rec = raw as Record<string, unknown>;
  const { id, title, path } = rec;
  if (
    typeof id !== "string" ||
    !id ||
    typeof title !== "string" ||
    !title ||
    typeof path !== "string" ||
    !path
  ) {
    return null;
  }
  const mode = rec.launch_mode;
  if (mode !== undefined && mode !== "ingress" && mode !== "ticket-v1")
    return null;
  if (mode === "ticket-v1" && !/^([/][A-Za-z0-9_-]+)+$/.test(path)) return null;
  const level = rec.level;
  return {
    id,
    title,
    path,
    icon: extensionIconSrc(path, rec.icon),
    ...(mode === "ticket-v1" ? { launchMode: mode } : {}),
    ...(level === "view" || level === "read" || level === "write"
      ? { level }
      : {}),
  };
}

/** Normalize a list payload; non-arrays become []. */
export function normalizeExtensions(raw: unknown): Extension[] {
  if (!Array.isArray(raw)) return [];
  const out: Extension[] = [];
  for (const item of raw) {
    const ext = normalizeExtension(item);
    if (ext) out.push(ext);
  }
  return out;
}

export interface LaunchTicket {
  action: string;
  ticket: string;
}

export function validLaunchTicket(
  data: unknown,
  extension: Extension,
): data is LaunchTicket {
  if (!data || typeof data !== "object" || extension.launchMode !== "ticket-v1")
    return false;
  const { action, ticket } = data as Partial<LaunchTicket>;
  return (
    /^([/][A-Za-z0-9_-]+)+$/.test(extension.path) &&
    action === extension.path + "/session" &&
    typeof ticket === "string" &&
    /^[A-Za-z0-9_-]{43}$/.test(ticket)
  );
}

export const extensionsApi = {
  async issueTicket(
    extension: Extension,
    signal: AbortSignal,
  ): Promise<LaunchTicket> {
    const data = await api.post<unknown>(
      `/extensions/${encodeURIComponent(extension.id)}/launch-ticket`,
      undefined,
      undefined,
      signal,
    );
    if (!validLaunchTicket(data, extension))
      throw new Error("Invalid launch response");
    return data;
  },
  async list(): Promise<Extension[]> {
    const data = await api.get<unknown>("/extensions");
    return normalizeExtensions(data);
  },
};
