# Architecture

## Containers

The [Compose example](../compose.example.yaml) runs Shelf on a host with access to Navidrome. Configure the [reverse proxy](deployment.md#reverse-proxy) separately.

- `shelf` serves the web app and JSON API on port 8080. It keeps SQLite and backups in `/data` and edits files under `/music`. It runs ffmpeg for audio and cover work even when downloads are off.
- Navidrome reads the same music folder. It can mount the folder read-only. Shelf requests scans through the Subsonic API and reads tag settings through the Navidrome admin API.
- Apple Music downloads also need `shelf-wrapper`, a privileged `linux/amd64` container. It runs `wrapper-lite` on port 12340 and the sign-in supervisor on port 12341. Shelf runs `amdl` in the main container.

Download sources and the Telegram bot can use `SHELF_PROXY_URL`. Tag suggestions contact MusicBrainz, the Cover Art Archive, LRCLIB, AcoustID and artwork hosts directly.

## Inside Shelf

[The entry point](../cmd/shelf/main.go) builds the platform and connects the modules.

| Package | Job |
| --- | --- |
| `config` | Reads `SHELF_*` variables, reports every problem at once, never logs values. |
| `obs` | slog JSON logger, app version. |
| `db`, `dbtest` | One write connection and a read pool on modernc SQLite; temp-file databases for tests. |
| `migrations` | goose with a version table per module. |
| `module` | The `Module` interface and the optional interfaces a module declares. |
| `jobs` | Jobs in SQLite with queues, named steps, leases, resource keys, cancel, retry, logs and resume after a restart. A request may name its queue, so one job type can run on several. Cancel ends the running step's context. A job at 05:00 deletes finished jobs, failed ones after 90 days and the rest after 30. |
| `backup` | A daily `VACUUM INTO` copy at 03:30, keeping 14. |
| `hub` | In-process publish and subscribe, feeding the event streams and the bot. A subscriber that falls 64 events behind misses the next ones; publishers never wait. |
| `httpx`, `web` | Echo v5, middleware, JSON helpers, server-sent events. |
| `ui` | The embedded Vue build. |
| `auth`, `identity` | Account access, sessions, passkeys and request authors. |

### Modules

Shelf registers modules even when their routes are off so their migrations can run. The exception is `fakesource`, which requires both `SHELF_DOWNLOADS_ENABLED=true` and `SHELF_DEV_FAKE_SOURCE=true`.

| Module | Job |
| --- | --- |
| `downloads` | Owns download records, tracks, jobs, `shelf.txt` and `/api/downloads`. |
| `catalog` | Serves `/api/sources`, `/api/search`, `/api/resolve`, and `/api/items` over every registered source. |
| `qobuz` | The Qobuz source, an adapter over qobuz-dl-go. |
| `applemusic` | Searches Apple Music, runs amdl and manages the wrapper through `/api/applemusic/wrapper`. |
| `navidrome` | Requests scans, tracks scan status, reads tag settings and removes missing tracks from Navidrome. |
| `telegram` | The bot and `/api/telegram`. Implements the downloads module's notifier port. |
| `fakesource` | A source with canned data for tests and UI work. |
| `library` | Maintains the album index, serves audio, handles uploads and edits [tags and covers](tags.md) and [smart playlists](smart-playlists.md). |
| `agents` | Manages connections, proposals, review decisions and shared memory. |

Every module implements `Name` and `Migrations`. The [module interfaces](../internal/platform/module/module.go) let modules add routes, body limits, jobs, sources and startup work. Both `serve` and `manage` call `Init`, so it starts no goroutines and makes no network requests. Only `serve` calls `Run` for long-running work such as Telegram polling. A failed runner logs an error and the server keeps running.

### Module connections

[The entry point](../cmd/shelf/main.go) connects modules through small interfaces called ports. Each module owns its tables.

- Catalog reads download status through the downloads service. The bot queues downloads through the same service and receives progress through the notifier port.
- A completed download requests both a Navidrome scan and a walk of Shelf's index. Replacing a release folder can also queue removal of missing tracks in Navidrome.
- Library reads download records for album sources. With downloads enabled it checks which folders are busy. Deleting a release folder clears its download records.
- With Navidrome configured, Library reads tag settings and requests scans through the Navidrome module. Deletion also uses `ScanNow` and `RemoveMissing`. Saving a smart playlist requests a scan without an index walk.

## External library agents

The always-registered `agents` module owns scoped connections, immutable proposals, per-operation decisions, acceptance records, durable feedback, and shared memory. `SHELF_AGENT_ENABLED` gates its routes and runner. Its own migrations still run while off. [agents.md](agents.md) describes setup and review.

`internal/libraryport` defines the library port wired by main. It reads albums and retained history, prepares previews through the existing Save checks, manages cover pins, and enqueues a verified library change inside the caller's transaction. Acceptance records and the library change/job commit together. There is no separate tag writer.

Machine requests use `/api/agent/v1/` with bearer authentication. Human review uses `/api/inbox/` with existing account or anonymous access. The platform rejects bearer credentials outside the agent prefix and ambiguous API paths before routing. Only the agents module may register routes on the machine prefix.

The library port also exposes `SaveHistory`, an internal history page with every file, written status, full resulting tags with field mappings, changed keys, paths and the Save's author. Unlike the agent-facing history, it never cuts the file list short. The agents runner uses it to accept pending tag operations fully written by an ordinary Save. It records decisions, an acceptance linked to that Save, and feedback in one transaction, then advances its durable cursor. No module reads another module's tables. The existing `change` event starts reconciliation, and the 5-minute pass recovers missed events.

When agents are enabled, main gives the library the agents module as its `HistoryReader`. Before Clear history or retention deletes changes, the library calls it outside the delete transaction, with a cutoff below the first unfinished change. The library then deletes only through the cursor the reader returns. If the reader fails or takes over 10 seconds, the library deletes nothing.

The agents runner reconciles library outcomes at start, on change events, and periodically. Feedback persists in SQLite; the hub's `inbox` topic only prompts the browser to refresh. Learning commits use expected memory versions and a library-wide checkpoint. No hosted model runner, scheduling of agent sessions, or automatic library acceptance exists.

## Source interfaces

`internal/source` holds the shared types and the interfaces. A source implements `Source` and any of the others.

```go
type Kind string // "track", "album", "playlist", "artist", "label"

type Ref struct {
    Source string // "qobuz", "applemusic"
    Kind   Kind
    ID     string
}

type Source interface {
    ID() string
    Name() string
    Health(ctx context.Context) Health // from what the source knows, without waiting on the network
}

type Switch interface {
    Enabled() bool // false: registered but switched off; shelf still recognises its links
}

type LinkParser interface {
    ParseLink(raw string) (Ref, bool)
}

type LinkRefuser interface {
    RefuseLink(raw string) bool // its own link to something shelf can't download, such as a music video
}

type Searcher interface {
    Search(ctx context.Context, q Query) (Page, error) // q.Kind: album, track, artist or playlist
    SearchKinds() []Kind
}

type Resolver interface {
    Item(ctx context.Context, ref Ref) (Item, error)
}

type Downloader interface {
    Formats() []Format
    Download(ctx context.Context, req DownloadRequest, rep Reporter) (DownloadResult, error)
}

type Folderer interface {
    Folder() string // the folder it writes into, inside the music folder; set while switched off too
}

type Library interface {
    StartScan(ctx context.Context) error
    ScanStatus(ctx context.Context) (ScanStatus, error)
}
```

- `Item` carries what the UI and `shelf.txt` show: title, version, artist, the album of a track, year, release date, label, UPC or ISRC, genre, explicit flag, track count, duration in seconds, cover URL, the item's page on the source's site, and quality. An album or playlist item has its tracks. An artist or label item has its discography in sections: albums, EPs and singles, compilations, appears on. An unknown item is `source.ErrNotFound`.
- Items and tracks have a `status` that only shelf fills: `in_library`, `queued`, `running`, `partial` or `failed`, with the download ID and the track counts.
- `Quality` has the codec, bit depth, sample rate, hi-res and Atmos flags, and the badge text, such as `Hi-Res 24/96`. `Words()` gives `FLAC 24-bit 96 kHz` and `Short()` gives `FLAC 24/96`.
- `Format` has an ID such as `qobuz:27` or `applemusic:atmos`, a label such as `Max`, a description in words for `shelf.txt`, a default flag, and for Qobuz's lossless formats the most bit depth and sample rate they carry.
- `DownloadRequest` has the download ID, the ref, the format, the force flag and the music root. The source writes under its own folder there.
- `Reporter` has `Plan`, `Start`, `Progress` with the bytes written, `Done` with the file, its quality and size, a skipped flag or an error, `Log`, the download's log, and `Working`, a folder the source writes in until `Download` returns, which tag writes keep out of. A position, 1 to n in release order, names each track. Several goroutines may call its methods.
- `Download` returns an error only when the download could not run or its context ended. A failed track goes to `Reporter.Done`.
- `DownloadResult` lists the release folders and files, relative to the music root, the tool that wrote them, such as `amdl 0.1.4`, and what the catalog calls a track, `track` or `song`.
- A source that can't answer now returns `source.Unavailable` with a reason people may read, such as `token expired`. The API passes that reason on and answers 503. Other source errors stay in the logs, since they may hold a URL with a token.
- `source.Registry` holds every registered source. `ParseLink` asks all of them, switched on or not, so shelf can refuse a link from a switched-off source by name. `RefusedLink` finds the source that refuses a link, so the bot can say music videos are not supported rather than that the link is unknown.

## Downloads

Set `SHELF_DOWNLOADS_ENABLED=true` to enable downloads, catalog search, sources and Telegram. With downloads off, Shelf keeps existing records and stops source and Telegram activity.

- Download, source, search, link resolution, item, Telegram and wrapper routes return 404. The CLI disables `download` and `import-qobuz-db`.
- Queued downloads end as `failed`. An interrupted download with files already written can finish as `partial` or `done`. Shelf skips new resolve, fetch and Telegram notification steps.

### Download lifecycle

- `POST /api/downloads`, the bot and `manage` commands all go through `downloads.Service.Queue`. A format without the source's prefix, such as `27`, is the source's; no format is the source's default.
- Before queuing, the service looks up `downloaded_items`. A hit creates a `skipped` download unless the request has `force`. It has no job, and takes its title and cover from the item's last download, then its title and artist from the `downloaded_items` row. For anything still missing, `Queue` asks the source after the transaction, for up to 5 seconds. When that fails, the download stays `skipped` without it, and the next skip asks again.
- `force` passes this check and nothing more. The sources still skip complete files, so a forced download fetches what is missing, and on a complete folder it ends `done` with every track `skipped`. `bytes` counts the files it skipped.
- A download gets one job of type `downloads.download` on its source's queue: the queue named after the source, or `system` for a source without one, such as the fake source. Queues and concurrency: `qobuz` 1, `applemusic` 1, `library` 1, `system` 1, and `tags` 1 for tag writes.
- The job's steps:
  1. `resolve` fetches the item and stores its title, artist, cover and tracks, and keeps the label, release date, UPC, ISRC and link for `shelf.txt` in the job's payload. An artist or label creates one child download per album of every section, once, and ends there.
  2. `fetch` calls the source's `Download`. Progress goes to `download_tracks` at most once a second and to the hub on every change.
  3. `finish` writes `shelf.txt` and [checks whether it can remove a superseded release folder](data-model.md#replacing-a-release-folder). It updates `downloaded_items`, the download result and parent counts. It requests a scan and queues `downloads.purge` on `system` for each removed folder.
  4. `notify` calls the notifier port, which gives a Telegram status message its final text. The `notified` flag stops a repeat after a restart. shelf logs a failing call and doesn't retry it; the bot's send queue retries on its own.
- A source's error in `resolve` or `fetch` fails the download, not the job. The step records it, `fetch` skips the source, and `finish` ends the download `failed`, or `partial` when the source wrote some tracks. Only shelf's own errors, such as a failed database write, fail the job.
- The resource key `item:<source>:<kind>:<id>` keeps two downloads of one item from running at once.
- Cancel ends the running step's context. A queued download ends `canceled` at once, a running one when the source returns. A download that ends canceled, or whose job fails, never reaches its `notify` step, so a `downloads.notify` job on `system` sends the final message instead. Canceling an artist or label cancels its albums.
- Retry accepts `failed`, `partial` and `canceled` downloads. It starts a new job from `resolve` and keeps the old job and its log. Retry of an artist or label retries its albums that did not end done. To retry an album of an artist, retry the artist.
- At shutdown the jobs platform gives running steps 8 seconds, then marks them `interrupted`. At start they resume from their first unfinished step; sources skip files that are already complete.
- A parent's status follows its children: running while any child is queued or running, then `done` when all are done or skipped, `failed` when all failed, `canceled` when all were canceled, and `partial` otherwise. A parent without children ends `failed` if it already recorded an error, and otherwise ends `done` with the note "nothing to download" in `error`. Its counts are the sums of its children's.

## Library

The [Library module](../internal/modules/library) walks the music folder to update [Shelf's index](data-model.md). A [Navidrome scan](../internal/modules/navidrome/navidrome.go) updates Navidrome's own library. The two operations run independently.

- Completed and partial downloads, Library writes and playlist saves can request a scan. The `navidrome.scan` job waits for `SHELF_NAVIDROME_SCAN_DELAY` after the last request. Requests merge under the key `scan`.
- `POST /api/library/scan` queues a scan immediately or moves a waiting scan forward. If `SHELF_NAVIDROME_URL` is empty, the route returns 422 and writes skip the scan.
- The job calls `getScanStatus`. If a scan is running, the job waits 30 seconds before trying again. Otherwise it calls `startScan` for a quick scan.
- If Navidrome does not answer, the job waits a minute and keeps accepting requests. Ten consecutive failures end the job. A Subsonic error ends it immediately.
- While a scan is active, Shelf checks its status every 10 seconds. The hub publishes a `scan` event at the start and end. Polling stops after about five minutes without a response.

The Subsonic client uses token authentication and keeps request URLs out of logs. For tag settings and missing files, the Navidrome module uses the native admin API. It caches the session, accepts `X-Nd-Authorization` refreshes and retries sign-in once on 401. From `GET /api/config/` it reads only tag settings and `Scanner.PurgeMissing`. Library keeps the last settings when the request fails.

## Events

The platform serves `GET /api/events` as server-sent events for the hub's eight topics, whether optional modules are on or off, and the bot subscribes to `download`.

| Event | Fields |
| --- | --- |
| `download` | `id`, `parent_id`, `status`, `tracks_done`, `tracks_total`, `tracks_failed`, `tracks_unavailable`, `current`, the title of the track being fetched, `bytes`, `error` |
| `scan` | `scanning`, `count`, `last_scan` |
| `source` | `id`, `ok`, `message`; for Apple Music also `wrapper`, the wrapper state, null when it doesn't answer |
| `library` | The index's status, as `GET /api/library/index` answers it, when a walk starts, every 200 files it reads, and when it ends |
| `change` | A tag write or a delete as `GET /api/library/changes/{id}` answers it, without `files`, when it is queued and when it ends. A run's albums send none, and the run sends one when it ends. A delete sends one more when Navidrome has forgotten its tracks. |
| `run` | A bulk run as `GET /api/library/runs/{id}` answers it, as each album starts and ends |
| `suggestions` | `{"album"}`, when a fingerprint job has found something to ask for |
| `inbox` | `{"proposal", "state", "pending"}`, when a proposal changes in the Inbox |

Streams send `Cache-Control: no-store`, `X-Accel-Buffering: no` and a keepalive comment every 15 seconds, and end when serve stops. A client that reconnects reloads the lists, so the stream needs no replay. The per-download log stream, `GET /api/downloads/{id}/log`, sends the latest job's lines as `line` events with `time`, `level`, `step` and `text`, and the line's row ID as the event ID. It resumes after `Last-Event-ID`, or after `?after=` on a fresh connection. When the job has ended and every line is sent, it sends a `done` event with the job's `state`, and the client closes the stream, or `EventSource` would reconnect.

## HTTP API

Most routes use JSON. Errors return a 4xx or 5xx status and an `error` message. See [accounts](auth.md) and [agents](agents.md) for their routes and access rules.

| Route | Purpose |
| --- | --- |
| `GET /api/sources` | Every source, switched on or not, with `enabled`, `capabilities` (`links`, `search` kinds, `resolve`, `download`), `formats` and `health`. |
| `GET /api/search?source=&type=&q=&limit=&offset=` | Search one source. `type` is `album`, `track`, `artist` or `playlist`, `limit` 1 to 100 with 20 by default. Answers `{"items", "total", "limit", "offset"}`, each item with its download status. |
| `POST /api/resolve` | `{"url"}`: the item behind a pasted link, with download statuses. 422 for a link no source knows, or with the refusal text for a music video or station link. |
| `GET /api/items/{source}/{kind}/{id}` | An album with tracks, an artist with sections, a playlist with tracks. Each entry has its download status. |
| `POST /api/downloads` | `{"ref": {"source", "kind", "id"}}` or `{"url"}`, with `format` and `force`. Answers 201 with the new download, or 422 as `/api/resolve` does for a link. |
| `GET /api/downloads?status=&source=&folder=&before=&limit=` | Top-level downloads newest first; an artist's albums are in its detail. `folder`, relative to the music root, lists the downloads that wrote into that release folder, including an artist's or label's albums. `status` takes a comma-separated list, `limit` 1 to 200 with 50 by default. Answers `{"downloads", "next"}`, where `next` is the `before` of the next page, or null. |
| `GET /api/downloads/{id}` | One download with its tracks, children and `shelf.txt` path. |
| `POST /api/downloads/{id}/cancel` | Cancel a queued or running download. Answers the download; 409 when it has ended. |
| `POST /api/downloads/{id}/retry` | Retry a failed, partial or canceled download. Answers the download; 409 for any other. |
| `GET /api/downloads/{id}/log` | Server-sent log lines. |
| `GET /api/library/scan` | The scan state read from Navidrome now, and whether it answers: `{"enabled", "ok", "message", "address", "latency_ms", "scanning", "count", "last_scan"}`. A Navidrome that doesn't answer is `ok: false` with a message, not a failed request. |
| `POST /api/library/scan` | Start a scan now. Answers 202 with `{"job_id"}`; 422 when Navidrome is not set up. |
| `GET /api/library/index` | The index: `{"indexing", "ready", "albums", "tracks", "navidrome_albums", "unreadable", "read", "last_index", "rules", "error", "locked", "folders", "upload_dir", "cover_names"}`. `navidrome_albums` counts distinct Navidrome album IDs, and `rules` says where Navidrome's settings came from: `navidrome`, `cached` or `default`. `locked` counts files shelf can't write, because another UID owns them or their group isn't one of shelf's, `folders` lists the top folders as `{"name", "writable", "error", "locked"}`, from the write probe at start, `upload_dir` names the resolved upload top folder, and `cover_names` lists Navidrome's active folder cover patterns. |
| `POST /api/library/index` | Walk now. Answers 202 with the status. |
| `GET /api/library/musicbrainz` | Whether MusicBrainz answers, for the Status page: `{"ok", "message", "latency_ms", "checked_at"}`. A healthy probe answers for 30 seconds and a failed one for 10 seconds. A MusicBrainz that doesn't answer is `ok: false` with a message, not a failed request. |
| `GET /api/library/albums?q=&filter=&folder=&source=&type=&sort=&order=&limit=&offset=` | The album list. `q` matches up to 20 whitespace-separated terms literally in the album, artist, or folder, with Unicode case folding and plain ASCII quotes and dashes, the same rules as Inbox search. `filter` is `all`, `issues`, `guide`, `no_mbid` or a check's kind, `folder` a top folder such as `qobuz`, `source` a registered source's ID, `upload`, or `none`, `type` a release type in any case or `none`, `sort` `album`, `artist`, `year` or `added`, `order` `asc` or `desc`, `limit` 1 to 500 with 100 by default. Answers `{"albums", "total", "limit", "offset"}`. Each album has its `source`, as [tags.md](tags.md#album-sources) describes. A `type` no album has answers no albums. An empty `type`, or one with a comma, answers 400. |
| `GET /api/library/filters` | What the filter menu offers: `{"albums", "issues", "no_mbid", "no_source", "kinds": [{"name", "albums"}], "folders": [{"name", "albums"}], "sources": [{"id", "name", "albums"}], "types": [{"name", "albums"}]}`. `sources` lists the registered sources that have albums, plus `upload` when uploaded albums exist. `types` lists the release types the albums hold, lower case and by name, then `none` for the albums with none. An album counts under each of its types. |
| `GET /api/library/genres` | Distinct library genres with album counts, the active Navidrome genre separators, and whether the genre index is ready: `{"genres": [{"name", "albums"}], "separators": [";", "/", ","], "ready"}`. Genres preserve tag casing, split as Navidrome reads them, and sort by album count descending then name. On an upgrade from an older facts version, `ready` stays `false` until a walk completes. Library and Inbox use this endpoint for genre autocomplete and typo checks. |
| `GET /api/library/keys` | `{"fields": [{"name", "key", "multi"}]}`: the fields Navidrome reads, each with the key shelf adds for it and whether Navidrome reads it as a list. All fields uses it to place a new key under Standard or Extended, to make a typed key such as `ARTISTS` edit its field, and to give list fields Add value. |
| `GET /api/library/albums/{id}` | One album with its files read now: each track's tags in Standard and Extended, the fields each key feeds, its pictures, revision and issues, and the album's issues. `stale` says a file changed since the index read it. |
| `GET /api/library/tracks/{id}/audio` | The track's file as it is, with ranges and its audio type. `?transcode=1` serves a cached 256 kbps MP3 with ranges and length instead, for a browser that can't play the format, and answers 422 when ffmpeg can't read it. A file that became a symlink answers 404. |
| `POST /api/library/covers` | An image as the raw body, up to 32 MiB. Answers 201 with `{"id", "mime", "width", "height", "size"}`, or 422 for anything but a JPEG or PNG that decodes. |
| `GET /api/library/covers/{id}` | A stored cover, cached forever because its ID is its hash, with `ETag` and `304`. Optional `?size=` (1 to 4096, snapped to 128, 256, 512, or 1024 pixels) serves a cached downscaled thumbnail. |
| `GET /api/library/albums/{id}/cover` | The cover Navidrome shows for the album, with `ETag` and `304`. Optional `?size=` serves a cached thumbnail. A `?v=` matching the current `cover_v` sends `Cache-Control: private, max-age=31536000, immutable`. 404 when it has none. |
| `POST /api/library/albums/{id}/cover/repair` | Answers 201 with an upload to stage in place of a damaged cover, or 422. Writes nothing. |
| `POST /api/library/albums/{id}/save` | `{"tracks": [{"id", "revision", "edits": [{"field" or "key", "values", "anchor"}]}], "cover": {"upload", "delete", "every_track"}, "confirm"}`, with `cover` and `anchor` optional. `anchor` is the release an accepted suggestion came from. Answers 202 with the queued change. 409 with `{"error", "reason", "track"}` for a conflict, a locked file or a busy folder, and with `reason: confirm` and `confirm: [{"kind", "message"}]` until `confirm` names each Navidrome change that moves a star. 422 for an edit a file can't take, with `{"error", "reason", "track", "field" or "key"}`, a Save that changes nothing, or suggestions from two releases. [tags.md](tags.md#saving) has the rules. |
| `POST /api/library/albums/{id}/delete` | `{"confirm"}`. Delete the album's release folder and answer 202 with the queued change. 409 with `reason: confirm` until `confirm` names `delete` and, when the folder holds other albums, `shared_folder`; 409 for a locked or busy folder, one that is gone, or a delete of it still to run; 422 for a top folder. [tags.md](tags.md#deleting) has the rules. |
| `GET /api/library/albums/{id}/suggestions?anchor=` | The album's suggestions: `{"anchor", "album", "tracks", "covers", "notes", "unavailable", "fingerprinting"}`. A suggestion the files passed over for another source's value carries `"rival": true`. `anchor` takes a MusicBrainz release ID or link pasted into the album ID field, and answers 400 for anything else. [tags.md](tags.md#suggestions) has the rules. |
| `GET /api/library/tracks/{id}/suggestions` | One track's lyrics from LRCLIB: `{"suggestions", "unavailable"}`. |
| `GET /api/library/remote/{id}` | The preview of a cover a suggestion offered, fetched through shelf. 404 for an image no suggestion offered, 502 when its host fails. |
| `POST /api/library/remote/{id}/cover` | Fetch an offered cover in full and store it as an upload. Answers 201 as `POST /api/library/covers` does. |
| `GET /api/library/playlists` | List files, write access, scan availability, fields and sorts. Search by `q`. Use `offset` and `limit` for pages of up to 100 files. |
| `GET /api/library/playlists/{id}` | Read original bytes as base64, revision and supported draft or diagnostics. The ID is the exact filename in unpadded URL-safe base64. |
| `POST /api/library/playlists/preview` | Supply either `original_base64` for import or `draft` for serialization. Preview never writes or queues a scan. |
| `POST /api/library/playlists` | Supply `filename` and `draft` with an explicit `public` value. Creation fails if the name is taken. |
| `POST /api/library/playlists/{id}/save` | Supply `revision` and `draft`. Updates preserve the filename and first-import properties. |
| `GET /api/library/uploads/check?folder=` | Check whether an album upload folder name is valid and available under `SHELF_UPLOAD_DIR`. Answers `{"ok", "folder", "reason", "error"}`. |
| `POST /api/library/uploads` | Start an album upload session from a folder or file manifest or a single `.zip` archive. Checks paths, file counts, destination availability, `.ndignore`, and busy folders. Creates a dot-prefixed staging folder inside `SHELF_UPLOAD_DIR` and answers 201 with the session, accepted files, skipped files, warnings, and chunk size. |
| `PUT /api/library/uploads/{id}/files/{file}?offset=` | Append up to 16 MiB of raw bytes to a staged file at the acknowledged byte offset. Answers 200 with updated byte totals, or 409 with `reason: "offset"` and `received` on a mismatch. |
| `POST /api/library/uploads/{id}/finish` | Finish a staged album upload. Extracts a `.zip` archive when needed, checks audio files with TagLib and checks recognized covers, publishes the release folder with an exclusive rename, records an `upload` History row, and requests a Library walk and a Navidrome scan. |
| `GET /api/library/uploads/{id}` | Read an upload session's progress or, once published, the resulting indexed albums under its release folder. |
| `DELETE /api/library/uploads/{id}` | Cancel an unfinished upload and remove its staging folder. |
| `POST /api/library/runs/preview` | `{"selection", "fixes"}`. What a run would touch: `{"selected", "fixes", "albums", "files", "bytes", "samples"}`. 400 for a fix a run doesn't offer, an unknown filter, an unknown source or a release type with a comma. |
| `POST /api/library/runs` | `{"selection", "fixes"}`. Start a run and answer 202 with its progress. 400 with no fix, 422 when no selected album has anything to fix, 409 while another run works. |
| `GET /api/library/runs/current` | `{"run"}`: the run that works, or null. |
| `GET /api/library/runs/{id}` | One run's progress. 404 for no such run. |
| `POST /api/library/runs/{id}/cancel` | Stop a run after the album it is writing. Answers 202 with its progress; 409 when it has ended. |
| `GET /api/library/history?before=&limit=&album=` | Saves, uploads, and deletes newest first, as changes without `files`. `limit` 1 to 200 with 50 by default. `album` takes an album ID and lists that album's saves, uploads, and deletes, as [tags.md](tags.md#history) describes. An album without any, or an unknown ID, answers an empty list. Answers `{"changes", "next"}`. |
| `DELETE /api/library/history` | Delete every change that has ended, except a save whose undo or redo is still to run. Answers `{"deleted"}`. |
| `POST /api/library/changes/{id}/undo`, `/redo` | `{"confirm"}`, optional. Queue the undo or redo of a save and answer 202 with it, listing the keys it leaves as `conflicts`. On a run it queues a run of the same kind, and on an album of a run it answers 409. 409 for a save that wrote nothing, is undone already or isn't, has an undo or redo still to run, or whose every key changed since, and for confirmations as with a Save. [tags.md](tags.md#history) has the rules. |
| `GET /api/library/changes/{id}?album=` | One change: `{"id", "kind", "target", "album_id", "folder", "title", "artist", "state", "reason", "error", "undone", "tags", "cover", "tracks", "conflicts", "job_id", "created_at", "finished_at", "files"}`, each file as `{"track_id", "path", "kind", "written", "keys": [{"key", "before", "after"}], "cover_before", "cover_after"}`. A delete has no files and adds `deleted`. An upload has no files and adds `uploaded`. On a run, `album` lists only the files of that album. On any other change it does nothing. |
| `GET /api/telegram` | The bot for the Status page: `{"enabled", "connected", "username", "users"}`. |
| `GET /api/applemusic/wrapper` | The wrapper state for the Status page: `{"state", "storefront", "since", "error", "code_deadline"}`. 503 when the wrapper doesn't answer. |
| `POST /api/applemusic/wrapper/login`, `/code`, `/restart` | Sign-in and restart, passed to the supervisor. Its 409 and 400 answers come through with their message; 502 when it refuses shelf's token. 422 when Apple Music is not set up. |
| `GET /api/applemusic/wrapper/log?after=` | The wrapper's kept log lines after a line number, for the Status page's log tail: `{"lines": [{"n", "time", "text"}]}`. |
| `GET /api/events` | Server-sent events of every kind under [Events](#events). |
| `GET /api/version` | `{"version"}` for the UI. |
| `GET /healthz` | Liveness for Docker and `shelf healthcheck`. |

Every other GET or HEAD path gets the file at that path from the embedded Vue build, or `index.html` when there is no such file, so the Vue router handles it. Files under `/assets/` have hashed names and get `Cache-Control: public, max-age=31536000, immutable`. A missing `/assets/` path is a 404, not `index.html`. The rest of the build gets `no-cache`. Embedded files include a weak `ETag` and answer `304 Not Modified` on a matching `If-None-Match`. shelf gzip-compresses responses of 1 KiB or more when the client accepts gzip, except SSE streams, covers, audio, and fonts. Without a build, shelf serves a short "UI not built" page.

The API answers an album as `{"id", "folder", "title", "artist", "year", "tracks", "quality", "duration", "size", "added_at", "navidrome_id", "has_mbid", "lamp", "issues", "source", "cover_v"}`, where `duration` is in seconds, `lamp` marks an issue that isn't style only, each issue is `{"kind", "fields"}`, and `cover_v` fingerprints the shown cover when present.

An unknown `/api` path answers a JSON 404 for any method. The client sees only an `echo.HTTPError`'s own message. For any other error it gets the status text, and the request log gets the error.

The API answers a download as `{"id", "parent_id", "source", "kind", "item_id", "url", "format", "title", "artist", "cover_url", "status", "error", "tracks_total", "tracks_done", "tracks_failed", "tracks_unavailable", "bytes", "folder", "origin", "origin_user", "created_at", "started_at", "finished_at"}`, with null for an unset parent or time. `origin_user` is the Telegram user who asked, when the bot knows the name. The detail adds `tracks`, `children` and `provenance_path`. A link no source knows, a source that is unknown, switched off or can't do the request, and an unknown format answer 422. A source's own error in search or lookup answers 502 with a short message, and the log gets the error, since it may hold a URL with a token. A source that keeps refusing calls as too many answers 429 with "<source> is slowing us down, try again in a minute".

## Security

- Enable built-in accounts with `SHELF_AUTH_PROVIDER=simple` (and an HTTPS `SHELF_PUBLIC_URL`), or place Shelf behind reverse-proxy authentication with `SHELF_AUTH_PROVIDER=none`. [auth.md](auth.md) describes protected routes and sessions.
- shelf checks unsafe methods with `http.NewCrossOriginProtection` and also trusts `SHELF_PUBLIC_URL`'s origin, because a reverse proxy may rewrite `Host`. It limits request bodies to 1 MiB, except where a module's `BodyLimits` raises the limit of a route: 32 MiB for a cover upload, 16 MiB for an album upload chunk, and 8 MiB for a Save. It sends a CSP that allows `'self'`, inline styles (`style-src 'self' 'unsafe-inline'`), and images from `static.qobuz.com`, `*.mzstatic.com`, `data:`, and `blob:` URLs, with `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`.
- Shelf reads service credentials from environment variables. It keeps them out of logs and `shelf.txt`. The supervisor receives the Apple ID password during sign-in. Neither process stores it.
- SQLite stores password hashes, session token hashes, passkey records and agent token hashes. Protect [database backups](deployment.md#backups) like the database itself.
- The supervisor's control API requires `SHELF_WRAPPER_TOKEN` and should stay reachable only on the internal container network.

## Configuration

[The config loader](../internal/platform/config/config.go) trims values and reports invalid settings together. An unset variable uses its default. An empty value can disable a service or fail validation, depending on the setting.

- With downloads off, Shelf ignores download settings except valid Qobuz and Apple Music folder names. Library uses those names to identify existing albums. Empty or invalid names fall back to the defaults.
- With agents off, Shelf ignores agent limits. With agents on, each limit must be a positive whole number.
- If the default playlist folder conflicts with the upload folder or a source folder, Shelf warns and disables playlist access. An explicit conflict stops startup.
- Shelf warns about a Navidrome connection without credentials. With downloads on, it also warns about a Telegram token without allowed users or Apple Music without a wrapper token.

`config.Secret` prints and marshals as `[redacted]`. Call `Reveal()` only where the service needs the value. The whole configuration prints as a placeholder because the proxy URL can contain a password.

| Variable | Default | Meaning |
| --- | --- | --- |
| `SHELF_DATA_DIR` | `/data` | Database, backups and the amdl work folder. |
| `SHELF_MUSIC_DIR` | `/music` | The music library root. |
| `SHELF_PLAYLIST_DIR` | `playlists` | One folder directly under the music folder, separate from uploads and source folders. |
| `SHELF_UPLOAD_DIR` | `uploads` | Single top-level folder under `SHELF_MUSIC_DIR` where uploaded albums are saved. Must not match `SHELF_QOBUZ_DIR` or `SHELF_APPLE_DIR`. |
| `SHELF_HTTP_ADDR` | `:8080` | Listen address. |
| `SHELF_IP_HEADER` | `x-forwarded-for` | Where the client IP comes from behind a proxy: `x-forwarded-for`, `x-real-ip`, or `none` (the TCP peer). Headers are trusted only from loopback, link-local, or private peers. |
| `SHELF_PUBLIC_URL` | | Public origin for account access, proxy checks and links. Required over HTTPS for `simple` authentication. |
| `SHELF_TIMEZONE` | `UTC` | Display time zone for `shelf.txt`, the UI and the backup schedule. |
| `SHELF_PROXY_URL` | | Proxy for modules that opt in. |
| `SHELF_AGENT_ENABLED` | `false` | Enables external agent connections and the review inbox. Accepts only `true` or `false`. |
| `SHELF_AGENT_DAILY_PROPOSALS` | `200` | Daily new proposal budget per agent connection. |
| `SHELF_AGENT_DAILY_LOOKUPS` | `300` | Daily external lookup budget per agent connection, covering external suggestions and cover offer fetches. |
| `SHELF_AGENT_MAX_PENDING` | `200` | Concurrent pending proposals allowed across the inbox. |
| `SHELF_AGENT_RATE_LIMIT` | `10` | Per-connection agent API requests per second. Burst is three times this rate. |
| `SHELF_DOWNLOADS_ENABLED` | `false` | Enables downloads, catalog search, the Qobuz, Apple Music, and fake sources, and the Telegram bot. Accepts only `true` or `false`. |
| `SHELF_AUTH_SETUP_UI` | `true` | Allow the web UI to create the first account. Set false to use only `shelf manage users add`. |
| `SHELF_AUTH_PROVIDER` | `none` | `simple` enables accounts and requires an HTTPS `SHELF_PUBLIC_URL` origin. Empty or unknown values fail startup. |
| `SHELF_QOBUZ_TOKEN` | | Qobuz `user_auth_token`. Empty disables Qobuz. |
| `SHELF_QOBUZ_DIR` | `qobuz` | Folder under the music root. |
| `SHELF_QOBUZ_QUALITY` | `27` | Requested format ID. |
| `SHELF_QOBUZ_FALLBACK` | `true` | Allow lower quality. |
| `SHELF_QOBUZ_WORKERS` | `3` | Tracks downloaded at once. |
| `SHELF_QOBUZ_DELAY` | `0s` | Pause after each track. Above zero, one worker. |
| `SHELF_QOBUZ_USE_PROXY` | `false` | Send Qobuz traffic through the proxy. |
| `SHELF_AMDL_CONFIG` | `/config/amdl.yaml` | Base amdl config. Empty disables Apple Music. |
| `SHELF_AMDL_TIMEOUT` | `2h` | Limit per amdl run. |
| `SHELF_APPLE_DIR` | `apple-music` | Folder under the music root. |
| `SHELF_WRAPPER_URL` | `http://shelf-wrapper:12340` | wrapper-lite API, for amdl and the storefront. |
| `SHELF_WRAPPER_CONTROL_URL` | `http://shelf-wrapper:12341` | Supervisor control API. |
| `SHELF_WRAPPER_TOKEN` | | Shared with shelf-wrapper. |
| `SHELF_NAVIDROME_URL` | `http://navidrome:4533` | Empty disables scans. |
| `SHELF_NAVIDROME_USER`, `SHELF_NAVIDROME_PASSWORD` | | An admin account. |
| `SHELF_NAVIDROME_SCAN_DELAY` | `30s` | Wait after the last delayed scan request. |
| `SHELF_TELEGRAM_TOKEN` | | Empty disables the bot. |
| `SHELF_TELEGRAM_USERS` | | Comma-separated user IDs the bot answers. |
| `SHELF_TELEGRAM_USE_PROXY` | `false` | Send Telegram traffic through the proxy. |
| `SHELF_ACOUSTID_KEY` | empty | The AcoustID application key. Empty leaves AcoustID out of the suggestions. |
| `SHELF_DEV_FAKE_SOURCE` | `false` | Register the fake source when downloads are enabled. |
| `SHELF_LOG_LEVEL` | `info` | slog level. |

The supervisor in shelf-wrapper reads `SHELF_WRAPPER_TOKEN`, plus optional `SHELF_WRAPPER_LITE_ARGS`: more wrapper-lite flags for service mode and sign-in, split on spaces, with quotes around a value that has spaces.

## Account authentication

The platform owns accounts, sessions, passkeys, and their migrations. `internal/platform/auth` guards all module API routes and exposes account endpoints. Its initialization starts no goroutines. `Serve` starts session revalidation and purges sessions only when it starts in none mode. `internal/platform/identity` carries the author on request contexts without requiring modules to read account tables. Modules persist authors in their existing history. [auth.md](auth.md) describes the routes, CLI and rules.

## Smart playlist files

[Library](../internal/modules/library/playlist_http.go) serves [smart playlists](smart-playlists.md) under ordinary account access, even with downloads off. The [codec](../internal/modules/library/nsp/nsp.go) limits input and output to 100 KiB each, eight group levels and 200 rules. Unsupported files stay read-only. Oversized files return diagnostics without file contents.

The [file store](../internal/modules/library/playlist_store.go) reads direct children of the configured folder. It rejects symlinks, hard links and nonregular files. It checks `.ndignore`, ownership, group and permissions before writing. New filenames must be unique after Unicode normalization and case folding.

Shelf reads `.ndignore` line by line and reuses the rules during a listing. It reads them again before publishing a file. An unreadable ignore file blocks writes. The 100 KiB limit applies only to playlists.

- Creation requires an explicit `public` value and an exclusive rename. Updates require the revision returned by the last read. A revision covers the directory, file identity, change time and content hash.
- Shelf serializes writes, verifies and syncs a temporary file, rechecks the destination and renames the file atomically. An outside writer can still race the final rename. A directory sync warning means the new file is already in place.
- An unchanged draft returns `scan: unchanged` and the existing revision. After a write, Shelf releases the lock and requests a scan. The response includes the new revision and `queued`, `unconfigured` or `queue_failed`. Retry through `POST /api/library/scan` without submitting the draft again.

A missing read returns 404. A locked, changed, removed or colliding destination returns 409. Invalid drafts return 422. The response includes `reason` and `error`. Validation details in `errors` can identify the field and `node_id`. Oversized requests or serialized output return 413. If the client disconnects during upload, Shelf checks the request context before validating the body and passes any cancellation to the HTTP server.
