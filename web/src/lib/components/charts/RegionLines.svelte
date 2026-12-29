<!--
  @component
  One response-time line per region, broken where a region has no checks.
-->
<script lang="ts">
  import { getLayerCakeContext } from "layercake";
  import { linearLine } from "#lib/utils/smooth.js";
  import { splitAtGaps, type RegionSeries } from "#lib/region-series.js";

  let { regions }: { regions: RegionSeries[] } = $props();

  const k = getLayerCakeContext();

  const lines = $derived(
    regions.map((region) => ({
      id: region.id,
      color: region.color,
      parts: splitAtGaps(region.points ?? [], region.down).map((part) =>
        part.map(
          (point) =>
            [k.xScale(point.time), k.yScale(point.value)] as [number, number],
        ),
      ),
    })),
  );
</script>

<g pointer-events="none">
  {#each lines.filter((line) => line.parts.length) as line (line.id)}
    <g data-testid="region-line" data-region={line.id}>
      {#each line.parts as part, i (i)}
        {#if part.length > 1}
          <path
            d={linearLine(part)}
            fill="none"
            stroke={line.color}
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
        {:else}
          <circle cx={part[0][0]} cy={part[0][1]} r="3" fill={line.color} />
        {/if}
      {/each}
    </g>
  {/each}
</g>
