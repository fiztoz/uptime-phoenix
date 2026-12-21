/**
 * MCP write access (L01): enrolled keys, plan review and passkey approval.
 *
 * Every call is made with the signed-in session. A key never reaches these
 * routes; it only prepares plans through MCP. Approving or enrolling always
 * asks the browser for a passkey with user verification (PIN or biometric).
 */
import { api } from "./client";
import {
  passkeyAssertion,
  type PublicKeyCredentialRequestOptionsJSON,
} from "./webauthn";

export type PlanState =
  | "pending_confirmation"
  | "applied"
  | "expired"
  | "invalidated"
  | "failed_no_effect"
  | "cancelled";

export interface AutomationPlan {
  operation_id: string;
  state: PlanState;
  action: string;
  key_id: number;
  group_id?: number;
  changes: Record<string, unknown>;
  created_at: string;
  expires_at: string;
  settled_at?: string;
  invalid_reason?: string;
  monitor_id?: number;
  can_approve: boolean;
}

export interface AutomationEnrollment {
  id: number;
  key_id: number;
  key_name: string;
  actions: string[];
  group_ids: number[];
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  key_last_used_at?: string;
}

export interface AutomationEnrollmentList {
  enabled: boolean;
  max_days: number;
  max_groups: number;
  enrollments: AutomationEnrollment[];
}

export interface AutomationReceipt {
  operation_id: string;
  monitor_id: number;
  applied_at: string;
}

export interface NewEnrolledKey {
  key: string;
  enrollment: AutomationEnrollment;
}

interface PasskeyBegin {
  publicKey: PublicKeyCredentialRequestOptionsJSON;
  expires_at: string;
}

/** Operation IDs are "op_" and 26 base32 letters; anything else is not sent. */
export function validOperationId(id: string): boolean {
  return /^op_[A-Z2-7]{26}$/.test(id);
}

/** Whether an enrolled key can still prepare plans. */
export function enrollmentActive(e: AutomationEnrollment, now: Date): boolean {
  return !e.revoked_at && new Date(e.expires_at).getTime() > now.getTime();
}

const plan = (id: string) => `/automation/operations/${encodeURIComponent(id)}`;

export const automationApi = {
  async plan(id: string): Promise<AutomationPlan> {
    return api.get<AutomationPlan>(plan(id));
  },

  async cancel(id: string): Promise<AutomationPlan> {
    return api.post<AutomationPlan>(`${plan(id)}/cancel`);
  },

  /** Passkey ceremony, then the plan is applied in one database commit. */
  async approve(id: string): Promise<AutomationReceipt> {
    const begin = await api.post<PasskeyBegin>(`${plan(id)}/approve/begin`);
    const credential = await passkeyAssertion(begin.publicKey);
    return api.post<AutomationReceipt>(`${plan(id)}/approve/finish`, {
      credential,
    });
  },

  async enrollments(): Promise<AutomationEnrollmentList> {
    return api.get<AutomationEnrollmentList>("/automation/enrollments");
  },

  /** Passkey ceremony, then a new enrolled key that is shown only once. */
  async enroll(
    name: string,
    groupIds: number[],
    days: number,
  ): Promise<NewEnrolledKey> {
    const choice = { name, group_ids: groupIds, days };
    // The passkey answer is bound to these exact choices on the server.
    const begin = await api.post<PasskeyBegin>(
      "/automation/enrollments/begin",
      choice,
    );
    const credential = await passkeyAssertion(begin.publicKey);
    return api.post<NewEnrolledKey>("/automation/enrollments/finish", {
      ...choice,
      credential,
    });
  },

  async revoke(id: number): Promise<void> {
    return api.del(`/automation/enrollments/${id}`);
  },
};

/** Fetch the default evidence window. Validate the wire response before sharing it. */
export function fetchInvestigation(monitorId: number, signal: AbortSignal) {
  return api.get<unknown>(
    `/automation/v1/monitors/${monitorId}/investigation`,
    undefined,
    signal,
  );
}
