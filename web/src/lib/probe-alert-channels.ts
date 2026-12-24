/**
 * Draft handling for a remote probe's own alert channel list.
 *
 * The list replaces each monitor's channels on that probe. An empty list is a
 * real saved state: it turns the feature off and the probe goes back to each
 * monitor's channels.
 */
import { errorCode, type ProbeAlertChannel } from "#lib/api/probes.js";
import type { Notification } from "#lib/api/notifications.js";

/** One selectable row: a channel the hub has, or one only the list names. */
export interface ProbeAlertChannelRow {
  id: number;
  /** Null when the channel is on the list but not among the hub's channels. */
  channel: Pick<Notification, "name" | "type" | "active"> | null;
}

/** Hub channels by name, then listed channels the hub did not return. */
export function alertChannelRows(
  channels: Notification[],
  listed: ProbeAlertChannel[],
): ProbeAlertChannelRow[] {
  const known = new Set(channels.map((channel) => channel.id));
  return [
    ...[...channels]
      .sort((a, b) => a.name.localeCompare(b.name) || a.id - b.id)
      .map((channel) => ({ id: channel.id, channel })),
    ...listed
      .filter((item) => !known.has(item.notification_id))
      .map((item) => ({ id: item.notification_id, channel: null })),
  ];
}

/** Ticks or unticks one channel. A new one includes the target, like a monitor link. */
export function toggleAlertChannel(
  draft: ProbeAlertChannel[],
  id: number,
  checked: boolean,
): ProbeAlertChannel[] {
  const rest = draft.filter((item) => item.notification_id !== id);
  return checked
    ? [...rest, { notification_id: id, include_target: true }]
    : rest;
}

export function setAlertChannelTarget(
  draft: ProbeAlertChannel[],
  id: number,
  includeTarget: boolean,
): ProbeAlertChannel[] {
  return draft.map((item) =>
    item.notification_id === id
      ? { ...item, include_target: includeTarget }
      : item,
  );
}

/** Order does not matter: the hub stores the list sorted. */
export function sameAlertChannels(
  a: ProbeAlertChannel[],
  b: ProbeAlertChannel[],
): boolean {
  return (
    a.length === b.length &&
    a.every((item) =>
      b.some(
        (other) =>
          other.notification_id === item.notification_id &&
          other.include_target === item.include_target,
      ),
    )
  );
}

/**
 * True when a non-empty list holds only disabled channels. The probe does not
 * fall back to the monitors' channels then, so its monitor alerts go nowhere.
 */
export function alertChannelsAllDisabled(
  draft: ProbeAlertChannel[],
  channels: Notification[],
): boolean {
  return (
    draft.length > 0 &&
    draft.every((item) =>
      channels.some(
        (channel) => channel.id === item.notification_id && !channel.active,
      ),
    )
  );
}

/**
 * Why a save was refused. `conflict` and `missing` need the latest list before
 * another try, and `paused` needs the probe resumed.
 */
export type AlertChannelsProblem = "conflict" | "missing" | "paused" | "other";

export function alertChannelsProblem(error: unknown): AlertChannelsProblem {
  switch (errorCode(error)) {
    case "alert_channels_revision_conflict":
      return "conflict";
    case "invalid_alert_channels":
      return "missing";
    case "probe_disabled":
      return "paused";
    default:
      return "other";
  }
}
