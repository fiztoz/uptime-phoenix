<script lang="ts">
  import { onMount } from "svelte";
  import { goto } from "$app/navigation";
  import {
    AlertTriangle,
    BellRing,
    History,
    Plus,
    Radio,
    Trash2,
  } from "@lucide/svelte";
  import { incidentsApi, type Incident } from "#lib/api/incidents.js";
  import { statusPagesApi, type StatusPage } from "#lib/api/statuspages.js";
  import { auth } from "#lib/stores/auth.svelte.js";
  import { confirmAction } from "#lib/stores/confirm.svelte.js";
  import { toast } from "svelte-sonner";
  import Skeleton from "#lib/components/Skeleton.svelte";
  import EmptyState from "#lib/components/EmptyState.svelte";
  import Select from "#lib/components/Select.svelte";
  import * as m from "#lib/paraglide/messages.js";

  type IncidentView = "active" | "history";

  let incidents = $state<Incident[]>([]);
  let statusPages = $state<StatusPage[]>([]);
  let loading = $state(true);
  let loadError = $state<string | null>(null);
  let selectedView = $state<IncidentView>("active");
  let selectedStatusPageId = $state("");
  let newNoticePageId = $state("");
  let deletingIds = $state<Set<number>>(new Set());

  const isUserAdmin = $derived(auth.user?.is_admin ?? false);
  const statusPageById = $derived(
    new Map(statusPages.map((sp) => [sp.id, sp])),
  );
  const statusPageOptions = $derived([
    { value: "", label: m.incidents_all_pages() },
    ...statusPages.map((sp) => ({ value: String(sp.id), label: sp.title })),
  ]);
  const filterByPage = (list: Incident[]) =>
    selectedStatusPageId === ""
      ? list
      : list.filter(
          (incident) => String(incident.status_page_id) === selectedStatusPageId,
        );

  const activeIncidents = $derived(
    filterByPage(incidents.filter((incident) => incident.active)),
  );
  const resolvedIncidents = $derived(
    filterByPage(incidents.filter((incident) => !incident.active)),
  );
  const visibleIncidents = $derived(
    selectedView === "active" ? activeIncidents : resolvedIncidents,
  );

  async function load() {
    loading = true;
    loadError = null;
    try {
      const [incList, pageList] = await Promise.all([
        incidentsApi.list(),
        isUserAdmin
          ? statusPagesApi.list().catch(() => [] as StatusPage[])
          : Promise.resolve([] as StatusPage[]),
      ]);
      incidents = incList;
      statusPages = pageList;
      if (!newNoticePageId && pageList.length > 0) {
        newNoticePageId = String(pageList[0].id);
      }
    } catch (error: unknown) {
      const message =
        error && typeof error === "object" && "message" in error
          ? String((error as { message: string }).message)
          : m.incidents_page_load_failed();
      loadError = message;
      toast.error(message);
    } finally {
      loading = false;
    }
  }

  onMount(load);

  function goCreateNotice() {
    const target = newNoticePageId || (statusPages[0] ? String(statusPages[0].id) : "");
    if (!target) {
      void goto("/status-pages");
      return;
    }
    void goto(`/status-pages/${target}`);
  }

  async function deleteResolvedIncident(incident: Incident) {
    if (!isUserAdmin || incident.active || deletingIds.has(incident.id)) return;
    const confirmed = await confirmAction({
      title: m.incidents_delete_confirm_title({ title: incident.title }),
      message: m.incidents_delete_confirm_description(),
      confirmLabel: m.incidents_delete(),
      destructive: true,
    });
    if (!confirmed) return;

    deletingIds = new Set([...deletingIds, incident.id]);
    try {
      await incidentsApi.remove(incident);
      incidents = incidents.filter((item) => item.id !== incident.id);
      toast.success(m.incidents_delete_success());
    } catch (error: unknown) {
      const message =
        error && typeof error === "object" && "message" in error
          ? String((error as { message: string }).message)
          : m.incidents_delete_failed();
      toast.error(message);
    } finally {
      const next = new Set(deletingIds);
      next.delete(incident.id);
      deletingIds = next;
    }
  }

  function styleClass(style: string): string {
    if (style === "danger") return "bg-danger/10 text-danger border-danger/25";
    if (style === "warning")
      return "bg-warning/10 text-warning border-warning/25";
    if (style === "success")
      return "bg-success/10 text-success border-success/25";
    return "bg-muted/40 text-muted-foreground border-border";
  }
</script>

<svelte:head>
  <title>{m.app_name()} · {m.incidents_title()}</title>
</svelte:head>

