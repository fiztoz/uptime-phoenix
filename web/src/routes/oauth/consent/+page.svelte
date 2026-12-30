<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { auth } from '#lib/stores/auth.svelte.js';
	import { api } from '#lib/api/client.js';
	import BrandMark from '#lib/components/BrandMark.svelte';
	import * as m from '#lib/paraglide/messages.js';
	import {
		CONSENT_LOGIN_PATH,
		decideConsent,
		reviewConsent,
		scopeOf,
		type ConsentReview,
		type Decision,
		type Permission
	} from '#lib/oauth/consent.js';
	import { Check, X, LoaderCircle, TriangleAlert, CircleAlert, Info } from '@lucide/svelte';

	// Review is repeatable and side-effect free. A decision is sent at most once
	// per review, never automatically, and never again after an unclear answer.
	type Live = { review: ConsentReview; token: string; deadline: number };
	type View =
		| { name: 'loading' }
		| ({ name: 'ready' } & Live)
		| ({ name: 'submitting'; decision: Decision } & Live)
		| { name: 'returning'; review: ConsentReview; decision: Decision }
		| { name: 'expired' | 'unknown'; clientName: string }
		| { name: 'unavailable' | 'not-enabled' | 'refused' | 'error' | 'mismatch' | 'changed' | 'rejected' };

	let view = $state<View>({ name: 'loading' });
	let now = $state(Date.now());
	// What the owner adds to read-only access. An app can't choose for them.
	let added = $state<Permission[]>([]);

	// Expiry is a function of the clock, not an event: derive what to show.
	const shown = $derived<View>(
		view.name === 'ready' && now >= view.deadline
			? { name: 'expired', clientName: view.review.clientName }
			: view
	);
	const remaining = $derived(
		shown.name === 'ready' || shown.name === 'submitting'
			? Math.max(0, Math.ceil((shown.deadline - now) / 1000))
			: 0
	);
	const countdown = $derived(`${Math.floor(remaining / 60)}:${String(remaining % 60).padStart(2, '0')}`);

	type Notice = { title: string; body: string; tone: 'danger' | 'warning' | 'info'; action?: string };
	const notice = $derived.by((): Notice | null => {
		switch (shown.name) {
			case 'unavailable':
				return { title: m.oauth_consent_unavailable_title(), body: m.oauth_consent_unavailable_body(), tone: 'warning', action: m.oauth_consent_check_again() };
			case 'expired':
				return { title: m.oauth_consent_expired_title(), body: m.oauth_consent_expired_body({ client: shown.clientName }), tone: 'warning' };
			case 'rejected':
				return { title: m.oauth_consent_rejected_title(), body: m.oauth_consent_rejected_body(), tone: 'warning', action: m.oauth_consent_check_again() };
			case 'unknown':
				return { title: m.oauth_consent_unknown_title(), body: m.oauth_consent_unknown_body({ client: shown.clientName }), tone: 'danger' };
			case 'mismatch':
				return { title: m.oauth_consent_mismatch_title(), body: m.oauth_consent_mismatch_body(), tone: 'warning', action: m.oauth_consent_review_again() };
			case 'changed':
				return { title: m.oauth_consent_changed_title(), body: m.oauth_consent_changed_body(), tone: 'warning', action: m.oauth_consent_review_again() };
			case 'not-enabled':
				return { title: m.oauth_consent_not_enabled_title(), body: m.oauth_consent_not_enabled_body(), tone: 'info' };
			case 'refused':
				return { title: m.oauth_consent_refused_title(), body: m.oauth_consent_refused_body(), tone: 'danger' };
			case 'error':
				return { title: m.oauth_consent_error_title(), body: m.oauth_consent_error_body(), tone: 'danger', action: m.oauth_consent_try_again() };
			default:
				return null;
		}
	});

	async function review() {
		view = { name: 'loading' };
		const token = api.getAuthHeader();
		if (!token || !auth.user) {
			goto(CONSENT_LOGIN_PATH, { replace: true });
			return;
		}
		const result = await reviewConsent(token);
		if (result.kind === 'signed-out') {
			auth.logout('consent');
			return;
		}
		if (result.kind !== 'ok') {
			view = { name: result.kind };
			return;
		}
		// The server bound this review to the session it saw. If another tab has
		// since switched accounts, nothing shown here may be decided on.
		if (result.review.userId !== auth.user?.id || api.getAuthHeader() !== token) {
			view = { name: 'mismatch' };
			return;
		}
		now = Date.now();
		added = [];
		view = { name: 'ready', review: result.review, token, deadline: now + result.review.expiresIn * 1000 };
	}

	/** A manual, read-only refresh: reload the account, then review again. */
	async function again() {
		view = { name: 'loading' };
		await auth.loadUser();
		if (!auth.isAuthenticated) {
			goto(CONSENT_LOGIN_PATH, { replace: true });
			return;
		}
		await review();
	}

	async function decide(decision: Decision) {
		if (view.name !== 'ready') return;
		const { review: r, token, deadline } = view;
		if (Date.now() >= deadline) {
			view = { name: 'expired', clientName: r.clientName };
			return;
		}
		if (api.getAuthHeader() !== token || auth.user?.id !== r.userId) {
			view = { name: 'changed' };
			return;
		}
		// Set synchronously, so a second click cannot submit again.
		view = { name: 'submitting', review: r, token, deadline, decision };
		const result = await decideConsent(token, r, decision, added);
		switch (result.kind) {
			case 'redirect':
				view = { name: 'returning', review: r, decision };
				window.location.replace(result.url);
				return;
			case 'signed-out':
				auth.logout('consent');
				return;
			case 'rejected':
				view = { name: 'rejected' };
				return;
			case 'unknown':
				view = { name: 'unknown', clientName: r.clientName };
				return;
		}
	}

	// A one-second clock while a deadline is on screen; it stops at expiry.
	$effect(() => {
		if (shown.name !== 'ready' && shown.name !== 'submitting') return;
		const timer = setInterval(() => (now = Date.now()), 1000);
		return () => clearInterval(timer);
	});

	onMount(() => {
		const onStorage = (e: StorageEvent) => {
			if (e.key === 'phoenix_jwt' && view.name === 'ready' && e.newValue !== view.token) {
				view = { name: 'changed' };
			}
		};
		window.addEventListener('storage', onStorage);
		void (async () => {
			await auth.loadUser();
			if (!auth.isAuthenticated) {
				goto(CONSENT_LOGIN_PATH, { replace: true });
				return;
			}
			await review();
		})();
		return () => window.removeEventListener('storage', onStorage);
	});

	const primaryButton =
		'inline-flex w-full items-center justify-center gap-2 rounded-lg bg-primary py-2.5 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60';
	const secondaryButton =
		'inline-flex w-full items-center justify-center gap-2 rounded-lg border border-border bg-surface py-2.5 text-sm font-medium transition-colors hover:bg-accent hover:text-accent-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60';
	const toneClass = {
		danger: 'text-danger',
		warning: 'text-warning',
		info: 'text-info'
	} as const;
