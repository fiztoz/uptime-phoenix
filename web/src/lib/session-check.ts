/** First wait, in ms, before the session check is repeated; it doubles up to the last. */
const FIRST_WAIT = 1_000;
const LONGEST_WAIT = 10_000;

/** Only the hub's own 401 ends a session. A restart, a proxy error or no network does not. */
export function endsSession(error: unknown): boolean {
  return (
    typeof error === "object" &&
    error !== null &&
    "status" in error &&
    error.status === 401
  );
}

/**
 * Repeats `ask` until it is answered (true) or `cancelled`. `onWait` runs after
 * every attempt without an answer. Returns whether there was an answer.
 */
export async function untilAnswered(
  ask: () => Promise<boolean>,
  options: {
    cancelled: () => boolean;
    onWait?: () => void;
    wait?: (ms: number) => Promise<void>;
  },
): Promise<boolean> {
  const wait =
    options.wait ?? ((ms) => new Promise((resolve) => setTimeout(resolve, ms)));
  let delay = FIRST_WAIT;
  while (!options.cancelled()) {
    if (await ask()) return !options.cancelled();
    options.onWait?.();
    await wait(delay);
    delay = Math.min(delay * 2, LONGEST_WAIT);
  }
  return false;
}
