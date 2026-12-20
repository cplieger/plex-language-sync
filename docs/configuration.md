# Configuration

This page explains the settings of plex-language-sync in more depth than the README table. It covers how subtitle languages are matched, how to leave shows out, how to connect to a Plex server with its own certificate, and what the app keeps in `/config`, the key file included. Read it when the quick start works and you want to change how it behaves.

## Where settings live

Every setting is an environment variable. With Compose it goes in the `environment:` list of `compose.yaml`, and a line with a name alone, such as `- PLEX_URL`, takes its value from `.env`, so a variable added only to `.env` never reaches the app. The app reads its settings once at start, so recreate the container after a change (with Compose, `docker compose up -d`; a plain restart keeps the old settings). There is no settings file and no web page. The [README's configuration reference](../README.md#configuration-reference) lists every variable with its default.

A misspelled value for `UPDATE_LEVEL`, `UPDATE_STRATEGY`, `SUBTITLE_MATCH_TIER`, `DEEP_SCAN_INTERVAL`, `LOG_LEVEL`, `TRIGGER_ON_PLAY`, `TRIGGER_ON_SCAN` or `LEARN_LANGUAGE_PROFILES` logs a warning and falls back to the default, so the app still starts. The warning names the setting and the values it accepts, or for `DEEP_SCAN_INTERVAL` the default it uses instead, never the value you set, in case a secret ended up in the wrong setting. A negative `DEEP_SCAN_INTERVAL` is treated the same way. Set `DEEP_SCAN_INTERVAL` to `off`, `disabled` or a zero duration such as `0` or `0s` to turn the deep scan off. `LOG_LEVEL` ignores case, accepts `warning` for `warn`, and accepts an offset such as `info+2`. With its `_FILE` variable unset, a missing or blank `PLEX_URL` or `PLEX_TOKEN` stops the start with an error that names the variable, whatever `LOG_LEVEL` says. Whitespace around either value, such as spaces or tabs, is removed, and the start then logs a warning that names the setting, never the value: remove that whitespace from `.env` or the file to clear it. A `PLEX_URL` that is not an `http://` or `https://` address with a host also stops the start, with an error that names `PLEX_URL` but not the address. That error is logged after `LOG_LEVEL` applies, so a level above `error` hides it and the container only exits.

## Keeping the token and address in files

Set `PLEX_URL_FILE` and `PLEX_TOKEN_FILE` to the path of a file inside the container, instead of `PLEX_URL` and `PLEX_TOKEN`, to read each value from [a Docker secret](https://github.com/cplieger/docs/blob/main/docs/hardening.md#secrets-in-files). One trailing line ending is removed first and warns nothing. Any whitespace still around the value, such as a second line ending, is removed too, with the warning above. For the token, put only the token in a file outside any folder you keep in git, such as `/opt/appdata/secrets/plex_token.txt`, so it cannot be committed by mistake. Give that file to the container user, as for `/config`, and let no one else read it: `sudo chown 1000:1000 /opt/appdata/secrets/plex_token.txt && sudo chmod 600 /opt/appdata/secrets/plex_token.txt`. Then the service in `compose.yaml` looks like this:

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

A show you leave out is never changed, and plex-language-sync does not learn your language habits from it either.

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

A plain `http://` address to another machine works, but the app logs a warning at start, because your Plex token then crosses the network unencrypted.

## Sending through a proxy

Set `HTTPS_PROXY` to the proxy's address, such as `http://proxy.lan:3128`, to send the app's `https://` requests through it, and `HTTP_PROXY` for `http://` ones. They cover every request the app makes: Plex at `PLEX_URL`, its notification listener, and plex.tv for the users you shared the server with. `NO_PROXY` lists the hosts, domains such as `.lan`, or networks such as `192.0.2.0/24` that skip the proxy, comma-separated. `localhost` and loopback addresses never use a proxy. Each lowercase form, such as `https_proxy`, wins over its uppercase one. Unset, the app connects direct.

The app reads these once at start. A proxy needs a scheme, `http://` or `https://`, a host and an optional port, and no path, query or fragment, so `proxy.lan:3128` and `socks5://proxy.lan:1080` are refused. A user and password before the host, as in `http://user:password@proxy.lan:3128`, are sent to the proxy. A malformed `HTTP_PROXY` or `HTTPS_PROXY` stops the start with `invalid proxy setting`. The error names the variable whose value is refused and says `not a valid proxy setting`, but never the value, which can hold that password. When no single variable is at fault, it names every proxy variable you set. `NO_PROXY` is not checked: an entry the app cannot read is skipped, so requests to that host go through the proxy.

## What is kept in `/config`

| File | Holds |
| --- | --- |
| `profiles.json` | The language habits learned per user, and each user's choice per show or season. This is the state you would lose. |
| `tokens.json` | The shared users' Plex tokens, sealed with the key file, so a restart works while plex.tv is unreachable |
| `keys/key` and `keys/key.lock` | The key file at the default `KEY_PATH`, and the lock file that lets one process hold it. [The key file](#the-key-file) |
| `state.json` | Recently handled events, so one event is not handled twice, and the tracks the app last set for each user. If it is lost, the app rebuilds it as it sets tracks again, and the next pass may set your choice again on an episode you changed on its page. |
| `.plex-language-sync-last-run` | When the last deep scan finished, so a restart keeps the daily schedule |

`profiles.json`, `tokens.json` and `state.json` are each written to a temporary file first and then renamed, so a crash never leaves half of one. The app asks for 0600 on each of them and keeps the access entries the folder passes on. `/config` must be an existing folder that belongs to the container user. A missing mount, a link, a file or another user's folder stops the start with `cache directory cannot be used`, and so does a folder the container user cannot write to.

Each cache file in it must load: a regular file of the container user, not a link, at most 50 MiB, and holding what its name says. One that does not stops the start with `cache.file.refused`, and the app leaves the file as it is. The line names the file in `file`, the reason in `error` and what to do in `fix`. A damaged file comes from a disk fault or a restore of the wrong file. Restore a damaged `profiles.json`, which holds what the app learned, from a backup, or move it out of `/config` to learn again. Delete a damaged `tokens.json` or `state.json`: the app fetches the tokens again from plex.tv and rebuilds the rest. Move a damaged `cache.json` out of `/config`, or restore it from a backup. After a restore made as another user, give the files to the container user with `chown -R`, using its user and group ids. Move a named link or folder aside and restore the regular file in its place.

At start the app checks the folder, writes one test file there, then reads each cache file. For each that someone besides the container user can reach, or whose reach it could not tell, it logs a `cache.path.reach_wide` warning and goes on. It looks at start only, so a change to an access list shows at the next start.

A single `cache.json` from an older layout is split into these files on the first start. A split file that is missing takes its contents from a `cache.json` that loads. The app removes `cache.json` once it knows the split files are on disk. Until then it keeps it, logs `cache.legacy.kept` with the `reason`, and tries again at the next start.

Stop the container before you restore or edit a cache file. The app reads them only at start, and while it runs, each save replaces `profiles.json`, `tokens.json` and `state.json`.

## The key file

The shared users' tokens in `tokens.json` are sealed with a key kept in a file of its own, at `KEY_PATH`. The default is `/config/keys/key`, in the `/config` mount. To keep it elsewhere, mount a folder and set `KEY_PATH` to a file inside it, as an absolute path. A relative path stops the start with `invalid KEY_PATH`. The start-up log shows this setting only as `configured` or `unset`.

On the first start the app creates the key file, asking for 0600, and its folder, asking for 0700, when the folder is missing. It logs `keys.create.done` when it has. The folder must belong to the container user, and the app must be able to write in it at every start. Keep nothing else in that folder, and keep group and others out of it and the key file. When someone besides the container user can reach the folder or the key file, the app logs a warning naming who, or saying it could not tell, as when the filesystem did not store the mode the app asked for or its access list cannot be read (`sealed.file.reachable` as it opens the key file, a `filesafe:` line as it creates the folder or the file), and goes on. Only the failures below stop the start. The lock file is not checked for its mode.

Back up the key file with the rest of `/config`. A token in `tokens.json` opens only with the key file that sealed it, so restore the two together, with the container stopped. Such a backup holds the key beside the tokens, so anyone who can read it can open them: encrypt the backup, as you would any copy of credentials.

Tokens saved by a release from before the key file cannot be opened. On the first start after the upgrade the app drops them, logs one `cache.tokens.dropped` line with how many it dropped, and fetches them again from plex.tv. Until that fetch succeeds, a shared user's tracks are not set.

These log lines stop the start, and the container restarts in a loop until you fix the cause:

- `keys.open.missing`: `tokens.json` holds sealed tokens, but no key file is at `KEY_PATH`, so the app makes no new key. Restore the key file from your backup of `/config`, or delete `tokens.json` so the app fetches the tokens again from plex.tv.
- `keys.open.failed` or `keys.create.failed` with an `error` that contains `sealed: key file not private`. The file the error names, the key file, its lock file or its folder, belongs to another user, is a symlink, or is not a regular file or a folder. Keep the key file a regular file in a real folder, give the folder and its files to the container user, and set the folder to 0700 and its files to 0600: `sudo chown -R 1000:1000 /opt/appdata/plex-language-sync/keys && sudo chmod 0700 /opt/appdata/plex-language-sync/keys && sudo chmod 0600 /opt/appdata/plex-language-sync/keys/*`. If `.env` sets `PUID` and `PGID`, use those numbers.
- `keys.open.failed` or `keys.create.failed` with an `error` that ends in `permission denied`. The container user cannot reach or open a file the error names. It must be able to enter every folder above the key folder, and to read and write the folder, the key file and its lock file. Set the owner and modes with the commands above, and let that user enter every folder above it.
- `keys.open.failed` or `keys.create.failed` with an `error` that ends in `read-only file system`. The folder sits on a read-only mount. Mount it writable: the app writes in it at every start.
- `keys.open.failed` or `keys.create.failed` with an `error` that contains `sealed: key file in use`. Another process holds the same key file, such as a second container with the same `KEY_PATH`. Stop it. A container that is stopping still holds the key file, and the new one waits for it within the 10 seconds it gives the key file at the start.
- `keys.open.failed` or `keys.create.failed` with another `error`. The error names the file it concerns and, where it has one, the reason, never the path, and `setting` names `KEY_PATH`. An `error` that contains `sealed: not a key file this release reads`, for example, means a damaged or cut-short key file, or a format this release does not read. It names the line it refused and, for a version line it does not read, the version. Restore the matching backup, or run a release that reads that format.
- `invalid KEY_PATH`. Set `KEY_PATH` to an absolute path, starting with `/`, or remove it to use the default. The path may not be one of the files the app keeps in `/config` or lie under one: `cache.json`, `profiles.json`, `tokens.json`, `state.json` and `.plex-language-sync-last-run`, so `/config/state.json` and `/config/state.json/key` are refused.

## Stopping the container

On stop, plex-language-sync gives its background work up to 10 seconds to finish, then saves the files above and exits. Docker's default stop timeout is also 10 seconds, which leaves no time for the save, so the shipped `compose.yaml` sets `stop_grace_period: 20s`. On Unraid, set the Docker stop time-out to 20 seconds or more. If a save is cut short, the learned habits and recorded choices come back as you watch.
