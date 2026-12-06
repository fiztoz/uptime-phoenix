<script lang="ts">
	import { page } from '$app/state';
	import { onMount } from 'svelte';
	import EmptyState from '#lib/components/EmptyState.svelte';
	import { extensionsApi, type Extension } from '#lib/api/extensions.js';
	import { Puzzle } from '@lucide/svelte';
	import * as m from '#lib/paraglide/messages.js';

	let extensions = $state<Extension[]>([]);
	let loading = $state(true);

	let extensionId = $derived(page.params.id ?? '');
	let extension = $derived(extensions.find((ext) => ext.id === extensionId) ?? null);
	let frame = $state<HTMLIFrameElement>();
	let frameName = $state('');
	let failed = $state(false);
	let attempt = $state(0);
	let frameSrc = $derived(extension && extension.launchMode !== 'ticket-v1'
		? `/api/extensions/${encodeURIComponent(extension.id)}/frame` : undefined);

	$effect(() => {
		const target = frame;
		const item = extension;
		const name = frameName;
		// A retry always requests a new single-use ticket.
		void attempt;
		if (!target || !name || item?.launchMode !== 'ticket-v1') return;
		const controller = new AbortController();
		failed = false;
		extensionsApi.issueTicket(item, controller.signal).then(({ action, ticket }) => {
			if (controller.signal.aborted || !target.isConnected) return;
			const form = document.createElement('form');
			form.method = 'post';
			form.action = action;
			form.target = name;
			form.hidden = true;
			const field = document.createElement('input');
			field.type = 'hidden';
			field.name = 'ticket';
			field.value = ticket;
			form.append(field);
			document.body.append(form);
			try { form.submit(); } finally { form.remove(); }
		}).catch(() => { if (!controller.signal.aborted) failed = true; });
		return () => controller.abort();
	});

	onMount(async () => {
		frameName = `phoenix-extension-${crypto.randomUUID?.() ?? 'dashboard'}`;
		try {
			extensions = await extensionsApi.list();
		} catch {
			extensions = [];
		} finally {
			loading = false;
		}
	});
</script>

{#if loading}
	<div class="flex h-full min-h-0 items-center justify-center text-sm text-muted-foreground">
		<span class="animate-pulse-dot">{m.loading()}</span>
	</div>
{:else if !extension}
	<div class="p-4 md:p-6 lg:p-8">
		<EmptyState
			icon={Puzzle}
			title={m.extension_page_not_found_title()}
			description={m.extension_page_not_found_description()}
		/>
	</div>
{:else}
	<!--
		Extension code is operator supplied and shares Phoenix's Ingress host. Keep
		it on an opaque sandbox origin: allow-same-origin, top navigation, or popup
		escape would expose Phoenix DOM/storage again.
	-->
	{#if failed && extension.launchMode === 'ticket-v1'}
		<div role="alert" class="flex items-center gap-3 p-4 text-sm">
			{m.extension_page_launch_failed()}
			<button class="underline" onclick={() => attempt++}>{m.extension_page_retry()}</button>
		</div>
	{/if}
	{#key extension.id}
	<iframe
		bind:this={frame}
		name={frameName}
		src={frameSrc}
		title={extension.title}
		sandbox="allow-scripts allow-forms allow-modals allow-popups allow-downloads"
		class="block h-full min-h-0 w-full flex-1 border-0"
	></iframe>
	{/key}
{/if}
