# Maintenance of SSH-managed systemd probes

## Check remote install

On the admin probe detail or a systemd install receipt, **Check remote install** uses the original deployment key and the recorded host-key pin. A receipt can be checked even if enrollment failed. There is no caller-selected host, path or command. The read-only endpoints are `POST /api/probe-installs/:operation_id/check-files` and `POST /api/probes/:probe_id/check-files`; the sole request member is `private_key`.

| File | Compared with |
|---|---|
| Helper | Hub-staged helper's size, digest and expected file metadata |
| Runtime | Original install pin, or latest **verified** upgrade pin |
| Ownership marker and unit | Exact original install identity, stage attempt and installed listen port |

The staged release is a target, not a statement about a process. **Missing** means a successful check observed an absent entry. An unreadable path, old helper, failed SSH exchange or unsettled upgrade is not a missing file. If the helper is too old, use **Prepare host** with the matching new helper, then check again; inspection never prepares the host as a fallback.

## Upgrade one enrolled probe

1. Stage a newer stable X.Y.Z release for the installed architecture on the hub. Update the restricted helper first if necessary. Updating the chart or helper alone does **not** update the remote runtime.
2. On the admin detail for an active, SSH-managed systemd probe, check the remote files. Once all four match, review the old and proposed versions, acknowledge the interruption and enter the same deployment key. Checks pause while the service restarts. Docker and manual installs are not eligible.
3. Save the displayed upgrade ID. **Read stored status** (also available by ID after navigating away) never opens SSH, resubmits the key, or starts the service.

`POST /api/probes/:probe_id/upgrade` accepts exactly `upgrade_id`, `target_version` and `private_key`. The target must match the hub's pinned profile, and the old build must be reported by a live authenticated session. A probe that just connected may need to send a health frame before it is eligible. The journal binds the original stage identity and port, probe/stream, submitting admin, owner, old/target pins and baseline generation. A new row gets a 15-minute DB-clock deadline. Identical retries never receive authority again. `GET /api/probes/:probe_id/upgrades/:upgrade_id` returns the nonsecret receipt. Keys, grants and SSH diagnostics are not stored in receipts.

The fixed helper command verifies a fresh, scoped signing grant, verifies and stages the new release, then atomically exchanges executables on the same Linux filesystem. **The pathname retains its original versioned filename:** the unit file, marker, data directory, credentials and port stay unchanged. Use file comparison, not the filename, to identify installed bytes. The old executable is retained while systemd restarts the unit. Before commit, the helper checks the running MainPID's executable inode and the hub requires an authenticated health frame from a **higher connector generation for the same probe and stream reporting the target build**. Other upgrades and new cleanup are excluded at the install authority row. No fleet rollout or automatic retry is supported.

| Receipt | Meaning |
|---|---|
| `queued`, `issued`, `confirming` | Accepted, grant consumed, or reconnect proved and awaiting host acknowledgement, respectively. Observe; do not start another operation. |
| `verified` | The target process reconnected and the host acknowledged finalization. |
| `not_started` | No runtime switch. A temporary staging file may have been created and removed. |
| `rolled_back` | The previous executable is back at the original path, and systemd is running that inode. This does not promise network reachability. |
| `unknown` | Effects cannot safely be determined. Further managed upgrades and cleanup stay blocked; **do not reinstall, delete the retained copy or retry with another ID**. Inspect the host and the recorded operation before manual recovery. |

## Verification

`TestSystemdUpgradeSSHExchange` exercises both ends of the restricted SSH protocol. `TestSystemdUpgradeApply*` on Linux exercises the real file exchange, process-inode verification, rollback and refusal on drift. The backend CI job also boots two builds of the real probe under a disposable systemd unit in a private network namespace; this test is never run on a managed host. `TestProbeSystemdUpgradeStore` and `TestProbeReportedRunningVersionContract` must pass on SQLite **and** a disposable MariaDB; an engine skip is not evidence. The systemd fixture isolates host behavior; connector generation and stream evidence are tested separately. No test requires deployment credentials.
