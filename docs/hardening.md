# Security

This page covers how plex-language-sync handles your Plex token, a hardened compose setup, and what the image contains. Read it when you want to lock the container down further than the quick start does.

## Network exposure

plex-language-sync listens on no port by default, so there is nothing to expose or put behind a proxy. It connects out to your Plex server, and to plex.tv to fetch the shared users' tokens.

If you set `METRICS_LISTEN_ADDR`, the app serves `/metrics`, `/healthz` and `/readyz` on that address with no login. They show counts and health states, never a token, a user name or a show. Publish that port only to the network your scraper or uptime prober runs on, and do not put it behind a public proxy.

Leave it on a network that can reach the internet. On a Docker network created with `internal: true`, every plex.tv refresh fails while the app keeps working for the users it already knows, so a user you add or remove later is never picked up.

## Tokens

The admin's Plex token is never logged and never written to `/config`. The start-up log shows it only as `configured`, and the server address too, since an address can carry a token. A token copied into another setting by mistake is not printed either: the start-up log shows `PLEX_CA_CERT_PATH`, `KEY_PATH` and `METRICS_LISTEN_ADDR` only as `configured` or `unset`, and `IGNORE_LABELS` and `IGNORE_LIBRARIES` only as how many entries they hold. An unreadable `PLEX_CA_CERT_PATH` or an address the app cannot listen on stops the start with an error naming the setting and the reason, never the path or the address. Set `PLEX_TOKEN_FILE` to read it from a Docker secret rather than the environment.

The shared users' tokens are stored in `/config/tokens.json`, sealed with AES-256-GCM under the key file at `KEY_PATH`, so the app can restart while plex.tv is unreachable. The admin token is not used for the key. The key file is in `/config/keys/` by default, so protect the `/config` folder like any folder that holds credentials. A backup of `/config` opens the tokens, so encrypt it, as [The key file](configuration.md#the-key-file) explains with where to keep the key and how to back it up.

A plain `http://` Plex address to another machine sends the token unencrypted, and the app logs a warning at start when you use one. [Configuration](configuration.md#connecting-to-plex-over-https) shows how to use https with your own certificate.

## What the app checks

- Plex responses are read up to 10 MB, and full library listings up to 40 MB. WebSocket messages are read up to 1 MB.
- Plex item IDs must be numeric before they go into a request URL.
- https connections use TLS 1.2 or newer, and certificate checks are always on.
- `profiles.json`, `tokens.json` and `state.json` are each written to a temporary file and renamed, so a crash never leaves half of one.
- `/config`, the key file, its lock file and its folder must belong to the container user, or the start stops. When group or others can reach `/config`, the key file or its folder, the app logs a warning and goes on.

## Hardened compose settings

The image runs without root and needs no extra privileges, so it also runs with a read-only root filesystem and no Linux capabilities. Add these lines to the service in `compose.yaml`. [Hardening a compose file](https://github.com/cplieger/docs/blob/main/docs/hardening.md) explains each setting.

```yaml
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
```

With `read_only: true`, plex-language-sync writes to two places. What it learns goes to the `/config` mount. The health file goes to `/dev/shm`, which stays writable under a read-only root, so no tmpfs is needed. If `/dev/shm` cannot be written, as under `ipc: none`, the healthcheck passes and the startup log says so, while `/healthz` on the metrics listener still gives the true answer.

## What the image contains

The image holds one statically built Go program on the `gcr.io/distroless/static-debian13:nonroot` base, which has no shell and no package manager. It runs as the `nonroot` user, UID 65532, unless you set `user:`. The license text of every bundled component is under `/usr/share/licenses/`.

The Go toolchain that builds it and the base image are pinned by digest or version, and [Renovate](https://github.com/renovatebot/renovate) updates them and every Go module automatically.

Current scan results are on the repository's Security tab.
