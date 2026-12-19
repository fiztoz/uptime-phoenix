# F02 deployed-federation acceptance (opt-in)

This harness runs the deployed-cluster acceptance for issue #385. It deploys the
Helm chart into a throwaway single-node k3s cluster, with Calico as the only
NetworkPolicy enforcer. It then checks ECS and Kafka MCP federation in modes
`all` and `split`, through real ClusterIP Services and enforced policies.

**The receivers are fixtures, not real backends.** Each receiver is the
production `internal/http` handler of `ecs-phoenix-ext` at `381dba1` or
`kafka-phoenix-ext` at `204891a`. Each is compiled with a Go test overlay
(`scripts/testdata/federation/*_cluster_receiver_test.go`) and serves synthetic
in-memory snapshots:

- ECS reports 4096 used bytes.
- Kafka reports two clusters of 35 bytes each.

No ECS management API, Kafka broker, real credential or production backend is
contacted. This run therefore says nothing about live backend behaviour.

## Safety

- Run only as root on a **disposable** Linux host or VM that runs no other
  cluster. `provision-k3s-calico.sh` refuses to start if k3s or a containerd
  shim is already present.
- The cluster gets its own data directory, its own kubelet root, and a
  private kubeconfig (mode 0600) whose context is named after the run. Every
  script checks that context before acting, and the scripts never read the
  ambient `KUBECONFIG`.
- Namespaces are `f02-all`, `f02-split` and `f02-alien-<mode>`. Each carries
  the label `f02.run=<cluster>`, and teardown deletes only labelled namespaces.
  Teardown also:
  - stops only this run's k3s and shims;
  - removes only the host paths that did not exist before provisioning;
  - deletes only the iptables and nft rules and tables that the run added;
  - compares a host inventory (interfaces, mounts, iptables and nft) against
    the snapshot taken before provisioning, and exits 1 on any difference.

  There is no global prune or reset.
- `run.sh` installs its cleanup trap before anything touches the host.
- All signing material is disposable:
  - Helm generates each gateway's identity key.
  - `deploy.sh` generates the bootstrap password into `RUN_DIR/secrets`.
  - `acceptance.py` creates throwaway users and keys.

  None of them is printed or written to the results file.

## Requirements

- Linux on amd64.
- Docker daemon, Go, Bun (only if `web/dist` is missing), Python 3, curl.
- Helm 3.
- Network access to GitHub releases, Docker Hub and gcr.io.
- Clean receiver checkouts at the pinned revisions in `pins.env`.

## Run

```bash
sudo HELM=$(command -v helm) scripts/f02-cluster/run.sh /var/tmp/f02-work \
  ../ecs-phoenix-ext ../kafka-phoenix-ext
```

`run.sh` calls these scripts in order. Each can also be run alone:

| Step | Script |
|---|---|
| Download and verify k3s, airgap images and the Calico manifest | `fetch-inputs.sh DEST` |
| Build Phoenix `all`/`api`/`worker` images and both fixture receivers | `build-images.sh OUT ECS KAFKA` |
| Provision k3s + Calico, then run the CNI controls | `provision-k3s-calico.sh RUN_DIR NAME K3S AIRGAP CALICO` |
| Install the chart into `f02-<mode>` | `deploy.sh RUN_DIR IMAGES all\|split` |
| Acceptance checks | `acceptance.py RUN_DIR all\|split RESULTS_JSON` |
| Remove only what the run created | `teardown-k3s-calico.sh RUN_DIR EVIDENCE_OUT` |

Notes on two of the steps:

- **`build-images.sh`.** The Phoenix binaries mirror the final stages of
  `Dockerfile` and `Dockerfile.split`. The split API embeds the dashboard; the
  worker is built with `noweb`.
- **`provision-k3s-calico.sh`.** The provisioner fails unless two CNI controls
  behave as expected:
  - with no policy, both test clients reach the server;
  - with a policy that admits only `role=good`, the good client still
    connects and the bad client is denied.

Two environment variables change what `run.sh` does:

- **`F02_MODES`** picks the modes to run. Set it to one mode, such as
  `F02_MODES=split`, to run only that mode. Set it empty (`F02_MODES=`) to
  provision the cluster and tear it down without deploying anything.
- **`F02_KEEP=1`** leaves the cluster running for debugging. Run
  `teardown-k3s-calico.sh` yourself afterwards. Evidence is copied to `WORK_DIR/evidence`
on teardown.

## What `acceptance.py` checks

