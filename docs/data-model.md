# Data model

Shelf uses one SQLite database at `/data/shelf.db` with WAL mode and foreign keys enabled. Each module has its own goose version table, `<module>_goose_db_version`. Tables use STRICT mode. Shelf stores times as UTC text in the form `2006-01-02T15:04:05.000Z`.

[Smart playlists](smart-playlists.md) live in `.nsp` files in the music folder. Database backups exclude them. Navidrome stores playlist membership and listening history.

## Platform

The [platform migrations](../internal/platform/migrations) define the job tables.

| Table | Contents |
| --- | --- |
| `jobs` | Queue, type, resource and coalescing keys, state, JSON payload, attempts, lease, timestamps, error and log counters. |
| `job_steps` | Named steps and their states. |
| `job_log_lines` | The first and last 5,000 lines of each job log. The row ID identifies the event in the log stream. |
| `schedules` | Schedule state for `platform.backup` at 03:30, `platform.retention` at 05:00 and `library.retention` at 05:15. |

Jobs can be `queued`, `running`, `succeeded`, `failed`, `cancelled` or `interrupted`. Retention removes failed jobs after 90 days and other finished jobs after 30 days. It also removes their steps and logs. Download records remain.

## Downloads module

The [downloads migrations](../internal/modules/downloads/migrations) define four tables. All folder paths are relative to `SHELF_MUSIC_DIR`.

| Table | Contents |
| --- | --- |
| `downloads` | One request, its latest job ID, parent download, source, item, format, status, counts, author and timestamps. |
| `download_tracks` | One track per download and position, with its status, file, quality and error. |
| `downloaded_items` | The record Shelf checks for duplicates, keyed by source, kind and item ID. |
| `download_folders` | Each release folder a download wrote to, keyed by download ID and folder. |

### Status and retries

- A download's `status` moves from `queued` to `running` to one of `done`, `partial`, `failed` or `canceled`. `skipped` is set at creation and never changes. Retry moves `failed`, `partial` and `canceled` back to `queued`, clears `error`, the counts, the times and `notified`, and points `job_id` at a new job.
- `partial` means some tracks failed or are unavailable on the source (such as unreleased tracks on an upcoming album). When no track failed and only unavailable tracks remain (`tracks_unavailable > 0`, `tracks_failed = 0`, no error), the UI and Telegram bot label it `Incomplete` instead of `Done with errors`. The release folder stays where the source left it; for Qobuz that is an `[INCOMPLETE]` folder.
- `error` says why a download failed. A running download with an error has failed in `resolve` or `fetch` and will end at `finish`. An artist or label without albums ends `failed` if `resolve` recorded an error, and otherwise ends `done` with "nothing to download" there.
- `finish` marks a track that never ended, because the source stopped or skipped it, `failed` with "not downloaded".
- A track a cancel or a shutdown cut off goes back to `pending`, even when the source ends it as failed or never reports it, as a killed amdl does. So `tracks_failed` of a `canceled` download counts only tracks that failed before the cancel.
- An artist or label download has children and no tracks. Its counts are the sums of its children's counts. Children share their parent's origin, format and force flag, with an empty `origin_ref`.
- `downloaded_items` gets a row when an album, playlist or track download ends `done`, and one for each track of a Qobuz playlist, without a `download_id`. A `partial` download writes no row, so asking for it again fetches the missing tracks; the sources skip files that are already complete. `skipped` downloads read the table and never write it.

### Replacing a release folder

A retry can change the release folder when the title or quality changes. Shelf keeps earlier paths in `download_folders`. A failed retry that writes no files keeps `downloads.folder`.

The `finish` step can remove an earlier folder for the same source, kind and item ID only if all these checks pass.

- The new download ended `done` or `partial` with no failed tracks. Each new track is a nonempty regular file in the new folder with no symlink in its path.
- The new download covers every track listed in the old folder's `shelf.txt`. Shelf keeps completed folders in other requested formats.
- The old folder belongs to one release according to both the database and `shelf.txt`. Shelf can write to the folder and owns every entry. A source root never qualifies for removal.
- The old folder contains no nested `shelf.txt`, unlisted or misplaced audio, symlinks or hard links to the new files.

Shelf records the pending removal in the job payload before deleting files. After a restart it can finish the removal and queue `downloads.purge` to clear missing tracks in Navidrome.

### History and messages

