/// <reference types="bun-types" />
import { afterEach, describe, expect, test } from "bun:test";
import { probesApi, type ProbeAlertChannel } from "./api/probes";
import type { Notification } from "./api/notifications";
import {
  alertChannelRows,
  alertChannelsAllDisabled,
  alertChannelsProblem,
  sameAlertChannels,
  setAlertChannelTarget,
  toggleAlertChannel,
} from "./probe-alert-channels";

const channel = (id: number, name: string, active = true): Notification => ({
  id,
  name,
  type: "webhook",
  config: {},
  active,
  is_default: false,
  include_ack_url: false,
  template_id: null,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
});
const listed = (id: number, include_target = true): ProbeAlertChannel => ({
  notification_id: id,
  include_target,
});

describe("probe alert channel draft", () => {
  test("rows sort by name and keep a listed channel the hub did not return", () => {
    const rows = alertChannelRows(
      [channel(2, "Ops"), channel(1, "LINE SG")],
      [listed(2), listed(9)],
    );
    expect(rows.map((row) => row.id)).toEqual([1, 2, 9]);
    expect(rows[2].channel).toBeNull();
  });

  test("ticking includes the target and unticking the last channel empties the list", () => {
    const one = toggleAlertChannel([], 1, true);
    expect(one).toEqual([listed(1)]);
    expect(toggleAlertChannel(one, 1, true)).toEqual([listed(1)]);
    expect(toggleAlertChannel(one, 1, false)).toEqual([]);
  });

  test("hiding the target changes only the named channel", () => {
    expect(setAlertChannelTarget([listed(1), listed(2)], 2, false)).toEqual([
      listed(1),
      listed(2, false),
    ]);
  });

  test("order is not a change, a target flag is", () => {
    expect(
      sameAlertChannels([listed(1), listed(2)], [listed(2), listed(1)]),
    ).toBe(true);
    expect(sameAlertChannels([listed(1)], [listed(1, false)])).toBe(false);
    expect(sameAlertChannels([listed(1)], [])).toBe(false);
  });

  test("warns only when every ticked channel is known to be disabled", () => {
    const channels = [channel(1, "A", false), channel(2, "B")];
    expect(alertChannelsAllDisabled([listed(1)], channels)).toBe(true);
    expect(alertChannelsAllDisabled([listed(1), listed(2)], channels)).toBe(
      false,
    );
    expect(alertChannelsAllDisabled([], channels)).toBe(false);
    expect(alertChannelsAllDisabled([listed(9)], channels)).toBe(false);
  });

  test("tells a stale list, a missing channel and a paused probe apart", () => {
    const problem = (code: string) => alertChannelsProblem({ code });
    expect(problem("alert_channels_revision_conflict")).toBe("conflict");
    expect(problem("invalid_alert_channels")).toBe("missing");
    expect(problem("probe_disabled")).toBe("paused");
    expect(problem("fleet_unavailable")).toBe("other");
    expect(alertChannelsProblem(new TypeError("network"))).toBe("other");
  });
});

describe("probe alert channel requests", () => {
  const realFetch = globalThis.fetch;
  const realStorage = globalThis.localStorage;
  afterEach(() => {
    globalThis.fetch = realFetch;
    globalThis.localStorage = realStorage;
  });

  test("a clear sends an explicit empty list and the revision as a string", async () => {
    const calls: { url: string; init?: RequestInit }[] = [];
    globalThis.localStorage = {
      getItem: () => null,
    } as unknown as Storage;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, init });
      return Response.json({ revision: "9007199254740994", channels: [] });
    }) as unknown as typeof fetch;
    const saved = await probesApi.replaceAlertChannels(
      "probe/1",
      "9007199254740993",
      [],
    );
    expect(calls[0].url).toBe("/api/probes/probe%2F1/alert-channels");
    expect(calls[0].init?.method).toBe("PUT");
    // The handler refuses unknown or missing fields (probe_alert_channels.go).
    expect(JSON.parse(String(calls[0].init?.body))).toEqual({
      expected_revision: "9007199254740993",
      channels: [],
    });
    expect(saved.revision).toBe("9007199254740994");
  });
});
