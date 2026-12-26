# Decisions

Update the relevant decision and guide in the same commit as a behavior change.

## Product

| Decision | Why |
| --- | --- |
| Music Shelf uses the short name `shelf`. | The Go module, binary, container image and `SHELF_` settings share that name. |
| Qobuz writes to `music/qobuz` and Apple Music to `music/apple-music`, keeping `qobuz-dl` and `amdl` folder and file names. | Navidrome and existing taggers see no layout change. |
| Shelf saves [smart playlists](smart-playlists.md) as `.nsp` files. Navidrome evaluates the rules. | Users can copy and back up the files. Listening history and playlist membership stay in Navidrome. |
| Every download writes `shelf.txt` into its release folder. | Makes a release's origin readable on disk, and lets the Library tab identify an album's source without the database. |
| `SHELF_AUTH_PROVIDER` selects `none` by default or `simple` for CLI-managed accounts, passwords, and optional passkeys. All accounts share access. [auth.md](auth.md) describes sessions and recovery. | Opt-in authentication for self-hosted deployments that do not rely on reverse-proxy basic auth. |
| Account passwords contain 8 to 128 Unicode code points, with spaces allowed and no character-class rules. | Eight-character minimum without arbitrary composition rules. |
| shelf is AGPL-3.0, and qobuz-dl-go is GPL-3.0 like qobuz-dl. | GPL-3.0 code can be combined with AGPL-3.0 code. |

## Stack

| Decision | Why |
| --- | --- |
| The Go app uses Echo, sqlx, modernc SQLite, goose migrations and structured logs through slog. | Shelf builds as a single binary without CGO. Each module can migrate its own tables. |
| `config.Load` takes a lookup function with `os.LookupEnv`'s signature. Unset takes the default, and empty is empty. | `SHELF_AMDL_CONFIG` and `SHELF_NAVIDROME_URL` have defaults, and an empty value must turn their part off. |
| A module with work that lasts as long as the server implements `module.Runner`. Only serve calls `Run`, and one that fails is logged while the server goes on. | `manage` opens the platform too, and a bot that can't reach Telegram must not stop downloads. |
| The jobs table has no subject columns. A download points at its job. | Keeps the platform job table independent of module schemas. |
| Vue 3, Vite and TypeScript, embedded with `embed.FS`, under a CSP with `script-src 'self'` and `style-src 'self' 'unsafe-inline'`. | htmx would fall short for the library table, and Vue style bindings and browser-injected stylesheets need inline styles allowed. |
| The runtime image is `alpine:3.25` with ffmpeg, running as UID 10001 with umask 022. Existing files keep their owner and mode. | amdl's FLAC conversion and Qobuz's segmented fallback call ffmpeg, and running as UID 10001 avoids root while keeping consistent file ownership. |
| The fake source requires both `SHELF_DOWNLOADS_ENABLED=true` and `SHELF_DEV_FAKE_SOURCE=true`. | Developers can test downloads without source accounts. |
| A request the client left is logged as info. | A search aborts the one before it, and each abort logged an error for a failure that wasn't shelf's. |

## Downloads

