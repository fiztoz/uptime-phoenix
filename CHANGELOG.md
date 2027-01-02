# Changelog

Format loosely follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Released versions are git tags (`vX.Y.Z`). New work lands under `[Unreleased]`
until the next tag. Historical notes below `[0.1.0]` were written before the
first tag and stay grouped by conventional-commit type.

The project's first ~4 weeks (2026-06-23 – 2026-06-30, pre conventional-commit discipline) are
summarized rather than itemized — see [Earlier foundation](#earlier-foundation-2026-06-23--2026-06-30)
at the bottom.

## [Unreleased]

### Added

- **The alert channels of a remote probe can be set in a config-as-code file**, with
  `alert_channels` under the probe. Validate, plan, apply and export include them. A file
  without them leaves the saved channels as they are, and `alert_channels: []` clears them.
  Update the hub before you use it: an older hub ignores the field without a message.

### Fixed

- **A saved setting that a region cannot use no longer stops its checks.** With remote probes
  enabled, the hub applies all settings of a region as one set. An escalation step whose only
  channel was deleted, a monitor or channel name of more than 255 bytes (about 85 Thai
  characters), a negative retry count, a maintenance window with an unreadable schedule, a
  proxy address with `http://` in front of it, or a notification layout changed to another
  provider stopped every check of that region, and the hub did not start again. The hub now
  uses the closest value that works. An escalation skips a step without channels and goes on
  with the next one. A maintenance window that could never start is left out.
- If a setting still cannot be used, the hub starts and the log names the monitor or channel to
  correct. Before, the hub stopped at startup. It also no longer stores a new copy of the same
  refused settings every few seconds.
- **Editing a monitor from the Monitors list keeps its other settings.** Saving put the
  description, retries, resend interval, accepted status codes, proxy, TLS options,
  certificate alerts and upside-down mode back to their defaults. The form now loads the
  complete monitor first, also on the monitor page.
- A request that is refused stops at its error. Some requests went on after it and sent a
  second answer.
- The error text of a failed notification no longer contains the address of the channel.
- **An outage with a long message is recorded and alerted.** With remote probes enabled, a check
  result with more than 4,096 bytes of text was refused, so the monitor stayed up. An HTTP
  monitor that saves the error page could reach that. Longer texts are now cut.
- **Discord, Telegram, Slack, LINE and Bark get long alerts.** They refuse a text over their
  limit, so Phoenix shortens it. The link to acknowledge the alert stays whole.
- **Telegram alerts arrive when a name or message contains `_`, `*`, `[` or a backtick.** Phoenix
  no longer sends them as Markdown. The name and the status are still bold.
- **E-mail alerts reach several addresses**, separated by commas as the form says. “Use TLS: No”
  now works too: Phoenix then also uses a server that offers no encryption.
- A ping monitor no longer goes down because one of its packets got lost.
- Microsoft Teams workflows that answer 202 count as sent, so they no longer get the same alert
  up to five times. A message that Feishu refuses counts as failed.
- A failed send is repeated or given up by the provider's answer, and no longer by words such as
  “auth” in an address or a text. Only a refused message (400) and refused credentials are final.
- Stopping or restarting the hub no longer records a false DOWN for the checks that were
  running.
- A monitor that is paused while it is down no longer keeps its folder down. Later outages in
  the folder send their alert again.
- Without remote probes, the escalation steps of a paused monitor wait until it is active again.
- Auto-resolve keeps the incidents of a status page open while another monitor of the page is
  still down.
- Raising the retries of a monitor that is down no longer turns it back to pending and alerts
  again. Remote probes need this version too.
- Changing a hub from remote probes back to direct alerts during an outage no longer repeats the
  DOWN alert.
- Workers that share the monitors release them when they stop, so that others take over within
  one poll. Before, that took up to five minutes.
- Monitors above `SHARD_BATCH_SIZE` are no longer left unchecked when no worker has room.
- What is switched off stays off when it is created. A restored backup no longer reopens
  resolved incidents or switches maintenance windows on, and a user who is created as inactive
  cannot sign in. The same applies to proxies, pinned notices and "Powered by".
- A new maintenance window respects "Active", and the form says that a window without monitors
  covers none.
- The description of a monitor and the description, footer and custom CSS of a status page can
  be cleared.
- Single sign-on no longer removes rights that have no group configured. Several groups for one
  folder add up.
- The permissions of an inactive user can be changed.
- Subscribers get a maintenance mail only for a new or changed schedule or when a window is
  switched on, and it states the dates with their time zone.
- Mail to subscribers continues after the browser is closed.
- Monitors in maintenance are shown as Maintenance instead of Paused, and the filter finds them.
- A wrong code or password in the two-factor settings shows its error. Before, it signed you
  out.
- Reloading the page while the server restarts no longer signs you out.
- The messages after Pause and Resume are no longer swapped.
- The status of a folder is right after a pause and after a lost connection.
- Deleting a folder no longer shows its monitors as Pending. With Redis, editing a monitor no
  longer does that either.
- The custom CSS of a status page works and can be removed again.
- A status page that cannot be loaded says so instead of "not found".
- "Show tags" on a status page shows the name, value and color of the tags.
- A channel that does not answer no longer delays the other channels of a remote probe. Up to 16
  channels send side by side, each in its own order.
- A remote probe reaches every monitor when many checks time out. The check that has been due
  longest goes first.
- HTTP and S3 checks open a new connection each time, so they notice a changed address or a
  server that accepts no new connections.
- DNS checks ask again over TCP when the answer is too long for UDP.
- SNMP checks are down when the agent does not have the value or answers with an error.
- gRPC checks use the whole timeout.
- Backups contain all alert settings: escalation policies, the alert channels and
  lost-connection settings of probes, and incident timelines. The export and the import result
  name what is not included.
- With two administrators, a restore brings back every monitor.
- One old value no longer costs a whole item in a restore. It is changed to the closest usable
  value and listed.
- The first monitor of a status page stays first after a restore.
- Config-as-code creates an item again that was deleted in the web pages.
- Config-as-code applies `favicon` and `show_powered_by` and no longer reports unchanged pages
  as changed.
- The Uptime Kuma import reads the length of maintenance windows in seconds. Two hours became
  120 hours. Basic authentication is imported, and other sign-in methods are reported.
- Prometheus shows the monitors with status, latency and certificate days. Import the Grafana
  dashboard again.
- The PodMonitor of the Helm chart can sign in, and it scrapes only the API pods.
- In split mode, `config.env` of the Helm chart also reaches the worker, for example
  `HEARTBEAT_RETENTION_DAYS`.
- The monthly partition job no longer fails from June 2027 on.
- Hourly and daily statistics count all checks.
- A failed or incomplete web build stops the image and release builds.
- With SQLite, the preflight of a probe installation is no longer refused while the hub stores
  other things.

### Changed

- **Old checks are deleted after `HEARTBEAT_RETENTION_DAYS` in all tables** (180 days by default).
  Every check was stored a second time for its region and every minute in the statistics, and
  neither was ever deleted. The first run starts a minute after the start of the hub and deletes
  in small steps. Charts of a single region and the error text of an incident then reach back as
  far as the checks do. Statistics per hour and day, the health history and incidents stay. Set
  `0` before the update to keep everything.
- **Changing a user's password signs that user out everywhere**, on every device. Sessions that
  were opened before this version end when the account is next changed. API keys keep working.
- The page, the feeds and the sign-up form of a status page count access-code attempts together:
  five per minute for each client. Feed readers that use a feed token are not limited.
- Monitors, channels, maintenance windows and proxies are checked more strictly when they are
  saved: names of up to 255 characters, no negative retries, a schedule that can start, and a
  proxy host without a scheme, port or path.
- A paused monitor no longer counts for the status of its folder.
- In `PUT` requests for monitors, status pages and incidents, an empty description, footer, CSS
  or content clears the text. Leave the field out to keep it.
- An open status page loads new data every minute while it is visible, and every five minutes
  when it has an access code. If that fails, it keeps the last data and shows its time.
- The response time of HTTP and S3 checks always includes DNS, connecting and TLS, so it can
  look higher than before.
- Config-as-code refuses what the forms refuse. Run its validation before you apply older files.
- The priority of a Gotify channel applies to alerts about a problem. Before, DOWN was always
  sent with 10 and certificate and capacity warnings with 8. The form stored 5 when nobody
  changed it, so set it to 10 to keep the old behavior. New channels start with 10.

## [0.7.9] — 2026-12-31

This version reworks the admin pages: a grouped menu, clearer forms and better use with a
keyboard, a phone and the light theme. It has no database migration. See the
[upgrade notes](#upgrade-notes-for-079).

### Added

- **An administrator can filter the status notices by status page** and start a new notice
  from the same page. It also links to the live alerts.
- The Alerts page updates by itself when a monitor changes its status. It also has a
  **Refresh** button and can show the full text of long messages.
- Maintenance windows show whether they are in progress, scheduled, recurring, ended or
  disabled. A window in the past was shown as active. The form can filter the monitors and
  select them all at once.
- A backup file can be dropped on the Backup page. The result of an import also counts
  monitor groups, group notification links and probes.
- The new texts are in English and Thai.

### Changed

- The menu is grouped by task. **Incidents** is now called **Status Notices**, because it
  lists the notices on your status pages, not the outages of your monitors. Its address is
  still `/incidents`.
- The status in the top bar opens the dashboard, with only the monitors that are down if
  there are any. The second copy of it at the bottom of the menu is gone.
- The monitor form shows each error next to its field and keeps its buttons in view. If you
  changed a field, Escape or a click outside the form asks before it discards the change.
  **Cancel** and **X** still close it at once.
- The monitor form no longer saves an interval below 10 seconds or a timeout below 1 second.
- The form of an HTTP monitor no longer has "Request timeout (s)". It never had an effect,
  because every check uses the **Timeout** of the monitor. The request body is only shown
  for POST, PUT and PATCH.
- Cloning a monitor asks for confirmation first.
- The time zone of the monitor page can be chosen without opening the custom range, and the
  recent checks and the status history follow it.
- Text and buttons have more contrast, above all in the light theme. Insights shows cards
  instead of a wide table on a phone.

### Fixed

- Cloning a monitor of another user always failed, even for an administrator. An
  administrator can now clone the monitors of every user. Others can clone one that they can
  see if they may create monitors in its folder. Only an administrator can clone another
  user's monitor that stores credentials, such as a password or a token, or any monitor that
  remote probes check.
- A public status page without monitors said that all systems are operational. It now says
  that no services are configured. A page with a monitor that has not reported yet no longer
  says "0 active incidents in progress".
- Backup: if you edited the pasted JSON after its review, the import still used the text from
  before the edit. An edit now needs a new review.
- The password fields for two-factor sign-in and for passkeys in Settings no longer fill each
  other.
- A date and time field accepts a time without a date and then uses today.

<a id="upgrade-notes-for-079"></a>

### Upgrade notes

- Nothing to change in the settings. You can go back to 0.7.8 on the same database.
- Users who may create monitors can now clone monitors of other users in the folders that
  they can use. Check who may create monitors if you don't want that.
- A monitor with an interval below 10 seconds, for example one made through the API, keeps
  running as it is. To save it in the form, set 10 seconds or more.
- An HTTP monitor that uses another method than POST, PUT or PATCH still sends its saved
  request body, but the form no longer shows it. Choose POST for a moment to see or empty it.
- From an older version, follow the [upgrade notes for 0.7.7](#upgrade-notes-for-077) as
  well.
- Remote probes keep working on 0.7.3.

## [0.7.8] — 2026-12-30

This version only fixes the layout of the Settings page. It has no database migration and
nothing to change in the settings. You can go back to 0.7.7 on the same database, and remote
probes keep working on 0.7.3. From an older version, follow the
[upgrade notes for 0.7.7](#upgrade-notes-for-077) as well.

### Fixed

- The section links at the top of **Settings** scrolled the menu away and left the lower half
  of the page blank when the page listed an API key or an app that was never used.

## [0.7.7] — 2026-12-30

An administrator can now choose what a connected app may do, and three MCP tools no longer
run out of time on large databases. This version has no database migration. See the
[upgrade notes](#upgrade-notes-for-077).

### Added

- **Choose what a connected app may do.** An app that signs in through the browser was always
  read-only. On the consent page an administrator can now also let it read regional health and
  incidents, or make changes: pause and resume monitors, acknowledge alerts and create
  maintenance windows. Every app still starts read-only, and Settings shows what each one may
  do. Connected apps keep the access they have; to change it, disconnect and connect again.

### Fixed

- Choosing another app under **Settings → Connected apps → Connect an app** scrolled the page
  away and left it blank. The upload buttons of the status page form had the same fault.
- The MCP tools `phoenix_list_monitors` and `phoenix_get_health_summary` ran out of time on a
  database with many checks, because they sorted the whole history of every monitor.
  `phoenix_find_related_failures` reads far less and is no longer slowed down by them.
- `phoenix_get_availability_report` gives the uptime of monitors checked from several regions.
  It used to answer "unavailable".

### Security

- Updated minimatch to 11.0.31 (GHSA-p9q2-3w37-w9wr). Only the web lint tool uses it; it is
  not part of the app or the images.
- Added a dated osv-scanner exception for GHSA-fjhj-hvgg-j937 on `otlptrace` 1.48.0. It is a
  false match: the maintainers list the module as affected only below 1.3.0, and
  `otlptracehttp` is on the fixed version, 1.48.0. The exception is valid through 2027-01-29,
  and CI fails again from 2027-01-30.

<a id="upgrade-notes-for-077"></a>

### Upgrade notes

- Nothing to change in the settings. Connected apps stay read-only until you disconnect
  them and connect them again.
- You can go back to 0.7.6 on the same database. It refuses an app that was given more than
  read access, so connect such an app again after going back.
- From an older version, follow the [upgrade notes for 0.7.6](#upgrade-notes-for-076) as
  well.
- Remote probes keep working on 0.7.3.

## [0.7.6] — 2026-12-30

The monitor page is rebuilt for monitors that are checked from several regions, and their
status and uptime now follow the monitor's health rule everywhere. This version has one
small database migration, which adds an empty table. See the
[upgrade notes](#upgrade-notes-for-076).

### Added

- **Response time of every region on one chart.** The overall view had no response time at
  all. It now draws one line per region, with each average, and marks when the monitor was
  down.
- **Regional incidents can be deleted**, one at a time or all resolved ones, by an
  administrator. Check history and uptime stay as they are. Open incidents can't be deleted.

### Changed

- Regional incidents show the open ones and the five newest resolved ones, with the cause
  and how long each lasted. "Show more" loads more, up to 200, and the list can be collapsed.
  It used to show every incident ever, oldest first, with the message of the check that
  ended it.
- Regional health is one line per region: recent checks, response time and status. Times,
  connection and configuration are under **Check details**, and a problem with them still
  shows on the line.
- The overall view shows how many regions are up, instead of two empty response-time cards.

### Fixed

- Monitors checked from several regions could show as up while a region was down. The
  monitor list, header and dashboard used the newest check of any region instead of the
  monitor's health rule.
- Uptime over 24 hours and 30 days, status badges and MCP statistics now follow the health
  rule too. They counted the checks of all regions together, so one region's outage hardly
  lowered them. **These monitors can show a lower uptime than before.**
- "All systems operational" no longer shows while the status of a monitor is still loading
  or unknown.

<a id="upgrade-notes-for-076"></a>

### Upgrade notes

- Back up the database before you upgrade. Once this version has run, 0.7.5 doesn't start
  on that database, and the backup is the only way back.
- From a version before 0.7.3, follow the [upgrade notes for 0.7.3](#upgrade-notes-for-073)
  as well. They include a larger database migration.
- Monitors checked from several regions can show a lower uptime than before. It is the
  uptime by their health rule.
- Remote probes keep working on 0.7.3.

## [0.7.5] — 2026-12-30

This version makes it easy to connect an MCP app, and MCP answers about the past now cover
the whole requested period. It has no database migration. See the
[upgrade notes](#upgrade-notes-for-075).

### Added

- **Connect an app** in Settings → Connected apps. Pick Claude Code, Codex, Pi, Hermes
  or Antigravity, copy one command and click Allow. There is no app ID, port or key to
  enter, and the page shows when the app is connected.

### Changed

- `mcpOAuth.enabled: true` is now enough to turn on MCP browser sign-in: Phoenix knows
  these five apps. If you list apps in `mcpOAuth.clients`, still only those are allowed,
  until you also set `mcpOAuth.knownApps: true`.

### Fixed

- `phoenix_get_incident_timeline` and the timeline API list status changes instead of every
  check. At one check a minute, 100 events covered less than two hours, and outages and
  alerts before that were missing.
- `phoenix_find_related_failures` compares the whole requested period. It looked at the
  newest 100 checks of each monitor and did not say so. `truncated` now also tells when
  status changes were left out.

<a id="upgrade-notes-for-075"></a>

### Upgrade notes

- From a version before 0.7.3, follow the [upgrade notes for 0.7.3](#upgrade-notes-for-073)
  as well. They include a database migration.
- MCP browser sign-in stays off until you [turn it on](docs/guides/mcp.md#turn-on-oauth-operators).
  If you listed apps in `mcpOAuth.clients` for 0.7.4, they keep working. Remove the list to
  allow the five apps Phoenix knows.
- Before you go back to 0.7.4, disconnect the apps that were connected with **Connect an
  app** in Settings → Connected apps. 0.7.4 cannot show that list while they are connected.
- Remote probes keep working on 0.7.3.

## [0.7.4] — 2026-12-29

This version lets Claude Code connect to Phoenix with browser sign-in, lets MCP apps read
more than the last two hours of multi-region monitors, and makes long Insights periods
faster. It has no database migration. See the
[upgrade notes](#upgrade-notes-for-074).

### Fixed

- Insights over 30 or 90 days no longer reads every status change of monitors whose
  overall health history is stored. The result did not use them, and reading them took
  most of a minute on a hub with flapping monitors.
- MCP browser sign-in works with Claude Code. Phoenix now accepts a registered callback
  on `http://localhost:PORT`, the only kind Claude Code uses, next to `127.0.0.1` and
  `[::1]`. [Turn it on](docs/guides/mcp.md#turn-on-oauth-operators).
- MCP tools and the automation API show the whole requested period of a monitor that is
  checked from more than one region. They returned at most 100 one-minute entries, so a
  question about the last day saw less than two hours. Now one entry covers the time until
  the status changes.
- `phoenix_get_health_changes` and `phoenix_find_related_failures` work for administrators
  and others who can see every monitor. They were always refused as invalid arguments. Both
  examine at most 100 monitors.
- The Local region no longer shows its configuration as pending until the next settings
  change. This happened when a database error interrupted a hub that had already saved a
  copy of the settings. Checks always used the current settings.
- The Local region no longer shows the date of the last settings change as "Last seen".

<a id="upgrade-notes-for-074"></a>

### Upgrade notes

- From a version before 0.7.3, follow the [upgrade notes for 0.7.3](#upgrade-notes-for-073)
  as well. They include a database migration.
- From 0.7.3 there is nothing to do. You can go back to 0.7.3, but remove any `localhost`
  callback from `mcpOAuth.clients` first: 0.7.3 refuses to start with one.
- MCP browser sign-in stays off until you [turn it on](docs/guides/mcp.md#turn-on-oauth-operators).
- Remote probes keep working on 0.7.3.

## [0.7.3] — 2026-12-29

This version makes slow pages fast on hubs with a long history and repairs upgrades of
remote probes. It has a database migration, so make a backup first. See the
[upgrade notes](#upgrade-notes-for-073).

### Changed

- Hub migration 113 on MariaDB (114 on SQLite) adds an index to the overall health
  history. An older hub version refuses to start on the upgraded database.
- Browsers keep the files of the web app and load them again only after they changed. The
  hub compresses scripts and styles, and the tab icon has 5 KB instead of 936 KB. Before,
  every full page load transferred about 2 MB.

### Fixed

- A remote probe that was installed over SSH can be upgraded from the hub again. More than
  15 minutes after the installation, "Check files" marked the finished installation as
  interrupted, and the hub then refused every upgrade ("The probe is not eligible for this
  upgrade right now"). Probes that are already marked can be upgraded as well.
- Insights no longer reads the whole overall health history of every monitor to show the
  last day or week. It also finds the last status change before that time with less work
  when the database has not read it recently.
- The dashboard asks for its Insights preview at most twice per visit. Before, it asked
  again each time that a live update arrived during the request.
- The page of a monitor no longer reads every check of the last 30 days to list its last
  100 status changes. On a hub with a long history this took minutes, and the page then
  asked again.
- Monitors with a remote probe use the stored overall history for that list, for overall
  charts of more than 24 hours and on public status pages. Raw checks are read only for
  time that is not stored yet.
- An open page no longer keeps a record of every live update, so its memory use does not
  grow on a wall display.

<a id="upgrade-notes-for-073"></a>

### Upgrade notes

- From a version before 0.7.0, follow the [upgrade notes for 0.7.0](#upgrade-notes-for-070)
  as well, and read those [for 0.7.1](#upgrade-notes-for-071) and
  [for 0.7.2](#upgrade-notes-for-072).
- Make a database backup first. After the migration, 0.7.2 and older versions do not start
  on the database, so the backup is the only way back.
- The migration adds one index and changes no stored data.
- Only the hub needs this version. 0.7.1 and 0.7.2 probes keep working with a 0.7.3 hub.
- `helm upgrade --reuse-values` keeps the old chart's pins for probes installed over SSH.
  Pass your values file instead, or use `--reset-then-reuse-values`.

## [0.7.2] — 2026-12-29

This version repairs the overall health timeline on hubs with a long history and has no
database migration. See the [upgrade notes](#upgrade-notes-for-072).

### Fixed

- The overall health timeline stopped for good once a monitor had a long history. The
  worker read that whole history for every minute it added, ran into its 10-second limit
  ("probe history recomputation failed" in the log, with `processed` 0) and kept the
  database busy. It now reads only what a minute needs, and up to 60 waiting minutes of a
  monitor at once.

<a id="upgrade-notes-for-072"></a>

### Upgrade notes

- From a version before 0.7.0, follow the [upgrade notes for 0.7.0](#upgrade-notes-for-070)
  as well, and read those [for 0.7.1](#upgrade-notes-for-071).
- From 0.7.0 or 0.7.1 there is no migration, so both still accept the database if you have
  to go back.
- If the timeline had stopped, it fills in by itself after the upgrade, from the oldest
  missing minute to the newest. The latest hours come last. The database is busier until
  then.
- Only the hub needs this version. 0.7.1 probes keep working with a 0.7.2 hub.
- `helm upgrade --reuse-values` keeps the old chart's pins for probes installed over SSH.
  Pass your values file instead, or use `--reset-then-reuse-values`.

## [0.7.1] — 2026-12-28

This version repairs rarer alert bugs and has no database migration. Remote probes need it
too to get all fixes. See the [upgrade notes](#upgrade-notes-for-071).

### Changed

- A probe's connection alert needs a `lost_after_seconds` of at least 30. The API and
  `phoenix-probe-admin watchdog` refuse less. Shorter values that are already saved
  count as 30, on a remote probe only after its upgrade.
- `storage_max_gb` and the capacity thresholds of a database monitor must be finite
  numbers. A saved "Inf" counts as not set, so the capacity check says that the limit is
  unknown.

### Fixed

- Connection alerts of remote probes with a `lost_after_seconds` of 15 or less went out
  although the probe was healthy. With 30 or less, they could stay open after the
  connection was back.
- Reminders about an outage of more than 24 hours have an acknowledge link again on hubs
  with remote probes.
- An outage that began without an active channel is announced once a channel is active,
  also if remote probes were set up in the meantime.
- A certificate alert is not sent again if its state could not be stored, or if a check
  overwrote it.
- A remote probe discarded every result of a monitor if the certificate's issuer or a
  database error contained a NUL byte, or if a capacity number was infinite. The hub lost
  results with a NUL byte on SQLite, and with invalid UTF-8 on MariaDB. Bytes that cannot
  be stored are now saved as "?", also in a database that uses latin1.
- On a remote probe, an escalation step that could not be stored, for example because the
  queue was full, held up all other alerts.
- Aggregated alerts (`PROBES_AGGREGATE_PAGING_ENABLED`) lost their retry after a temporary
  error if the hub's clock was behind that of the database.
- Controls that the browser draws itself, such as unticked checkboxes and radio buttons, no
  longer look dark in the light theme.

<a id="upgrade-notes-for-071"></a>

### Upgrade notes

- From a version before 0.7.0, follow the [upgrade notes for 0.7.0](#upgrade-notes-for-070)
  as well. Its migrations and its changes for Prometheus keys and retry intervals apply.
- From 0.7.0 there is no migration, so 0.7.0 still accepts the database if you have to go
  back.
- Upgrade the hub first, then one remote probe, then the rest. 0.7.0 probes keep working
  with a 0.7.1 hub.
- Scripts that set a `lost_after_seconds` below 30 fail now. Use 30 or more.
- A database monitor with a saved "Inf" can send one capacity alert that its limit is
  unknown. Its settings can only be saved again with a finite number.
- On hubs with remote probes, an outage that nobody was told about before the upgrade can be
  alerted after it if it is still there.
- `helm upgrade --reuse-values` keeps the old chart's pins for probes installed over SSH.
  Pass your values file instead, or use `--reset-then-reuse-values`.

## [0.7.0] — 2026-12-27

Read the [upgrade notes](#upgrade-notes-for-070) first: Prometheus keys need the
`metrics` scope, and the hub now uses each monitor's retry interval. Remote probes
need this version too to get all fixes.

### Added

- Monitor response-time charts accept a fixed date and time range of up to
  30 days in browser time or UTC. Shared links retain the selected interval
  and region, and the chart shows how much history is available (#264).
- HTTP checks say when a redirect left the monitored host, with the host name
  only. "Down when redirected to a different host" catches block pages that
  answer 200. After a redirect, a failed request no longer quotes the redirect
  URL, whose query could hold a token (#380).
- Remote probes record why a check failed, such as a timeout, a failed DNS
  lookup, an HTTP status or a missing keyword. Regional health shows the reason
  for a region that is down (#379).
- A remote probe can have its own alert channels. The list replaces each
  monitor's channels for alerts sent by that probe, also while the hub is down.
  Admins set it on the probe's page, through the API or with
  `phoenix-probe-admin alert-channels`. Probes without a list are unchanged, and
  older probes need no upgrade.
- MCP clients can read monitor health, checks, alerts and maintenance at
  `POST /api/mcp`, with the current permissions of the signed-in user or the owner
  of the API key. Keys need the new `mcp:read` or `mcp` scope. A full `mcp` key of an
  administrator can also acknowledge alerts, pause and resume monitors, create
  maintenance windows and change extension access. See the
  [MCP guide](docs/guides/mcp.md) (#354).
- MCP apps can connect through sign-in with OAuth instead of an API key. An operator
  registers each app, access is read-only, and users disconnect an app under
  **Settings → Connected apps**. Off by default (`MCP_OAUTH_ENABLED`, or `mcpOAuth`
  in Helm) (#411).
- Read endpoints under `/api/automation/v1`, with matching MCP tools: health summary
  and changes, investigation, timeline, availability, comparison and overlapping
  failures (#362, #364, #365, #366, #367, #368, #369, #371). With probes enabled, the
  `regional:read` scope adds regional health without probe names or locations (#386).
- Administrators can let users create their own API keys, which expire after at most
  90 days (`API_KEY_MAX_AGE_DAYS`), and can set access for each extension. Users who
  could view extensions keep view access to all of them (#351).
- The API key list shows when a key was last used, to the minute. Use before the
  upgrade was not recorded (#408).
- Registered extensions can offer their REST API and MCP endpoint through Phoenix, and
  Kafka and ECS dashboards can open with
  [one-time launch tickets](docs/reference/extension-launch-tickets.md) (#354).
  `/api/mcp` can include read-only ECS and Kafka summaries (#372, #373, #375). All of
  this is off by default and needs a compatible extension image.
- Early preview, off by default (`MCP_AUTOMATION_ENABLED`): a specially enrolled key can
  prepare a new HTTP monitor over MCP or REST. It is created paused, and only after the
  key's owner approves it with a passkey (#410, #417, #418, #424).
- Custom frontend builds with `VITE_WEBMCP_ENABLED=true` can let a browser assistant
  read the open monitor after the user agrees. Published builds don't include it (#363).

### Changed

- Monitors that run on the hub now use their retry interval while a failure is
  being confirmed, as remote probes already did (#378). Before, the hub ignored
  the setting. A monitor with retries and a retry interval that differs from its
  interval confirms an outage sooner or later than before.
- A failed HTTP check that is rate limited (429, or 503 with `Retry-After`)
  pauses fast retries and waits up to twice the monitor's interval (#378).
- `/metrics` accepts only API keys with the `metrics` scope. Any active key worked
  before (#351).
- An API key whose owner is not an administrator works only while the owner may create
  API keys and the key has an expiry date. Scopes for administrators are ignored. This
  affects keys of former administrators (#351).

### Security

- Go 1.27.5 fixes standard library vulnerabilities that govulncheck reported as
  reachable, and `golang.org/x/net` moves past the version affected by GO-2026-7051
  (#360).
- Update the locked semver version to 7.8.6 for GHSA-rfgr-cjwv-66j6 (#383).

### Fixed

- If a site is repaired during a maintenance window, the recovery message is sent after the
  window and the alert is closed. On hubs without remote probes the alert stayed open, its
  escalation steps still went out although the site was up, and if somebody had acknowledged
  it, nobody heard about the next outage. An acknowledged outage that is still there after the
  window is no longer alerted again. Incidents on status pages that resolve on their own now
  do so after such a repair as well, for all monitors that the hub checks. Alerts that were left
  open this way before the upgrade are closed without a message. The hub needs an upgrade to
  get this fix.
- An escalation step no longer waits for another channel. On hubs without remote probes, a
  channel that did not answer delayed the steps of all monitors by minutes, or they were never
  sent. A step now also waits while its monitor is in a maintenance window. The hub needs an
  upgrade to get this fix.
- A capacity alert of a database monitor on the hub is no longer sent again at every check
  when the channel answers with an error. The hub tries again after waits that grow to 30
  minutes. The recovery message now follows also if every try failed, because the alert may
  have arrived anyway. The hub needs an upgrade to get this fix.
- If the channel of a monitor is replaced while the first alert about an outage still waits to
  be sent or tried again, the new channel gets the alert. It heard nothing until the outage was
  over, unless reminders were on. An alert that failed for good, for example because the
  channel refused it, still only gets reminders. This happened on hubs with remote probes set up and on remote probes, there also with
  certificate and capacity alerts. Both need an upgrade to get this fix.
- A late "is UP" message no longer arrives while the monitor is down again. This happened when
  its first try failed, on hubs with remote probes set up and on remote probes. Both need an
  upgrade to get this fix. The optional aggregate alerts (`PROBES_AGGREGATE_PAGING_ENABLED`)
  don't have it yet.
- The hub deletes old copies of its settings from the table `probe_config_snapshots`. On hubs
  with remote probes set up, every applied settings change stored a full copy, about 0.27 MB
  with 510 monitors, and nothing deleted them. A copy now goes about a week after it was
  replaced, unless an alert, an open problem or a probe still needs it. The first cleanup runs
  a minute after the upgrade. The database reuses the space, but its files do not get smaller
  on their own. The hub needs an upgrade to get this fix.
- The result of a check is no longer thrown away because somebody saved settings during the
  check. This happened on hubs with remote probes set up, also if the save was about another
  monitor. With slow checks and frequent saves, nothing was recorded and nobody was alerted.
  The result is now stored unless the monitor itself is checked in another way since the save.
  Then it is checked again at once. Remote probes had the same problem when new settings
  arrived during a check. The hub and the probes need an upgrade to get this fix. If a script
  saves without any pause on a hub with hundreds of monitors, new checks and alerts still wait
  until a few seconds after its last save.
- Saving no longer fails with an internal error on MariaDB because the hub stores a check
  result, sends an alert or applies other settings at the same moment. This could happen on
  hubs with remote probes set up, when somebody added or changed a monitor or deleted a
  channel, an escalation policy, a tag or a folder. The hub needs an upgrade to get this fix.
- If the connection to a remote probe is lost while the channels for that alert are turned
  off, the alert is sent once one of them is on, if the probe is still away. Before, nobody
  was told. The hub now also uses other changes to this alert while the probe is away, such
  as another channel or text. It waited until the probe had confirmed them, which a lost probe
  cannot do. The hub needs an upgrade to get this fix.
- The hub deletes sent, failed and dropped alerts from its queue after seven days. It kept
  them all and went through them every second. This happened on hubs with remote probes set
  up and took longer the more alerts there were: about 0.3 seconds each time with 300,000,
  and several seconds if MariaDB has little memory. The first cleanup runs a minute after the
  upgrade. An outage that goes on keeps the last alert of each channel, and the delivery
  history is kept.
- The hub no longer holds back outage alerts for five minutes. This happened on hubs with
  remote probes set up. If the database ran on another machine whose clock was slightly
  behind, a new alert could wait. So could one that was due just when somebody saved
  settings, above all when a script saved many in a row. The same happened to the alerts
  behind a slow one when many monitors went down together or a channel did not answer. Each
  channel now gets its alerts one after the other, and no channel waits for another. The
  optional aggregate alerts (`PROBES_AGGREGATE_PAGING_ENABLED`) still go out one at a time.
  The hub needs an upgrade to get this fix.
- An outage that begins while all alert channels of a monitor on the hub or of a folder are
  turned off, or while such a monitor has none, is alerted once a channel is active, if the
  outage is still there and nobody has acknowledged it. Before, nobody was told, unless the
  monitor had reminders or an escalation policy. Monitors on remote probes already worked
  this way. The hub needs an upgrade to get this fix. An outage that began this way before
  the upgrade is not alerted later.
- A certificate alert that no channel accepted is tried again. The hub counted it as sent
  after the first try. Nobody was told before the next step (14 or 7 days before the
  expiry), and after the last one not at all. Later checks now try again, after waits that
  grow to 30 minutes while the channels keep failing. A certificate alert that comes up
  while no channel is active is sent once one is, on the hub and on remote probes. Both need
  an upgrade to get this fix. An alert that was missed before the upgrade is not sent later.
- The hub's delivery history (table `probe_delivery_events`, not shown on any page) now
  includes the escalation alerts that a remote probe sent to a channel used only in the
  escalation policy. The hub refused those reports. The hub needs an upgrade to get this
  fix. Reports that it refused before stay missing.
- Acknowledging an alert just while its notifications are being sent no longer fails with an
  internal error on MariaDB. This could happen on hubs with remote probes set up.
- An outage alert that a maintenance window dropped before it was sent is no longer
  lost. If the monitor is still down after the window, the alert is raised again, once
  any retries have failed. Before, nobody was told unless reminders were on. The same
  now happens when the alert was dropped because its channel was edited or disabled for
  a while, or its monitor was paused. Certificate and capacity alerts of remote probes
  follow the same rule. This affected monitors on the hub and on remote probes, so both
  need an upgrade. After it, an alert that was dropped earlier can be sent if its problem
  is still there.
- Deleting a monitor no longer stops the history of its remote probe. If one of the
  monitor's alerts was still being retried, the hub accepted nothing more from that
  probe, by default for up to seven days. The hub needs an upgrade to get this fix.
- `probe reset-stream` works while a certificate alert is open. It failed, and the
  probe could not start again. After a successful reset, a database monitor with a
  session or storage check could stop recording; the upgrade repairs such a probe when
  it starts. To finish a reset that failed, run the same command with the same plan
  file. Alerts for problems that are still there are sent again after a reset. Probes
  need an upgrade to get this fix.
- A remote probe records gRPC checks whose service answers that its health is unknown.
  It discarded them. They now show as pending, as they do for monitors on the hub.
  Probes need an upgrade to get this fix.
- A capacity alert of a remote probe that comes up while no alert channel is active is
  sent once a channel is active, if the problem is still there. It was never sent.
  Probes need an upgrade to get this fix.
- An escalation alert of the hub is no longer lost when other settings are saved during
  the outage. It was never sent if its step fell due before the monitor's next check, or
  if a reminder went out while it was still waiting. The hub needs an upgrade to get
  this fix.
- The delivery history shows two kinds of messages from remote probes that were sent
  but missing there: reminders after a settings save, and the summary for a channel
  that never got the outage alert. The hub needs an upgrade to get this fix.
- A remote probe no longer misses the outage of an HTTPS monitor that has both
  certificate alerts and retries on. When the site answered with an error, the probe
  discarded every failed check, so it recorded no outage and sent no alert. Probes
  need an upgrade to get this fix.
- A database monitor with a session or storage check no longer disconnects its whole
  remote probe from the hub. This happened again and again while the monitor was
  active, also with a healthy database, and results reached the hub late. The hub and
  its probes both need an upgrade to get this fix.
- A remote probe records a database monitor again that has both the session and the
  storage check on. It recorded no results at all while the database was reachable.
  With one check on, it stopped recording when a capacity alert changed between
  warning and error after a settings save. Probes need an upgrade to get this fix.
- A remote probe now sends a certificate alert that comes up while the site is
  already failing. It was dropped without being sent. Probes need an upgrade to get
  this fix.
- Saving a change on a remote probe no longer drops its alerts that are waiting to
  be sent or retried. They were dropped after any edit, even to another monitor. An
  alert is now dropped only if its own channel or template was edited, disabled or
  removed, or if the alert no longer applies. The hub's own alerts about a probe's
  connection follow the same rule. Probes need an upgrade to get this fix.
- Status history for monitors with remote probes names the regions that were
  down and why, instead of showing a dash, and shows readable text instead of
  codes such as `unconfirmed_checks` (#381).
- In split mode with network policies on, the Helm chart lets workers reach the API while
  they start. They waited forever unless the split web tier or the Cloudflare tunnel was
  on (#391).
- Claiming an alert to send no longer fails on MariaDB 11.6.2 or later because another
  transaction changed the queue at the same moment. The alert was sent later (#405, #409).

<a id="upgrade-notes-for-070"></a>

### Upgrade notes

- **Prometheus:** check that its API key has the `metrics` scope. If not, create a key
  with it and switch Prometheus over before the upgrade.
- **Retry interval:** look for monitors on the hub that have retries and whose retry
  interval differs from their interval. They confirm an outage at another time than
  before. A retry interval of 0 keeps the old timing.
- Hub migrations 100–112 on MariaDB (101–113 on SQLite) and probe migrations 018–019 run at
  startup. Back up the full database and stop the hub and its workers first. v0.6.10
  refuses to start on an upgraded database, so going back means restoring the backup.
- Upgrade the hub first, then one remote probe, then the rest. v0.6.10 probes keep working
  with a 0.7.0 hub.
- `helm upgrade --reuse-values` keeps the old chart's pins for probes installed over SSH.
  Pass your values file instead, or use `--reset-then-reuse-values`.
- An alert that was dropped before the upgrade can be sent after it if its problem is
  still there.

## [0.6.10] — 2026-12-06

### Fixed

- Hub-local regional webhook pages and escalations now include the stored
  `source_alert_id`, so receivers can correlate pages for the same incident.
- Monitor details show completed metrics and chart requests while history and
  conditions are still loading. Live updates during a chart request trigger a
  single follow-up refresh (#266). Regional charts now aggregate the entire
  selected range, including observations older than the newest 2,000.
- The bounded load driver preserves its evidence and exit status if interrupted
  while handling an HTTP failure (#306). It also keeps the received HTTP status
  when a response body is cut short and identifies the last hub snapshot when
  the probe misses its convergence deadline (#270).
- SQLite restores its connection settings whenever it replaces a physical
  connection. Migration 100 completes missed assignment cascades for deleted
  monitors so configuration refresh and scheduling can resume (#259).
- Probe connectors retry a rolled-back MariaDB deadlock transaction up to three
  times, rechecking the lease owner and database clock on each attempt (#256).
- During a replay drain, standby and cutover workers can find candidates while
  assignments change. Each claim rechecks eligibility before taking a lease.
  Local heartbeat recording avoids two MariaDB lock conflicts and briefly
  waits between attempts when another transaction changed its state (#256).
- Concurrent probes can replay observations for the same monitor without
  taking exclusive assignment locks or blocking unrelated local monitor
  leases. After a telemetry write times out, the hub verifies the current
  session and its durable progress before asking the probe to resend (#256).
- The vulnerability gate checks the resolved `golang.org/x/crypto` version,
  including module replacements, against the existing minimum of v0.59.0 (#307).

## [0.6.8]

### Fixed

- SSH probe installation accepts a hub-facing TCP port (1024–65535) distinct
  from the SSH port. Systemd listens there; Docker publishes it to container
  port 8443. Activation and resume use the stored install port. Existing
  installs keep port 8443.
- When the hub cannot reach the endpoint before enrollment, activation reports
  the readiness failure without sending the token or hiding earlier steps.

For custom ports, stage the matching 0.6.8 host helper and runtime before
preparing the remote host. See the [Helm installer instructions](charts/uptime-phoenix/README.md#prepare-a-public-linux-x86_64-probe-over-ssh-optional).

## [0.6.7]

### Security

- Update the locked DOMPurify version to 3.4.18 for
  [GHSA-qm7q-q8h9-jg8q](https://github.com/advisories/GHSA-qm7q-q8h9-jg8q).

### Fixed

- Promote gated OCI images with a pinned registry client, verify the published
  digests, and publish app charts only after the selected image jobs succeed.
- Includes the guided probe setup introduced in 0.6.6. The 0.6.6 release did
  not publish its application images; upgrade the chart directly to 0.6.7.

## [0.6.6] — image publication incomplete

### Added

- **Probes → Set up probe** guides administrators through SSH host preparation,
  systemd runtime installation, and activation/enrollment. It can skip
  preparation for an existing host or resume an installation by operation ID.
- The Helm SSH installer publishes the verified helper and runtime metadata
  for the wizard. Operators no longer enter versions, architecture, checksums,
  or sizes. This chart continues to stage the validated 0.6.4 Linux amd64 probe
  artifacts unless the operator chooses a different pinned profile.

## [0.6.4] — 2026-12-03

### Known limitations

These apply to **v0.6.4**, the documented release for the production-readiness
results. The numeric targets were not changed.

- **Backlog drain rate.** After a 24 h partition, replay drained at 4.59× the
  live arrival rate (226.6 rows/s vs 49.4 rows/s) against a 5× target. The hub
  was limited by a gp3 volume sitting at its 3,000 IOPS baseline together with
  MariaDB's default 128 MiB `innodb_buffer_pool_size`. See
  [Hub and MariaDB sizing](docs/reference/sizing.md).
- **Drain-time API and WebSocket latency, and hub CPU.** During a 1 h drain at
  1,000 assignments, WebSocket fan-out p95 was 6.71 s (target < 1 s) and hub
  CPU reached 70.8 % (target < 70 %). During a follow-up 20 min drain, control
  API p95 was 2.68 s, `assignment.replace` p95 was 4.42 s, and WebSocket p95
  was 7.06 s. A connected window at the same assignment count, with no drain,
  stayed inside the targets.
- **Regional DOWN detection.** In a four-probe regional test, one probe
  reported DOWN 45.6 s after the target was blocked, against a 44 s target.
  The monitors were configured at a 20 s interval; the observed cadence was
  20.25 s. With that cadence and a 4 s timeout, check phase alone can reach
  2×(20.25+4) = 48.5 s.
- **InnoDB deadlocks ([#256](https://github.com/fiztoz/uptime-phoenix/issues/256)).**
  During an earlier 24 h run, `Innodb_deadlocks` reached 28,719, the hub log
  recorded 20 deadlock errors (MariaDB 1213), and 4,683 attempts to record a
  local heartbeat failed with "local recording contention". A later 24 h run
  that completed the backlog and drain under full load stayed at 48 deadlocks
  and had none of those log lines. That run predates the ClaimBatch retry.
  Worker lease claims, refresh and release now retry a deadlock (see Fixed), but
  deadlocks can still occur. The connector transaction deadlock retry and any
  change to locking or isolation are deferred to v0.6.5. The issue stays open
  for that work, and one clean run is not treated as a fix.
- **A probe sample taken in the same clock tick as its evaluation can read as
  unknown (follow-up to [#302](https://github.com/fiztoz/uptime-phoenix/issues/302)).** Replay now compares a sample's observation time
  with the database clock at the clock's precision (milliseconds on SQLite,
  microseconds on MariaDB). The health evaluation still checks
  `observedAt.After(now)` at full nanosecond precision:
  `EvaluateMonitorHealth` (`internal/core/services/regional_health.go`) and
  `RegionalDisplayHealth` (`internal/core/services/monitor_regional_service.go`).
  When aggregate standby evaluates against the database clock in the same tick
  that the sample was observed, that sample counts as unknown (`clock_skew` on
  the regional display), so aggregate paging can stay on `hold` until a later
  evaluation. It is transient, nothing is dropped, and the sample is current
  state. It is not the permanent #302 loss. Truncating the health comparison is
  not part of this release.

### Not yet validated

The following were not validated for v0.6.4:

- **Production-size database migration** on a production-like disk. An in-place
  upgrade from v0.6.2 was shown on a small data set (20 monitors, 717
  heartbeats, 0.59 s downtime). A local rehearsal with 259 million heartbeat
  rows exists; a production-size run on a gp3 volume was not performed.
- **Timing across four geographic regions** over the public internet. Tests that
  needed regional separation used multiple availability zones in one region.
- **The OpenSSH monitor fixture** was not run.
- **Limited enrollment of a production canary** after the laboratory canary
  passed was not performed.
- **Live notification channels and cross-region aggregate alerting** were not
  validated.

### Security

- **Extension launches no longer expose static UI tokens.** Helm rejects the
  retired `extensions[].uiToken` setting, legacy runtime catalog entries using
  it are skipped, and frame redirects accept only clean same-origin paths.
  Tokenless extensions keep their existing capability-gated launch flow;
  private extension ingress paths must provide user-aware authorization.

- **Removed the GO-2026-5932 osv-scanner exception.** #304 raised
  `golang.org/x/crypto` to v0.59.0, which deletes `x/crypto/openpgp` and is
  past the advisory's fixed version (`v0.58.1-0.20261009181718-2f1f834330b2`).
  govulncheck and osv-scanner stay green without the ignore.

- **minimatch 11.0.8.** Raised the transitive eslint and typescript-eslint
  dependency in `web/bun.lock` from 11.0.3 to 11.0.8, which fixes
  `GHSA-cf2h-pxjq-68xw` (`CVE-2026-140008`, High, quadratic compile time,
  fixed in 11.0.7) and `GHSA-c859-jr93-m5j4` (`CVE-2026-140006`) and
  `GHSA-hqmv-qgp3-jx75` (`CVE-2026-140007`, Medium, fixed in 11.0.8).
  Those packages request minimatch `^10.x`, so the existing `package.json`
  override of `^11.0.1` is unchanged. 11.0.8 also requires
  `@isaacs/nonrecursive-glob-match` `^1.1.0`, so that lockfile pin moves
  from 1.0.3 to 1.1.0.

- **cross-spawn 7.1.2.** Raised the transitive eslint dependency in
  `web/bun.lock` from 7.0.6 to 7.1.2, which fixes `GHSA-ghv9-86vm-4v8m`
  (`CVE-2026-137199`, Windows command injection when spawning batch files
  outside `node_modules/.bin`). Other platforms are not affected. eslint
  already allowed `^7.0.6`, so no package.json override was needed.

- **Echo 4.16.6.** Bumped `github.com/labstack/echo/v4` from 4.16.3 to 4.16.6.
  `vuln.go.dev` recorded the 4.16.3 fix for `GO-2026-6872` and `GO-2026-6875`
  on 2026-11-24, so the #225 osv-scanner and govulncheck-scope exceptions for
  those advisories are removed. 4.16.4–4.16.6 also fix later advisories
  (open redirect, proxy `X-Forwarded-Proto`, Static/Proxy rewrite) that
  production does not reach.

- **Removed the picomatch GHSA-fc5q-39xc-vjpf osv-scanner exception (#273).**
  GitHub withdrew the advisory on 2026-11-18 (OSV `withdrawn`
  2026-11-18T15:38:56Z), so osv-scanner v2.7.0 reports the ignore added in
  #274 as unused, and an OSV query for npm picomatch 4.0.7 returns no
  advisories. The scan stays green without it. picomatch 4.0.7 is still in
  `web/bun.lock`; #273 is left open for its owner to close.

- **osv-scanner exception for picomatch GHSA-fc5q-39xc-vjpf (#273).** Added a
  dated ignore for picomatch 4.0.7, which has no fixed release (owner Hanafee,
  `ignoreUntil = 2026-12-18`: valid through 2026-12-17, CI fails again from
  2026-12-18). It is build-time only: dev tools (vite, tinyglobby/fdir,
  typescript-eslint) and the production dependency `@inlang/paraglide-js`
  (through its Vite plugin, unplugin) use it while building, and it is not in
  `web/dist`, the Go binary or the images. Removed the deepmerge
  GHSA-gcqx-w48m-w2h4 ignore: the advisory was withdrawn on 2026-11-16, so
  osv-scanner reports the ignore as unused. deepmerge 4.3.1 is still in
  `web/bun.lock`.

- **Echo 4.16.3 (CVE-2026-118653, CVE-2026-118651).** Echo 4.16.1 was in the
  affected range of both advisories (`RealIP()` trusting spoofed forwarded-IP
  headers when no `IPExtractor` is set, and the proxy middleware forwarding a
  client-supplied `X-Real-IP`). Neither was reachable: both Echo servers set
  an explicit extractor, and the default rate limiter and proxy middleware are
  not used. The upgrade clears Dependabot alerts #9 and #10, drops the two OSV
  exceptions for them, and turns the unset-extractor test controls into
  downgrade guards.

- **A configured push HMAC secret is required.** `POST`/`GET /api/push/:token`
  used to verify `X-Signature` or `X-Hub-Signature-256` only when the header
  was present, so a monitor with `hmac_secret` set still accepted an unsigned
  push from anyone who knew the token. A set secret now rejects a missing or
  wrong signature with 401. Monitors without `hmac_secret` still accept an
  unsigned push. The signed string remains `token|STATUS|msg` using the parsed
  status (`UP`/`DOWN`), not the raw request text.

- **Non-aggregate alerts cannot wear the aggregate prefix.** Operators tell a
  hub aggregate page from a per-region page by a message line that starts with
  `AGGREGATE `. Push text and check output are caller-controlled and were
  copied into that message, so a push could open with the same prefix. Default
  notification bodies now prefix such a line with `check: ` unless
  `delivery_scope` is `aggregate`. Aggregate pages are unchanged.

- **TOTP codes are single-use, and turning 2FA off needs a current code
  (#123).** Each accepted code's time step is consumed atomically in the
  database (migration `090`), so a code that completed a sign-in, confirmed
  enrolment or disabled 2FA is refused if it is presented again, across
  tickets, hubs and restarts. `POST /api/auth/disable-2fa` now requires a
  current authenticator code in `token` as well as `password`; a missing code
  returns 400 and a wrong or already-used code returns 401, leaving 2FA on. The
  password is checked first, so a wrong password does not burn the code. The
  settings page asks for the code next to the password. API clients that
  disable 2FA must send the new field.

### Added

- **Probe detail shows the queue the probe reports (#157).** The hub now
  stores the durable queue a remote probe states in each accepted health frame
  (`queue_bytes`, `oldest_queued_at`) together with the hub time it accepted
  that frame (migration `092`, SQLite and MariaDB), under the same fence as
  last contact. `GET /api/probes` and `GET /api/probes/:probe_id` expose it as
  `reported_queue_bytes`, `reported_oldest_queued_at` and `queue_reported_at`
  (null until the probe first reports). The probe page labels it "reported by
  probe" with the report's age; zero reads "Nothing queued" and a probe that
  never reported still reads "Not tracked by the hub yet". `queue_bytes` and
  `oldest_queued_at` stay null: the values are self-reported display evidence,
  not a hub-verified backlog, and feed no status or alert.

- `GET`/`PUT /api/probes/:probe_id/watchdog` (admin session or admin
  write-scope API key) reads and replaces a probe's offline-alert watchdog
  settings, so probes enrolled through the API or UI can turn on probe-down
  alerts without `phoenix-probe-admin` (#120). The watchdog stays off until an
  explicit PUT; `expected_revision`, `enabled` and `notification_ids` are
  required, omitted timings take the same defaults as `phoenix-probe-admin
  watchdog` (90 s lost, 30 s recover, no resend, from one shared source), and
  enrollment never picks channels. Unknown fields and explicit nulls are
  rejected. A save is the desired setting only, not an
  applied receipt. Stale revisions and disabled probes answer 409, an unwired
  hub answers 501, and `PROBES_ENABLED=false` answers 503.

### Fixed

- **The probe watchdog's `--lost-after-seconds` help and docs now say when the
  deadline starts ([#258](https://github.com/fiztoz/uptime-phoenix/issues/258)).** It counts from the last healthy
  application-health frame, not from the disconnect, so with the 90-second
  default a network cut is usually detected 75 to 95 seconds later. The CLI help,
  `docs/multi-region/PROTOCOL.md` and the M2 operator guide say so. The timer
  itself is unchanged.
- **SQLite no longer drops same-millisecond probe replay samples from current state ([#302](https://github.com/fiztoz/uptime-phoenix/issues/302)).**
  Replay compared the sample's observation time, which has nanosecond precision,
  with the database clock, which SQLite reports in milliseconds. A sample taken
  in the same millisecond as its ingest therefore looked like future evidence:
  it was archived but never became current, so standby and paging could stay on
  `hold`. The comparison now truncates the sample to the clock's own precision
  (milliseconds on SQLite, microseconds on MariaDB). Evidence a full clock tick
  ahead is still treated as future.

- **Reconnect backoff resets after one second of a validated health frame (#257).**
  The reconnect delay (1, 2, 4, 8, 16, then 30 s, with ±25% jitter) used to
  reset the failure count only after 30 s of healthy operation. A short
  0.3–8 s network blip therefore left the probe offline for about 25–30 s,
  and repeated blips could add up to a watchdog `lost` even though no single
  drop approached the lost-after setting. The count now resets to the first
  step after one second since a validated application-health frame. Degraded
  frames count as contact; a handshake alone does not. The 30 s backoff cap
  is unchanged. Split from #262.

- **Worker lease claims survive a MariaDB deadlock (#256).** `ClaimBatch` ran as
  a single transaction, so a deadlock (1213) against another worker's lease
  writes during a replay drain surfaced as a failed claim. It now retries the
  whole transaction with the same bound as refresh and release: at most four
  attempts, no backoff, 1213 only. Each attempt drops the aborted candidates and
  re-samples the admission window. A deadlock that meets a canceled or expired
  context is no longer retried and is returned wrapping the context error as
  well as the 1213, so `errors.Is(err, context.Canceled)` holds for claim,
  refresh and release.

- **Worker lease refresh and release survive a MariaDB deadlock (#256).** The
  refresh's locking read walks `idx_monitors_lease` and then the primary key,
  while the release `UPDATE` walks the primary key and then rewrites the
  `idx_monitors_lease` entries it moves. The two could deadlock (1213), and the
  victim surfaced as a refresh or release error. Both now retry a 1213, making
  at most four attempts (the first try plus three retries) with no backoff, as
  monitor delete already did. Lock-wait timeouts and all other
  errors are still returned.

- **Slack names the aggregate page in its header.** The Slack header block used
  only the monitor name, so in `both` delivery mode the regional page and the hub
  aggregate page for the same monitor looked the same at a glance. The header
  now ends in ` (aggregate)` for the aggregate page, as every other provider's
  title already did.

- **One failed notification send no longer silences an aggregate-paging monitor
  (#211).** Every provider error is recorded as `ambiguous` and a crashed send
  stays `in_flight`; neither ever resolves. Drain waited on them across the
  monitor's whole history, so after one transient error (a Slack 5xx, a webhook
  timeout) a later drain held every member probe with aggregate paging stopped,
  and nothing paged. Disabling the opt-in or setting the monitor back to
  `regional` also drains, so there was no escape. One old failure also refused
  every later quiesce. Cutover now waits only for sends that may still be
  running (inside their budget plus one minute). Journal rows are kept as
  recorded. A release with ambiguous sends under its barrier logs one warning,
  since a regional page may duplicate one of them.
- **A stalled aggregate cutover no longer holds its probes indefinitely (#209).**
  A probe that quiesced for an `aggregate`/`both` cutover suppresses its
  regional availability paging until the barrier activates or drains. If
  another member never finished (offline, slow, refusing busy, or blocked by a
  permanent refusal), the barrier waited forever, and an outage seen only from
  the quiesced probes' regions paged nobody. A barrier that has not activated
  within 5 minutes now drains through the normal resume path with reason
  `cutover_deadline_exceeded`, which is logged once at error level. The monitor
  then waits 15 minutes before trying a new barrier, doubling for each
  consecutive failure up to 24 hours.

- **Status History keeps the time the status changed (#197).** On the monitor
  detail page, every live heartbeat with the same status overwrote the leading
  row's time and message with the latest check, so "Up since 11:33" read as
  the time of the last check and a Down row hid when the outage began. The row
  jumped back whenever the history was refetched. Live beats now only add a
  row when the status changes.

- **The monitor detail page reports failed history, chart and stats requests
  (#193).** Each request's failure was caught and replaced with empty data, so
  a backend error read as "this monitor has no data": the metrics showed "—",
  the chart said "No response-time data", and the next live heartbeat drew one
  full-width bar captioned "1 checks". Each section now shows its own error
  with a Retry, a failed refresh keeps the last good data, and a live beat no
  longer seeds a stream whose load failed. A local-only monitor's history also
  no longer fails when the overall (multi-region) reconstruction fails, since
  it never uses it. A multi-region monitor still returns the error rather than
  its local checks: those are one region's measurements, not the overall
  status.

- **The Overall Health Timeline is drawn to time (#194).** A multi-region
  monitor's strip drew each health interval as an equal-width pill, so a
  10-second interval looked as long as a 10-hour one and a day of UP was one
  full-width bar. Intervals are now as wide as they last over the 24 h window;
  local and regional checks keep their equal widths. The overall history also
  starts at the monitor's creation instead of 24 h back, so a new monitor no
  longer opens with an UNKNOWN interval from before it existed; the strip
  marks that time as not monitored. A live heartbeat with the same status now
  extends the current interval instead of adding one per check.

- **Response-time charts now cover their whole labelled window (#195).** The
  public status page's "24 h" chart kept only the newest 500 heartbeats before
  bucketing, so a 60 s monitor showed about 8 h (~35 of 96 intervals). The
  authenticated monitor chart kept the newest 2000, which cut a 24 h range to
  ~16.7 h at a 30 s interval. Both charts now aggregate the full window in the
  database (min/avg/max per bucket and downtime/unknown runs, on SQLite and
  MariaDB), so only bucket rows and a capped number of intervals leave the
  database. The JSON shape is unchanged.

- **A probe restored from an older data-directory backup stores history again
  (#192).** A restored probe restarts its stream from an older acknowledged
  cursor and numbers new events with sequences the hub already committed. The
  hub compared each one with its committed receipt, found a different digest
  and refused the whole batch, every time, without logging anything. The probe
  reconnected into the same refusal, showed as Disconnected, and its regional
  history froze while the badge stayed current. A reused sequence is now
  rejected as `sequence_reused` and is never stored over committed evidence.
  Identical replays are still duplicates, and the stream resumes past the hub
  cursor. The hub logs the reused range, a probe behind the hub cursor, and an
  unreconcilable gap at error level. The Regional health bar is dimmed and
  labelled stale when its newest beat is older than the row's freshness window.
  The explicit stream reset in the restore runbook remains the lossless path.

- **Overall health history keeps up under load (#196).** The projection that
  builds `monitor_health_history` fell hours behind on a hub with 100 monitors
  × 10 probes, and most batches hit their 10 s timeout. Each work item ranked
  every observation the monitor had ever received to find its "seed" samples.
  Observations are never pruned, so the cost grew with the age of the install.
  It now finds seeds with indexed per-stream lookups that read only rows newer
  than the freshness lookback. Per-probe minute rollups also read only their
  own probe's evidence instead of all of the monitor's probes. On MariaDB with
  12 h of 10-probe history, row reads per item fell from about 27,000 to about
  650, and no longer grow with history. A batch that uses up its time after
  finishing items no longer counts as a failure and pauses for 2 s. 1h/1d
  rollups now run ahead of the overall backlog instead of waiting behind it.

- **Insights counts one outage per outage, not one per minute (#198).** For a
  monitor with overall health history, the Outages count (and its sort and
  "most interrupted" ranking) counted every DOWN row. The projection stores one
  row per minute bucket, so one 7-hour outage showed as 459 outages. Outages
  are now counted per contiguous PENDING/DOWN run that began in the window, the
  same rule the heartbeat path uses: UP, UNKNOWN or a gap in the history ends a
  run.

- **A refused aggregate cutover no longer silences a monitor's pages (#191).**
  With `PROBES_AGGREGATE_PAGING_ENABLED=true`, moving a monitor to
  `aggregate` sends `delivery.quiesce` to every member source. A source that
  still has an unresolved earlier provider attempt for the monitor refuses it
  with `delivery_provider_busy`. The refusal is correct, but it left the
  source's aggregate hold engaged, so regional pages for that monitor stopped
  while aggregate paging could never start. An ambiguous attempt (any failed
  provider send) is never cleared, so the refusal and the silence were
  permanent. A refused quiesce no longer suppresses regional paging on remote
  probes or on the hub-local source; the hold starts only when the quiesce
  succeeds. Gates that older probes left in `quiescing` stop suppressing as
  soon as the probe is upgraded. The hub also no longer opens a barrier for a
  remote-only monitor while its own journal holds an unresolved attempt for it,
  since that barrier could never finish and would hold every probe. The
  cutover itself still waits, as before, until every source can quiesce.
  Operative cutover and aggregate standby errors are now logged with the error
  and the monitor ID.

- **The hub no longer crash-loops with M7 aggregate paging enabled (#189).**
  With `PROBES_AGGREGATE_PAGING_ENABLED=true`, the aggregate delivery worker
  panicked with `index out of range [0] with length 0` whenever it polled an
  empty queue, which is the normal idle state. The claim read a slice query
  and expected `sql.ErrNoRows` for "nothing due", but Bun returns an empty
  slice instead. An idle claim now returns "not found" and `ProcessNext`
  reports no work.

- **A config push no longer shows a remote probe as disconnected for seconds
  (#128).** A new configuration revision is delivered by ending the probe's
  session and reconnecting. That deliberate rollover was counted as a
  connection failure: it paid the reconnect backoff, escalating to 2, 4, 8 and
  16 s when pushes came less than 30 s apart, while the released session read
  as `disconnected`. It was also reported as "probe connection unavailable".
  A rollover now reconnects at once, with no backoff and no error report. Real
  failures, such as a failed lease renewal, keep the backoff.

- **An unusable probe queue report no longer freezes last seen.** A health
  frame can carry a queue the hub will not store (a negative size, a size and
  oldest time that disagree, or an oldest time that is not a positive UTC
  microsecond). Recording contact used to reject that whole write, and the
  connector treats a record error as diagnostic, so `last_contact_at` stayed
  put while the probe kept sending. The hub now stamps last seen for the live
  session and leaves `reported_queue_bytes`, `reported_oldest_queued_at` and
  `queue_reported_at` as they were. A stale owner, generation or lease still
  changes nothing.

- **Aggregate titles use the same suffix on every default channel.** Gotify,
  Teams, email, Slack, LINE, Telegram, Bark and Feishu status titles now end
  in ` (aggregate)` for a hub aggregate page, matching the webhook and the
  other senders. Regional and local titles are unchanged.

- **Startup waits for MariaDB instead of exiting (#163).** When the database is
  not accepting connections yet (for example right after a host reboot),
  Phoenix retries the connection with backoff (500 ms doubling to 5 s) for up
  to `DB_CONNECT_TIMEOUT_SECONDS` (default 60; 0 = one attempt), logging a
  warning per failed attempt. Errors the server returns, such as bad
  credentials or an unknown database, still fail immediately.

- **The WebSocket hub stops cleanly on shutdown (#165).** Closing the event
  bus closes every subscriber channel; the hub's fan-out loop kept reading
  zero-value events from them in a hot loop and logged a
  `ws hub: dropping event with no resolvable monitor id type=""` warning for
  each one until the process exited. The loop and the stats worker now exit
  when the bus closes, without logging.
- **Aggregate alerts identify their scope (#174).** Aggregate webhook bodies
  now carry `delivery_scope: "aggregate"` and the aggregate `source_alert_id`,
  and aggregate titles end in ` (aggregate)` (`api is DOWN (aggregate)`), so a
  receiver in `both` mode can route and dedupe the hub page apart from the
  per-region pages. Regional and unscoped local alerts are unchanged.

- **The probe panel names the saved alert delivery mode (#175).** It always
  said alerts are delivered per region. It now says regional, aggregate or
  both, and the notification channel form explains delivery scope and how to
  tell the alerts apart (`alert.delivery_scope`, the `AGGREGATE` prefix).

- **The Makefile no longer offers migrate targets that cannot run (#176).**
  `make migrate-up`, `migrate-down` and `migrate-status` called a
  `./cmd/migrate` that does not exist. They are removed; the hub applies its
  migrations on boot. `make m6-backend-harness-gate` now checks that every
  `./cmd/...` package a recipe names exists.

- **A crash no longer loses the first DOWN page on the default delivery path
  (#179).** With probes off, the hub sent the initial DOWN notification in
  memory after opening the alert. A crash before that send finished lost it,
  and with `resend_interval` 0 the outage was never announced. Alerts now
  record when their first notification was attempted (migration 093,
  `alerts.initial_notified_at`; existing alerts are backfilled as sent). After
  a restart, the next DOWN check sends any open, unacknowledged alert that was
  never attempted, once. A crash after the provider accepted but before the
  mark committed can still send a duplicate.

- **The runbook says what a hub database restore does to sessions (#177).**
  Sessions signed with the same `JWT_SECRET` stay valid after a restore. The
  restore section now says so and gives the rotation steps to follow after a
  suspected compromise.

- **Push monitors go DOWN when pushes stop (#161).** The scheduler no longer
  records the passive checker's "awaiting first push" PENDING every interval
  (which also flipped UP/PENDING as important rows). It records nothing while
  the latest push is younger than the monitor's interval, and a DOWN
  ("push: no push received in the last Ns", retries apply) once it is older,
  so a stopped pusher alerts and the next push recovers it to UP. A new push
  monitor gets one interval from creation before it can go DOWN. The deadline
  has a 2 s grace for second-precision heartbeat times and jitter, and it
  counts from when the scheduler started watching the monitor, so a restart,
  upgrade, or resume never turns into a DOWN by itself.

- `POST /api/monitors` no longer silently drops `alert_delivery` (#158). The
  create body now accepts it as part of the explicit initial assignment set
  (alone it means `["local"]`/`any_down` with that mode) and validates it the
  same way as `PUT /api/monitors/:id/probes`: an unknown value is 400
  `invalid_alert_delivery`, `aggregate`/`both` is 400
  `aggregate_paging_disabled` while `PROBES_AGGREGATE_PAGING_ENABLED` is off,
  and a non-regional mode from a non-admin creator is 403. A refused create
  writes nothing.

- **Push endpoint errors are no longer silent or misreported (#164).**
  `GET/POST /api/push/:token` returned 404 for *any* monitor lookup failure
  (including database errors), ignored assignment read errors, and returned 500
  with no log line when recording the heartbeat failed. A database error now
  returns 503 and every 5xx is logged with the monitor id (never the token); an
  unknown token is still 404, and a transient local-state conflict is 503 so the
  pusher can retry.

- **Heartbeats are no longer dropped on MariaDB Error 1020 (#162).** Every local
  heartbeat marks its history buckets in `probe_dirty_buckets`, probes or not,
  while the history projector rewrites the same rows. Under MariaDB's snapshot
  isolation (default since 11.6) that surfaced as `Error 1020: Record has
  changed since last read` and the scheduler dropped the heartbeat. The local
  commit now treats 1020 like a deadlock and retries from a fresh read.

- `alert_delivery: aggregate` or `both` is now refused with 400
  (`aggregate_paging_disabled`) while `PROBES_AGGREGATE_PAGING_ENABLED` is off.
  Previously it was stored and reported but never paged (#119). The gate covers
  assignment replace, monitor clone, and config-as-code plan and apply: plan
  reports the monitor as invalid and apply writes nothing. A clone is a new
  monitor, so cloning a source whose stored mode is aggregate or both is refused
  until the source is set to regional or the flag is on. An existing stored mode
  is kept: edits that omit or echo it still work, and moving it to regional is
  always allowed. With the flag on, both modes are accepted everywhere.
- **probes:** a remote probe's `last_seen_at` is now the persisted time the hub
  last accepted an authenticated health frame from it (migration 091,
  `probe_sessions.last_contact_at`). It is fenced to the live session
  generation, never moves backward, freezes on disconnect, and survives
  restarts, so a `Disconnected` probe shows when the hub last heard from it
  instead of an inferred source time. Execution status is unchanged (#133).

## [0.6.2] — 2026-10-28

Use 0.6.2 rather than 0.6.1. v0.6.2 is the first signed release whose arm64
images contain arm64 binaries.

### Fixed

- **Release arch check pulled platforms by the index digest (#111).**
  `scripts/release/verify-image-arch.sh` created a container for each platform
  from the image index digest with `--platform`. On Docker's classic image
  store, which GitHub runners use, the second platform failed with
  `cannot overwrite digest`. Each platform is now checked by its own manifest
  digest from the index, and a regression test that models the classic store
  runs in `make release-image-gate`.

### Known issues

- **v0.6.1 was published unsigned and has no GitHub Release.** Because of the
  release-check bug above, the v0.6.1 publish jobs stopped after pushing. The
  `uptime-phoenix`, `uptime-phoenix-api`, `uptime-phoenix-worker` and
  `uptime-phoenix-probe` 0.6.1 images have no cosign signature (only
  `uptime-phoenix-web` was signed), and no GitHub Release or binaries were
  created. The 0.6.1 images and chart do contain the correct architecture, but
  they cannot be verified with cosign. The v0.6.1 tag and images are left in
  place.

### Upgrade notes

- No schema migrations and no configuration changes compared with 0.6.1. The
  application is the same as 0.6.1. Deploy 0.6.2 (images and chart) instead of
  0.6.1, and replace any 0.5.1/0.6.0 images on arm64 hosts with 0.6.2.

## [0.6.1] — 2026-10-28

### Fixed

- **arm64 images now contain arm64 binaries (#108).** The `linux/arm64`
  variants of the published 0.5.1 and 0.6.0 images (`uptime-phoenix`,
  `uptime-phoenix-api`, `uptime-phoenix-worker`, and `uptime-phoenix-probe` in
  0.5.1) contained x86-64 binaries, so containers on Graviton/ARM hosts exited
  with `exec /uptime-phoenix: exec format error`. The Go builder stages of
  `Dockerfile` and `Dockerfile.split` gave the BuildKit platform args defaults
  (`ARG TARGETARCH=amd64`), which replaced the value derived from `--platform`.
  They are now bare `ARG TARGETOS` / `ARG TARGETARCH`. amd64 images are
  unchanged.

### Changed

- **Release-time ELF architecture verification (#108).** After each image push
  and before cosign signs it, the release workflow extracts the binary from
  every platform of the pushed digest and fails if its ELF machine does not
  match the platform. The release dry-run and CI now build exactly like
  publish (`--platform` only, no `TARGET*` build-arg overrides), CI builds and
  checks every Go image for amd64 and arm64, and `make release-image-gate`
  rejects platform ARG defaults statically.

### Security

- **go-jose bumped to v4.1.6 (#110).** `github.com/go-jose/go-jose/v4`
  v4.1.4 → v4.1.6 (GHSA-mgcc-cww5-fp2q); indirect via `coreos/go-oidc/v3`
  for OIDC login. govulncheck reported it unreachable.
- **osv-scanner exceptions refreshed (#110).** Added a dated ignore (until
  2026-12-15) for GHSA-gcqx-w48m-w2h4 in deepmerge 4.3.1, which has no fix and
  is used only at build time by `@sveltejs/vite-plugin-svelte`, not shipped.
  Removed three ignores that no longer match anything.

### Upgrade notes

- No schema migrations and no configuration changes. On arm64 hosts, replace
  0.5.1/0.6.0 images with 0.6.1; amd64 deployments can upgrade at leisure.

## [0.6.0] — 2026-10-26

### Added

- **Aggregate paging for multi-region probes (M7, default-disabled).** Desired
  `alert_delivery` (`regional`, `aggregate`, `both`) is stored on assignment
  sets and carried in probe config (#81). With `PROBES_AGGREGATE_PAGING_ENABLED`,
  a receipt-backed cutover moves every source through quiesce, apply, active,
  drain and resume before the hub pages from aggregate incidents: AGGREGATE
  suppresses regional availability alerts, BOTH keeps them. Provider sends are
  re-authorized against the database clock immediately before I/O and recorded
  in attempt journals (#84). Regional paging is unchanged while the flag is off.
- **Optional SSH probe provisioning (M8, admin-only, default-disabled).** With
  `PROBE_SSH_INSTALL_ENABLED`, an admin installs a regional probe on a Linux host
  over SSH with a pinned host key: read-only host preflight, a durable install
  journal of one-shot Ed25519-granted steps, activation (init, registration,
  service start, enrollment) and exact cleanup. Fixed 422 codes report every
  refusal; remote output and the enrollment token are never stored (#86).
  Accepted on AWS Ubuntu 24.04 arm64 and amd64.
- **Docker install path for M8.** `POST /api/probe-installs` with
  `mode: "docker"` and an image pin installs the probe as a container from the
  operator's OCI layout. The host helper loads only the pinned image and runs it
  as root with `CAP_NET_RAW` only, `no-new-privileges` and a read-only root
  (#99). See `docs/multi-region/M8_DOCKER_INSTALL.md`.
- **One-time SSH password host bootstrap for the M8 probe installer.** Admins can
  now prepare a probe host from the hub with an SSH password
  (`POST /api/probe-host-bootstraps`, and *Prepare host (SSH password)* on the
  Probes page) instead of the manual root setup. The hub:
  - checks the pinned host key before sending the password;
  - installs the pinned `phoenix-probe-admin` helper, its stage-authority public key
    and a `restrict` forced-command `authorized_keys` entry for the deployment key
    (atomically and idempotently; it never rewrites unrelated lines and refuses
    conflicts rather than overwriting them);
  - verifies the restricted key with the real install preflight.

  The password, also used for `sudo -S` when the user is not root, lives only for
  that request. It is never stored, logged or returned. The endpoint is admin-only
  and rate-limited to 5 attempts a minute. Installs still use the restricted key
  only. See `docs/multi-region/M8_HOST_BOOTSTRAP.md`.

### Security

- Monitors and notifications now reach only what their **owner** may reach
  (#88). Those owned by an admin are refused only the always-blocked floor:
  link-local (`169.254.0.0/16`, `fe80::/10`, including `169.254.169.254`),
  cloud metadata (`fd00:ec2::254`, `100.100.100.200`, Azure `168.63.129.16`),
  multicast and unspecified addresses, which nothing can allowlist. Those owned
  by a non-admin (or by a deleted user) are also refused loopback, RFC 1918,
  CGNAT and IPv6 ULA destinations unless an operator lists them in
  `OUTBOUND_ALLOWED_CIDRS` (Helm `outbound.allowedCIDRs`). Remote probes apply
  the floor only. The check runs on the resolved address at dial time, so
  redirects, DNS rebinding and IPv4-mapped/NAT64 forms are covered for HTTP(S),
  S3, WebSocket, TCP, gRPC, RabbitMQ, MQTT, DNS (the resolver dial), SNMP and
  ping checks, and for every HTTP and SMTP notifier. Through `HTTP(S)_PROXY` or
  a monitor proxy, the target is resolved and checked before the request is
  handed to the proxy. **Upgrade:** admin-only installs need no change; a
  startup warning counts non-admin-owned monitors whose targets are now
  refused. See RUNBOOK "Outbound guard".
- Admin-only now (#88): `docker` and `database` monitors (the database drivers'
  dialers are not guarded), assigning a monitor `proxy_id`,
  `save_body_on_error`/`save_body_on_success` (only on admin-owned monitors),
  and changing the destination of a notification an admin created. The monitor
  form hides these options from non-admins.
- For non-admin-owned monitors, JSON-assertion failures and OAuth2 token
  errors no longer echo response content; admin-owned monitors keep the
  truncated actual value (#88).
- The chart NetworkPolicy keeps in-cluster HTTP(S) targets reachable (a
  `namespaceSelector` peer) and excludes the metadata addresses from its
  `ipBlock` egress peers (#88).
- **Breaking:** `JWT_SECRET` is now required and must be at least 32 bytes;
  the published default secrets were removed from compose files, the Helm
  chart and docs (#87). This applies to **every** binary that loads the hub
  config, including the split `worker` and `phoenix-probe-admin`: the chart
  and both compose files now give the worker the API's key, but a
  hand-written worker manifest or compose file must add the same
  `JWT_SECRET` as the API or the worker exits at start. `make run`, `make dev`
  and `make dev-split*` use a per-checkout random key in
  `.secrets/dev_jwt_secret`.
- Monitor and notification secrets (webhook URLs, tokens, DSNs, auth
  headers, URL passwords, the push monitor's `hmac_secret`, and webhook
  headers saved as a JSON string) are write-only. API and WebSocket
  responses carry `__REDACTED__`; sending it back on update keeps the stored
  value. A push monitor's token is still shown to users who can edit that
  monitor (#89). A masked list entry that cannot be matched to its stored
  entry is refused with 400 instead of being restored by position.
- A monitor's displayed target (WebSocket cards, notification messages)
  never carries credentials: a database monitor shows `host:port/db`, not
  its DSN, and URLs lose their `user:password@` (#89).
- The webhook notifier now sends extra headers saved as a JSON string (the
  form's "Extra Headers (JSON)" field), which were silently ignored, and
  rejects headers that are not a JSON object of strings when saved.
- Sign-in is throttled: login, 2FA and passkey verification share a per-IP
  budget (10 failed attempts per minute); five failed password or TOTP
  attempts from one client IP back that IP off the account exponentially
  (30 s doubling to 15 min); fifty from any mix of IPs back off the account
  for everyone; a 2FA ticket is spent after five codes. Accounts are keyed by
  stored user ID, so collation variants of a username share one budget, and
  attempts are reserved before the password check so parallel requests
  cannot exceed it. See docs/RUNBOOK.md, "Sign-in lockout", for unlocking
  (#90).
- **Breaking (Helm, split web):** the web pod runs as uid 101 on a read-only
  root with `seccompProfile: RuntimeDefault`, listening on 8080 (the Service
  port stays 80). Images built from this tree use nginx-unprivileged. The
  chart also mounts `/run` and `/var/cache/nginx` as emptyDirs, so the
  already-published root-based `uptime-phoenix-web` image (0.5.1 and older)
  runs unchanged under the new security context; anything that reached the
  web pod's port 80 directly (custom NetworkPolicies, PodMonitors, sidecars)
  must use 8080. Every chart workload, including the backup, partition,
  rollup and migrate jobs, runs non-root under `seccompProfile:
  RuntimeDefault` (#91).
- **Breaking:** creating the first admin from the web UI now needs the one-time
  setup token that the server logs at startup while it has no users and no
  `BOOTSTRAP_USERNAME`/`BOOTSTRAP_PASSWORD`. The token is derived from
  `JWT_SECRET`, so every replica logs the same one; `JWT_SECRET` (now required, #87) keeps it
  unguessable.
  First-user creation is now atomic across replicas: concurrent sign-ups on
  an empty install create exactly one admin (#92).
- **Breaking:** `docker-compose.yml`, `docker-compose.split.yml` and the Helm
  chart now default to `PRODUCTION=true`, `LOG_LEVEL=info` and no bootstrap
  admin password. Production mode serves a strict Content-Security-Policy:
  `script-src` allows only the SPA's own files and the SHA-256 hashes of its
  inline bootstrap script, computed from the embedded build at startup. Use
  `docker-compose.dev.yml` for the old relaxed local defaults. The chart now
  refuses `bootstrap.enabled` without a password or existing Secret. The
  binary's own default stays `PRODUCTION=false` (#92). Upgrade notes:
  Helm releases that kept `bootstrap.enabled: true` after removing the
  password must set `bootstrap.enabled: false` (the chart now fails to render
  otherwise); production mode also turns CORS to deny-by-default, so browser
  code on another origin that calls the API must be listed in
  `CORS_ALLOW_ORIGINS` (same-origin UI, the split nginx proxy and badge
  images are unaffected).
- CI pins every action to a commit SHA, its token is read-only by default,
  and only the docker job gets `actions: write` (for the build cache).
  `make action-pins` and CI fail on any tag-only `uses:` (#92).
- Dependencies: echo 4.16.1, dompurify 3.4.17 and a refreshed `web/bun.lock`.
  CI runs osv-scanner over `go.mod` and `web/bun.lock`. The advisories that
  can't be fixed yet are recorded, with reasons and an expiry date, in
  `osv-scanner.toml` (#92).
- Dependabot version PRs wait out a 7-day cooldown (14 days for Go and npm
  majors). A gitleaks pre-commit hook (`.pre-commit-config.yaml`,
  allowlist in `.gitleaks.toml`) and `make secrets-scan` catch committed
  secrets (#92).
- The chart NetworkPolicy no longer opens 3000/80/8080 egress to every
  destination for the tunnel: in-release traffic is scoped to this
  release's pods, and cloudflared alone may reach Cloudflare's edge on 7844.
- Align active build, CI, release, Docker, E2E and offline verification pins to
  Go 1.26.10, fixing the reachable standard-library advisory GO-2026-6809
  (distrust compromised intermediate certificates in `crypto/x509`).
- Update Go modules, including `golang.org/x/net` v0.60.0, and align active build,
  CI, release, Docker, E2E and offline verification pins to Go 1.26.9. This fixes
  the reachable standard-library vulnerabilities that blocked dependency PRs;
  vulnerability scanning remains mandatory and unsuppressed.
- SvelteKit 3.1 and adapter-static 4 (#105) close two SvelteKit advisories
  (GHSA-27mw-82g8-phjj, GHSA-pfhg-q3qv-9q6r). Neither was reachable: the app
  uses no `setHeaders` and no `use:enhance`.

### Fixed

- Regional history keeps the newest rows when timestamps tie (#71).
- Edge maintenance observations are recorded (#72); deleting a monitor removes
  its partitioned heartbeat history (#73).
- Delayed outage summaries persist across edge recovery (#74), and a failed
  ingest health state holds until durable replay recovers (#75).
- Replay acquires observation-assignment and history-commit locks in a fixed
  order, removing MariaDB deadlocks (#77, #78).
- Status-page recovery filters before reading health (#79).
- `phoenix-probe-admin help` (and usage errors) no longer require
  `JWT_SECRET`; only the subcommands that open the hub database load its
  config. The release artifact check runs `help` on the built binary.

### Changed

- Go toolchain 1.27.3 across `go.mod`, CI, release and every Docker builder
  (#104); golangci-lint v2.15.0 and govulncheck v1.9.0 in CI (#104, #106).
- The frontend uses SvelteKit 3: project config moved from `svelte.config.js`
  into `vite.config.ts`, and `$lib` imports became the `#lib` subpath import
  (#105).
- Dependabot updates `web/` with the `bun` ecosystem; the `npm` entry failed on
  every run because it cannot update `bun.lock` (#105).
- Go module, GitHub Actions and frontend dependency updates (#82, #83, #101,
  #103).

### Upgrade notes

- **Read the four Breaking entries under Security before upgrading:**
  `JWT_SECRET` (at least 32 bytes) is required by the API, the worker and
  `phoenix-probe-admin`; the first web sign-up needs the setup token from the
  server log; the split web pod listens on 8080; compose and Helm default to
  production mode (strict CSP, CORS deny-by-default, no bootstrap password).
- Monitors and notifications owned by non-admins can no longer reach private
  addresses unless they are listed in `OUTBOUND_ALLOWED_CIDRS`. A startup
  warning counts the affected monitors. Non-admins can no longer create or
  reconfigure `docker` or `database` monitors; existing ones keep running.
- Hub migrations 076–089 and edge migrations 015–017 run at startup. Back up a
  populated MariaDB first and stop old writers during the migration, as for
  0.5.0.
- M7 aggregate paging and M8 SSH provisioning stay off until
  `PROBES_AGGREGATE_PAGING_ENABLED` / `PROBE_SSH_INSTALL_ENABLED` are set.

## [0.5.1] — 2026-10-06

### Fixed

- Monitoring and release regressions (#52–#67, #69), including migration 075.

### Changed

- Go module updates (#68); chart version 0.5.1 (#70).

## [0.5.0] — 2026-10-04

### Added

- **Opt-in multi-region probes.** Autonomous probes continue checks and
  source-owned alert delivery while disconnected, then synchronize configuration,
  current state, and durable telemetry with the hub. Includes protected enrollment,
  credential/certificate rotation, watchdogs, and recovery operations. (#49)
- **Regional monitoring and fleet administration.** Regional health/history,
  probe assignments, diagnostics, source-aware alerts, and backup/config admission.
  Helm supports probe configuration for API/worker deployments, and releases now
  include the standalone probe image and operator binaries. (#49)

### Fixed

- Hardened MariaDB migrations and concurrent monitor changes, deterministic
  latest-heartbeat ordering, and indexed history queue selection. (#49)
- Migrated chart layers to LayerCake 11's reactive context and synchronized the
  Bun lockfile. Browser coverage verifies rendering, resizing, range changes,
  and tooltip values. (#48)

### Changed

- Updated Go dependencies and Docker QEMU setup; preserved CGO-free builds. (#45, #48)
- Consolidated validation results and reproduction guidance; environment-specific
  UAT/load scripts and raw artifacts are kept outside version control. (#50)

### Upgrade notes

- Probes remain disabled by default. Enabling them requires an installation-key
  Secret; follow the [operator requirements](docs/multi-region/M6_OPERATOR_REQUIREMENTS.md).
- Before upgrading a populated MariaDB installation, back up the database,
  preserve credentials/PVCs, and stop old application writers during migration.
- Delayed or incomplete historical uptime is an accepted limitation. Full
  operational acceptance, including representative off-host restore and the
  24-hour fault/recovery campaign, remains incomplete; see the
  [validation summary](docs/multi-region/M6_VALIDATION_REPORT_2026-10-04.md).

## [0.4.5] — 2026-09-10

### Performance

- **Faster admin navigation.** Dashboard and monitors keep their last-good
  payload across route changes, and folder status uses a single batched
  Insights request instead of one fetch per group. (#43)

### Changed

- **Truly-split Helm images.** `mode=api` / `mode=worker` / `mode=split`
  Deployments now pull `ghcr.io/fiztoz/uptime-phoenix-api` and
  `uptime-phoenix-worker` (empty repository/tag/pullPolicy still fall back to
  the all-in-one `image.*`). The worker image is built with `-tags noweb` so the
  embedded SPA ships in the API binary only.

## [0.4.4] — 2026-09-08

### Performance

- **Faster Insights queries.** Independent database reads run concurrently, and
  group filters are pushed into SQL for both MariaDB and SQLite. A bounded,
  per-process 20-second cache coalesces repeated requests while checking current
  permissions and monitor metadata before serving results. Stage timings and
  cache counters are exposed through Prometheus. (#41, resolves #37)

### Changed

- Updated Go dependencies for OIDC, MySQL/MariaDB, Docker, cryptography, and
  SQLite. (#38)
- Updated `isomorphic-dompurify` to 4.1.0 and synchronized the Bun lockfile so
  frozen installs, frontend builds, and Docker builds succeed. (#40)
- Updated the pinned QEMU setup and GitHub Release actions. The existing tag
  binding and protected release approval flow are preserved. (#39)

## [0.4.3] — 2026-09-06

### Added

- **Non-admin UI now hides mutating controls it cannot use.** Create / edit /
  delete buttons on monitors and groups are gated on `is_admin || can_x`, so a
  read-only or capability-scoped user no longer sees actions that would 404/403
  at the API (matches the RBAC model established in the 2026-07 auth work).

### Changed

- **Release workflow parallelized across both phases.** `.github/workflows/release.yml`
  now fans out into a `prepare` → parallel dry-run legs (`binaries`, `chart`,
  `images`) → aggregate `dry-run` gate → parallel publish jobs (`all-in-one`,
  `split-{api,worker,web}` matrix, `chart`) → `create-release` topology instead of
  two monolithic jobs. All integrity guarantees are preserved per job via the new
  `./.github/actions/bind-release-ref` composite (SemVer check + `HEAD ==
  tag^{commit}` rebind on any publish path), and the `release` Environment still
  gates every publish job (one approval releases all). `scripts/release/dry-run.sh`
  gained a `STAGES` selector so CI can slice it; a bare local run is unchanged.
- **Dispatch defaults now build every artifact.** `build_all_in_one` and
  `build_binaries` default to `true` (alongside `build_chart` / `build_split`),
  so a `workflow_dispatch` publish matches a tag-push full release unless an
  artifact is explicitly unticked.

### Performance

- **Instant first paint on dashboard / insights / monitors.** These views render
  from cached data immediately and refresh lazily in the background instead of
  blocking on a cold fetch.
- **Cheaper latest-heartbeat probe.** The batched latest-heartbeat query prunes
  partitions, cutting scan cost on the `heartbeats` table.

### Fixed

- **Rollout checksums scoped per workload.** Helm rollout checksum annotations no
  longer share one value across workloads, so an unrelated config change stops
  forcing every Deployment/StatefulSet to restart.
- **MariaDB clients in in-cluster jobs no longer force SSL**, fixing connection
  failures for maintenance/migration Jobs talking to the in-release database.
- `insights-cache` formatting brought back under Prettier (frontend lint gate).

## [0.4.2] — 2026-09-05

### Added

- **In-release MariaDB (`mariadb.enabled=true`).** The flag now deploys an
  actual database: a 1-replica `StatefulSet` + `ClusterIP` Service
  (`<release>-mariadb:3306`) backed by its own PVC, with the official image's
  first-boot bootstrap creating the `phoenix` database and user. Server flags
  match what the schema needs (`utf8mb4` / `utf8mb4_unicode_ci` — the migrations
  emit no per-table charset — `--default-time-zone=+00:00` per the UTC rule, and
  `--skip-name-resolve`), readiness/liveness/startup probes use
  `healthcheck.sh --connect --innodb_initialized`, and every Phoenix Pod (all,
  api and worker) gates on an **authenticated** `SELECT 1` before starting.
  Tunables live under `mariadb.{image,auth,service,config,persistence,
  resources,waitFor,nodeSelector,tolerations,affinity,extraEnv,extraVolumes}`;
  `networkpolicy-mariadb.yaml` restricts 3306 to the release namespace; a second
  `helm test` pod probes the database. `values-internal-mariadb.yaml` +
  `make helm-install-mariadb` give the whole topology in one command.
- `make helm-validate` (also in `gate-full` and the CI `helm` job): renders the
  MariaDB topology and **asserts the objects exist** — the DSN resolves to the
  in-release Service, a StatefulSet/PVC/NetworkPolicy are present, the database
  Pod does not collide with the all-in-one Service selector, and the three
  ambiguous database configs still fail the render.
- `dbClientResolve` helper: maintenance jobs resolve `mariadb`/`mariadb-dump`/
  `mariadb-admin` vs the legacy `mysql*` names at runtime and shim the legacy
  names, so they work on `mariadb:11` (which ships only the new names).
- One-shot `dbMigration` Job: logical dump from an external MariaDB/MySQL
  into the in-release (or another) destination for cut-over.

### Fixed

- **`mariadb.enabled=true` was a stub that looked healthy** (AGENTS.md rule 7).
  It rendered a PVC and pointed `DB_DSN` at `<release>-mariadb:3306`, but no
  MariaDB workload or Service existed anywhere in the chart, so Phoenix
  crash-looped against a hostname that resolved to nothing while every endpoint
  and status-code check still passed. The all-in-one Deployment also mounted the
  database's RWO claim as an unused volume — which would have contended for it
  during a rollout. Both are gone.
- **A generated MariaDB credential could not authenticate to its own database.**
  `randAlphaNum` returns a new value per call, and the credential is needed as a
  literal in three templates (two Secret keys plus `DB_DSN` in the ConfigMap), so
  a first install wrote a DSN whose password was not the one the database was
  initialized with: the init gate passed and Phoenix died with `Access denied for
  user 'phoenix'`. The pair is now derived once per render (Helm shares one
  `.Values` map across templates in a pass) and each Secret key is retained
  independently on upgrade via `lookup`. The old retention lookup also targeted a
  `<release>-gen` Secret the chart never wrote, so it never retained anything.
- **The backup CronJob wrote empty backups and reported success.** `mysqldump`
  does not exist in `mariadb:11`, and `mysqldump … | gzip > file` reports *gzip*'s
  status, so the Job exited 0 on a 20-byte file. It now dumps to a temp file,
  refuses a dump with no `CREATE TABLE`, verifies gzip integrity, runs under
  `pipefail`, and keeps the credential out of argv (`MYSQL_PWD`). Verified live:
  a 61 KB real dump, and an unreachable host now ends `Error` instead of
  `Complete`.
- **The partition and rollup CronJobs could not run at all** on the same missing
  `mysql` binary; `job-db-migrate` also loses its `/bin/sh` for `pipefail` now
  that its `mysqldump | mysql` cut-over is checked. The partition job's `|| true`
  on the DROP loop no longer hides failures.
- CronJob, db-migrate, and helm-test pods no longer reuse Phoenix or MariaDB
  Service selector labels, so they cannot join those endpoints while Running.
- Helm tests retry the first `mariadb:11` 2002/115 from a new Pod, and the
  HTTP live probe, instead of failing on a single attempt.
- Handler test fake now actually persists `IncludeTarget` on re-Attach
  (`govet unusedwrite` / CI golangci-lint).

### Docs

- `charts/uptime-phoenix/README.md`: in-release vs external MariaDB, credential
  semantics, and why the standalone PVC is not a `volumeClaimTemplate` (removing
  a claim from the render makes Helm delete it).
- `docs/guides/helm-and-argocd.md`: render-only controllers have no `lookup`, so
  `mariadb.rootPassword` must come from a protected values source — MariaDB
  bootstraps users only on an empty data directory, so a re-rendered credential
  locks Phoenix out of an existing database.
- `docs/ARCHITECTURE.md`, `docs/DEPLOYMENT_MODES.md`, `docs/TESTING.md` updated;
  the chart README no longer claims the chart cannot run MariaDB.
- `values-internal-mariadb.yaml`: `helm --wait` hangs on WaitForFirstConsumer
  backup PVCs (k3s local-path); use an Immediate-binding class or skip `--wait`.

## [0.4.1] — 2026-09-03

### Added

- Notification channel detail page (`/notifications/:id`). Operators can see
  every monitor and folder attached to one channel, assign or unassign them
  there, and preview a sample message (template or provider default). Reverse
  assignment is `GET /api/notifications/:id/assignments` and is visibility-
  filtered. The leftover notifications list on Settings is removed.
- Per-monitor `include_target` on the monitor↔notification link (default on).
  Two monitors sharing one channel can include or omit the monitor target
  independently. The monitor detail page exposes a per-row toggle.
- Per-notification `include_ack_url` (default off). When a monitor goes down,
  Discord shows an Acknowledge button; other providers append a text link.

### Fixed

- Text notification senders no longer emit a dangling `Target:` line when the
  target is omitted (Slack, Teams, Feishu, SMTP, Mattermost).
- Public status pages show the Phoenix mascot instead of a broken `/icon.svg`
  (Uptime Kuma's stock logo path is not a Phoenix asset).

### Changed

- Container builds use `golang:1.27-alpine`. Go module minors were bumped
  (webauthn, mssql, mongo-driver, otel, grpc).

## [0.4.0] — 2026-09-02

### Added

- Read-only install-wide visibility: new `can_view_all_monitors` capability flag
  (Settings → Users → Access toggle + create-user checkbox). Admins already see
  everything via `is_admin`. Non-admins with the flag see every monitor and
  group — including ones created later — but still cannot edit anyone else's.
  Migration `032` defaults existing users off. OIDC IdP groups map onto it via
  `OIDC_CAP_VIEW_ALL_MONITORS_GROUPS`.
- HTTP monitors: `keyword_regex` matches the response body line-by-line
  (Go RE2). Complements the existing whole-body keyword search.
- Dashboard group drill-down now shows that group's immediate subgroup cards
  plus its directly assigned monitors, instead of flattening every descendant
  monitor. Subgroup cards still carry recursive totals and rolled-up status.
  Search, tag, status, type, or sort still produce the flat matching-monitor
  view.

### Changed

- Helm OIDC group/scope/grant fields accept a YAML list or a comma-separated
  string (`oidc.adminGroups: [phoenix-admins]`, `oidc.capViewAllMonitorsGroups`,
  `oidc.scopes`, `oidc.grantMap`, …). Lists are joined into the CSV env vars
  Phoenix already reads; existing string values keep working.
- Public status pages are served at `/status/:slug` (and `/status/:slug/history`).
  Custom-domain roots still rewrite onto that path.

### Fixed

- Unknown SPA paths such as `/ab` no longer render as
  "Status page not found or unpublished". They use the generic Page not found
  screen. Favicon and `/_app` URLs are root-absolute so nested `/status/:slug`
  pages keep the icon and bundle.
- Insights highlight cards paint as soon as they have enough data instead of
  waiting for full coverage.
- Dashboard and monitors group loading/error states no longer leave an empty
  folder view while groups are still fetching.

## [0.3.7] — 2026-08-24

### Changed

- Release workflow now supports a **selective, fast publish** via `workflow_dispatch`
  checkboxes (`build_chart`/`build_split` default on; `build_all_in_one`/`build_binaries`
  default off) gated by `publish=true`. Patch releases no longer have to rebuild every
  image and binary. Dispatch-publish still requires the `v<version>` tag to already
  exist, binds the build to that tag commit, and is gated by the `release` Environment
  approval; tag-push remains a full release of all artifacts. See `docs/RELEASING.md`.

### Fixed

- Extension iframe launch still returned `401 {"error":"missing authorization
  header"}` in v0.3.6 despite the session-cookie fix: `IssueSessionCookieOnBearer`
  wrote the scoped `phoenix_session` cookie *after* the catalog handler had
  already written its JSON body, which commits the response headers. On a real
  `http.ResponseWriter` the header block flushes on that first write, so the
  late `Set-Cookie` was silently dropped and never reached the browser — the
  iframe navigation then arrived with no cookie and no `Authorization` header.
  The cookie is now written on a `Response.Before` hook so it lands in the
  header block just before it flushes. The v0.3.6 unit test passed only because
  `httptest.ResponseRecorder` keeps its header map readable after the write; a
  new real-server (`httptest.NewServer`) regression test now asserts the cookie
  on the actual wire.

## [0.3.6] — 2026-08-24

### Fixed

- Extension iframe launch no longer returns `401 {"error":"missing
  authorization header"}`. The admin iframe loads
  `/api/extensions/:id/frame`, which is gated by header auth — but an
  `<iframe src>` navigation cannot carry the `Authorization: Bearer` header
  (the session JWT lives in `localStorage` and is attached only by the SPA
  fetch client). A scoped `phoenix_session` cookie (HttpOnly,
  `Path=/api/extensions`, `SameSite=Lax`, Secure under TLS) is now issued by
  the Bearer-authenticated `GET /api/extensions` catalog fetch, and the
  `/frame` route accepts the Bearer header *or* that cookie. The documented
  `ui_token` hand-off is unchanged: the redirect releases it once as
  `?ui_token=…` for the extension to swap for its own session cookie, and the
  token never appears in `GET /api/extensions`. The cookie is scoped to
  `/api/extensions` so state-changing routes (`POST /api/monitors`, etc.)
  never receive it — no CSRF surface is added.

## [0.3.5] — 2026-08-23

### Added

- Per-user extension visibility: new `can_view_extensions` capability flag
  (Settings → Users → Access toggle + create-user checkbox). Admins always
  hold it. Migration `031` backfills existing non-admins so their visibility
  is unchanged; users created after the upgrade default to off. OIDC IdP
  groups map onto it via `OIDC_CAP_VIEW_EXTENSIONS_GROUPS`.
- Token-guarded extensions: the admin iframe now launches through
  `GET /api/extensions/:id/frame` (same auth + view_extensions gate), which
  redirects into the extension path and — when the Helm value
  `extensions[].uiToken` is set — hands the extension's UI token over once
  as `ui_token=…` for the extension to swap for a session cookie. The token
  never appears in `GET /api/extensions`.
- Helm: `extensions[].uiToken` is one value for both sides — it also injects
  `UI_TOKEN` into the extension pod (via the managed Secret, `secretKeyRef`).

### Changed

- `GET /api/extensions` and the sidebar extension entries require the
  view_extensions capability (previously any authenticated user). Existing
  non-admins keep access through the migration backfill.
- Helm: the `PHOENIX_EXTENSIONS` catalogue lives in the managed Secret
  instead of the ConfigMap (it can now carry tokens); pods roll when
  `extensions[]` changes.

## [0.3.4] — 2026-08-23

### Fixed

- Insights no longer sits on skeleton for several seconds, then ranks every
  monitor as "No qualified data", after days of UP checks. The leading-
  transition query is now `LIMIT 1` per monitor (migration `030` index
  `(monitor_id, important, time, id)`) instead of loading the full important
  history. Empty `heartbeat_1h`/`1d` rollups no longer wipe a complete
  timeline. Startup catch-up fills 26h of 1m/1h and 90d of 1d so 24h latency
  has buckets after a restart.
- Extension sidebar icons loaded as `<img>` stay visible in dark mode
  (`dark:invert`) instead of remaining black against the dark nav.

## [0.3.3] — 2026-08-22

### Added

- Monitors page: Collapse all / Expand all for groups (including nested
  folders). Ungrouped monitors stay visible. The unused action disables itself.

### Changed

- Dashboard no longer fetches sparkline history for every monitor on first
  paint. Each card loads its last 60 beats only when it is near the viewport,
  with a small concurrency cap. Live heartbeats append to that card only.
- `GET /api/monitors/:id/heartbeats?limit=N` now applies the cap in SQL
  (`time DESC, id DESC LIMIT N`) instead of loading the whole `hours` window
  and truncating in memory. The monitors list page also paints without waiting
  on the tag catalog.
- Scheduler runs at most 8 monitor checks at once (a restart used to fire every
  due monitor in the same second). Database checkers open one session per
  probe (`SetMaxOpenConns(1)` / `MaxConns=1`) so mysql/mariadb monitors cannot
  exhaust the target's `max_connections` (Error 1040) while the API is serving.
- Access checks cache the user row (30s) and a non-admin's resolved visibility
  set (15s, dropped immediately on grant/revoke). Concurrent users no longer
  each hit MariaDB once per monitor on the dashboard. Heartbeats stay live.

## [0.3.2] — 2026-08-20

### Fixed

- Dashboard no longer hangs on skeleton cards when WebSocket `monitor.list` is
  delayed. The hub starts read/write pumps *before* building the snapshot (so
  pings keep the socket alive and a client close is detected immediately) and
  the snapshot frame waits for a send-buffer slot instead of being dropped
  (`client send buffer full, dropped monitor.list` → broken pipe). The UI also
  hydrates from `GET /api/monitors` so first paint does not depend on that
  single frame.

## [0.3.1] — 2026-08-19

### Added

- Database storage check: `storage_scope` (`database` default, or `instance`)
  on one monitor. PostgreSQL sums every non-template database; MySQL sums
  visible schemas. Still logical database size versus `storage_max_gb`, not
  host disk. Instance-wide PostgreSQL needs `CONNECT` on each database or
  `pg_read_all_stats`.

### Fixed

- Expired or missing WebSocket JWT no longer reconnects forever. The hub
  closes unauthorized sockets with `4001` (the range the dashboard already
  treated as logout). Pre-fix servers sent `1008`, which the client retried,
  so the UI sat on pending waiting for `monitor.list`. The client now treats
  both codes as a dead session. `JWT_EXPIRE_HOURS <= 0` is rejected at
  startup and clamped in the authenticator so a bad env cannot mint a token
  that is already expired.

## [0.3.0] — 2026-08-19

### Added

- Database monitors: optional session-pool and storage checks as capacity
  **conditions** (`ok` / `warning` / `error`, plus derived `stale`). Over
  threshold or a missing grant does not flip the heartbeat to DOWN, open an
  outage, or change Insights / SLA / public status. Warning, error, and
  recovery promote after two consecutive samples with 5-point hysteresis.
  Chips, Needs attention, RBAC-scoped REST/WebSocket, and
  `capacity_condition` notifications are included. Fixed engine queries only
  (no operator SQL). Setup: `docs/guides/database-monitor-setup.md`.
- Dashboard and wallboard **Card: Capacity** view: session-pool and storage
  meters replace the ping sparkline when those signals exist; other monitors
  keep the response graph. Choice persists in `localStorage`.
- S3 / object-storage monitor (`s3`): signed `head_bucket`, `head_object`, or
  `get_object` against AWS, MinIO, and S3-compatible endpoints. Health only —
  no usage or quota probe. Bucket names may include `-` and `_`; `_` forces
  path-style addressing. Setup guide: `docs/guides/s3-monitor-setup.md`.
- Generic K8s extensions catalogue + iframe tab: Helm `extensions: []`
  (default off) renders per-item Deployment, Service, NetworkPolicy, and
  an Ingress path before `/`. Phoenix reads `PHOENIX_EXTENSIONS` (JSON
  `{id, title, path, icon}` only) and serves `GET /api/extensions`. Empty or
  unset → `[]`. Admin sidebar appends a tab that iframes the registered
  path and uses `{path}/icon.svg` from the plugin image (overridable
  `icon`, Puzzle fallback). Not a new monitor type; image, secretName, and
  credentials are never serialized.

### Fixed

- Monitor detail and dashboard no longer refetch in a loop until the API
  returns 429. `beginConditionSnapshot` reads `conditionSeq` and
  `applyConditionSnapshot` increments it; those calls are now untracked.

## [0.2.3] — 2026-08-16

### Added

- HTTP JSON assertions can accept a directly translatable JSONPath subset
  (`$`, child names, array indexes, and `[*]`) while continuing to use GJSON at
  runtime. The new `has_value` condition rejects missing or empty values without
  treating valid `false` and `0` values as empty.
- Helm: JWT signing key can be supplied as a stable `secret.jwt` value or an
  existing Secret so API/all-in-one pods do not mint a new key on every
  rollout (which logged everyone out). Helm CLI still auto-generates when
  neither is set.

### Fixed

- Pausing or resuming a monitor no longer clears its folder, proxy, owner,
  flags, retry policy, or weight. Collapsing a group no longer un-nests it
  or blanks its name. Omitted PUT fields stay as stored; explicit `null`
  still clears placement.

## [0.2.2] — 2026-08-15

### Changed

- Helm: empty `image.tag` / `web.image.tag` now default to `Chart.AppVersion`
  instead of `latest`. A chart-version bump rolls pods onto the matching
  published image. Override the tag only to pin a different image.
- Helm: the API HPA is created only when `hpa.enabled` is true.

### Added

- Helm: API, worker, and all-in-one Deployments now carry `checksum/config` and
  `checksum/secret` pod-template annotations. An Argo CD sync (or `helm upgrade`)
  that changes a chart-managed ConfigMap or Secret rolls those pods so they
  pick up the new env. The optional web and cloudflared Deployments hash their
  nginx ConfigMap and tunnel token the same way.
- Helm: API Deployment accepts extra environment variables from values.
- WebSocket hub now updates `phoenix_ws_connections_active`. The HPA Pods
  metric is a second opt-in (`hpa.wsConnections.enabled`) so CPU scaling works
  without prometheus-adapter.

## [0.2.1] — 2026-08-15

### Added

- HTTP monitors: optional JSON response assertions. Configure `json_query` (gjson path) plus `json_operator` (`exists`, `not_exists`, `equals`, `not_equals`, `contains`, `not_contains`) and `expected_value` when comparing. The monitor form groups these fields; Uptime Kuma imports that already have an expected value map to `equals`.
- Helm: `values-production-split.yaml` overlay for split API + sharded workers + in-release Valkey against an external MariaDB. The MariaDB DSN now honors `mariadbExternal.password`.

### Fixed

- Go toolchain `1.26.6` for stdlib CVEs (`GO-2026-6218` and related). `go.mod`, `GOTOOLCHAIN`, CI, and the release workflow are aligned.

## [0.2.0] — 2026-08-14

In-release Valkey EventBus (official `valkey` 0.11.0 subchart), wired to `REDIS_URL`. Chart and app version `0.2.0`. See the [v0.2.0 GitHub release](https://github.com/fiztoz/uptime-phoenix/releases/tag/v0.2.0).

## [0.1.0] — 2026-08-09

First public release. See the [v0.1.0 GitHub release](https://github.com/fiztoz/uptime-phoenix/releases/tag/v0.1.0).

## Historical notes (pre-versioned changelog)

The items below were written while the tree had no tags. They are kept for
searchability and are not a complete per-release delta.

### Added

#### Post–Sprint D / Phase 5 close-out (2026-07-27 – 2026-07-28)

- GitHub Actions **restored** (owner): `.github/workflows/ci.yml` (PR/main gate) and
  `release.yml` (dry-run + owner-gated publish). Local `make gate-full` remains required
  offline. See `docs/TESTING.md` and `docs/RELEASING.md`.
- OIDC PKCE S256 (always on when OIDC is enabled); `cmd/phoenix-config` CLI;
  reverse escalation assignment UI; MariaDB migration `021` white-label columns.
- Gate-debt sprint: Go lint / frontend format / `govulncheck` brought to a clean baseline
  under Go 1.25.12.

#### Sprint D — Scale & trust, Track C (2026-07-25)

- `LICENSE` (MIT) added at the repo root; referenced from `README.md` and
  `charts/uptime-phoenix/Chart.yaml` (`artifacthub.io/license` annotation) and
  `charts/uptime-phoenix/README.md`.
- `make gate-full`: the complete local pre-merge gate (build/vet/gofmt, `-race` tests,
  `golangci-lint`, frontend check/test/build/lint/e2e, `helm lint`/`template`,
  `govulncheck`, `git diff --check`). `make govulncheck` added standalone. (At the time
  of this track CI was absent; CI was restored 2026-07-28 and now also runs `actionlint`.)
- Rolling-deploy WebSocket soak (`docs/RUNBOOK.md` §4.1): reproducible procedure and
  measured result proving `uptime-phoenix-api` restarts lose no heartbeats while
  `uptime-phoenix-worker` keeps running, and that WS clients reconnect and resume
  automatically. Closes the Phase 3 / Sprint B carryover item.
- `Monitor.Weight` kept and **wired for display sort** (API list `ORDER BY`, UI). Earlier
  “inert field” notes are obsolete.

### Removed (historical — later reversed)

- `.github/` (CI workflows) removed 2026-07-25 (`9de75e9`) while the project was
  local-gate only. **Restored 2026-07-28** — do not treat “no CI” notes below that date
  as current. See `docs/TESTING.md`.

#### Sprint C — Visible wins (2026-07-19)

- Certificate-expiry alerts: opt-in `cert_expiry_notify`, exact TLS `NotAfter`, fixed 30/14/7 day once-per-threshold alerts with restart-safe state, maintenance suppression, and certificate-specific templates on all 11 notifiers (migration `013`).
- Maintenance IANA `timezone` for cron windows (default UTC), half-open `[start,end)` evaluation, form picker, and backup round-trip (migration `013`).
- Status-page email subscriptions: double opt-in JWT tokens, per-page active SMTP channel, public subscribe/confirm/unsubscribe, admin channel + subscriber UI, incident and maintenance fan-out mail; dormant webhook table preserved as `status_page_subscribers_legacy_webhook` (migration `014`).
- Public status page: optional `cert_expiry_date` / `cert_days_left`, `subscriptions_available`, and server-side OG/Twitter metadata injection into the embedded SPA shell.
- `PUBLIC_URL` config + Helm `config.publicUrl` for absolute links in subscription emails.
- Uptime Kuma importer (`cmd/kuma-import`): read-only converter from **SQLite or MariaDB/MySQL** (Kuma v2) to Uptime Phoenix `BackupDocument` JSON; see `docs/KUMA-IMPORT.md`.
- Release dry-run workflow (contents:read, no publish), multi-arch Dockerfile `TARGETARCH` fixes, `docs/RELEASING.md`.

- [`4220ea0`](https://github.com/fiztoz/uptime-phoenix/commit/4220ea0) Normalize HTTP monitor URLs on save; add a custom color picker and datetime picker to the admin UI.
- [`347f4cb`](https://github.com/fiztoz/uptime-phoenix/commit/347f4cb) RBAC: `can_create_monitors` / `can_create_groups` capability flags; shallow (non-recursive) group grants.
- [`a530e7b`](https://github.com/fiztoz/uptime-phoenix/commit/a530e7b) Status pages: grid dashboard style and three-level public health display.
- [`56ae31a`](https://github.com/fiztoz/uptime-phoenix/commit/56ae31a) Incident severity levels, with matching status display.
- [`6b80c11`](https://github.com/fiztoz/uptime-phoenix/commit/6b80c11) Premium dropdown redesign and multi-select filters.
- [`f192fa6`](https://github.com/fiztoz/uptime-phoenix/commit/f192fa6) SVG wordmark component, replacing text-based branding.
- [`027a15c`](https://github.com/fiztoz/uptime-phoenix/commit/027a15c) `avatar_url` support on the Discord webhook notifier.
- [`dcf2707`](https://github.com/fiztoz/uptime-phoenix/commit/dcf2707) Status pages: configurable dashboard style (full vs. pills — grid followed later).
- [`9050ceb`](https://github.com/fiztoz/uptime-phoenix/commit/9050ceb) Open Graph meta tags for Discord link previews.
- [`297d4a6`](https://github.com/fiztoz/uptime-phoenix/commit/297d4a6) Folder (monitor-group) alerting on the group's own rollup status; the RBAC grant UI actually rendered for the first time (functions existed but no markup called them); a real confirmation modal replacing `window.confirm()`.
- [`d4ae125`](https://github.com/fiztoz/uptime-phoenix/commit/d4ae125) Premium dark design system overhaul.
- [`95d7fbc`](https://github.com/fiztoz/uptime-phoenix/commit/95d7fbc) RBAC admin grant UI (backend), capability gating, atomic status-page monitor reorder.
- [`4b4fc94`](https://github.com/fiztoz/uptime-phoenix/commit/4b4fc94) RBAC: scoped monitor/group visibility, capability flags, dashboard filters, monitor tags embedded in the wire payload.
- [`db4b090`](https://github.com/fiztoz/uptime-phoenix/commit/db4b090)/[`8f6c0a7`](https://github.com/fiztoz/uptime-phoenix/commit/8f6c0a7) Monitor groups: introduced as single-level parent/child nesting, then replaced with first-class monitor-group entities (folders) the next day.
- [`f94c78e`](https://github.com/fiztoz/uptime-phoenix/commit/f94c78e) Backup: full config export/import with ID remapping.
- [`0d65d77`](https://github.com/fiztoz/uptime-phoenix/commit/0d65d77) Outbound proxy support (HTTP/HTTPS/SOCKS5), assignable per monitor.
- [`61e649b`](https://github.com/fiztoz/uptime-phoenix/commit/61e649b) Response-time chart data on the public status page.
- [`ffa4a2b`](https://github.com/fiztoz/uptime-phoenix/commit/ffa4a2b) Embeddable SVG status badges.
- [`13b75fa`](https://github.com/fiztoz/uptime-phoenix/commit/13b75fa) Status pages: password gate, custom CSS, tags, and a public chart (this commit also fixed the `PasswordHash` leak on the public endpoint — see Fixed).
- [`9c5473b`](https://github.com/fiztoz/uptime-phoenix/commit/9c5473b) Auth: disable open self-registration after the first user; admin-driven user management with RBAC.
- [`697f178`](https://github.com/fiztoz/uptime-phoenix/commit/697f178) Monitor ownership enforcement, chart API, detail-page state refinements.
- [`68cbfaa`](https://github.com/fiztoz/uptime-phoenix/commit/68cbfaa) Uptime-Kuma-style monitor detail observability, plus related auth fixes.
- [`2119fd7`](https://github.com/fiztoz/uptime-phoenix/commit/2119fd7) Monitor statistics API and UI components.
- [`8ab3041`](https://github.com/fiztoz/uptime-phoenix/commit/8ab3041) API key management and user authentication enhancements.
- [`b65c6bb`](https://github.com/fiztoz/uptime-phoenix/commit/b65c6bb) Endpoint to list notifications for a specific monitor.
- [`a03b706`](https://github.com/fiztoz/uptime-phoenix/commit/a03b706) Public push-monitor ingest endpoint with HMAC verification.

### Fixed

- [`8ac7011`](https://github.com/fiztoz/uptime-phoenix/commit/8ac7011) Persist WebAuthn authenticator flags correctly; unwrap public-key options that were double-wrapped.
- [`083d7b9`](https://github.com/fiztoz/uptime-phoenix/commit/083d7b9) Close out status-page dashboard code-review findings.
- [`fcfef6f`](https://github.com/fiztoz/uptime-phoenix/commit/fcfef6f) Normalize status-page dashboard styles server-side and return verified public access correctly.
- [`294eda5`](https://github.com/fiztoz/uptime-phoenix/commit/294eda5) Use the WebSocket monitor status as a fallback for status display when the initial fetch lags.
- [`8da6781`](https://github.com/fiztoz/uptime-phoenix/commit/8da6781) Soften the light-mode color palette for eye comfort.
- [`954fa36`](https://github.com/fiztoz/uptime-phoenix/commit/954fa36) `HeartbeatRepo.ListByMonitor` returned the wrong slice when ordered ascending — now returns the most recent beats correctly.
- [`ba083d6`](https://github.com/fiztoz/uptime-phoenix/commit/ba083d6) Mascot mark switched to a cropped vector; fixed login-page logo centering.
- [`c471b45`](https://github.com/fiztoz/uptime-phoenix/commit/c471b45) Status pages: return `409` on a duplicate slug instead of a raw `500`.
- [`2f2d551`](https://github.com/fiztoz/uptime-phoenix/commit/2f2d551) Closed a batch of silent-failure bugs: incident resolve, missing defaults, retention loop, API-key expiry.
- [`60d30b9`](https://github.com/fiztoz/uptime-phoenix/commit/60d30b9) Real uptime data on status pages, first-class maintenance status, and UTC normalization at the repository boundary (see AGENTS.md rule 6).
- [`2a1f41e`](https://github.com/fiztoz/uptime-phoenix/commit/2a1f41e) Made maintenance-window alert suppression actually suppress alerts (it previously did nothing); unblanked the response-time chart.
- [`718b7de`](https://github.com/fiztoz/uptime-phoenix/commit/718b7de) Return a snake_case `TagView` instead of the raw `domain.Tag` (wire-shape discipline).
- [`cd41470`](https://github.com/fiztoz/uptime-phoenix/commit/cd41470) Maintenance windows: scope to the authenticated user, enforce ownership, fix the wire shape.
- [`aab1375`](https://github.com/fiztoz/uptime-phoenix/commit/aab1375) Fixed MariaDB zero-timestamp insert failures (`ERROR 1292`) and backfilled the admin flag on upgrade.
- [`4873d26`](https://github.com/fiztoz/uptime-phoenix/commit/4873d26) Closed a cross-tenant authorization bypass in the monitor-ownership check.
- [`81d0873`](https://github.com/fiztoz/uptime-phoenix/commit/81d0873) API-key middleware now reads the context user ID via the `ContextUserIDKey` constant instead of a stray `"user_id"` literal.
- [`68cd43e`](https://github.com/fiztoz/uptime-phoenix/commit/68cd43e) Persist the monitor interval display correctly; bound the response-time chart range.
- [`06dc133`](https://github.com/fiztoz/uptime-phoenix/commit/06dc133) Corrected the join condition in `GetByMonitorID` for both MariaDB and SQLite.

### Changed

- [`692f928`](https://github.com/fiztoz/uptime-phoenix/commit/692f928) `Makefile`: add a `gate`/`gate-fast` target and stamp the build with a version ldflag.
- [`955f750`](https://github.com/fiztoz/uptime-phoenix/commit/955f750) gofmt drift cleanup in `internal/core` (`user.go`).
- [`fa612df`](https://github.com/fiztoz/uptime-phoenix/commit/fa612df) Badges: switch to `viewBox` for scalable, crisp SVG rendering.
- [`26b3b26`](https://github.com/fiztoz/uptime-phoenix/commit/26b3b26) Centralize monitor target extraction behind a single `Target()` method (domain/ws/notifier).
- [`7a4e077`](https://github.com/fiztoz/uptime-phoenix/commit/7a4e077) gofmt drift cleanup across Go files; frontend type-tooling fixes.
- [`90e8390`](https://github.com/fiztoz/uptime-phoenix/commit/90e8390) Fixed the dead "accepted status codes" UI path, exposed monitor advanced fields, unified heartbeat types.

### CI

- [`6568651`](https://github.com/fiztoz/uptime-phoenix/commit/6568651) Restored the GitHub Actions pipeline (`.github/workflows/ci.yml`): backend build/vet/gofmt/race-test + golangci-lint, a MariaDB-11 job that boots the binary, asserts every migration applies, and runs all three smoke suites against a freshly recreated database each, a Bun frontend job, and Docker image builds — closing the gap `c8c74be` opened.
- [`c8c74be`](https://github.com/fiztoz/uptime-phoenix/commit/c8c74be) CI workflows removed entirely. The gate and MariaDB smoke suites kept working locally but ran only when someone remembered — the exact gap `6568651` closes.

### Docs

- [`cb0ac05`](https://github.com/fiztoz/uptime-phoenix/commit/cb0ac05) Add the root `README.md` (the repo had none).
- [`4275196`](https://github.com/fiztoz/uptime-phoenix/commit/4275196) `docs/PROJECT-REVIEW-AND-ROADMAP.md`: full project review, refinement plan ("Wave R"), and forward roadmap ("Wave F").
- [`75e7560`](https://github.com/fiztoz/uptime-phoenix/commit/75e7560) Handoff doc: confirmed remaining bugs, a verification recipe, hard-won rules.
- [`04beb8d`](https://github.com/fiztoz/uptime-phoenix/commit/04beb8d) Handoff doc for the next agent: backup/export-import notes + hard-won rules.
- [`63cc05a`](https://github.com/fiztoz/uptime-phoenix/commit/63cc05a) Uptime Kuma parity audit; agent guidelines for auth, wire-shape discipline, and parallel work (the seed of `AGENTS.md`).

### Earlier foundation (2026-06-23 – 2026-06-30)

The first ~8 days, before the project settled into one-commit-per-fix conventional-commit
discipline. Commit messages here are broader and less atomic than the rest of this file, so
they are summarized rather than itemized:

- **Initial scaffold and bootstrap** — [`f567b47`](https://github.com/fiztoz/uptime-phoenix/commit/f567b47) `init`, [`bfb2080`](https://github.com/fiztoz/uptime-phoenix/commit/bfb2080) bootstrap-user functionality.
- **Phase 3** — [`7a453d6`](https://github.com/fiztoz/uptime-phoenix/commit/7a453d6) API/worker split, observability, hardening.
- **Phase 4, Sprints 9-10** — public status API + custom domains ([`1dc4824`](https://github.com/fiztoz/uptime-phoenix/commit/1dc4824)), notification settings CRUD + test-send ([`d5448cb`](https://github.com/fiztoz/uptime-phoenix/commit/d5448cb)), rollup/uptime `AggregateService` ([`270c5c4`](https://github.com/fiztoz/uptime-phoenix/commit/270c5c4)), i18n + sparklines + favicon badge + heartbeat API ([`122d9a9`](https://github.com/fiztoz/uptime-phoenix/commit/122d9a9)), LayerCake charts ([`74e6efd`](https://github.com/fiztoz/uptime-phoenix/commit/74e6efd)), responsiveness pass ([`0309082`](https://github.com/fiztoz/uptime-phoenix/commit/0309082)), general functionality/perf work ([`8e9a772`](https://github.com/fiztoz/uptime-phoenix/commit/8e9a772)), a switch to Bun for the dev/testing toolchain ([`5aa5d83`](https://github.com/fiztoz/uptime-phoenix/commit/5aa5d83)).
- **Phase 4, Sprints 10-12** — mobile UX, rollups, sharded scheduling, notifiers ([`20cde92`](https://github.com/fiztoz/uptime-phoenix/commit/20cde92)); the split deployment stack and its docs ([`b07df67`](https://github.com/fiztoz/uptime-phoenix/commit/b07df67)); the first premium dark console UI pass and split web tier ([`e410030`](https://github.com/fiztoz/uptime-phoenix/commit/e410030), [`5fdc69f`](https://github.com/fiztoz/uptime-phoenix/commit/5fdc69f)); a local Colima k8s redeploy script ([`63e3cbf`](https://github.com/fiztoz/uptime-phoenix/commit/63e3cbf)).
- **Auth, deploy, notifications groundwork** — WebAuthn passkeys, Cloudflare Tunnel, Grafana provisioning ([`3dd3f1c`](https://github.com/fiztoz/uptime-phoenix/commit/3dd3f1c)); split dev setup enhancements ([`973d0aa`](https://github.com/fiztoz/uptime-phoenix/commit/973d0aa)); test-notification endpoint ([`17d49ca`](https://github.com/fiztoz/uptime-phoenix/commit/17d49ca)); trimmed the notifier list down to the 11 supported providers ([`2a9057b`](https://github.com/fiztoz/uptime-phoenix/commit/2a9057b)); automatic alert dispatch wired to status transitions ([`d39bc67`](https://github.com/fiztoz/uptime-phoenix/commit/d39bc67)); linter-warning cleanup and typed context keys ([`4e11821`](https://github.com/fiztoz/uptime-phoenix/commit/4e11821), [`ca70b79`](https://github.com/fiztoz/uptime-phoenix/commit/ca70b79)).
- Also in this window: roadmap/testing docs tracking Phase 4 sprint status ([`8677075`](https://github.com/fiztoz/uptime-phoenix/commit/8677075), [`899424e`](https://github.com/fiztoz/uptime-phoenix/commit/899424e), [`1af4ffe`](https://github.com/fiztoz/uptime-phoenix/commit/1af4ffe), [`8324401`](https://github.com/fiztoz/uptime-phoenix/commit/8324401)).
