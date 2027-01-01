/// <reference types="bun-types" />
import { afterAll, beforeAll, beforeEach, expect, test } from "bun:test";
import type { Monitor } from "./stores/ws.svelte";

const { realtime } = await import("./stores/ws.svelte");

/** The one socket the store has open. */
let socket: FakeSocket | undefined;

function opened(next: FakeSocket) {
  socket = next;
}

class FakeSocket {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  readyState = FakeSocket.OPEN;
  binaryType = "";
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  onclose: ((event: { code: number }) => void) | null = null;
  constructor() {
    opened(this);
    queueMicrotask(() => this.onopen?.());
  }
  close() {}
  send() {}
}

const replaced = ["localStorage", "location", "WebSocket", "fetch"] as const;
const originals = new Map<string, PropertyDescriptor | undefined>();

beforeAll(() => {
  const values: Record<(typeof replaced)[number], unknown> = {
    localStorage: {
      getItem: (key: string) => (key === "phoenix_jwt" ? "session" : null),
      setItem() {},
      removeItem() {},
    },
    location: {
      protocol: "http:",
      host: "phoenix.test",
      pathname: "/monitors",
    },
    WebSocket: FakeSocket,
    // The socket session is granted; the REST list never arrives.
    fetch: (url: string) =>
      url.endsWith("/auth/ws-session")
        ? Promise.resolve(new Response(null, { status: 204 }))
        : new Promise(() => {}),
  };
  for (const name of replaced) {
    originals.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
    Object.defineProperty(globalThis, name, {
      configurable: true,
      writable: true,
      value: values[name],
    });
  }
});

afterAll(() => {
  realtime.disconnect();
  for (const [name, descriptor] of originals) {
    if (descriptor) Object.defineProperty(globalThis, name, descriptor);
    else Reflect.deleteProperty(globalThis, name);
  }
});

function push(type: string, payload: unknown) {
  socket?.onmessage?.({ data: JSON.stringify({ type, payload }) });
}

function row(status: string | undefined, active = true): Monitor {
  return {
    id: 1,
    name: "API",
    type: "http",
    active,
    config: {},
    created_at: "2027-01-01T00:00:00Z",
    updated_at: "2027-01-01T00:00:00Z",
    ...(status ? { status } : {}),
  } as Monitor;
}

const status = () => realtime.monitors.find((m) => m.id === 1)?.status;

let minute = 0;
function beat(value: string) {
  minute += 1;
  push("heartbeat", {
    monitor_id: 1,
    status: value,
    time: new Date(Date.UTC(2027, 0, 1, 0, minute)).toISOString(),
    ping: 1,
  });
}

beforeEach(async () => {
  realtime.disconnect();
  socket = undefined;
  realtime.connect();
  while (!socket) await new Promise((resolve) => setTimeout(resolve, 1));
  push("monitor.list", [row("up")]);
  expect(status()).toBe("up");
});

test("a check in a maintenance window shows maintenance until the window ends", () => {
  beat("maintenance");
  expect(status()).toBe("maintenance");
  beat("up");
  expect(status()).toBe("up");
});

test("a check that ends after the pause does not bring the monitor back", () => {
  push("monitor.update", row("paused", false));
  push("status.change", { monitor_id: 1, status: "down" });
  expect(status()).toBe("paused");
});

test("a row from the REST list keeps the status on screen", () => {
  realtime.patchMonitor({ ...row(undefined), name: "Renamed" });
  expect(realtime.monitors[0]).toMatchObject({ name: "Renamed", status: "up" });
});

test("a REST row of a paused or resumed monitor follows its active flag", () => {
  realtime.patchMonitor(row(undefined, false));
  expect(status()).toBe("paused");
  realtime.patchMonitor(row(undefined));
  expect(status()).toBe("pending");
});
