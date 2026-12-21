<script lang="ts">
  /**
   * Review one plan an automation key prepared (L01). Nothing has changed
   * until the owner presses Approve and answers the passkey prompt; the
   * server then creates the monitor paused, in one database commit. Cancel
   * ends the plan without any change and needs no passkey.
   */
  import { onMount } from "svelte";
  import { page } from "$app/state";
  import { toast } from "svelte-sonner";
  import { Bot } from "@lucide/svelte";
  import * as m from "#lib/paraglide/messages.js";
  import { confirmAction } from "#lib/stores/confirm.svelte.js";
  import {
    automationApi,
    validOperationId,
    type AutomationPlan,
  } from "#lib/api/automation.js";
  import { monitorGroupsApi } from "#lib/api/monitorGroups.js";
  import { isWebAuthnSupported } from "#lib/api/webauthn.js";
  import Skeleton from "#lib/components/Skeleton.svelte";

  const fields: [string, () => string][] = [
    ["name", m.automation_review_field_name],
    ["description", m.automation_review_field_description],
    ["url", m.automation_review_field_url],
    ["method", m.automation_review_field_method],
    ["interval", m.automation_review_field_interval],
    ["timeout", m.automation_review_field_timeout],
    ["max_retries", m.automation_review_field_max_retries],
    ["retry_interval", m.automation_review_field_retry_interval],
    ["accepted_status_codes", m.automation_review_field_accepted_status_codes],
  ];

  const id = $derived(page.params.id ?? "");
  let plan = $state<AutomationPlan | null>(null);
  let phase = $state<"loading" | "ready" | "missing" | "error">("loading");
  let folder = $state("");
  let keyName = $state("");
  let busy = $state(false);

  const when = (iso: string) =>
    new Date(iso).toLocaleString(undefined, {
      dateStyle: "medium",
      timeStyle: "short",
    });
  const reason = (err: unknown) =>
    (err as { message?: string })?.message ?? String(err);
  const show = (value: unknown) =>
    Array.isArray(value) ? value.join(", ") : String(value ?? "");

  async function load() {
    if (!validOperationId(id)) {
      phase = "missing";
      return;
    }
    try {
      plan = await automationApi.plan(id);
      phase = "ready";
    } catch (err) {
      phase = reason(err) === "not found" ? "missing" : "error";
      return;
    }
    if (plan.group_id) {
      folder = `#${plan.group_id}`;
      monitorGroupsApi
        .get(plan.group_id)
        .then((g) => (folder = g.name))
        .catch(() => {});
    }
    keyName = `#${plan.key_id}`;
    automationApi
      .enrollments()
      .then((list) => {
        const match = list.enrollments.find((e) => e.key_id === plan?.key_id);
        if (match) keyName = match.key_name;
      })
      .catch(() => {});
  }

  async function approve() {
    if (!plan || busy) return;
    busy = true;
    try {
      await automationApi.approve(plan.operation_id);
      toast.success(m.automation_review_applied());
      plan = await automationApi.plan(plan.operation_id);
    } catch (err) {
      const text = reason(err);
      toast.error(m.automation_review_error({ reason: text }));
      plan = await automationApi.plan(plan.operation_id).catch(() => plan);
    } finally {
      busy = false;
    }
  }

  async function cancel() {
    if (!plan || busy) return;
    const ok = await confirmAction({
      title: m.automation_review_cancel_title(),
      message: m.automation_review_cancel_body(),
      confirmLabel: m.automation_review_cancel(),
      cancelLabel: m.automation_review_cancel_keep(),
      destructive: true,
    });
    if (!ok) return;
    busy = true;
    try {
      plan = await automationApi.cancel(plan.operation_id);
    } catch (err) {
      toast.error(reason(err));
      plan = await automationApi.plan(plan.operation_id).catch(() => plan);
    } finally {
      busy = false;
    }
  }

  function ended(p: AutomationPlan): string {
    switch (p.state) {
      case "cancelled":
        return m.automation_review_ended_cancel();
      case "expired":
        return m.automation_review_ended_expired();
      case "invalidated":
        return m.automation_review_ended_invalidated();
      default:
        return m.automation_review_ended_failed();
    }
  }

  onMount(() => {
    void load();
  });
