<script lang="ts">
	/**
	 * Connected apps: the signed-in user's own MCP OAuth connections.
	 *
	 * The section exists only where the backend does. Until the OAuth runtime is
	 * enabled the list endpoint answers 404, and this renders nothing and tells
	 * the page to leave it out of the section nav.
	 *
	 * Each connection is separate, even for the same app, and is revoked on its
	 * own after an explicit confirmation. Nothing here retries by itself; a
	 * repeated revoke is safe because the server then reports it already gone.
	 *
	 * Where the server accepts the apps Phoenix knows, "Connect an app" shows the
	 * command for each. After a copy, the list refreshes for up to ten minutes,
	 * and only while the page is visible, so the new connection appears by itself.
	 */
	import { onMount, untrack } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { SvelteSet } from 'svelte/reactivity';
	import { Plug, TriangleAlert } from '@lucide/svelte';
	import { api } from '#lib/api/client.js';
	import { auth } from '#lib/stores/auth.svelte.js';
	import { confirmAction } from '#lib/stores/confirm.svelte.js';
	import EmptyState from '#lib/components/EmptyState.svelte';
	import ConnectApp from '#lib/components/settings/ConnectApp.svelte';
	import { mcpAddress, type ConnectGuide } from '#lib/oauth/connect.js';
	import { permissionsIn } from '#lib/oauth/consent.js';
	import * as m from '#lib/paraglide/messages.js';
	import {
		listApplications,
		revokeApplication,
		type ConnectedApplication
	} from '#lib/oauth/applications.js';

	let { onavailable }: { onavailable: (shown: boolean) => void } = $props();

	let phase = $state<'probing' | 'hidden' | 'ready' | 'error' | 'refused'>('probing');
	let apps = $state<ConnectedApplication[]>([]);
	let next = $state<string | null>(null);
	let more = $state<'idle' | 'loading' | 'error'>('idle');
	let retrying = $state(false);
	const revoking = new SvelteSet<string>();
	let address = $state<string | null>(null);
	let connecting = $state(false);
	let waiting = $state<ConnectGuide | null>(null);
	let connected = $state<string | null>(null);

	const LOOK_EVERY_MS = 3_000;
	const LOOK_FOR_MS = 10 * 60_000;

	const sectionIcon = 'h-5 w-5 text-muted-foreground';
	const when = (iso: string) =>
		new Date(iso).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
	const nameOf = (app: ConnectedApplication) => app.clientName ?? app.clientId;
	function scopeLabel(scope: string): string {
		const added = permissionsIn(scope);
		if (added === null) return scope;
		if (added.length === 0) return m.connected_apps_scope_read();
		return [
			m.connected_apps_scope_reads(),
			...added.map((p) => (p === 'mcp' ? m.connected_apps_scope_write() : m.connected_apps_scope_regional()))
		].join(' · ');
	}

	async function load() {
		const token = api.getAuthHeader();
		if (!token) return;
		const result = await listApplications(token);
		switch (result.kind) {
			case 'ok':
				apps = result.page.applications;
				next = result.page.nextBeforeId;
				more = 'idle';
				phase = 'ready';
				break;
			case 'not-enabled':
				phase = 'hidden';
				break;
			case 'signed-out':
				auth.logout();
				return;
			default:
				phase = result.kind;
		}
		onavailable(phase !== 'hidden');
	}

	async function loadMore() {
		const token = api.getAuthHeader();
		if (!token || next === null || more === 'loading') return;
		more = 'loading';
		const result = await listApplications(token, next);
		if (result.kind === 'ok') {
			apps = [...apps, ...result.page.applications];
			next = result.page.nextBeforeId;
			more = 'idle';
		} else if (result.kind === 'signed-out') {
			auth.logout();
		} else {
			more = 'error';
		}
	}

	async function disconnect(app: ConnectedApplication) {
		if (revoking.has(app.grantId)) return;
		const name = nameOf(app);
		const confirmed = await confirmAction({
			title: m.connected_apps_confirm_title({ name }),
			message: m.connected_apps_confirm_body(),
			confirmLabel: m.connected_apps_disconnect(),
			destructive: true
		});
		const token = api.getAuthHeader();
		if (!confirmed || !token || revoking.has(app.grantId)) return;
		revoking.add(app.grantId);
		const result = await revokeApplication(token, app.grantId);
		revoking.delete(app.grantId);
		switch (result.kind) {
			case 'revoked':
				apps = apps.filter((a) => a.grantId !== app.grantId);
				toast.success(m.connected_apps_disconnected({ name }));
				break;
			case 'gone':
				apps = apps.filter((a) => a.grantId !== app.grantId);
				toast.info(m.connected_apps_already_gone({ name }));
				break;
			case 'signed-out':
				auth.logout();
				break;
			case 'refused':
				toast.error(m.connected_apps_refused());
				break;
			case 'error':
				toast.error(m.connected_apps_disconnect_unclear());
				break;
		}
	}

	$effect(() => {
		const guide = waiting;
		if (!guide) return;
		connected = null;
		const before = new Set(untrack(() => apps).map((app) => app.grantId));
		const stopAt = Date.now() + LOOK_FOR_MS;
		let stopped = false;
		let timer: ReturnType<typeof setTimeout>;
		const look = async () => {
			const token = api.getAuthHeader();
			if (token && !document.hidden) {
				const result = await listApplications(token);
				if (stopped) return;
				if (
					result.kind === 'ok' &&
					result.page.applications.some(
						(app) => app.clientId === guide.clientId && !before.has(app.grantId)
					)
				) {
					apps = result.page.applications;
					next = result.page.nextBeforeId;
					more = 'idle';
					connected = guide.clientId;
					waiting = null;
					return;
				}
			}
			if (Date.now() < stopAt) timer = setTimeout(look, LOOK_EVERY_MS);
			else waiting = null;
		};
		timer = setTimeout(look, LOOK_EVERY_MS);
		return () => {
			stopped = true;
			clearTimeout(timer);
		};
	});

	function toggleConnect() {
		connecting = !connecting;
		waiting = null;
		connected = null;
	}

	async function retry() {
		retrying = true;
		await load();
		retrying = false;
	}

	onMount(() => {
		void load();
		void mcpAddress().then((found) => (address = found));
	});

	const buttonBase =
		'rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60';
