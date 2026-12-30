<script lang="ts">
  import {
    monitorsApi,
    buildMonitorCreateBody,
    buildMonitorUpdateBody,
    type MonitorDraftValues,
    type MonitorWithGroup,
  } from "#lib/api/monitors.js";
  import {
    monitorGroupsApi,
    buildGroupOptions,
    type MonitorGroupView,
  } from "#lib/api/monitorGroups.js";
  import { proxiesApi, type Proxy } from "#lib/api/proxies.js";
  import { escalationApi, type EscalationPolicy } from "#lib/api/escalation.js";
  import {
    buildMonitorTypeSelectGroups,
    migrateLegacyGrpcConfig,
    monitorTypeConfig,
    normalizeHttpUrl,
    parseHeadersInput,
    stringifyHeaders,
    type ConfigField,
    type MonitorTypeGroupId,
  } from "#lib/monitor-types.js";
  import { realtime, type Monitor } from "#lib/stores/ws.svelte.js";
  import { auth } from "#lib/stores/auth.svelte.js";
  import { toast } from "svelte-sonner";
  import { AlertTriangle, BookOpen, Braces, Download, X } from "@lucide/svelte";
  import Select from "#lib/components/Select.svelte";
  import { confirmAction } from "#lib/stores/confirm.svelte.js";
  import ProbeAssignments from "#lib/components/ProbeAssignments.svelte";
  import DockerSetupGuide from "#lib/components/DockerSetupGuide.svelte";
  import MqttSetupGuide from "#lib/components/MqttSetupGuide.svelte";
  import DatabaseSetupGuide from "#lib/components/DatabaseSetupGuide.svelte";
  import RabbitmqSetupGuide from "#lib/components/RabbitmqSetupGuide.svelte";
  import S3SetupGuide from "#lib/components/S3SetupGuide.svelte";
  import { modalFocus } from "#lib/actions/modalFocus.js";
  import { untrack, onMount } from "svelte";
  import * as m from "#lib/paraglide/messages.js";

  /** Static guide paths (web/static/docs/*.md). */
  const DOCKER_GUIDE_PATH = "/docs/docker-remote-setup.md";
  const DOCKER_GUIDE_FILENAME = "phoenix-docker-remote-setup.md";
  const MQTT_GUIDE_PATH = "/docs/mqtt-setup.md";
  const MQTT_GUIDE_FILENAME = "phoenix-mqtt-setup.md";
  const DATABASE_GUIDE_PATH = "/docs/database-monitor-setup.md";
  const DATABASE_GUIDE_FILENAME = "phoenix-database-monitor-setup.md";
  const RABBITMQ_GUIDE_PATH = "/docs/rabbitmq-setup.md";
  const RABBITMQ_GUIDE_FILENAME = "phoenix-rabbitmq-setup.md";
  const S3_GUIDE_PATH = "/docs/s3-monitor-setup.md";
  const S3_GUIDE_FILENAME = "phoenix-s3-monitor-setup.md";

  interface Props {
    monitor?: Monitor;
    onSaved?: () => void;
    onClose?: () => void;
  }

  let { monitor, onSaved, onClose }: Props = $props();
  const initialMonitor = untrack(() => monitor);
  // Narrow the incoming monitor to read group_id, which isn't on the
  // shared WS Monitor type yet (see MonitorWithGroup in $lib/api/monitors).
  const editingMonitor = initialMonitor as MonitorWithGroup | undefined;

  /**
   * The assignment editor instance (bind:this) — the real ProbeAssignments
   * component export surface, not an invented optional one: `initialAssignments()`
   * is the typed create draft (issue #60) and `save()` serves later edits.
   * Undefined only when no editor is rendered (non-admin).
   */
  let assignmentEditor: ReturnType<typeof ProbeAssignments> | undefined =
    $state();
  let persistedMonitorId = $state(initialMonitor?.id);
  let open = $state(true);
  let loading = $state(false);
  let selectedType = $state(initialMonitor?.type || "http");
  let fieldErrors = $state<Record<string, string>>({});
  let dockerGuideOpen = $state(false);
  let mqttGuideOpen = $state(false);
  let databaseGuideOpen = $state(false);
  let rabbitmqGuideOpen = $state(false);
  let s3GuideOpen = $state(false);

  function downloadDockerGuide() {
    const a = document.createElement("a");
    a.href = DOCKER_GUIDE_PATH;
    a.download = DOCKER_GUIDE_FILENAME;
    a.target = "_blank";
    a.rel = "noopener";
    a.click();
  }

  function downloadMqttGuide() {
    const a = document.createElement("a");
    a.href = MQTT_GUIDE_PATH;
    a.download = MQTT_GUIDE_FILENAME;
    a.target = "_blank";
    a.rel = "noopener";
    a.click();
  }

  function downloadDatabaseGuide() {
    const a = document.createElement("a");
    a.href = DATABASE_GUIDE_PATH;
    a.download = DATABASE_GUIDE_FILENAME;
    a.target = "_blank";
    a.rel = "noopener";
    a.click();
  }

  function downloadRabbitmqGuide() {
    const a = document.createElement("a");
    a.href = RABBITMQ_GUIDE_PATH;
    a.download = RABBITMQ_GUIDE_FILENAME;
    a.target = "_blank";
    a.rel = "noopener";
    a.click();
  }

  function downloadS3Guide() {
    const a = document.createElement("a");
    a.href = S3_GUIDE_PATH;
    a.download = S3_GUIDE_FILENAME;
    a.target = "_blank";
    a.rel = "noopener";
    a.click();
  }

  // --- Monitor group (folder) ------------------------------------------
  let groups = $state<MonitorGroupView[]>([]);
  let groupOptions = $derived(
    buildGroupOptions(
      groups.filter(
        (g) =>
          g.can_create_monitor ||
          (!!editingMonitor && g.id === editingMonitor.group_id),
      ),
    ),
  );
  let topLevelOptionAllowed = $derived(
    auth.user?.is_admin === true ||
      auth.user?.can_create_top_level_monitors === true ||
      (!!editingMonitor && editingMonitor.group_id == null),
  );
  let selectedGroupId = $state<string>(
    editingMonitor?.group_id != null ? String(editingMonitor.group_id) : "",
  );

  $effect(() => {
    monitorGroupsApi
      .list()
      .then((list) => {
        groups = list;
        // Non-admin creators cannot place monitors at top level. Once the
        // creatable folders load, default the picker to the first allowed one
        // so submit does not fail on an empty group_id that is not offered.
        if (
          !editingMonitor &&
          auth.user?.is_admin !== true &&
          selectedGroupId === ""
        ) {
          const first = list.find((g) => g.can_create_monitor);
          if (first) selectedGroupId = String(first.id);
        }
      })
      .catch(() => {
        groups = [];
      });
  });

  // --- Proxy (outbound proxy for this monitor's checks) ----------------
  let proxies = $state<Proxy[]>([]);
  let selectedProxyId = $state<string>(
    editingMonitor?.proxy_id != null ? String(editingMonitor.proxy_id) : "",
  );

  $effect(() => {
    proxiesApi
      .list()
      .then((list) => {
        proxies = list;
      })
      .catch(() => {
        proxies = [];
      });
  });

  // --- Escalation policy (F2.3) ----------------------------------------
  // This is the monitor's DIRECT assignment only. An inherited folder policy is
  // deliberately not shown here: rendering it would make saving this form
  // silently convert inheritance into a direct assignment, and the monitor
  // would then stop following its folder.
  let escalationPolicies = $state<EscalationPolicy[]>([]);
  let escalationPolicyId = $state("");
  let escalationBaselineId = $state("");

  $effect(() => {
    const monitorId = editingMonitor?.id;
    Promise.all([
      escalationApi.list(),
      monitorId
        ? escalationApi.getForMonitor(monitorId)
        : Promise.resolve(null),
    ])
      .then(([list, assignment]) => {
        escalationPolicies = list;
        escalationBaselineId =
          assignment && assignment.policy_id
            ? String(assignment.policy_id)
            : "";
        escalationPolicyId = escalationBaselineId;
      })
      .catch(() => {
        // A non-admin (or a caller without can_manage_notifications) gets 403
        // here. The picker stays empty and the stored assignment is left
        // alone — never cleared as a side effect of an unrelated save.
        escalationPolicies = [];
      });
  });

  /**
   * Seed the editable config from the monitor's config, minus fields that live
   * top-level on the backend (accepted_statuscodes), and with object-valued
   * fields (e.g. HTTP headers) rendered as editable text.
   */
  function buildInitialConfig(): Record<string, unknown> {
    const cfg: Record<string, unknown> = { ...(initialMonitor?.config || {}) };
    delete cfg.accepted_statuscodes;
    if (cfg.headers && typeof cfg.headers === "object") {
      cfg.headers = stringifyHeaders(cfg.headers);
    }
    // Older Kuma imports already carry expected_value. Before the guided
    // comparison UI existed, no operator was stored; preserve the intended
    // equality assertion when such a monitor is edited.
    if (
      initialMonitor?.type === "http" &&
      !cfg.json_operator &&
      typeof cfg.expected_value === "string" &&
      cfg.expected_value !== ""
    ) {
      cfg.json_operator = "equals";
    }
    // Older MQTT forms stored the broker as `url`; the checker key is `broker`.
    if (
      (initialMonitor?.type === "mqtt" || !initialMonitor) &&
      (cfg.broker === undefined || cfg.broker === "") &&
      typeof cfg.url === "string" &&
      cfg.url
    ) {
      cfg.broker = cfg.url;
    }
    // Older database forms used `dsn`; checker + form use `connection_string`.
    if (
      (initialMonitor?.type === "database" || !initialMonitor) &&
      (cfg.connection_string === undefined || cfg.connection_string === "") &&
      typeof cfg.dsn === "string" &&
      cfg.dsn
    ) {
      cfg.connection_string = cfg.dsn;
    }
    // Older gRPC forms stored the target as `hostname` and the service as
    // `service`; the checker keys are `url` and `service_name`.
    if (initialMonitor?.type === "grpc" || !initialMonitor) {
      migrateLegacyGrpcConfig(cfg);
    }
    return cfg;
  }

  let formData = $state({
    name: initialMonitor?.name || "",
    description: initialMonitor?.description || "",
    owner: initialMonitor?.owner || "",
    // Default inherit on when creating inside a group; respect stored value on edit.
    inheritGroupOwner:
      (initialMonitor as MonitorWithGroup | undefined)?.inherit_group_owner ??
      editingMonitor?.group_id != null,
    // interval/timeout are top-level monitor fields (not inside config).
    interval: initialMonitor?.interval || 60,
    timeout: initialMonitor?.timeout || 30,
    retryInterval: initialMonitor?.retry_interval ?? 60,
    maxRetries: initialMonitor?.max_retries ?? 0,
    resendInterval: initialMonitor?.resend_interval ?? 0,
    // Manual display order (lower first). Default matches schema/API (2000).
    weight: initialMonitor?.weight ?? 2000,
    upsideDown: initialMonitor?.upside_down ?? false,
    tlsIgnore: initialMonitor?.tls_ignore ?? false,
    certExpiryNotify: initialMonitor?.cert_expiry_notify ?? false,
    // Edited as a comma-separated string; sent as a top-level string[] on save
    // (see handleSubmit) — the backend reads accepted_statuscodes as a sibling
    // of config, not a field inside it.
    acceptedStatusCodes: (initialMonitor?.accepted_statuscodes ?? []).join(
      ", ",
    ),
    config: buildInitialConfig(),
  });

  // Ensure config has defaults for selected type
  $effect(() => {
    const cfg = monitorTypeConfig[selectedType];
    if (cfg) {
      cfg.fields.forEach((f) => {
        if (formData.config[f.key] === undefined && f.default !== undefined) {
          formData.config[f.key] = f.default;
        }
      });
    }
  });

  function updateConfigField(key: string, value: unknown) {
    formData.config = { ...formData.config, [key]: value };
  }

  function getFieldValue(key: string): unknown {
    return formData.config[key] ?? "";
  }

  /** Whether a config field should render given showWhen dependencies. */
  function isFieldVisible(field: {
    showWhen?: { key: string; values: string[] };
  }): boolean {
    if (!field.showWhen) return true;
    const current = String(getFieldValue(field.showWhen.key) ?? "");
    return field.showWhen.values.includes(current);
  }

  // Admin-only options and types (#88): every UI gate is is_admin, and the
  // API enforces the same rules (403).
  const isAdmin = $derived(auth.user?.is_admin === true);

  let visibleFields = $derived(
    (monitorTypeConfig[selectedType]?.fields || []).filter(
      (f) => isFieldVisible(f) && (isAdmin || !f.adminOnly),
    ),
  );

  interface VisibleFieldSection {
    id: string;
    label: string;
    description?: string;
    fields: ConfigField[];
  }

  /** Extra-privilege warning for optional session-pool / storage checks. */
  let showDatabaseCapacityWarning = $derived(
    selectedType === "database" &&
      (String(getFieldValue("check_session_pool")) === "true" ||
        String(getFieldValue("check_storage")) === "true"),
  );

  let visibleFieldSections = $derived.by((): VisibleFieldSection[] => {
    const meta = monitorTypeConfig[selectedType];
    if (!meta) return [];
    if (!meta.sections?.length) {
      return [
        {
          id: "default",
          label: "",
          fields: visibleFields,
        },
      ];
    }
    return meta.sections
      .map((section) => ({
        ...section,
        fields: visibleFields.filter((field) => field.section === section.id),
      }))
      .filter((section) => section.fields.length > 0);
  });

  function sectionConfiguredCount(section: VisibleFieldSection): number {
    let count = 0;
    for (const field of section.fields) {
      const value = formData.config[field.key];
      if (field.type === "checkbox") {
        if (Boolean(value) && value !== field.default) count += 1;
      } else if (field.type === "select") {
        const str = String(value ?? "");
        if (str && str !== String(field.default ?? "")) count += 1;
      } else if (String(value ?? "").trim() !== "") {
        count += 1;
      }
    }
    return count;
  }

  function isSectionCollapsible(sectionId: string): boolean {
    return (
      selectedType === "http" &&
      (sectionId === "authentication" ||
        sectionId === "diagnostics" ||
        sectionId === "success")
    );
  }

  function isSectionOpenByDefault(section: VisibleFieldSection): boolean {
    if (section.id === "authentication" || section.id === "diagnostics") {
      return sectionConfiguredCount(section) > 0;
    }
    return true;
  }

  function serializeFormState(): string {
    return JSON.stringify({
      name: formData.name,
      description: formData.description,
      owner: formData.owner,
      type: selectedType,
      interval: formData.interval,
      timeout: formData.timeout,
      retryInterval: formData.retryInterval,
      maxRetries: formData.maxRetries,
      resendInterval: formData.resendInterval,
      weight: formData.weight,
      upsideDown: formData.upsideDown,
      tlsIgnore: formData.tlsIgnore,
      certExpiryNotify: formData.certExpiryNotify,
      acceptedStatusCodes: formData.acceptedStatusCodes,
      config: formData.config,
      groupId: selectedGroupId,
      proxyId: selectedProxyId,
    });
  }

  let initialSnapshot = $state<string | null>(null);
  onMount(() => {
    queueMicrotask(() => {
      initialSnapshot = serializeFormState();
    });
  });

  const isDirty = $derived(
    initialSnapshot !== null && serializeFormState() !== initialSnapshot,
  );

  function setFieldError(key: string, message: string | null) {
    if (message) {
      fieldErrors = { ...fieldErrors, [key]: message };
    } else if (key in fieldErrors) {
      const next = { ...fieldErrors };
      delete next[key];
      fieldErrors = next;
    }
  }

  function validateField(key: string): boolean {
    if (key === "name") {
      const ok = formData.name.trim().length > 0;
      setFieldError(key, ok ? null : m.monitor_form_name_required());
      return ok;
    }
    if (key === "interval") {
      const n = Number(formData.interval);
      const ok = Number.isFinite(n) && n >= 10;
      setFieldError(key, ok ? null : "Interval must be at least 10 seconds");
      return ok;
    }
    if (key === "timeout") {
      const n = Number(formData.timeout);
      const ok = Number.isFinite(n) && n >= 1;
      setFieldError(key, ok ? null : "Timeout must be at least 1 second");
      return ok;
    }
    const cfg = monitorTypeConfig[selectedType];
    const field = cfg?.fields.find((f) => f.key === key);
    if (field?.required && field.key !== "accepted_statuscodes" && isFieldVisible(field)) {
      const value = formData.config[field.key];
      const ok =
        value !== undefined && value !== null && String(value).trim() !== "";
      setFieldError(
        `cfg-${field.key}`,
        ok ? null : m.monitor_form_field_required({ label: field.label }),
      );
      return ok;
    }
    return true;
  }

  function focusInvalidField(elementId: string) {
    queueMicrotask(() => {
      const el = document.getElementById(elementId);
      if (!el) return;
      const details = el.closest("details");
      if (details) details.open = true;
      el.scrollIntoView({ behavior: "smooth", block: "center" });
      el.focus();
    });
  }

  let jsonAssertionSummary = $derived.by(() => {
    if (selectedType !== "http") return null;
    const path = String(getFieldValue("json_query") || "").trim();
    if (!path) return null;
    const operator = String(getFieldValue("json_operator") || "exists");
    const expected = String(getFieldValue("expected_value") || "");
    const labels: Record<string, string> = {
      exists: "must exist",
      has_value: "must have a value",
      not_exists: "must not exist",
      equals: "must equal",
      not_equals: "must not equal",
      contains: "must contain",
      not_contains: "must not contain",
    };
    return {
      path,
      condition: labels[operator] || "must exist",
      expected,
      usesExpected: !["exists", "has_value", "not_exists"].includes(operator),
    };
  });

  async function handleSubmit() {
    const nextErrors: Record<string, string> = {};
    let firstInvalidId: string | null = null;
    const recordError = (key: string, elId: string, msg: string) => {
      nextErrors[key] = msg;
      if (!firstInvalidId) firstInvalidId = elId;
    };

    if (!formData.name.trim()) {
      recordError("name", "monitor-name", m.monitor_form_name_required());
    }
    if (!selectedType) {
      recordError("type", "monitor-type", m.monitor_form_type_required());
    }
    const intervalVal = Number(formData.interval);
    if (!Number.isFinite(intervalVal) || intervalVal < 10) {
      recordError(
        "interval",
        "monitor-interval",
        "Interval must be at least 10 seconds",
      );
    }
    const timeoutVal = Number(formData.timeout);
    if (!Number.isFinite(timeoutVal) || timeoutVal < 1) {
      recordError(
        "timeout",
        "monitor-timeout",
        "Timeout must be at least 1 second",
      );
    }
    if (
      !monitor &&
      selectedGroupId === "" &&
      auth.user?.is_admin !== true &&
      auth.user?.can_create_top_level_monitors !== true
    ) {
      toast.error(m.monitor_form_group_required());
      fieldErrors = nextErrors;
      return;
    }

    const cfg = monitorTypeConfig[selectedType];
    for (const field of cfg?.fields || []) {
      if (!field.required || field.key === "accepted_statuscodes") continue;
      if (!isFieldVisible(field)) continue;
      const value = formData.config[field.key];
      if (
        value === undefined ||
        value === null ||
        String(value).trim() === ""
      ) {
        recordError(
          `cfg-${field.key}`,
          `cfg-${field.key}`,
          m.monitor_form_field_required({ label: field.label }),
        );
      }
    }
    // HTTP auth sub-fields: required only when their method is selected.
    if (selectedType === "http") {
      const method = String(formData.config.auth_method || "none");
      const need = (key: string, label: string) => {
        const v = formData.config[key];
        if (v === undefined || v === null || String(v).trim() === "") {
          recordError(
            `cfg-${key}`,
            `cfg-${key}`,
            m.monitor_form_field_required({ label }),
          );
          return false;
        }
        return true;
      };
      if (method === "basic") {
        need("auth_username", "Username");
        need("auth_password", "Password");
      } else if (method === "bearer") {
        need("auth_bearer_token", "Bearer Token");
      } else if (method === "oauth2_cc") {
        need("oauth2_token_url", "Token URL");
        need("oauth2_client_id", "Client ID");
        need("oauth2_client_secret", "Client Secret");
      }

      const jsonQuery = String(formData.config.json_query || "").trim();
      const jsonOperator = String(formData.config.json_operator || "exists");
      if (!jsonQuery && jsonOperator !== "exists") {
        recordError(
          "cfg-json_query",
          "cfg-json_query",
          m.monitor_form_json_path_required(),
        );
      }
    }

    if (selectedType === "database") {
      for (const key of ["session_pool_threshold", "storage_threshold"]) {
        const field = cfg?.fields.find((f) => f.key === key);
        if (!field || !isFieldVisible(field)) continue;
        const raw = formData.config[key];
        if (raw === undefined || raw === null || String(raw).trim() === "") {
          continue;
        }
        const n = Number(raw);
        if (!Number.isFinite(n) || n < 1 || n > 100) {
          recordError(
            `cfg-${key}`,
            `cfg-${key}`,
            m.monitor_form_percent_range({ label: field.label }),
          );
        }
      }
    }

    fieldErrors = nextErrors;
    if (firstInvalidId) {
      const firstMessage = Object.values(nextErrors)[0];
      if (firstMessage) toast.error(firstMessage);
      focusInvalidField(firstInvalidId);
      return;
    }

    loading = true;
    try {
      // accepted_statuscodes is a top-level backend field, not part of config.
      const config: Record<string, unknown> = { ...formData.config };
      delete config.accepted_statuscodes;
      if (!isAdmin) {
        // Hidden admin-only options must not be re-sent (a legacy value would
        // make the API refuse the whole save).
        for (const field of cfg?.fields || []) {
          if (field.adminOnly) delete config[field.key];
        }
      }
      if (selectedType === "database") {
        const maxGb = Number(config.storage_max_gb);
        if (!Number.isFinite(maxGb) || maxGb <= 0) {
          delete config.storage_max_gb;
        }
        delete config.capacity_check_interval;
      }
      if (selectedType === "http") {
        config.url = normalizeHttpUrl(config.url);
        formData.config = { ...formData.config, url: config.url };
        const jsonQuery = String(config.json_query || "").trim();
        const jsonOperator = String(config.json_operator || "exists");
        if (!jsonQuery) {
          delete config.json_query;
          delete config.json_query_syntax;
          delete config.json_operator;
          delete config.expected_value;
        } else {
          config.json_query = jsonQuery;
          config.json_query_syntax = String(
            config.json_query_syntax || "gjson",
          );
          config.json_operator = jsonOperator;
          if (["exists", "has_value", "not_exists"].includes(jsonOperator)) {
            delete config.expected_value;
          }
        }
      }
      // The HTTP checker (internal/adapters/checker/http.go) reads config.headers
      // as a JSON object; the form edits it as text, so parse it back here.
      if (typeof config.headers === "string") {
        const parsedHeaders = parseHeadersInput(config.headers);
        if (parsedHeaders) {
          config.headers = parsedHeaders;
        } else {
          delete config.headers;
        }
      }
      const values: MonitorDraftValues = {
        name: formData.name.trim(),
        description: formData.description.trim(),
        owner: formData.owner.trim(),
        inheritGroupOwner: formData.inheritGroupOwner,
        type: selectedType,
        interval: Number(formData.interval),
        timeout: Number(formData.timeout),
        retryInterval: Number(formData.retryInterval),
        maxRetries: Number(formData.maxRetries),
        resendInterval: Number(formData.resendInterval),
        weight: Number(formData.weight),
        upsideDown: formData.upsideDown,
        tlsIgnore: formData.tlsIgnore,
        certExpiryNotify: formData.certExpiryNotify,
        acceptedStatusCodes: formData.acceptedStatusCodes,
        config,
        groupId: selectedGroupId === "" ? null : Number(selectedGroupId),
        proxyId: selectedProxyId === "" ? null : Number(selectedProxyId),
      };

      if (persistedMonitorId) {
        // Ordinary edits never carry `active` (buildMonitorUpdateBody): saving
        // name/description/interval changes preserves the pause state, and a
        // concurrent pause/resume is never overwritten (issue #58).
        const updated = await monitorsApi.update(
          persistedMonitorId,
          buildMonitorUpdateBody(values),
        );
        // Optimistically patch WS store so interval/timeout show immediately.
        // Clear `target` (a WS-only computed field) so the detail page's
        // targetUrl derived falls through to config.url, which reflects the
        // updated endpoint. The server will re-populate target on the next
        // monitor.update WS event.
        const { target: _stale, ...patch } = {
          ...monitor,
          ...updated,
          interval: updated.interval ?? values.interval,
          timeout: updated.timeout ?? values.timeout,
          status: monitor?.status ?? "pending",
        };
        realtime.patchMonitor(patch);
        await syncEscalationAssignment(persistedMonitorId);
        if (
          assignmentEditor &&
          !(await assignmentEditor.save(persistedMonitorId))
        ) {
          toast.error(m.probes_assignment_failed());
          return;
        }
        toast.success(m.monitor_form_updated_toast());
      } else {
        await createMonitor(values);
        toast.success(m.monitor_form_created_toast());
      }
      onSaved?.();
      close();
    } catch (err: any) {
      toast.error(err?.message || m.monitor_form_save_failed());
    } finally {
      loading = false;
    }
  }

  /**
   * Write the escalation assignment, but only when it actually changed. A user
   * whose picker never loaded (403) has baseline === current === '', so an
   * ordinary save can never clear someone else's assignment.
   */
  async function syncEscalationAssignment(monitorId: number) {
    if (escalationPolicyId === escalationBaselineId) return;
    try {
      await escalationApi.setForMonitor(
        monitorId,
        escalationPolicyId === "" ? 0 : Number(escalationPolicyId),
      );
      escalationBaselineId = escalationPolicyId;
    } catch (err: any) {
      // The monitor itself saved. Say exactly what did not.
      toast.error(err?.message || m.escalation_assign_failed());
    }
  }

  /**
   * Create the monitor and its initial check regions in exactly ONE request
   * (issue #60). The editor's draft rides the create POST as `probe_ids` /
   * `health_policy` / `probe_bindings`, and the backend commits monitor +
   * desired set atomically — a rejected set fails the create outright and
   * leaves no monitor behind, so a retry cannot duplicate. Without an editor
   * (non-admin) the draft is the backend local default and the fields are
   * omitted. No post-create PUT, resume or delete compensation exists; a
   * validation failure throws before any request is sent.
   */
  async function createMonitor(values: MonitorDraftValues) {
    const initial = assignmentEditor?.initialAssignments() ?? null;
    const created = await monitorsApi.create(
      buildMonitorCreateBody(values, initial),
    );
    persistedMonitorId = created.id;
    await syncEscalationAssignment(created.id);
  }

  function close() {
    open = false;
    onClose?.();
  }

  async function handleBackdropClose() {
    if (isDirty) {
      const discard = await confirmAction({
        title: m.monitor_form_unsaved_title(),
        message: m.monitor_form_unsaved_message(),
        confirmLabel: m.monitor_form_discard(),
        destructive: true,
      });
      if (!discard) return;
    }
    close();
  }

  /** Localized section headings for the type picker (General / Passive / …). */
  const typeSelectGroups = $derived(
    buildMonitorTypeSelectGroups(
      (id: MonitorTypeGroupId) => {
        switch (id) {
          case "general":
            return m.monitor_type_group_general();
          case "passive":
            return m.monitor_type_group_passive();
          case "infrastructure":
            return m.monitor_type_group_infrastructure();
          case "protocol":
            return m.monitor_type_group_protocol();
        }
      },
      { isAdmin, keepType: editingMonitor?.type },
    ),
  );

  // Shared, token-consistent class strings.
  const inputClass =
    "w-full rounded-lg border border-border bg-surface px-3 py-2 text-sm placeholder:text-faint focus:border-primary/40 focus:outline-none focus:ring-2 focus:ring-ring";
  const primaryBtn =
    "inline-flex items-center gap-2 rounded-lg bg-primary px-5 py-2 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60";
  const ghostBtn =
    "inline-flex items-center gap-2 rounded-lg border border-border px-4 py-2 text-sm font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground";
