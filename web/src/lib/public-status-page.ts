/** Rules shared by the public pages of a status page: its errors, its refresh and its CSS. */

/** How often an open page asks for new data. */
const REFRESH_MS = 60_000;
/**
 * A page with an access code sends the code with every refresh, and the hub
 * allows five of those per minute for everyone behind one address.
 */
const PROTECTED_REFRESH_MS = 5 * 60_000;

function statusOf(error: unknown): unknown {
  return typeof error === "object" && error !== null && "status" in error
    ? error.status
    : undefined;
}

/** The hub answers 404 for a page that is missing or unpublished. Anything else may pass. */
export type PublicPageProblem = "not-found" | "unavailable";

export function publicPageProblem(error: unknown): PublicPageProblem {
  return statusOf(error) === 404 ? "not-found" : "unavailable";
}

/** The page's access code was changed or is wrong. */
export function accessRefused(error: unknown): boolean {
  return statusOf(error) === 403;
}

export interface RefreshState {
  /** The tab is in the background. */
  hidden: boolean;
  /** The page waits for its access code. */
  locked: boolean;
  /** The data on screen was unlocked with an access code. */
  unlocked: boolean;
  /** Time since the last request, in ms. */
  elapsed: number;
}

export function refreshDue(state: RefreshState): boolean {
  if (state.hidden || state.locked) return false;
  return state.elapsed >= (state.unlocked ? PROTECTED_REFRESH_MS : REFRESH_MS);
}

/**
 * Adds the operator's CSS to the page and returns how to take it out again. It
 * is set as text, so it can only become a stylesheet and never markup.
 */
export function addCustomCss(
  css: string | undefined,
  doc: Document = document,
): () => void {
  if (!css) return () => {};
  const style = doc.createElement("style");
  style.textContent = css;
  doc.head.append(style);
  return () => style.remove();
}
