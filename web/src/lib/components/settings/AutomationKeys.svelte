<script lang="ts">
	/**
	 * Automation keys (L01): the signed-in owner's MCP keys enrolled to prepare
	 * new monitors in chosen folders. Each plan such a key prepares changes
	 * nothing until the owner approves it with a passkey on the review page.
	 *
	 * The section shows when the server has automation switched on, or when the
	 * owner still has enrolled keys to revoke. Creating a key needs a passkey
	 * with user verification; the new key is shown once, here, and never again.
	 */
	import { onMount } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { Bot, Copy } from '@lucide/svelte';
	import * as m from '#lib/paraglide/messages.js';
	import { auth } from '#lib/stores/auth.svelte.js';
	import { confirmAction } from '#lib/stores/confirm.svelte.js';
	import {
		automationApi,
		enrollmentActive,
		type AutomationEnrollment,
		type AutomationEnrollmentList
	} from '#lib/api/automation.js';
	import { monitorGroupsApi, type MonitorGroupView } from '#lib/api/monitorGroups.js';
	import { isWebAuthnSupported } from '#lib/api/webauthn.js';

	let { onavailable }: { onavailable?: (shown: boolean) => void } = $props();

	let phase = $state<'loading' | 'hidden' | 'ready' | 'error'>('loading');
	let list = $state<AutomationEnrollmentList | null>(null);
	let groups = $state<MonitorGroupView[]>([]);
	let name = $state('');
	let chosen = $state<number[]>([]);
	let days = $state(7);
	let busy = $state(false);
	let created = $state<string | null>(null);
	let revoking = $state<number | null>(null);

	const isAdmin = $derived(auth.user?.is_admin ?? false);
	const canCreate = $derived(
		(list?.enabled ?? false) && isAdmin && isWebAuthnSupported() && created === null
	);
	const sectionIcon = 'h-5 w-5 text-muted-foreground';
	const buttonBase =
		'rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60';
	const when = (iso: string) =>
		new Date(iso).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
	const groupName = (id: number) => groups.find((g) => g.id === id)?.name ?? `#${id}`;
	const reason = (err: unknown) =>
		(err as { message?: string })?.message ?? String(err);

	async function load() {
		try {
			const loaded = await automationApi.enrollments();
			// A server without this release answers something else entirely.
			list = Array.isArray(loaded?.enrollments) ? loaded : null;
		} catch {
			phase = 'error';
			onavailable?.(true);
			return;
		}
		if (!list || (!list.enabled && list.enrollments.length === 0)) {
			phase = 'hidden';
			onavailable?.(false);
			return;
		}
		if (list.enabled && isAdmin) {
			try {
				groups = (await monitorGroupsApi.list()).filter((g) => g.can_create_monitor !== false);
			} catch {
				groups = [];
			}
		}
		phase = 'ready';
		onavailable?.(true);
	}

	function toggle(id: number) {
		chosen = chosen.includes(id) ? chosen.filter((g) => g !== id) : [...chosen, id];
	}

	async function create() {
		if (busy) return;
		if (chosen.length === 0) {
			toast.error(m.automation_key_need_folder());
			return;
		}
		busy = true;
		try {
			const result = await automationApi.enroll(name.trim(), chosen, days);
			created = result.key;
			name = '';
			chosen = [];
			await load();
		} catch (err) {
			const text = reason(err);
			toast.error(
				text.includes('no passkeys')
					? m.automation_key_need_passkey()
					: m.automation_key_error({ reason: text })
			);
		} finally {
			busy = false;
		}
	}

	async function copy() {
		if (!created) return;
		try {
			await navigator.clipboard.writeText(created);
			toast.success(m.automation_key_copied());
		} catch {
			/* The key stays on screen to copy by hand. */
		}
	}

	async function revoke(e: AutomationEnrollment) {
		if (revoking !== null) return;
		const ok = await confirmAction({
			title: m.automation_key_revoke_title({ name: e.key_name }),
			message: m.automation_key_revoke_body(),
			confirmLabel: m.automation_key_revoke(),
			destructive: true
		});
		if (!ok) return;
		revoking = e.id;
		try {
			await automationApi.revoke(e.id);
			toast.success(m.automation_key_revoked_toast({ name: e.key_name }));
			await load();
		} catch (err) {
			toast.error(reason(err));
		} finally {
			revoking = null;
		}
	}

	function status(e: AutomationEnrollment): string {
		if (e.revoked_at) return m.automation_key_revoked();
		return enrollmentActive(e, new Date()) ? m.automation_key_active() : m.automation_key_expired();
	}

	onMount(() => {
		void load();
	});
</script>

