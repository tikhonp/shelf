# Smart playlists from .nsp files

Design proposal for [Shelf issue #1](https://github.com/tikhonp/shelf/issues/1). No runtime changes yet.

[Open the interactive design board](../ui/design/boards/smart-playlists.html) in a browser. It opens with one pending change to a sample file. All changes stay in memory. Refresh to start over.

- Switch the nested group from Any to All, then select **.nsp** to see how the file changes.
- Choose **Phone** and tap a rule to change its field, comparison or value.
- Choose **File changed** and **Save a copy**. Review the new file's visibility before saving.
- With a pending change, choose **Scan queue failed**, then **Save** and **Retry scan**.

The board shows a subset of fields and values, with up to two nested levels. It simulates file and scan outcomes. Switching files or starting a new one can discard pending edits on the board. The full Library shell, search, import, export, editable filenames, navigation guards and disk access belong to the implementation.

## What users can do

Open **Library → Playlists**, choose **New**, and build a playlist such as Forgotten favorites. Include tracks the owner has not played in the last 60 days if they rated the track above three or marked it Loved. Sort by last played, oldest first, and keep up to 50. Inspect the file before saving.

```json
{
  "name": "Forgotten favorites",
  "public": false,
  "all": [
    { "notInTheLast": { "lastPlayed": 60 } },
    { "any": [
      { "gt": { "rating": 3 } },
      { "is": { "loved": true } }
    ] }
  ],
  "sort": "lastPlayed",
  "order": "asc",
  "limit": 50
}
```

Shelf writes one file, then requests a Navidrome scan when configured. Reopen the file later to change the rules. Users can also open a local .nsp file as an unsaved draft, export a draft without saving it, or save a separate copy. Downloads and external agents can stay off.

The file is the record of the rules. Navidrome owns evaluation, membership and listening history. Keep direct playlist API writes, track previews, file rename and deletion, an editable JSON pane, and persistent undo out of the first release. No playlist table, index walk or background watcher is needed. A file on its own does not back up a user's ratings, plays or Navidrome account.

## How Navidrome changes the design

- Show a **Check import settings** note in the editor. Ask the user to confirm the folder is visible under Navidrome's music mount, `AutoImportPlaylists` is enabled, `PlaylistsPath` includes the folder, ignore rules allow the file and the playlist's own Auto-import switch is on. These are manual checks in this release. Shelf cannot infer them from scan status. It lists files even when Navidrome is offline.
- Navidrome assigns a new file import to the first admin. Ratings, Loved and play history depend on the owner. Show this for personal rules and sorts. Changing the owner happens in Navidrome. Shelf accounts share access to the files, including definitions marked private.
- Navidrome finds an existing import by path. In 0.64.2 and 0.66.0 a synced reimport keeps the existing name, comment, owner and visibility while updating rules. Set name, optional comment and visibility under **First import** on creation. Start New, Import and Save a copy with explicit `public: false`, even for public originals. Show any change from the original visibility and require the user to select Public to share. For a blank new name, omit the key and show the filename stem. Show these as file values on existing files, with a note to change live properties in Navidrome. Preserve absent keys and values on edit. Keep the filename fixed. Review a local import's visibility before creating a new file.
- The parser in 0.66.0 reads up to 100 KiB and accepts comments. Enforce the limit in bytes on input and serialized output. Keep the optional `comment` property editable on creation. Treat JSON comments in the source as read-only so a save cannot erase them.

References include the [Navidrome guide](https://www.navidrome.org/docs/usage/features/smart-playlists/), [configuration options](https://www.navidrome.org/docs/usage/configuration/options/), [0.64.2 importer](https://github.com/navidrome/navidrome/blob/v0.64.2/core/playlists/import.go), [0.66.0 importer](https://github.com/navidrome/navidrome/blob/v0.66.0/core/playlists/import.go), [file parser](https://github.com/navidrome/navidrome/blob/v0.66.0/core/playlists/parse_nsp.go) and [criteria parser](https://github.com/navidrome/navidrome/blob/v0.66.0/model/criteria/criteria.go). Confirm the behavior in the scratch Navidrome before release.

## Interaction design

**Navigation.** Place an Albums / Playlists switch inside the list body below the title bar. Keep the existing main tabs, shortcuts and phone dock. Keep album actions in Albums. Use `/library/playlists`, `/library/playlists/new` and `/library/playlists/:id`. Restore each list's query, selection and scroll position on return. The routes sit beside the existing numeric album route. Give playlists their own page and store so album shortcuts and draft state stay separate.

**List.** Show New and Import, the folder, a search field and a two-line row for each file. Show the file name under the playlist name, using the stem if the name is absent. Two files can share a title. Show Locked, Unsupported or Invalid in words beside a lamp. Never invent a match count. If the folder does not exist, offer New and Import without creating it on a read. Distinguish an empty folder, a permission failure and no search results.

**Desktop.** Use the existing independently scrolling list and editor windows, with the Save bar fixed at the foot of the editor. At narrow desktop widths collapse the list to a back action if necessary. Keep name and filename visible above the rules. Each group has a labeled All / Any switch, Rule and Group actions and a remove action for nested groups. Rows have field, operator, typed value and remove controls. Confirm removal of a populated group. Use indentation and a border to show scope. Stop indenting when space runs out and offer a focused group with a breadcrumb. Keep sort, order and optional track limit below the root group. Random hides or disables order and omits it from the output.

**Phone.** Below 720 px, show one window at a time. Open a file from the list, tap a sentence to edit its rule and use Done to collapse it. Show meaningful labels for repeated controls. Open deeper groups in the same window with a path back to their parent. Keep Save and Revert in the slot above the dock, with one slot at a time. A confirmation takes priority over conflict or retry actions, which take priority over Save. Use the existing focus trap for confirmations. Test at 320 and 390 px with downloads and Inbox enabled. Use at least 44 px hit targets and 16 px inputs.

**Draft.** Add rules inside the selected group. Show inline errors at the offending control and open the group path and expand the first invalid rule before focusing its error on Save. Let users fix an empty group or remove it. Show the exact proposed output under **.nsp** and offer Export there. For unchanged files offer the original bytes. Show when formatting will change. On Revert restore the loaded snapshot. On navigation with pending edits offer Keep editing, Discard and Save. If validation, conflict resolution or writing fails, cancel navigation and retain the draft. After publication retain any scan warning even when leaving. Use [Inbox’s route update, leave and tab close guards](../../web/src/pages/InboxPage.vue) alongside the upload warning. Use the existing list keys, focus rings, Day and Night colors and screen-reader status announcements. Typing in a field must never trigger list shortcuts. Give playlists their own [shortcut help](../../web/src/lib/keys.ts). Use arrows and Enter in the list, Ctrl or Cmd+S to save and Escape to dismiss a prompt, close a rule or go back through the draft guard, in that order.

| Outcome | User sees | Next action |
| --- | --- | --- |
| File saved and scan requested | File saved. Scan queued. | Return to list or continue editing. |
| No Navidrome connection configured | File saved. Scan in Navidrome to import it. | Export or scan separately. |
| Queue request failed after publication | File saved. Could not queue a scan. | Retry scan only through the existing scan route. |
| Another editor changed or removed the file | File changed on disk or File no longer exists | Keep the draft. Reload with confirmation when available, export or save a copy. Canceling a copy restores the original draft and conflict. |
| Name collision on creation | A file with this name already exists. | Choose another filename. Never replace on create. |
| Invalid, unsupported or locked file | A precise reason and the filename | Show safe read-only content and original export within limits. Allow a copy only for a valid supported draft. |
| Write failed before publication | File not saved and a specific reason | Keep the draft and the original. Retry or export. |

## Implementation sequence

### 1. Prove import and reimport

Extend [the Navidrome contract](../../internal/modules/library/contract_test.go) and [its script](../../scripts/contract.sh) with a playlist test matrix. Run each pinned image (`deluan/navidrome:0.64.2` and `deluan/navidrome:0.66.0`) in a fresh container and volume with `ND_AUTOIMPORTPLAYLISTS=true`, then repeat a negative case with it set to `false`. Keep the existing default contract run.

1. Run a Navidrome scan of fixture tracks first, then create a folder containing only a playlist. As the first admin, set distinct ratings, stars and play histories using Subsonic `setRating`, `star` and `scrobble`. Use dates well away from day boundaries.
2. Drive table tests from the shared rule fixtures. After a quick scan, use `getPlaylists` to locate the import and `getPlaylist` to compare track IDs, limits and deterministic order. For Random, check eligibility, uniqueness and count. With global auto-import off, assert no new playlist appears.
3. Atomically replace rules and change file metadata, quick scan again and verify the same playlist ID, changed membership and retained live metadata. Read back through Navidrome's native API in the test if needed. Repeat an unchanged scan. Disable Auto-import on the individual playlist and verify another file change leaves it alone. If a quick scan misses a change, resolve that before promising automatic import.

### 2. Add a bounded file store and rule codec

Keep this in [the library module](../../internal/modules/library/http.go) with a small pure `nsp` package for parsing, validation and serialization. Reuse Library's file helpers and scanner port. The Navidrome module retains all network calls. No database migration or new module wiring is expected.

- Propose `SHELF_PLAYLIST_DIR=playlists` as a single folder under `SHELF_MUSIC_DIR`. Use the existing [folder validation](../../internal/platform/config/config.go) and guard against upload and source folder collisions, including existing installations with a custom folder called playlists. Fail configuration for an explicitly set collision. For a default collision, report it through `Config.Warnings()` and disable playlist folder access without breaking startup. Create the folder only on first save. List direct regular .nsp files only. Let users import files from elsewhere through the browser.
- Treat the leaf filename as identity. Encode the exact UTF-8 leaf with `base64.RawURLEncoding` for route IDs. Require canonical round trips and a .nsp extension. Decode and validate again on every request. Suggest a clean editable filename on creation, keep Unicode, and reject separators, hidden names, traversal, controls, empty stems and ambiguous collisions. Ignore client paths. Reject symlinks in every component and refuse nonregular files and hard links. Check directory access, UID and group before writing.
- Parse one nonempty root `all` or `any`, nested groups and single field conditions. Use one field and operator table for Go validation and the UI. Read suggestions from `GET /api/library/genres` in a single text input. Keep literal separators and skip tag typo warnings. Validate types, sort, order and positive optional limits. Start with a maximum of eight group levels including the root and 200 conditions. Apply these limits before recursive rendering.
- Keep commented files, duplicate keys, unfamiliar fields, operators, advanced sorting and unsupported options such as `limitPercent` or `refreshDelay` read-only initially. Explain the specific limitation. Never strip data, coerce unknown values or truncate a file to make it editable. Require a reviewed, supported document on every write. Use shared JSON fixtures across Go and Vitest.
- Reject new names that collide after NFC normalization and case folding. Preserve the exact original path on update. If existing names collide, list both as read-only. Check [inherited ignore rules](../../internal/modules/library/upload_plan.go) on create and save. Refuse writes to ignored destinations and explain which path was excluded.
- Pin the music root and playlist directory with open descriptors. For list, read and save, inspect each leaf without following links and open it relative to the directory with `O_NOFOLLOW | O_NONBLOCK`. This prevents a swapped FIFO from hanging the request. Verify the opened file is the same single-link regular file before reading up to 100 KiB plus one byte to detect overflow. Adapt [Library's file helpers](../../internal/modules/library/fd_unix.go) and [upload checks](../../internal/modules/library/upload_stage.go).
- Include parent and file identity (device and inode), file change time and the exact content hash in the opaque revision. Serialize Shelf writes. Immediately before publication, verify the pinned directories still match their paths, check the temp file's identity and recheck the target's revision, ownership, group, permissions and link count. A stale revision gives a conflict even for a replacement with identical bytes. External programs do not share Shelf's lock, so a final check cannot eliminate every external race.
- Call [`m.startupCleanup(ctx)`](../../internal/modules/library/library.go) before staging so the startup sweep finishes first. Follow [tagio](../../internal/modules/library/tagio/write.go) for ownership checks, group and mode preservation and the extensionless temp naming scheme used by its startup sweep. Write a hidden, exclusively created temp file in the playlist directory. Set new files to 0644 under the runtime umask so Navidrome can read them. For replacements, keep the original permissions and group. Apply changes only to the temp file. Verify the content and sync before publishing. Use descriptor-relative atomic rename for updates and [exclusive publication](../../internal/modules/library/rename_linux.go) for new files and copies. Refuse publication if the filesystem lacks the needed operation. Sync the parent directory and clean up only temp files whose identity still matches Shelf's own. If directory sync fails after publication, return the saved revision with a durability warning. Never retry the write automatically.

#### Compatibility and visual controls

Use **Invalid** for malformed input or proven rule errors. Use **Unsupported** for anything outside the editable subset that Navidrome may accept. Check keys before decoding into maps. Preserve the exact spelling of `name`, `comment` and `public`. The [file parser](https://github.com/navidrome/navidrome/blob/v0.66.0/core/playlists/parse_nsp.go#L85-L97) looks these up literally. Treat variants such as `Public`, case collisions, multiple operators or multiple fields in a condition as unsupported. Normalize only unambiguous group, comparison and field spellings verified by both contracts, including lowercase `lastplayed`, `playcount` and `dateadded` fixtures. Show the formatting change before writing canonical keys.

The [Navidrome input reader](https://github.com/navidrome/navidrome/blob/v0.66.0/utils/ioutils/ioutils.go) handles byte order marks. Keep files with a BOM or non-UTF-8 data read-only in Shelf. Reject oversized files before decoding. Preserve original bytes for export within the limit. Test all these cases with shared fixtures.

| Fields | Comparisons | Value |
| --- | --- | --- |
| `genre`, `artist`, `album` | `is`, `isNot`, `contains` | Text. Offer known genres as the user types. |
| `year`, `rating`, `playCount` | `is`, `gt`, `lt` | Integer. Keep ratings between 0 and 5 and counts nonnegative. |
| `loved` | `is` | Boolean. |
| `lastPlayed`, `dateAdded` | `inTheLast`, `notInTheLast` | Positive whole days. |

Allow no sort, Random or one of Last played, Date added, Rating, Play count and Year. Disable and omit order for None and Random on new selections. Open files with an unrelated order on those sorts as unsupported. For a field sort, show Default when order is absent and keep it absent until explicitly selected. Preserve an omitted limit. Confirm each combination against both Navidrome versions before offering it.

### 3. Expose a small Shelf API

Use normal account access and the existing request limits. Send original bytes in a base64 field for reads and local import previews. This preserves encoding, comments and duplicate keys. Keep the local File for export. Only the server parses imported data and returns a typed tree for supported input. Draft previews and saves use that tree and the same server serializer. Proposed paths are relative to `/api/library/playlists`.

| Method and path | Contract |
| --- | --- |
| `GET /` | Folder, write capability, scan availability and paged summaries with a query filter. |
| `GET /:id` | Filename, bounded original bytes, revision, editability, diagnostics and the tree when supported. |
| `POST /preview` | Accept exactly one of `original_base64` (import) or `draft` (typed tree). Return import diagnostics and a supported tree, or the exact serialized draft text and field errors as applicable. No write or scan. |
| `POST /` | Validate `draft` and `filename` and create exclusively. Return the new ID, revision and scan outcome. |
| `POST /:id/save` | Require `revision` and `draft`, revalidate and replace only that file. Return the new revision and scan outcome. |

A safe file read returns 200 even for read-only files. Return diagnostics without bytes or a tree for oversized files. For unsupported encodings include original bytes and diagnostics but omit the tree. Local imports over the limit are refused before upload.

Follow [Library's refusal format](../../internal/modules/library/save.go). Send `error` and `reason` with 409 for `locked`, `exists` (new name taken), `conflict` (changed file) or `missing` (removed file). Use 422 `refused` for invalid drafts or unsupported writes, 413 for oversize and 404 for missing reads. Include `errors: [{node_id, field, message}]` for validation. On update, check the original document again and reject changes to first-import properties, including adding absent keys. Compare typed trees without UI IDs or formatting, preserving key presence and rule order. For an unchanged draft, return the existing revision and `scan: unchanged` without writing or scanning. Reopening the list rereads the folder.

After publication, release the write lock and call the callback from [Library's `scanner()`](../../internal/modules/library/library.go). [Main](../../cmd/shelf/main.go) sets it only when Navidrome is configured. A nil callback means `unconfigured`, a successful request means `queued` and an error means `queue_failed`. Library's own `RequestScan` starts an index walk, so leave it out. Return the new revision even when the queue fails. **Retry scan** calls `POST /api/library/scan` without submitting the draft again. A scan event describes the library as a whole.

### 4. Deliver the editor and harden it

Add the page to [the Vue router](../../web/src/router.ts). Build a list, a recursive group component, a typed rule row, ordering controls and a draft store. Use stable local node IDs for focus and errors and omit them from .nsp output. Debounce preview requests and discard stale replies. Keep imports separate from album upload. An import or copy always creates a new draft and needs an explicit Save. Serve exports as browser downloads.

| Test layer | Required coverage |
| --- | --- |
| Go codec and HTTP | Every supported operator and type, nested groups, missing or both roots, malformed JSON, unknown settings, comments, duplicate keys, depth and size boundaries, Unicode, invalid IDs, request status and auth. |
| File and scan integration | Missing and unwritable folders, name collisions, wrong owner or group, symlink and hard-link refusal, FIFO refusal, swapped parent or temp, identical-byte replacement, ignore rules, config collisions, startup sweep, stale edit, concurrent create and update, interrupted temp write, directory sync failure, mode preservation, no-op save, disabled or failed scan and retry without rewriting. |
| Vue and layout | Empty and error states, query restoration, focus on add/remove, deep groups, operator changes, personal sorts, visibility reset, canceled copy, failed navigation save, shortcut help, repeated labels and focus, unsaved navigation, import/export parity, conflict recovery, out-of-order previews, both themes, phone and narrow desktop. |
| Release | Run the scratch contract and the repository checks. Update architecture, deployment, active decisions, environment examples, design screens and manual checklist with the implementation. Include every documented edge case in tests. |

A complete first release lets a user create a playlist, see the expected tracks in Navidrome, change a nested rule, see the same playlist update, and export a file they can import again. A failed scan must leave the saved file usable. A failed write must leave the draft recoverable.
