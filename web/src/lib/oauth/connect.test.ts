import { describe, expect, test } from "bun:test";
import { connectGuides, mcpAddress, SERVER_METADATA_PATH } from "./connect";

const answer =
  (body: unknown, status = 200) =>
  async (path: string) => {
    expect(path).toBe(SERVER_METADATA_PATH);
    return new Response(
      typeof body === "string" ? body : JSON.stringify(body),
      {
        status,
      },
    );
  };
const known = { client_id_metadata_document_supported: true };

describe("mcpAddress", () => {
  test("uses the server's own address", async () => {
    for (const issuer of [
      "https://phoenix.example",
      "https://phoenix.example:8443",
      "https://[2001:db8::1]:8443",
    ]) {
      expect(await mcpAddress(answer({ ...known, issuer }))).toBe(
        `${issuer}/api/mcp`,
      );
    }
  });

  test("is null where the known apps cannot connect", async () => {
    const issuer = "https://phoenix.example";
    expect(await mcpAddress(answer({ issuer }))).toBeNull();
    expect(await mcpAddress(answer({ ...known, issuer }, 404))).toBeNull();
    expect(await mcpAddress(answer("<!doctype html>"))).toBeNull();
    expect(await mcpAddress(answer("null"))).toBeNull();
    expect(
      await mcpAddress(async () => {
        throw new Error("offline");
      }),
    ).toBeNull();
  });

  test("never puts shell syntax in a command", async () => {
    for (const issuer of [
      "http://phoenix.example",
      "https://phoenix.example/x",
      "https://phoenix.example;id",
      "https://$(id).example",
      "https://phoenix.example\nid",
      "https://phoenix.example\n",
      "https://a b",
      7,
    ]) {
      expect(await mcpAddress(answer({ ...known, issuer }))).toBeNull();
    }
  });
});

test("every guide is one app with the address in its command", () => {
  const url = "https://phoenix.example/api/mcp";
  const guides = connectGuides(url);
  expect(guides.map((g) => g.id)).toEqual([
    "claude-code",
    "codex",
    "pi",
    "hermes",
    "antigravity",
  ]);
  expect(new Set(guides.map((g) => g.clientId)).size).toBe(5);
  for (const g of guides) {
    expect(g.commands.split(url).length).toBe(2);
    expect(g.commands).not.toContain("undefined");
  }
});
