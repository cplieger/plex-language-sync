# plex-language-sync

[![Image Size](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/plex-language-sync/badges/size.json)](https://github.com/cplieger/plex-language-sync/pkgs/container/plex-language-sync) [![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](https://github.com/cplieger/plex-language-sync/pkgs/container/plex-language-sync) [![base: Distroless](https://img.shields.io/badge/base-Distroless_nonroot-4285F4?logo=google)](https://github.com/cplieger/plex-language-sync/blob/main/Dockerfile) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/plex-language-sync/badges/mutation.json)](https://github.com/cplieger/plex-language-sync/issues?q=label%3Agremlins-tracker) [![SBOM](https://img.shields.io/badge/SBOM-SPDX-1D4ED8)](https://github.com/cplieger/plex-language-sync/releases)

This README may describe changes that are not released yet. For the newest stable release, follow the [README on the `main` branch](https://github.com/cplieger/plex-language-sync/blob/main/README.md).

<!-- hub-overview BEGIN -->
plex-language-sync remembers the audio and subtitle languages you pick for each TV show in Plex and sets them on every other episode, for each user of your server. It chooses between the tracks your files already have and downloads nothing.

![The bundled Grafana dashboard showing the Plex connection up, the last and next complete deep scan and the shared users followed, charts of the track selections written and plays handled over 7 days, and the deep scans, connection and reconnects](docs/images/header.png)

## What it does

plex-language-sync keeps a show on the audio and subtitles you pick once, in four ways:

- Sets your choice on the rest of the show as soon as you pick it on one episode.
- Gives new episodes the same tracks when Plex adds them.
- Learns which subtitles you pair with each audio language, and sets them on new shows Plex adds.
- Keeps a separate choice for every user your server is shared with.

You can limit it to the current season or to later episodes, and leave out shows or libraries.

## Who it is for

plex-language-sync is built for Plex servers where people watch TV shows in more than one language, such as anime in Japanese with English subtitles, or a household with different preferences. It handles TV episodes only, never movies, and has no web page. Without it, you would pick the audio and subtitle track in the player on every episode.

You need a Plex Media Server and its owner's Plex token. To follow shared users, the container also needs internet access to reach plex.tv.

plex-language-sync is free software under the GPL-3.0-or-later license.
<!-- hub-overview END -->

## Quick start

The image is on GitHub Container Registry and on Docker Hub as `cplieger/plex-language-sync`, for `amd64` and `arm64`. This is the [`compose.yaml`](compose.yaml) in this repository.

```yaml
services:
  plex-language-sync:
    image: ghcr.io/cplieger/plex-language-sync:v3
    container_name: plex-language-sync
    restart: unless-stopped
    # Run "sudo mkdir -p /opt/appdata/plex-language-sync && sudo chown 1000:1000 /opt/appdata/plex-language-sync"
    # before the first start, or the container restarts in a loop. If .env sets PUID and PGID, use those numbers.
    user: "${PUID:-1000}:${PGID:-1000}"

    environment:
      - PLEX_URL  # from .env, the address you open Plex at, such as http://192.0.2.10:32400
      - PLEX_TOKEN  # from .env, the server owner's Plex token. docs/configuration.md shows how to read it from a Docker secret
      - "UPDATE_LEVEL=show"  # show = whole show, season = current season only
      - "UPDATE_STRATEGY=all"  # all = every episode, next = only the episodes after the one you played

    tmpfs:
      - "/run/plex-language-sync:size=1m,mode=0700,uid=${PUID:-1000},gid=${PGID:-1000}"  # for the commands "changes" and "scan"

    volumes:
      - "/opt/appdata/plex-language-sync:/data"  # what it learns and its schedule. Back it up
```

1. Create the data folder and give it to the container user: `sudo mkdir -p /opt/appdata/plex-language-sync && sudo chown 1000:1000 /opt/appdata/plex-language-sync`. If your `.env` sets `PUID` and `PGID`, use those numbers instead of `1000`.
2. Find your Plex token with Plex's guide, [Finding an authentication token](https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/). Sign in as the server's owner.
3. Create a file named `.env` beside `compose.yaml` with these two lines:

   ```sh
   PLEX_URL=http://192.0.2.10:32400
   PLEX_TOKEN=your-plex-token
   ```

   `PLEX_URL` is the address you open Plex at from another device on your network, with `http://` and the port, not `localhost`. The address your browser shows on Plex's own page works too, such as `http://192.0.2.10:32400/web/index.html#!/`. An address at `app.plex.tv` does not, because that is Plex's site and not your server.
4. Run `docker compose up -d`.

Run `docker logs plex-language-sync`. You should see `connected to plex server`. The first time you play an episode of a show, the log shows `play event detected`. If you see `cannot establish initial plex connection`, Plex rejected the token or the address reaches a different server.

On Unraid, open the **Apps** tab, search for plex-language-sync and click **Install**. Enter your Plex URL and token.

## Configuration reference

Settings are environment variables. The app reads them once at start, so run `docker compose up -d` after a change. When the app does not understand a value, most settings take their default, with a warning that names the setting. [What a wrong value does](docs/configuration.md#what-a-wrong-value-does) lists those that stop the start. [Configuration](docs/configuration.md#every-setting) lists every setting, with those for a proxy and for a certificate of your own.

| Variable | Description | Default |
| --- | --- | --- |
| `PLEX_URL` | Address of your Plex server, with scheme and port, such as `http://192.0.2.10:32400`. `PLEX_URL_FILE` reads it from a file instead | required |
| `PLEX_TOKEN` | Plex token of the server's owner. `PLEX_TOKEN_FILE` reads it from a file instead | required |
| `UPDATE_LEVEL` | `show` changes the whole show, `season` only the current season | `show` |
| `UPDATE_STRATEGY` | `all` changes every episode in scope, `next` only the episodes after the one played | `all` |
| `TRIGGER_ON_PLAY` | Follow the tracks you choose while watching | `true` |
| `TRIGGER_ON_SCAN` | Set tracks on episodes Plex adds or updates | `true` |
| `LEARN_LANGUAGE_PROFILES` | Learn audio and subtitle pairs, and use them on new shows Plex adds | `true` |
| `SUBTITLE_MATCH_TIER` | How far a subtitle may be from the language you chose. `same-language` refuses another region, such as `pt-PT` for `pt-BR`. | `other-region` |
| `DEEP_SCAN_INTERVAL` | How often a scan of recent history repairs missed episodes, such as `24h` or `12h`. `off` turns it off | `24h` |
| `IGNORE_LABELS` | Comma-separated Plex labels that leave a show out. Setting it replaces the defaults | `PAL_IGNORE,PLS_IGNORE` |
| `IGNORE_LIBRARIES` | Comma-separated library names to leave out | _(unset)_ |
| `LOG_LEVEL` | `debug`, `info`, `warn` or `error`. `debug` shows why each event was skipped | `info` |
| `METRICS_LISTEN_ADDR` | Address for Prometheus metrics at `/metrics`, a health check at `/healthz` and a readiness check at `/readyz`, such as `:9471`. Unset opens no port | _(unset)_ |
| `ALLOWED_HOSTS` | Comma-separated host names your scraper and health prober use in the URL, such as `plex-language-sync`. An IP address and `localhost` need no entry | _(unset)_ |

Labels and library names match exactly, with case counted. Audio never switches to another language, and [How far a subtitle match may reach](docs/configuration.md#how-far-a-subtitle-match-may-reach) lists all six tiers.

| Mount | Description |
| --- | --- |
| `/data` | What the app learns, a backup of it from each night, and the deep-scan schedule. Keep it across updates. |

plex-language-sync opens no port unless you set `METRICS_LISTEN_ADDR`, which serves `/metrics`, `/healthz` and `/readyz` on that address.

## Security

plex-language-sync listens on no port by default, and connects out only to your Plex server and plex.tv. With `METRICS_LISTEN_ADDR` set, it serves counts and health states there with no login, never a token or a user name. Publish that port only to your monitoring network.

plex-language-sync never logs a Plex token or writes one to `/data`. It keeps the shared users' tokens in memory and fetches them from plex.tv at each start. A plain `http://` address to another machine sends the token unencrypted, and the app logs a warning at start when you use one. The image runs as a non-root user on a distroless base, which has no shell. [Security](docs/hardening.md) has a hardened compose setup.

## Troubleshooting

When Plex is unreachable at start, the app keeps trying and the container stays healthy. A setting that Plex refuses stops the app, so the container restarts in a loop. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) says what the health check proves.

- `cannot establish initial plex connection`. Plex refused the token, or the address leads to another server or fails TLS. Check `.env`.
- `required environment variable is missing or unreadable`. The `error` field names the setting and the fix.
- `store.open.refused`. The app cannot use `/data`, and `fix` says what to do. Usually the folder belongs to another user, so give it to the container user as in step 1. When nobody has mounted `/data`, add the line under `volumes:`.
- `plex still unreachable; retrying`. Use Plex's network address, not `localhost`, and check that Plex is running.
- `failed to refresh shared user tokens`. The container cannot reach plex.tv, so a user you shared the server with is not followed. Give it a network with internet access.
- A scrape or a health probe gets `403` with `host_not_allowed`. Add the `host` from the log to `ALLOWED_HOSTS`.

[Troubleshooting](docs/troubleshooting.md) has every message, with more causes.

## Monitoring

plex-language-sync serves Prometheus metrics when you set `METRICS_LISTEN_ADDR`, and opens a port only then. Alert rules ship in [`alerts/promql.yaml`](alerts/promql.yaml), and [`grafana-dashboard.json`](grafana-dashboard.json) is a dashboard for Grafana 13.2 or newer. Without a metric store, load the Loki rules in [`alerts/logql.yaml`](alerts/logql.yaml) instead, with `LOG_LEVEL` at `info`. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) says what the Docker healthcheck proves and who is told. [Monitoring and alerts](docs/monitoring.md) lists the metrics, the dashboard, the log lines and the rules.

## Documentation

- [How plex-language-sync works](docs/how-it-works.md) explains how tracks are matched and chosen, for anyone asking why a show did not follow.
- [Configuration](docs/configuration.md) covers every setting, https and what is kept in `/data`.
- [Troubleshooting](docs/troubleshooting.md) lists what the log says when something needs you, and what to do.
- [Monitoring and alerts](docs/monitoring.md) covers the metrics, the dashboard, the log lines and the alert rules.
- [Security](docs/hardening.md) covers token handling, a hardened compose setup and what the image contains.

## Credits

- The way plex-language-sync matches tracks across episodes and reacts to Plex's events follows [Plex-Auto-Languages](https://github.com/RemiRigal/Plex-Auto-Languages) by [@RemiRigal](https://github.com/RemiRigal), the original per-show language project for Plex.
- Its stream scoring and its handling of tracks for the visually impaired follow the [JourneyDocker fork](https://github.com/JourneyDocker/Plex-Auto-Languages) of that project.
- It talks to Plex through the [Plex Media Server API](https://developer.plex.tv/pms/) and over [coder/websocket](https://github.com/coder/websocket).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## Disclaimer

This project is built with care and follows security best practices, but it is intended for personal / self-hosted use. No guarantees of fitness for production environments. Use at your own risk.

This project was built with AI assistance. The human maintainer defines architecture, supervises implementation, and makes all final decisions.

## License

GPL-3.0-or-later. See [LICENSE](LICENSE). The image carries the license text of
every bundled component under `/usr/share/licenses/`.
