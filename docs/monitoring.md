# Monitoring and alerts

This page describes the metrics, log lines, alert rules and Grafana dashboard of plex-language-sync, and what its healthcheck proves. Read it when you want to be told that the app has stopped doing its job. The app serves a metrics page when you turn it on, and ships metric alert rules and a dashboard for it. If you run Loki and no metric store, a log rule file gives you the deep scan, token refresh, user attribution and save alerts, and one on the app's ERROR lines.

## What you get

| You run | You get | You set up |
| --- | --- | --- |
| Prometheus, Mimir or VictoriaMetrics, with Alertmanager | The metric alerts, `up` and the [dashboard](#dashboard) | `METRICS_LISTEN_ADDR`, a scrape job named `plex-language-sync`, and [`alerts/promql.yaml`](../alerts/promql.yaml) on your ruler |
| Loki and Alertmanager, no metric store | The log alerts | [`alerts/logql.yaml`](../alerts/logql.yaml) on Loki's ruler, with `LOG_LEVEL` at `info` |
| Grafana-managed alerting only | The same rules, imported into Grafana | A Prometheus or Loki data source, and the rules |
| Docker or Unraid only | Docker health, which notifies nobody on its own | An uptime prober on `/healthz`, or something that watches Docker health |

## Metrics

Set `METRICS_LISTEN_ADDR` to an address such as `:9471`, and the app serves `GET /metrics`, `GET /healthz` and `GET /readyz` there. Unset, it opens no port. An address the app cannot listen on stops the container at start with `cannot start the ops listener` and `httpserver: cannot listen on METRICS_LISTEN_ADDR`, followed by the reason, such as `port already in use`, but not the address. No route has a login, so keep the port on your network.

**Hosts.** The port answers every request that calls it by an IP address or `localhost`. A name, such as `plex-language-sync` for the target `plex-language-sync:9471`, has to be listed in `ALLOWED_HOSTS`, as [Every setting](configuration.md#every-setting) says. Any other name gets `403` with the code `host_not_allowed`, and the log shows `httpserver.host.refused` with the `host` it sent.

No label carries a user name, a show or a token, because every label takes its value from a fixed list.

| Series | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `plex_language_sync_websocket_connected` | gauge | none | 1 while the Plex notification stream is connected, else 0 |
| `plex_language_sync_websocket_reconnects_total` | counter | none | Reconnect attempts after the stream dropped or failed to connect |
| `plex_language_sync_deep_scan_last_success_timestamp_seconds` | gauge | none | Unix time the last complete deep scan finished, kept across restarts. 0 when none is known. With the scan off, only the command `scan` sets it, until the next restart |
| `plex_language_sync_deep_scan_interval_seconds` | gauge | none | `DEEP_SCAN_INTERVAL` in seconds, 0 when the scan is off |
| `plex_language_sync_deep_scan_deadline_timestamp_seconds` | gauge | none | Unix time by which the next complete deep scan is due: the last complete one, kept across restarts, or else the start, plus two intervals and 2 hours. Only a complete scan moves it. 0 when the scan is off |
| `plex_language_sync_deep_scan_runs_total` | counter | `result`: `complete`, `incomplete` | Deep scans finished. An incomplete one stopped before it covered its window |
| `plex_language_sync_user_resolution_stalled` | gauge | `cause`: `sessions_unreadable`, `all_clients_absent` | 1 while no play can be attributed to a user, else 0 |
| `plex_language_sync_play_events_total` | counter | `outcome`: `attributed`, `skipped` | Play events handled, attributed to a user or skipped because no user could be found |
| `plex_language_sync_track_updates_total` | counter | `kind`: `audio`, `subtitle`. `result`: `set`, `failed` | Track selections written to Plex, one per request |
| `plex_language_sync_cache_save_failures_total` | counter | none | Failed saves and reads of what the app learned in `/data` |
| `plex_language_sync_condition` | gauge | `code`, `id` | 1 while something is wrong with the store in `/data` or its backups, else 0. [Conditions](#conditions) lists the codes. `id` is `plex-language-sync`, the name of the file, for the codes that begin with `store_`, and empty for the others |
| `plex_language_sync_shared_users` | gauge | none | Shared Plex users the app follows, besides the admin |
| `plex_language_sync_token_refresh_last_success_timestamp_seconds` | gauge | none | Unix time plex.tv last returned the shared users' tokens. 0 before the first success since the start |
| `plex_language_sync_token_refresh_deadline_timestamp_seconds` | gauge | none | Unix time by which the next successful token refresh is due: the last success, or else the start, plus two 12-hour refresh intervals. Only a success moves it. 0 until the first refresh starts |
| `plex_language_sync_build_info` | gauge | `version` | Always 1. `version` is the release the container runs |

### Conditions

`plex_language_sync_condition` has one series for each code, 0 until something is wrong. While the disk is gone, a code that nobody can judge keeps its last value.

| `code` | 1 means |
| --- | --- |
| `store_gone` | The file was deleted or replaced while the app ran, or its folder is no longer there. A disk that answers with errors shows as `store_saves_failing` instead. The app goes on with what it knew and keeps no new choice |
| `store_lost` | Never, because the app does not start when its data is gone and a backup is still there |
| `store_unreadable` | Never, because the app does not start when its file does not open. Its log says why |
| `store_damaged` | The nightly check found damage in the file. It stays until a later check finds none |
| `store_disk_low` | The disk of `/data` has less than 256 MB left, or less than the file is large |
| `store_limit_near`, `store_limit_reached` | Never, because the app sets no limit for the file |
| `store_saves_failing` | The disk has refused every save for two minutes. The app also writes a small file beside its own once an hour, so a full disk shows when nobody has picked other tracks. It is 0 while `store_gone` is 1 |
| `store_log_long` | The log beside the file is over 64 MB, because the disk is slow |
| `store_end_unknown` | Nobody knows whether a save reached the disk. The app ends and starts again |
| `backup_late` | A nightly backup is two hours late |
| `backup_failed` | The last try of a backup failed |
| `backup_folder_gone` | The folder mounted at `/backups` was not there at the last try |
| `backup_old_stay` | A backup that is too old could not be removed |

The page also carries the Go runtime and process families (`go_*`, `process_*`) under the names Go's official Prometheus client uses, so stock Go dashboards work. Name the scrape job `plex-language-sync`, because `PlexLanguageSyncDown` selects on it. The bundled [dashboard](#dashboard) shows the `plex_language_sync_*` series in Grafana.

No alert reads `store_disk_low`, since how full a disk may get is yours to decide. Write a rule for it if you want one. A disk with no room left rings `PlexLanguageSyncStoreSavesFailing`.

## Logs

The app writes `key=value` text lines to standard error, with times in UTC.

- The first line of each start, `lifecycle.app.started`, names the version. `docker exec plex-language-sync /plex-language-sync version` prints it too.
- At start it logs `configuration loaded` with every setting except `ALLOWED_HOSTS` and the proxy variables, showing of `PLEX_URL` only the server, the token and `METRICS_LISTEN_ADDR` only as `configured` or `unset`, and each ignore list as its number of entries. Then come `connected to plex server` and `authenticated as admin user`.
- When someone besides the container user can reach the app's folder in `/data`, the start logs `sqlitestore.folder.reach_wide` once at WARN and goes on. `reach` says who.
- With a memory limit of 88 MiB or more on the container, the app keeps to most of it. A `memlimit.limit.near` warning means that the container needs more memory. The variable `GOMEMLIMIT` sets a limit of your own in its place.
- When a call to Plex or plex.tv gets no usable answer, `error` says why in one sentence. Where one is known, `cause` beside it has a short word for it, such as `refused`, `dns`, `timeout` or `tls`. An answer that refuses the call stands in `error` with its status, such as `401 Unauthorized`.
- Each play that sets or changes a choice logs `play event detected`, and each new or updated episode logs `library scan event detected`.
- A subtitle matched past the `other-region` tier logs `track language substituted` with the codes and the `match_tier`. Closer matches log `track language matched` at DEBUG.
- The daily deep scan logs `scheduled deep analysis starting` and `deep analysis completed`. The second line carries `unknown_users`, the number of Plex users in the history that the app does not follow, and `complete=true` when the pass covered its whole window. A pass that starts before plex.tv has named the shared users is not complete, so the next one covers its window again.
- When no playback can be attributed to any user for a sustained run, it logs `play event: user resolution stalled` once at WARN with a `cause` field. It logs `play event: user resolution recovered` when attribution works again, with `duration` the time since the stall line.
- When the Plex notification stream drops, it logs `websocket disconnected, reconnecting`, and again after each failed reconnect. The `websocket connected` line that follows carries how long the stream was down as `duration`. When Plex is unreachable at start, `plex connection recovered; leaving degraded state` carries the same field. While connected, the app pings Plex every 2 minutes. When the app was waiting for a message and Plex leaves a ping unanswered for 30 seconds, the app drops the stream with `reason=read_error` and `no pong to a keepalive ping`. A ping sent while the app handles a notification goes unanswered until it finishes, and drops nothing.
- When something is [wrong with the store or its backups](#conditions), it logs `condition.state.began`, at ERROR for a problem and at WARN for a warning. `code` names it and `detail` says what it means. `condition.state.stands` repeats it every ten minutes at the same level, and `condition.state.ended` says that it is over. The first look comes a minute after the start.
- When the Plex listener or the deep scan misses its limit, it logs `health.loop.stalled` once at WARN, with `loop_id` set to `websocket` or `deep_scan` and `code=loop_stalled`. When that loop turns again it logs `health.loop.resumed` with the same `loop_id` and how long it was stale as `duration`.
- With `METRICS_LISTEN_ADDR` set, the listener logs one `httpserver.request.answered` line per request: at DEBUG for `/metrics`, `/healthz` and `/readyz`, so scrapes and probes stay out of the INFO log, and at INFO for any other path.
- The app asks plex.tv for the shared users' tokens once at start, then 12 hours after each success. After a failure it asks again after 5 seconds, and the wait grows up to 5 minutes. Until the first success it follows only the server's owner. A success logs `shared user tokens refreshed`, and a failure logs `failed to refresh shared user tokens` at WARN. The first success after failures logs `shared user token refresh recovered`, with how long refreshes failed as `duration`.
- When the labels of a show cannot be read, a play logs `play event: stopped before the choice was applied` at WARN, and the show is left alone until they can. A deep scan that meets such a show ends with `complete=false`, and the next one goes over the same time again.
- `LOG_LEVEL=debug` adds the reason each event was skipped and the detail of each track match.

ERROR lines are kept for failures that need you. Two kinds stop the start: a setting the app cannot start with, and a store in `/data` that cannot be opened, logged as `store.open.refused` with the reason and the fix. Six come while the app runs: a WebSocket connection that keeps failing to reconnect, a save or a read of `/data` that failed, logged as `cache save failed` or `cache read failed` at most once a minute, a nightly backup that failed, logged as `backup.failed` and tried again every 15 minutes, damage that the nightly check found, logged as `sqlitestore.damage.found`, a file that is no longer in its place, logged as `sqlitestore.file.not_in_place`, and a disk that did not confirm a save, after which the app starts again. What is wrong with the store or its backups has `condition.state.began` and `condition.state.stands` lines beside these, which `PlexLanguageSyncErrorLog` does not count.

The rules in `alerts/logql.yaml` read `deep analysis completed` with `complete=true`, `shared user tokens refreshed`, `user resolution stalled`, `cache save failed`, `cache read failed`, `backup.failed`, `backup.made`, `sqlitestore.damage.found`, `condition.state.*` with `code=store_gone` or `code=store_saves_failing`, `lifecycle.app.started` and the `level=ERROR` lines. The deep scan, token refresh, backup and start lines are INFO, so keep `LOG_LEVEL` at `info` or `debug`.

### What is written down about people

At the default `LOG_LEVEL`, the log names the user, the show and the episode the first time somebody plays an episode of a show, and each time they pick other tracks. With `UPDATE_LEVEL=season`, that first time comes once for each season. It also names them when the app sets up a new episode for them, with the other user if it copied that user's choice, and when their language preferences change. The start names the owner of the server. A user you stop sharing with appears by the number Plex gives them.

With `debug` there is a line for every episode somebody plays. A play the app cannot match to a user has the device's ID there, and so has the warning the app writes when that goes on. With `warn`, only faults name somebody. The app writes only to the container log and keeps no log file of its own, so your Docker log settings and your log collector decide how long these lines stay and who can read them.

[`/data`](configuration.md#what-is-kept-in-data) keeps each user's choices with the show and the time, their language preferences, and for each episode the app set, when it did so and whose choice it followed. Users stand there by the number Plex gives them. The [list of changes](how-it-works.md#looking-up-what-the-app-changed) names them, with the show and the episode, for 90 days. What the app knows of a user stays when you stop sharing with them. What is gone or replaced stays in the backups until the last one that holds it is replaced.

## Alerting

Load [`alerts/promql.yaml`](../alerts/promql.yaml) into your Prometheus-compatible ruler, or [`alerts/logql.yaml`](../alerts/logql.yaml) into Loki's ruler. Load one, not both, or each alert arrives twice under the same name. [Loading metric alert rules](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#loading-metric-alert-rules) and [Loading an app's alert rules](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#loading-an-apps-alert-rules) show how.

`PlexLanguageSyncErrorLog` exists only in `alerts/logql.yaml`. In `alerts/promql.yaml`, `PlexLanguageSyncDown` and `PlexLanguageSyncWebSocketDown` cover its causes. Those two exist only in `alerts/promql.yaml`. In `alerts/logql.yaml`, `PlexLanguageSyncErrorLog` covers a container in a restart loop and a WebSocket that will not reconnect. A container that stopped cleanly writes no line, so only `PlexLanguageSyncTokenRefreshStalled` and `PlexLanguageSyncDeepScanStalled` notice it, about 24 hours 45 minutes and 51 hours later, each window plus its `for:`.

| Alert | File | Fires when | Severity |
| --- | --- | --- | --- |
| `PlexLanguageSyncDown` | `promql.yaml` | the scrape of the `plex-language-sync` job failed, or the job has no target, for 15 minutes | critical |
| `PlexLanguageSyncDeepScanStalled` | both | no complete deep scan in two scan intervals plus 2 hours, 50 hours at the default | warning |
| `PlexLanguageSyncWebSocketDown` | `promql.yaml` | the Plex notification stream has been down for 10 minutes | warning |
| `PlexLanguageSyncResolutionStalled` | both | no playback is being attributed to any user | warning |
| `PlexLanguageSyncTokenRefreshStalled` | both | plex.tv has not returned the shared users' tokens in 24 hours | warning |
| `PlexLanguageSyncCacheSaveFailed` | both | a save to `/data` or a read from it failed in the last hour | critical |
| `PlexLanguageSyncBackupLate` | both | last night's backup is 3 hours late, or in `logql.yaml` it failed 9 times in 3 hours or none was made for 51 hours | warning |
| `PlexLanguageSyncStoreDamaged` | both | the nightly check found damage in the file in `/data` | critical |
| `PlexLanguageSyncStoreSavesFailing` | both | the disk of `/data` has taken nothing for 7 minutes, and no choice was lost by it in the last hour | critical |
| `PlexLanguageSyncStoreGone` | both | the file in `/data` has not been in its place for 5 minutes, such as after its folder was deleted | critical |
| `PlexLanguageSyncErrorLog` | `logql.yaml` | 3 or more ERROR lines in 15 minutes, such as a token Plex rejects or a WebSocket that will not reconnect | warning |

Each rule's description in its file says what to check first when it fires. Notes on each rule:

- `PlexLanguageSyncDeepScanStalled` fires on silence. A stalled scan means episodes Plex added during a missed real-time event get no tracks, and recorded choices are no longer applied again to recent history.
- Only a complete pass counts. A pass that stops early, because Plex failed to answer or the circuit breaker tripped, logs `complete=false` and leaves its window to the next pass.
- The window is two intervals plus 2 hours, so one missed pass never fires it. A container that restarts during every pass never completes one, and the window catches that too.
- In `alerts/promql.yaml` the rule reads `DEEP_SCAN_INTERVAL` from the metrics, so it needs no editing and stays silent with the scan off. It keeps its clock across restarts, because the app reads the time of its last complete pass from `/data` at start.
- Until a first complete pass is recorded, the metric rule counts from the process start. So on a new install whose first pass never completes, a container that restarts more often than two intervals plus 2 hours keeps the metric rule silent. The log rule still fires.
- In `alerts/logql.yaml` the window is a fixed 50 hours, which fits the default `24h` interval. If you changed `DEEP_SCAN_INTERVAL`, set the window to two intervals plus 2 hours. With the scan `off`, `disabled` or `0`, drop the rule, because it would fire forever.
- The log rule cannot tell a stalled scan from a container that never started, a renamed container or a log pipeline that stopped shipping this stream.
- `PlexLanguageSyncTokenRefreshStalled` follows the shared users' token refresh. The app needs each shared user's token from plex.tv to set that user's tracks, so while refreshes fail, a user shared since the last success, or one whose token changed, gets no tracks set. Users already known keep working until the app restarts.
- A short plex.tv outage never fires it: the window is two refreshes, 24 hours, plus 15 minutes, and the alert waits 15 more under its `for:`. In `alerts/promql.yaml` the rule reads the deadline from the metrics. In `alerts/logql.yaml` the window is a fixed 24 hours and 30 minutes since the last `shared user tokens refreshed` line.
- The log rule cannot tell a stalled refresh from a container that never started or a log pipeline that stopped shipping this stream.
- `PlexLanguageSyncErrorLog` counts ERROR lines. A fatal setting is a wrong `BACKUP_HOUR` or `BACKUP_KEEP`, as [What a wrong value does](configuration.md#what-a-wrong-value-does) says, a bad `PLEX_TOKEN`, a `PLEX_URL` that is no plain address or points at another server, a TLS failure on an `https://` `PLEX_URL`, an unusable `METRICS_LISTEN_ADDR`, a malformed `HTTP_PROXY` or `HTTPS_PROXY`, or a store in `/data` that does not open. A Plex server error that repeats, such as 501, is fatal too. The app logs it and exits, so the container restarts in a loop. An unreachable Plex at start is retried at WARN. In `alerts/logql.yaml` this rule is what reports a container that is up and failing, and in `alerts/promql.yaml` `PlexLanguageSyncWebSocketDown` does.
- `PlexLanguageSyncCacheSaveFailed` fires for an hour after a save to `/data` or a read from it fails. `alerts/promql.yaml` counts the failures, and `alerts/logql.yaml` reads their `cache save failed` and `cache read failed` lines. Three of these lines within 15 minutes also fire `PlexLanguageSyncErrorLog`.
- `PlexLanguageSyncBackupLate` in `alerts/promql.yaml` ends with the next good backup. The log rule counts `backup.failed` lines, one every 15 minutes, so it can go on for up to an hour longer. It also waits for a `backup.made` line in 50 hours, two nights and a little more, so it fires too for a container that does not run or a log pipeline that stopped shipping this stream. With `BACKUP_HOUR=off`, take this rule out of `alerts/logql.yaml`. The one in `alerts/promql.yaml` stays silent then.
- `PlexLanguageSyncStoreDamaged` ends when a nightly check finds no damage. [Take a backup back](configuration.md#backups) with `--without-today=plex-language-sync`, because today's state cannot be kept from a damaged file. The log rule reads `sqlitestore.damage.found`, which each nightly check writes while the damage is there, so it goes on for up to 26 hours after a restore.
- `PlexLanguageSyncStoreGone` needs you. Bring the disk or the folder back, then restart the container, because Docker keeps the lost one until then. When backups are still there, the start says how to [take one back](configuration.md#backups). Without any, and with nothing left of the old file, the app begins empty.
- `PlexLanguageSyncStoreSavesFailing` tells of a full or read-only disk before a choice is lost. The app looks once an hour, so the alert can come an hour after the disk has filled up. Free room on it, or look why it is read-only. When a choice could not be saved, `PlexLanguageSyncCacheSaveFailed` fires for an hour in its place.
- `PlexLanguageSyncResolutionStalled` follows the app's own stall. The app finds the viewer by matching each playback notification with the server's active sessions. It skips an event it cannot attribute rather than save a language choice under the wrong user. With `cause=sessions_unreadable`, the session list could not be read for 20 events in a row. With `cause=all_clients_absent`, the list was read every time but 5 different client and item pairs were missing from it, and the log's `absent_pairs` field carries that count.
- Repetition alone never fires `PlexLanguageSyncResolutionStalled`, and a paused client never counts toward it. Three normal cases look like a missing session. Plex announces playback a few seconds before the session can be read. An idle web client keeps announcing a finished item while its tab stays open. A client whose session Plex removed keeps announcing it as paused. Individual skips log at DEBUG.
- The metric rule holds until playback is attributed again. The log rule holds for 6 hours after the stall line and does not follow recovery, so check for a later `play event: user resolution recovered` line.

Thresholds, windows and the `severity` labels are starting points. In `alerts/logql.yaml`, change the `container` selector to the label your log collector sets, such as `job` or `service`. In `alerts/promql.yaml`, keep the scrape job name that `PlexLanguageSyncDown` names.

## Dashboard

[`grafana-dashboard.json`](../grafana-dashboard.json) imports as the Plex Language Sync dashboard. It reads the metrics above from a Prometheus data source and needs Grafana 13.2 or newer. It works whatever you name the scrape job. The Instance variable lists the `instance` values of `plex_language_sync_build_info`, so with one container it is picked for you, and with several it picks the one to show. The dashboard has one page of four rows:

- Needs attention appears only while an alert from `alerts/promql.yaml` fires, with one tile per rule. Each tile reads its rule's `ALERTS` series, which Prometheus and the Mimir ruler store beside your metrics, so the row stays hidden while those rules are not loaded. A scrape job with no target fires `PlexLanguageSyncDown` with no instance, and its tile shows that case too.
- Now shows whether the Plex notification stream is connected, when the last complete deep scan finished, when the next one is due and how many shared users the app follows. It reads `plex_language_sync_websocket_connected`, the two deep scan timestamps and `plex_language_sync_shared_users`.
- Sync charts the audio and subtitle choices written to Plex, set or failed, from `plex_language_sync_track_updates_total`. It also charts the plays handled, matched to a user or skipped, from `plex_language_sync_play_events_total`.
- Deep scan and Plex connection charts the complete and incomplete deep scans from `plex_language_sync_deep_scan_runs_total`. It also shows when the Plex notification stream was connected over the selected range, and the reconnect attempts from `plex_language_sync_websocket_reconnects_total`.

The charts that count per interval also read `process_start_time_seconds` to find a container restart. Keep the `process_*` series in your scrape, or a restart draws a negative bar.

The dashboard is versioned with the image, and the `grafana-dashboard.json` of release `<tag>` matches the metrics that image serves. Each release attaches it with its checksum at `https://github.com/cplieger/plex-language-sync/releases/download/<tag>/grafana-dashboard.json`, and each image publish pushes it as the OCI artifact `ghcr.io/cplieger/plex-language-sync/dashboard:<tag>`. The file sets `metadata.name` to `plex-language-sync`, which Grafana uses as the dashboard UID, so importing a newer copy over the old one updates it in place.

## Knowing the app is alive

| Route | Method | Port | Login | Answers |
| --- | --- | --- | --- | --- |
| `/healthz` | `GET`, `HEAD` | `METRICS_LISTEN_ADDR`, unset by default | none | `200 {"status":"ok"}`, or `503 {"status":"unhealthy","reasons":[...]}` |
| `/readyz` | `GET`, `HEAD` | the same port | none | `200 {"status":"ok"}` once the app has opened `/data`, whether or not Plex answers, or `503 {"status":"unhealthy","reasons":[...]}` before that and from the start of a shutdown. `HEAD` answers the same status with no body |
| `/metrics` | `GET` | the same port | none. Keep the port on your network | Prometheus text format |

**What healthy means.** The app is healthy once it has reached Plex, or has started retrying a Plex that was unreachable at start, and until it begins to shut down. Each of its three loops must also show it is still turning within its own limit:

- The Plex listener connects to Plex, reads its notifications and reconnects after a drop. It turns whether Plex is connected, quiet, slow or unreachable: each message, each answer to its 2-minute ping, each request it sends Plex while it handles a message, each connect attempt and each 2 minutes of waiting counts. Its limit is 7 minutes, one 2-minute turn plus 5 minutes for the slowest step, a connect attempt of two requests that each give Plex 2 minutes to answer.
- The deep scan starts or finishes a pass at least every two intervals plus 2 hours, 50 hours at the default, counted from the start. While it waits for Plex at start, it turns once per interval. With the scan off, it is not checked.
- The look at the data in `/data` comes once a minute. Its limit is 3 minutes.

A loop that misses its limit makes the app unhealthy, and `/healthz` names it in `reasons`: `the Plex listener has stopped`, `the deep scan stopped making progress` or `the app stopped looking at its data`. Plex being unreachable never makes the app unhealthy, because the listener keeps turning while it retries. The outage shows on `/metrics` as `plex_language_sync_websocket_connected` at 0, and in the log.

**The app is also unhealthy while it cannot write where it has to.** `/healthz` then names the [condition](#conditions) in `reasons`, with what helps: `store_gone` or `store_saves_failing` for the file in `/data`, and `backup_failed` or `backup_folder_gone` after a backup that could not be made. The app goes on with what it knew. Free at least 256 MB of the disk, and it is healthy again once the app has written there, mostly within two minutes, or within 15 minutes after a failed backup. When the disk or the folder was away, bring it back first and then restart the container, because a running container keeps the old mount. Let no tool restart it before that: Docker makes an empty folder in place of one that is missing, and the app then learns everything anew and shows healthy. [What is kept in `/data`](configuration.md#what-is-kept-in-data) says how to take a backup back.

**Docker health.** The image checks itself every 30 seconds with `/plex-language-sync health`, which reads the health file the app refreshes at `/dev/shm/plex-language-sync.healthy`. The app refreshes that file every 10 seconds while the checks above pass, and removes it when one fails. The check fails when the file is missing or older than 30 seconds. If that file cannot be written, the check passes and the log says so once, while `/healthz` on the metrics listener still gives the true answer.

Docker marks the container unhealthy after 3 failures, and allows 15 seconds after a start. Docker's health status notifies nobody on its own, and Docker does not restart an unhealthy container. `/healthz` answers from the app's memory and gives the same verdict as the image's check.

**Who is told.**

| You run | A dead app | A wedged app |
| --- | --- | --- |
| Prometheus with this app's rules | `PlexLanguageSyncDown` | `PlexLanguageSyncDeepScanStalled` for the deep scan, and `PlexLanguageSyncWebSocketDown` for a Plex listener stuck while disconnected. For one stuck while connected, an uptime prober on `/healthz` |
| Loki only | `PlexLanguageSyncErrorLog` for a restart loop, `PlexLanguageSyncTokenRefreshStalled` about 24 hours 45 minutes after the last token refresh, and `PlexLanguageSyncDeepScanStalled` about 51 hours after the last complete deep scan | `PlexLanguageSyncDeepScanStalled` for the deep scan. For the Plex listener, something that watches Docker health |
| Docker or Unraid only | an uptime prober on `/healthz`, or something that watches Docker health | the same |

**Probing from outside.** Check `GET http://<host>:<port>/healthz` and pass on status 200 only. When `<host>` is a name, list it in `ALLOWED_HOSTS`. Do not match the body. Use a 5-second timeout, check every 60 seconds, alert after 3 failures, and wait 15 seconds after a first start. A Kubernetes liveness probe that must ignore readiness uses a `tcpSocket` probe on the port. With `METRICS_LISTEN_ADDR` unset, the app opens no port, so nothing outside the container can probe it. Watch Docker health, or set `METRICS_LISTEN_ADDR` and probe its `/healthz`.