- A delete in the library removes the rows of its folder and the folders under it from `downloaded_items` and `download_folders`, so asking for one of them downloads it again.
- `shelf manage import-qobuz-db` writes rows with `imported = 1`, no `download_id`, and the title and artist the old bot's database knew. See [sources/qobuz.md](sources/qobuz.md).
- `origin_ref` holds what the bot needs to edit its status message. `status_is_text` marks a status message sent as text, without a cover, whose edits change the text and not a caption. The bot sends the message before it queues, so a download from Telegram has its message from the start. It never holds tokens.

## Library module

See the [library migrations](../internal/modules/library/migrations) for the columns, constraints and indexes.

### Index

A walk rebuilds `library_files` and `library_albums` from the music folder. File paths are relative to that folder. Each album stores its source, release types, genres and a cover version for browser caching.

- `facts` holds what the list and the checks need: the Navidrome album ID, the album and artists as Navidrome shows them, track and disc, the year shown and the original year, the compilation flag, the MusicBrainz album ID, whether a picture is embedded, the quality and length, the track's genres as Navidrome splits them, the values of the fields an album should share, and the file's own issues. [tags.md](tags.md) has the checks.
- A file is read again when its size or mtime changes, or when `rules` or `version` differ from the running ones. A file that can't be read keeps its `error` and no `album_id`.
- `first_seen` is the file's mtime when the index first saw it. A later read keeps it, so "date added" doesn't move with a retag.
- An album is one `(folder, nd_id)` pair. Each walk writes every album it found and deletes the rest, and an unchanged pair keeps its row ID. A walk that finds the same albums as the last one writes nothing.
- `kinds` lists the issue kinds between commas, so the filter matches `,kind,`. `search` is the title, artist, and folder, Unicode case-folded with typographic quotes and dashes made plain. Queries fold stored values through `shelf_fold` and match up to 20 whitespace-separated terms literally.
- `library_state` stores the last Navidrome tag settings under `navidrome_config` and the highest removed top-level change ID under `history_trimmed_through`.

### Changes and history

`library_changes` records saves, undos, redos, uploads and deletions. A walk cannot rebuild this history. [The upload migration](../internal/modules/library/migrations/00014_uploads.sql) defines the current table. [The change journal](../internal/modules/library/migrations/00002_changes.sql) records the affected files in `library_change_files`.

- An upload records the folder, file counts, total size, archive name and any cover promotion. Uploads and deletions have no undo.
- A delete is a change with no files. Its `request` holds `{"files", "bytes", "albums", "forgot", "navidrome", "navidrome_tracks"}`, which the job updates as it runs.
- A change moves from `queued` to `writing` when its journal begins, then to `done`, `partial` or `failed` by how many of its files were replaced. A graceful stop before any file is renamed resets `writing` back to `queued` and removes its `library_change_files` rows so the interrupted job resumes on restart. A change the checks stopped goes from `queued` to `failed` and has no files.
- `request` holds the edits with each file's path and revision, because a job's payload stops at 64 KiB. The job's payload names only the change.
- A file row holds the full tag map before and after, so an undo can restore any key. Before the write, `after` holds the requested values. After the write, it holds the values Shelf read back.
- An `audio` row holds its front cover's hash and description before and after. The hashes are equal when the change left the cover alone. An undo that puts a removed cover back gives it its description. A `cover` row is a folder's cover file, with `{}` for its tags. The images live in `/data/library/covers` under their hashes.
- History has no foreign key to the index, which a walk rebuilds. Paths are relative to the music folder, as in the index.
- An undo or redo has its save as `target` and lists the keys it left alone in `conflicts`. When it replaces any file, it sets its save's `undone`, to 1 for an undo and 0 for a redo.

### Retention

At 05:15, `library.retention` keeps the newest 1,000 saves, uploads and deletions. Deleting a change also deletes its undo, redo and file rows. **Clear history** removes completed changes. Both operations preserve saves with pending undo or redo work.

Shelf keeps changes with an `origin` for ten minutes after the last write, undo or redo. When agents are enabled, the agents module reads finished changes before Shelf removes them. Shelf stops at the last change the module read. If that read fails, Shelf keeps the history.

The job also removes unreferenced covers, except pinned covers and uploads less than a day old. It clears expired transcodes and stale temporary files under `/data/library/transcodes`. It removes thumbnails under `/data/library/thumbs` when they expire or exceed the cache budget.

### Suggestion cache

The [lookup migration](../internal/modules/library/migrations/00004_lookups.sql) defines the cache tables.