{#if phase === 'ready' || phase === 'error'}
	<section
		id="automation-keys"
		class="scroll-mt-20 rounded-xl border border-border bg-card p-4 sm:p-6"
		data-testid="automation-keys-section"
		aria-labelledby="automation-keys-heading"
	>
		<div class="flex items-center gap-3">
			<span class="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-elevated"
				><Bot class={sectionIcon} aria-hidden="true" /></span
			>
			<div class="min-w-0">
				<h2 id="automation-keys-heading" class="text-sm font-semibold tracking-tight">
					{m.automation_keys_title()}
				</h2>
				<p class="text-xs text-muted-foreground">{m.automation_keys_help()}</p>
			</div>
		</div>

		{#if phase === 'error'}
			<p class="mt-4 rounded-lg border border-danger/25 bg-danger/10 p-3 text-sm text-danger" role="alert">
				{m.automation_keys_load_error()}
			</p>
		{:else if list}
			{#if !list.enabled}
				<p class="mt-4 rounded-lg border border-border bg-elevated p-3 text-xs text-muted-foreground">
					{m.automation_keys_disabled()}
				</p>
			{/if}

			{#if created}
				<div
					class="mt-4 rounded-lg border border-warning/30 bg-warning/10 p-3 text-sm"
					role="status"
					data-testid="automation-key-created"
				>
					<p class="font-medium">{m.automation_key_created_title()}</p>
					<p class="mt-1 text-xs text-muted-foreground">{m.automation_key_created_help()}</p>
					<code class="mt-2 block font-mono text-xs break-all">{created}</code>
					<div class="mt-3 flex gap-2">
						<button
							type="button"
							onclick={copy}
							class="{buttonBase} inline-flex items-center gap-1 border-border hover:bg-accent"
							><Copy class="h-3.5 w-3.5" aria-hidden="true" />{m.automation_key_copy()}</button
						>
						<button
							type="button"
							onclick={() => (created = null)}
							class="{buttonBase} border-border hover:bg-accent">{m.automation_key_done()}</button
						>
					</div>
				</div>
			{/if}

			{#if canCreate}
				<form
					class="mt-4 grid gap-3 rounded-lg border border-border p-3"
					onsubmit={(event) => {
						event.preventDefault();
						void create();
					}}
				>
					<label class="grid gap-1 text-xs">
						<span class="font-medium">{m.automation_key_name()}</span>
						<input
							bind:value={name}
							maxlength="100"
							placeholder={m.automation_key_name_placeholder()}
							class="rounded-lg border border-border bg-background px-3 py-1.5 text-sm"
						/>
					</label>
					<fieldset class="grid gap-1 text-xs">
						<legend class="mb-1 font-medium">{m.automation_key_folders()}</legend>
						{#if groups.length === 0}
							<p class="text-muted-foreground">{m.automation_key_no_folders()}</p>
						{:else}
							<div class="grid max-h-40 gap-1 overflow-y-auto sm:grid-cols-2">
								{#each groups as g (g.id)}
									<label class="flex items-center gap-2">
										<input
											type="checkbox"
											checked={chosen.includes(g.id)}
											disabled={!chosen.includes(g.id) && chosen.length >= list.max_groups}
											onchange={() => toggle(g.id)}
										/>
										<span class="truncate">{g.name}</span>
									</label>
								{/each}
							</div>
						{/if}
					</fieldset>
					<label class="grid gap-1 text-xs sm:max-w-48">
						<span class="font-medium">{m.automation_key_days()}</span>
						<input
							type="number"
							min="1"
							max={list.max_days}
							bind:value={days}
							class="rounded-lg border border-border bg-background px-3 py-1.5 text-sm"
						/>
					</label>
					<div>
						<button
							type="submit"
							disabled={busy || groups.length === 0}
							class="{buttonBase} border-primary bg-primary text-primary-foreground hover:bg-primary/90"
							data-testid="automation-key-create"
						>
							{busy ? m.automation_key_waiting() : m.automation_key_create()}
						</button>
					</div>
				</form>
			{/if}

			{#if list.enrollments.length === 0}
				<p class="mt-4 text-xs text-muted-foreground">{m.automation_keys_empty()}</p>
			{:else}
				<ul class="mt-4 overflow-hidden rounded-lg border border-border" data-testid="automation-keys-list">
					{#each list.enrollments as e (e.id)}
						<li
							class="flex flex-col gap-2 border-b border-border px-4 py-3 text-sm last:border-b-0 sm:flex-row sm:items-center sm:justify-between"
						>
							<div class="min-w-0">
								<div class="flex flex-wrap items-center gap-2">
									<span class="font-medium break-words">{e.key_name}</span>
									<span class="rounded-full border border-border px-2 py-0.5 text-[11px]">{status(e)}</span>
								</div>
								<p class="mt-1 text-xs text-muted-foreground">
									{m.automation_key_folder_list({ names: e.group_ids.map(groupName).join(', ') })}
									·
									{m.automation_key_expires({ date: when(e.expires_at) })}
								</p>
							</div>
							{#if !e.revoked_at}
								<button
									type="button"
									disabled={revoking !== null}
									onclick={() => revoke(e)}
									class="{buttonBase} shrink-0 self-start border-destructive/25 text-destructive hover:bg-destructive/10 sm:self-auto"
								>
									{m.automation_key_revoke()}
								</button>
							{/if}
						</li>
					{/each}
				</ul>
			{/if}
		{/if}
	</section>
{/if}
