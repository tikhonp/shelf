-- +goose Up
-- Release folders written by each download, so a retry or re-download that
-- lands in a new folder (for example after a quality or title change) can
-- remove superseded folders even across intermediate failed retries.
CREATE TABLE download_folders (
    download_id INTEGER NOT NULL REFERENCES downloads (id) ON DELETE CASCADE,
    folder      TEXT NOT NULL,
    PRIMARY KEY (download_id, folder)
) STRICT;

INSERT INTO download_folders (download_id, folder)
SELECT id, folder FROM downloads WHERE folder != '' AND status != 'skipped';

-- +goose Down
DROP TABLE download_folders;
