/** Build the browser WebSocket URL without carrying credentials in its query. */
export function websocketURL(
  browserLocation: { protocol: string; host: string },
  customURL = "",
): string {
  const protocol = browserLocation.protocol === "https:" ? "wss" : "ws";
  const base = `${protocol}://${browserLocation.host}/ws`;
  const url = new URL(customURL || base, base);
  // Custom URLs predate cookie authentication, so remove the legacy session
  // parameter while preserving unrelated deployment-specific parameters.
  url.searchParams.delete("token");
  return url.toString();
}
