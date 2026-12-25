<script lang="ts">
  /**
   * Edits one remote probe's own alert channel list (admin only; the parent
   * page gates it). Nothing changes until Save, and a save replaces the whole
   * list at the revision this editor loaded. A refused save keeps the draft on
   * screen, so another admin's change is never overwritten silently.
   */
  import { onMount } from "svelte";
  import { resolve } from "$app/paths";
  import {
    notificationsApi,
    type Notification,
  } from "#lib/api/notifications.js";
  import {
    probesApi,
    type ProbeAlertChannel,
    type ProbeAlertChannelsView,
  } from "#lib/api/probes.js";
  import {
    alertChannelRows,
    alertChannelsAllDisabled,
    alertChannelsProblem,
    sameAlertChannels,
    setAlertChannelTarget,
    toggleAlertChannel,
    type AlertChannelsProblem,
  } from "#lib/probe-alert-channels.js";
  import { notificationTypeConfig } from "#lib/notification-types.js";
  import LoadErrorNotice from "#lib/components/LoadErrorNotice.svelte";
  import * as m from "#lib/paraglide/messages.js";

  let {
    probeId,
    enabled,
    onSaving,
    onPaused,
  }: {
    probeId: string;
    enabled: boolean;
    /** Reports the start and end of a save. */
    onSaving: (saving: boolean) => void;
    /** A save was refused because the probe is paused: reload its state. */
    onPaused: () => Promise<void>;
  } = $props();

  let channels = $state<Notification[]>([]);
  let baseline = $state<ProbeAlertChannelsView | null>(null);
  let draft = $state<ProbeAlertChannel[]>([]);
  let loading = $state(true);
  let loadFailed = $state(false);
  let saving = $state(false);
  let saved = $state(false);
  // Whether the probe is paused is the page's to say, through `enabled`.
  let problem = $state<Exclude<AlertChannelsProblem, "paused"> | null>(null);

  const buttonClass =
    "rounded-lg border border-border px-4 py-2 text-sm hover:bg-accent disabled:opacity-60";
  const rows = $derived(alertChannelRows(channels, baseline?.channels ?? []));
  const changed = $derived(
    baseline !== null && !sameAlertChannels(draft, baseline.channels),
  );
  const willClear = $derived(changed && draft.length === 0);
  const allDisabled = $derived(alertChannelsAllDisabled(draft, channels));
  const needsReload = $derived(problem === "conflict" || problem === "missing");
  const locked = $derived(!enabled || saving || needsReload);
  const problemText = $derived.by(() => {
    switch (problem) {
      case "conflict":
        return m.probes_alerts_conflict();
      case "missing":
        return m.probes_alerts_missing();
      case "other":
        return m.probes_alerts_save_failed();
      default:
        return "";
    }
  });

  async function load() {
    loading = true;
    loadFailed = false;
    problem = null;
    saved = false;
    try {
      const [available, list] = await Promise.all([
        notificationsApi.list(),
        probesApi.alertChannels(probeId),
      ]);
      channels = available;
      baseline = list;
      draft = list.channels;
    } catch {
      loadFailed = true;
    } finally {
      loading = false;
    }
  }

  function edit(next: ProbeAlertChannel[]) {
    draft = next;
    saved = false;
    problem = null;
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (!baseline || !changed || locked) return;
    saving = true;
    onSaving(true);
    saved = false;
    problem = null;
    try {
      baseline = await probesApi.replaceAlertChannels(
        probeId,
        baseline.revision,
        draft,
      );
      draft = baseline.channels;
      saved = true;
    } catch (error) {
      const refused = alertChannelsProblem(error);
      if (refused === "paused") {
        await onPaused();
        // The page shows no pause if the reload failed or the probe runs again.
        if (enabled) problem = "other";
      } else problem = refused;
    } finally {
      saving = false;
      onSaving(false);
    }
  }

  onMount(() => {
    void load();
  });
</script>

<section
  class="space-y-4 rounded-xl border border-border bg-card p-5"
  aria-label={m.probes_alerts_title()}
  data-testid="probe-alert-channels"
