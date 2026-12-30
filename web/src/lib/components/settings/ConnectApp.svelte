<script lang="ts">
	/**
	 * Pick an app, copy its command, and see it connect. The parent looks for
	 * new connections while `waiting` is set and reports one through `connected`.
	 */
	import { Check, CircleCheck, Copy, LoaderCircle } from '@lucide/svelte';
	import { toast } from 'svelte-sonner';
	import * as m from '#lib/paraglide/messages.js';
	import { connectGuides, type ConnectGuide } from '#lib/oauth/connect.js';

	let {
		url,
		waiting = $bindable(null),
		connected
	}: { url: string; waiting: ConnectGuide | null; connected: string | null } = $props();

	const guides = $derived(connectGuides(url));
	let chosen = $state<ConnectGuide['id']>('claude-code');
	let copied = $state(false);
	const guide = $derived(guides.find((g) => g.id === chosen) ?? guides[0]);
	const done = $derived(connected === guide.clientId);

	function choose(id: ConnectGuide['id']) {
		chosen = id;
		copied = false;
		waiting = null;
	}

	async function copy() {
		// Start looking even if copying fails: the text can be copied by hand.
		waiting = guide;
		try {
			await navigator.clipboard.writeText(guide.commands);
			copied = true;
		} catch {
			toast.error(m.connect_app_copy_failed());
		}
	}
</script>

<div class="mt-4 rounded-lg border border-border p-4" data-testid="connect-app">
	<fieldset>
		<legend class="text-sm font-medium">{m.connect_app_title()}</legend>
		<div class="mt-3 flex flex-wrap gap-2">
			{#each guides as g (g.id)}
				<label
					class="relative cursor-pointer rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors has-focus-visible:ring-2 has-focus-visible:ring-ring {chosen ===
					g.id
						? 'border-primary bg-primary/10 text-foreground'
						: 'border-border text-muted-foreground hover:bg-accent hover:text-accent-foreground'}"
				>
					<input
						type="radio"
						name="connect-app"
						class="sr-only"
						value={g.id}
						checked={chosen === g.id}
						onchange={() => choose(g.id)}
					/>
					{g.name}
				</label>
			{/each}
		</div>
	</fieldset>

	<ol class="mt-4 grid grid-cols-[minmax(0,1fr)] gap-4 text-sm">
		<li class="flex gap-3">
			<span
				class="grid h-5 w-5 shrink-0 place-items-center rounded-full bg-elevated text-[11px] font-medium"
				aria-hidden="true">1</span
			>
			<div class="min-w-0 flex-1">
				<p>{m.connect_app_step_run()}</p>
				<div
					class="mt-2 flex flex-col items-start gap-3 rounded-lg border border-border bg-elevated p-3 sm:flex-row"
				>
					<pre
						class="w-full min-w-0 flex-1 font-mono text-xs leading-relaxed break-words whitespace-pre-wrap"
						data-testid="connect-app-command">{guide.commands}</pre>
					<button
						type="button"
						onclick={copy}
						class="inline-flex shrink-0 items-center gap-1 rounded-lg border border-primary bg-primary px-3 py-1.5 text-xs font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
					>
						{#if copied}
							<Check class="h-3.5 w-3.5" aria-hidden="true" />{m.connect_app_copied()}
						{:else}
							<Copy class="h-3.5 w-3.5" aria-hidden="true" />{m.connect_app_copy()}
						{/if}
					</button>
				</div>
			</div>
		</li>
		<li class="flex gap-3">
			<span
				class="grid h-5 w-5 shrink-0 place-items-center rounded-full bg-elevated text-[11px] font-medium"
				aria-hidden="true">2</span
			>
			<p class="min-w-0 flex-1">
				{guide.id === 'antigravity' ? m.connect_app_step_antigravity() : m.connect_app_step_allow()}
			</p>
		</li>
	</ol>

	<div class="mt-4 text-xs" role="status">
		{#if done}
			<p class="inline-flex items-center gap-1.5 font-medium text-success" data-testid="connect-app-done">
				<CircleCheck class="h-4 w-4" aria-hidden="true" />{m.connect_app_connected({ name: guide.name })}
			</p>
		{:else if waiting}
			<p class="inline-flex items-center gap-1.5 text-muted-foreground" data-testid="connect-app-waiting">
				<LoaderCircle class="h-3.5 w-3.5 motion-safe:animate-spin" aria-hidden="true" />{m.connect_app_waiting(
					{ name: guide.name }
				)}
			</p>
		{:else}
			<p class="text-muted-foreground">{m.connect_app_access()}</p>
		{/if}
	</div>
</div>
