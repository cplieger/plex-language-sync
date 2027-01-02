# Configuration

This page lists every setting of plex-language-sync and explains the ones that need more than a table row. It covers how subtitle languages are matched, how to leave shows out, how to connect to a Plex server with its own certificate, and what the app keeps in `/data`. Read it when the quick start works and you want to change how the app behaves.

## Where settings live

Every setting is an environment variable. With Compose it goes in the `environment:` list of `compose.yaml`. A line with a name alone, such as `- PLEX_URL`, takes its value from `.env`, so a variable added only to `.env` never reaches the app.

The app reads its settings once at start, so recreate the container after a change. With Compose that is `docker compose up -d`, and a plain restart keeps the old settings. The app has no settings file and no web page.

## Every setting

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
| `BACKUP_HOUR` | The hour of the nightly backup, `0` to `23`, or `off`. [Backups](#backups) says whose clock it follows | `2` |
| `BACKUP_KEEP` | How many nightly backups stay | `7` |
| `IGNORE_LABELS` | Comma-separated Plex labels that leave a show out. Setting it replaces the defaults | `PAL_IGNORE,PLS_IGNORE` |
| `IGNORE_LIBRARIES` | Comma-separated library names to leave out | _(unset)_ |
| `PLEX_CA_CERT_PATH` | Certificate authority file for an `https://` Plex address with a self-signed or private certificate | _(unset)_ |
| `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` | Proxy for requests to `http://` and `https://` addresses, and the hosts that skip it. [Sending through a proxy](#sending-through-a-proxy) | _(unset)_ |
| `LOG_LEVEL` | `debug`, `info`, `warn` or `error`. `debug` shows why each event was skipped | `info` |
| `METRICS_LISTEN_ADDR` | Address for Prometheus metrics at `/metrics`, a health check at `/healthz` and a readiness check at `/readyz`, such as `:9471`. Unset opens no port | _(unset)_ |
| `ALLOWED_HOSTS` | Comma-separated host names your scraper and health prober use in the URL, such as `plex-language-sync`. An IP address and `localhost` need no entry | _(unset)_ |
| `ADMIN_SOCKET` | Where the socket lies that the commands [`changes`](how-it-works.md#looking-up-what-the-app-changed) and [`scan`](how-it-works.md#the-daily-deep-scan) use to ask the running app. Its folder has to belong to the container user, with nobody else in it | `/run/plex-language-sync/admin.sock` |

The port for metrics answers a request that calls it by an IP address or `localhost`. A name in the URL, such as `plex-language-sync` in `http://plex-language-sync:9471/metrics`, has to be listed in `ALLOWED_HOSTS`, and any other name gets `403`. This keeps a web page in your browser from reading the port through a name of its own. It is no login, so keep the port on your own network. A port after a name needs no entry of its own.

## What a wrong value does

The app starts with the default when it does not understand `UPDATE_LEVEL`, `UPDATE_STRATEGY`, `SUBTITLE_MATCH_TIER`, `DEEP_SCAN_INTERVAL`, `TRIGGER_ON_PLAY`, `TRIGGER_ON_SCAN` or `LEARN_LANGUAGE_PROFILES`. The log has one warning for each, with the name of the setting in `key`, what it takes in `want` and what counts now in `default`. The line never shows the value you set, in case a secret ended up in the wrong setting. An unknown `LOG_LEVEL` counts as `info`, and an entry of `ALLOWED_HOSTS` that cannot match is left out, each with a warning.

A wrong `BACKUP_HOUR` or `BACKUP_KEEP` stops the start, because with the default the next night could delete a backup that you wanted to keep. With `BACKUP_HOUR=off` a wrong `BACKUP_KEEP` only logs the warning.

An address or a token the app cannot use and a `METRICS_LISTEN_ADDR` it cannot listen on stop the start too. [Connecting to Plex over https](#connecting-to-plex-over-https) and [Sending through a proxy](#sending-through-a-proxy) say which certificate and which proxy stop it.

- `DEEP_SCAN_INTERVAL` takes `off`, `disabled` or a zero duration such as `0s` to turn the deep scan off. With a negative duration the default counts.
- `LOG_LEVEL` ignores case, and takes `warning` for `warn` and an offset such as `info+2`.
- `PLEX_URL` and `PLEX_TOKEN` have no default. When one is missing or blank and its `_FILE` variable is unset, the start stops with an error that names it, whatever `LOG_LEVEL` says.
- A `PLEX_URL` that is not an `http://` or `https://` address with a host also stops the start. The error names `PLEX_URL` but not the address, and a `LOG_LEVEL` above `error` hides this one.
- Spaces or tabs around either value are removed, and the start logs a warning that names the setting. Remove them from `.env` or the file to clear it.

## Keeping the token and address in files

Set `PLEX_URL_FILE` and `PLEX_TOKEN_FILE` to the path of a file inside the container, instead of `PLEX_URL` and `PLEX_TOKEN`, to read each value from [a Docker secret](https://github.com/cplieger/docs/blob/main/docs/hardening.md#secrets-in-files). One trailing line ending is removed first and warns nothing. Any whitespace still around the value, such as a second line ending, is removed too, with the warning above. For the token, put only the token in a file outside any folder you keep in git, such as `/opt/appdata/secrets/plex_token.txt`, so it cannot be committed by mistake. Give that file to the container user, as for `/data`, and let no one else read it: `sudo chown 1000:1000 /opt/appdata/secrets/plex_token.txt && sudo chmod 600 /opt/appdata/secrets/plex_token.txt`. Then the service in `compose.yaml` looks like this:

```yaml
services:
  plex-language-sync:
    environment:
      - PLEX_URL
      - PLEX_TOKEN_FILE=/run/secrets/plex_token
    secrets:
      - plex_token

secrets:
  plex_token:
    file: /opt/appdata/secrets/plex_token.txt
```

A set `PLEX_TOKEN_FILE` wins over `PLEX_TOKEN`, and a set `PLEX_URL_FILE` over `PLEX_URL`. When the service passes both, even with the variable empty, the start logs the warning `envx.secret.key_ignored`, which names both and no value: remove the variable, such as `- PLEX_TOKEN`, from the service's `environment:` and from `.env`. A `PLEX_URL_FILE` or `PLEX_TOKEN_FILE` that is set but empty, names a file the container cannot read, or names a blank file stops the start, rather than falling back to `PLEX_URL` or `PLEX_TOKEN`. Fix the secret mount or its file, then run `docker compose up -d --force-recreate plex-language-sync`.

The app reads the file once at start, and Compose does not notice when only the file's contents change. After you change the token in the file, run `docker compose up -d --force-recreate plex-language-sync`.

To go back to a variable, replace its `_FILE` entry in the service, such as `- PLEX_TOKEN_FILE=/run/secrets/plex_token`, with the variable alone, such as `- PLEX_TOKEN`, put the value back in `.env`, remove both `secrets:` entries for that file, and run `docker compose up -d`.

## Leaving shows and libraries out

Add a label to a show in Plex to leave it out. By default the labels are `PAL_IGNORE` and `PLS_IGNORE`. `IGNORE_LABELS` takes a comma-separated list. Setting it replaces both defaults, so list them again if you still want them. `IGNORE_LIBRARIES` takes a comma-separated list of library names to leave out entirely. Both match the exact name, with upper and lower case counted. The start-up log shows how many entries each list holds, not the names.

A show you leave out is never changed, and plex-language-sync does not learn your language habits from it either. When the app cannot read a show's labels, it leaves the show alone and asks again: about every 10 seconds while you watch, and for a new episode after 10 seconds, then ever later for an hour, and in the next deep scan unless that is off.

## How far a subtitle match may reach

Media files disagree about how to name a language. One episode carries a subtitle Plex labels "Norwegian Bokmål" and reports as `nob`. The next carries one labelled "Norwegian" and reports as `nor`. Both name the same thing, but comparing the codes as text finds no match, so the second episode would be left alone.

plex-language-sync reads language codes with [`langtag`](https://github.com/cplieger/langtag), which brings the several published spellings of one language to one form and grades how close a candidate track is to the one you chose. `SUBTITLE_MATCH_TIER` sets how far a subtitle substitution may reach when no exact match exists. Its values, narrowest first, are `identical`, `same-language`, `other-region`, `other-script`, `intelligible` and `shared-literacy`, and each accepts what the values before it accept. [langtag's tier table](https://github.com/cplieger/langtag#tiers) says what each one accepts.

The default is `other-region`, which langtag defines as one language in two regional standards CLDR, the Unicode locale data, rates apart. It puts `pt-PT` subtitles on a `pt-BR` choice, and `es-ES` on an `es-419` one, when an episode has nothing closer. Set `same-language` to refuse those. Wherever both are present, on audio and subtitles alike, the closer track wins: a `pt-BR` choice takes a plain `pt` track over a `pt-PT` one, and an `es-419` choice takes `es-MX` over `es-ES`.

Audio has no setting and stops at `other-script`: audio tagged `zh-CN` still matches `zh-TW`, but Danish never plays for a Norwegian selection. Subtitles you can read past or turn off, while wrong audio is the thing you notice.

A subtitle matched past `other-region` is logged at INFO with how close the match was, so a surprising one can be traced. Closer subtitle matches, and audio matches at any tier, log `track language matched` at DEBUG. An INFO line looks like this:

```text
level=INFO msg="track language substituted" kind=subtitle from=nob to=nno match_tier=intelligible
```

## Connecting to Plex over https

Pick the case that matches your `PLEX_URL`:

| Your `PLEX_URL` looks like | What to do |
| --- | --- |
| `http://192.0.2.10:32400` | Nothing. The connection is not encrypted, so keep it on your local network. |
| `https://<hash>.plex.direct:32400`, Plex's own certificate | Nothing. Its certificate is trusted by default. |
| `https://192.0.2.10:32400` or `https://plex.local` with a self-signed or private certificate | Mount the PEM file of the certificate authority that signed it, and set `PLEX_CA_CERT_PATH` to its path inside the container. |

With `PLEX_CA_CERT_PATH` set, the app still checks the certificate, and trusts only that authority. A certificate it cannot verify stops the start with an error. A file the app cannot use stops the start with an error naming `PLEX_CA_CERT_PATH` and the reason, such as `PLEX_CA_CERT_PATH: cannot read the CA file: no such file or directory`, but not the path, so check the mount against the path you set. The path must be absolute, and the file a regular file of at most 1 MiB holding at least one PEM certificate. The start-up log shows this setting only as `configured` or `unset`.

Give the address alone: a user name and password, an `@`, a `?` or a `#` in it stops the start with an error. The app signs in with `PLEX_TOKEN` alone. Write an `@` in the path as `%40`.

A plain `http://` address to another machine works, but the app logs a warning at start, because your Plex token then crosses the network unencrypted.

## Sending through a proxy

Set `HTTPS_PROXY` to the proxy's address, such as `http://proxy.lan:3128`, to send the app's `https://` requests through it, and `HTTP_PROXY` for `http://` ones. They cover every request the app makes: Plex at `PLEX_URL`, its notification listener, and plex.tv for the users you shared the server with. `NO_PROXY` lists the hosts, domains such as `.lan`, or networks such as `192.0.2.0/24` that skip the proxy, comma-separated. `localhost` and loopback addresses never use a proxy. Each lowercase form, such as `https_proxy`, wins over its uppercase one. Unset, the app connects direct.

The app reads these once at start. A proxy needs a scheme, `http://` or `https://`, a host and an optional port, and no path, query or fragment, so `proxy.lan:3128` and `socks5://proxy.lan:1080` are refused. A user and password before the host, as in `http://user:password@proxy.lan:3128`, are sent to the proxy. A malformed `HTTP_PROXY` or `HTTPS_PROXY` stops the start with `invalid proxy setting`. The error names the variable whose value is refused and says `not a valid proxy setting`, but never the value, which can hold that password. When no single variable is at fault, it names every proxy variable you set. `NO_PROXY` is not checked: an entry the app cannot read is skipped, so requests to that host go through the proxy.

## What is kept in `/data`

| Name | Holds |
| --- | --- |
| `sqlite-live/` | The SQLite file `plex-language-sync.db`: each user's choice for a show or season, their language habits, the tracks the app last set on each episode, and what it changed in the last 90 days |
| `backups/` | The newest nightly backups of that file, unless you mount a folder at `/backups` |
| `.plex-language-sync-last-run` | When the last deep scan finished, so a restart keeps the daily schedule |

Mount a folder or a named volume at `/data`. What it is called on your machine is up to you. Without one the app does not start, because what it learns would be gone with the container at the next update. To try the app without keeping anything, mount a tmpfs there.

A choice is on the disk before the app goes on, so a stop, a crash or a power cut loses nothing it has recorded. What it learned belongs to the Plex server it was learned on. When `PLEX_URL` leads to another server, the app starts empty there, and finds everything again when you return to the first one.

`/data` has to be a folder on a local disk that the container user may write to. A folder on a network share (NFS or SMB) stops the start, because SQLite needs locks that such a share does not keep.

### Backups

Every night at 2:00 the app writes a backup into `backups/` and reads it back to check it. When nothing has changed, the new backup takes the place of the last one, so the 7 it keeps reach further back. `BACKUP_HOUR` sets another hour or `off`, and `BACKUP_KEEP` how many stay. The clock is UTC, unless `TZ` names your time zone, such as `TZ=Europe/Paris`.

To keep the backups on another disk or on a share, mount a folder at `/backups`, such as `- "/mnt/nas/backups:/backups"`. The app writes them there from the next start on, and other apps can use the same folder. A second plex-language-sync needs one of its own. Backups it has made before stay in `/data/backups`.

Let your backup program save `backups/` and leave out `sqlite-live/`, because a copy of a running app's file does not open.

To take a backup back:

1. Stop the container and list the backups:

   ```sh
   docker compose stop plex-language-sync
   docker compose run --rm plex-language-sync store backups
   ```

2. Restore one by its name from the list. When the list says to add a `--from=`, add that too:

   ```sh
   docker compose run --rm plex-language-sync store restore NAME
   ```

3. When it answers `Taken back`, start the container with `docker compose up -d`.

What a restore replaces stays for 30 days, and `store back` returns to it. A backup from another server goes into `backups/` first, owned by the container user.

### When the file does not open

A file that does not open stops the start with `store.open.refused`, and the app leaves it as it is. The line names the reason in `error` and what to do in `fix`. To see what is wrong, stop the container and let this command read the file:

```sh
docker compose stop plex-language-sync
docker compose run --rm plex-language-sync store check
```

When it says that the file is damaged, take a backup back with the steps under [Backups](#backups), and add one option to the restore:

```sh
docker compose run --rm plex-language-sync store restore NAME --without-today=plex-language-sync
```

The option confirms that what only the damaged file has, such as today's choices, does not come along. When no backup can be used, begin with an empty file instead. The app then learns the languages again:

```sh
docker compose run --rm plex-language-sync store reset plex-language-sync
```

Run `docker compose up -d` once one of the two has worked. The damaged file stays for 30 days. Should you want it again, `store back`, run in the same way with the container stopped, brings it back as it was, still damaged. `store help` lists every command.

The shared users' Plex tokens are kept in memory only and fetched from plex.tv at each start.
