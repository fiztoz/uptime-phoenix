import { api } from "./client";

/** All revision counters stay decimal strings, including values above 2^53. */
export interface ProbeView {
  id: string;
  key: string;
  name: string;
  location: string;
  kind: string;
  enabled: boolean;
  enrollment_state: string;
  connection_status: string;
  execution_status: string;
  last_seen_at: string | null;
  agent_version: string | null;
  protocol_version: number | null;
  desired_config_revision: string;
  applied_config_revision: string;
  queue_bytes: number | null;
  oldest_queued_at: string | null;
  /** Probe-reported durable queue from the last accepted health frame (#157). */
  reported_queue_bytes: number | null;
  /** Probe clock; null exactly when the reported queue is empty. */
  reported_oldest_queued_at: string | null;
  /** Hub clock when the owning hub accepted the report. */
  queue_reported_at: string | null;
  revision: string;
  created_at: string;
  updated_at: string;
}
export interface ProbeDetailView extends ProbeView {
  endpoint: string | null;
  tls_fingerprint: string | null;
  certificate_expires_at: string | null;
  credential_version: string | null;
  capabilities: string[];
  diagnostics: {
    enrollment: {
      state: string;
      credential_version: string;
      certificate_version: string;
      certificate_expires_at: string | null;
      prepared_at: string;
      activated_at: string | null;
    } | null;
    connection: {
      owner_id: string;
      generation: string;
      lease_until: string | null;
      connected: boolean;
      live: boolean;
    } | null;
    runtime: {
      owner_id: string;
      epoch: string;
      lease_until: string | null;
      live: boolean;
    } | null;
    watchdog: {
      status: string;
      version: string;
      config_revision: string;
      armed: boolean;
      pending_loss: boolean;
      incident_open: boolean;
      updated_at: string;
    } | null;
    config: {
      desired: { revision: string; effective_at: string } | null;
      applied: {
        revision: string;
        applied_at: string;
        assignment_count: number;
      } | null;
      sync_status: string | null;
    };
  };
}
/** One channel on a probe's own alert list. */
export interface ProbeAlertChannel {
  notification_id: number;
  include_target: boolean;
}
/** The saved list. Empty means the probe uses each monitor's channels. */
export interface ProbeAlertChannelsView {
  revision: string;
  channels: ProbeAlertChannel[];
}
export interface ProbeOperationView {
  remote_confirmed?: boolean;
  operation_id: string;
  probe_id: string;
  status: string;
  phase: string;
  created_at: string;
  updated_at: string;
  error: { code: string; message: string } | null;
}
export interface ProbeRegistrationInput {
  /** Stable identity printed by the initialized edge agent. */
  probe_id?: string;
  key: string;
  name: string;
  location: string;
  endpoint: string;
  tls_fingerprint: string;
}
/**
 * One-time SSH-password host preparation (POST /api/probe-host-bootstraps).
 * The password and private key are sent once and never stored or returned.
 */
export interface ProbeHostBootstrapInput {
  /** host:port */
  ssh_address: string;
  ssh_user: string;
  /** Login password; also fed to `sudo -S` when ssh_user is not root. */
  ssh_password: string;
  /** Pinned OpenSSH SHA256:… fingerprint of the host key. */
  host_key_fingerprint: string;
  /** Deployment key; its public half becomes the restricted root entry. */
  private_key: string;
  helper_version: string;
  helper_architecture: "amd64" | "arm64";
  helper_sha256: string;
  helper_size: number;
}
export interface ProbeHostBootstrapView {
  kind: "ssh_probe_host_bootstrap";
  status: "verified";
  helper: {
    version: string;
    architecture: string;
    state: "installed" | "unchanged";
  };
  stage_authority: "installed" | "unchanged";
  authorized_key: "added" | "unchanged";
}
export interface ProbeSetupArtifact {
  version: string;
  architecture: "amd64" | "arm64";
  sha256: string;
  size: number;
}
export interface ProbeSetupImage {
  repository: string;
  version: string;
  architecture: ProbeSetupArtifact["architecture"];
  index_sha256: string;
  index_size: number;
}
export interface ProbeSetupProfile {
  image?: ProbeSetupImage;
  helper: ProbeSetupArtifact;
  runtime: ProbeSetupArtifact;
}
interface ProbeInstallCommon {
  operation_id: string;
  listen_port?: number;
  ssh_address: string;
  ssh_user: "root";
  host_key_fingerprint: string;
  private_key: string;
}