</script>

{#if open}
  <!-- Modal overlay -->
  <div
    class="fixed inset-0 z-50 flex items-end justify-center bg-black/60 p-0 backdrop-blur-sm sm:items-center sm:p-4"
  >
    <div
      role="presentation"
      class="absolute inset-0"
      onclick={handleBackdropClose}
    ></div>
    <div
      use:modalFocus={{ onClose: handleBackdropClose, initialFocus: "#monitor-name" }}
      class="relative z-10 flex max-h-[90dvh] w-full max-w-2xl flex-col overflow-hidden rounded-t-xl border border-border bg-card shadow-xl sm:rounded-xl"
      role="dialog"
      aria-modal="true"
      aria-labelledby="monitor-form-title"
      tabindex="-1"
    >
      <div
        class="flex shrink-0 items-center justify-between border-b border-border px-4 py-4 sm:px-6"
      >
        <h3
          id="monitor-form-title"
          class="text-lg font-semibold tracking-tight"
        >
          {monitor ? m.monitor_form_edit_title() : m.monitors_create()}
        </h3>
        <button
          type="button"
          onclick={close}
          class="grid h-8 w-8 place-items-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
          aria-label={m.btn_close()}><X class="h-5 w-5" /></button
        >
      </div>

      <form
        id="monitor-form"
        novalidate
        onsubmit={(e) => {
          e.preventDefault();
          handleSubmit();
        }}
        class="min-h-0 flex-1 space-y-6 overflow-y-auto px-4 py-5 sm:px-6"
      >
        <!-- Common fields -->
        <div class="grid grid-cols-1 gap-4 md:grid-cols-2">
          <div>
            <label for="monitor-name" class="text-sm font-medium"
              >{m.monitor_form_name_label()}</label
            >
            <input
              id="monitor-name"
              type="text"
              bind:value={formData.name}
              oninput={() => fieldErrors.name && validateField("name")}
              onblur={() => validateField("name")}
              aria-invalid={fieldErrors.name ? "true" : undefined}
              aria-describedby={fieldErrors.name ? "monitor-name-error" : undefined}
              class="{inputClass} mt-1 {fieldErrors.name ? 'border-danger/60' : ''}"
              placeholder={m.monitor_form_name_placeholder()}
            />
            {#if fieldErrors.name}
              <p id="monitor-name-error" class="mt-1 text-xs text-danger" role="alert">
                {fieldErrors.name}
              </p>
            {/if}
          </div>

          <div>
            <label for="monitor-type" class="text-sm font-medium"
              >{m.monitor_form_type_label()}</label
            >
            <div class="mt-1">
              <Select
                id="monitor-type"
                groups={typeSelectGroups}
                value={selectedType}
                onValueChange={(v) => {
                  selectedType = v;
                  fieldErrors = {};
                }}
                disabled={!!monitor}
                placeholder={m.monitor_form_type_placeholder()}
                class="w-full disabled:opacity-60"
              />
            </div>
          </div>

          <div>
            <label for="monitor-interval" class="text-sm font-medium"
              >{m.monitor_form_interval_label()}</label
            >
            <input
              id="monitor-interval"
              type="number"
              bind:value={formData.interval}
              onblur={() => validateField("interval")}
              aria-invalid={fieldErrors.interval ? "true" : undefined}
              aria-describedby={fieldErrors.interval ? "monitor-interval-error" : undefined}
              min="10"
              class="{inputClass} mt-1 {fieldErrors.interval ? 'border-danger/60' : ''}"
            />
            {#if fieldErrors.interval}
              <p id="monitor-interval-error" class="mt-1 text-xs text-danger" role="alert">
                {fieldErrors.interval}
              </p>
            {/if}
          </div>

          <div>
            <label for="monitor-timeout" class="text-sm font-medium"
              >{m.monitor_form_timeout_label()}</label
            >
            <input
              id="monitor-timeout"
              type="number"
              bind:value={formData.timeout}
              onblur={() => validateField("timeout")}
              aria-invalid={fieldErrors.timeout ? "true" : undefined}
              aria-describedby={fieldErrors.timeout ? "monitor-timeout-error" : undefined}
              min="1"
              step="0.5"
              class="{inputClass} mt-1 {fieldErrors.timeout ? 'border-danger/60' : ''}"
            />
            {#if fieldErrors.timeout}
              <p id="monitor-timeout-error" class="mt-1 text-xs text-danger" role="alert">
                {fieldErrors.timeout}
              </p>
            {/if}
          </div>
        </div>

        <!-- Per-type config -->
        <div class="border-t border-border pt-6">
          <h4 class="mb-3 text-sm font-semibold text-muted-foreground">
            {m.monitor_form_type_config_heading()}
          </h4>

          {#if selectedType === "docker"}
            <div
              class="mb-4 rounded-lg border border-warning/40 bg-warning/10 px-3 py-3 text-sm"
              role="note"
            >
              <div class="flex gap-2">
                <AlertTriangle
                  class="mt-0.5 h-4 w-4 shrink-0 text-warning"
                  aria-hidden="true"
                />
                <div class="min-w-0 space-y-2">
                  <p class="font-medium text-foreground">
                    {m.docker_monitor_warning_title()}
                  </p>
                  <p class="text-xs leading-relaxed text-muted-foreground">
                    {m.docker_monitor_warning_body()}
                  </p>
                  <div class="flex flex-wrap gap-2 pt-0.5">
                    <button
                      type="button"
                      onclick={() => (dockerGuideOpen = true)}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <BookOpen class="h-3.5 w-3.5" />
                      {m.docker_monitor_warning_view_guide()}
                    </button>
                    <button
                      type="button"
                      onclick={downloadDockerGuide}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <Download class="h-3.5 w-3.5" />
                      {m.docker_monitor_warning_download_guide()}
                    </button>
                  </div>
                </div>
              </div>
            </div>
          {/if}

          {#if selectedType === "mqtt"}
            <div
              class="mb-4 rounded-lg border border-border bg-surface/60 px-3 py-3 text-sm"
              role="note"
            >
              <div class="flex gap-2">
                <BookOpen
                  class="mt-0.5 h-4 w-4 shrink-0 text-primary"
                  aria-hidden="true"
                />
                <div class="min-w-0 space-y-2">
                  <p class="font-medium text-foreground">
                    {m.mqtt_monitor_help_title()}
                  </p>
                  <p class="text-xs leading-relaxed text-muted-foreground">
                    {m.mqtt_monitor_help_body()}
                  </p>
                  <div class="flex flex-wrap gap-2 pt-0.5">
                    <button
                      type="button"
                      onclick={() => (mqttGuideOpen = true)}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <BookOpen class="h-3.5 w-3.5" />
                      {m.mqtt_monitor_help_view_guide()}
                    </button>
                    <button
                      type="button"
                      onclick={downloadMqttGuide}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <Download class="h-3.5 w-3.5" />
                      {m.mqtt_monitor_help_download_guide()}
                    </button>
                  </div>
                </div>
              </div>
            </div>
          {/if}

          {#if selectedType === "database"}
            <div
              class="mb-4 rounded-lg border border-border bg-surface/60 px-3 py-3 text-sm"
              role="note"
            >
              <div class="flex gap-2">
                <BookOpen
                  class="mt-0.5 h-4 w-4 shrink-0 text-primary"
                  aria-hidden="true"
                />
                <div class="min-w-0 space-y-2">
                  <p class="font-medium text-foreground">
                    {m.database_monitor_help_title()}
                  </p>
                  <p class="text-xs leading-relaxed text-muted-foreground">
                    {m.database_monitor_help_body()}
                  </p>
                  <div class="flex flex-wrap gap-2 pt-0.5">
                    <button
                      type="button"
                      onclick={() => (databaseGuideOpen = true)}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <BookOpen class="h-3.5 w-3.5" />
                      {m.database_monitor_help_view_guide()}
                    </button>
                    <button
                      type="button"
                      onclick={downloadDatabaseGuide}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <Download class="h-3.5 w-3.5" />
                      {m.database_monitor_help_download_guide()}
                    </button>
                  </div>
                </div>
              </div>
            </div>
            {#if showDatabaseCapacityWarning}
              <div
                class="mb-4 rounded-lg border border-warning/40 bg-warning/10 px-3 py-3 text-sm"
                role="note"
              >
                <div class="flex gap-2">
                  <AlertTriangle
                    class="mt-0.5 h-4 w-4 shrink-0 text-warning"
                    aria-hidden="true"
                  />
                  <div class="min-w-0 space-y-2">
                    <p class="font-medium text-foreground">
                      {m.database_monitor_capacity_warning_title()}
                    </p>
                    <p class="text-xs leading-relaxed text-muted-foreground">
                      {m.database_monitor_capacity_warning_body()}
                    </p>
                    <div class="flex flex-wrap gap-2 pt-0.5">
                      <button
                        type="button"
                        onclick={() => (databaseGuideOpen = true)}
                        class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                      >
                        <BookOpen class="h-3.5 w-3.5" />
                        {m.database_monitor_help_view_guide()}
                      </button>
                      <button
                        type="button"
                        onclick={downloadDatabaseGuide}
                        class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                      >
                        <Download class="h-3.5 w-3.5" />
                        {m.database_monitor_help_download_guide()}
                      </button>
                    </div>
                  </div>
                </div>
              </div>
            {/if}
          {/if}

          {#if selectedType === "s3"}
            <div
              class="mb-4 rounded-lg border border-border bg-surface/60 px-3 py-3 text-sm"
              role="note"
            >
              <div class="flex gap-2">
                <BookOpen
                  class="mt-0.5 h-4 w-4 shrink-0 text-primary"
                  aria-hidden="true"
                />
                <div class="min-w-0 space-y-2">
                  <p class="font-medium text-foreground">
                    {m.s3_monitor_help_title()}
                  </p>
                  <p class="text-xs leading-relaxed text-muted-foreground">
                    {m.s3_monitor_help_body()}
                  </p>
                  <div class="flex flex-wrap gap-2 pt-0.5">
                    <button
                      type="button"
                      onclick={() => (s3GuideOpen = true)}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <BookOpen class="h-3.5 w-3.5" />
                      {m.s3_monitor_help_view_guide()}
                    </button>
                    <button
                      type="button"
                      onclick={downloadS3Guide}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <Download class="h-3.5 w-3.5" />
                      {m.s3_monitor_help_download_guide()}
                    </button>
                  </div>
                </div>
              </div>
            </div>
          {/if}

          {#if selectedType === "rabbitmq"}
            <div
              class="mb-4 rounded-lg border border-border bg-surface/60 px-3 py-3 text-sm"
              role="note"
            >
              <div class="flex gap-2">
                <BookOpen
                  class="mt-0.5 h-4 w-4 shrink-0 text-primary"
                  aria-hidden="true"
                />
                <div class="min-w-0 space-y-2">
                  <p class="font-medium text-foreground">
                    {m.rabbitmq_monitor_help_title()}
                  </p>
                  <p class="text-xs leading-relaxed text-muted-foreground">
                    {m.rabbitmq_monitor_help_body()}
                  </p>
                  <div class="flex flex-wrap gap-2 pt-0.5">
                    <button
                      type="button"
                      onclick={() => (rabbitmqGuideOpen = true)}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <BookOpen class="h-3.5 w-3.5" />
                      {m.rabbitmq_monitor_help_view_guide()}
                    </button>
                    <button
                      type="button"
                      onclick={downloadRabbitmqGuide}
                      class="inline-flex items-center gap-1.5 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent"
                    >
                      <Download class="h-3.5 w-3.5" />
                      {m.rabbitmq_monitor_help_download_guide()}
                    </button>
                  </div>
                </div>
              </div>
            </div>
          {/if}

          <div class="space-y-6">
            {#snippet sectionFieldsGrid(section: VisibleFieldSection)}
                <div class="grid grid-cols-1 gap-x-4 gap-y-4 md:grid-cols-2">
                  {#each section.fields as field (field.key)}
                    {#if field.type === "checkbox"}
                      <div class="md:col-span-2">
                        <div class="flex items-center gap-2">
                          <input
                            id="cfg-{field.key}"
                            type="checkbox"
                            checked={Boolean(getFieldValue(field.key))}
                            onchange={(e) =>
                              updateConfigField(
                                field.key,
                                (e.target as HTMLInputElement).checked,
                              )}
                            class="h-4 w-4 rounded border-border accent-primary"
                          />
                          <label
                            for="cfg-{field.key}"
                            class="text-sm font-medium">{field.label}</label
                          >
                        </div>
                        {#if field.help}
                          <p class="mt-1 text-xs text-muted-foreground">
                            {field.help}
                          </p>
                        {/if}
                      </div>
                    {:else}
                      <div
                        class={field.type === "textarea" || field.fullWidth
                          ? "md:col-span-2"
                          : ""}
                      >
                        <label
                          for="cfg-{field.key}"
                          class="text-sm font-medium"
                        >
                          {field.label}{field.required ? " *" : ""}
                        </label>
                        {#if field.key === "accepted_statuscodes"}
                          <input
                            id="cfg-{field.key}"
                            type="text"
                            bind:value={formData.acceptedStatusCodes}
                            placeholder={field.placeholder}
                            class="{inputClass} mt-1"
                          />
                        {:else if field.type === "select"}
                          <div class="mt-1">
                            <Select
                              id="cfg-{field.key}"
                              options={(field.options || []).map((opt) => ({
                                value: opt.value,
                                label: opt.label,
                              }))}
                              value={String(
                                getFieldValue(field.key) || field.default || "",
                              )}
                              onValueChange={(v) =>
                                updateConfigField(field.key, v)}
                              class="w-full"
                            />
                          </div>
                        {:else if field.type === "number"}
                          <input
                            id="cfg-{field.key}"
                            type="number"
                            value={getFieldValue(field.key) as number}
                            min={field.min}
                            max={field.max}
                            step={field.step}
                            oninput={(e) =>
                              updateConfigField(
                                field.key,
                                parseFloat(
                                  (e.target as HTMLInputElement).value,
                                ) || 0,
                              )}
                            class="{inputClass} mt-1"
                          />
                        {:else if field.type === "textarea"}
                          <textarea
                            id="cfg-{field.key}"
                            value={getFieldValue(field.key) as string}
                            oninput={(e) => {
                              updateConfigField(
                                field.key,
                                (e.target as HTMLTextAreaElement).value,
                              );
                              if (fieldErrors[`cfg-${field.key}`]) {
                                validateField(field.key);
                              }
                            }}
                            onblur={() => validateField(field.key)}
                            aria-invalid={fieldErrors[`cfg-${field.key}`] ? "true" : undefined}
                            aria-describedby={fieldErrors[`cfg-${field.key}`] ? `cfg-${field.key}-error` : undefined}
                            rows="4"
                            placeholder={field.placeholder}
                            class="{inputClass} mt-1 font-mono text-xs {fieldErrors[`cfg-${field.key}`] ? 'border-danger/60' : ''}"
                          ></textarea>
                        {:else if field.type === "password"}
                          <input
                            id="cfg-{field.key}"
                            type="password"
                            value={getFieldValue(field.key) as string}
                            oninput={(e) => {
                              updateConfigField(
                                field.key,
                                (e.target as HTMLInputElement).value,
                              );
                              if (fieldErrors[`cfg-${field.key}`]) {
                                validateField(field.key);
                              }
                            }}
                            onblur={() => validateField(field.key)}
                            aria-invalid={fieldErrors[`cfg-${field.key}`] ? "true" : undefined}
                            aria-describedby={fieldErrors[`cfg-${field.key}`] ? `cfg-${field.key}-error` : undefined}
                            placeholder={field.placeholder}
                            autocomplete="off"
                            class="{inputClass} mt-1 font-mono text-xs {fieldErrors[`cfg-${field.key}`] ? 'border-danger/60' : ''}"
                          />
                        {:else}
                          <input
                            id="cfg-{field.key}"
                            type="text"
                            value={getFieldValue(field.key) as string}
                            oninput={(e) => {
                              updateConfigField(
                                field.key,
                                (e.target as HTMLInputElement).value,
                              );
                              if (fieldErrors[`cfg-${field.key}`]) {
                                validateField(field.key);
                              }
                            }}
                            onblur={() => {
                              if (field.key === "url" && selectedType === "http") {
                                updateConfigField(
                                  field.key,
                                  normalizeHttpUrl(getFieldValue(field.key)),
                                );
                              }
                              validateField(field.key);
                            }}
                            aria-invalid={fieldErrors[`cfg-${field.key}`] ? "true" : undefined}
                            aria-describedby={fieldErrors[`cfg-${field.key}`] ? `cfg-${field.key}-error` : undefined}
                            placeholder={field.placeholder}
                            class="{inputClass} mt-1 {field.monospace
                              ? 'font-mono text-xs'
                              : ''} {fieldErrors[`cfg-${field.key}`] ? 'border-danger/60' : ''}"
                          />
                        {/if}
                        {#if fieldErrors[`cfg-${field.key}`]}
                          <p
                            id="cfg-{field.key}-error"
                            class="mt-1 text-xs text-danger"
                            role="alert"
                          >
                            {fieldErrors[`cfg-${field.key}`]}
                          </p>
                        {/if}
                        {#if field.help}
                          <p class="mt-1 text-xs text-muted-foreground">
                            {field.help}
                          </p>
                        {/if}
                      </div>
                    {/if}
                  {/each}

                  {#if section.id === "success" && jsonAssertionSummary}
                    <div
                      class="flex items-start gap-2 rounded-lg bg-surface/60 px-3 py-2.5 text-xs text-muted-foreground md:col-span-2"
                      role="status"
                      aria-live="polite"
                    >
                      <Braces
                        class="mt-0.5 h-4 w-4 shrink-0 text-primary"
                        aria-hidden="true"
                      />
                      <p class="min-w-0 leading-relaxed">
                        The monitor stays up when
                        <code class="break-all font-mono text-foreground"
                          >{jsonAssertionSummary.path}</code
                        >
                        <span class:mr-1={jsonAssertionSummary.usesExpected}
                          >{jsonAssertionSummary.condition}</span
                        >{#if jsonAssertionSummary.usesExpected}
                          <code class="font-mono text-foreground"
                            >{jsonAssertionSummary.expected}</code
                          >{/if}.
                      </p>
                    </div>
                  {/if}
                </div>
            {/snippet}

            {#each visibleFieldSections as section, sectionIndex (section.id)}
              {@const configured = sectionConfiguredCount(section)}
              {#if isSectionCollapsible(section.id)}
                <details
                  open={isSectionOpenByDefault(section)}
                  class="rounded-xl border border-border bg-surface/30 px-4 py-3"
                >
                  <summary class="flex cursor-pointer list-none items-center justify-between gap-2 text-sm font-semibold tracking-tight text-foreground [&::-webkit-details-marker]:hidden">
                    <span>{section.label}</span>
                    {#if configured > 0}
                      <span class="rounded-full border border-primary/25 bg-primary/10 px-2 py-0.5 text-[11px] font-medium text-primary">
                        {m.monitor_form_configured_count({ count: configured })}
                      </span>
                    {/if}
                  </summary>
                  {#if section.description}
                    <p class="mt-1 text-xs text-muted-foreground">
                      {section.description}
                    </p>
                  {/if}
                  <div class="mt-4">
                    {@render sectionFieldsGrid(section)}
                  </div>
                </details>
              {:else}
                <section
                  class:border-t={sectionIndex > 0}
                  class:border-border={sectionIndex > 0}
                  class:pt-6={sectionIndex > 0}
                  aria-labelledby={section.label
                    ? `monitor-config-${section.id}`
                    : undefined}
                >
                  {#if section.label}
                    <div class="mb-4">
                      <h5
                        id="monitor-config-{section.id}"
                        class="text-sm font-semibold tracking-tight text-foreground"
                      >
                        {section.label}
                      </h5>
                      {#if section.description}
                        <p class="mt-1 text-xs text-muted-foreground">
                          {section.description}
                        </p>
                      {/if}
                    </div>
                  {/if}
                  {@render sectionFieldsGrid(section)}
                </section>
              {/if}
            {/each}
          </div>
        </div>

        {#if auth.user?.is_admin}
          <ProbeAssignments
            bind:this={assignmentEditor}
            monitorId={initialMonitor?.id}
            monitorType={selectedType}
          />
        {/if}

        <!-- Advanced settings (applies to all monitor types; kept open by default for E2E & quick access) -->
        <details open class="rounded-xl border border-border bg-surface/30 px-4 py-3">
          <summary class="cursor-pointer list-none text-sm font-semibold tracking-tight text-foreground [&::-webkit-details-marker]:hidden">
            {m.monitor_form_advanced_heading()}
          </summary>
          <div class="mt-4 grid grid-cols-1 gap-x-4 gap-y-4 md:grid-cols-2">
            <div class="md:col-span-2 space-y-3">
              <div class="flex items-start gap-2">
                <input
                  id="monitor-inherit-owner"
                  type="checkbox"
                  class="mt-1 h-4 w-4 rounded border-border accent-primary"
                  checked={formData.inheritGroupOwner}
                  disabled={selectedGroupId === ""}
                  onchange={(e) =>
                    (formData.inheritGroupOwner = (
                      e.target as HTMLInputElement
                    ).checked)}
                />
                <div class="min-w-0">
                  <label for="monitor-inherit-owner" class="text-sm font-medium"
                    >{m.monitor_form_inherit_owner_label()}</label
                  >
                  <p class="mt-0.5 text-xs text-muted-foreground">
                    {selectedGroupId === ""
                      ? m.monitor_form_inherit_owner_needs_group()
                      : m.monitor_form_inherit_owner_help()}
                  </p>
                </div>
              </div>
              <div>
                <label class="text-sm font-medium" for="monitor-owner"
                  >{m.monitor_form_owner_label()}</label
                >
                <input
                  id="monitor-owner"
                  type="text"
                  bind:value={formData.owner}
                  placeholder={m.monitor_form_owner_placeholder()}
                  disabled={formData.inheritGroupOwner &&
                    selectedGroupId !== ""}
                  class="{inputClass} mt-1 disabled:opacity-60"
                />
                <p class="mt-1 text-xs text-muted-foreground">
                  {formData.inheritGroupOwner && selectedGroupId !== ""
                    ? m.monitor_form_owner_inherited_help()
                    : m.monitor_form_owner_help()}
                </p>
              </div>
            </div>

            <div class="md:col-span-2">
              <label class="text-sm font-medium" for="monitor-description"
                >{m.monitor_form_description_label()}</label
              >
              <textarea
                id="monitor-description"
                bind:value={formData.description}
                rows="2"
                placeholder={m.monitor_form_description_placeholder()}
                class="{inputClass} mt-1"></textarea>
            </div>

            <div>
              <label class="text-sm font-medium" for="monitor-retry-interval"
                >{m.monitor_form_retry_interval_label()}</label
              >
              <input
                id="monitor-retry-interval"
                type="number"
                bind:value={formData.retryInterval}
                min="0"
                class="{inputClass} mt-1"
              />
              <p class="mt-1 text-xs text-muted-foreground">
                {m.monitor_form_retry_interval_help()}
              </p>
            </div>

            <div>
              <label class="text-sm font-medium" for="monitor-max-retries"
                >{m.monitor_form_max_retries_label()}</label
              >
              <input
                id="monitor-max-retries"
                type="number"
                bind:value={formData.maxRetries}
                min="0"
                class="{inputClass} mt-1"
              />
              <p class="mt-1 text-xs text-muted-foreground">
                {m.monitor_form_max_retries_help()}
              </p>
            </div>

            <div>
              <label class="text-sm font-medium" for="monitor-resend-interval"
                >{m.monitor_form_resend_interval_label()}</label
              >
              <input
                id="monitor-resend-interval"
                type="number"
                bind:value={formData.resendInterval}
                min="0"
                class="{inputClass} mt-1"
              />
              <p class="mt-1 text-xs text-muted-foreground">
                {m.monitor_form_resend_interval_help()}
              </p>
            </div>

            <div>
              <label class="text-sm font-medium" for="monitor-weight"
                >{m.monitor_form_weight_label()}</label
              >
              <input
                id="monitor-weight"
                type="number"
                bind:value={formData.weight}
                min="0"
                step="1"
                class="{inputClass} mt-1"
              />
              <p class="mt-1 text-xs text-muted-foreground">
                {m.monitor_form_weight_help()}
              </p>
            </div>

            <div>
              <label class="text-sm font-medium" for="monitor-group"
                >{m.monitor_form_group_label()}</label
              >
              <div class="mt-1">
                <Select
                  id="monitor-group"
                  options={[
                    ...(topLevelOptionAllowed
                      ? [{ value: "", label: m.option_none() }]
                      : []),
                    ...groupOptions.map((opt) => ({
                      value: String(opt.id),
                      label:
                        "\u00A0\u00A0".repeat(opt.depth) +
                        (opt.depth > 0 ? "↳ " : "") +
                        opt.name,
                    })),
                  ]}
                  value={selectedGroupId}
                  onValueChange={(v) => (selectedGroupId = v)}
                  class="w-full"
                />
              </div>
              <p class="mt-1 text-xs text-muted-foreground">
                {m.monitor_form_group_help()}
              </p>
            </div>

            <!-- Assigning a proxy is admin-only (#88). A non-admin's save
                 keeps the stored proxy_id unchanged, which the API allows. -->
            {#if isAdmin}
              <div>
                <label class="text-sm font-medium" for="monitor-proxy"
                  >{m.monitor_form_proxy_label()}</label
                >
                <div class="mt-1">
                  <Select
                    id="monitor-proxy"
                    options={[
                      { value: "", label: m.option_none() },
                      ...proxies.map((p) => ({
                        value: String(p.id),
                        label: `${p.protocol}://${p.host}:${p.port}${p.is_default ? m.monitor_form_proxy_default() : ""}`,
                      })),
                    ]}
                    value={selectedProxyId}
                    onValueChange={(v) => (selectedProxyId = v)}
                    class="w-full"
                  />
                </div>
                <p class="mt-1 text-xs text-muted-foreground">
                  {m.monitor_form_proxy_help()}
                </p>
              </div>
            {/if}

            <div>
              <label class="text-sm font-medium" for="monitor-escalation"
                >{m.escalation_assign_label()}</label
              >
              <div class="mt-1">
                <Select
                  id="monitor-escalation"
                  options={[
                    { value: "", label: m.escalation_assign_none() },
                    ...escalationPolicies.map((p) => ({
                      value: String(p.id),
                      label: p.enabled
                        ? p.name
                        : `${p.name} (${m.escalation_disabled()})`,
                    })),
                  ]}
                  value={escalationPolicyId}
                  onValueChange={(v) => (escalationPolicyId = v)}
                  class="w-full"
                />
              </div>
              <p class="mt-1 text-xs text-muted-foreground">
                {m.escalation_assign_help_monitor()}
              </p>
            </div>

            <div class="flex items-center gap-2 pt-6">
              <input
                id="monitor-upside-down"
                type="checkbox"
                bind:checked={formData.upsideDown}
                class="h-4 w-4 rounded border-border accent-primary"
              />
              <label for="monitor-upside-down" class="text-sm font-medium"
                >{m.monitor_form_upside_down_label()}</label
              >
            </div>

            {#if selectedType === "http" || selectedType === "s3"}
              <div>
                <div class="flex items-center gap-2">
                  <input
                    id="monitor-tls-ignore"
                    type="checkbox"
                    bind:checked={formData.tlsIgnore}
                    class="h-4 w-4 rounded border-border accent-primary"
                  />
                  <label for="monitor-tls-ignore" class="text-sm font-medium"
                    >{m.monitor_form_tls_ignore_label()}</label
                  >
                </div>
                <p class="mt-1 text-xs text-warning">
                  {m.monitor_form_tls_ignore_warning()}
                </p>
              </div>
            {/if}
            {#if selectedType === "http"}
              <div>
                <div class="flex items-center gap-2">
                  <input
                    id="monitor-cert-expiry-notify"
                    type="checkbox"
                    bind:checked={formData.certExpiryNotify}
                    class="h-4 w-4 rounded border-border accent-primary"
                  />
                  <label
                    for="monitor-cert-expiry-notify"
                    class="text-sm font-medium"
                    >{m.monitor_form_cert_expiry_notify_label()}</label
                  >
                </div>
                <p class="mt-1 text-xs text-muted-foreground">
                  {m.monitor_form_cert_expiry_notify_help()}
                </p>
              </div>
            {/if}
          </div>
        </details>
      </form>

      <div
        class="flex shrink-0 justify-end gap-3 border-t border-border bg-card px-4 py-4 sm:px-6"
      >
        <button type="button" onclick={close} class={ghostBtn}
          >{m.btn_cancel()}</button
        >
        <button
          type="submit"
          form="monitor-form"
          disabled={loading}
          class={primaryBtn}
        >
          {loading
            ? m.btn_saving()
            : monitor
              ? m.monitor_form_save_changes()
              : m.monitors_create()}
        </button>
      </div>
    </div>
  </div>

  <DockerSetupGuide bind:open={dockerGuideOpen} />
  <MqttSetupGuide bind:open={mqttGuideOpen} />
  <DatabaseSetupGuide bind:open={databaseGuideOpen} />
  <RabbitmqSetupGuide bind:open={rabbitmqGuideOpen} />
  <S3SetupGuide bind:open={s3GuideOpen} />
{/if}
