import { createServer, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { expect, test, type APIRequestContext } from "@playwright/test";
import type { Alert } from "../../src/lib/api/alerts";
import { API_BASE, authToken, loginViaUI, uniqueName } from "./helpers";

// What people hear about an outage from a real hub. The specs run once on a hub with
// remote probes set up, where alerts wait in a queue, and once without.
const queued = process.env.PHOENIX_E2E_PROBES !== "false";

/** A channel that records the alerts it gets. It can refuse them or never answer. */
class Receiver {
  mode: "accept" | "refuse" | "hang" = "accept";
  readonly alerts: string[] = [];
  refused = 0;
  private readonly open = new Set<ServerResponse>();
  private readonly server: Server = createServer((request, response) => {
    let body = "";
    request.on("data", (chunk) => (body += String(chunk)));
    request.on("end", () => {
      if (this.mode === "hang") {
        this.open.add(response);
        return;
      }
      if (this.mode === "refuse") {
        this.refused++;
        response.writeHead(503).end();
        return;
      }
      const alert = JSON.parse(body) as { title: string };
      this.alerts.push(alert.title);
      response.writeHead(204).end();
    });
  });

  async start(): Promise<string> {
    await new Promise<void>((resolve) =>
      this.server.listen(0, "127.0.0.1", resolve),
    );
    return `http://127.0.0.1:${(this.server.address() as AddressInfo).port}/`;
  }

  stop() {
    for (const response of this.open) response.destroy();
    this.server.closeAllConnections();
    this.server.close();
  }
}

/** The parts of the API that these specs need. */
class Hub {
  private readonly receivers: Receiver[] = [];

  constructor(
    private readonly request: APIRequestContext,
    private readonly token: string,
  ) {}

  async call<T>(method: string, path: string, data?: unknown): Promise<T> {
    const response = await this.request.fetch(`${API_BASE}/api${path}`, {
      method,
      headers: { Authorization: `Bearer ${this.token}` },
      data,
    });
    const text = await response.text();
    expect(response.ok(), `${method} ${path}: ${text}`).toBeTruthy();
    return (text ? JSON.parse(text) : undefined) as T;
  }

  async channel(): Promise<{ id: number; receiver: Receiver }> {
    const receiver = new Receiver();
    this.receivers.push(receiver);
    const url = await receiver.start();
    const { id } = await this.call<{ id: number }>("POST", "/notifications", {
      name: uniqueName("Outage channel"),
      type: "webhook",
      active: true,
      config: { url },
    });
    return { id, receiver };
  }

  link(channel: number, monitor: number) {
    return this.call("POST", `/notifications/${channel}/monitor/${monitor}`);
  }

  unlink(channel: number, monitor: number) {
    return this.call("DELETE", `/notifications/${channel}/monitor/${monitor}`);
  }

  /**
   * A monitor whose results come from the test. It stays paused until its channels and
   * its policy are saved. A hub with remote probes takes no results before it has applied
   * settings in which the monitor is active, and those hold all earlier saves as well.
   */
  async monitor(setUp: (id: number) => Promise<unknown>): Promise<{
    id: number;
    report: (status: "up" | "down") => Promise<void>;
  }> {
    const pushToken = crypto.randomUUID();
    const { id } = await this.call<{ id: number }>("POST", "/monitors", {
      name: uniqueName("Outage"),
      type: "push",
      active: false,
      interval: 3600,
      timeout: 5,
      retry_interval: 3600,
      max_retries: 0,
      resend_interval: 0,
      config: { push_token: pushToken },
    });
    // Other specs create default channels, which every new monitor gets.
    const linked = await this.call<{ id: number }[]>(
      "GET",
      `/monitors/${id}/notifications`,
    );
    for (const other of linked) await this.unlink(other.id, id);
    await setUp(id);
    await this.call("PUT", `/monitors/${id}`, { active: true });
    return {
      id,
      // A hub with remote probes takes results only once the active monitor is applied.
      report: (status) =>
        expect
          .poll(
            async () =>
              (
                await this.request.post(`${API_BASE}/api/push/${pushToken}`, {
                  data: { status, msg: `reported ${status}` },
                })
              ).status(),
            { timeout: 30_000, message: `the hub should store ${status}` },
          )
          .toBe(200),
    };
  }

  async policy(monitor: number, channel: number) {
    const { id } = await this.call<{ id: number }>(
      "POST",
      "/escalation-policies",
      {
        name: uniqueName("Outage steps"),
        enabled: true,
        steps: [{ wait_minutes: 0, notification_ids: [channel] }],
      },
    );
    await this.call("PUT", `/monitors/${monitor}/escalation-policy`, {
      policy_id: id,
    });
  }

  async duringMaintenance(monitor: number, act: () => Promise<void>) {
    const { id } = await this.call<{ id: number }>("POST", "/maintenance", {
      title: uniqueName("Repair"),
      strategy: "single",
      start_date: new Date(Date.now() - 60_000).toISOString(),
      end_date: new Date(Date.now() + 3_600_000).toISOString(),
      timezone: "UTC",
      monitor_ids: [monitor],
    });
    await act();
    await this.call("DELETE", `/maintenance/${id}`);
  }

  openAlerts(monitor: number) {
    return this.call<Alert[]>("GET", `/alerts?open=1&monitor_id=${monitor}`);
  }

  stop() {
    for (const receiver of this.receivers) receiver.stop();
  }
}

const outage = test.extend<{ hub: Hub }>({
  hub: async ({ page }, use) => {
    await loginViaUI(page);
    const hub = new Hub(page.request, await authToken(page));
    await use(hub);
    hub.stop();
  },
});

/** Waits until exactly these alerts have arrived. */
async function expectAlerts(
  receiver: Receiver,
  timeout: number,
  ...want: ("DOWN" | "UP")[]
) {
  await expect
    .poll(
      () =>
        receiver.alerts.map((title) =>
          /\bDOWN\b/.test(title) ? "DOWN" : "UP",
        ),
      { timeout },
    )
    .toEqual(want);
}

outage(
  "a repair during maintenance is announced afterwards",
  async ({ hub }) => {
    const { id: channel, receiver } = await hub.channel();
    const monitor = await hub.monitor((id) => hub.link(channel, id));
    await monitor.report("up");
    await monitor.report("down");
    await expectAlerts(receiver, 15_000, "DOWN");
    await hub.duringMaintenance(monitor.id, async () => {
      await monitor.report("down");
      await monitor.report("up");
    });
    await monitor.report("up");
    await expectAlerts(receiver, 15_000, "DOWN", "UP");
    expect(await hub.openAlerts(monitor.id)).toEqual([]);
  },
);

outage(
  "an outage after a repair during maintenance is a new one",
  async ({ hub }) => {
    const { id: channel, receiver } = await hub.channel();
    const monitor = await hub.monitor((id) => hub.link(channel, id));
    await monitor.report("up");
    await monitor.report("down");
    await expectAlerts(receiver, 15_000, "DOWN");
    const [first] = await hub.openAlerts(monitor.id);
    await hub.call("POST", `/alerts/${first.id}/ack`);
    await hub.duringMaintenance(monitor.id, async () => {
      await monitor.report("up");
    });
    await monitor.report("up");
    await monitor.report("down");
    await expect
      .poll(
        () => receiver.alerts.filter((title) => /\bDOWN\b/.test(title)).length,
        { timeout: 15_000 },
      )
      .toBe(2);
    const open = await hub.openAlerts(monitor.id);
    expect(open).toHaveLength(1);
    expect(open[0]).toMatchObject({ status: "firing" });
    expect(open[0].id).not.toBe(first.id);
  },
);

outage(
  "an acknowledged outage is not announced again after maintenance",
  async ({ hub }) => {
    const { id: channel, receiver } = await hub.channel();
    const monitor = await hub.monitor((id) => hub.link(channel, id));
    await monitor.report("up");
    await monitor.report("down");
    await expectAlerts(receiver, 15_000, "DOWN");
    const [alert] = await hub.openAlerts(monitor.id);
    await hub.call("POST", `/alerts/${alert.id}/ack`);
    await hub.duringMaintenance(monitor.id, async () => {
      await monitor.report("down");
    });
    await monitor.report("down");
    // The recovery comes last, so nothing else can still be on its way.
    await monitor.report("up");
    await expectAlerts(receiver, 15_000, "DOWN", "UP");
  },
);

outage(
  "a channel that never answers does not delay the escalation of others",
  async ({ hub }) => {
    outage.setTimeout(120_000);
    const silent = await hub.channel();
    silent.receiver.mode = "hang";
    const working = await hub.channel();
    const blocked = [];
    for (let i = 0; i < 6; i++) {
      blocked.push(await hub.monitor((id) => hub.policy(id, silent.id)));
    }
    const monitor = await hub.monitor((id) => hub.policy(id, working.id));
    for (const other of blocked) await other.report("down");
    await monitor.report("down");
    await expectAlerts(working.receiver, 15_000, "DOWN");
  },
);

outage("a new channel hears about an outage nobody knows", async ({ hub }) => {
  outage.skip(!queued, "alerts wait in a queue only with remote probes");
  outage.setTimeout(120_000);
  const old = await hub.channel();
  old.receiver.mode = "refuse";
  const monitor = await hub.monitor((id) => hub.link(old.id, id));
  await monitor.report("up");
  await monitor.report("down");
  await expect
    .poll(() => old.receiver.refused, { timeout: 15_000 })
    .toBeGreaterThan(0);
  const next = await hub.channel();
  await hub.link(next.id, monitor.id);
  await hub.unlink(old.id, monitor.id);
  // The hub drops the waiting alert when it is due again, about 15 seconds later.
  await expect
    .poll(
      async () => {
        await monitor.report("down");
        return next.receiver.alerts.length;
      },
      { timeout: 60_000, intervals: [2_000] },
    )
    .toBe(1);
  await monitor.report("up");
  await expectAlerts(next.receiver, 15_000, "DOWN", "UP");
});

outage(
  "a late recovery message is dropped in the next outage",
  async ({ hub }) => {
    outage.skip(!queued, "alerts wait in a queue only with remote probes");
    outage.setTimeout(120_000);
    const { id: channel, receiver } = await hub.channel();
    const monitor = await hub.monitor((id) => hub.link(channel, id));
    await monitor.report("up");
    await monitor.report("down");
    await expectAlerts(receiver, 15_000, "DOWN");
    receiver.mode = "refuse";
    await monitor.report("up");
    await expect
      .poll(() => receiver.refused, { timeout: 15_000 })
      .toBeGreaterThan(0);
    receiver.mode = "accept";
    await monitor.report("down");
    await expectAlerts(receiver, 15_000, "DOWN", "DOWN");
    // The next try of the recovery message is due after 15 seconds.
    await new Promise((resolve) => setTimeout(resolve, 30_000));
    await expectAlerts(receiver, 1_000, "DOWN", "DOWN");
  },
);