>
  <div class="space-y-2">
    <h2 class="text-sm font-semibold">{m.probes_alerts_title()}</h2>
    <p class="text-sm text-muted-foreground">{m.probes_alerts_help()}</p>
    <p class="text-xs text-muted-foreground">{m.probes_alerts_scope()}</p>
  </div>
  {#if loading}
    <p role="status" class="animate-pulse text-sm text-muted-foreground">
      {m.probes_alerts_loading()}
    </p>
  {:else if loadFailed || !baseline}
    <LoadErrorNotice
      message={m.probes_alerts_load_failed()}
      onRetry={() => void load()}
    />
  {:else}
    <p class="text-sm font-medium" data-testid="probe-alert-channels-state">
      {baseline.channels.length > 0
        ? m.probes_alerts_on()
        : m.probes_alerts_off()}
    </p>
    {#if !enabled}
      <p role="status" class="text-sm text-warning">
        {m.probes_alerts_paused()}
      </p>
    {/if}
    {#if rows.length === 0}
      <p class="text-sm text-muted-foreground">
        {m.probes_alerts_none()}
        <a
          href={resolve("notifications")}
          class="text-primary underline-offset-2 hover:underline"
          >{m.nav_notifications()}</a
        >
      </p>
    {:else}
      <form class="space-y-4" onsubmit={save}>
        <ul class="max-h-96 overflow-y-auto rounded-lg border border-border">
          {#each rows as row (row.id)}
            {@const item = draft.find((d) => d.notification_id === row.id)}
            {@const name =
              row.channel?.name ?? m.probes_alerts_unknown({ id: row.id })}
            <li
              class="flex flex-col gap-2 border-b border-border px-4 py-3 text-sm last:border-b-0 sm:flex-row sm:items-center sm:justify-between"
            >
              <label class="flex min-w-0 flex-1 cursor-pointer items-start gap-3">
                <input
                  type="checkbox"
                  class="mt-0.5 h-4 w-4 shrink-0 accent-primary disabled:opacity-50"
                  aria-label={name}
                  aria-describedby={row.channel
                    ? `probe-alert-channel-${row.id}`
                    : undefined}
                  checked={item !== undefined}
                  disabled={locked}
                  onchange={(e) =>
                    edit(
                      toggleAlertChannel(
                        draft,
                        row.id,
                        e.currentTarget.checked,
                      ),
                    )}
                />
                <span class="min-w-0">
                  <span class="block truncate font-medium">{name}</span>
                  {#if row.channel}
                    <span
                      id="probe-alert-channel-{row.id}"
                      class="text-xs text-muted-foreground"
                      >{notificationTypeConfig[row.channel.type]?.label ??
                        row.channel.type}{#if !row.channel.active}{` · ${m.notifications_disabled()}`}{/if}</span
                    >
                  {/if}
                </span>
              </label>
              {#if item}
                <label
                  class="flex shrink-0 cursor-pointer items-center gap-1.5 pl-7 text-xs text-muted-foreground sm:pl-0"
                >
                  <input
                    type="checkbox"
                    class="h-4 w-4 accent-primary disabled:opacity-50"
                    aria-label="{m.notification_assignments_include_target()}: {name}"
                    checked={item.include_target}
                    disabled={locked}
                    onchange={(e) =>
                      edit(
                        setAlertChannelTarget(
                          draft,
                          row.id,
                          e.currentTarget.checked,
                        ),
                      )}
                  />
                  {m.notification_assignments_include_target()}
                </label>
              {/if}
            </li>
          {/each}
        </ul>
        {#if willClear}
          <p role="status" class="text-sm text-warning">
            {m.probes_alerts_will_clear()}
          </p>
        {/if}
        {#if allDisabled}
          <p role="status" class="text-sm text-warning">
            {m.probes_alerts_all_disabled()}
          </p>
        {/if}
        {#if problem}
          <div role="alert" class="space-y-2 text-sm text-danger">
            <p>{problemText}</p>
            {#if needsReload}
              <button
                type="button"
                class="{buttonClass} text-foreground"
                onclick={() => void load()}>{m.probes_alerts_reload()}</button
              >
            {/if}
          </div>
        {/if}
        {#if saved}
          <p role="status" class="text-sm text-warning">
            {m.probes_alerts_saved()}
          </p>
        {/if}
        <div class="flex flex-wrap gap-3">
          <button
            type="submit"
            class="rounded-lg bg-primary px-4 py-2 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60"
            disabled={locked || !changed}
            >{saving ? m.probes_saving() : m.probes_alerts_save()}</button
          >
          <button
            type="button"
            class={buttonClass}
            disabled={locked || draft.length === 0}
            onclick={() => edit([])}>{m.probes_alerts_untick()}</button
          >
        </div>
      </form>
    {/if}
  {/if}
</section>
