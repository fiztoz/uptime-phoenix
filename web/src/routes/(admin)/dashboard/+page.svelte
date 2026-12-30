<script lang="ts">
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import { untrack } from 'svelte';
	import { createKeyedPool } from '#lib/async-pool.js';
	import { realtime } from '#lib/stores/ws.svelte.js';
	import { heartbeatsApi, type Heartbeat } from '#lib/api/heartbeats.js';
	import type { MonitorWithGroup } from '#lib/api/monitors.js';
	import {
		monitorGroupsApi,
		monitorGroupsCatalog,
		indexGroupChildren,
		resolveGroupStatuses,
		monitorToRollupStatus,
		buildGroupOptions,
		sortMonitors,
		type MonitorGroupView,
	} from '#lib/api/monitorGroups.js';
	import { tagsApi, tagsCatalog, type Tag } from '#lib/api/tags.js';
	import { dashboardInsights, type InsightsRow } from '#lib/api/insights.js';
	import {
		conditionsApi,
		conditionDrivesDashboardAttention,
		conditionNeedsAttention,
		type MonitorCondition,
	} from '#lib/api/conditions.js';
	import {
		EMPTY_CRITERIA,
		collectTypes,
		criteriaFromParams,
		criteriaToSearchString,
		filterMonitors,
		groupPath,
		hasActiveFilters,
		isGroupBrowseCriteria,
		monitorTags,
		sortDashboardMonitors,
		summarizeGroup,
		type FilterCriteria,
		type MonitorStatus,
		type NormalizedTag,
	} from '#lib/monitor-filter.js';
	import {
		parseDashboardCardBody,
		readDashboardCardBody,
		writeDashboardCardBody,
		type DashboardCardBody,
	} from '#lib/dashboard-card.js';
	import MonitorCard from '#lib/components/MonitorCard.svelte';
	import DashboardWallboard from '#lib/components/DashboardWallboard.svelte';
	import GroupCard from '#lib/components/GroupCard.svelte';
	import DashboardFilters from '#lib/components/DashboardFilters.svelte';
	import StatusPill from '#lib/components/StatusPill.svelte';
	import ConditionChip from '#lib/components/ConditionChip.svelte';
	import EmptyState from '#lib/components/EmptyState.svelte';
	import Skeleton from '#lib/components/Skeleton.svelte';
	import {
		Activity,
		AlertTriangle,
		CheckCircle,
		Server,
		Gauge,
		ArrowRight,
		ChevronRight,
		ChevronDown,
		SearchX,
	} from '@lucide/svelte';
	import * as m from '#lib/paraglide/messages.js';

	// --- Monitor groups (folders) -----------------------------------------
	let groups = $state<MonitorGroupView[]>(monitorGroupsCatalog.peek() ?? []);
	let groupsLoading = $state(monitorGroupsCatalog.peek() === undefined);
	let groupsError = $state<string | null>(null);

	// Tag catalog (Settings-created tags). The filter must list every tag that
	// exists, not only tags already assigned to a monitor — otherwise a newly
	// created tag looks "missing" until something is tagged with it.
	let catalogTags = $state<Tag[]>(tagsCatalog.peek() ?? []);
	let reliabilityPreview = $state<InsightsRow[]>(dashboardInsights.peek() ?? []);
	let reliabilityPreviewLoading = $state(dashboardInsights.peek() === undefined);
	let conditionClock = $state(Date.now());
	let cardBody = $state<DashboardCardBody>(readDashboardCardBody());

	function setCardBody(next: DashboardCardBody) {
		cardBody = parseDashboardCardBody(next);
		writeDashboardCardBody(cardBody);
	}

	$effect(() => {
		const timer = setInterval(() => (conditionClock = Date.now()), 30_000);
		return () => clearInterval(timer);
	});

	async function loadGroups() {
		groupsLoading = monitorGroupsCatalog.peek() === undefined && groups.length === 0;
		groupsError = null;
		try {
			groups = await monitorGroupsApi.list();
		} catch (error: unknown) {
			groupsError = error && typeof error === 'object' && 'message' in error
				? String((error as { message: string }).message)
				: m.error_generic();
		} finally {
			groupsLoading = false;
		}
	}

	async function loadTags() {
		try {
			catalogTags = await tagsApi.list();
		} catch {
			// Retain the last catalog when a background refresh fails.
			// On a cold load the filter still works with an empty catalog.
		}
	}

	$effect(() => {
		untrack(() => {
			void loadGroups();
			void loadTags();
		});
	});

	async function loadReliabilityPreview() {
		reliabilityPreviewLoading = dashboardInsights.peek() === undefined && reliabilityPreview.length === 0;
		try {
			reliabilityPreview = await dashboardInsights.refresh();
		} catch {
			// Keep the last preview if background revalidation fails.
		} finally {
			reliabilityPreviewLoading = false;
		}
	}

	let reliabilityStarted = false;
	$effect(() => {
		if (!realtime.hasMonitorSnapshot) return;
		// Insights scans leading states across every monitor. Do not start it
		// while monitor.list is still hitting the heartbeat table.
		if (realtime.status === 'connecting') return;
		if (reliabilityStarted) return;
		reliabilityStarted = true;
		untrack(() => {
			void loadReliabilityPreview();
		});
	});

	async function loadConditions() {
		const startedAt = realtime.beginConditionSnapshot();
		try {
			realtime.applyConditionSnapshot(await conditionsApi.list(), startedAt);
		} catch {
			realtime.applyConditionSnapshot(null, startedAt);
		}
	}

	let conditionsStarted = false;
	$effect(() => {
		if (!realtime.hasMonitorSnapshot) return;
		if (realtime.status === 'connecting') return;
		if (conditionsStarted) return;
		conditionsStarted = true;
		// loadConditions reads conditionSeq then applyConditionSnapshot
		// increments it. Untrack so a successful snapshot cannot retrigger
		// this effect (that loop 429s the API).
		untrack(() => {
			void loadConditions();
		});
	});

	// Progressive loading: the page only waits for the monitor snapshot —
	// every stat, banner and card derives from it. Groups (folders) fill in
	// on their own: the browse view shows skeleton cards while they load, and
	// a failed groups fetch degrades to an inline retry instead of blanking
	// the whole dashboard.
	const pageLoading = $derived(!realtime.hasMonitorSnapshot);
	const pageError = $derived(
		!realtime.hasMonitorSnapshot ? realtime.lastError : null,
	);

	function retryPageLoad() {
		loadGroups();
		loadTags();
		reliabilityStarted = false;
		conditionsStarted = false;
		loadReliabilityPreview();
		loadConditions();
		if (!realtime.hasMonitorSnapshot) realtime.connect();
	}

	// --- Filters ----------------------------------------------------------
	// The URL query string is the source of truth for filters, so a filtered
	// view survives a refresh and can be shared. We mirror it into local state
	// so typing re-renders instantly rather than waiting on the navigation, and
	// push each change back into the URL with replaceState (no history spam).
	let criteria = $state<FilterCriteria>(criteriaFromParams(new URLSearchParams(page.url.search)));

	/**
	 * The query string we last pushed ourselves. Plain `let`, NOT $state — the
	 * sync effect below must not take a reactive dependency on it.
	 *
	 * goto() is async, so between a keystroke and the URL actually changing, our
	 * local `criteria` is ahead of `page.url`. Without this marker the effect
	 * would read that gap as an external navigation and clobber the keystroke.
	 * Comparing against what we pushed lets us ignore our own echo and react
	 * only to genuinely external URL changes (back/forward, a pasted link).
	 */
	let selfPushed = page.url.search;

	$effect(() => {
		const search = page.url.search;
		if (search === selfPushed) return; // our own replaceState echoing back
		selfPushed = search;
		criteria = criteriaFromParams(new URLSearchParams(search));
	});

	function applyCriteria(next: FilterCriteria) {
		criteria = next; // filter instantly; don't wait on the navigation
		const url = page.url;
		const search = criteriaToSearchString(new URLSearchParams(url.search), next);
		selfPushed = search;
		goto(`${url.pathname}${search}`, {
			replace: true,
			reset: false, // keep focus + scroll (Kit 2: keepFocus/noScroll)
		});
	}

	/** Clear filters without discarding the operator's current sort preference. */
	function clearFilters(overrides: Partial<FilterCriteria> = {}) {
		applyCriteria({
			...EMPTY_CRITERIA,
			sort: criteria.sort,
			statusOrder: [...criteria.statusOrder],
			...overrides,
		});
	}

	/** Drill into a group card: filter to that group rather than route away. */
	function drillIntoGroup(groupId: number) {
		clearFilters({ group: groupId });
	}

	// --- Monitors ---------------------------------------------------------
	// The backend embeds `tags` on every monitor payload (REST MonitorView.Tags +
	// the WS wire). Filtering still uses those assignments; the dropdown options
	// come from the tag catalog so created-but-unassigned tags are selectable.
	let allMonitors = $derived(realtime.monitors as MonitorWithGroup[]);

	let filteredMonitors = $derived.by(() => {
		void realtime.heartbeatSeq; // re-filter/re-sort when status or response time changes
		const base = sortMonitors(filterMonitors(allMonitors, criteria, groups));
		return sortDashboardMonitors(
			base,
			criteria.sort,
			criteria.statusOrder,
			(mon) => realtime.heartbeats.get(mon.id)?.ping,
		);
	});

	let filterActive = $derived(hasActiveFilters(criteria));
	let tagOptions = $derived.by((): NormalizedTag[] => {
		return [...catalogTags]
			.map((t) => ({ id: t.id, name: t.name, color: t.color ?? '', value: '' }))
			.sort((a, b) => a.name.localeCompare(b.name));
	});
	let typeOptions = $derived(collectTypes(allMonitors));

	/** Per-status counts across ALL monitors (not filtered) for the multi-select dots. */
	let statusCounts = $derived.by(() => {
		const counts: Record<MonitorStatus, number> = {
			up: 0, down: 0, pending: 0, unknown: 0, maintenance: 0, paused: 0,
		};
		for (const m of allMonitors) {
			if (m.status in counts) counts[m.status]++;
		}
		return counts;
	});

	/** Per-tag counts across ALL monitors for the multi-select badges. */
	let tagCounts = $derived.by(() => {
		const counts: Record<string, number> = {};
		for (const m of allMonitors) {
			for (const t of monitorTags(m)) {
				counts[t.name] = (counts[t.name] ?? 0) + 1;
			}
		}
		return counts;
	});
	let groupOptions = $derived(buildGroupOptions(groups));
	let activeGroupPath = $derived(
		typeof criteria.group === 'number' ? groupPath(groups, criteria.group) : []
	);
	// A group-only selection is navigation, not a flattening filter: keep the
	// folder hierarchy visible. Explicit search/facet/sort operations still
	// produce the existing flat result grid. While groups load, preserve the
	// browse branch so a deep link shows folder skeletons instead of no matches.
	let groupBrowseView = $derived(
		isGroupBrowseCriteria(criteria) && (groupsLoading || activeGroupPath.length > 0),
	);
	let flatMonitorView = $derived(
		!groupBrowseView && (filterActive || criteria.sort !== 'default'),
	);

	/**
	 * Live-recomputed group statuses, ported from internal/core/domain/monitor_group.go
	 * (see $lib/api/monitorGroups.ts). The server's initial `status` is only
	 * trustworthy for first paint — recompute on every heartbeat instead.
	 */
	let groupStatusMap = $derived.by(() => {
		void realtime.heartbeatSeq;
		const hbMap = realtime.heartbeats;
		const withStatus = allMonitors.map((mon) => ({
			id: mon.id,
			group_id: mon.group_id ?? null,
			status: monitorToRollupStatus(
				mon.status,
				hbMap.get(mon.id)?.overall_status ?? hbMap.get(mon.id)?.status,
			),
		}));
		return resolveGroupStatuses(groups, withStatus);
	});

	// Hierarchical browse buckets. At the dashboard root these are top-level
	// groups and ungrouped monitors. Inside a selected group they are that
	// group's immediate subgroups and directly assigned monitors; recursive
	// totals/statuses remain visible on each subgroup card.
	let groupIndex = $derived(indexGroupChildren(groups, allMonitors));
	let browseParentId = $derived(
		groupBrowseView && typeof criteria.group === 'number' ? criteria.group : null,
	);
	let browseGroups = $derived(groupIndex.subgroupsByParent.get(browseParentId) ?? []);
	let browseMonitors = $derived(groupIndex.monitorsByGroup.get(browseParentId) ?? []);

	// --- Stats ------------------------------------------------------------
	// The tiles, the health banner and "Needs attention" all describe the
	// FILTERED set: while a filter is on, the header is the summary OF THAT
	// VIEW (e.g. drilling into a group shows that group's health). With no
	// filters active the filtered set IS every monitor, so this is a no-op.
	let scopedMonitors = $derived(filteredMonitors);
	let conditionRows = $derived.by(() => {
		void realtime.conditionSeq;
		return [...realtime.conditions.values()];
	});
	let conditionsByMonitor = $derived.by(() => {
		const byMonitor = new Map<number, MonitorCondition[]>();
		for (const condition of conditionRows) {
			const rows = byMonitor.get(condition.monitor_id) ?? [];
			rows.push(condition);
			byMonitor.set(condition.monitor_id, rows);
		}
		return byMonitor;
	});
	let conditionAttentionMonitorIDs = $derived.by(() => {
		const ids = new Set<number>();
		const monitorsByID = new Map(scopedMonitors.map((monitor) => [monitor.id, monitor]));
		for (const condition of conditionRows) {
			if (
				conditionDrivesDashboardAttention(
					condition,
					monitorsByID.get(condition.monitor_id),
					conditionClock,
				)
			) {
				ids.add(condition.monitor_id);
			}
		}
		return ids;
	});

	let totalMonitors = $derived(scopedMonitors.length);
	let upCount = $derived(scopedMonitors.filter((mon) => mon.status === 'up').length);
	let downCount = $derived(scopedMonitors.filter((mon) => mon.status === 'down').length);
	let unknownCount = $derived(scopedMonitors.filter((mon) => mon.status === 'unknown').length);
	let attention = $derived(
		scopedMonitors.filter(
			(mon) =>
				mon.status === 'down' ||
				mon.status === 'pending' ||
				conditionAttentionMonitorIDs.has(mon.id),
		),
	);
	let attentionExpanded = $state(true);

	// Average response time across the scoped monitors that currently report a ping.
	let avgPing = $derived.by(() => {
		void realtime.heartbeatSeq;
		const hbMap = realtime.heartbeats;
		const pings: number[] = [];
		for (const mon of scopedMonitors) {
			const hb = hbMap.get(mon.id);
			if (hb && hb.ping > 0) pings.push(hb.ping);
		}
		if (pings.length === 0) return null;
		return Math.round(pings.reduce((a, b) => a + b, 0) / pings.length);
	});

	let uptimePct = $derived(totalMonitors === 0 ? null : (upCount / totalMonitors) * 100);

	// --- Heartbeat history (sparklines) -----------------------------------
	// Fetch only when a card is near the viewport. Prefetching every monitor
	// the instant the snapshot arrived used to open tens of GETs and stall
	// first paint (the handler used to SELECT the whole `hours` window).
	const SPARKLINE_HISTORY_HOURS = 6;
	const SPARKLINE_HISTORY_LIMIT = 60;
	const SPARKLINE_FETCH_CONCURRENCY = 3;

	let heartbeatHistory = $state<Map<number, Heartbeat[]>>(new Map());
	const sparklinePool = createKeyedPool<number>({
		concurrency: SPARKLINE_FETCH_CONCURRENCY,
		run: async (monitorId) => {
			const hbs = await heartbeatsApi.listOptions(monitorId, {
				hours: SPARKLINE_HISTORY_HOURS,
				limit: SPARKLINE_HISTORY_LIMIT,
				order: 'asc',
			});
			const liveRows = heartbeatHistory.get(monitorId) ?? [];
			const merged = [...hbs, ...liveRows]
				.sort((a, b) => new Date(a.time).getTime() - new Date(b.time).getTime())
				.slice(-SPARKLINE_HISTORY_LIMIT);
			heartbeatHistory.set(monitorId, merged);
			heartbeatHistory = new Map(heartbeatHistory);
		},
	});

	function requestSparkline(monitorId: number) {
		if (!realtime.hasMonitorSnapshot) return;
		if (realtime.status === 'connecting') return;
		sparklinePool.enqueue([monitorId]);
	}

	$effect(() => {
		return () => sparklinePool.clear();
	});

	// Append the heartbeat that just arrived — do not rescan every monitor.
	$effect(() => {
		const live = realtime.lastHeartbeat;
		if (!live) return;
		const rows = heartbeatHistory.get(live.monitor_id) ?? [];
		const last = rows[rows.length - 1];
		if (last?.time === live.time) return;
		const entry: Heartbeat = {
			id: -Date.now(),
			monitor_id: live.monitor_id,
			status: live.status,
			ping: live.ping,
			message: live.msg ?? '',
			time: live.time,
			important: false,
		};
		heartbeatHistory.set(live.monitor_id, [...rows, entry].slice(-SPARKLINE_HISTORY_LIMIT));
		heartbeatHistory = new Map(heartbeatHistory);
	});

	const tiles = $derived([
		{
			label: m.dashboard_total_monitors(),
			value: String(totalMonitors),
			icon: Server,
			tone: 'default' as const,
			hint: filterActive ? m.dashboard_hint_in_view() : m.dashboard_hint_all_checks(),
		},
		{
			label: m.dashboard_up(),
			value: String(upCount),
			icon: CheckCircle,
			tone: 'success' as const,
			hint: totalMonitors > 0 ? m.dashboard_hint_healthy_pct({ pct: Math.round((upCount / totalMonitors) * 100) }) : '—',
		},
		{
			label: m.dashboard_down(),
			value: String(downCount),
			icon: AlertTriangle,
			tone: downCount > 0 ? ('danger' as const) : ('default' as const),
			hint: downCount > 0 ? m.dashboard_hint_needs_attention() : m.dashboard_hint_no_incidents(),
		},
		{
			label: m.dashboard_avg_response(),
			value: avgPing === null ? '—' : `${avgPing} ms`,
			icon: Gauge,
			tone: 'primary' as const,
			hint: uptimePct === null ? '—' : m.dashboard_hint_uptime_pct({ pct: uptimePct.toFixed(2) }),
		},
	]);

	const toneRing: Record<string, string> = {
		default: 'text-muted-foreground',
		success: 'text-success',
		danger: 'text-danger',
		primary: 'text-primary',
	};
	function previewPercent(value: number | null): string {
		return value === null ? '—' : `${value.toFixed(2)}%`;
	}

	function previewDuration(seconds: number): string {
		if (seconds < 60) return `${Math.round(seconds)}s`;
		const minutes = Math.round(seconds / 60);
		if (minutes < 60) return `${minutes}m`;
		const hours = Math.floor(minutes / 60);
		return `${hours}h`;
	}

	const toneValue: Record<string, string> = {
		default: 'text-foreground',
		success: 'text-success',
		danger: 'text-danger',
		primary: 'text-foreground',
	};
