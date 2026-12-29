export interface WsDebugEvent {
  type: string;
  monitorId?: number;
  at: string;
}

/** Newest events to keep. A wall display stays open for weeks. */
export const WS_DEBUG_LOG_LIMIT = 500;

/** Append an event and drop the oldest ones over the limit. */
export function appendBounded(
  log: WsDebugEvent[],
  event: WsDebugEvent,
  limit = WS_DEBUG_LOG_LIMIT,
): void {
  log.push(event);
  if (log.length > limit) log.splice(0, log.length - limit);
}
