<!--
  @component
  Crosshair that follows the pointer to the nearest measured time and lists what
  every region measured then.
-->
<script lang="ts">
  import { getLayerCakeContext } from "layercake";
  import { readingsAt, type RegionSeries } from "#lib/region-series.js";
  import * as m from "#lib/paraglide/messages.js";

  let {
    regions,
    formatDateTime,
  }: { regions: RegionSeries[]; formatDateTime: (date: Date) => string } =
    $props();

  const k = getLayerCakeContext();

  const times = $derived(
    [
      ...new Set(
        regions.flatMap((region) =>
          (region.points ?? []).map((point) => point.time.getTime()),
        ),
      ),
    ].sort((a, b) => a - b),
  );
  let hovered = $state<Date | null>(null);
  const x = $derived(hovered ? (k.xScale(hovered) as number) : 0);
  const readings = $derived(hovered ? readingsAt(hovered, regions) : []);
  const flip = $derived(x > (k.width ?? 0) / 2);

  function handleMove(event: PointerEvent) {
    const box = (event.currentTarget as HTMLDivElement).getBoundingClientRect();
    const at = event.clientX - box.left;
    let nearest: number | null = null;
    let distance = Infinity;
    for (const time of times) {
      const gap = Math.abs((k.xScale(new Date(time)) as number) - at);
      if (gap < distance) [nearest, distance] = [time, gap];
    }
    hovered = nearest === null ? null : new Date(nearest);
  }
</script>

<!-- The legend and the region list hold the same values without a pointer. -->
<div
  class="absolute inset-0 cursor-crosshair"
  role="presentation"
  data-testid="region-hover"
  onpointermove={handleMove}
  onpointerdown={handleMove}
  onpointerleave={() => (hovered = null)}
></div>

{#if hovered}
  <div
    class="pointer-events-none absolute inset-y-0 w-px bg-muted-foreground/40"
    style:left="{x}px"
  ></div>
  {#each readings as reading (reading.series.id)}
    {#if reading.value !== null}
      <div
        class="pointer-events-none absolute h-2.5 w-2.5 -translate-x-1/2 -translate-y-1/2 rounded-full border-2 border-card"
        style:left="{x}px"
        style:top="{k.yScale(reading.value)}px"
        style:background-color={reading.series.color}
      ></div>
    {/if}
  {/each}
  <div
    class="pointer-events-none absolute top-1 z-10 min-w-44 rounded-md border border-border bg-elevated px-3 py-2 text-xs shadow-lg {flip
      ? '-translate-x-full'
      : ''}"
    style:left="{flip ? x - 12 : x + 12}px"
    data-testid="region-tooltip"
  >
    <div class="font-mono text-muted-foreground">{formatDateTime(hovered)}</div>
    <ul class="mt-1.5 space-y-1">
      {#each readings as reading (reading.series.id)}
        <li class="flex items-center gap-2">
          <span
            class="h-0.5 w-3 shrink-0 rounded-full"
            style:background-color={reading.series.color}
          ></span>
          <span class="mr-4">{reading.series.name}</span>
          <span class="ml-auto font-medium tabular-nums">
            {#if reading.down}<span class="text-danger"
                >{m.probes_status_down()}</span
              >{/if}
            {reading.value !== null
              ? `${Math.round(reading.value)} ms`
              : reading.down
                ? ""
                : "—"}
          </span>
        </li>
      {/each}
    </ul>
  </div>
{/if}
