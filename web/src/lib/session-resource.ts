/** Short-lived first-paint data, shared across routes but never persisted. */
export function createSessionResource<T>(
  fetchValue: () => Promise<T>,
  owner: () => string | null,
  now = Date.now,
) {
  let session: string | null = null;
  let value: T | undefined;
  let expires = 0;
  let generation = 0;
  let writes = 0;
  let started = 0;
  let stored = 0;
  let pending: Promise<T> | undefined;

  function clear() {
    value = undefined;
    expires = 0;
    writes++;
    invalidate();
  }

  // Projection changes supersede pending reads, but keep bounded first-paint
  // content visible across routes. Every visit still calls refresh(). Permission
  // changes must use clear() to remove data that is no longer authorized.
  function invalidate() {
    pending = undefined;
    generation++;
  }

  function syncSession() {
    const next = owner();
    if (next !== session) {
      clear();
      session = next;
    }
    return next;
  }

  function peek(): T | undefined {
    if (!syncSession() || now() >= expires) return undefined;
    return structuredClone(value);
  }

  function read(session: string | null): Promise<T> {
    const order = ++started;
    const startedWrites = writes;
    const request = fetchValue()
      .then((result) => {
        // An older read may finish after a newer one. It must not replace it.
        if (
          session &&
          owner() === session &&
          writes === startedWrites &&
          order > stored
        ) {
          stored = order;
          value = structuredClone(result);
          expires = now() + 60_000;
        }
        return result;
      })
      .finally(() => {
        if (pending === request) pending = undefined;
      });
    return request;
  }

  // Every visit revalidates. Only simultaneous requests are coalesced.
  async function refresh(): Promise<T> {
    const startedSession = syncSession();
    let reread = false;
    for (;;) {
      const startedGeneration = generation;
      const startedWrites = writes;
      pending ??= read(startedSession);
      const result = await pending;
      if (owner() !== startedSession) throw new Error("Session changed");
      // A write invalidated an older read: join the post-write refresh.
      if (writes !== startedWrites) continue;
      // A projection change asks for one newer read, not for one per change. On a
      // busy hub they arrive faster than a read takes, so waiting for a read
      // without any would repeat the request for as long as the page is open.
      if (generation === startedGeneration || reread)
        return structuredClone(result);
      reread = true;
    }
  }

  return { peek, refresh, clear, invalidate };
}