</script>

<svelte:head>
	<title>Phoenix · {m.oauth_consent_page_title()}</title>
</svelte:head>

<div class="app-glow relative flex min-h-dvh items-center justify-center bg-background p-4">
	<main class="relative z-10 w-full max-w-md">
		<div class="mb-6 flex justify-center">
			<BrandMark size={56} />
		</div>

		<section class="rounded-xl border border-border bg-card p-6 sm:p-8" aria-labelledby="consent-heading">
			{#if shown.name === 'loading'}
				<div class="flex items-center gap-3 py-6 text-sm text-muted-foreground" role="status">
					<LoaderCircle class="h-4 w-4 animate-spin motion-reduce:animate-none" aria-hidden="true" />
					<h1 id="consent-heading">{m.oauth_consent_loading()}</h1>
				</div>
			{:else if shown.name === 'ready' || shown.name === 'submitting' || shown.name === 'returning'}
				{@const r = shown.review}
				{@const busy = shown.name !== 'ready'}
				<h1 id="consent-heading" class="text-xl font-semibold tracking-tight text-balance break-words">
					{m.oauth_consent_heading({ client: r.clientName })}
				</h1>
				<div class="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-sm text-muted-foreground">
					<span class="break-all">{m.oauth_consent_signed_in_as({ username: auth.user?.username ?? '' })}</span>
					<button
						type="button"
						onclick={() => auth.logout('consent')}
						disabled={busy}
						class="rounded font-medium text-primary underline-offset-4 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60"
					>
						{m.oauth_consent_switch_account()}
					</button>
				</div>

				<div class="mt-6 space-y-4 border-t border-border pt-5 text-sm">
					{#if r.scope === 'mcp:read'}
						<div>
							<p class="font-medium">{m.oauth_consent_can({ client: r.clientName })}</p>
							<ul class="mt-2 space-y-1.5">
								<li class="flex gap-2.5">
									<Check class="mt-0.5 h-4 w-4 shrink-0 text-success" aria-hidden="true" />
									<span>{m.oauth_consent_can_read()}</span>
								</li>
							</ul>
						</div>
						{#if r.options.length > 0}
							<fieldset disabled={busy}>
								<legend class="font-medium">{m.oauth_consent_also()}</legend>
								<div class="mt-2 space-y-2">
									{#each r.options as option (option)}
										<label
											class="flex cursor-pointer gap-3 rounded-lg border p-3 transition-colors has-disabled:cursor-default {added.includes(option)
												? 'border-primary bg-primary/10'
												: 'border-border hover:bg-accent/50'}"
										>
											<input
												type="checkbox"
												class="mt-0.5 h-4 w-4 shrink-0 accent-primary"
												value={option}
												bind:group={added}
												aria-describedby="consent-{option === 'mcp' ? 'write' : 'regional'}-help"
											/>
											<span>
												<span class="font-medium">
													{option === 'mcp' ? m.oauth_consent_allow_write() : m.oauth_consent_allow_regional()}
												</span>
												<span
													id="consent-{option === 'mcp' ? 'write' : 'regional'}-help"
													class="mt-0.5 block text-xs text-muted-foreground"
												>
													{option === 'mcp' ? m.oauth_consent_allow_write_help() : m.oauth_consent_allow_regional_help()}
												</span>
											</span>
										</label>
									{/each}
								</div>
							</fieldset>
						{/if}
						<div>
							<p class="font-medium">{m.oauth_consent_cannot()}</p>
							<ul class="mt-2 space-y-1.5 text-muted-foreground">
								<li class="flex gap-2.5">
									<X class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
									<span>{added.includes('mcp') ? m.oauth_consent_cannot_write_else() : m.oauth_consent_cannot_write()}</span>
								</li>
								<li class="flex gap-2.5">
									<X class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
									<span>{r.options.length > 0 ? m.oauth_consent_cannot_extensions() : m.oauth_consent_cannot_other()}</span>
								</li>
								{#if auth.user?.is_admin && added.length === 0}
									<li class="flex gap-2.5">
										<X class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
										<span>{m.oauth_consent_cannot_admin()}</span>
									</li>
								{/if}
							</ul>
						</div>
					{:else}
						<p class="font-medium">{m.oauth_consent_scope_unknown({ scope: r.scope })}</p>
					{/if}
				</div>

				<div class="mt-5 border-t border-border pt-4 text-sm">
					<h2 class="sr-only">{m.oauth_consent_details()}</h2>
					<dl class="grid grid-cols-[max-content_1fr] gap-x-3 gap-y-1.5">
						<dt class="text-muted-foreground">{m.oauth_consent_client_id()}</dt>
						<dd class="font-mono text-xs leading-5 break-all">{r.clientId}</dd>
						<dt class="text-muted-foreground">{m.oauth_consent_callback()}</dt>
						<dd class="font-mono text-xs leading-5 break-all">{r.redirectUri}</dd>
						<dt class="text-muted-foreground">{m.oauth_consent_resource()}</dt>
						<dd class="font-mono text-xs leading-5 break-all">{r.resource}</dd>
						<dt class="text-muted-foreground">{m.oauth_consent_scope()}</dt>
						<dd class="font-mono text-xs leading-5 break-all">{r.options.length > 0 ? scopeOf(added) : r.scope}</dd>
					</dl>
				</div>

				<p class="mt-4 text-xs text-muted-foreground">
					{m.oauth_consent_lifetime()}
					{#if shown.name !== 'returning'}
						<span class={remaining <= 60 ? 'font-medium text-warning' : ''}>
							{m.oauth_consent_expires_in({ time: countdown })}
						</span>
					{/if}
				</p>

				{#if shown.name === 'returning'}
					<div class="mt-6 space-y-1 text-sm" role="status">
						<p class="flex items-center gap-2 font-medium">
							<LoaderCircle class="h-4 w-4 animate-spin motion-reduce:animate-none" aria-hidden="true" />
							{shown.decision === 'allow'
								? m.oauth_consent_returning_allow({ client: r.clientName })
								: m.oauth_consent_returning_deny({ client: r.clientName })}
						</p>
						<p class="text-muted-foreground">{m.oauth_consent_returning_hint()}</p>
					</div>
				{:else}
					<div class="mt-6 grid grid-cols-2 gap-3">
						<button type="button" class={secondaryButton} disabled={busy} onclick={() => decide('deny')}>
							{#if shown.name === 'submitting' && shown.decision === 'deny'}
								<LoaderCircle class="h-4 w-4 animate-spin motion-reduce:animate-none" aria-hidden="true" />
							{/if}
							{m.oauth_consent_deny()}
						</button>
						<button type="button" class={primaryButton} disabled={busy} onclick={() => decide('allow')}>
							{#if shown.name === 'submitting' && shown.decision === 'allow'}
								<LoaderCircle class="h-4 w-4 animate-spin motion-reduce:animate-none" aria-hidden="true" />
							{/if}
							{m.oauth_consent_allow()}
						</button>
					</div>
					{#if shown.name === 'submitting'}
						<p class="mt-3 text-center text-xs text-muted-foreground" role="status">{m.oauth_consent_submitting()}</p>
					{/if}
				{/if}
			{:else if notice}
				{@const Icon = notice.tone === 'info' ? Info : notice.tone === 'danger' ? CircleAlert : TriangleAlert}
				<div role={notice.tone === 'info' ? 'status' : 'alert'}>
					<Icon class="h-6 w-6 {toneClass[notice.tone]}" aria-hidden="true" />
					<h1 id="consent-heading" class="mt-3 text-lg font-semibold tracking-tight text-balance">{notice.title}</h1>
					<p class="mt-2 text-sm text-muted-foreground">{notice.body}</p>
				</div>
				<div class="mt-6 space-y-3">
					{#if notice.action}
						<button type="button" class={primaryButton} onclick={again}>{notice.action}</button>
					{/if}
					<a href="/dashboard" class={secondaryButton}>{m.oauth_consent_dashboard()}</a>
				</div>
			{/if}
		</section>
	</main>
</div>
