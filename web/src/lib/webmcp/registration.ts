import {
  projectInvestigation,
  type InvestigationSnapshot,
} from "./investigation.js";

// Keep the experimental document API isolated from the rest of the application.
// https://webmachinelearning.github.io/webmcp/ — registration and invocation
// have separate lifetimes. Withdrawing the tool alone doesn't cancel a read.
export interface WebMcpTool {
  name: string;
  description: string;
  annotations: { readOnlyHint: true };
  inputSchema: {
    type: "object";
    properties: Record<string, never>;
    additionalProperties: false;
  };
  execute(
    input: unknown,
    options?: { signal?: AbortSignal },
  ): Promise<
    | { ok: true; data: InvestigationSnapshot }
    | {
        ok: false;
        error:
          | "unavailable"
          | "invalid_arguments"
          | "request_failed"
          | "malformed_response";
      }
  >;
}

export interface ModelContextLike {
  registerTool(
    tool: WebMcpTool,
    options: { signal: AbortSignal },
  ): Promise<void>;
}

export function eligibleContext(
  win: Window,
  enabled: boolean,
  monitorId: number,
): ModelContextLike | null {
  if (
    !enabled ||
    !win.isSecureContext ||
    win.self !== win.top ||
    !Number.isSafeInteger(monitorId) ||
    monitorId < 1
  )
    return null;
  if (win.location.pathname.replace(/\/$/, "") !== `/monitors/${monitorId}`)
    return null;
  try {
    const context = (
      win.document as Document & { modelContext?: ModelContextLike }
    ).modelContext;
    return typeof context?.registerTool === "function" ? context : null;
  } catch {
    return null;
  }
}

export async function registerInvestigationTool(options: {
  modelContext: ModelContextLike;
  monitorId: number;
  description: string;
  signal: AbortSignal;
  isCurrent: () => boolean;
  fetchInvestigation: (id: number, signal: AbortSignal) => Promise<unknown>;
}): Promise<boolean> {
  const {
    modelContext,
    monitorId,
    description,
    signal,
    isCurrent,
    fetchInvestigation,
  } = options;
  if (signal.aborted || !isCurrent()) return false;
  const tool: WebMcpTool = {
    name: "phoenix_investigate_current_monitor",
    description,
    annotations: { readOnlyHint: true },
    inputSchema: {
      type: "object",
      properties: {},
      additionalProperties: false,
    },
    async execute(input, invocation) {
      if (
        typeof input !== "object" ||
        !input ||
        Array.isArray(input) ||
        Object.keys(input).length
      ) {
        return { ok: false, error: "invalid_arguments" };
      }
      const request = invocation?.signal
        ? AbortSignal.any([signal, invocation.signal])
        : signal;
      if (request.aborted || !isCurrent())
        return { ok: false, error: "unavailable" };
      try {
        const raw = await fetchInvestigation(monitorId, request);
        if (request.aborted || !isCurrent())
          return { ok: false, error: "unavailable" };
        const data = projectInvestigation(raw);
        if (!data || data.monitor_id !== monitorId)
          return { ok: false, error: "malformed_response" };
        return { ok: true, data };
      } catch {
        return {
          ok: false,
          error: request.aborted ? "unavailable" : "request_failed",
        };
      }
    },
  };
  try {
    await modelContext.registerTool(tool, { signal });
    return !signal.aborted && isCurrent();
  } catch {
    return false;
  }
}
