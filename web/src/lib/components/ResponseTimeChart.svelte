<!--
  @component
  Full-size response time chart (Uptime Kuma style):
  min/max whiskers, average line, range selector, downtime markers, hover tooltip.
  Chart buckets and downtime intervals come from the Go chart_aggregate API.
-->
<script lang="ts">
	import { LayerCake, Svg, Html } from 'layercake';
	import { scaleTime, scaleUtc, scaleLinear } from 'd3-scale';
	import { timeFormat, utcFormat } from 'd3-time-format';
	import {
		advanceChartWindowEnd,
		chartTimeDomain,
		type DowntimeInterval,
		uniqueKeys,
	} from '#lib/utils/chart.js';
	import Line from './charts/Line.svelte';
	import Area from './charts/Area.svelte';
	import RangeBars from './charts/RangeBars.svelte';
	import AxisX from './charts/AxisX.svelte';
	import AxisY from './charts/AxisY.svelte';
	import Grid from './charts/Grid.svelte';
	import Points from './charts/Points.svelte';
	import DowntimeMarkers from './charts/DowntimeMarkers.svelte';
	import ChartHoverLayer from './charts/ChartHoverLayer.svelte';
	import ChartTooltip, {
		type TooltipPoint,
	} from './charts/ChartTooltip.svelte';
	import PlotClip from './charts/PlotClip.svelte';
	import RegionLines from './charts/RegionLines.svelte';
	import RegionHover from './charts/RegionHover.svelte';
	import { MAX_REGION_LINES, regionAverage, type RegionSeries } from '#lib/region-series.js';
	import ChartRangePicker from './ChartRangePicker.svelte';
	import { rangeKey, type ChartCoverage, type ChartRange, type ChartZone } from '#lib/chart-range.js';
	import LoadErrorNotice from '#lib/components/LoadErrorNotice.svelte';
	import * as m from '#lib/paraglide/messages.js';

	export interface ChartBucket {
		time: string;
		min: number;
		avg: number;
		max: number;
	}

	export interface ChartPayload {
		buckets: ChartBucket[];
		downtime_intervals: Array<{ start: string; end: string }>;
		unknown_intervals?: Array<{ start: string; end: string }>;
		/** Section-7.2 markers: overall charts carry no measured latency. */
		scope?: "local" | "overall" | "regional";
		latency_available?: boolean;
		coverage?: ChartCoverage;
		/** Overall view of several regions: each region's own response times. */
		regions?: RegionSeries[];
	}

	interface Props {
		chart: ChartPayload | null;
		selectedHours?: number;
		range?: ChartRange | null;
		zone?: ChartZone;
		onRangeChange?: (range: ChartRange, zone: ChartZone) => void;
		loading?: boolean;
		/**
		 * When false, the range dropdown is hidden and the chart is a fixed window
		 * (selectedHours). Public status pages use this: backend embeds a fixed 24h
		 * series with no range API.
		 */
		showRangeSelector?: boolean;
		/** Optional region picker rendered in the header (latency selection). */
		regionPicker?: import('svelte').Snippet;
		/** Set when the last load failed: shown with a Retry, never as "no data". */
		loadError?: string | null;
		onRetry?: () => void;
	}

	let {
		chart,
		selectedHours = 24,
		range,
		zone = "local",
		onRangeChange,
		loading = false,
		showRangeSelector = true,
		regionPicker,
		loadError = null,
		onRetry,
	}: Props = $props();

	/** True when the response deliberately carries no measured latency (overall). */
	const latencyUnavailable = $derived(chart?.latency_available === false);

	let hoverPoint = $state<TooltipPoint | null>(null);

	const regions = $derived(chart?.regions ?? []);
	const drawnRegions = $derived(regions.slice(0, MAX_REGION_LINES));
	const regionPoints = $derived(drawnRegions.flatMap((region) => region.points ?? []));

	const chartData = $derived.by(() => {
		if (!chart?.buckets?.length) return [];
		return chart.buckets
			.map((b) => ({
				time: new Date(b.time),
				value: Math.round(b.avg),
				min: Math.round(b.min),
				max: Math.round(b.max),
			}))
			.filter((point) => Number.isFinite(point.time.getTime()))
			.sort((a, b) => a.time.getTime() - b.time.getTime());
	});

	const downtimeIntervals = $derived.by((): DowntimeInterval[] => {
		if (!chart?.downtime_intervals?.length) return [];
		return chart.downtime_intervals
			.map((iv) => ({
				start: new Date(iv.start),
				end: new Date(iv.end),
			}))
			.filter((iv) => Number.isFinite(iv.start.getTime()) && Number.isFinite(iv.end.getTime()));
	});

	const unknownIntervals = $derived.by((): DowntimeInterval[] => {
		if (!chart?.unknown_intervals?.length) return [];
		return chart.unknown_intervals
			.map((iv) => ({
				start: new Date(iv.start),
				end: new Date(iv.end),
			}))
			.filter((iv) => Number.isFinite(iv.start.getTime()) && Number.isFinite(iv.end.getTime()));
	});

	/**
	 * Rolling window end. `chartTimeDomain`'s `now` default is not reactive
	 * state, so the axis end is tracked explicitly and advances alongside
	 * accepted chart responses — a frozen end pushed new buckets and DOWN/
	 * UNKNOWN intervals outside the domain on long-open pages (GitHub #62).
	 */
	const selectedWindow = $derived(range === undefined ? { hours: selectedHours } : range);
	const absolute = $derived(selectedWindow && "from" in selectedWindow ? selectedWindow : null);
	const hours = $derived.by(() => {
		if (absolute) return (Date.parse(absolute.to) - Date.parse(absolute.from)) / 3_600_000;
		return selectedWindow && "hours" in selectedWindow ? selectedWindow.hours : selectedHours;
	});
	let windowEndMs = $state<number | null>(null);
	// Plain mirror of the state above. The effect compares against this mirror
	// and only writes windowEndMs; it must never read windowEndMs. Reading it made
	// the write a dependency, so each write re-ran the effect with a later
	// Date.now() and wrote again. On a page where one pass took over 1 ms (a day
	// of heartbeats), that never settled and Svelte aborted the page with
	// effect_update_depth_exceeded, which rendered as the "500 Unexpected error"
	// page (#195).
	let lastWindowEndMs: number | null = null;
	$effect(() => {
		const payload = chart;
		if (!payload || absolute) return;
		const next = advanceChartWindowEnd(lastWindowEndMs, Date.now(), payload);
		if (next === lastWindowEndMs) return;
		lastWindowEndMs = next;
		windowEndMs = next;
	});

	// The range control is a promise: "24h" always means a 24-hour axis. A young
	// monitor therefore occupies only the recent part of the plot instead of
	// making a few minutes look like a full day.
	const xDomain = $derived<[Date, Date]>(
		absolute
			? [new Date(absolute.from), new Date(absolute.to)]
			: chartTimeDomain(hours, new Date(windowEndMs ?? Date.now())),
	);

	/** Y domain from max ping (not just avg) so min/max whiskers stay in-bounds. */
	const yDomain = $derived.by((): [number, number] => {
		if (chartData.length === 0 && regionPoints.length === 0) return [0, 100];
		let peak = 0;
		for (const point of regionPoints) peak = Math.max(peak, point.value);
		for (const d of chartData) {
			peak = Math.max(peak, d.max, d.value, d.min);
		}
		// Headroom so stroke/markers never clip the top.
		const top = peak <= 0 ? 100 : peak * 1.12;
		return [0, top];
	});

	const dateFormat = $derived(zone === "utc" ? utcFormat : timeFormat);
	const xTickFormat = $derived(dateFormat(hours <= 6 ? '%H:%M' : hours <= 24 ? '%d %b · %H:%M' : '%d %b'));
	const displayTime = $derived(dateFormat(zone === "utc" ? '%Y-%m-%d %H:%M:%S UTC' : '%Y-%m-%d %H:%M:%S %Z'));
	const presetLabel = $derived(hours === 168 ? "1w" : hours + "h");
	const selectedRange = $derived(absolute
		? displayTime(new Date(absolute.from)) + " – " + displayTime(new Date(absolute.to))
		: presetLabel);
	const extrema = $derived.by(() => {
		if (!absolute || !chartData.length) return null;
		return chartData.reduce((result, bucket) => ({
			min: Math.min(result.min, bucket.min), max: Math.max(result.max, bucket.max),
		}), { min: Infinity, max: -Infinity });
	});

	/** Band positions for the intervals-only (no latency) mode, in percent. */
	const intervalBands = $derived.by((): Array<{
		kind: 'down' | 'unknown';
		left: number;
		width: number;
	}> => {
		const [from, to] = xDomain;
		const span = to.getTime() - from.getTime();
		if (span <= 0) return [];
		const bands: Array<{ kind: 'down' | 'unknown'; left: number; width: number }> = [];
		const push = (kind: 'down' | 'unknown', iv: DowntimeInterval) => {
			const start = Math.max(iv.start.getTime(), from.getTime());
			const end = Math.min(iv.end.getTime(), to.getTime());
			if (end <= start) return;
			bands.push({
				kind,
				left: ((start - from.getTime()) / span) * 100,
				width: ((end - start) / span) * 100,
			});
		};
		for (const iv of downtimeIntervals) push('down', iv);
		for (const iv of unknownIntervals) push('unknown', iv);
		return bands;
	});

	// Bands from same-second intervals share kind+left (#131).
	const intervalBandKeys = $derived(uniqueKeys(intervalBands, (band) => `${band.kind}:${band.left}`));
