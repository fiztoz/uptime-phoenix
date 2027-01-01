<script lang="ts">
	import { backupApi, type BackupDocument, type ImportSkipped, type ImportSummary } from '#lib/api/backup.js';
	import { Download, Upload, AlertTriangle, CheckCircle2, FileJson } from '@lucide/svelte';
	import { toast } from 'svelte-sonner';
	import * as m from '#lib/paraglide/messages.js';
	import {
		inspectBackupDocument,
		BackupReviewError,
		type BackupCollection,
		type BackupNotIncluded,
	} from '#lib/backup-review.js';

	let exporting = $state(false);
	let importing = $state(false);
	let pasteJSON = $state('');
	let confirmImport = $state(false);
	let pendingDoc = $state<BackupDocument | Record<string, unknown> | null>(null);
	let summary = $state<ImportSummary | null>(null);
	let parseError = $state('');
	let dragActive = $state(false);
	let showZeroCounts = $state(false);
	let exportNotIncluded = $state<BackupNotIncluded[]>([]);
	let confirmEl = $state<HTMLElement | null>(null);
	const review = $derived(
		pendingDoc ? inspectBackupDocument(pendingDoc) : null,
	);
	const collectionLabels = $derived<Record<BackupCollection, string>>({
		proxies: m.backup_page_row_proxies(),
		notification_templates: m.backup_page_row_notification_templates(),
		notifications: m.nav_notifications(),
		tags: m.backup_page_tags(),
		monitor_groups: m.backup_page_monitor_groups(),
		monitors: m.nav_monitors(),
		monitor_tags: m.backup_page_row_monitor_tags(),
		monitor_notifications: m.backup_page_row_monitor_notifications(),
		group_notifications: m.backup_page_group_notifications(),
		status_pages: m.nav_status_pages(),
		status_page_monitors: m.backup_page_row_status_page_monitors(),
		status_page_cnames: m.backup_page_row_cnames(),
		incidents: m.nav_incidents(),
		maintenance_windows: m.backup_page_row_maintenance_windows(),
		maintenance_monitors: m.backup_page_row_maintenance_monitors(),
		probes: m.probes_title(),
		monitor_probe_assignments: m.backup_page_probe_assignments(),
		status_page_subscription_channels: m.backup_page_subscription_channels(),
		escalation_policies: m.backup_page_escalation_policies(),
		monitor_escalations: m.backup_page_monitor_escalations(),
		group_escalations: m.backup_page_group_escalations(),
		probe_alert_channels: m.backup_page_probe_alert_channels(),
		probe_connection_alerts: m.backup_page_probe_connection_alerts(),
	});
	async function downloadBackup() {
		exporting = true;
		summary = null;
		try {
			const doc = await backupApi.export();
			exportNotIncluded = doc.not_included ?? [];
			const blob = new Blob([JSON.stringify(doc, null, 2)], { type: 'application/json' });
			const url = URL.createObjectURL(blob);
			const a = document.createElement('a');
			const stamp = new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-');
			a.href = url;
			a.download = `phoenix-backup-${stamp}.json`;
			a.click();
			URL.revokeObjectURL(url);
			toast.success(m.backup_page_downloaded_toast());
		} catch (e: unknown) {
			const msg =
				e && typeof e === 'object' && 'message' in e
					? String((e as { message: string }).message)
					: m.backup_page_export_failed();
			toast.error(msg);
		} finally {
			exporting = false;
		}
	}

	function parseDoc(raw: string): BackupDocument | Record<string, unknown> {
		const parsed = JSON.parse(raw) as unknown;
		try {
			return inspectBackupDocument(parsed).doc;
		} catch (error) {
			if (!(error instanceof BackupReviewError)) throw error;
			throw new Error(
				error.code === "object"
					? m.backup_page_must_be_object()
					: error.code === "version"
						? m.backup_page_unsupported_version()
						: m.backup_page_invalid_collections(),
				{ cause: error },
			);
		}
	}
	function scrollToConfirm() {
		queueMicrotask(() => {
			confirmEl?.scrollIntoView({ behavior: 'smooth', block: 'center' });
		});
	}

	function prepareImportFromText() {
		parseError = '';
		summary = null;
		showZeroCounts = false;
		try {
			pendingDoc = parseDoc(pasteJSON);
			confirmImport = true;
			scrollToConfirm();
		} catch (e: unknown) {
			parseError = e instanceof Error ? e.message : m.backup_page_invalid_json();
			pendingDoc = null;
			confirmImport = false;
		}
	}

	async function loadBackupFile(file: File | undefined) {
		if (!file) return;
		parseError = '';
		summary = null;
		showZeroCounts = false;
		try {
			const text = await file.text();
			pasteJSON = text;
			pendingDoc = parseDoc(text);
			confirmImport = true;
			scrollToConfirm();
		} catch (e: unknown) {
			parseError = e instanceof Error ? e.message : m.backup_page_read_file_failed();
			pendingDoc = null;
			confirmImport = false;
		}
	}

	async function onFileSelected(ev: Event) {
		const input = ev.target as HTMLInputElement;
		try {
			await loadBackupFile(input.files?.[0]);
		} finally {
			input.value = '';
		}
	}

	async function onDropFile(ev: DragEvent) {
		ev.preventDefault();
		dragActive = false;
		await loadBackupFile(ev.dataTransfer?.files?.[0]);
	}

	function handlePasteInput() {
		parseError = '';
		if (confirmImport || pendingDoc) {
			confirmImport = false;
			pendingDoc = null;
		}
	}

	async function runImport() {
		if (!pendingDoc || !review?.total) return;
		importing = true;
		try {
			summary = await backupApi.import(pendingDoc);
			confirmImport = false;
			pendingDoc = null;
			pasteJSON = '';
			const skips = summary.skipped?.length ?? 0;
			if (skips > 0) {
				toast.success(m.backup_page_import_finished_skipped({ count: skips }));
			} else {
				toast.success(m.backup_page_import_success());
			}
		} catch (e: unknown) {
			const msg =
				e && typeof e === 'object' && 'message' in e
					? String((e as { message: string }).message)
					: m.backup_page_import_failed();
			toast.error(msg);
		} finally {
			importing = false;
		}
	}

	function cancelImport() {
		confirmImport = false;
		pendingDoc = null;
	}

	const summaryRows = $derived(
		summary
			? [
					{ label: m.backup_page_row_proxies(), value: summary.proxies_created },
					{ label: m.backup_page_row_notification_templates(), value: summary.notification_templates_created },
					{ label: m.nav_notifications(), value: summary.notifications_created },
					{ label: m.backup_page_row_tags_created(), value: summary.tags_created },
					{ label: m.backup_page_row_tags_reused(), value: summary.tags_reused },
					...(summary.monitor_groups_created !== undefined
						? [{ label: m.backup_summary_groups_created(), value: summary.monitor_groups_created }]
						: []),
					{ label: m.nav_monitors(), value: summary.monitors_created },
					{ label: m.backup_page_row_monitor_tags(), value: summary.monitor_tags_created },
					{ label: m.backup_page_row_monitor_notifications(), value: summary.monitor_notifications_created },
					...(summary.group_notifications_created !== undefined
						? [{ label: m.backup_summary_group_notifications_created(), value: summary.group_notifications_created }]
						: []),
					{ label: m.nav_status_pages(), value: summary.status_pages_created },
					{ label: m.backup_page_row_status_page_monitors(), value: summary.status_page_monitors_created },
					{ label: m.backup_page_row_cnames(), value: summary.status_page_cnames_created },
					{ label: m.nav_incidents(), value: summary.incidents_created },
					{ label: m.backup_page_row_maintenance_windows(), value: summary.maintenance_windows_created },
					{ label: m.backup_page_row_maintenance_monitors(), value: summary.maintenance_monitors_created },
					...(summary.probes_created !== undefined
						? [{ label: m.backup_summary_probes_created(), value: summary.probes_created }]
						: []),
					...(summary.probes_reused !== undefined
						? [{ label: m.backup_summary_probes_reused(), value: summary.probes_reused }]
						: []),
					...(summary.monitor_probe_sets_restored !== undefined
						? [{ label: m.backup_summary_probe_sets_restored(), value: summary.monitor_probe_sets_restored }]
						: []),
					...(summary.incident_updates_created !== undefined
						? [{ label: m.backup_summary_incident_updates_created(), value: summary.incident_updates_created }]
						: []),
					...(summary.escalation_policies_created !== undefined
						? [{ label: m.backup_page_escalation_policies(), value: summary.escalation_policies_created }]
						: []),
					...(summary.escalation_assignments_created !== undefined
						? [{ label: m.backup_summary_escalation_assignments_created(), value: summary.escalation_assignments_created }]
						: []),
					...(summary.probe_alert_channels_restored !== undefined
						? [{ label: m.backup_page_probe_alert_channels(), value: summary.probe_alert_channels_restored }]
						: []),
					...(summary.probe_connection_alerts_restored !== undefined
						? [{ label: m.backup_page_probe_connection_alerts(), value: summary.probe_connection_alerts_restored }]
						: [])
				]
			: []
	);

	const primaryBtn =
		'inline-flex items-center gap-2 rounded-lg bg-primary px-4 py-2 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60';
	const secondaryBtn =
		'inline-flex items-center gap-2 rounded-lg border border-border bg-surface px-4 py-2 text-sm font-medium text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-60';
