/// <reference types="bun-types" />
import { afterEach, beforeEach, expect, test } from "bun:test";
import { api } from "./client";

const fetchBefore = globalThis.fetch;
const storageBefore = Object.getOwnPropertyDescriptor(
  globalThis,
  "localStorage",
);
let session: string | null;

beforeEach(() => {
  session = "session";
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: {
      getItem: () => session,
      setItem: (_key: string, value: string) => (session = value),
      removeItem: () => (session = null),
    },
  });
});

afterEach(() => {
  globalThis.fetch = fetchBefore;
  if (storageBefore)
    Object.defineProperty(globalThis, "localStorage", storageBefore);
  else Reflect.deleteProperty(globalThis, "localStorage");
});

function answer(status: number, body: Record<string, string>) {
  globalThis.fetch = (async () =>
    Response.json(body, { status })) as unknown as typeof fetch;
}

const failure = (request: Promise<unknown>) =>
  request.then(
    () => undefined,
    (error: unknown) => error,
  );

test("a refused code keeps the session and passes on the error", async () => {
  answer(401, { error: "invalid TOTP token", code: "credential_rejected" });
  const error = await failure(api.post("/auth/enable-2fa", { token: "1" }));
  expect(error).toMatchObject({ message: "invalid TOTP token" });
  expect(session).toBe("session");
});

test("an ended session is cleared, also on a request with a code", async () => {
  answer(401, { error: "invalid or expired token" });
  const error = await failure(api.post("/auth/enable-2fa", { token: "1" }));
  expect(error).toMatchObject({ message: "invalid or expired token" });
  expect(session).toBeNull();
});

test("an error names its HTTP status", async () => {
  answer(503, { error: "starting" });
  expect(await failure(api.get("/auth/me"))).toMatchObject({ status: 503 });
  expect(session).toBe("session");
});
