-- +goose NO TRANSACTION
-- +goose Up

-- An album upload is recorded as a non-undoable change so global and album
-- history show who uploaded each release. Rebuilding library_changes with
-- foreign keys off matches 00007_deletes.sql and keeps existing rows intact.
PRAGMA foreign_keys = OFF;
BEGIN;
CREATE TABLE library_changes_new (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    kind        TEXT NOT NULL CHECK (kind IN ('save', 'undo', 'redo', 'delete', 'upload')),
    target      INTEGER REFERENCES library_changes (id) ON DELETE CASCADE,
    album_id    INTEGER NOT NULL,
    folder      TEXT NOT NULL,
    title       TEXT NOT NULL,
    artist      TEXT NOT NULL,
    state       TEXT NOT NULL CHECK (state IN ('queued', 'writing', 'done', 'partial', 'failed')),
    reason      TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4100),
    undone      INTEGER NOT NULL DEFAULT 0 CHECK (undone IN (0, 1)),
    request     TEXT NOT NULL DEFAULT '{}',
    conflicts   TEXT NOT NULL DEFAULT '[]',
    tags        INTEGER NOT NULL DEFAULT 0,
    job_id      INTEGER,
    created_at  TEXT NOT NULL,
    finished_at TEXT,
    parent      INTEGER REFERENCES library_changes (id) ON DELETE CASCADE,
    author_id   TEXT,
    author      TEXT NOT NULL DEFAULT '',
    origin      TEXT
) STRICT;
INSERT INTO library_changes_new (id, kind, target, album_id, folder, title, artist, state, reason, error, undone, request, conflicts, tags, job_id, created_at, finished_at, parent, author_id, author, origin)
    SELECT id, kind, target, album_id, folder, title, artist, state, reason, error, undone, request, conflicts, tags, job_id, created_at, finished_at, parent, author_id, author, origin FROM library_changes;
DELETE FROM sqlite_sequence WHERE name = 'library_changes_new';
INSERT INTO sqlite_sequence (name, seq) SELECT 'library_changes_new', seq FROM sqlite_sequence WHERE name = 'library_changes';
DROP TABLE library_changes;
ALTER TABLE library_changes_new RENAME TO library_changes;
CREATE INDEX library_changes_state ON library_changes (state);
CREATE INDEX library_changes_target ON library_changes (target);
CREATE INDEX library_changes_parent ON library_changes (parent);
CREATE UNIQUE INDEX library_changes_origin ON library_changes (origin) WHERE origin IS NOT NULL;
CREATE INDEX library_changes_album ON library_changes (album_id, id);
COMMIT;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
BEGIN;
DELETE FROM library_changes WHERE kind = 'upload';
CREATE TABLE library_changes_new (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    kind        TEXT NOT NULL CHECK (kind IN ('save', 'undo', 'redo', 'delete')),
    target      INTEGER REFERENCES library_changes (id) ON DELETE CASCADE,
    album_id    INTEGER NOT NULL,
    folder      TEXT NOT NULL,
    title       TEXT NOT NULL,
    artist      TEXT NOT NULL,
    state       TEXT NOT NULL CHECK (state IN ('queued', 'writing', 'done', 'partial', 'failed')),
    reason      TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4100),
    undone      INTEGER NOT NULL DEFAULT 0 CHECK (undone IN (0, 1)),
    request     TEXT NOT NULL DEFAULT '{}',
    conflicts   TEXT NOT NULL DEFAULT '[]',
    tags        INTEGER NOT NULL DEFAULT 0,
    job_id      INTEGER,
    created_at  TEXT NOT NULL,
    finished_at TEXT,
    parent      INTEGER REFERENCES library_changes (id) ON DELETE CASCADE,
    author_id   TEXT,
    author      TEXT NOT NULL DEFAULT '',
    origin      TEXT
) STRICT;
INSERT INTO library_changes_new (id, kind, target, album_id, folder, title, artist, state, reason, error, undone, request, conflicts, tags, job_id, created_at, finished_at, parent, author_id, author, origin)
    SELECT id, kind, target, album_id, folder, title, artist, state, reason, error, undone, request, conflicts, tags, job_id, created_at, finished_at, parent, author_id, author, origin FROM library_changes;
DELETE FROM sqlite_sequence WHERE name = 'library_changes_new';
INSERT INTO sqlite_sequence (name, seq) SELECT 'library_changes_new', seq FROM sqlite_sequence WHERE name = 'library_changes';
DROP TABLE library_changes;
ALTER TABLE library_changes_new RENAME TO library_changes;
CREATE INDEX library_changes_state ON library_changes (state);
CREATE INDEX library_changes_target ON library_changes (target);
CREATE INDEX library_changes_parent ON library_changes (parent);
CREATE UNIQUE INDEX library_changes_origin ON library_changes (origin) WHERE origin IS NOT NULL;
CREATE INDEX library_changes_album ON library_changes (album_id, id);
COMMIT;
PRAGMA foreign_keys = ON;
