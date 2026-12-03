import { expect, test } from "bun:test";
import type { ProbeSetupReceipt } from "./api/probes";
import {
  observeProbeSetup,
  probeSetupAddress,
  probeSetupSucceeded,
} from "./probe-setup";

const receipt = (status: string): ProbeSetupReceipt => ({
  operation_id: "install-id",
  status,
  failed_phase: null,
  error: null,
});

test("probe setup brackets IPv6 and does not double bracket it", () => {
  expect(probeSetupAddress(" probe.example.com ", 22)).toBe(
    "probe.example.com:22",
  );
  expect(probeSetupAddress("2001:db8::1", 2222)).toBe("[2001:db8::1]:2222");
  expect(probeSetupAddress("[2001:db8::1]", 22)).toBe("[2001:db8::1]:22");
});

test("reads receipts until install is ready, without treating it as activated", async () => {
  const statuses: string[] = [];
  let reads = 0;
  const final = await observeProbeSetup(
    receipt("queued"),
    async () => receipt(++reads === 1 ? "running" : "resources_ready"),
    (next) => statuses.push(next.status),
    new AbortController().signal,
    0,
  );
  expect(statuses).toEqual(["queued", "running", "resources_ready"]);
  expect(probeSetupSucceeded("install", final)).toBeTrue();
  expect(probeSetupSucceeded("activation", final)).toBeFalse();
});

test("stops on terminal failure or the observation limit", async () => {
  let reads = 0;
  for (const status of ["interrupted", "canceled", "failed", "running"]) {
    const final = await observeProbeSetup(
      receipt(status),
      async () => {
        reads++;
        return receipt(status);
      },
      () => {},
      new AbortController().signal,
      0,
      1,
    );
    expect(final.status).toBe(status);
    expect(probeSetupSucceeded("install", final)).toBeFalse();
  }
  expect(reads).toBe(1);
});

test("leaving the wizard cancels only local polling", async () => {
  const abort = new AbortController();
  let reads = 0;
  const observing = observeProbeSetup(
    receipt("queued"),
    async () => {
      reads++;
      return receipt("running");
    },
    () => {},
    abort.signal,
  );
  abort.abort();
  await expect(observing).rejects.toMatchObject({ name: "AbortError" });
  expect(reads).toBe(0);
});