export type ProbeInstallInput = ProbeInstallCommon &
  (
    | {
        mode: "systemd";
        binary_version: string;
        binary_architecture: ProbeSetupArtifact["architecture"];
        binary_sha256: string;
        binary_size: number;
      }
    | {
        mode: "docker";
        image_repository: string;
        image_version: string;
        image_architecture: ProbeSetupImage["architecture"];
        image_index_sha256: string;
        image_index_size: number;
      }
  );
export interface ProbeActivationInput {
  private_key: string;
  probe_key: string;
  name: string;
  location: string;
  listen_port: number;
}
/** Common fields in the install and activation journal receipts. */
export interface ProbeSetupReceipt {
  mode?: "systemd" | "docker"; // Present on install receipts, not activations.
  listen_port?: number; // Absent on legacy install receipts (always 8443).
  operation_id: string;
  status: string;
  failed_phase: string | null;
  error: { code: string; message: string } | null;
  probe_id?: string | null;
}
export type ProbeFileState = "verified" | "missing" | "mismatch";
export interface ProbeFileReport {
  operation_id: string;
  install_version: string;
  staged_version: string;
  staged_architecture: string;
  architecture: string;
  helper: ProbeFileState;
  runtime: ProbeFileState;
  marker: ProbeFileState;
  unit: ProbeFileState;
}
export interface ProbePage {
  items: ProbeView[];
  next_cursor: string | null;
}
/**
 * Submission for POST /api/probes/:probe_id/upgrade. The backend accepts
 * exactly these three members — no extras, no omissions (probe_upgrade.go).
 * `upgrade_id` is client-generated and idempotent: re-submitting the same id
 * observes the committed operation instead of restarting the probe again.
 */
export interface ProbeUpgradeInput {
  upgrade_id: string;
  private_key: string;
  target_version: string;
}
/**
 * The one receipt shape (ProbeUpgradeView). Status is the durable journal
 * state, never a local guess. `error` is not emitted by the current handler but
 * is tolerated if a hub adds it; render it only when present.
 */
export interface ProbeUpgradeReceipt {
  upgrade_id: string;
  probe_id: string;
  previous_version: string;
  target_version: string;
  status: string;
  error?: { code?: string; message?: string } | null;
}
/** Terminal upgrade states: the host will not be touched again for this id. */
const probeUpgradeSettledStates = [
  "verified",
  "not_started",
  "rolled_back",
  "unknown",
];
/** Committed but still in flight; only observable, never re-dispatched. */
const probeUpgradeInFlightStates = ["queued", "issued", "confirming"];
export function probeUpgradeIsSettled(status: string): boolean {
  return probeUpgradeSettledStates.includes(status);
}
export function probeUpgradeIsInFlight(status: string): boolean {
  return probeUpgradeInFlightStates.includes(status);
}
/**
 * Compares two three-field release versions. Returns a positive number when
 * `a` is newer than `b`, negative when older, 0 when equal. Malformed input
 * compares as 0 so an unparsable pin never looks like an upgrade.
 */
export function compareProbeVersions(a: string, b: string): number {
  const parse = (value: string): number[] | null => {
    const fields = value.split(".");
    if (fields.length !== 3) return null;
    const numbers = fields.map((field) =>
      /^(0|[1-9][0-9]{0,9})$/.test(field) ? Number(field) : Number.NaN,
    );
    return numbers.some((n) => Number.isNaN(n)) ? null : numbers;
  };
  const left = parse(a);
  const right = parse(b);
  if (!left || !right) return 0;
  for (let i = 0; i < 3; i += 1) {
    if (left[i] !== right[i]) return left[i] - right[i];
  }
  return 0;
}

