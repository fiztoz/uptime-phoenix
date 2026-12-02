/// <reference types="bun-types" />
import { describe, expect, test } from "bun:test";
import { websocketURL } from "./ws-url";

describe("websocketURL", () => {
  test("builds the default URL without credentials", () => {
    expect(
      websocketURL({ protocol: "https:", host: "phoenix.example.com" }),
    ).toBe("wss://phoenix.example.com/ws");
  });

  test("removes legacy tokens from custom URLs", () => {
    const result = new URL(
      websocketURL(
        { protocol: "https:", host: "phoenix.example.com" },
        "wss://phoenix.example.com/ws?token=reusable-session&trace=enabled",
      ),
    );
    expect(result.searchParams.has("token")).toBe(false);
    expect(result.searchParams.get("trace")).toBe("enabled");
  });
});
