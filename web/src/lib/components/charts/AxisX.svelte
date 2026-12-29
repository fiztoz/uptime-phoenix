<!--
  @component
  Time axis for LayerCake charts using d3-scale time + d3-time-format.
-->
<script lang="ts">
  import { getLayerCakeContext } from "layercake";
  import type { ScaleTime } from "d3-scale";
  import { timeFormat } from "d3-time-format";
  import { uniqueKeys } from "#lib/utils/chart.js";

  interface Props {
    format?: (d: Date) => string;
    ticks?: number | Date[] | ((defaultTicks: Date[]) => Date[]);
    gridlines?: boolean;
    snapLabels?: boolean;
  }

  const k = getLayerCakeContext<{ x: ScaleTime<number, number> }>();

  let {
    format = timeFormat("%H:%M"),
    ticks = undefined,
    gridlines = false,
    snapLabels = true,
  }: Props = $props();

  // Only a label that would leave the chart moves inside it; pulling every first
  // and last label in made two of them touch on a phone.
  function textAnchor(x: number, sl: boolean) {
    if (sl) {
      if (x < 36) return "start";
      if (x > k.width - 36) return "end";
    }
    return "middle";
  }

  const tickVals = $derived.by(() => {
    let raw: Date[];
    if (Array.isArray(ticks)) raw = ticks;
    else if (typeof ticks === "function") raw = ticks(k.xScale.ticks());
    else if (typeof ticks === "number") {
      raw = k.xScale.ticks(ticks);
      // d3 may return more than asked for. Keep every label readable when narrow.
      const fit = Math.max(1, Math.floor(k.width / 84));
      const step = Math.ceil(raw.length / fit);
      if (step > 1) raw = raw.filter((_, i) => i % step === 0);
    }
    else raw = k.xScale.ticks();
    return (raw ?? []).filter(
      (d): d is Date => d instanceof Date && Number.isFinite(d.getTime()),
    );
  });

  const tickKeys = $derived(uniqueKeys(tickVals, (tick) => tick.getTime()));
  const yMax = $derived(
    Array.isArray(k.yRange) && k.yRange.length > 0 ? Math.max(...k.yRange) : 0,
  );
</script>

<g class="axis x-axis" class:snapLabels>
  {#each tickVals as tick, i (tickKeys[i])}
    <g
      class="tick tick-{i}"
      transform="translate({k.xScale(tick)},{yMax})"
    >
      {#if gridlines}
        <line class="gridline" x1="0" x2="0" y1={-k.height} y2="0" />
      {/if}
      <text x="0" y="0" dy="14" text-anchor={textAnchor(k.xScale(tick), snapLabels)}
        >{format(tick)}</text
      >
    </g>
  {/each}
</g>

<style>
  .tick {
    font-size: 10px;
  }

  .tick text {
    fill: var(--color-muted-foreground);
  }

  .tick .gridline {
    stroke: var(--color-border);
    stroke-dasharray: 2;
  }
</style>