- `library_lookups` keeps answers from MusicBrainz, the Cover Art Archive and LRCLIB, and the releases AcoustID found for an album, under `acoustid:` with its folder and Navidrome ID. A 200 serves for 30 days and a 404 for one day. No request holds a secret.
- `library_remote` keeps each cover a suggestion offered, so the editor names an image by ID and shelf fetches only images it found itself. An offer lasts 30 days.
- The `library.retention` job removes lookups and offers older than 30 days.

### Bulk runs and ReplayGain

The [run migration](../internal/modules/library/migrations/00006_runs.sql) stores the chosen fixes and analysis job in `library_runs`. Each `library_run_albums` row records an album's position, progress, result and change ID.

- A run is a `save`, `undo` or `redo` row in `library_changes` with a `library_runs` row and no files. Each album's write is a change with the run as its `parent`. The history lists only rows without a parent, and deleting a run takes its albums' changes with it.
- An album starts `waiting` when the run measures ReplayGain, else `ready`. It moves through `analyzing` and `writing` to `done`, `skipped`, `failed` or `cancelled`. `done` with no `files` had nothing to change.
- `library_gains` caches peak levels and loudness histograms by audio hash. Tag edits preserve the hash. Entries take about 3 KB per track and do not expire.

## Accounts and authors

The [account migration](../internal/platform/migrations/00002_accounts.sql) defines these tables.

| Table | Stored data |
| --- | --- |
| `accounts` | AUTOINCREMENT ID, case-sensitive unique username, salted password hash, opaque WebAuthn user handle, credential generation, creation time. |
| `account_sessions` | Hashed token primary key, account ID, credential generation, last proof time, fixed expiry. Account deletion cascades. |
| `account_passkeys` | Credential ID primary key, account ID, user-chosen credential name, verified public credential JSON, creation and last-use times. Account deletion cascades. |

Passkey ceremonies stay in memory. Sessions survive restarts. A reset increments the account's credential generation and deletes its sessions atomically. See [auth.md](auth.md).

Downloads migration 00003_authors and library migration 00009_authors add nullable `author_id` and a non-null `author` string. Existing rows have a null ID and an empty name. The API displays Unknown, or the existing Telegram identity for a download that has one. New rows capture both fields at request time. Child downloads and run children copy them from the parent row. No foreign key connects authors to accounts, so deletion preserves history.

## Agents and library integration

Library migration `00010_agent_ports` adds nullable unique `library_changes.origin`, linking a Save to `proposal:<id>/acceptance:<id>`, and STRICT `library_cover_pins` keyed by holder and cover hash. Retention honors the pins. `library_state.history_trimmed_through` records the highest removed top-level history ID in the same transaction as trimming.

Shelf applies the [agent migrations](../internal/modules/agents/migrations) even when agents are off.

| Table | Stored data |
| --- | --- |
| `agents_connections` | Connection identity, hashed token, operations, creating account and author, timestamps, and the revocation with its reason, the revoker's ID and the name `revoked_by_name` captured then. No foreign key crosses module boundaries. |
| `agents_runs` | Connection-bound external sessions. |
| `agents_proposals` | Original album context, review group, follow-up link, current revision, pending count, withdrawal and revision-request flags. |
| `agents_revisions` | Immutable agent/user values, evidence, recorded file paths and revisions, operations, preview and per-operation digests. |
| `agents_ops` | Stable operation IDs, fingerprints, decisions, reviewer and acceptance links. Migration `00005_perf.sql` indexes `(proposal_id, type, decision)` for kind filtering. |
| `agents_targets` | Recorded library-relative paths for album links. |
| `agents_acceptances` | Exact selected revision and preview, stable request key, confirmations, reviewer, library change ID, durable outcome snapshot. `via_save` marks operations already written by an ordinary Save, including operations fully written in a partial Save. New Save snapshots record only the physical tag keys that matched those operations and set `proposal_fields_only` in the preview JSON. |
| `agents_events` | Ordered feedback, comments, decisions, revisions, memory corrections and write/undo outcomes. |
| `agents_memory` | Versioned shared rules, inferred preferences, context, evidence and deletion tombstones. |
| `agents_learning` | One library-wide versioned checkpoint and event/history cursors. |
| `agents_usage` | Daily per-connection counters. |
| `agents_state` | The highest retained history ID returned through the port, bounding learning commits, the shared memory version, and `save_cursor`, the last completed change reconciled against pending proposals. |

Accepting selected operations in the Inbox writes their decisions and the library Save/job in one SQLite transaction. File reads, preparation and image decoding happen before that transaction. A repeated request ID returns its acceptance; a changed payload with that ID conflicts. Stored authors do not depend on live accounts. Account deletion revokes its connections on their next authenticated call.
