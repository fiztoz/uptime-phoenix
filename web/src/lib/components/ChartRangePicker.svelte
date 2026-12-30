<script lang="ts">
  import { untrack } from "svelte";
  import Select from "#lib/components/Select.svelte";
  import * as m from "#lib/paraglide/messages.js";
  import {
    chartPresets,
    formatChartInput,
    isValidSpan,
    parseChartInput,
    type ChartRange,
    type ChartZone,
  } from "#lib/chart-range.js";

  let {
    range,
    zone,
    onChange,
  }: {
    range: ChartRange | null;
    zone: ChartZone;
    onChange: (range: ChartRange, zone: ChartZone) => void;
  } = $props();

  let editing = $state(untrack(() => !range || "from" in range));
  let draftZone = $state<ChartZone>(untrack(() => zone));
  const initial = untrack(() => {
    if (range && "from" in range)
      return [new Date(range.from), new Date(range.to)];
    const end = new Date();
    end.setSeconds(0, 0);
    return [new Date(+end - (range?.hours ?? 24) * 3_600_000), end];
  });
  let from = $state(untrack(() => formatChartInput(initial[0], zone)));
  let to = $state(untrack(() => formatChartInput(initial[1], zone)));
  let error = $state("");
  // Keep the exact instant when an existing link lands in a repeated local
  // hour. Only a newly entered ambiguous wall time needs disambiguation.
  let referenceFrom = initial[0];
  let referenceTo = initial[1];

  function fieldInstant(text: string, reference: Date): Date | null {
    const wall = parseChartInput(text, "utc");
    if (
      wall &&
      +wall === Date.parse(formatChartInput(reference, draftZone) + "Z")
    )
      return reference;
    return parseChartInput(text, draftZone);
  }
  const localName = Intl.DateTimeFormat().resolvedOptions().timeZone;

  function choose(mode: string) {
    if (mode === "custom") {
      editing = true;
      return;
    }
    editing = false;
    error = "";
    onChange({ hours: Number(mode) }, draftZone);
  }

  function changeZone(next: ChartZone) {
    const start = fieldInstant(from, referenceFrom);
    const end = fieldInstant(to, referenceTo);
    if (start) {
      referenceFrom = start;
      from = formatChartInput(start, next);
    }
    if (end) {
      referenceTo = end;
      to = formatChartInput(end, next);
    }
    draftZone = next;
    error = "";
    if (!editing && range) {
      onChange(range, next);
    }
  }

  function apply(event: SubmitEvent) {
    event.preventDefault();
    const start = fieldInstant(from, referenceFrom);
    const end = fieldInstant(to, referenceTo);
    if (!start || !end) {
      error = m.chart_time_invalid();
    } else if (!isValidSpan(start, end)) {
      error = m.chart_span_invalid();
    } else {
      error = "";
      onChange({ from: start.toISOString(), to: end.toISOString() }, draftZone);
    }
  }
</script>

<div class="flex flex-col items-start gap-3">
  <div class="flex flex-wrap items-center gap-2">
    <div class="w-36">
      <Select
        options={[
          ...chartPresets.map((h) => ({
            value: String(h),
            label: h === 168 ? "1w" : h + "h",
          })),
          { value: "custom", label: m.chart_absolute() },
        ]}
        value={editing
          ? "custom"
          : range && "hours" in range
            ? String(range.hours)
            : "custom"}
        onValueChange={choose}
        ariaLabel={m.chart_range_label()}
        size="sm"
        class="w-full"
      />
    </div>
    <label class="inline-flex items-center gap-2 text-xs text-muted-foreground">
      <span class="sr-only">{m.chart_timezone()}</span>
      <select
        class="h-8 rounded-lg border border-border bg-surface px-2.5 text-xs text-foreground transition-colors hover:border-border/80 focus:outline-none focus:ring-2 focus:ring-ring"
        aria-label={m.chart_timezone()}
        value={draftZone}
        onchange={(e) => changeZone(e.currentTarget.value as ChartZone)}
      >
        <option value="local">{localName} ({m.chart_browser_local()})</option>
        <option value="utc">UTC</option>
      </select>
    </label>
  </div>
  {#if editing}
    <form class="flex flex-wrap items-end gap-2 text-xs" onsubmit={apply}>
      <label class="grid gap-1">
        {m.chart_from()}
        <input
          class="rounded-md border border-border bg-surface px-2 py-1.5"
          type="datetime-local"
          step="0.001"
          bind:value={from}
          required
        />
      </label>
      <label class="grid gap-1">
        {m.chart_to()}
        <input
          class="rounded-md border border-border bg-surface px-2 py-1.5"
          type="datetime-local"
          step="0.001"
          bind:value={to}
          required
        />
      </label>
      <button
        class="rounded-md border border-border bg-surface px-3 py-1.5 font-medium"
        type="submit"
      >
        {m.chart_apply()}
      </button>
      {#if error}<p class="w-full text-danger" role="alert">{error}</p>{/if}
    </form>
  {/if}
</div>
