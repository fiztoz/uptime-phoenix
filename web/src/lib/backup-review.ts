/** Collection names from services.BackupDocument, including version-2 probe metadata. */
export const backupCollections = [
  "proxies",
  "notification_templates",
  "notifications",
  "tags",
  "monitor_groups",
  "monitors",
  "monitor_tags",
  "monitor_notifications",
  "group_notifications",
  "status_pages",
  "status_page_monitors",
  "status_page_cnames",
  "incidents",
  "maintenance_windows",
  "maintenance_monitors",
  "probes",
  "monitor_probe_assignments",
  "status_page_subscription_channels",
  "escalation_policies",
  "monitor_escalations",
  "group_escalations",
  "probe_alert_channels",
  "probe_connection_alerts",
] as const;

export type BackupCollection = (typeof backupCollections)[number];

export class BackupReviewError extends Error {
  constructor(public readonly code: "object" | "version" | "collection") {
    super(code);
  }
}

/** Something a backup names as left out. It is no collection, so it is not counted. */
export interface BackupNotIncluded {
  kind: string;
  name?: string;
  count?: number;
  reason: string;
}

function readNotIncluded(value: unknown): BackupNotIncluded[] {
  if (!Array.isArray(value)) return [];
  return value.filter(
    (row): row is BackupNotIncluded =>
      row !== null &&
      typeof row === "object" &&
      typeof row.kind === "string" &&
      typeof row.reason === "string",
  );
}

/** Review the envelope only. Record fields and references are validated by the import API. */
export function inspectBackupDocument(value: unknown) {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new BackupReviewError("object");
  }
  const doc = value as Record<string, unknown>;
  // Import accepts an omitted/zero version as the current schema for hand-written docs.
  const version = doc.version == null || doc.version === 0 ? 2 : doc.version;
  if (version !== 1 && version !== 2) throw new BackupReviewError("version");
  const counts = {} as Record<BackupCollection, number>;
  for (const key of backupCollections) {
    const rows = doc[key];
    if (rows == null) {
      counts[key] = 0;
    } else if (
      Array.isArray(rows) &&
      rows.every(
        (row) => row !== null && typeof row === "object" && !Array.isArray(row),
      )
    ) {
      counts[key] = rows.length;
    } else {
      throw new BackupReviewError("collection");
    }
  }
  return {
    doc,
    version,
    counts,
    notIncluded: readNotIncluded(doc.not_included),
    total: Object.values(counts).reduce((sum, count) => sum + count, 0),
  };
}