</script>

<section class="overflow-hidden rounded-xl border border-border bg-card" aria-busy={loading}>
	<div class="flex flex-wrap items-start justify-between gap-4 border-b border-border/80 px-4 py-4 sm:px-5">
		<div>
			<div class="flex flex-wrap items-center gap-x-4 gap-y-2">
				<h3 class="text-sm font-semibold tracking-tight">
					{m.monitor_detail_chart_title()}
				</h3>
				{#if chart || (!loading && !loadError)}
					<p class="text-xs tabular-nums text-muted-foreground">
						{regions.length
							? selectedRange
							: m.monitor_detail_chart_intervals({
									count: chartData.length,
									range: selectedRange,
								})}
					</p>
					{#if showRangeSelector && !absolute && range}
						<span class="text-xs text-muted-foreground">{m.chart_live_range({ range: zone === "utc" ? "UTC" : Intl.DateTimeFormat().resolvedOptions().timeZone })}</span>
					{/if}
				{/if}
			</div>
			{#if regions.length}
				<ul class="mt-2 flex flex-wrap items-center gap-x-5 gap-y-1.5 text-xs" data-testid="region-legend">
					{#each drawnRegions as region (region.id)}
						{@const average = regionAverage(region)}
						<li class="inline-flex items-center gap-2">
							<span class="h-0.5 w-4 rounded-full" style:background-color={region.color}></span>
							<span>{region.name}</span>
							<span class="tabular-nums text-muted-foreground">
								{region.loading
									? m.loading()
									: region.points === null
									? m.monitor_detail_chart_region_failed()
									: average === null
										? m.monitor_detail_chart_region_empty()
										: m.monitor_detail_chart_region_average({ value: average })}
							</span>
						</li>
					{/each}
					{#if downtimeIntervals.length}
						<li class="inline-flex items-center gap-2 text-muted-foreground">
							<span class="h-3 w-3 rounded-sm bg-danger/25"></span>
							{m.monitor_detail_chart_overall_down()}
						</li>
					{/if}
				</ul>
				{#if regions.length > MAX_REGION_LINES}
					<p class="mt-1.5 text-xs text-muted-foreground">
						{m.monitor_detail_chart_more_regions({ count: regions.length - MAX_REGION_LINES })}
					</p>
				{/if}
			{:else if chartData.length > 1}
				<div class="mt-2 flex items-center gap-4 text-[11px] text-muted-foreground">
					<span class="inline-flex items-center gap-1.5">
						<span class="inline-block h-2.5 w-[3px] rounded-full bg-success/35"></span>
						{m.monitor_detail_chart_range()}
					</span>
					<span class="inline-flex items-center gap-1.5">
						<span class="inline-block h-0.5 w-3 rounded-full bg-success"></span>
						{m.monitor_detail_chart_average()}
					</span>
				</div>
			{/if}
		</div>
		{#if loading || showRangeSelector}
			<div class="flex items-center gap-2">
				{#if regionPicker}
					{@render regionPicker()}
				{/if}
				{#if loading}
					<span class="text-[11px] text-muted-foreground">
						{m.monitor_detail_chart_updating()}
					</span>
				{/if}
				{#if showRangeSelector && onRangeChange}
					{#key rangeKey(selectedWindow) + zone}
						<ChartRangePicker range={selectedWindow} {zone} onChange={onRangeChange} />
					{/key}
				{/if}
			</div>
		{/if}
	</div>

	{#if absolute && chart?.coverage}
		<p class="mx-4 mt-3 text-xs text-muted-foreground sm:mx-5" data-testid="chart-coverage">
			{#if chart.coverage.first_at && chart.coverage.last_at}
				{m.chart_recorded_extent({ from: displayTime(new Date(chart.coverage.first_at)), to: displayTime(new Date(chart.coverage.last_at)) })}
				{#if Date.parse(chart.coverage.first_at) > Date.parse(absolute.from) || Date.parse(chart.coverage.last_at) < Date.parse(absolute.to)}
					{m.chart_partial_coverage()}
				{/if}
			{:else}
				{m.chart_empty_coverage()}
			{/if}
			{#if chart.coverage.runs_truncated}{m.chart_runs_truncated()}{/if}
			{#if extrema}{m.chart_sample_extrema({ min: extrema.min, max: extrema.max })}{/if}
		</p>
	{/if}

	{#if loadError}
		<LoadErrorNotice message={loadError} {onRetry} class="mx-4 mt-3 sm:mx-5" />
	{/if}
	{#if regionPoints.length}
		<div
			class="chart-container mx-2 my-3 transition-opacity duration-200 sm:mx-4"
			class:opacity-50={loading}
			data-testid="region-chart"
		>
			<LayerCake
				data={regionPoints}
				x="time"
				y="value"
				xScale={zone === "utc" ? scaleUtc() : scaleTime()}
				yScale={scaleLinear()}
				xDomain={xDomain as unknown as [number, number]}
				yDomain={yDomain}
				yNice
				padding={{ top: 16, right: 16, bottom: 32, left: 48 }}
			>
				<Svg titleText={m.monitor_detail_chart_title()}>
					<Grid ticks={5} />
					<PlotClip>
						<DowntimeMarkers intervals={unknownIntervals} fill="var(--color-muted-foreground)" opacity={0.1} />
						<DowntimeMarkers intervals={downtimeIntervals} opacity={0.1} />
						<RegionLines regions={drawnRegions} />
					</PlotClip>
					<AxisX format={xTickFormat} ticks={4} snapLabels />
					<AxisY ticks={5} />
				</Svg>
				<Html>
					<RegionHover regions={drawnRegions} formatDateTime={displayTime} />
				</Html>
			</LayerCake>
		</div>
	{:else if latencyUnavailable || (!chartData.length && unknownIntervals.length > 0)}
		<div class="mx-2 my-3 sm:mx-4" data-testid={latencyUnavailable ? "overall-intervals" : "chart-intervals"}>
			<div class="relative h-16 w-full overflow-hidden rounded-lg border border-border bg-muted/30">
				{#each intervalBands as band, i (intervalBandKeys[i])}
					<div
						class="absolute top-0 h-full"
						class:bg-danger={band.kind === 'down'}
						class:bg-muted-foreground={band.kind === 'unknown'}
						class:opacity-25={band.kind === 'unknown'}
						class:opacity-70={band.kind === 'down'}
						style:left={`${band.left}%`}
						style:width={`${band.width}%`}
					></div>
				{/each}
			</div>
			{#if latencyUnavailable}<p class="mt-3 text-center text-sm text-muted-foreground" data-testid="latency-unavailable-hint">
				{regions.length ? m.monitor_detail_chart_no_data() : m.monitor_detail_chart_latency_unavailable()}
			</p>{:else}<p class="mt-3 text-center text-sm text-muted-foreground">{m.monitor_detail_chart_insufficient()}</p>{/if}
		</div>
	{:else if chartData.length > 0}
		<div
			class="chart-container mx-2 my-3 transition-opacity duration-200 sm:mx-4"
			class:opacity-50={loading}
			data-testid="response-chart"
		>
			<LayerCake
				data={chartData}
				x="time"
				y="value"
				xScale={zone === "utc" ? scaleUtc() : scaleTime()}
				yScale={scaleLinear()}
				xDomain={xDomain as unknown as [number, number]}
				yDomain={yDomain}
				yNice
				padding={{ top: 16, right: 16, bottom: 32, left: 48 }}
			>
				<!-- titleText is LayerCake v9+ a11y API (was `title` on Svg). -->
				<Svg titleText="Response time chart">
					<Grid ticks={5} />
					<PlotClip>
						<DowntimeMarkers intervals={unknownIntervals} fill="var(--color-muted-foreground)" opacity={0.16} />
						<DowntimeMarkers intervals={downtimeIntervals} />
						<RangeBars y0="min" y1="max" stroke="var(--color-success)" />
						<Area fill="var(--color-success)" opacity={0.5} linear />
						<Line stroke="var(--color-success)" strokeWidth={2} linear />
						<!-- A path needs 2+ points to paint. Dot a sparse series so a
						     monitor whose samples all land in one bucket still shows up. -->
						{#if chartData.length <= 2}
							<Points fill="var(--color-success)" r={3.5} />
						{/if}
					</PlotClip>
					<AxisX format={xTickFormat} ticks={4} snapLabels />
					<AxisY ticks={5} />
				</Svg>
				<Html>
					<ChartHoverLayer bind:hoverPoint hitRadius={24} />
					<ChartTooltip point={hoverPoint} formatDateTime={showRangeSelector ? displayTime : undefined} />
				</Html>
			</LayerCake>
		</div>
	{:else if downtimeIntervals.length > 0}
		<div
			class="mt-3 rounded-lg border border-danger/20 bg-danger/5 px-4 py-6 text-center text-sm"
			data-testid="downtime-markers"
		>
			<span class="text-danger">
				{downtimeIntervals.length === 1
					? m.monitor_detail_chart_downtime_one()
					: m.monitor_detail_chart_downtime_many({ count: downtimeIntervals.length })}
			</span>
			<p class="mt-1 text-muted-foreground">
				{m.monitor_detail_chart_insufficient()}
			</p>
		</div>
	{:else if loading}
		<div class="mx-4 my-6 h-32 animate-pulse rounded-lg bg-muted/60" aria-hidden="true"></div>
	{:else if !loadError}
		<p class="mt-6 py-16 text-center text-sm text-muted-foreground">
			{m.monitor_detail_chart_no_data()}
		</p>
	{:else}
		<div class="py-12"></div>
	{/if}
</section>

<style>
	.chart-container {
		position: relative;
		height: 280px;
		overflow: hidden;
		border-radius: 0.5rem;
	}

	.chart-container :global(.layercake-container) {
		position: absolute !important;
		inset: 0;
		width: 100% !important;
		height: 100% !important;
		overflow: hidden;
	}

	.chart-container :global(svg) {
		overflow: hidden;
		display: block;
	}
</style>
