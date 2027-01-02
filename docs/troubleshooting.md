# Troubleshooting

This page lists what plex-language-sync says in its log when something needs you, and what to do. Read it when the container restarts, a scrape is refused or a user's shows are not followed. `docker logs plex-language-sync` shows the log.

## The container restarts in a loop

A fault that only you can repair stops the app at start, so the restart policy starts it again and again. The ERROR lines of the last start name it. Settings can have several lines, one for each to repair.

- `a setting has a value the app does not understand`. This is about the nightly backup. The `key` field names `BACKUP_HOUR` or `BACKUP_KEEP`, and `want` says what it takes. Repair it, then run `docker compose up -d`.
- `required environment variable is missing or unreadable`. The `error` field names the setting, says what is wrong and ends with the fix, such as `point PLEX_TOKEN_FILE at a readable regular file`. When `.env` sets a variable the error calls missing, list it under the service's `environment:` in `compose.yaml` too. Then run `docker compose up -d`, or `docker compose up -d --force-recreate plex-language-sync` after changing only a secret file.
- `cannot establish initial plex connection`. Plex refused the token, refused the request as too many (status 429) or answered with a server error that repeats, such as 501. It can also mean that the address redirects or leads to another server, or that an `https://` connection failed. Check `.env`. For a certificate of your own, set `PLEX_CA_CERT_PATH`, as [Connecting to Plex over https](configuration.md#connecting-to-plex-over-https) says.
- `store.open.refused`. The app cannot use what it keeps in `/data`. The `error` field says why, and `fix` says what to do. `the data folder is not mounted` in `error` means that `compose.yaml` has no line for `/data` under `volumes:`, or an unnamed volume there. The usual cause of any other error is a folder of another user. Give it to the container user with `sudo chown -R 1000:1000 /opt/appdata/plex-language-sync`, with your `PUID` and `PGID` if you set them. [What is kept in `/data`](configuration.md#what-is-kept-in-data) covers a folder on a network share, a damaged file and how to take a backup back.
- `cannot start the ops listener`. When the error says `cannot listen on METRICS_LISTEN_ADDR`, set it to a free port, such as `:9471`.
- `invalid proxy setting`. The error names the variable whose value is refused and what is wrong, such as a missing `http://`, but not the value. When no single variable is at fault, it names every proxy variable you set. Write the proxy as `http://host:port` or `https://host:port`, with no path.
- `the disk failed at the end of a save, starting again`. The disk did not confirm a save, so the app starts again and reads what is really there. When the line comes back, check the disk that holds `/data`.

## The container runs, but something is missing

- `a setting has a value the app does not understand, using its default`. The `key` field names the setting, `want` says what it takes, and `default` says what counts until you repair it. Then run `docker compose up -d`.
- `plex still unreachable; retrying`. Use Plex's network address, not `localhost`, and check that Plex is running. The container stays healthy meanwhile.
- `failed to refresh shared user tokens`. The container cannot reach plex.tv, so a user you shared the server with is not followed. Give it a network with internet access. The app keeps asking, after 5 seconds at first and up to 5 minutes later, and meanwhile follows the server's owner and the users it already knows.
- `cache save failed`. A choice could not be saved, for example on a full disk. The `error` field says why. The app goes on, and saves the next choice when it can.
- `condition.state.began` with `code=store_gone`. The folder in `/data` was deleted, or is no longer there, while the app ran. The app goes on with what it knew and keeps no new choice. Bring the disk or the folder back, then restart the container.
- `cache read failed`. The app cannot read what it learned, so it follows no choice until it can. The `error` field says why. Check the disk that holds `/data`, then stop the container and run `docker compose run --rm plex-language-sync store check`.
- `sqlitestore.log.set_aside` at start. The log of a database lay beside the app's file although that file was closed in order, for example because you put an older copy in the place of a lost file. The log can hold the newest choices of the lost file, and it fits only that one. The app does not use it and keeps it for 30 days, in the folder that the field `in` names, beside its file in `/data`.
- `backup.failed`. The nightly backup could not be made, for example on a full disk. The `error` field says why. The app goes on and tries again every 15 minutes.
- A show has other tracks than somebody expects. `docker exec plex-language-sync /plex-language-sync changes` lists what the app changed, for whom and why, as [Looking up what the app changed](how-it-works.md#looking-up-what-the-app-changed) shows.
- `admin.socket.unusable`. The commands `changes` and `scan` do not work, and the app itself goes on. Usually the container runs as another user than the image's own and has no folder for the socket. Add the `tmpfs:` lines of the example in the [README](../README.md#quick-start), then run `docker compose up -d`.
- A show did not follow your choice. [How plex-language-sync works](how-it-works.md) says which episodes a choice covers. `LOG_LEVEL=debug` logs why each event was skipped.

## A scrape or a health probe is refused

- The answer is `403` with `host_not_allowed`, and the log shows `httpserver.host.refused` with the `host` that was asked for. Add that name to `ALLOWED_HOSTS`.
- The log shows `httpserver.ops_hosts.dropped` with `positions`. Those entries of `ALLOWED_HOSTS`, counted from 1, are not a bare name or IP address with an optional port. Write each without a scheme, path, prefix or wildcard, such as `plex-language-sync` for `http://plex-language-sync:9471`.

## Others can read what the app knows

`sqlitestore.folder.reach_wide` at start means that someone besides the container user can reach the app's folder, usually through an access list that `/data` passes on. The app goes on, since who may read its data is your call. The folder holds your users' viewing habits, so keep others out of `/data` unless you mean to share it.