<div class="space-y-6">
  <div class="flex flex-col gap-4 sm:flex-row sm:items-start sm:justify-between">
    <div>
      <h1 class="text-2xl font-semibold tracking-tight">{m.incidents_title()}</h1>
      <p class="mt-1 text-sm text-muted-foreground">
        {m.incidents_page_subtitle()}
      </p>
    </div>
    <div class="flex flex-wrap items-center gap-2">
      <a
        href="/alerts"
        class="inline-flex items-center gap-1.5 rounded-lg border border-border px-3 py-2 text-sm font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
      >
        <BellRing class="h-4 w-4" />
        {m.incidents_view_alerts()}
      </a>
      {#if isUserAdmin && statusPages.length > 0}
        <button
          type="button"
          onclick={goCreateNotice}
          class="inline-flex items-center gap-1.5 rounded-lg bg-primary px-4 py-2 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          <Plus class="h-4 w-4" />
          {m.incidents_new_notice()}
        </button>
      {/if}
    </div>
  </div>

  {#if loading}
    <div class="rounded-xl border border-border bg-card" role="status">
      <span class="sr-only">{m.incidents_page_loading()}</span>
      {#each Array(3) as _, index}
        <div class="px-5 py-4 {index < 2 ? 'border-b border-border' : ''}">
          <Skeleton class="h-4 w-44" /><Skeleton class="mt-3 h-3 w-2/3" />
        </div>
      {/each}
    </div>
  {:else if loadError}
    {#snippet retryAction()}
      <button
        type="button"
        onclick={load}
        class="inline-flex items-center rounded-lg border border-border px-4 py-2 text-sm font-medium transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
      >
        {m.monitor_group_form_retry()}
      </button>
    {/snippet}
    <EmptyState
      icon={AlertTriangle}
      title={m.incidents_page_load_failed()}
      description={loadError}
      action={retryAction}
    />
  {:else}
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div
        class="inline-flex w-full rounded-xl border border-border bg-muted/30 p-1 sm:w-auto"
        aria-label={m.incidents_view_selector()}
      >
        <button
          type="button"
          aria-pressed={selectedView === "active"}
          onclick={() => (selectedView = "active")}
          class="inline-flex min-w-0 flex-1 items-center justify-center gap-2 rounded-lg px-3 py-2 text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:flex-none {selectedView ===
          'active'
            ? 'bg-card text-foreground shadow-sm'
            : 'text-muted-foreground hover:text-foreground'}"
        >
          <Radio class="h-4 w-4" />
          {m.incidents_active()}
          <span class="tnum text-xs text-muted-foreground"
            >{activeIncidents.length}</span
          >
        </button>
        <button
          type="button"
          aria-pressed={selectedView === "history"}
          onclick={() => (selectedView = "history")}
          class="inline-flex min-w-0 flex-1 items-center justify-center gap-2 rounded-lg px-3 py-2 text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:flex-none {selectedView ===
          'history'
            ? 'bg-card text-foreground shadow-sm'
            : 'text-muted-foreground hover:text-foreground'}"
        >
          <History class="h-4 w-4" />
          {m.incidents_history()}
          <span class="tnum text-xs text-muted-foreground"
            >{resolvedIncidents.length}</span
          >
        </button>
      </div>

      {#if statusPages.length > 0}
        <Select
          options={statusPageOptions}
          value={selectedStatusPageId}
          onValueChange={(v) => (selectedStatusPageId = v)}
          ariaLabel={m.incidents_select_page()}
          size="sm"
          class="min-w-48"
        />
      {/if}
    </div>

    <div id="incident-list">
      {#if visibleIncidents.length === 0}
        <EmptyState
          icon={selectedView === "active" ? Radio : History}
          title={selectedView === "active"
            ? m.incidents_active_empty_title()
            : m.incidents_history_empty_title()}
          description={selectedView === "active"
            ? m.incidents_active_empty_description()
            : m.incidents_history_empty_description()}
        />
      {:else}
        <div class="overflow-hidden rounded-xl border border-border bg-card">
          {#each visibleIncidents as incident, index (incident.id)}
            {@const sp = statusPageById.get(incident.status_page_id)}
            <article
              class="px-5 py-4 {index !== visibleIncidents.length - 1
                ? 'border-b border-border'
                : ''}"
            >
              <div class="flex items-start justify-between gap-4">
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <h2 class="font-medium tracking-tight">{incident.title}</h2>
                    <span
                      class="inline-flex rounded-full border px-2.5 py-0.5 text-xs font-medium {styleClass(
                        incident.style,
                      )}"
                    >
                      {incident.style}
                    </span>
                  </div>
                  <p class="mt-1 line-clamp-2 text-sm text-muted-foreground">
                    {incident.content || m.incidents_no_details()}
                  </p>
                  <p class="mt-2 text-xs text-muted-foreground">
                    {#if isUserAdmin}
                      <a
                        href="/status-pages/{incident.status_page_id}"
                        class="font-medium text-foreground hover:text-primary hover:underline"
                      >
                        {sp?.title ??
                          m.incidents_page_status_page_ref({
                            id: incident.status_page_id,
                          })}
                      </a>
                    {:else}
                      {sp?.title ??
                        m.incidents_page_status_page_ref({
                          id: incident.status_page_id,
                        })}
                    {/if}
                    <span class="mx-1">·</span>
                    {new Date(incident.created_at).toLocaleString()}
                  </p>
                </div>
                {#if selectedView === "history" && isUserAdmin}
                  <button
                    type="button"
                    disabled={deletingIds.has(incident.id)}
                    onclick={() => deleteResolvedIncident(incident)}
                    class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-danger/25 px-3 py-1.5 text-xs font-medium text-danger transition-colors hover:bg-danger/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-60"
                  >
                    <Trash2 class="h-3.5 w-3.5" />
                    {deletingIds.has(incident.id)
                      ? m.incidents_deleting()
                      : m.incidents_delete()}
                  </button>
                {/if}
              </div>
            </article>
          {/each}
        </div>
      {/if}
    </div>
  {/if}
</div>