| Decision | Why |
| --- | --- |
| Library tagging is always on. Downloads, catalog search, sources, and the Telegram bot require `SHELF_DOWNLOADS_ENABLED=true`. Their modules stay registered so migrations and records survive toggling off, and `/api/events` lives in the platform. | Downloads should be opt-in like agents, so a tagging-only install needs no source or bot setup and exposes no download routes or tabs. |
| A job request may name its queue. `downloads.download` runs on the queue named after its source, or on `system`. | One job type with its steps, and still one download per source at a time. |
| A source's error in `resolve` or `fetch` is recorded on the download, and the job goes on to `finish` and `notify`. Only shelf's own errors fail the job. | One path ends every download, and the bot's final message always comes from `notify`. |
| A download that is canceled, or whose job fails, gets a `downloads.notify` job. | Those never reach their own `notify` step. |
| Force fetches what is missing and leaves complete files alone. The bot's button says Fetch missing. | qobuz-dl-go and amdl skip complete files, and resume depends on that. |
| A track a cancel or a shutdown cut off goes back to `pending`. | `tracks_failed` then counts only real failures. |
| Catalog-unavailable tracks (such as unreleased songs on an upcoming album without Apple Music `playParams` or non-streamable Qobuz tracks) end `unavailable` instead of `failed`, and a partial download with only unavailable tracks shows as `Incomplete` rather than `Done with errors` without entering `downloaded_items`. | Keeps real errors distinct from unreleased or region-locked tracks, and lets a later retry or re-download fetch tracks added later instead of skipping the album as already downloaded. |
| When the same item moves to a new release folder on retry, Shelf [checks both folders](data-model.md#replacing-a-release-folder) before removing the old one. It keeps completed downloads in other formats. | A title or quality change can leave two copies in Navidrome. The checks protect files that the new download did not replace. |
| `/api/downloads` lists top-level downloads. An artist's or label's albums are in its detail. | An artist can have hundreds of albums. |
| A module may register its source switched off through `source.Switch`, and shelf still recognises its links. | The bot can say "Apple Music is not set up in Shelf" instead of "unknown link". |
| A source implements `source.LinkRefuser` for its links shelf can't download, such as music videos. | The bot names the reason without knowing the source. |
| `source.Unavailable` carries a reason the API may show, answered as 503. Other source errors stay in the log. | They may hold a URL with a token. |
| A rate-limited source wraps `source.ErrRateLimited`, and the API answers 429 with a readable message. | Apple Music knew it was limited, and a generic 502 hid that. |
| Navidrome that doesn't answer defers the scan job for a minute, up to ten times. A Subsonic error fails it at once. | A deferred job stays the one queued scan that requests merge into. |

## Qobuz

| Decision | Why |
| --- | --- |
| Qobuz goes through qobuz-dl-go, a Go port of qobuz-dl 2.7.4 with one Go file per Python file, in its own repo on GitHub. | Go can't import the Python library, and matching files turn each upstream release into a diff to port. |
| One qobuz-dl-go instance per format, and one per format without a database for forced downloads, all sharing the startup client through `Options.Client`. | Quality and `DownloadsDB` are fixed per instance, and `HandleID` can't override them; sharing the client avoids re-fetching the bundle and re-logging in on format switches. |
| Album and track downloads pass `IgnoreDB`, so only a playlist's tracks reach `Has`, which ignores the quality. | `Queue` has checked already, and asking again would skip a resumed job with no tracks. |
| Enable `PreserveExistingFiles` for every Qobuz download. | Bypassing history must leave existing tracks intact, even if the downloader cannot read them. A hard link lets it save a new track without replacing a file another writer created. |
| Playlists go through `HandleID`. | Only `handle_url` writes the m3u8. |
| The module's HTTP client has no `Timeout`, and qobuz-dl-go times each call. | A client timeout cuts long transfers. |
| Interactive catalog calls wait up to 15 seconds for the first login attempt; download jobs pass `source.WaitForStart` and wait until it ends or the job is canceled. | The player script has a five-minute download deadline; resumed downloads must not fail with "starting", while browser search requests must not hang behind startup. |
| `ParseLink` also reads the site's `/interpreter/`, `/playlists/` and `/label/<slug>/download-streaming-albums/<id>` links, and refuses a link unless the ID is its whole last segment. | Without that the label form reads as the ID `download`. |
| The import maps `/downloads/<folder>` to `<SHELF_QOBUZ_DIR>/<folder>`, keeps the highest quality per item, keeps the old artist and album, and stays offline. A skip asks the source for what it lacks. | The old container mounted `music/qobuz` at `/downloads`, and the old table has no covers. |
| MP3 files differ byte for byte between runs. | `bogem/id3v2` keeps frames in a map. The audio and tags are the same, and FLAC isn't affected. |

## Apple Music

| Decision | Why |
| --- | --- |
| shelf's image carries the upstream amdl 0.1.4 binary and runs it once per download. No amdl code is copied. | amdl has no cancel or progress API, and its repo has no licence. |
| A Go supervisor runs wrapper-lite in a separate privileged container with tini as PID 1. | The wrapper needs an Android filesystem and privileges. Tini reaps orphaned processes. The supervisor handles Apple ID sign-in. |
| The wrapper image pins `ghcr.io/worldobservationlog/wrapper-lite` by digest. | Builds use the same upstream image until the digest changes. |
| `login complete, exiting` decides whether a sign-in worked. | The launcher exits 0 however wrapper-lite ends. |
| The wrapper has a `starting` state. | A new or restarted wrapper has no answer yet. |
| A `credentialHandler:` line in service mode puts the wrapper in `error` until sign-in or restart. | The wrapper can report a storefront after Apple rejects the session. A single failed `/key` request can also mean a problem with one song. |
| The supervisor drops `request: GET /status` lines from its log and redacts the password and token heads. | The log reaches the Status page. |
| The renderer parses the base amdl config as YAML nodes and writes the rendered file before a run. | Comments and key order stay, and Init must not write. |
| A run that ends with `Error detected, exiting...` runs once more only when an available song did not complete. | amdl skips finished files, so the second run is cheap when a song can recover, while skipping it when only catalog-unavailable songs failed avoids repeating pointless 404s. |
| A Dolby Atmos download fails before amdl runs when no song has the `atmos` trait. | amdl would fail every song, exit 0, and leave a folder with only lyrics and a cover. |
| Catalog tests use hand-written answers in the API's shape, plus recorded answers in `testdata/live` without Apple's editorial notes. | Editorial prose has no place in the repo. |

## Telegram

| Decision | Why |
| --- | --- |
| One status message per download that the bot edits, with Cancel, Retry and Fetch missing, a confirmation before artist and label downloads, and album search by plain text. | One edited message replaces two separate replies per link. |
| The bot sends the status message before it queues the download. | A download that ends at once would reach `notify` before the message existed. |
| The editor keeps one edit per message in the send queue, and the edit reads the download's state when its turn comes. | A message never goes back to an older state. |

## Web UI

The [design guide](ui/design/README.md) covers themes, layout, controls and notifications.

| Decision | Why |
| --- | --- |
| Shared styles live in one `parts.css`, consolidating the design's separate stylesheets alongside `tokens.css` and `fonts.css`. Parts one component owns are scoped. | A scoped copy of `.key`, `.row`, or layout rules would repeat across components. |
| An open panel is `?open=`, the sign-in `?signin=1`, and the result type `?type=`. | A phone's back button closes them, and a link keeps its state. |
| Any `http` or `https` link goes to `/api/resolve`. | shelf knows its sources, and the UI shouldn't repeat that list. |
| Notices and table density are per-browser settings on Status. Notices default to Failures. | A failure needs a person, and phone and desktop may want different levels. |
| The fake source's covers are data URLs. | Any other host breaks the CSP. |
| Library opens at `/` and for unknown paths. | Library works in every configuration. |
| Library shows one button for the other list, Playlists or Albums. | Both lists gain a row of space. The desktop title bar leaves Search at full width, and the phone search row leaves room for the filter and Inbox above it. |
| Album lists and search results load the next page on scroll. Load more remains available when automatic paging stalls or the browser lacks `IntersectionObserver`. | After a failure the user can retry without repeated requests on scroll. |
| Desktop panels scroll under a fixed menu. Pages share keyboard shortcuts, Help and common field controls. | Users can navigate long lists without losing the menu or the current selection. |

## Tags

[tags.md](tags.md) describes how the tag editor works.

| Decision | Why |
| --- | --- |
| [Contract tests](tags.md#navidrome-contract) check how Navidrome reads a write. | Local tag readers can disagree with Navidrome about field mappings, split rules and album grouping. |
| Shelf edits tags directly. | Picard's HTTP interface cannot load files. |
| Each suggestion appears beside the field it changes. | Users can review one field at a time before saving. |
| All fields includes MusicBrainz IDs and other less common tags. | The main editor stays short while users can still inspect and change individual IDs. |
| The server picks one anchor release per album. Release-scoped fields show only its values, and Save refuses suggestions from two anchors. | Accepting fields one at a time could otherwise mix IDs from two releases. |
| shelf edits the whole library as long as shelf's UID owns the files and shares their group. | A write preserves each file's mode and group, and a non-root user can assign a file only to a group it belongs to. |
| Nothing changes after a download on its own. | Tag writes happen only when explicitly requested. |
| Delete removes the album's whole release folder, with every file in it, after a confirmation. When other albums share the folder, the confirmation names them and they go too. | A release folder holds the cover, `shelf.txt` and lyrics beside the audio, and a folder left half empty would still show in Navidrome. |
| Delete refuses a top folder, a folder with anything another UID owns or shelf can't write, and a folder a download works in. | A top folder holds a whole source's downloads. shelf never removes what isn't its own, and a download would write into the folder again. |
| A delete is a row in History, of kind `delete`, and nothing undoes it. Retention counts it as a save. | Keeps a record of what was removed; the files are gone so there is nothing to put back. |
| An album's source comes from the downloads' records by folder, then by folder name, then `shelf.txt`, then the source folder it sits in. The walk stores it on the album. | Finds albums that were moved between folders under the same name or downloaded before shelf tracked them. Stored on the album, it lets the list filter in SQL. |
| A source names its folder through the optional `source.Folderer`. | The library never knows which source it talks to, and a switched-off source still names its folder. |
| `00007_deletes.sql` builds `library_changes` again with foreign keys off, in one transaction on the write connection. | SQLite can't change a CHECK in place. With foreign keys on, dropping the old table would delete every change's files, runs and undos. |
| After a delete, shelf asks Navidrome for a scan and removes the folder's missing tracks through `/api/missing`, looking every 30 seconds up to ten times. It leaves them when `Scanner.PurgeMissing` is `always`. | Navidrome keeps a missing track, with its star and plays, until an admin removes it, and its API removes only tracks its scan marked missing. Navidrome then drops the empty album, as the contract test shows. |
| A delete forgets the folder's downloaded items, and the downloads keep their rows. | Otherwise a request for the deleted album would be skipped as already in the library. |
| Retagging keeps files in place. Delete removes a whole release folder. | Navidrome cannot track a move and a tag change in the same scan. |
| Checks report issues. Users choose fixes for individual albums or a run. | A check alone never changes a file. |
| The missing `RELEASEDATE` fix preserves the year Navidrome displays. Under the legacy date rule it copies `DATE` to `RELEASEDATE` and `ORIGINALDATE` to `DATE`. Otherwise it copies the release date supplied by `YEAR`, `©day` or `DATE`. | Adding `RELEASEDATE` alone can change the displayed year of a reissue. |
| Shelf flags a reissue when every track with an original date displays a later year. The user chooses which year to keep. | Later bonus tracks alone should never flag the whole album. |
| A cover edit changes the folder's `cover.*` and replaces the embedded front cover in files that have one. The folder keeps one `cover.*`. Delete removes both. Embedded art stops at 1000x1000. | Navidrome shows `cover.*` first, and `cover.jpg` hid a `cover.png` beside it. A track without embedded art shows the album's cover, so Shelf can leave those files untouched. FLAC drops a picture over 16 MiB without an error. The guide calls 1000x1000 plenty. |
| Save cover alone writes one undoable change and leaves tag edits staged. Apply to album and Delete wait for Save. | Users can discard a staged cover deletion or save artwork separately. |
| A cover change asks for confirmation if albums share the release folder. Undo and redo skip that prompt. | Navidrome uses the folder's cover for every album in it. |
| A replace leaves a disc folder's `cover.*`, unless ffmpeg can't decode it. Delete removes them all. | Navidrome 0.64.2 serves that file as the disc's art, and the release folder's cover outranks it for the album. After a Delete that missed them, Navidrome fell back to the first disc's cover. A damaged one left behind would keep `bad_cover` open after a repair. |
| The web app works out each Fix from the tracks and the suggestions. | An issue names a kind and its fields, and a Fix only stages edits for review, so the server has nothing to decide. Bulk runs have their own copy of the rules on the server, without the suggestions. |
| The browser keeps staged edits per album until reload. | Persisting drafts on the server would require conflict handling across sessions. |
| All fields edits the field when its key is the one a main row shows, and a raw key otherwise. | Two rows must never stage two edits on one tag. |
| Only Extended rows have a delete button. Emptying a Standard tag removes it. | The design shows a delete only on custom tags. |
| Esc leaves a field with its edit intact. R reverts the edit outside the field. | Users can leave typing mode to review a fix without losing it. |
| The transcode is a 256 kbps MP3 cached under `/data/library/transcodes`, capped at 256 MiB and 24 hours, and served with byte ranges and an ETag. The player asks for it only after the browser refuses a file. | Every browser plays MP3. Writing to a file gives the MP3 a Xing header, known length, and HTTP range support so the player can seek without re-running ffmpeg on each range request. |
| A tag that belongs to a single track, such as Title, Track, ISRC, a track ID, track gain or lyrics, is read-only with no track selected. A suggestion may still fill every track with its own ID. | Typing at album level would give every track the same value. |
| A multi-value tag has one input per value. Suggestions append a value except for Artists, Album artists and Release type, where they replace the list. | Navidrome's guide prefers `ARTISTS` and `ALBUMARTISTS` with one artist per value, and it never splits those. A single input with a separator breaks names that hold the separator. Adding loses nothing, and each value can be removed. |
| Adding a custom field whose key already has a row goes to that row. A new key Navidrome reads goes under Standard. | Two rows must never edit one tag. |
| The Library tab shows the amber lamp while a bulk run or an album upload works. | A run or a large upload can run in the background, while issues would light the lamp on nearly every album. |
| Phones show albums, checks, suggestions, main fields and album History. Custom fields, runs and global History require a desktop. | The phone layout shows one panel at a time. |
| [Album History](tags.md#history) opens at `/library/<id>?view=history`. It shows the action, author, time, outcome and changed fields. A Save from a proposal links to the Inbox. | Users can see who made a change and which fields an undo or redo skipped. |
| Album History shows only that album's files for a run. Undo run and Redo run affect the entire run. | A run is one undo step, so the control states how many albums it affects. |
| On phones, an open change stacks Before and After and keeps undo controls above the tab bar. | Both values stay readable at narrow widths. |
| Album History reads the original download through `GET /api/downloads?folder=` when available. | The web app can link the records without either module reading the other's tables. |
| On phones the Inbox links to album History while the album remains in the index. Otherwise it shows the change number. | Users can look up that number in global History on a desktop. |
| go-taglib reads and writes tags, and `Clear` is never used. Every write is read back. | On 249 tracks it read the same values as Navidrome on every shared key and lost nothing in a write. `Clear` drops every field not passed, and its write call ignores rejected keys. |
| shelf accepts TagLib's limits on formats the library doesn't hold. WMA refuses custom fields, multi-value writes and files with two pictures, and MP3 writes gain an ID3v1 copy of the tags. | go-taglib lost custom keys and reversed multi-value order in WMA, TagLib reorders WMA pictures on save, and go-taglib can't stop the ID3v1 copy. The library has no WMA or MP3 files. |
| Every write goes through a temp copy, a verify and a rename, for all of an album's files together. | A crash or a failed tag write must leave the originals whole. |
| Writes run on a `tags` queue, and ReplayGain and fingerprints on an `analysis` queue. `library` keeps scans. | A long run on `library`, whose one slot scans share, would hold back scans for new downloads. |
| A write updates every alias of a field that the file holds. | Navidrome takes the first alias of a single value, so `DISC` beats `DISCNUMBER`, and merges aliases of a multi-value tag, so a stale `ALBUM ARTIST` adds a second album artist. |
| A Save that moves only some of an album's tracks to a new Navidrome album ID asks first, and says the star and rating leave with them, even after an undo. | Navidrome moves the album's star and rating to the new album. Undo leaves them on neither album. shelf can't restore them, because they belong to each Navidrome user. |
| A Save that merges two albums says the first album's star and rating are lost when the other has its own. A Save that renames an album artist says their star and rating stay with the old name. | Both happen in Navidrome's scan, and shelf can't prevent them. An undo of an artist rename brings the star back. |
| On M4A files with Picard's lowercase atoms, `ORIGINALDATE` and `ORIGINALYEAR` are read-only. | go-taglib can neither change nor remove `----:com.apple.iTunes:originaldate`, and the uppercase atom it adds is read by nobody. This is one album of 13 files. |
| `.mp4` files are never audio to shelf. | The 10 in the library are amdl's animated artwork, and Navidrome skips them. |
| All fields separates Standard tags that Navidrome reads from Extended tags. | Users can see which edits will appear in Navidrome. |
| ReplayGain targets -18 LUFS. Shelf decodes each track once with ffmpeg `ebur128` and pools loudness blocks for album gain. | A single pass produces both track and album values on the same scale. |
| The field table is Navidrome's `mappings.yaml`, copied unchanged with a header naming the release. Format tables add the raw atoms TagLib renames, such as M4A's `©day` as `DATE`. | Navidrome reads by these aliases, so a copy can't drift from them. A newer release is a new copy and a diff to read. |
| A temp copy is `.shelf-tmp-<16 hex>` beside its file, and the sweep at start deletes only regular files with that name that shelf's UID owns, outside dot folders. | Navidrome skips dot files, a rename stays in one folder, and the name can't match anyone else's file. |
| The writer refuses symlinks and files with more than one hard link, and gives a temp copy the original's mode and group. | A rename would replace the link and split the hard link. The census found neither in the library. |
| Tests that check audio through ffmpeg skip where ffmpeg is missing. The FLAC tests never need it. | The image and the dev machines have ffmpeg. CI's runner may not. |
| The index groups tracks by Navidrome album ID within a release folder. Disc folders such as `CD 2` belong to the parent folder. | The grouping follows Navidrome's settings and keeps separate release folders distinct. |
| The navidrome module reads Navidrome's tag settings from `GET /api/config/` at each walk, keeps the last answer, and caches its native admin JWT across `Config` and `RemoveMissing` calls (adopting `X-Nd-Authorization` refreshes and re-authenticating once on 401). New settings make the index read every file again. | Navidrome's split rules and album ID settings decide what Navidrome shows without TOML parsing or a new mount, and reusing the session token stays below Navidrome's `/auth/login` rate limit during rapid walks and delete retries. |
| shelf judges an artist split by the MusicBrainz artist IDs. Their number must match the number of artists Navidrome splits. Without IDs there is no check. | The IDs are the only evidence of the intended artists that shelf has offline. |
| The index walks at start, every 15 minutes, after each finished download and on request. An opened album always reads its files again. | A walk reads only changed files, and the editor never works from what the index read. |
| The index keeps facts, about 1 KB a file, and no tags. | An opened album reads its files anyway. Tags with lyrics would make the database, and its 14 daily copies, many times larger. |
| The index stores each album's distinct genres in `library_albums.genres` (`00013_genres.sql`) with tag casing preserved after Navidrome splitting, and serves counts, active genre separators, and readiness from `GET /api/library/genres`. | Library and Inbox genre editors read these counts and separators for autocomplete and per-segment typo checks without scanning files on disk or flagging genres during an upgrade before the first walk finishes. |
| shelf matches `.ndignore` files with `go-gitignore` on a per-folder stack, as Navidrome's `IgnoreChecker` does, and still reads `shelf.txt` in non-ignored folders. | Using Navidrome's library and stack rules keeps album, track, and cover counts equal without drifting on matcher quirks. Exempting `shelf.txt` keeps a `*.txt` rule from hiding shelf's own provenance files. |
| The audio endpoint serves the file as it is, and `?transcode=1` serves a cached 256 kbps MP3 with byte ranges for browsers that can't play a format. | Browsers play FLAC. The UI knows what it can play, and caching the MP3 gives browsers length and range support for seeking. |
| A Save is checked against the files when it is asked for, runs as a `library.write` job, and is checked again there. The job's payload names only the change, whose row holds the edits. | The editor learns of a conflict at once, a phone that drops its connection can't cut a write off, and payloads stop at 64 KiB. |
| A Save that splits, merges or renames album artists answers 409 until its `confirm` names each of them. | A confirmation given for one warning can't let another through. |
| A source names each folder it writes in through `source.Reporter.Working`. Qobuz names its work folder and both names it ends with, and Apple Music names its whole folder. | `downloads.folder` is written only after a download, Qobuz renames the album folder while it runs, and amdl names its folders only when it ends. |
| Undo and redo compare each tag with its recorded value before restoring it. Shelf saves complete tag maps. | This preserves later edits by other tools and restores keys added or removed by a Save. |
| The MusicBrainz release IDs undo and redo as one group. | Restoring some of them could leave a file with IDs from two releases. |
| An undo or redo is checked and confirmed as a Save is. | Putting tracks back moves stars between Navidrome albums too. |
| At 05:15 Shelf keeps the newest 1,000 saves, uploads and deletions. Retention and Clear history preserve saves with pending undo or redo work. | Removing the original save would also remove its queued undo or redo. |
| A cover edit names every track, and its cover files are written only after every audio file was replaced, the new file before the old ones go. | It may change each file, and a failure never leaves the folder without a cover. |
| The cover store under `/data` keeps uploads and every cover a change replaces, named by hash, in any format. | Undo needs the old bytes, and a damaged cover is still the one to put back. |
| shelf scales embedded covers down with its own area average, in the image's own format. | Downscaling needs only the standard library, so shelf takes on no new dependency for it. |
| Cover endpoints downscale on `?size=` into four fixed buckets (128, 256, 512, 1024 pixels) within a 64-megapixel decode budget, cache thumbnails in memory (32 MiB) and under `/data/library/thumbs` (256 MiB, 30 days) with singleflight and bounded concurrency, and send immutable cache headers when `?v=` matches the live `cover_v` fingerprint. | Real library covers reach 20 MiB each. Serving raw files for 44 to 72 pixel list cells saturates reverse tunnels and browser decoders, while capping decoded pixels prevents a compressed cover from exhausting memory. Fingerprinting cover metadata lets browsers cache thumbnails for a year with no roundtrips and pick up replacements at once. |
| `tagio` reads tags and audio properties concurrently, prefetches multi-track reads in parallel, and caches parsed `File` values by `(dev, ino, size, mtime, ctime)` when `ctime` is older than 2 seconds. shelf memoizes `bad_cover` ffmpeg verdicts by `(ffmpeg, hash)` and folder-file stat. | TagLib runs in WebAssembly and instantiates a module per call. Parallel cold reads and steady-state caching avoid repeating WebAssembly and ffmpeg work. The 2-second `ctime` guard still catches same-tick retags that restore `mtime`. |
| shelf gzip-compresses responses of 1 KiB or more except SSE streams and already-compressed media, and adds weak `ETag` and `304` to embedded UI files. | Without compression, large JSON lists and UI bundles travel uncompressed over reverse tunnels. Weak `ETag` lets unhashed files such as `index.html` and fonts revalidate without transferring bodies again. |
| The SQLite read pool scales with CPU count (4 to 16 connections) with matching idle connections, a 16 MiB per-connection page cache, and an in-memory temp store. | A fixed 4-connection pool with Go's default 2 idle connections dropped cached SQLite pages under concurrent cover and API traffic. |
| Proposal lists read records in groups. The Inbox reuses the preview in the proposal response. Only Status probes MusicBrainz. | These choices avoid repeated album reads and keep unrelated pages independent of MusicBrainz response times. |
| `bad_cover` is found when an album opens, by ffmpeg. Repair stages a cover and writes nothing. | The walk reads no picture bytes. A Fix only stages edits for review. |
| Modules raise a route's body limit through `module.BodyLimiter`. | The platform's 1 MiB limit runs before routing would let a route raise it. |
| A run is a change at the head with a child change per album. | History, retention and undo already work on changes, so a run stays one row and one undo step. A single change over all albums would need temp copies of the whole selection at once. |
| A run's fixes use only what the files hold, and ask no service. | Nobody reads each album before it writes. A wrong MusicBrainz match on an unread album is worse than a tag left alone, and the preview can show what will happen. |
| A run leaves a tie in `values_differ` alone, and doesn't offer `missing_tag`, `two_releases` or `artist_split`. | No rule can tell which value is right, and those three Fixes are only suggestions. |
| A run skips splits, merges and album artist renames that need confirmation. | These changes can lose stars or ratings. Users review them one album at a time. |
| One run works at a time. | Two would take turns on the `tags` queue and double the wait of a Save. |
| A run plans each album when its turn comes, not at Start. | A run can take hours, and files change meanwhile. Planning late means no revision goes stale in between. |
| A run asks for one walk and one scan when it ends. | One per album would keep Navidrome scanning for hours. The 15-minute walk still runs. |
| ReplayGain's analysis works ahead of the writes on its own job, and stores results by the hash of the audio. | A decode takes far longer than a write, and a 12-hour run can be cut off. A retag keeps the hash, so nothing decodes twice. |
| A track keeps its loudness blocks as a histogram in 0.1 LU bins. | Whole blocks take 12 KB a track. Bins move a result by under 0.01 LU, and the album's gain still needs the blocks. |
| AcoustID runs as a job when the text lookups found nothing, and the editor asks again when it ends. | `fpcalc` takes seconds a track, and an album must open at once. It stays off without `SHELF_ACOUSTID_KEY`. |
| A deferred job takes in a follow-up that coalesced while it ran. | Defer puts a job back to never having started, and only one such job may hold a coalescing key. The requeue failed on the index, and left the job `running` with nothing behind it. |
| A bulk run has no nightly limit. Its preview shows the files and GB touched, and the user sizes each run. | Nothing runs automatically, and users can size each batch to fit their backup bandwidth and storage. |
| A pasted release ID takes precedence over embedded IDs, barcodes, ISRCs and search results. | Until Save, the files still name the previous release. |
| A release named by ID, pasted or in the files, stays the anchor when it fails the threshold, and then suggests nothing. A release found by barcode, ISRC or search must pass. | An explicit ID fixes the anchor. Searching for another release would offer IDs the files don't name. |
| A release passes with the album's number of tracks, each within 10 seconds of the release's length and 3 seconds on average. | Editions differ by tracks or by seconds of silence, and a remaster within a second or two is still the same tracklist. |
| A Save refuses edits that name two anchors, and a track that would keep another release's album ID beside the anchor's fields. Only release fields carry an anchor, and typed values never do. | Release fields are what mixes two releases. A title from another edition mixes nothing, so it needs no rule. |
| Without a matched anchor, a release field shows the most confident value, from a catalog or `shelf.txt`. | 12% of tracks have no MusicBrainz ID, and a catalog's label and UPC still help there. |
| Confidence is 1 − (1 − p1)(1 − p2)… over the sources that give a value, each with a base p from a table in [tags.md](tags.md#sources), shown from 1% to 99%. | Agreement between sources raises confidence. |
| File and folder names suggest a field only where the tracks lack it. | Names are cut and cleaned copies of the tags, so where a tag exists a name only offers a worse version. |
| A catalog reads the album its own `shelf.txt` block names, and searches otherwise. | The download's ID is certain, and a search can find another edition. |
| Lyrics are asked per track, when the editor opens them, not with the album. | In a test LRCLIB answered 503 or timed out after 15 seconds on 8 of 10 tracks, which held the album's other suggestions for 30 seconds. One opening also shouldn't make 20 calls to a free service. |
| shelf stores a lookup for 30 days, a "not found" for a day, and a failure not at all. | Releases change little, new ones appear daily, and the next opening should try a failed service again. |
| Suggested covers reach the editor through `/api/library/remote/{id}`, by an ID shelf gave out. | The CSP stays `'self'`, and shelf never fetches a URL the browser chose. |
| MusicBrainz tests use answers written by hand in the API's shape, with made-up IDs, checked once against real answers. | MusicBrainz answered "busy" while the tests were written, and made-up IDs can't be mistaken for real data. |
| The ISRC way uses a recording search by `isrc:`, not the ISRC lookup. | The lookup's JSON leaves out releases, even with `inc=releases`. |
| Suggestions don't use `SHELF_PROXY_URL`. | MusicBrainz, the Cover Art Archive and LRCLIB need no account and serve every country. |
| MusicBrainz 503 retries wait at least `Retry-After` (up to 6 seconds) plus jitter on base pauses of 1, 1.2, 2.7 and 4.7 seconds, while Cover Art Archive retries twice after 1 and 2 seconds. `Ping` retries a 503 twice after 1 and 1.2 seconds, and the Status probe caches failures for 10 seconds instead of 30. | MusicBrainz's global `ws/2` rate limit resets every 2 seconds. Fixed 2- and 4-second retries landed back in the exhausted end of each window, and a zero-retry `Ping` kept Status amber for 30 seconds during normal global traffic. Separate archive retries limit how long Cover Art Archive overload delays tag suggestions. |

## Deployment

| Decision | Why |
| --- | --- |
| `shelf-wrapper` runs in a separate optional container with its own data folder and optional `--device-info`. | `wrapper-lite` is amd64-only, needs privileges, and derives the device ID from the Apple ID, so running another instance on the same account requires a separate folder and device ID. |
| `shelf` and `shelf-wrapper` release on the same version tags. | They share the control API's types. |
| Pushing a `vX.Y.Z` git tag publishes `ghcr.io/tikhonp/shelf` (`linux/amd64`, `linux/arm64`), `ghcr.io/tikhonp/shelf-wrapper` (`linux/amd64`), and a GitHub Release with container image notes and generated release notes, without prebuilt binaries. | Gives self-hosters versioned container images without building or signing standalone release binaries. Stable semver tags advance `:v<major>.<minor>`, `:v<major>`, and `:latest` only when highest in that scope, while branch pushes publish `:<branch>` and `:<sha>`. |
| The container runs as UID `10001:10001` with umask `022` by default, and users can override `user:` in Compose. | Avoids running as root while keeping created files world-readable for a read-only Navidrome mount. |
| `SHELF_IP_HEADER` defaults to `x-forwarded-for` (also accepts `x-real-ip` and `none`), trusting headers only when the TCP peer is loopback, link-local, or private. `x-real-ip` checks the peer itself rather than Echo's `ExtractIPFromRealIPHeader`. | Behind a reverse proxy or tunnel, Echo v5's default `RemoteAddr` logs only the proxy container IP. Trusting private peers works across Docker bridges and localhost proxies without pinning custom subnets, while ignoring headers from public internet peers. Echo's `ExtractIPFromRealIPHeader` checks the header's own IP rather than the peer, so a public client behind a proxy would fall back to the proxy's IP. |


## Library agents

| Decision | Why |
| --- | --- |
| Agents are off by default and independent of account sign-in. | Enabling Shelf accounts alone grants no external agent access. |
| External agents connect through scoped tokens on a separate API prefix. Bearer credentials fail on every ordinary API route. | Reading metadata and proposing work must never grant permission to accept or write library changes. |
| The first version proposes tags and artwork. Every selected write requires human acceptance in Shelf. | This is the confirmed initial scope. |
| Agent proposals are persistent server-side drafts with immutable revisions, separate from the editor's browser-only staged edits. | A fresh agent session and another reviewer must see the same pending work. |
| Users can edit values and accept or decline individual operations. The existing library Save checks validate subsets. | Field review needs the same alias, anchor, format and confirmation rules as ordinary editing. |
| The Inbox accepts one proposal at a time. | Each acceptance applies to a reviewed set of fields and files. |
| Acceptance covers an exact selected diff and confirmations. It may use a newer file revision only while every reviewed effect remains identical. | An unrelated accepted field should not invalidate the remaining review. The library writer still checks revisions when the queued change runs. |
| Proposal Details opens on grouped Fields. Brief holds the agent's explanation, Files shows the selected preview or a completed acceptance's snapshot, and Talkback keeps the review history. Reviewers acknowledge a changed preview in Files. | The review bar stays visible while each tab scrolls. The file diff stays tied to the exact selection or recorded acceptance. |
| An acceptance, its decisions and its library change/job commit in one transaction. Request IDs make repeats idempotent. | Crashes and network retries must not duplicate writes or leave accepted work without its job. |
| Reviewers can retry failed acceptances with zero files written and partial acceptances, unless they are undone, expired, or from an ordinary Save. | Re-planning against the live files writes only the remaining unwritten files and leaves already-written files untouched. Operations whose files already match need no retry and satisfy dependencies. |
| Ordinary Saves accept proposal tag operations only after writing their exact values on every target file. Agents reconcile retained Save records through the library port. | Clicking a suggestion stages an ordinary edit. A durable cursor recovers missed events without reading the library's tables. |
| Clear and retention have the agents module catch up before they delete, and delete only through the cursor it returns. A failure or a 10-second timeout deletes nothing. | A Clear right after a Save must not lose the proposal operations that Save accepts. The catch-up is local database work, so no Save has to stay in the history for minutes. Keeping the history on failure loses no decision, and the user can retry. |
| Agents share library preferences and learning progress. Users can correct or delete preferences. | A replacement agent can use previous feedback. Every proposal still needs approval. |
| Manual-tag learning reads existing history. Proposal feedback has its own durable feed. | The agent can learn tagging behavior without recording general UI activity. |
| Proposal artwork uses validated bytes or existing offers, with cover-store pins. | Arbitrary agent URLs must not trigger server fetches, and pending reviews must outlive upload cleanup. |
| With Shelf accounts enabled, a reverse proxy needs no agent rule. Shelf checks scoped tokens on the agent prefix, sessions everywhere else, and rejects ambiguous paths. | Deployments using reverse-proxy basic auth instead must exempt only `/api/agent/` and never give an agent a gateway password, which would also open ordinary writes. |
| A new connection's setup prompt holds its token, and Shelf shows it once. | One paste starts an agent. Shelf keeps only the hash, so the UI never shows the prompt again. The setup endpoint's copy names `SHELF_AGENT_TOKEN`. |
| An agent that lost its token gets a new one for the same connection, and the old one stops working. | Storing the token to show again would break the hash-only rule, and revoking and connecting again would split the agent's proposals across two connections. |
| A new connection gets every permission, and its rockers stay closed until Choose. | Keeps the Connect form short while still allowing restricted scopes. |
| `POST /runs` lists only the calling connection's outstanding work. | The prompt has an agent answer only its own proposals, and the lists stay short. |
| The built-in agent setup prompt keeps only Shelf's API contract, Navidrome tagging rules, and rule-learning workflow. | Each self-hoster develops their own tagging rules in Memory instead of inheriting fixed preferences. |
| Agent throttling uses four environment variables: `SHELF_AGENT_DAILY_PROPOSALS`, `SHELF_AGENT_DAILY_LOOKUPS`, `SHELF_AGENT_MAX_PENDING`, and `SHELF_AGENT_RATE_LIMIT`. Request burst is three times the rate limit, cover offers share the daily lookup budget, and internal storage and shape caps stay fixed constants (500 MiB daily cover upload bytes, 2,000 daily runs, 50 agent revisions and 100 agent comments per proposal). | Four settings bound inbox backlog, daily proposal output, external service lookups, and API request rate without per-endpoint quota sprawl or dynamic schema bounds, while fixed internal ceilings keep disk and database growth bounded. |

## Album uploads

| Decision | Why |
| --- | --- |
| Album uploads live in the `library` module under `SHELF_UPLOAD_DIR`, which defaults to `uploads`, whether `SHELF_DOWNLOADS_ENABLED` is `true` or `false`. | Users running Shelf for tagging without Qobuz or Apple Music still need to upload albums from elsewhere. |
| Uploads send 8 MiB raw chunks in order into a dot-prefixed staging folder on `/music` and fall back to 1 MiB on HTTP 413. Finish publishes the folder with an exclusive directory rename. | Lossless albums reach hundreds of megabytes or gigabytes and exceed common reverse-proxy request limits. Staging on `/music` keeps the publish atomic and hidden from Navidrome and index walks until verified. |
| Single `.zip` archives use the same chunked session. The server extracts them with Go's `archive/zip` and unwraps a single shared top folder. | Bandcamp and other stores deliver albums as `.zip` files, and mobile browsers pick `.zip` files more reliably than folders. |
| Shelf keeps all non-system files and one-level subfolders such as `CD 1`, `Bonus`, and `Scans`. It skips OS metadata, `.mp4`, `shelf.txt`, and `.ndignore`, and renames a single root JPEG or PNG to `cover.jpg` or `cover.png` when no standard cover exists. | Users keep rip logs, CUE sheets, and scans with their albums. Without renaming, cover files such as `Album.jpeg` stay hidden in Navidrome. |
| Uploads appear in History as non-undoable `upload` changes (`00014_uploads.sql`) and receive the `Upload` source in Library without a `source.Registry` entry. | Uploaded albums stay filterable by source and show their author in album and global History without adding entries to Search or Downloads. |

## First account from the web UI

UI setup is enabled by default while no accounts exist. Anyone who reaches a fresh install first can create its account. `SHELF_AUTH_SETUP_UI=false` leaves account creation to `shelf manage users add`. Account creation and its session share one write transaction so concurrent requests cannot both succeed.

## Passwords from standard input

`shelf manage users add` and `set-password` accept `--password-stdin` for scripts. They read one line and reject additional lines to prevent accidental changes to the password. Passwords never appear in command arguments.