</script>

<svelte:head>
  <title>{m.app_name()} · {m.automation_review_title()}</title>
</svelte:head>

<div class="mx-auto max-w-2xl space-y-6">
  <div class="flex items-center gap-3">
    <span
      class="grid h-10 w-10 shrink-0 place-items-center rounded-lg bg-elevated"
      ><Bot class="h-5 w-5 text-muted-foreground" aria-hidden="true" /></span
    >
    <div>
      <h1 class="text-2xl font-semibold tracking-tight">
        {m.automation_review_title()}
      </h1>
      <p class="mt-1 text-sm text-muted-foreground">
        {m.automation_review_help()}
      </p>
    </div>
  </div>

  {#if phase === "loading"}
    <Skeleton class="h-48 w-full" />
  {:else if phase === "missing"}
    <p class="rounded-lg border border-border bg-card p-4 text-sm">
      {m.automation_review_not_found()}
    </p>
  {:else if phase === "error"}
    <p
      class="rounded-lg border border-danger/25 bg-danger/10 p-4 text-sm text-danger"
      role="alert"
    >
      {m.automation_review_load_error()}
    </p>
  {:else if plan}
    <section
      class="rounded-xl border border-border bg-card p-4 sm:p-6"
      data-testid="automation-plan"
      data-state={plan.state}
    >
      <h2 class="text-sm font-semibold">
        {m.automation_review_action_create()}
      </h2>
      <dl class="mt-4 grid gap-x-4 gap-y-2 text-sm sm:grid-cols-[12rem_1fr]">
        <dt class="text-muted-foreground">{m.automation_review_folder()}</dt>
        <dd class="break-words">{folder}</dd>
        <dt class="text-muted-foreground">{m.automation_review_key()}</dt>
        <dd class="break-words">{keyName}</dd>
        {#each fields as [field, label] (field)}
          {#if plan.changes[field] !== undefined && plan.changes[field] !== ""}
            <dt class="text-muted-foreground">{label()}</dt>
            <dd class="font-mono text-xs break-all">
              {show(plan.changes[field])}
            </dd>
          {/if}
        {/each}
      </dl>

      {#if plan.state === "pending_confirmation"}
        <p class="mt-4 text-xs text-muted-foreground">
          {m.automation_review_expires({ time: when(plan.expires_at) })}
        </p>
        {#if !plan.can_approve}
          <p
            class="mt-3 rounded-lg border border-border bg-elevated p-3 text-xs text-muted-foreground"
          >
            {m.automation_review_disabled()}
          </p>
        {/if}
        <div class="mt-4 flex flex-wrap gap-2">
          {#if plan.can_approve && isWebAuthnSupported()}
            <button
              type="button"
              disabled={busy}
              onclick={approve}
              data-testid="automation-approve"
              class="rounded-lg bg-primary px-4 py-2 text-sm font-medium text-primary-foreground hover:bg-primary/90 disabled:opacity-60"
            >
              {busy
                ? m.automation_review_waiting()
                : m.automation_review_approve()}
            </button>
          {/if}
          <button
            type="button"
            disabled={busy}
            onclick={cancel}
            data-testid="automation-cancel"
            class="rounded-lg border border-border px-4 py-2 text-sm font-medium hover:bg-accent disabled:opacity-60"
          >
            {m.automation_review_cancel()}
          </button>
        </div>
      {:else if plan.state === "applied"}
        <p
          class="mt-4 rounded-lg border border-success/25 bg-success/10 p-3 text-sm"
          role="status"
        >
          {m.automation_review_applied()}
          {#if plan.monitor_id}
            <a class="ml-1 underline" href="/monitors/{plan.monitor_id}"
              >{m.automation_review_open_monitor()}</a
            >
          {/if}
        </p>
      {:else}
        <p
          class="mt-4 rounded-lg border border-border bg-elevated p-3 text-sm"
          role="status"
        >
          {ended(plan)}
        </p>
      {/if}
    </section>
  {/if}

  <a class="text-sm text-muted-foreground underline" href="/settings"
    >{m.automation_review_back()}</a
  >
</div>
