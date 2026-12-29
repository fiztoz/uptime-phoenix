// Setup commands for the MCP apps Phoenix knows. Each app identifies itself, so
// the commands need no app ID, port or key.

export const SERVER_METADATA_PATH = "/.well-known/oauth-authorization-server";

export interface ConnectGuide {
  id: "claude-code" | "codex" | "pi" | "hermes" | "antigravity";
  name: string;
  /** What the app calls itself when it signs in; matches a connection to it. */
  clientId: string;
  /** Terminal commands, one per line. The last one opens the browser. */
  commands: string;
}

export function connectGuides(url: string): ConnectGuide[] {
  return [
    {
      id: "claude-code",
      name: "Claude Code",
      clientId: "https://claude.ai/oauth/claude-code-client-metadata",
      commands: `claude mcp add --scope user --transport http phoenix ${url}\nclaude mcp login phoenix`,
    },
    {
      id: "codex",
      name: "Codex",
      clientId: "https://chatgpt.com/oauth/codex/client.json",
      commands: `codex mcp add phoenix --url ${url}`,
    },
    {
      id: "pi",
      name: "Pi",
      clientId: "https://pi.dev/oauth/client.json",
      commands: `pi mcp add phoenix --url ${url}\npi mcp login phoenix`,
    },
    {
      id: "hermes",
      name: "Hermes",
      clientId:
        "https://nousresearch.github.io/hermes-agent/docs/oauth/client-metadata.json",
      commands: `hermes mcp add phoenix --url ${url} --auth oauth`,
    },
    {
      id: "antigravity",
      name: "Antigravity",
      clientId: "https://antigravity.google/oauth/client-metadata.json",
      commands: `agy mcp add phoenix ${url}`,
    },
  ];
}

/**
 * The MCP address to put in the commands, or null when this server does not
 * accept the known apps. It is the server's configured address, not the one in
 * the address bar: sign-in works only there. The strict form also keeps
 * anything a shell could interpret out of a command people paste.
 */
export async function mcpAddress(
  f: (input: string) => Promise<Response> = fetch,
): Promise<string | null> {
  try {
    const res = await f(SERVER_METADATA_PATH);
    if (!res.ok) return null;
    const body = (await res.json()) as Record<string, unknown> | null;
    const issuer = body?.issuer;
    if (
      body?.client_id_metadata_document_supported !== true ||
      typeof issuer !== "string" ||
      !/^https:\/\/([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\])(:[0-9]+)?$/.test(issuer)
    ) {
      return null;
    }
    return `${issuer}/api/mcp`;
  } catch {
    return null;
  }
}