</script>

{#snippet notIncludedList(items: BackupNotIncluded[])}
	<h3 class="text-sm font-medium">{m.backup_page_not_included_heading({ count: items.length })}</h3>
	<ul class="mt-2 max-h-48 space-y-1 overflow-y-auto text-xs text-muted-foreground">
		{#each items as item}
			<li class="rounded border border-border/60 px-2 py-1">
				<span class="font-medium text-foreground">{item.kind}</span>
				{#if item.count}
					({item.count})
				{/if}
				{#if item.name}
					· {item.name}
				{/if}
				— {item.reason}
			</li>
		{/each}
	</ul>
{/snippet}

{#snippet itemList(heading: string, items: ImportSkipped[])}
	<h3 class="text-sm font-medium">{heading}</h3>
	<ul class="mt-2 max-h-48 space-y-1 overflow-y-auto text-xs text-muted-foreground">
		{#each items as item}
			<li class="rounded border border-border/60 px-2 py-1">
				<span class="font-medium text-foreground">{item.kind}</span>
				{#if item.name}
					· {item.name}
				{/if}
				— {item.reason}
			</li>
		{/each}
	</ul>
{/snippet}

<svelte:head>
	<title>{m.app_name()} · {m.nav_backup()}</title>
</svelte:head>

<div class="space-y-6">
	<div>
		<h1 class="text-2xl font-semibold tracking-tight">{m.nav_backup()}</h1>
		<p class="mt-1 text-sm text-muted-foreground">
			{m.backup_page_subtitle()}
		</p>
	</div>

	<!-- Secrets warning -->
	<div
		class="flex gap-3 rounded-xl border border-warning/30 bg-warning/10 px-4 py-3 text-sm text-foreground"
		role="alert"
	>
		<AlertTriangle class="mt-0.5 h-5 w-5 shrink-0 text-warning" />
		<div>
			<p class="font-medium">{m.backup_page_secrets_warning_title()}</p>
			<p class="mt-1 text-muted-foreground">
				{m.backup_page_secrets_warning_body()}
			</p>
		</div>
	</div>

	<!-- Export -->
	<section class="rounded-xl border border-border bg-surface/60 p-5 shadow-sm">
		<div class="flex items-start gap-3">
			<div class="grid h-10 w-10 place-items-center rounded-lg border border-border bg-elevated">
				<Download class="h-5 w-5 text-primary" />
			</div>
			<div class="min-w-0 flex-1">
				<h2 class="font-semibold">{m.backup_page_export_heading()}</h2>
				<p class="mt-1 text-sm text-muted-foreground">
					{m.backup_page_export_description()}
				</p>
				<p class="mt-2 text-sm text-muted-foreground">
					{m.backup_page_export_excludes()}
				</p>
				<button
					type="button"
					class="{primaryBtn} mt-4"
					disabled={exporting}
					onclick={downloadBackup}
				>
					<Download class="h-4 w-4" />
					{exporting ? m.backup_page_exporting() : m.backup_page_download_backup()}
				</button>
				{#if exportNotIncluded.length}
					<div class="mt-4" role="status">
						{@render notIncludedList(exportNotIncluded)}
					</div>
				{/if}
			</div>
		</div>
	</section>

	<!-- Import -->
	<section class="rounded-xl border border-border bg-surface/60 p-5 shadow-sm">
		<div class="flex items-start gap-3">
			<div class="grid h-10 w-10 place-items-center rounded-lg border border-border bg-elevated">
				<Upload class="h-5 w-5 text-primary" />
			</div>
			<div class="min-w-0 flex-1 space-y-4">
				<div>
					<h2 class="font-semibold">{m.backup_page_import_heading()}</h2>
					<p class="mt-1 text-sm text-muted-foreground">
						{m.backup_page_import_description()}
					</p>
				</div>

				<label
					ondragover={(e) => {
						e.preventDefault();
						dragActive = true;
					}}
					ondragleave={() => (dragActive = false)}
					ondrop={onDropFile}
					class="flex cursor-pointer flex-col items-center justify-center gap-2 rounded-lg border border-dashed px-4 py-6 text-sm text-muted-foreground transition-colors {dragActive
						? 'border-primary bg-primary/10 text-foreground'
						: 'border-border bg-background/40 hover:border-primary/40 hover:bg-primary/5'}"
				>
					<FileJson class="h-6 w-6" />
					<span>{m.backup_drop_hint()}</span>
					<input type="file" accept="application/json,.json" class="hidden" onchange={onFileSelected} />
				</label>

				<div>
					<label for="backup-json" class="mb-1.5 block text-xs font-medium text-muted-foreground">
						{m.backup_page_or_paste_json()}
					</label>
					<textarea
						id="backup-json"
						class="min-h-[140px] w-full rounded-lg border border-border bg-background px-3 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
						placeholder={'{\n  "version": 1,\n  ...\n}'}
						bind:value={pasteJSON}
						oninput={handlePasteInput}
					></textarea>
					{#if parseError}
						<p class="mt-1.5 text-sm text-destructive" role="alert">{parseError}</p>
					{/if}
					<button
						type="button"
						class="{secondaryBtn} mt-3"
						disabled={!pasteJSON.trim() || importing}
						onclick={prepareImportFromText}
					>
						<Upload class="h-4 w-4" />
						{m.backup_page_review_import()}
					</button>
				</div>
			</div>
		</div>
	</section>

	<!-- Confirm step -->
	{#if confirmImport && pendingDoc}
		<section
			bind:this={confirmEl}
			class="rounded-xl border border-primary/30 bg-primary/5 p-5 shadow-sm"
		>
			<h2 class="font-semibold">{m.backup_page_confirm_import_heading()}</h2>
			<p class="mt-1 text-sm text-muted-foreground">
				{m.backup_page_confirm_import_body()}
			</p>
			{#if review}
				{@const entries = Object.entries(review.counts)}
				{@const nonZero = entries.filter(([, count]) => count > 0)}
				{@const zeroCount = entries.length - nonZero.length}
				{@const shownEntries = showZeroCounts || nonZero.length === 0 ? entries : nonZero}
				<p class="mt-3 text-sm">
					{m.backup_page_review_version({ version: review.version })}
				</p>
				<p class="mt-1 text-xs text-muted-foreground">
					{m.backup_page_review_validation_scope()}
				</p>
				<dl
					class="mt-3 grid gap-2 sm:grid-cols-2"
					data-testid="backup-review-counts"
				>
					{#each shownEntries as [key, count] (key)}
						<div class="flex justify-between gap-3 text-sm">
							<dt>{collectionLabels[key as BackupCollection]}</dt>
							<dd class="tabular-nums">{count}</dd>
						</div>
					{/each}
				</dl>
				{#if zeroCount > 0 && nonZero.length > 0}
					<button
						type="button"
						onclick={() => (showZeroCounts = !showZeroCounts)}
						class="mt-2 text-xs font-medium text-muted-foreground underline underline-offset-2 hover:text-foreground"
					>
						{showZeroCounts
							? m.backup_summary_hide_empty()
							: m.backup_summary_show_empty({ count: zeroCount })}
					</button>
				{/if}
				{#if review.total === 0}<p class="mt-3 text-sm">
						{m.backup_page_no_objects()}
					</p>{/if}
				{#if review.notIncluded.length}
					<div class="mt-4">{@render notIncludedList(review.notIncluded)}</div>
				{/if}
			{/if}
			<div class="mt-4 flex flex-wrap gap-2">
				<button type="button" class={primaryBtn} disabled={importing || !review?.total} onclick={runImport}>
					{importing ? m.backup_page_importing() : m.backup_page_confirm_import_button()}
				</button>
				<button type="button" class={secondaryBtn} disabled={importing} onclick={cancelImport}>
					{m.btn_cancel()}
				</button>
			</div>
		</section>
	{/if}

	<!-- Result summary -->
	{#if summary}
		<section class="rounded-xl border border-border bg-surface/60 p-5 shadow-sm">
			<div class="mb-3 flex items-center gap-2">
				<CheckCircle2 class="h-5 w-5 text-success" />
				<h2 class="font-semibold">{m.backup_page_import_result_heading()}</h2>
			</div>
			<div class="grid grid-cols-2 gap-2 sm:grid-cols-3">
				{#each summaryRows as row}
					<div class="rounded-lg border border-border bg-background/50 px-3 py-2">
						<div class="text-xs text-muted-foreground">{row.label}</div>
						<div class="text-lg font-semibold tabular-nums">{row.value}</div>
					</div>
				{/each}
			</div>
			{#if summary.skipped?.length}
				<div class="mt-4">
					{@render itemList(m.backup_page_skipped_heading({ count: summary.skipped.length }), summary.skipped)}
				</div>
			{/if}
			{#if summary.adjusted?.length}
				<div class="mt-4">
					{@render itemList(m.backup_page_adjusted_heading({ count: summary.adjusted.length }), summary.adjusted)}
				</div>
			{/if}
			{#if summary.not_included?.length}
				<div class="mt-4">{@render notIncludedList(summary.not_included)}</div>
			{/if}
		</section>
	{/if}
</div>
