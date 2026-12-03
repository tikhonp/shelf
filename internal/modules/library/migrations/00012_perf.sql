-- +goose Up

-- cover_v fingerprints the album's shown folder cover from path and stat
-- metadata so cover URLs can carry ?v= and be cached immutably by browsers.
-- Empty means no folder cover is indexed.
ALTER TABLE library_albums ADD COLUMN cover_v TEXT NOT NULL DEFAULT '';

-- Supports album-scoped history lookup by file path without scanning all
-- historical file snapshots.
CREATE INDEX library_change_files_path ON library_change_files (path, change_id);

-- Supports album-scoped history lookup and duplicate-nd_id checks.
CREATE INDEX library_changes_album ON library_changes (album_id, id);
CREATE INDEX library_albums_nd_id ON library_albums (nd_id);

-- +goose Down
DROP INDEX library_albums_nd_id;
DROP INDEX library_changes_album;
DROP INDEX library_change_files_path;
ALTER TABLE library_albums DROP COLUMN cover_v;
