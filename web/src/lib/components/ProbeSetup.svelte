<script lang="ts">
  import ProbeFileCheck from "./ProbeFileCheck.svelte";
  import { onMount } from "svelte";
  import {
    errorCode,
    errorMessage,
    probesApi,
    type ProbeSetupProfile,
    type ProbeSetupReceipt,
  } from "#lib/api/probes.js";
  import {
    observeProbeSetup,
    probeSetupAddress,
    probeSetupPending,
    probeSetupSucceeded,
    type SetupOperation,
  } from "#lib/probe-setup.js";
  import * as m from "#lib/paraglide/messages.js";

  let { onclose, onactive }: { onclose: () => void; onactive: () => void } =
    $props();

  const inputClass =
    "w-full rounded-lg border border-border bg-surface px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-ring";
  const buttonClass =
    "rounded-lg border border-border px-4 py-2 text-sm hover:bg-accent disabled:opacity-60";
  const primaryClass =
    "rounded-lg bg-primary px-4 py-2 text-sm font-medium text-primary-foreground hover:bg-primary/90 disabled:opacity-60";

  let profile = $state<ProbeSetupProfile | null>(null);
  let loadingProfile = $state(true);
  let step = $state<"prepare" | "install" | "activate" | "active">("prepare");
  let host = $state("");
  let port = $state(22);
  let listenPort = $state(8443);
  let user = $state("root");
  let fingerprint = $state("");
  let password = $state("");
  let privateKey = $state("");
  let probeKey = $state("");
  let name = $state("");
  let location = $state("");
  let operationID = $state("");
  let resumeID = $state("");
  let showResume = $state(false);
  let busy = $state(false);
  let error = $state("");
  let receipt = $state<ProbeSetupReceipt | null>(null);
  let pending = $state<SetupOperation | null>(null);
  let prepared = $state(false);
  let mode = $state<"systemd" | "docker">("systemd");
  let receiptMode = $state<ProbeSetupReceipt["mode"]>();
  let lifetime: AbortController;

  onMount(() => {
    const controller = new AbortController();
    lifetime = controller;
    void loadProfile(controller.signal);
    return () => {
      controller.abort();
      password = "";
      privateKey = "";
    };
  });

  async function loadProfile(signal: AbortSignal) {
    try {
      profile = await probesApi.setupProfile(signal);
    } catch {
      // Older charts have no staged profile. Never fall back to guessed pins.
      if (!signal.aborted) profile = null;
    } finally {
      if (!signal.aborted) loadingProfile = false;
    }
  }

  async function inStep(work: () => Promise<void>) {
    if (busy || lifetime.signal.aborted) return;
    busy = true;
    error = "";
    try {
      await work();
    } catch (e) {
      if (!lifetime.signal.aborted)
        error = errorMessage(e, m.probes_setup_failed());
    } finally {
      if (!lifetime.signal.aborted) busy = false;
    }
  }

  function prepare(event: SubmitEvent) {
    event.preventDefault();
    const artifact = profile?.helper;
    if (!artifact) return;
    return inStep(async () => {
      const request = probesApi.bootstrapHost({
        ssh_address: probeSetupAddress(host, port),
        ssh_user: user.trim(),
        ssh_password: password,
        host_key_fingerprint: fingerprint.trim(),
        private_key: privateKey,
        helper_version: artifact.version,
        helper_architecture: artifact.architecture,
        helper_sha256: artifact.sha256,
        helper_size: artifact.size,
      });
      password = "";
      privateKey = "";
      const result = await request;
      if (lifetime.signal.aborted) return;
      if (result.status !== "verified")
        throw new Error(m.probes_setup_failed());
      prepared = true;
      step = "install";
    });
  }

  async function poll(kind: SetupOperation, first: ProbeSetupReceipt) {
    const signal = lifetime.signal;
    if (signal.aborted) return;
    const id = operationID;
    if (kind === "install") receiptMode = first.mode;
    const final = await observeProbeSetup(
      first,
      (s) =>
        kind === "install"
          ? probesApi.installStatus(id, s)
          : probesApi.activationStatus(id, s),
      (next) => (receipt = next),
      signal,
    );
    if (!probeSetupSucceeded(kind, final)) {
      if (!probeSetupPending(final))
        error = final.error?.message || m.probes_setup_failed();
      return;
    }
    pending = null;
    if (kind === "install") {
      listenPort = final.listen_port ?? 8443;
      receipt = null;
      step = "activate";
    } else {
      step = "active";
      onactive();
    }
  }

  function install(event: SubmitEvent) {
    event.preventDefault();
    if (!profile || pending) return;
    const { runtime, image } = profile;
    const selection =
      mode === "systemd"
        ? {
            mode,
            binary_version: runtime.version,
            binary_architecture: runtime.architecture,
            binary_sha256: runtime.sha256,
            binary_size: runtime.size,
          }
        : image && {
            mode,
            image_repository: image.repository,
            image_version: image.version,
            image_architecture: image.architecture,
            image_index_sha256: image.index_sha256,
            image_index_size: image.index_size,
          };
    if (!selection) return;
    return inStep(async () => {
      operationID ||= crypto.randomUUID();
      pending = "install";
      const request = probesApi.install({
        operation_id: operationID,
        ...selection,
        ...(listenPort !== 8443 && { listen_port: listenPort }),
        ssh_address: probeSetupAddress(host, port),
        ssh_user: "root",
        host_key_fingerprint: fingerprint.trim(),
        private_key: privateKey,
      });
      privateKey = "";
      await poll("install", await request);
    });
  }

  function activate(event: SubmitEvent) {
    event.preventDefault();
    if (!operationID || pending) return;
    return inStep(async () => {
      pending = "activation";
      const request = probesApi.activate(operationID, {
        private_key: privateKey,
        probe_key: probeKey.trim(),
        name: name.trim(),
        location: location.trim(),
        listen_port: listenPort,
      });
      privateKey = "";
      await poll("activation", await request);
    });
  }

  function checkStatus(event?: SubmitEvent) {
    event?.preventDefault();
    const id = event ? resumeID.trim().toLowerCase() : operationID;
    if (!id) return;
    return inStep(async () => {
      const signal = lifetime.signal;
      const knownID = operationID === id;
      let installReceipt: ProbeSetupReceipt;
      try {
        installReceipt = await probesApi.installStatus(id, signal);
      } catch (e) {
        // A transport failure during submission may have left no journal row.
        // Allow a deliberate retry using the same operation ID, not a new one.
        if (
          knownID &&
          pending === "install" &&
          errorCode(e) === "install_not_found"
        ) {
          pending = null;
          receipt = null;
        }
        throw e;
      }
      if (signal.aborted) return;
      operationID = id;
      showResume = false;
      password = "";
      privateKey = "";
      step = "install";
      pending = "install";
      await poll("install", installReceipt);
      if (signal.aborted || pending) return;
      pending = "activation";
      try {
        const activationReceipt = await probesApi.activationStatus(id, signal);
        if (signal.aborted) return;
        await poll("activation", activationReceipt);
      } catch (e) {
        if (errorCode(e) !== "activation_not_found") throw e;
        pending = null;
      }
    });
  }
