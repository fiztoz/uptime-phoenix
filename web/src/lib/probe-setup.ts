import type { ProbeSetupReceipt } from "./api/probes";

export type SetupOperation = "install" | "activation";

const pendingStatuses = new Set(["queued", "running", "cancel_requested"]);

export function probeSetupPending(receipt: ProbeSetupReceipt): boolean {
  return pendingStatuses.has(receipt.status);
}

export function probeSetupSucceeded(
  operation: SetupOperation,
  receipt: ProbeSetupReceipt,
): boolean {
  return (
    receipt.status === (operation === "install" ? "resources_ready" : "active")
  );
}

/** Format the API's SSH selector without asking operators to type IPv6 brackets. */
export function probeSetupAddress(host: string, port: number): string {
  const value = host.trim();
  return `${value.includes(":") && !value.startsWith("[") ? `[${value}]` : value}:${port}`;
}

function wait(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    signal.throwIfAborted();
    const abort = () => {
      clearTimeout(timer);
      reject(signal.reason);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", abort);
      resolve();
    }, ms);
    signal.addEventListener("abort", abort, { once: true });
  });
}

/** Observe without resubmitting any operation. Pending is not a failure. */
export async function observeProbeSetup(
  first: ProbeSetupReceipt,
  read: (signal: AbortSignal) => Promise<ProbeSetupReceipt>,
  update: (receipt: ProbeSetupReceipt) => void,
  signal: AbortSignal,
  interval = 2_000,
  maxPolls = 30,
): Promise<ProbeSetupReceipt> {
  signal.throwIfAborted();
  let receipt = first;
  update(receipt);
  for (let i = 0; i < maxPolls && probeSetupPending(receipt); i++) {
    await wait(interval, signal);
    receipt = await read(signal);
    signal.throwIfAborted();
    update(receipt);
  }
  return receipt;
}
