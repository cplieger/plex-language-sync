# plex-language-sync

[![Image Size](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/plex-language-sync/badges/size.json)](https://github.com/cplieger/plex-language-sync/pkgs/container/plex-language-sync) [![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](https://github.com/cplieger/plex-language-sync/pkgs/container/plex-language-sync) [![base: Distroless](https://img.shields.io/badge/base-Distroless_nonroot-4285F4?logo=google)](https://github.com/cplieger/plex-language-sync/blob/main/Dockerfile) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/plex-language-sync/badges/mutation.json)](https://github.com/cplieger/plex-language-sync/issues?q=label%3Agremlins-tracker) [![SBOM](https://img.shields.io/badge/SBOM-SPDX-1D4ED8)](https://github.com/cplieger/plex-language-sync/releases)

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
    image: ghcr.io/cplieger/plex-language-sync:latest
    container_name: plex-language-sync
    restart: unless-stopped
    stop_grace_period: 20s  # time to save what it learned on stop. Docker's 10s default is too short
    # Run "sudo mkdir -p /opt/appdata/plex-language-sync && sudo chown 1000:1000 /opt/appdata/plex-language-sync"
    # before the first start, or nothing it learns is saved. If .env sets PUID and PGID, use those numbers.
    user: "${PUID:-1000}:${PGID:-1000}"

    environment:
      - PLEX_URL  # from .env, the address you open Plex at, such as http://192.0.2.10:32400
      - PLEX_TOKEN  # from .env, the server owner's Plex token. docs/configuration.md shows how to read it from a Docker secret
      - "UPDATE_LEVEL=show"  # show = whole show, season = current season only
      - "UPDATE_STRATEGY=all"  # all = every episode, next = only the episodes after the one you played

    volumes:
      - "/opt/appdata/plex-language-sync:/config"  # what it learns, the shared users' tokens, the key file that seals them and its schedule. Back it up whole
```

1. Create the config folder and give it to the container user: `sudo mkdir -p /opt/appdata/plex-language-sync && sudo chown 1000:1000 /opt/appdata/plex-language-sync`. If your `.env` sets `PUID` and `PGID`, use those numbers instead of `1000`.
2. Find your Plex token with Plex's guide, [Finding an authentication token](https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/). Sign in as the server's owner.
3. Create a file named `.env` beside `compose.yaml` with these two lines:

   ```sh
   PLEX_URL=http://192.0.2.10:32400
   PLEX_TOKEN=your-plex-token
   ```

   `PLEX_URL` is the address you open Plex at from another device on your network, with `http://` and the port, not `localhost`.
4. Run `docker compose up -d`.

Run `docker logs plex-language-sync`. You should see `connected to plex server`. The first time you play an episode of a show, the log shows `play event detected`. If you see `cannot establish initial plex connection`, Plex rejected the token or the address reaches a different server.

On Unraid, open the **Apps** tab, search for plex-language-sync and click **Install**. Enter your Plex URL and token. Under Settings, Docker, in the advanced view, set the Docker stop time-out to 20 seconds or more.

## Configuration reference

Settings are environment variables. The app reads them once at start, so recreate the container after a change (with Compose, `docker compose up -d`; a plain restart keeps the old settings). After changing only the contents of a `PLEX_URL_FILE` or `PLEX_TOKEN_FILE` file, run `docker compose up -d --force-recreate plex-language-sync`, because Compose does not notice that change. An unrecognized value logs a warning and falls back to its default.

| Variable | Description | Default |
| --- | --- | --- |
| `PLEX_URL` | Address of your Plex server, with scheme and port, such as `http://192.0.2.10:32400`. `PLEX_URL_FILE` reads it from a file instead | required |
| `PLEX_TOKEN` | Plex token of the server's owner. `PLEX_TOKEN_FILE` reads it from a file instead | required |
| `UPDATE_LEVEL` | `show` changes the whole show, `season` only the current season | `show` |
| `UPDATE_STRATEGY` | `all` changes every episode in scope, `next` only the episodes after the one played | `all` |
| `TRIGGER_ON_PLAY` | Follow the tracks you choose while watching | `true` |
| `TRIGGER_ON_SCAN` | Set tracks on episodes Plex adds or updates | `true` |
| `LEARN_LANGUAGE_PROFILES` | Learn audio and subtitle pairs, and use them on new shows Plex adds | `true` |
| `SUBTITLE_MATCH_TIER` | Subtitles reach `identical`, `same-language`, `other-region`, `other-script`, `intelligible` or `shared-literacy`. Default `other-region`: one language in two regional standards CLDR rates apart. `same-language` keeps your standard. [Tiers](https://github.com/cplieger/langtag#tiers) | `other-region` |
| `DEEP_SCAN_INTERVAL` | How often a scan of recent history repairs missed episodes, such as `24h` or `12h`. `off` turns it off | `24h` |
| `IGNORE_LABELS` | Comma-separated Plex labels that leave a show out. Setting it replaces the defaults | `PAL_IGNORE,PLS_IGNORE` |
| `IGNORE_LIBRARIES` | Comma-separated library names to leave out | _(unset)_ |
| `PLEX_CA_CERT_PATH` | Certificate authority file for an `https://` Plex address with a self-signed or private certificate | _(unset)_ |
| `KEY_PATH` | Absolute path of the key file that seals the shared users' tokens, created on the first start. [The key file](docs/configuration.md#the-key-file) | `/config/keys/key` |
| `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` | Proxy for requests to `http://` and `https://` addresses, such as `http://proxy.lan:3128`, and comma-separated hosts that skip it. They reach Plex, its listener and plex.tv; `localhost` and loopback addresses never use one. The lowercase forms win. A malformed `HTTP_PROXY` or `HTTPS_PROXY` stops the app at start. [Sending through a proxy](docs/configuration.md#sending-through-a-proxy) | _(unset)_ |
| `LOG_LEVEL` | `debug`, `info`, `warn` or `error`. `debug` shows why each event was skipped | `info` |
| `METRICS_LISTEN_ADDR` | Address for Prometheus metrics at `/metrics`, a health check at `/healthz` and a readiness check at `/readyz`, such as `:9471`. Unset opens no port | _(unset)_ |
| `ALLOWED_HOSTS` | Comma-separated names or IP addresses that your scraper and health prober put in the URL, such as `plex-language-sync,192.0.2.10`. A port after the name needs no entry of its own. Any other `Host` gets `403`, except a request made inside the container to `localhost`, `127.0.0.1` or the container's own address. So unset, only those are answered, and a scraper or an outside prober is refused until its name or address is listed. An entry that is not a bare name or IP address with an optional port, such as one with a scheme, path, CIDR prefix or wildcard, is dropped: the start log names `ALLOWED_HOSTS` and the entry's position, and the other entries still apply | _(unset)_ |

Labels and library names match exactly, with case counted. Audio never switches to another language, whatever the tier. [Configuration](docs/configuration.md) explains the subtitle tier, https setup and the files kept in `/config`.

| Mount | Description |
| --- | --- |
| `/config` | What the app learns, the shared users' sealed tokens, their key file and the deep-scan schedule. Keep it across updates, and back it up whole. |

plex-language-sync opens no port unless you set `METRICS_LISTEN_ADDR`, which serves `/metrics`, `/healthz` and `/readyz` on that address.

## Security

plex-language-sync listens on no port by default, and connects out only to your Plex server and plex.tv. With `METRICS_LISTEN_ADDR` set, it serves counts and health states there with no login, never a token or a user name. Publish that port only to your monitoring network.

plex-language-sync never logs your Plex token or writes it to `/config`. The shared users' tokens are sealed in `/config/tokens.json` with the key file in `/config/keys/`, so protect that folder and [encrypt its backups](docs/configuration.md#the-key-file). A plain `http://` address to another machine sends the token unencrypted, and the app logs a warning at start when you use one. The image runs as a non-root user on a distroless base, which has no shell. [Security](docs/hardening.md) has a hardened compose setup.

## Troubleshooting

When Plex is unreachable at start, the app keeps retrying instead of exiting, so the container does not restart in a loop while Plex boots. Its healthcheck passes while it retries, so a tool that restarts unhealthy containers leaves it running. A setting Plex rejects stops the app first, so the container restarts and never turns healthy. The container turns unhealthy when the Plex listener or the deep scan stops, never because Plex is unreachable. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) has the limits.

- The container restarts in a loop with `cannot establish initial plex connection`. Plex rejected the token, refused the request as too many (status 429), or answered a server error that repeats (such as 501), the address reaches another server, or an `https://` connection failed TLS (a certificate the app cannot verify, or a server that does not answer TLS there). Check `.env`, or set `PLEX_CA_CERT_PATH` for your own certificate.
- The log says `required environment variable is missing or unreadable`. Its `error` field says why. When it starts `secret PLEX_URL from PLEX_URL_FILE` or `secret PLEX_TOKEN from PLEX_TOKEN_FILE`, the file setting is blank or refused, or the container cannot read the file it names: fix the secret mount, or go back to the variable as [Keeping the token and address in files](docs/configuration.md#keeping-the-token-and-address-in-files) says. When it says the secret file is blank, that file is empty or holds only white space or default-ignorable characters, which a renderer may ignore, such as a byte-order mark or a variation selector: fix the file. When it says the secret is blank, `PLEX_URL` or `PLEX_TOKEN` reached the container empty or holding only such characters: put the address or token in `.env`. When it says the variable is missing, `PLEX_URL` or `PLEX_TOKEN` did not reach the container: check `.env` and that `compose.yaml` lists it under `environment:`. Then run `docker compose up -d`, or `docker compose up -d --force-recreate` after changing only a secret file.
- The container exits with `cannot start the ops listener`. When the error says `cannot listen on METRICS_LISTEN_ADDR`, set `METRICS_LISTEN_ADDR` to a free port, such as `:9471`.
- A scrape or a health probe gets `403` with `host_not_allowed`, and the log shows `httpserver: host not allowed` with the `host` it sent. Add that name or address to `ALLOWED_HOSTS`.
- The log shows `ALLOWED_HOSTS entries dropped` with `positions`. Those entries, counted from 1, are not a bare name or IP address with an optional port (for example one with a scheme, path, CIDR prefix or wildcard), so no `Host` can match them. Write each as a bare name or address, such as `plex-language-sync` for `http://plex-language-sync:9471`.
- The container exits with `invalid proxy setting`. The error names the variable whose value is refused and what is wrong, such as a missing `http://`, but not the value. When no single variable is at fault, it names every proxy variable you set. Write the proxy as `http://host:port` or `https://host:port`, with no path.
- The log keeps saying `plex still unreachable; retrying`. Use Plex's network address, not `localhost`, and check that Plex is running.
- A user you shared the server with is not followed, and the log says `failed to refresh shared user tokens`. The container cannot reach plex.tv. Give it a network with internet access.
- The container restarts in a loop with `cache directory cannot be used`. The `error` field says why. `/config` may be missing, a link or a file, another user's, or not writable by the container user. Mount a folder at `/config` and give it and its files to the container user, for example with `sudo chown -R 1000:1000 /opt/appdata/plex-language-sync`, using your `PUID` and `PGID` if you set them. The app checks this at start, before it reads its deep-scan schedule or cache and before it connects to Plex.
- The container restarts in a loop with `cache.file.refused`. The cache file named in `file` does not load, `error` says why, and `fix` says what to do. Give a file another user owns to the container user with the `chown` above. Move a link or a folder aside and put the regular file back in its place. For a damaged file, see [What is kept in `/config`](docs/configuration.md#what-is-kept-in-config).
- The log says `cache save on shutdown failed`. Some of the last save before the container stopped did not reach `/config`, for example on a full disk, so part of what the app learned since its previous save may be missing after the restart. The `error` field says which file and why.
- The container restarts in a loop with `keys.open.missing`, `keys.open.failed`, `keys.create.failed` or `invalid KEY_PATH`. [The key file](docs/configuration.md#the-key-file) says what each means and how to fix it.
- The log warns `cache.path.reach_wide` at start. Someone besides the container user can reach `/config`, a test file the start makes there, or a cache file named by `file`. That usually comes from an access list the folder passes on. With `grant=unproven`, the app could not tell who can. The app goes on, since who may read its data is your call. The tokens in `tokens.json` stay sealed, but `profiles.json` holds your users' viewing habits, so keep others out of `/config` unless you mean to share it.

## Monitoring

plex-language-sync serves Prometheus metrics when you set `METRICS_LISTEN_ADDR`, and opens a port only then. Six alert rules ship in [`alerts/promql.yaml`](alerts/promql.yaml), and [`grafana-dashboard.json`](grafana-dashboard.json) is a dashboard for Grafana 13.2 or newer. Without a metric store, load the five Loki rules in [`alerts/logql.yaml`](alerts/logql.yaml) instead, with `LOG_LEVEL` at `info`. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) says what the Docker healthcheck proves and who is told. [Monitoring and alerts](docs/monitoring.md) lists the metrics, the dashboard, the log lines and the rules.

## Documentation

- [How plex-language-sync works](docs/how-it-works.md) explains how tracks are matched and chosen, for anyone asking why a show did not follow.
- [Configuration](docs/configuration.md) covers subtitle matching tiers, leaving shows out, https and the files in `/config`.
- [Monitoring and alerts](docs/monitoring.md) covers the metrics, the Grafana dashboard, the log lines, both rule files and who tells you the app stopped.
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
