# Deployment

Follow the [quick start](../README.md#quick-start) to run Shelf beside Navidrome. You can also [build a standalone binary](#running-the-standalone-binary).

## Images and packages

| Image | Platforms | Process user |
| --- | --- | --- |
| `ghcr.io/tikhonp/shelf` | `linux/amd64`, `linux/arm64` | `10001:10001` |
| `ghcr.io/tikhonp/shelf-wrapper` | `linux/amd64` | `root`, privileged |

Only Apple Music downloads need the wrapper. Use the same version tag for both images because they share a control API.

The [release workflow](../.github/workflows/ci.yaml) publishes images tagged with the branch name and commit hash on pushes to `main`. A version tag such as `v1.3.0` publishes that tag and creates a [GitHub release](https://github.com/tikhonp/shelf/releases). The highest stable release in each series sets its minor and major tags. The highest stable release overall sets `:latest`.

### Running the standalone binary

Releases include container images. To build the binary yourself, run these commands at the repository root.

```sh
npm --prefix web ci
npm --prefix web run build
CGO_ENABLED=0 go build ./cmd/shelf
```

Set `SHELF_DATA_DIR` and `SHELF_MUSIC_DIR` to writable directories and run `./shelf serve`.

Install `ffmpeg` on `PATH` for ReplayGain, browser transcoding, and cover checks. Install `fpcalc` from Chromaprint if you configure `SHELF_ACOUSTID_KEY`. For Apple Music downloads, `amdl` must also be on `PATH`.

## Docker Compose

Use [compose.example.yaml](../compose.example.yaml) in a separate directory. Keep the repository's development stack separate. Set options in the service's `environment` block. Compose reads values such as `${SHELF_NAVIDROME_USER:-}` from the shell or the `.env` file beside `compose.yaml`. Adding a variable to `.env` alone does not pass it to the container.

- Mount persistent storage at `/data` for `shelf.db`, daily backups and cover history. Create the directory with [the container user's IDs](#music-folder-permissions) before starting Docker.
- Mount the Navidrome music folder read-write at `/music`. Navidrome can keep its read-only mount.
- Put Shelf and Navidrome on a shared network or set `SHELF_NAVIDROME_URL` to an address the container can reach. Use a Navidrome admin account for tag settings and scans. An empty URL disables the connection.
- Set `SHELF_TIMEZONE` to an IANA time zone for displayed dates, `shelf.txt` and daily backups. The default is `UTC`.

The example uses a read-only container filesystem with writable `/tmp`, drops all capabilities and disables new privileges. It runs `shelf healthcheck` and allows 30 seconds for shutdown.

## Reverse proxy

Use a reverse proxy such as nginx, Caddy or Traefik to terminate TLS.

- Forward to `shelf:8080` (or `127.0.0.1:8080`).
- Disable response buffering and raise the read timeout for Server-Sent Events (`/api/events` and `/api/downloads/{id}/log`) and `/api/library/uploads/{id}/finish`, which extracts ZIP archives and checks audio files before publishing. In nginx, set `proxy_buffering off;` and `proxy_read_timeout 1h;`.
- Keep the `Content-Security-Policy` header that Shelf sends.
- Raise the proxy's request body limit to at least 32 MiB if you upload large cover art. Album uploads send 8 MiB chunks and fall back to 1 MiB on HTTP 413, so they work under the same limit.
- Forward client addresses (`X-Forwarded-For` or `X-Real-IP`). By default Shelf reads `X-Forwarded-For` from loopback, link-local, or private peers (`SHELF_IP_HEADER=x-forwarded-for`). Set `SHELF_IP_HEADER=x-real-ip` to use `X-Real-IP` instead, or `none` to always log the TCP peer.
- Set `SHELF_PUBLIC_URL` to the public HTTPS origin, such as `https://shelf.example.com`.

## Music folder permissions

Shelf runs as `10001:10001` with umask `022` by default. It creates folders with mode `0755` and files with mode `0644`. Set `user: "<uid>:<gid>"` in Compose if your existing library uses different IDs. Give that user write access to the data folder too.

Shelf preserves the owner and mode of existing files. It marks files locked if another user owns them or it cannot keep their group. Check `GET /api/library/index` for the locked file count and folder write access.

- Album uploads and new playlists require a filesystem that supports exclusive renames. Shelf refuses to replace an existing destination.
- Shelf removes its own temporary files and abandoned upload folders that carry its marker and belong to its user.
- Replacing or deleting a cover saves the old artwork under `/data/library/covers` for undo.
- Confirming **Delete** removes the entire release folder if Shelf owns every entry and the [deletion checks](tags.md#deleting) pass. A retry or repeat download can also [replace an earlier release folder](data-model.md#replacing-a-release-folder).

To check ownership and read permissions for the default user, set `M` to your music folder.

```sh
M=/path/to/music
find "$M" \( ! -uid 10001 -o ! -gid 10001 -o -type d ! -perm -0555 -o -type f ! -perm -0444 \) -print | head
```

Changing ownership recursively can prevent your desktop tag editor from writing files. Check the current owner before changing anything.

Run these commands only if you intend to give `10001:10001` ownership of the entire library and allow all local users to read it.

```sh
sudo chown -R 10001:10001 "$M"
sudo chmod -R u+rwX,go+rX "$M"
```

After restarting Shelf, `GET /api/library/index` should report `locked: 0` and every folder writable.

## Backups

At 03:30 in `SHELF_TIMEZONE`, Shelf uses `VACUUM INTO` to write a consistent SQLite copy. It syncs the temporary file and renames it to `/data/backups/shelf-YYYY-MM-DD.db`. Shelf keeps the newest 14 copies.

Restore the database from one of these copies. Copying a live database file can miss changes in the write-ahead log. Treat backups as secrets because they contain account and session records.

Back up the music folder, including `.nsp` files, and `/data/library/covers` separately. The database backup contains neither audio nor the images needed for undo.

## Optional account authentication

The binary defaults to `SHELF_AUTH_PROVIDER=none`. The [production example](../compose.example.yaml) enables Shelf accounts and disables first-account setup in the browser.

1. Set `SHELF_AUTH_PROVIDER=simple` and `SHELF_PUBLIC_URL` to your HTTPS origin. Keep `SHELF_AUTH_SETUP_UI=false` on a public site. Otherwise the first visitor can claim a fresh installation.
2. Start Shelf to apply migrations. Run `docker exec -it shelf shelf manage users add Alice` with your chosen username.
3. Sign in through the public URL. You can add a passkey on Status.
4. Verify that signed-out requests for albums, audio, covers, logs and `/api/events` return `401` before removing any proxy authentication.

The [account commands](auth.md#account-commands) let you reset passwords and passkeys even when the server is stopped. Both resets end existing sessions. Switching back to `none` clears sessions and opens access, so restore proxy authentication first.

## Optional downloads

Tag editing, uploads and smart playlists work without downloads. Library still uses valid `SHELF_QOBUZ_DIR` and `SHELF_APPLE_DIR` settings to identify existing albums.

Set `SHELF_DOWNLOADS_ENABLED=true` in the Shelf service and configure the sources you use.

- [Qobuz](sources/qobuz.md) needs `SHELF_QOBUZ_TOKEN` and a filesystem that supports hard links under `SHELF_QOBUZ_DIR`.
- For [Apple Music](sources/apple-music.md), mount the base `amdl` configuration read-only at `/config/amdl.yaml` or set `SHELF_AMDL_CONFIG`. Enable `shelf-wrapper` in Compose. Generate a shared secret with `openssl rand -base64 32` and set `SHELF_WRAPPER_TOKEN` on both services. Sign in on Status.
- For the [Telegram bot](telegram.md), set `SHELF_TELEGRAM_TOKEN` and list the allowed numeric IDs in `SHELF_TELEGRAM_USERS`, separated by commas.

To import old Qobuz history, mount the folder containing `qobuz_dl.db` read-only at `/import`. Run `docker exec shelf shelf manage import-qobuz-db /import/qobuz_dl.db`. Repeating the import skips existing entries. Remove the mount when done.

## Optional agent API

External agent support is off unless `SHELF_AGENT_ENABLED=true`. See [agents.md](agents.md) for scoped tokens, permissions, shared memory, and the Inbox review flow.

Enable it only with `SHELF_AUTH_PROVIDER=simple` or behind reverse-proxy authentication. With Shelf accounts enabled, Shelf validates scoped bearer tokens under `/api/agent/v1/` and sessions on account routes. If you use proxy basic auth instead, exempt only `/api/agent/` and validate the raw request URI in addition to the normalized path. Never give an agent a gateway password.

## Smart playlists

Shelf reads [smart playlists](smart-playlists.md) from `/music/playlists` by default. To change it, set `SHELF_PLAYLIST_DIR` to one folder name under `SHELF_MUSIC_DIR`. Keep it separate from upload and source folders. A conflict with the default disables playlist access and logs a warning. A conflict with an explicit setting stops startup.

1. Give Shelf write access and Navidrome read access. Shelf creates the folder on first save. Existing `.nsp` files must belong to the Shelf user and have a group it can keep. The filesystem must support exclusive renames.
2. In Navidrome, enable `AutoImportPlaylists` and include the folder in `PlaylistsPath`. If a scan misses a file, check the music mount, ignore rules and the playlist's Auto-import switch.
3. Back up the files with your music. Navidrome stores the owner and listening history separately.

Avoid symlinks, hard links and simultaneous writers. Shelf checks for changes before replacing a file, but another program can still write during the final rename.