</script>

{#if phase === 'ready' || phase === 'error' || phase === 'refused'}
	<section
		id="connected-apps"
		class="scroll-mt-20 rounded-xl border border-border bg-card p-4 sm:p-6"
		data-testid="connected-apps-section"
		aria-labelledby="connected-apps-heading"
	>
		<div class="flex items-center gap-3">
			<span class="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-elevated"
				><Plug class={sectionIcon} aria-hidden="true" /></span
			>
			<div class="min-w-0 flex-1">
				<h2 id="connected-apps-heading" class="text-sm font-semibold tracking-tight">
					{m.connected_apps_title()}
				</h2>
				<p class="text-xs text-muted-foreground">{m.connected_apps_help()}</p>
			</div>
			{#if address && phase === 'ready'}
				<button
					type="button"
					onclick={toggleConnect}
					aria-expanded={connecting}
					class="{buttonBase} shrink-0 {connecting
						? 'border-border hover:bg-accent hover:text-accent-foreground'
						: 'border-primary bg-primary text-primary-foreground hover:bg-primary/90'}"
					data-testid="connect-app-toggle"
				>
					{connecting ? m.connect_app_close() : m.connect_app_open()}
				</button>
			{/if}
		</div>

		{#if address && phase === 'ready' && connecting}
			<ConnectApp url={address} bind:waiting {connected} />
		{/if}

		{#if phase === 'refused'}
			<p class="mt-4 rounded-lg border border-danger/25 bg-danger/10 p-3 text-sm text-danger" role="alert">
				{m.connected_apps_refused()}
			</p>
		{:else if phase === 'error'}
			<div
				class="mt-4 flex flex-col gap-3 rounded-lg border border-danger/25 bg-danger/10 p-3 text-sm text-danger sm:flex-row sm:items-center sm:justify-between"
				role="alert"
			>
				<span>{m.connected_apps_load_error()}</span>
				<button
					type="button"
					disabled={retrying}
					onclick={retry}
					class="{buttonBase} shrink-0 border-danger/30">{m.connected_apps_retry()}</button
				>
			</div>
		{:else if apps.length === 0 && next === null}
			<div class="mt-4">
				<EmptyState
					icon={Plug}
					title={m.connected_apps_empty_title()}
					description={m.connected_apps_empty_body()}
				/>
			</div>
		{:else}
			{#if apps.length > 0}
			<ul class="mt-4 overflow-hidden rounded-lg border border-border" data-testid="connected-apps-list">
				{#each apps as app (app.grantId)}
					{@const busy = revoking.has(app.grantId)}
					<li
						class="flex flex-col gap-3 border-b border-border px-4 py-3 text-sm last:border-b-0 sm:flex-row sm:items-center sm:justify-between"
						data-testid="connected-app-row"
						data-grant-id={app.grantId}
					>
						<div class="min-w-0">
							<div class="flex flex-wrap items-center gap-2">
								<span class="font-medium break-words">{nameOf(app)}</span>
								{#if app.clientName === null}
									<span
										class="inline-flex items-center gap-1 rounded-full border border-warning/25 bg-warning/10 px-2 py-0.5 text-[11px] font-medium text-warning"
									>
										<TriangleAlert class="h-3 w-3" aria-hidden="true" />
										{m.connected_apps_unavailable()}
									</span>
								{/if}
							</div>
							{#if app.clientName === null}
								<p class="mt-1 text-xs text-muted-foreground">{m.connected_apps_unavailable_help()}</p>
							{/if}
							<dl class="mt-1 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
								<!-- An app Phoenix knows has a long web address as its ID; its name is enough. -->
								{#if app.clientName !== null && !app.clientId.startsWith('https://')}
									<div class="flex min-w-0 gap-1">
										<dt>{m.connected_apps_client_id()}</dt>
										<dd class="font-mono break-all text-foreground/80">{app.clientId}</dd>
									</div>
								{/if}
								{#if app.scope !== null}
									<div class="flex gap-1">
										<dt>{m.connected_apps_access()}</dt>
										<dd class="text-foreground/80">{scopeLabel(app.scope)}</dd>
									</div>
								{/if}
								<div class="flex gap-1">
									<dt>{m.connected_apps_connected()}</dt>
									<dd class="text-foreground/80"><time datetime={app.issuedAt}>{when(app.issuedAt)}</time></dd>
								</div>
								<div class="flex gap-1">
									{#if app.lastUsedAt}
										<dt>{m.connected_apps_last_used()}</dt>
										<dd class="text-foreground/80">
											<time datetime={app.lastUsedAt}>{when(app.lastUsedAt)}</time>
										</dd>
									{:else}
										<dt class="sr-only">{m.connected_apps_last_used()}</dt>
										<dd>{m.connected_apps_no_use()}</dd>
									{/if}
								</div>
								<div class="flex gap-1">
									<dt>{m.connected_apps_ends()}</dt>
									<dd class="text-foreground/80"><time datetime={app.expiresAt}>{when(app.expiresAt)}</time></dd>
								</div>
							</dl>
						</div>
						<button
							type="button"
							disabled={busy}
							onclick={() => disconnect(app)}
							aria-label={m.connected_apps_disconnect_named({ name: nameOf(app) })}
							class="{buttonBase} shrink-0 self-start border-destructive/25 text-destructive hover:bg-destructive/10 sm:self-auto"
						>
							{busy ? m.connected_apps_disconnecting() : m.connected_apps_disconnect()}
						</button>
					</li>
				{/each}
			</ul>
			{/if}
			{#if next !== null}
				<div class="mt-3 flex flex-wrap items-center gap-3 text-xs">
					<button
						type="button"
						disabled={more === 'loading'}
						onclick={loadMore}
						class="{buttonBase} border-border hover:bg-accent hover:text-accent-foreground"
					>
						{more === 'loading' ? m.connected_apps_loading_more() : m.connected_apps_show_more()}
					</button>
					{#if more === 'error'}
						<span class="text-danger" role="alert">{m.connected_apps_more_error()}</span>
					{/if}
				</div>
			{/if}
		{/if}
	</section>
{/if}
