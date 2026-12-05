# SSH-managed systemd probe maintenance

## Check remote install

Admin-only, available when the SSH installer and its verified setup profile are configured.
Use **Check remote install** on a remote probe's detail or in a systemd install receipt.
A failed enrollment does not erase the install receipt. Re-enter the deployment key for
this request only. No SSH password or enrollment token is used.

The two check endpoints are `POST /api/probe-installs/:operation_id/check-files` and
`POST /api/probes/:probe_id/check-files`. The sole input member is `private_key`.
The second form requires a unique recorded activation for that probe; the first only
needs a recorded systemd stage attempt. There is no free-form host, file or command.

| File | What a verified result means |
|---|---|
| Remote helper | Its installed bytes and file metadata match the hub profile's helper pin. |
| Remote runtime | It matches the architecture-specific binary pinned by the **original install**. |
| Ownership marker | It matches the recorded install, owner and stage attempt. |
| Systemd unit | Its file matches the generated unit including the installed listen port. |

The hub-staged version is a comparison target, **not** the remote version. A mismatch
can be the contents, file type, links, ownership, mode or size. Missing means the
helper observed an absent entry. An unreachable host, refused key, unsupported
helper, unreadable path or incomplete exchange yields no report. If the helper
predates the check verb, use **Prepare host** to update the helper, then check again.
Preparation is a separate write; inspection never falls back to it.

Checks observe files, not processes: four verified files do not prove a service is
running, that a session belongs to this install, or that this is a safe moment to
upgrade. Files can also change after inspection.

## In-place upgrade: not implemented

Do not rerun initial installation or edit its immutable receipt. A future upgrade
needs a separate operator-confirmed journal referencing the install and the enrolled
probe. The minimum release gates are:

1. Bind old and target pins, same architecture, installed port, deployment identity,
   and current enrolled probe/stream to one operation. Exclude concurrent cleanup,
   activation, or another upgrade at the database authority row.
2. Verify the old runtime, unit, marker, and target artifact before changing a name.
   Use a distinct fixed verb and fresh scoped grant. Refuse unmanaged or drifted
   files. Keep the last known-good runtime and unit available for rollback; never
   initialize or replace the probe's data or credentials.
3. After switching the unit and restarting, require a **new authenticated session**
   for the same probe and stream with the expected target build. A healthy old session,
   an unchanged lease, an on-disk hash or a successful systemctl exit is insufficient.
4. Distinguish no effect, verified rollback and outcome unknown; observing or retrying
   a receipt must not restart a probe. Test lost SSH acknowledgement, hub restart,
   cleanup against the new owned layout, rollback and repeated upgrades on Linux/systemd
   and verify the DB fences on MariaDB and SQLite before exposing the upgrade button.
