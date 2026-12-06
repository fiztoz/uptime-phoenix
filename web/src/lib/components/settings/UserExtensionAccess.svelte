<script lang="ts">
	import { onMount } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { extensionsApi, type Extension, type ExtensionLevel } from '#lib/api/extensions.js';
	import { usersApi, type ExtensionGrant } from '#lib/api/users.js';
	import * as m from '#lib/paraglide/messages.js';

	let { userId }: { userId: number } = $props();
	let catalog = $state<Extension[]>([]);
	let saved = $state<ExtensionGrant[]>([]);
	let draft = $state<Record<string, ExtensionLevel>>({});
	let loaded = $state(false);
	let saving = $state(false);
	let error = $state('');
	const levels: ExtensionLevel[] = ['view', 'read', 'write'];
	const names = { view: m.access_level_view, read: m.access_level_read, write: m.access_level_write };
	const rows = $derived([
		{ id: '*', title: m.access_all_extensions(), removed: false },
		...catalog.map(({ id, title }) => ({ id, title, removed: false })),
		...saved.filter((g) => g.extension_id !== '*' && !catalog.some((e) => e.id === g.extension_id))
			.map((g) => ({ id: g.extension_id, title: g.extension_id, removed: true })),
	]);
	const dirty = $derived(saved.length !== Object.keys(draft).length || saved.some((g) => draft[g.extension_id] !== g.level));

	function reset() {
		draft = Object.fromEntries(saved.map((g) => [g.extension_id, g.level]));
	}

	async function load() {
		loaded = false;
		error = '';
		try {
			const [entries, access] = await Promise.all([extensionsApi.list(), usersApi.getExtensionAccess(userId)]);
			catalog = entries;
			saved = access.grants;
			reset();
			loaded = true;
		} catch (e) {
			error = e instanceof Error ? e.message : m.access_load_failed();
		}
	}

	function change(id: string, level: string) {
		if (level === 'view' || level === 'read' || level === 'write') {
			draft = { ...draft, [id]: level };
		} else {
			const next = { ...draft };
			delete next[id];
			draft = next;
		}
	}

	async function save() {
		if (!loaded || saving || !dirty) return;
		saving = true;
		try {
			const grants = Object.entries(draft).map(([extension_id, level]) => ({ extension_id, level }));
			await usersApi.replaceExtensionAccess(userId, grants);
			saved = grants;
			toast.success(m.access_saved());
		} catch (e) {
			toast.error(e instanceof Error ? e.message : m.access_save_failed());
		} finally {
			saving = false;
		}
	}

	onMount(load);
</script>

<section data-testid="extension-access">
	<h3 class="text-xs font-semibold uppercase tracking-wide text-muted-foreground">{m.access_extensions()}</h3>
	{#if error}
		<p role="alert" class="mt-2 text-sm text-danger">{error}</p>
		<button type="button" onclick={load} class="text-sm underline">{m.access_retry()}</button>
	{:else if !loaded}
		<p role="status" class="mt-2 text-sm text-muted-foreground">{m.loading()}</p>
	{:else}
		<p class="mt-1 text-xs text-muted-foreground">{m.access_levels_help()}</p>
		<div class="mt-3 divide-y divide-border rounded-lg border border-border">
			{#each rows as row (row.id)}
				<label class="flex items-center justify-between gap-3 px-3 py-2 text-sm">
					<span class="min-w-0 break-words">{row.title}
						{#if row.removed}<span class="text-xs text-muted-foreground">({m.access_not_deployed()})</span>{/if}
					</span>
					<select data-extension-id={row.id} class="rounded-md border border-border bg-surface px-2 py-1.5" disabled={saving}
						value={draft[row.id] ?? ''} onchange={(event) => change(row.id, event.currentTarget.value)}>
						<option value="">{row.id !== '*' && draft['*'] ? m.access_inherit({level: names[draft['*']]()}) : m.access_none()}</option>
						{#each levels as level}<option value={level}>{names[level]()}</option>{/each}
					</select>
				</label>
			{/each}
		</div>
		<div class="mt-3 flex gap-2">
			<button type="button" class="rounded-lg bg-primary px-3 py-2 text-sm text-primary-foreground disabled:opacity-50"
				disabled={!dirty || saving} onclick={save}>{m.access_save_grants()}</button>
			{#if dirty}<button type="button" disabled={saving} onclick={reset} class="px-3 py-2 text-sm underline">{m.access_discard()}</button>{/if}
		</div>
	{/if}
</section>