</script>

<section
  class="space-y-4 rounded-xl border border-border bg-card p-5"
  aria-labelledby="probe-setup-heading"
  aria-busy={busy}
>
  <header class="flex flex-wrap items-start justify-between gap-3">
    <div>
      <h2 id="probe-setup-heading" class="text-base font-semibold">
        {m.probes_setup_title()}
      </h2>
      <p class="text-sm text-muted-foreground">{m.probes_setup_help()}</p>
    </div>
    <button type="button" class={buttonClass} disabled={busy} onclick={onclose}>
      {m.probes_setup_close()}
    </button>
  </header>
  <ol
    class="grid gap-2 text-sm sm:grid-cols-3"
    aria-label={m.probes_setup_title()}
  >
    {#each [["prepare", m.probes_setup_prepare()], ["install", m.probes_setup_install()], ["activate", m.probes_setup_activate()]] as [key, label], i (key)}
      <li
        aria-current={step === key ? "step" : undefined}
        class="rounded-lg border border-border px-3 py-2"
        class:bg-accent={step === key}
      >
        {i + 1}. {label}
      </li>
    {/each}
  </ol>

  {#if loadingProfile}
    <p role="status" class="text-sm text-muted-foreground">
      {m.probes_setup_profile_loading()}
    </p>
  {:else if profile}
    <p class="rounded-lg bg-surface px-3 py-2 text-sm">
      {m.probes_setup_profile({
        helper: profile.helper.version,
        runtime: profile.runtime.version,
        arch: profile.runtime.architecture,
      })}
    </p>
  {:else if step === "prepare" || (step === "install" && !pending)}
    <p role="alert" class="rounded-lg border border-border px-3 py-2 text-sm">
      {m.probes_setup_no_profile()}
    </p>
  {/if}

  {#if prepared && step === "install"}
    <p class="text-sm" role="status">{m.probes_bootstrap_done()}</p>
  {/if}
  {#if operationID}
    <div class="flex flex-wrap items-center gap-3 text-sm">
      <span>
        {m.probes_setup_operation()}
        <code class="break-all">{operationID}</code>
      </span>
      {#if receiptMode}
        <span>
          {receiptMode === "docker"
            ? m.probes_setup_mode_docker()
            : m.probes_setup_mode_systemd()}
        </span>
      {/if}
      {#if step !== "active"}
        <button
          type="button"
          class={buttonClass}
          disabled={busy}
          onclick={() => checkStatus()}
        >
          {m.probes_setup_check()}
        </button>
      {/if}
    </div>
  {/if}
  {#if operationID && receiptMode === "systemd" && (receipt || step === "activate" || step === "active")}
    {#key operationID}<ProbeFileCheck kind="install" id={operationID} />{/key}
  {/if}
  {#if receipt}
    <p role="status" class="text-sm">
      {m.probes_setup_status()}
      <code>{receipt.status}</code>{#if receipt.failed_phase}
        · <code>{receipt.failed_phase}</code>{/if}
    </p>
  {:else if busy}
    <p role="status" class="text-sm">{m.probes_setup_working()}</p>
  {/if}
  {#if error}
    <p role="alert" class="text-sm text-destructive">{error}</p>
  {/if}

  {#if step === "prepare" && !operationID}
    <div class="flex flex-wrap gap-3">
      {#if profile && !showResume}
        <button
          type="button"
          class={buttonClass}
          disabled={busy}
          onclick={() => {
            password = "";
            privateKey = "";
            error = "";
            step = "install";
          }}
        >
          {m.probes_setup_prepared()}
        </button>
      {/if}
      <button
        type="button"
        class={buttonClass}
        disabled={busy}
        aria-expanded={showResume}
        onclick={() => {
          password = "";
          privateKey = "";
          error = "";
          showResume = !showResume;
        }}
      >
        {m.probes_setup_resume()}
      </button>
    </div>
    {#if showResume}
      <form class="space-y-3" onsubmit={checkStatus}>
        <label class="block max-w-lg space-y-1 text-sm">
          {m.probes_setup_operation()}
          <input
            class={inputClass}
            bind:value={resumeID}
            spellcheck={false}
            required
            pattern={"[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}"}
          />
        </label>
        <button class={primaryClass} disabled={busy}>
          {m.probes_setup_check()}
        </button>
      </form>
    {/if}
  {/if}

  {#if !showResume && !pending && ((profile && (step === "prepare" || step === "install")) || step === "activate")}
    <form
      onsubmit={step === "prepare"
        ? prepare
        : step === "install"
          ? install
          : activate}
      autocomplete="off"
      class="space-y-4"
    >
      <fieldset disabled={busy} class="space-y-4">
        {#if step === "prepare" || step === "install"}
          <fieldset class="space-y-2 text-sm" disabled={!!operationID}>
            <legend class="font-medium">{m.probes_setup_mode()}</legend>
            <div class="flex flex-wrap gap-x-5 gap-y-2">
              <label class="inline-flex items-center gap-2">
                <input
                  type="radio"
                  name="probe-install-mode"
                  value="systemd"
                  bind:group={mode}
                />{m.probes_setup_mode_systemd()}
              </label>
              <label class="inline-flex items-center gap-2">
                <input
                  type="radio"
                  name="probe-install-mode"
                  value="docker"
                  bind:group={mode}
                  disabled={!profile?.image}
                  aria-describedby="probe-docker-help"
                />{m.probes_setup_mode_docker()}
              </label>
            </div>
            <p id="probe-docker-help" class="text-muted-foreground">
              {#if profile?.image}{m.probes_setup_docker_image({
                  image: profile.image.repository,
                  version: profile.image.version,
                  arch: profile.image.architecture,
                })}{:else}{m.probes_setup_docker_unavailable()}{/if}
            </p>
          </fieldset>
          <div class="grid gap-4 sm:grid-cols-2">
            <label class="space-y-1 text-sm">
              {m.probes_bootstrap_host()}
              <input
                class={inputClass}
                bind:value={host}
                required
                maxlength="253"
                placeholder="probe-host.example.com"
                spellcheck={false}
                readonly={prepared}
              />
            </label>
            <label class="space-y-1 text-sm">
              {m.probes_bootstrap_port()}
              <input
                class={inputClass}
                type="number"
                bind:value={port}
                min="1"
                max="65535"
                required
                readonly={prepared}
              />
            </label>
            {#if step === "install"}
              <label class="space-y-1 text-sm">
                {m.probes_setup_listen_port()}
                <input
                  class={inputClass}
                  type="number"
                  bind:value={listenPort}
                  min="1024"
                  max="65535"
                  required
                />
              </label>
            {/if}
            {#if step === "prepare"}
              <label class="space-y-1 text-sm">
                {m.probes_bootstrap_user()}
                <input
                  class={inputClass}
                  bind:value={user}
                  required
                  maxlength="64"
                  spellcheck={false}
                />
              </label>
              <label class="space-y-1 text-sm">
                {m.probes_bootstrap_password()}
                <input
                  class={inputClass}
                  type="password"
                  bind:value={password}
                  required
                  maxlength="1024"
                  autocomplete="new-password"
                />
              </label>
            {/if}
          </div>
          {#if step === "prepare"}<p class="text-sm text-muted-foreground">
              {m.probes_bootstrap_password_note()}
            </p>{/if}
          <label class="block space-y-1 text-sm">
            {m.probes_bootstrap_fingerprint()}
            <input
              class={inputClass}
              bind:value={fingerprint}
              required
              maxlength="50"
              placeholder="SHA256:…"
              spellcheck={false}
              readonly={prepared}
            />
            <span class="block text-muted-foreground">
              {m.probes_bootstrap_fingerprint_help()}
            </span>
          </label>
        {:else}
          <div class="grid gap-4 sm:grid-cols-3">
            <label class="space-y-1 text-sm">
              {m.probes_setup_probe_key()}<input
                class={inputClass}
                bind:value={probeKey}
                required
                maxlength="64"
                placeholder="edge-01"
                spellcheck={false}
              />
            </label>
            <label class="space-y-1 text-sm">
              {m.probes_setup_name()}<input
                class={inputClass}
                bind:value={name}
                required
                maxlength="128"
              />
            </label>
            <label class="space-y-1 text-sm">
              {m.probes_setup_location()}<input
                class={inputClass}
                bind:value={location}
                required
                maxlength="128"
              />
            </label>
          </div>
          <p class="text-sm text-muted-foreground">
            {m.probes_setup_network({ port: listenPort })}
          </p>
        {/if}
        <label class="block space-y-1 text-sm">
          {m.probes_bootstrap_private_key()}
          <textarea
            class={inputClass}
            bind:value={privateKey}
            required
            rows="4"
            maxlength="65536"
            spellcheck={false}
            autocapitalize="off"
            autocomplete="off"></textarea>
          <span class="block text-muted-foreground">
            {step === "prepare"
              ? m.probes_bootstrap_private_key_help()
              : m.probes_setup_same_key()}
          </span>
        </label>
        <button class={primaryClass} disabled={busy}>
          {step === "prepare"
            ? m.probes_setup_prepare()
            : step === "install"
              ? m.probes_setup_install()
              : m.probes_setup_activate()}
        </button>
      </fieldset>
    </form>
  {/if}
  {#if step === "active"}
    <p role="status" class="font-medium">{m.probes_setup_active()}</p>
  {/if}
</section>
