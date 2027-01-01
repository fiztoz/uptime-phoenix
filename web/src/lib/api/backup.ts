/**
 * Backup export/import API wrappers.
 *
 * Export intentionally returns secrets (notification tokens, proxy passwords)
 * so a backup is fully restorable — see backend services.BackupDocument.
 */
import { api } from "./client";
import type { BackupNotIncluded } from "#lib/backup-review.js";

export interface BackupDocument {
  version: number;
  exported_at: string;
  proxies: unknown[];
  notification_templates?: unknown[];
  notifications: unknown[];
  tags: unknown[];
  monitors: unknown[];
  monitor_tags: unknown[];
  monitor_notifications: unknown[];
  status_pages: unknown[];
  status_page_monitors: unknown[];
  status_page_cnames: unknown[];
  incidents: unknown[];
  maintenance_windows: unknown[];
  maintenance_monitors: unknown[];
  not_included?: BackupNotIncluded[];
}

export interface ImportSkipped {
  kind: string;
  id?: number;
  name?: string;
  reason: string;
}

export interface ImportSummary {
  proxies_created: number;
  notification_templates_created: number;
  notifications_created: number;
  tags_created: number;
  tags_reused: number;
  monitor_groups_created?: number;
  monitors_created: number;
  monitor_tags_created: number;
  monitor_notifications_created: number;
  group_notifications_created?: number;
  status_pages_created: number;
  status_page_monitors_created: number;
  status_page_cnames_created: number;
  incidents_created: number;
  maintenance_windows_created: number;
  maintenance_monitors_created: number;
  probes_created?: number;
  probes_reused?: number;
  monitor_probe_sets_restored?: number;
  incident_updates_created?: number;
  escalation_policies_created?: number;
  escalation_assignments_created?: number;
  probe_alert_channels_restored?: number;
  probe_connection_alerts_restored?: number;
  probes?: { key: string; id: string; reused: boolean }[];
  skipped: ImportSkipped[];
  /** Imported items with a value that had to be changed. */
  adjusted?: ImportSkipped[];
  /** What the backup itself says it does not contain. */
  not_included?: BackupNotIncluded[];
}

export const backupApi = {
  /** Download the authenticated user's full configuration backup. */
  async export(): Promise<BackupDocument> {
    return api.get<BackupDocument>("/backup/export");
  },

  /** Merge-import a backup document (creates new entities; no overwrite). */
  async import(
    doc: BackupDocument | Record<string, unknown>,
  ): Promise<ImportSummary> {
    return api.post<ImportSummary>("/backup/import", doc);
  },
};