</script>

<svelte:head>
	<title>{m.app_name()} · {m.dashboard_title()}</title>
</svelte:head>

{#snippet retryPageAction()}
	<button type="button" onclick={retryPageLoad} class="inline-flex items-center rounded-lg border border-border px-4 py-2 text-sm font-medium transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">{m.monitor_group_form_retry()}</button>
{/snippet}

{#if pageLoading}
	<div class="space-y-6" role="status">
		<span class="sr-only">{m.loading()}</span>
		<div class="grid grid-cols-2 gap-4 lg:grid-cols-4">
			{#each Array(4) as _}
				<div class="rounded-xl border border-border bg-card p-5"><Skeleton class="h-3 w-24" /><Skeleton class="mt-4 h-8 w-16" /><Skeleton class="mt-2 h-3 w-28" /></div>
			{/each}
		</div>
		<div class="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
			{#each Array(3) as _}<div class="rounded-xl border border-border bg-card p-5"><Skeleton class="h-5 w-40" /><Skeleton class="mt-4 h-3 w-full" /><Skeleton class="mt-3 h-10 w-full" /></div>{/each}
		</div>
	</div>
{:else if pageError}
	<EmptyState icon={AlertTriangle} title={m.error_generic()} description={pageError} action={retryPageAction} />
{:else}
<div class="space-y-8">
	<h1 class="sr-only">{m.nav_dashboard()}</h1>
	<!-- Health summary banner -->
	{#if totalMonitors > 0}
		<div
			class="flex items-center gap-3 rounded-xl border p-4
			{downCount > 0
				? 'border-danger/20 bg-danger/[0.06]'
				: conditionAttentionMonitorIDs.size > 0
					? 'border-warning/20 bg-warning/[0.06]'
					: unknownCount > 0
						? 'border-border bg-muted/40'
						: 'border-success/20 bg-success/[0.06]'}"
		>
			{#if downCount > 0}
				<span class="grid h-9 w-9 place-items-center rounded-lg bg-danger/15 text-danger">
					<AlertTriangle class="h-5 w-5" />
				</span>
				<div class="min-w-0">
					<p class="font-medium">
						{downCount}
						{downCount === 1 ? m.dashboard_banner_monitor_needs_attention() : m.dashboard_banner_monitors_need_attention()}
					</p>
					<p class="text-sm text-muted-foreground">{m.dashboard_banner_investigate()}</p>
				</div>
			{:else if conditionAttentionMonitorIDs.size > 0}
				<span class="grid h-9 w-9 place-items-center rounded-lg bg-warning/15 text-warning">
					<AlertTriangle class="h-5 w-5" />
				</span>
				<div class="min-w-0">
					<p class="font-medium">
						{m.dashboard_capacity_attention({ count: conditionAttentionMonitorIDs.size })}
					</p>
					<p class="text-sm text-warning/80">{m.dashboard_capacity_attention_help()}</p>
				</div>
			{:else if unknownCount > 0}
				<span class="grid h-9 w-9 place-items-center rounded-lg bg-muted text-muted-foreground">
					<AlertTriangle class="h-5 w-5" />
				</span>
				<div class="min-w-0">
					<p class="font-medium">{m.layout_unknown_count({ count: unknownCount })}</p>
					<p class="text-sm text-muted-foreground">{m.dashboard_banner_unknown()}</p>
				</div>
			{:else}
				<span class="grid h-9 w-9 place-items-center rounded-lg bg-success/15 text-success">
					<CheckCircle class="h-5 w-5" />
				</span>
				<div class="min-w-0">
					<p class="font-medium">{m.layout_all_systems_operational()}</p>
					<p class="text-sm text-muted-foreground">
						{filterActive
							? m.dashboard_banner_healthy_view()
							: m.dashboard_banner_healthy_all()}
					</p>
				</div>
			{/if}
		</div>
	{/if}

	<!-- Stat tiles -->
	<div class="grid grid-cols-2 gap-4 lg:grid-cols-4">
		{#each tiles as t (t.label)}
			<div
				class="group relative overflow-hidden rounded-xl border border-border bg-card p-5 transition-colors hover:border-border/80"
			>
				<div class="flex items-center justify-between">
					<span class="eyebrow">{t.label}</span>
					<t.icon class="h-4 w-4 {toneRing[t.tone]}" />
				</div>
				<p class="mt-3 text-3xl font-semibold tracking-tight tnum {toneValue[t.tone]}">{t.value}</p>
				<p class="mt-1 text-xs text-muted-foreground">{t.hint}</p>
				{#if t.tone === 'primary'}
					<div
						class="pointer-events-none absolute -right-6 -top-6 h-20 w-20 rounded-full bg-primary/10 blur-2xl"
					></div>
				{/if}
			</div>
		{/each}
	</div>

	<!-- Needs attention -->
	{#if attention.length > 0}
		<section class="space-y-3">
			<h2>
				<button
					type="button"
					onclick={() => (attentionExpanded = !attentionExpanded)}
					class="flex min-h-8 w-full items-center gap-2 rounded-lg text-left text-sm font-semibold text-muted-foreground transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
					aria-expanded={attentionExpanded}
					aria-controls="needs-attention-list"
				>
					<span class="flex-1">{m.dashboard_needs_attention_heading()}</span>
					<span class="tnum text-xs font-medium text-faint">{attention.length}</span>
					{#if attentionExpanded}
						<ChevronDown class="h-4 w-4 shrink-0" />
					{:else}
						<ChevronRight class="h-4 w-4 shrink-0" />
					{/if}
				</button>
			</h2>
			<div
				id="needs-attention-list"
				hidden={!attentionExpanded}
				class="overflow-hidden rounded-xl border border-border bg-card"
			>
				{#each attention as mon (mon.id)}
					<a
						href="/monitors/{mon.id}"
						class="flex flex-col gap-2 border-b border-border px-4 py-3 transition-colors last:border-0 hover:bg-accent/50 sm:flex-row sm:items-center sm:gap-3"
					>
						<div class="flex min-w-0 flex-1 items-center gap-2.5">
							<Activity class="h-4 w-4 shrink-0 text-muted-foreground" />
							<span class="min-w-0 flex-1 truncate font-medium">{mon.name}</span>
							<span class="hidden truncate font-mono text-xs text-muted-foreground md:block"
								>{mon.target}</span
							>
						</div>
						<div class="flex flex-wrap items-center gap-2 pl-6 sm:shrink-0 sm:pl-0">
							<StatusPill status={mon.status} />
							{#each (conditionsByMonitor.get(mon.id) ?? []).filter(
								(condition) => conditionNeedsAttention(condition, conditionClock),
							) as condition (`${condition.monitor_id}:${condition.kind}`)}
								<ConditionChip {condition} now={conditionClock} compact />
							{/each}
						</div>
					</a>
				{/each}
			</div>
		</section>
	{/if}

	{#if reliabilityPreviewLoading || reliabilityPreview.length > 0}
		<section class="space-y-3">
			<div class="flex items-center justify-between gap-3">
				<div class="flex flex-wrap items-baseline gap-2">
					<h2 class="text-sm font-semibold text-muted-foreground">{m.dashboard_reliability_preview_heading()}</h2>
					<span class="text-xs text-faint">{m.dashboard_insights_scope_note()}</span>
				</div>
				<a href="/insights" class="text-sm text-muted-foreground transition-colors hover:text-foreground">{m.dashboard_reliability_view_all()}</a>
			</div>
			{#if reliabilityPreviewLoading}
				<div class="rounded-xl border border-border bg-card px-4 py-3">
					<Skeleton class="h-4 w-48" />
					<Skeleton class="mt-3 h-3 w-72" />
				</div>
			{:else}
				<div class="overflow-hidden rounded-xl border border-border bg-card">
					{#each reliabilityPreview as row (row.monitor_id)}
						<a href="/monitors/{row.monitor_id}" class="flex items-center gap-3 border-b border-border px-4 py-3 transition-colors last:border-0 hover:bg-accent/50">
							<Gauge class="h-4 w-4 shrink-0 text-danger" />
							<span class="min-w-0 flex-1 truncate font-medium">{row.monitor_name}</span>
							<span class="tnum text-xs text-danger">{previewPercent(row.availability_percent)}</span>
							<span class="hidden tnum text-xs text-muted-foreground sm:inline">{previewDuration(row.downtime_seconds)}</span>
						</a>
					{/each}
				</div>
			{/if}
		</section>
	{/if}

	<!-- Monitors -->
	<section class="space-y-4">
		<div class="flex items-center justify-between gap-3">
			<h2 class="text-lg font-semibold tracking-tight">{m.nav_monitors()}</h2>
			<div class="flex items-center gap-2">
				<DashboardWallboard
					monitors={filteredMonitors}
					allMonitorCount={allMonitors.length}
					heartbeats={realtime.heartbeats}
					{heartbeatHistory}
					{conditionsByMonitor}
					conditionNow={conditionClock}
					{cardBody}
					connected={realtime.isConnected}
					{avgPing}
					{uptimePct}
					filtered={filterActive}
					respectOrder={criteria.sort !== 'default'}
					onNeedHistory={requestSparkline}
				/>
				<a
					href="/monitors"
					class="hidden items-center gap-1 text-sm text-muted-foreground transition-colors hover:text-foreground sm:inline-flex"
				>
					{m.dashboard_view_all()} <ArrowRight class="h-3.5 w-3.5" />
				</a>
			</div>
		</div>

		<DashboardFilters
			{criteria}
			{groupOptions}
			{tagOptions}
			{typeOptions}
			{statusCounts}
			{tagCounts}
			{cardBody}
			onCardBodyChange={setCardBody}
			shown={filteredMonitors.length}
			total={allMonitors.length}
			onchange={applyCriteria}
		/>

		<!-- Drill-in breadcrumb: the way back out of a group. -->
		{#if activeGroupPath.length > 0}
			<nav class="flex flex-wrap items-center gap-1 text-sm" aria-label={m.dashboard_breadcrumb_aria()}>
				<button
					type="button"
					onclick={() => clearFilters()}
					class="text-muted-foreground transition-colors hover:text-foreground"
				>
					{m.dashboard_breadcrumb_all_monitors()}
				</button>
				{#each activeGroupPath as g, i (g.id)}
					<ChevronRight class="h-3.5 w-3.5 shrink-0 text-faint" />
					{#if i === activeGroupPath.length - 1}
						<span class="font-medium">{g.name}</span>
					{:else}
						<button
							type="button"
							onclick={() => drillIntoGroup(g.id)}
							class="text-muted-foreground transition-colors hover:text-foreground"
						>
							{g.name}
						</button>
					{/if}
				{/each}
			</nav>
		{/if}

		{#if allMonitors.length === 0}
			<div class="rounded-xl border border-dashed border-border p-12 text-center">
				<div
					class="mx-auto mb-3 grid h-11 w-11 place-items-center rounded-xl bg-muted/50 text-muted-foreground"
				>
					<Server class="h-5 w-5" />
				</div>
				<p class="text-sm text-muted-foreground">{m.monitors_empty()}</p>
			</div>
		{:else if flatMonitorView}
			<!-- Filtering or explicit sorting is a global monitor operation, so use a
			     flat grid rather than mixing monitor cards with folder cards. -->
			{#if groupsLoading && typeof criteria.group === 'number'}
				<!-- Deep-linked into a group (?group=N) while the group tree is still
				     loading: the filter cannot resolve the subtree yet, so show
				     skeletons instead of a misleading "no matches" flash. -->
				<div class="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
					{#each Array(3) as _}
						<div class="rounded-xl border border-border bg-card p-5"><Skeleton class="h-5 w-40" /><Skeleton class="mt-4 h-3 w-full" /><Skeleton class="mt-3 h-10 w-full" /></div>
					{/each}
				</div>
			{:else if filteredMonitors.length === 0}
				<div class="rounded-xl border border-dashed border-border p-12 text-center">
					<div
						class="mx-auto mb-3 grid h-11 w-11 place-items-center rounded-xl bg-muted/50 text-muted-foreground"
					>
						<SearchX class="h-5 w-5" />
					</div>
					<p class="text-sm text-muted-foreground">{m.dashboard_no_matches()}</p>
					<button
						type="button"
						onclick={() => clearFilters()}
						class="mt-3 inline-flex items-center gap-1 rounded-lg border border-border px-3 py-1.5 text-xs text-muted-foreground transition-colors hover:bg-accent/50 hover:text-foreground"
					>
						{m.dashboard_filters_clear()}
					</button>
				</div>
			{:else}
				<div class="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
					{#each filteredMonitors as mon (mon.id)}
						<MonitorCard
							monitor={mon}
							heartbeat={realtime.heartbeats.get(mon.id)}
							heartbeatHistory={heartbeatHistory.get(mon.id) ?? []}
							conditions={conditionsByMonitor.get(mon.id) ?? []}
							conditionNow={conditionClock}
							{cardBody}
							onNeedHistory={() => requestSparkline(mon.id)}
						/>
					{/each}
				</div>
			{/if}
		{:else}
			<!-- Hierarchical browse view: show only the current level. Subgroup cards
			     carry recursive totals/status, while monitor cards are direct children. -->
			<div class="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
				{#if groupsLoading}
					<!-- Folder cards arrive with the groups fetch; skeleton placeholders
					     hold their place so the rest of the dashboard paints immediately. -->
					{#each Array(3) as _}
						<div class="rounded-xl border border-border bg-card p-5"><Skeleton class="h-5 w-40" /><Skeleton class="mt-4 h-3 w-full" /><Skeleton class="mt-3 h-10 w-full" /></div>
					{/each}
				{:else if groupsError}
					<div class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-danger/25 bg-danger/5 px-4 py-3 md:col-span-2 xl:col-span-3">
						<span class="flex items-center gap-2 text-sm text-danger"><AlertTriangle class="h-4 w-4 shrink-0" />{groupsError}</span>
						<button type="button" onclick={() => loadGroups()} class="inline-flex items-center rounded-lg border border-border px-3 py-1.5 text-xs font-medium transition-colors hover:bg-accent">{m.monitor_group_form_retry()}</button>
					</div>
				{/if}
				{#each browseGroups as g (g.id)}
					<GroupCard
						group={g}
						summary={summarizeGroup(groups, allMonitors, g.id)}
						status={groupStatusMap.get(g.id) ?? null}
						ondrill={() => drillIntoGroup(g.id)}
					/>
				{/each}
				{#each browseMonitors as mon (mon.id)}
					<MonitorCard
						monitor={mon}
						heartbeat={realtime.heartbeats.get(mon.id)}
						heartbeatHistory={heartbeatHistory.get(mon.id) ?? []}
						conditions={conditionsByMonitor.get(mon.id) ?? []}
						conditionNow={conditionClock}
						{cardBody}
						onNeedHistory={() => requestSparkline(mon.id)}
					/>
				{/each}
			</div>
		{/if}
	</section>
</div>
{/if}
