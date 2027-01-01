<script lang="ts">
	import { realtime } from '#lib/stores/ws.svelte.js';
	import { auth } from '#lib/stores/auth.svelte.js';
	import { themeStore } from '#lib/stores/theme.svelte.js';
	import { page } from '$app/state';
	import { afterNavigate, goto } from '$app/navigation';
	import { onDestroy, onMount } from 'svelte';
	import type { Component, Snippet } from 'svelte';
	import { updateFaviconBadge } from '#lib/utils/favicon-badge.js';
	import { healthApi } from '#lib/api/health.js';
	import { untilAnswered } from '#lib/session-check.js';
	import { extensionsApi, type Extension } from '#lib/api/extensions.js';
	import BrandMark from '#lib/components/BrandMark.svelte';
	import Wordmark from '#lib/components/Wordmark.svelte';
	import * as m from '#lib/paraglide/messages.js';

	let { children }: { children: Snippet } = $props();
	import {
		LayoutDashboard,
		BarChart3,
		Activity,
		Settings,
		Megaphone,
		BellRing,
		ListOrdered,
		Globe,
		CalendarClock,
		Bell,
		ChevronLeft,
		ChevronRight,
		Sun,
		Moon,
		Menu,
		X,
		LogOut,
		Archive,
		Puzzle,
		User,
	} from '@lucide/svelte';

	let sidebarCollapsed = $state(false);
	let mobileOpen = $state(false);
	let authChecked = $state(false);
	/** The hub does not answer the session check, for example while it restarts. */
	let serverUnreachable = $state(false);
	let left = false;
	onDestroy(() => (left = true));
	let mainEl = $state<HTMLElement | null>(null);

	afterNavigate(({ from, to }) => {
		// Filters, chart ranges and regions only change the query: keep the place.
		if (from?.url.pathname === to?.url.pathname) return;
		if (!to?.url.hash && mainEl) {
			mainEl.scrollTop = 0;
		}
	});
	// Server build version for the sidebar footer. Fetched once; stays null
	// (and the footer line stays hidden) when the backend omits `version` or
	// the fetch fails.
	let serverVersion = $state<string | null>(null);
	let extensions = $state<Extension[]>([]);
	let failedExtensionIcons = $state<Record<string, true>>({});

	onMount(async () => {
		themeStore.apply();
		// Start the realtime pipeline in PARALLEL with /api/auth/me. connect()
		// first obtains the scoped WebSocket cookie with the JWT already in
		// localStorage, so the monitor snapshot does not wait behind the profile
		// request. It is a no-op without a token; rejected sessions are cleared
		// and redirected to /login, matching the authChecked gate below.
		if (localStorage.getItem('phoenix_jwt')) {
			realtime.connect();
		}
		const answered = await untilAnswered(auth.loadUser, {
			cancelled: () => left,
			onWait: () => (serverUnreachable = true),
		});
		if (!answered) return;
		// The live connection waits longer after every failed try. Don't wait with it.
		if (serverUnreachable) realtime.connect();
		authChecked = true;
		if (!auth.isAuthenticated) {
			goto('/login', { replace: true });
			return;
		}
		healthApi
			.live()
			.then((live) => {
				serverVersion = live.version?.trim() || null;
			})
			.catch(() => {
				serverVersion = null;
			});
		if (auth.user) {
			extensionsApi
				.list()
				.then((list) => {
					extensions = list;
				})
				.catch(() => {
					extensions = [];
				});
		} else {
			extensions = [];
		}
	});

	$effect(() => {
		if (authChecked && !auth.isAuthenticated) {
			goto('/login', { replace: true });
		}
	});

	// Update favicon badge when monitors change.
	$effect(() => {
		const monitors = realtime.monitors;
		if (typeof document !== 'undefined' && monitors.length > 0) {
			updateFaviconBadge(monitors);
		}
	});

	type NavSectionKey =
		| 'monitoring'
		| 'alerting'
		| 'operations'
		| 'public_status'
		| 'system'
		| 'extensions';

	type NavItem = {
		href: string;
		label: () => string;
		icon: Component;
		section: NavSectionKey;
		gate?: 'admin' | 'notifications' | 'maintenance';
		iconSrc?: string;
	};

	const sectionOrder: { key: NavSectionKey; label: () => string }[] = [
		{ key: 'monitoring', label: () => m.layout_section_monitoring() },
		{ key: 'alerting', label: () => m.layout_section_alerting() },
		{ key: 'operations', label: () => m.layout_section_operations() },
		{ key: 'public_status', label: () => m.layout_section_public_status() },
		{ key: 'system', label: () => m.layout_section_system() },
		{ key: 'extensions', label: () => m.layout_section_extensions() },
	];

	const allNavItems: NavItem[] = [
		{ href: '/dashboard', label: () => m.nav_dashboard(), icon: LayoutDashboard, section: 'monitoring' },
		{ href: '/monitors', label: () => m.nav_monitors(), icon: Activity, section: 'monitoring' },
		{ href: '/insights', label: () => m.nav_insights(), icon: BarChart3, section: 'monitoring' },
		{ href: '/alerts', label: () => m.nav_alerts(), icon: BellRing, section: 'alerting' },
		{ href: '/notifications', label: () => m.nav_notifications(), icon: Bell, section: 'alerting', gate: 'notifications' as const },
		{ href: '/escalation-policies', label: () => m.nav_escalation(), icon: ListOrdered, section: 'alerting', gate: 'notifications' as const },
		{ href: '/maintenance', label: () => m.nav_maintenance(), icon: CalendarClock, section: 'operations', gate: 'maintenance' as const },
		{ href: '/probes', label: () => m.probes_title(), icon: Globe, section: 'operations', gate: 'admin' as const },
		{ href: '/backup', label: () => m.nav_backup(), icon: Archive, section: 'operations', gate: 'admin' as const },
		{ href: '/status-pages', label: () => m.nav_status_pages(), icon: Globe, section: 'public_status', gate: 'admin' as const },
		{ href: '/incidents', label: () => m.nav_incidents(), icon: Megaphone, section: 'public_status' },
		{ href: '/settings', label: () => m.nav_settings(), icon: Settings, section: 'system' },
	];

	let isUserAdmin = $derived(auth.user?.is_admin ?? false);
	let canManageNotifications = $derived(isUserAdmin || (auth.user?.can_manage_notifications ?? false));
	let canManageMaintenance = $derived(isUserAdmin || (auth.user?.can_manage_maintenance ?? false));

	const navItems = $derived([
		...allNavItems.filter((item) => {
			if (!item.gate) return true;
			if (item.gate === 'admin') return isUserAdmin;
			if (item.gate === 'notifications') return canManageNotifications;
			if (item.gate === 'maintenance') return canManageMaintenance;
			return true;
		}),
		...extensions.map((ext) => ({
			href: `/extensions/${ext.id}`,
			label: () => ext.title,
			icon: Puzzle,
			section: 'extensions' as const,
			iconSrc: ext.icon,
		})),
	]);

	const navSections = $derived(
		sectionOrder
			.map((sec) => ({
				...sec,
				items: navItems.filter((item) => item.section === sec.key),
			}))
			.filter((sec) => sec.items.length > 0),
	);

	// Longest href prefix wins so /extensions/foo-bar does not light up /extensions/foo.
	function longestNavMatch<T extends { href: string }>(pathname: string, items: T[]): T | undefined {
		let best: T | undefined;
		for (const item of items) {
			if (pathname === item.href || pathname.startsWith(`${item.href}/`)) {
				if (!best || item.href.length > best.href.length) best = item;
			}
		}
		return best;
	}

	// Active nav + current page title.
	let matchedNav = $derived(longestNavMatch(page.url.pathname, navItems));
	let activeItem = $derived(matchedNav ?? navItems[0]);
	let isExtensionRoute = $derived(page.url.pathname.startsWith('/extensions/'));

	// Global health summary for the top bar.
	let monitors = $derived(realtime.monitors);
	let downCount = $derived(monitors.filter((mo) => mo.status === 'down').length);
	// No recent result from a region is not "operational".
	let unknownCount = $derived(monitors.filter((mo) => mo.status === 'unknown').length);
	let overall = $derived(
		!realtime.hasMonitorSnapshot
			? 'loading'
			: monitors.length === 0
				? 'empty'
				: downCount > 0
					? 'down'
					: !realtime.hasLiveStatus
						? 'loading'
						: unknownCount > 0
							? 'unknown'
							: 'up',
	);

	let themeToggleLabel = $derived(
		themeStore.theme === 'dark' ? m.nav_light_mode() : m.nav_dark_mode(),
	);
	let collapseToggleLabel = $derived(
		sidebarCollapsed ? m.nav_expand() : m.nav_collapse_sidebar(),
	);
	let globalHealthHref = $derived(
		overall === 'down' ? '/dashboard?statuses=down' : '/dashboard',
	);
