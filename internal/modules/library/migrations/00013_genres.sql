-- +goose Up

-- Each album's distinct genres as Navidrome reads them, stored as a JSON array
-- of strings for genre autocomplete and validation.
ALTER TABLE library_albums ADD COLUMN genres TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE library_albums DROP COLUMN genres;
