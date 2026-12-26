# Smart playlists

Open **Library**, then **Playlists**. Shelf edits Navidrome `.nsp` files in the [playlist folder](deployment.md#smart-playlists). Navidrome chooses the tracks. You can edit and export files while Navidrome is offline or downloads are off.

## Create a playlist

1. Choose **New**. Give the playlist a name and check the suggested filename. If you leave the name blank, Navidrome uses the filename without `.nsp`.
2. Choose **All** to require every rule or **Any** to require at least one. Add a group to combine the two. On a phone, tap a group to open it. Tap a group in the path above the rules to go back.
3. Choose a sort order and an optional track limit. Leave the limit blank to include every match.
4. Open **.nsp** to review the file. Once the preview shows your latest changes, **Export** downloads a copy to your browser. **Save** writes it to the music folder.

**Import** opens a local file as a draft. **Save a copy** starts a draft with a different filename. New playlists, imports and copies start private, even if the original was public. Choose **Public** before saving if you want to share the playlist in Navidrome.

Shelf keeps the original line endings when you edit a multiline name, comment or text rule, even if they differ between lines. You can join lines and keep typing in the same field.

If Save rejects the filename, correct it to see any remaining preview error. Changing the filename alone does not change the preview.

All Shelf accounts can read the files, including private playlists. Navidrome assigns new imports to its first administrator. Ratings, Loved and play history belong to the playlist owner.

## Example

"Forgotten favorites" finds tracks the owner rated above three stars or marked as Loved. It excludes tracks played in the last 60 days and lists up to 50, starting with the least recently played.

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

## Supported rules

| Field | Comparison | Value |
| --- | --- | --- |
| Genre, artist, album | is, is not, contains | Text. Genre suggests values in your library. |
| Year, rating, play count | is, above, below | Whole numbers. Ratings run from 0 to 5. Play counts start at 0. |
| Loved | is | Yes or No |
| Last played, date added | in the last, not in the last | A positive number of whole days |

Sort by last played, date added, rating, play count or year. **Default** leaves the order up to Navidrome. **Random** and **None** have no order setting.

A playlist can have up to 200 rules and eight group levels, including the outer group. At 200 rules, remove a rule before adding another rule or group. Each group needs at least one rule or subgroup. Both the input and the formatted output must fit in 100 KiB.

## Edit an existing file

Search by playlist name or filename. Navidrome identifies a file by its path, so Shelf keeps the filename fixed. Saving updates the rules and reformats the JSON. Change the live name, comment, owner or visibility in Navidrome. The file values only apply on first import.

**Revert** restores the draft you opened. Shelf keeps no undo history for playlists. Back up the files with your music.

If you change a copy and then choose **Cancel copy**, choose **Keep copy** to keep editing it or **Discard** to return to the original draft.

If you choose **Save** while leaving the editor, Shelf shows any folder warning or scan instructions before you leave. Choose **Continue** to finish leaving.

| What you see | What to do |
| --- | --- |
| Scan queued | Check Navidrome for the playlist. If it is missing, check the [import settings](deployment.md#smart-playlists). |
| Scan in Navidrome to import it | Shelf saved the file without a Navidrome connection. Start a scan in Navidrome. |
| Could not queue a scan | Choose **Retry scan**. Shelf shows "Requesting scan…" and leaves the saved file alone. You can retry even if the open file changed or disappeared. |
| File changed on disk | Choose **Export options** to find **Export** or save a copy. **Reload** asks before discarding your edits. |
| File no longer exists | Export the draft or save a copy. |
| The playlist folder changed | Check the filename and try saving the new playlist again. Shelf keeps your draft. |
| Could not sync the playlist folder | Shelf wrote the file. Check the folder before relying on the save. If Shelf also asks you to reload, reopen the file before editing it. |
| A file with this name already exists | Choose another filename. Changing only the case or Unicode spelling can still cause a collision. |
| Locked | Open **Rules** to inspect groups. Check the [folder permissions](deployment.md#music-folder-permissions), links, duplicate names and `.ndignore` rules. |
| Invalid or unsupported | Read the reason in the editor. Export the original bytes if the file fits the size limit. |

Shelf opens files with duplicate keys, JSON comments, unsupported options or an unsupported encoding as read-only. This preserves content the editor cannot write. The `comment` property is a supported first-import setting.

See the [Navidrome smart playlist guide](https://www.navidrome.org/docs/usage/features/smart-playlists/) for the full file format.
