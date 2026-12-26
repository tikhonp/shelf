# Manual checklist

Use a [test deployment](deployment.md) with a separate music folder and Navidrome instance. Some checks delete files, reset accounts or restart containers. Use a phone and a desktop browser. Run `make contract` for the separate [automated Navidrome checks](tags.md#navidrome-contract).

## Library with downloads off

Start with `SHELF_DOWNLOADS_ENABLED=false`. Check that Search and Downloads are hidden, along with the source, Telegram and Notices cards on Status. The download, catalog, Telegram and wrapper routes should return 404. Verify that tag editing, uploads, Navidrome scans and `/api/events` still work.

- **Permissions.** New folders are `0755`, files `0644`, owned by the configured user, and visible in Navidrome.
- **Backups.** A daily database backup appears in `/data/backups`.
- **Library index.** `GET /api/library/index` shows `ready`, `rules: navidrome`, no `error`, and counts matching Navidrome's songs and albums. No files are modified by a walk. Tracks play in the browser.
- **Tag editing and covers.** `locked: 0` and all top folders `writable`. Star an album in Navidrome, rename it via API/UI, verify star and play count move to the new ID, then undo. Replace and undo a cover. No `.shelf-tmp-` files remain.
- **Editor UI (desktop and phone).** Apply Fix on `no_releasedate` and verify Navidrome keeps the year. Rename album artist with confirmation. Save cover alone while keeping staged tag edits. Edit from suggestions on phone and play a track.
- **Bulk runs and AcoustID.** Select 20 albums with `no_releasedate`, run the fix and ReplayGain, verify single Saves still fit between slices, restart mid-run, verify Navidrome gains and single History row, then undo. Verify AcoustID finds an anchor for an album MusicBrainz misses by text.

## Smart playlists

1. With downloads off, open Playlists and create Forgotten favorites from [the example](smart-playlists.md#example). Check the private default, editable filename, note about personal rules, `.nsp` preview and export. Verify the file appears only after Save and the first admin sees the expected tracks in Navidrome.
2. Change a nested rule and save again. Verify the same playlist updates after a scan. Check that the owner, visibility, comment and name stay unchanged. Import an export, review visibility, then save it as a new file.
3. Edit the same file in another window. Keep the stale draft, cancel Save a copy, then export or reload. Try leaving with invalid rules and check that Save returns focus to the offending field. Try a read-only file and verify its original export.
4. Disable the Navidrome connection and save. Check the manual scan message. Simulate a failed scan request and a file conflict. Choose **Retry scan**. Check for "Requesting scan…" and verify that the file and conflicting draft stay intact.
5. Check Day and Night on a narrow desktop and at 320 and 390 px with downloads and Inbox enabled. Check list scroll, selections, focus, group navigation, the phone dock, Save, confirmation dialogs and keyboard help. Save a file with a 240-character name. Return to the list and check that you can open a file while the save notice is visible.
6. With a failed scan request, return to the list in landscape at 667 by 375 and 844 by 390 pixels. Scroll to the bottom. Check that you can read the message and choose **Retry scan**.
7. Scroll several screens down the album list until the first visible album is partly cut off. Open **Playlists** and return with **Albums**. Repeat with the browser's Back button. The same album should stay in the same position on a phone and at both desktop row densities.

## Downloads

Set `SHELF_DOWNLOADS_ENABLED=true` and check that earlier download history reappears. Configure the sources and bot you want to test. Apple Music sign-in requires the wrapper and access to a two-factor code.

- **Status.** Every part is healthy and Apple Music shows the storefront.
- **Apple Music sign-in.** Sign in from Status. Enter the correct code and verify that sign-in succeeds. Try again without entering a code and verify that the prompt expires after 60 seconds.
- **Search.** Search Qobuz and Apple Music for albums, tracks, artists, and playlists. Open album, artist, and playlist panels.
- **Downloads and scan.** Download a Qobuz album and an Apple Music album together. Progress updates live, filenames, release folders and tags match the source settings, and Navidrome scans once about 30 seconds after the second finishes.
- **Links.** Paste Qobuz (`play`, `open`, `www`, `/interpreter/`, `/playlists/`, `/label/.../download-streaming-albums/`) and Apple Music (album, song, `?i=`, playlist, artist) links. Music video links return the refusal message.
- **Cancel, retry, restart.** Cancel a running download, retry a failed one, and restart the container mid-download. Check that the download resumes.
- **Duplicates and force.** Re-requesting a downloaded album skips it. Force finishes `done` with all tracks `skipped`. Delete one track and force again to fetch only that track.
- **Imported history.** An album downloaded by the old bot is skipped.
- **Telegram.** Links send an edited status message with cover, Cancel, Retry, and Fetch missing. Artist links confirm first. Plain text searches albums. `/queue` lists active items. Unlisted users are refused. Container restarts keep status messages updating.
- **Provenance.** Every finished release folder gets a `shelf.txt`, and a second download appends a new block.
- **Delete.** Delete a test download from Library (confirming shared-folder warnings if applicable). Folder disappears from `/music`, album leaves Navidrome with no Missing Files, History records it, and re-requesting downloads it again.
- **Album sources.** `/` opens Library. Filter menu lists Qobuz, Apple Music, and No known source. Downloaded albums link to their download and `shelf.txt` page.

## Optional accounts

- With `SHELF_AUTH_PROVIDER=none`, verify that Shelf opens without a sign-in prompt and hides account controls.
- With `SHELF_AUTH_PROVIDER=simple` and HTTPS `SHELF_PUBLIC_URL`, logged-out API, media, logs, and events return 401.
- Check password validation during first-account setup. With `SHELF_AUTH_SETUP_UI=false`, check that the page shows the CLI command.
- Case-sensitive usernames work.
- Add, rename, and remove passkeys on desktop and phone. Canceling browser prompt keeps password login available. Removing a passkey or changing password ends all sessions.
- CLI password and passkey resets close open event/log streams within 30 seconds.
- Expired session preserves staged edits for the same account and reloads for a different account.
- Save as one user and undo as another. Verify both authors in History before and after account deletion.

## Optional agents and Inbox

- Toggle `SHELF_AGENT_ENABLED=true` and `false`. Check that Inbox and Agents appear only when enabled and that their data persists.
- Create a connection, copy the one-time setup prompt (Done warns if not copied), and verify that the secret never reappears.
- Run an external agent to read memory and create tag and artwork proposals without modifying files.
- Edit a proposed value, accept one field, and verify History links to the proposal.
- Modify a reviewed field externally and confirm Shelf requires another review. Modify an unrelated field and confirm you can accept the unchanged preview.
- Decline selected/all fields, send comment and Ask for changes replies, verify dependency rockers move together, and confirm the agent reads feedback on its next run.
- In Library, choose a suggestion from a proposal and press Save. Clear history immediately and check that Inbox shows Written.
- Edit/delete learned preferences and verify tombstones and atomic version checks.
- Revoke a connection (or delete its creating account) and verify requests fail.
- Verify agent tokens cannot call ordinary write routes, cookies cannot call agent routes, and traversal paths (`/api/agent/v1/../../library/albums/1/save`, literal or encoded) are rejected.

## Album History and tag editor

- **Album History.** Desktop History cap opens `/library/<id>?view=history` with relative times, full date on hover, Undo run showing only that album's files, and Download row at the bottom. Phone opens History page with Undo in the bottom slot and Inbox deep-links.
- **Multi-value fields and Release type.** Artists, Album artists, and Release type appear in main rows on desktop and phone. MusicBrainz credits replace artist/type lists while Genre adds. Filter menu counts Release types.
- **Rivals and split suggestions.** Taking one suggestion on a single-value field folds rivals into one chip before and after Save. Split `ARTIST` without `ARTISTS` shows "Navidrome's split" at 50%.
- **Infinite scroll and formats.** Long lists load pages on scroll without duplicates. Albums offer only the lowest lossless format covering their quality.
- **Desktop navigation.** `Shift` with Left or Right arrow and `P` chords (`P L`, `P I`, `P M`, `P S`, `P D`, `P T`, or `P` with a tab position) switch between enabled pages. `?` and `G` open, switch between, and close the Help sheet. Every desktop page scrolls inside its windows without outer page scroll and keeps the menubar on one row down to 720px.
- **Genres.** Genre inputs suggest library genres, flag new genres and typos per segment, and keep the caret on replaced segments.
- **Inbox search.** Search matches folded Unicode text across titles, artists, folders, and operation values.

## Album uploads

- **Desktop and phone entry.** With `SHELF_DOWNLOADS_ENABLED=false` and `true`, upload an album folder on desktop using both the Upload picker and drag-and-drop onto Library, and upload audio files and a `.zip` archive on both desktop and phone.
- **Cover promotion and subfolders.** Upload an album with one root JPEG or PNG named something other than `cover.*` and disc subfolders such as `CD 1` and `CD 2`. Verify the cover promotes to `cover.jpg` or `cover.png`, the disc folders stay intact, and Navidrome shows the album and cover after one scan.
- **Reverse proxy, cancel, and History.** Upload a large `.zip` archive behind the reverse proxy so `/finish` stays open through extraction without a 413 or proxy timeout. Cancel an in-flight upload and confirm its `.shelf-upload-*` staging folder disappears. Verify finished uploads appear in History, cannot be undone, and match the `Upload` entry in the Sources filter.
- **Delete and restart cleanup.** Delete the test upload from Library and confirm the folder leaves `SHELF_UPLOAD_DIR` and Navidrome drops it. Verify no `.shelf-upload-*` folders remain after a container restart.
