-- +goose Up

-- Unavailable tracks (such as unreleased tracks on an upcoming album) are
-- recorded apart from real download failures so partial downloads show why
-- they stopped short. Nothing references download_tracks, so the rebuild runs
-- inside goose's transaction with foreign keys enabled.
ALTER TABLE downloads ADD COLUMN tracks_unavailable INTEGER NOT NULL DEFAULT 0;

CREATE TABLE download_tracks_new (
    download_id INTEGER NOT NULL REFERENCES downloads (id) ON DELETE CASCADE,
    position    INTEGER NOT NULL,             -- 1..n in release order
    disc        INTEGER NOT NULL DEFAULT 1,
    item_id     TEXT NOT NULL,
    title       TEXT NOT NULL,
    artist      TEXT NOT NULL DEFAULT '',
    isrc        TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL CHECK (status IN ('pending', 'running', 'done', 'skipped', 'unavailable', 'failed')),
    path        TEXT NOT NULL DEFAULT '',     -- relative to the music root
    codec       TEXT NOT NULL DEFAULT '',     -- 'flac', 'alac', 'aac', 'ec-3', 'mp3'
    bit_depth   INTEGER,
    sample_rate INTEGER,                      -- Hz
    size        INTEGER,
    error       TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4100),
    PRIMARY KEY (download_id, position)
) STRICT;
INSERT INTO download_tracks_new (download_id, position, disc, item_id, title, artist, isrc, status, path, codec, bit_depth, sample_rate, size, error)
    SELECT download_id, position, disc, item_id, title, artist, isrc, status, path, codec, bit_depth, sample_rate, size, error FROM download_tracks;
DROP TABLE download_tracks;
ALTER TABLE download_tracks_new RENAME TO download_tracks;

-- +goose Down
UPDATE download_tracks SET status = 'failed', error = 'unavailable' WHERE status = 'unavailable';
UPDATE downloads SET tracks_failed = tracks_failed + tracks_unavailable WHERE tracks_unavailable > 0;
CREATE TABLE download_tracks_new (
    download_id INTEGER NOT NULL REFERENCES downloads (id) ON DELETE CASCADE,
    position    INTEGER NOT NULL,             -- 1..n in release order
    disc        INTEGER NOT NULL DEFAULT 1,
    item_id     TEXT NOT NULL,
    title       TEXT NOT NULL,
    artist      TEXT NOT NULL DEFAULT '',
    isrc        TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL CHECK (status IN ('pending', 'running', 'done', 'skipped', 'failed')),
    path        TEXT NOT NULL DEFAULT '',     -- relative to the music root
    codec       TEXT NOT NULL DEFAULT '',     -- 'flac', 'alac', 'aac', 'ec-3', 'mp3'
    bit_depth   INTEGER,
    sample_rate INTEGER,                      -- Hz
    size        INTEGER,
    error       TEXT NOT NULL DEFAULT '' CHECK (length(error) <= 4100),
    PRIMARY KEY (download_id, position)
) STRICT;
INSERT INTO download_tracks_new (download_id, position, disc, item_id, title, artist, isrc, status, path, codec, bit_depth, sample_rate, size, error)
    SELECT download_id, position, disc, item_id, title, artist, isrc, status, path, codec, bit_depth, sample_rate, size, error FROM download_tracks;
DROP TABLE download_tracks;
ALTER TABLE download_tracks_new RENAME TO download_tracks;
ALTER TABLE downloads DROP COLUMN tracks_unavailable;