The script reaches each API replica through its own `kubectl port-forward`. A
change made through replica A is then observed through replica B.

1. **Topology.** There are two ready API pods sharing MariaDB and Valkey, plus
   a ready worker in split mode. Each API pod serves `GET /` as HTML.
2. **Federation through `/api/mcp`**, on both replicas, with a read-only key
   and with a write-capable owner's key:
   - `initialize` and `tools/list` succeed.
   - Both summaries and `phoenix_investigate_monitor_with_extensions` return
     the fixture readings.
   - The output contains only the summary DTO fields and no fixture
     namespace or cluster identity.
   - The write-capable owner sees the same two federated tools. Calling
     `ext__queue__kafka_set_threshold` is an unknown tool.
   - Session JWTs get no federated tools.
3. **Direct gateways.** `/api/extensions/{storage,queue}/call/mcp` discovery
   and reads work. A cookie and an `ApiKey` Authorization header are sent and
   must not be forwarded.
4. **Receiver claims**, read from the fixture's `f02 receiver claims` log
   line:
   - every token verifies;
   - `iss` and `aud` are correct;
   - `sub` is the key owner;
   - no credential is forwarded;
   - only the two read tools are ever called;
   - federated calls carry scope `read`, including the write-capable owner's;
   - direct calls carry `read write` only for the write grant.
5. **Network.**
   - EndpointSlices point at the receiver pods.
   - From inside each API pod, an ephemeral busybox container (same network
     namespace) resolves both Service names to their ClusterIPs and reaches
     both receivers.
   - The effective policies are recorded.
6. **Deny and restore, once per receiver.**
   - *Deny.* The receiver policy's allow rule is replaced with one that admits
     only `kube-system`, the ingress controller. The receiver stays
     ingress-isolated; no policy is deleted and no deny rule is added. After a
     95 s idle wait (Calico keeps established keep-alive connections, and the
     gateway pool idles them out at 90 s), checks on both replicas:
     - only that source fails;
     - the other source, the core monitor tools and the other direct gateway
       keep working;
     - the combined tool reports that source `timed_out` or `unavailable`;
     - an in-pod probe confirms the traffic is blocked;
     - the Ingress paths still answer.
   - *Restore.* The original policy is put back, and recovery is checked.
7. **Revocation across replicas.**
   - Key revocation and grant revocation are separate cases. Each is made
     through replica A; replica B must refuse the cached names on its next
     call.
   - In-flight cases use the fixture's loopback-only control port to hold
     `tools/call` for 2 s. Revoking the grant or the key during the call must
     withhold data the receiver answered with `200`. The same applies to the
     combined tool. A control run without revocation must succeed.
8. **Rollback.**
   - `helm upgrade --reuse-values` clears only `config.env`, the two
     federation IDs. On the new pods, the federated names are gone and cached
     names fail.
   - The extension catalog, the grants and both direct gateways still work.
   - The federation IDs are then restored, and federation is checked again.

Each run writes `RESULTS_JSON` with one record per check. A record holds
`ok` (true, false, or `null` for an observation), outcome codes, counts and
field names. It never includes keys, tokens, passwords, payloads or cluster
addresses.

## Host adjustments the provisioner may make

The provisioner records each adjustment in `evidence/host-adjustments.txt`:

- **No `CAP_SYS_RESOURCE`** (some sandboxes and VMs): it adds a containerd
  drop-in with `restrict_oom_score_adj = true`.
- **cgroup v1**: it passes `--kubelet-arg=fail-cgroupv1=false`.
- **`/` or `/sys` is not a shared mount**: it removes Calico's
  `ebpf-bootstrap` init container. This is safe here because the run uses
  Calico's iptables data plane.

k3s itself is started with umask 022 so containerd unpacks image layers that
non-root containers can read.

## Known gaps (reported, not fixed here)

- **Any namespace can reach the receivers and the API.** The extension
  receiver policies and the core API policy admit ingress from
  `namespaceSelector: {}`. Pods in any namespace can therefore reach both
  receivers and the API. `policy_gap.other_namespace_reachability` records
  this. The chart does not provide API-only isolation of the receivers.
- **Policy changes don't close open connections.** Calico, like most CNIs,
  does not tear down established connections when a policy changes, so the
  deny checks wait for the gateway's idle timeout.
- **The single summary tools don't name the failing source.** They report any
  source failure as `read unavailable`. Only the combined tool reports
  `timed_out` or `unavailable` per source.