const probePath = (id: string) => `/probes/${encodeURIComponent(id)}`;
const installPath = (id: string) => `/probe-installs/${encodeURIComponent(id)}`;
export const probesApi = {
  checkFiles(
    kind: "probe" | "install",
    id: string,
    key: string,
    signal: AbortSignal,
  ): Promise<ProbeFileReport> {
    const base = kind === "probe" ? probePath(id) : installPath(id);
    return api.post(
      `${base}/check-files`,
      { private_key: key },
      undefined,
      signal,
    );
  },
  list(cursor?: string): Promise<ProbePage> {
    return api.get("/probes", { limit: 100, ...(cursor ? { cursor } : {}) });
  },
  detail(id: string): Promise<ProbeDetailView> {
    return api.get(probePath(id));
  },
  create(input: ProbeRegistrationInput): Promise<ProbeDetailView> {
    return api.post("/probes", input);
  },
  update(
    id: string,
    input: {
      name: string;
      location: string;
      enabled: boolean;
      revision: string;
    },
  ): Promise<ProbeDetailView> {
    return api.patch(probePath(id), input);
  },
  alertChannels(id: string): Promise<ProbeAlertChannelsView> {
    return api.get(`${probePath(id)}/alert-channels`);
  },
  /** Replaces the whole list. A 200 means saved, not applied by the probe. */
  replaceAlertChannels(
    id: string,
    expected_revision: string,
    channels: ProbeAlertChannel[],
  ): Promise<ProbeAlertChannelsView> {
    return api.put(`${probePath(id)}/alert-channels`, {
      expected_revision,
      channels,
    });
  },
  enroll(
    id: string,
    enrollment_token: string,
    stream_id?: string,
  ): Promise<ProbeOperationView> {
    return api.post(`${probePath(id)}/enroll`, {
      enrollment_token,
      ...(stream_id ? { stream_id } : {}),
    });
  },
  rotate(id: string, credential_version: string): Promise<ProbeOperationView> {
    return api.post(`${probePath(id)}/rotate-credential`, {
      credential_version,
    });
  },
  reset(
    id: string,
    stream_id: string,
    enrollment_operation_id: string,
  ): Promise<ProbeOperationView> {
    return api.post(`${probePath(id)}/reset-stream`, {
      stream_id,
      enrollment_operation_id,
    });
  },
  revoke(
    id: string,
    reason: string,
  ): Promise<ProbeOperationView & { remote_confirmed: boolean }> {
    return api.post(`${probePath(id)}/revoke`, { reason });
  },
  remove(id: string): Promise<void> {
    return api.del(probePath(id));
  },
  operation(id: string): Promise<ProbeOperationView> {
    return api.get(`/probe-operations/${encodeURIComponent(id)}`);
  },
  bootstrapHost(
    input: ProbeHostBootstrapInput,
  ): Promise<ProbeHostBootstrapView> {
    return api.post("/probe-host-bootstraps", input);
  },
  setupProfile(signal?: AbortSignal): Promise<ProbeSetupProfile> {
    return api.get("/probe-setup/profile", undefined, signal);
  },
  install(input: ProbeInstallInput): Promise<ProbeSetupReceipt> {
    return api.post("/probe-installs", input);
  },
  installStatus(id: string, signal?: AbortSignal): Promise<ProbeSetupReceipt> {
    return api.get(installPath(id), undefined, signal);
  },
  /**
   * Starts the manual systemd upgrade (POST /api/probes/:id/upgrade). The
   * backend answers 202 while the operation is still in flight and 200 once it
   * settled; both carry the same receipt shape.
   */
  upgrade(
    id: string,
    input: ProbeUpgradeInput,
    signal?: AbortSignal,
  ): Promise<ProbeUpgradeReceipt> {
    return api.post(
      `${probePath(id)}/upgrade`,
      {
        upgrade_id: input.upgrade_id,
        private_key: input.private_key,
        target_version: input.target_version,
      },
      undefined,
      signal,
    );
  },
  /**
   * Reads a stored upgrade receipt (GET /api/probes/:id/upgrades/:upgrade_id).
   * A pure read: polling can never dispatch a second upgrade.
   */
  upgradeStatus(
    id: string,
    upgradeId: string,
    signal?: AbortSignal,
  ): Promise<ProbeUpgradeReceipt> {
    return api.get(
      `${probePath(id)}/upgrades/${encodeURIComponent(upgradeId)}`,
      undefined,
      signal,
    );
  },
  activate(
    id: string,
    input: ProbeActivationInput,
  ): Promise<ProbeSetupReceipt> {
    return api.post(`${installPath(id)}/activate`, input);
  },
  activationStatus(
    id: string,
    signal?: AbortSignal,
  ): Promise<ProbeSetupReceipt> {
    return api.get(`${installPath(id)}/activation`, undefined, signal);
  },
};

/** Error payloads are structured plain objects from ApiClient, not Error instances. */
export function errorCode(error: unknown): string | undefined {
  return typeof error === "object" &&
    error !== null &&
    "code" in error &&
    typeof error.code === "string"
    ? error.code
    : undefined;
}
export function errorMessage(error: unknown, fallback: string): string {
  return typeof error === "object" &&
    error !== null &&
    "message" in error &&
    typeof error.message === "string"
    ? error.message
    : fallback;
}