</script>

<svelte:window
	onkeydown={(event) => {
		if (event.key === 'Escape' && mobileOpen) {
			mobileOpen = false;
		}
	}}
/>

{#if !authChecked}
	<div class="flex h-dvh items-center justify-center bg-background">
		<div class="flex items-center gap-3 px-4 text-sm text-muted-foreground" role="status">
			<BrandMark size={32} />
			<span class="animate-pulse-dot">{serverUnreachable ? m.layout_server_unreachable() : m.loading()}</span>
		</div>
	</div>
{:else}
	<div class="app-glow relative flex h-dvh overflow-hidden">
		<a
			href="#main-content"
			class="sr-only focus:not-sr-only focus:fixed focus:top-3 focus:left-3 focus:z-[60] focus:rounded-lg focus:bg-primary focus:px-3 focus:py-2 focus:text-sm focus:font-medium focus:text-primary-foreground"
		>
			{m.layout_skip_to_main()}
		</a>

		<!-- Mobile overlay -->
		{#if mobileOpen}
			<div
				role="presentation"
				class="fixed inset-0 z-30 bg-black/60 backdrop-blur-sm md:hidden"
				onclick={() => (mobileOpen = false)}
			></div>
		{/if}

		<!-- Mobile hamburger (hidden while drawer is open so it never overlaps the mascot) -->
		{#if !mobileOpen}
			<button
				type="button"
				onclick={() => (mobileOpen = true)}
				class="fixed top-3 left-3 z-50 grid h-10 w-10 place-items-center rounded-lg border border-border bg-surface/80 text-foreground shadow-lg backdrop-blur md:hidden"
				aria-label={m.layout_toggle_menu()}
				aria-expanded={mobileOpen}
			>
				<Menu class="h-5 w-5" />
			</button>
		{/if}

		<!-- Sidebar -->
		<aside
			role={mobileOpen ? 'dialog' : undefined}
			aria-modal={mobileOpen ? 'true' : undefined}
			aria-label={mobileOpen ? m.layout_toggle_menu() : undefined}
			class="fixed inset-y-0 left-0 z-40 flex flex-col border-r border-border bg-sidebar transition-[width,transform] duration-200 md:static md:z-10
			{mobileOpen ? 'translate-x-0' : '-translate-x-full md:translate-x-0'}
			{sidebarCollapsed ? 'w-[4.5rem]' : 'w-64'}"
		>
			<!-- Brand lockup -->
			<div class="flex h-16 items-center gap-3 border-b border-border px-4">
				<div
					class="grid h-11 w-11 shrink-0 place-items-center rounded-xl border border-border bg-elevated shadow-lg shadow-primary/20"
				>
					<BrandMark size={28} />
				</div>
				{#if !sidebarCollapsed}
					<div class="min-w-0 flex-1 leading-tight">
						<Wordmark size={30} class="-ml-0.5 block" />
						<div class="truncate text-[11px] text-muted-foreground">{m.layout_tagline()}</div>
					</div>
				{/if}
				{#if mobileOpen}
					<button
						type="button"
						onclick={() => (mobileOpen = false)}
						class="ml-auto grid h-11 w-11 shrink-0 place-items-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:hidden"
						aria-label={m.btn_close()}
					>
						<X class="h-5 w-5" />
					</button>
				{/if}
			</div>

			<!-- Nav -->
			<nav class="flex-1 overflow-y-auto p-3" aria-label={m.layout_overview()}>
				{#each navSections as section, sectionIdx (section.key)}
					<div class={sectionIdx > 0 ? 'mt-4' : ''}>
						{#if !sidebarCollapsed}
							<div class="eyebrow px-2 pt-1 pb-1.5">{section.label()}</div>
						{:else if sectionIdx > 0}
							<div class="mx-2 mb-2 border-t border-border"></div>
						{/if}
						<div class="space-y-0.5">
							{#each section.items as item (item.href)}
								{@const active = matchedNav?.href === item.href}
								<a
									href={item.href}
									onclick={() => (mobileOpen = false)}
									title={sidebarCollapsed ? item.label() : undefined}
									aria-current={active ? 'page' : undefined}
									class="group relative flex items-center gap-3 rounded-lg px-3 py-2 text-sm font-medium transition-colors
									{active
										? 'bg-primary/10 text-primary'
										: 'text-muted-foreground hover:bg-accent hover:text-accent-foreground'}
									{sidebarCollapsed ? 'justify-center' : ''}"
								>
									{#if active}
										<span
											class="absolute left-0 top-1/2 h-5 w-[3px] -translate-y-1/2 rounded-r-full bg-primary"
										></span>
									{/if}
									{#if item.iconSrc && !failedExtensionIcons[item.href]}
										<img
											src={item.iconSrc}
											alt=""
											class="h-[1.1rem] w-[1.1rem] shrink-0 object-contain dark:invert"
											onerror={() => {
												failedExtensionIcons = { ...failedExtensionIcons, [item.href]: true };
											}}
										/>
									{:else}
										<item.icon class="h-[1.1rem] w-[1.1rem] shrink-0" />
									{/if}
									{#if !sidebarCollapsed}<span class="truncate">{item.label()}</span>{/if}
								</a>
							{/each}
						</div>
					</div>
				{/each}
			</nav>

			<!-- Footer controls -->
			<div class="space-y-1 border-t border-border p-3">
				<button
					type="button"
					onclick={themeStore.toggle}
					title={themeToggleLabel}
					aria-label={themeToggleLabel}
					class="flex w-full items-center gap-3 rounded-lg px-3 py-2 text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground {sidebarCollapsed
						? 'justify-center'
						: ''}"
				>
					{#if themeStore.theme === 'dark'}
						<Sun class="h-[1.1rem] w-[1.1rem]" />{#if !sidebarCollapsed}<span>{m.nav_light_mode()}</span>{/if}
					{:else}
						<Moon class="h-[1.1rem] w-[1.1rem]" />{#if !sidebarCollapsed}<span>{m.nav_dark_mode()}</span>{/if}
					{/if}
				</button>

				<button
					type="button"
					onclick={() => (sidebarCollapsed = !sidebarCollapsed)}
					title={collapseToggleLabel}
					aria-label={collapseToggleLabel}
					class="hidden w-full items-center gap-3 rounded-lg px-3 py-2 text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground md:flex {sidebarCollapsed
						? 'justify-center'
						: ''}"
				>
					{#if sidebarCollapsed}
						<ChevronRight class="h-[1.1rem] w-[1.1rem]" />
					{:else}
						<ChevronLeft class="h-[1.1rem] w-[1.1rem]" /><span>{m.nav_collapse()}</span>
					{/if}
				</button>

				{#if !sidebarCollapsed && serverVersion}
					<div class="truncate px-3 pt-1 text-[11px] text-faint">Phoenix v{serverVersion}</div>
				{/if}
			</div>
		</aside>

		<!-- Main column -->
		<div class="relative z-10 flex min-w-0 flex-1 flex-col">
			<!-- Top bar -->
			<header
				class="sticky top-0 z-20 flex h-16 items-center gap-4 border-b border-border bg-background/70 px-4 backdrop-blur-xl md:px-6"
			>
				<div class="flex min-w-0 items-center gap-2 pl-12 md:pl-0">
					<p class="truncate text-base font-semibold tracking-tight md:text-lg">
						{activeItem.label()}
					</p>
				</div>

				<div class="ml-auto flex items-center gap-2 md:gap-3">
					<!-- Global status chip -->
					<a
						href={globalHealthHref}
						class="hidden items-center gap-2 rounded-full border border-border bg-surface/70 px-3 py-1.5 text-xs transition-colors hover:bg-accent/70 sm:flex"
					>
						<span
							class="dot {overall === 'up'
								? 'dot-up'
								: overall === 'down'
									? 'dot-down'
									: 'dot-muted'}"
						></span>
						<span class="text-muted-foreground">
							{#if overall === 'loading'}{m.loading()}{:else if overall === 'empty'}{m.layout_no_monitors()}{:else if overall === 'down'}{m.layout_down_count({ count: downCount })}{:else if overall === 'unknown'}{m.layout_unknown_count({ count: unknownCount })}{:else}{m.layout_all_systems_operational()}{/if}
						</span>
					</a>

					<div class="hidden h-6 w-px bg-border sm:block"></div>

					<!-- User -->
					<div
						class="inline-flex h-8 max-w-40 items-center gap-1.5 rounded-full border border-border bg-surface px-2.5 text-xs font-medium text-foreground"
						title={auth.user?.username ?? ''}
						aria-label={auth.user?.username ?? ''}
					>
						<User class="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
						<span class="hidden truncate sm:inline">{auth.user?.username ?? '—'}</span>
					</div>
					<button
						type="button"
						onclick={() => auth.logout()}
						class="grid h-8 w-8 place-items-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
						title={m.layout_sign_out()}
						aria-label={m.layout_sign_out()}
					>
						<LogOut class="h-4 w-4" />
					</button>
				</div>
			</header>

			<!-- Reconnecting banner: only after a live socket dropped. The first
			     connect (and a slow monitor.list) is not a reconnect — showing
			     this banner there made a 17s snapshot look like a down API. -->
			{#if realtime.status === 'reconnecting'}
				<div
					class="flex items-center gap-2 border-b border-warning/20 bg-warning/10 px-4 py-2 text-sm text-warning md:px-6"
				>
					<span class="dot dot-warn animate-pulse-dot"></span>
					{m.reconnecting()}
				</div>
			{/if}

			<main
				id="main-content"
				tabindex="-1"
				bind:this={mainEl}
				class="relative flex-1 outline-none {isExtensionRoute ? 'overflow-hidden' : 'overflow-auto'}"
			>
				<div
					class={isExtensionRoute
						? 'flex h-full min-h-0 flex-col'
						: 'mx-auto max-w-7xl p-4 md:p-6 lg:p-8'}
				>
					{@render children()}
				</div>
			</main>
		</div>
	</div>
{/if}
