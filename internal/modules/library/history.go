package library

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v5"
)

// changeJSON is a change as the editor and the history show it.
type changeJSON struct {
	// Origin is the proposal acceptance a change came from, as
	// "proposal:<p>/acceptance:<a>", or null.
	Origin   *string `json:"origin"`
	Author   string  `json:"author"`
	AuthorID *string `json:"author_id"`
	ID       int64   `json:"id"`
	Kind     string  `json:"kind"`
	Target   *int64  `json:"target"`
	// AlbumID is the album the change's files belong to now. A Save that
	// changes the album's Navidrome ID gives it a new row after the next
	// walk.
	AlbumID int64  `json:"album_id"`
	Folder  string `json:"folder"`
	Title   string `json:"title"`
	Artist  string `json:"artist"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
	Error   string `json:"error"`
	Undone  bool   `json:"undone"`
	Tags    int    `json:"tags"`
	// Cover says the change writes a cover, which Tags doesn't count.
	Cover bool `json:"cover"`
	// Tracks counts the audio files a Save, undo or redo writes. It is 0
	// for a delete and for a run's own row.
	Tracks    int            `json:"tracks"`
	Conflicts []conflictJSON `json:"conflicts"`
	JobID     *int64         `json:"job_id"`
	CreatedAt string         `json:"created_at"`
	// FinishedAt is null until the write ends.
	FinishedAt *string `json:"finished_at"`
	// Files are in the detail only.
	Files []changeFileJSON `json:"files,omitempty"`
	// Run says this row is a bulk run. Its Tags count every album in the
	// run, or only the album that History or the detail asks for.
	Run *runSummaryJSON `json:"run,omitempty"`
	// Deleted says what a delete removed, and how Navidrome took it.
	Deleted *storedDelete `json:"deleted,omitempty"`
}

// conflictJSON is a key an undo or redo left alone, because the file no
// longer held the value the change wrote.
type conflictJSON struct {
	Path string `json:"path"`
	Key  string `json:"key"`
}

type changeFileJSON struct {
	// TrackID is the file's row now, or 0 when the index has lost it.
	TrackID int64  `json:"track_id"`
	Path    string `json:"path"`
	// Kind is "audio", or "cover" for a folder's cover file.
	Kind    string `json:"kind"`
	Written bool   `json:"written"`
	// Revision is an audio file's revision after the change. Edits staged
	// before Save cover alone go out with it, so a change another tool made
	// since still conflicts.
	Revision string          `json:"revision"`
	Keys     []keyChangeJSON `json:"keys"`
	// CoverBefore and CoverAfter are cover IDs under /api/library/covers,
	// "" for none. They are equal when the change left the cover alone.
	CoverBefore string `json:"cover_before"`
	CoverAfter  string `json:"cover_after"`
}

// keyChangeJSON is one key a change set, added or removed.
type keyChangeJSON struct {
	Key    string   `json:"key"`
	Before []string `json:"before"`
	After  []string `json:"after"`
}

func (m *Module) changeJSON(ctx context.Context, c changeRow) changeJSON {
	return m.changesJSON(ctx, []changeRow{c})[0]
}

// changesJSON converts a batch of change rows using batched albumOf and
// runSummaries lookups instead of two queries per row.
func (m *Module) changesJSON(ctx context.Context, rows []changeRow) []changeJSON {
	out := make([]changeJSON, len(rows))
	if len(rows) == 0 {
		return out
	}
	firstPaths := make([]string, 0, len(rows))
	rowFirstPath := make([]string, len(rows))
	runCheckIDs := make([]int64, 0, len(rows))

	for i, c := range rows {
		author := c.Author
		if author == "" {
			author = "Unknown"
		}
		j := changeJSON{Origin: c.Origin, Author: author, AuthorID: c.AuthorID, ID: c.ID, Kind: c.Kind, Target: c.Target, AlbumID: c.AlbumID, Folder: c.Folder, Title: c.Title,
			Artist: c.Artist, State: c.State, Reason: c.Reason, Error: c.Error, Undone: c.Undone, Tags: c.Tags,
			JobID: c.JobID, CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339), Conflicts: []conflictJSON{}}
		if !c.FinishedAt.IsZero() {
			s := c.FinishedAt.UTC().Format(time.RFC3339)
			j.FinishedAt = &s
		}
		_ = json.Unmarshal([]byte(c.Conflicts), &j.Conflicts)
		if j.Conflicts == nil {
			j.Conflicts = []conflictJSON{}
		}
		if c.Kind == KindDelete {
			var sd storedDelete
			if err := json.Unmarshal([]byte(c.Request), &sd); err == nil {
				if sd.Albums == nil {
					sd.Albums = []deletedAlbum{}
				}
				j.Deleted = &sd
			}
			out[i] = j
			continue
		}
		var sc struct {
			Files []struct {
				Path  string          `json:"path"`
				Cover json.RawMessage `json:"cover,omitempty"`
			} `json:"files"`
			Folder []json.RawMessage `json:"folder,omitempty"`
		}
		if json.Unmarshal([]byte(c.Request), &sc) == nil {
			cover := len(sc.Folder) > 0
			if !cover {
				for _, f := range sc.Files {
					if len(f.Cover) > 0 && string(f.Cover) != "null" {
						cover = true
						break
					}
				}
			}
			j.Cover = cover
			j.Tracks = len(sc.Files)
			if len(sc.Files) > 0 {
				rowFirstPath[i] = sc.Files[0].Path
				firstPaths = append(firstPaths, sc.Files[0].Path)
			}
		}
		runCheckIDs = append(runCheckIDs, c.ID)
		out[i] = j
	}

	if len(firstPaths) > 0 {
		if albumByPath, err := m.store.albumsOf(ctx, firstPaths); err == nil {
			for i, p := range rowFirstPath {
				if p != "" {
					if id := albumByPath[p]; id != 0 {
						out[i].AlbumID = id
					}
				}
			}
		}
	}
	if len(runCheckIDs) > 0 {
		if runs, err := m.store.runSummaries(ctx, runCheckIDs); err != nil {
			m.log.Error("library: read runs", "error", err)
		} else {
			for i, c := range rows {
				if r := runs[c.ID]; r != nil {
					out[i].Run = r
				}
			}
		}
	}
	return out
}

func (m *Module) publishChange(ctx context.Context, c changeRow) {
	if m.hub != nil {
		m.hub.Publish(ChangeTopic, m.changeJSON(ctx, c))
	}
}

// getChange answers one change with each file's keys before and after.
func (m *Module) getChange(c *echo.Context) error {
	id, err := idParam(c, "change")
	if err != nil {
		return err
	}
	album, err := intParam(c, "album", 0, 1, 1<<62)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	row, err := m.store.change(ctx, m.store.db.R, id)
	if errors.Is(err, errNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "no such change")
	}
	if err != nil {
		return err
	}
	out := m.changeJSON(ctx, row)
	if err := m.scopeRunTags(ctx, &out, int64(album)); err != nil {
		return err
	}
	var files []changeFile
	if out.Run != nil {
		files, err = m.runFiles(ctx, id, int64(album))
	} else {
		files, err = m.store.changeFiles(ctx, id)
	}
	if err != nil {
		return err
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	trackIDs, _ := m.store.filesByPaths(ctx, paths)
	out.Files = make([]changeFileJSON, 0, len(files))
	for _, f := range files {
		fj := changeFileJSON{Path: f.Path, Kind: f.Kind, Written: f.Written, Revision: f.Revision, Keys: diffKeys(f.Before, f.After),
			CoverBefore: f.CoverBefore, CoverAfter: f.CoverAfter, TrackID: trackIDs[f.Path]}
		out.Files = append(out.Files, fj)
	}
	return c.JSON(http.StatusOK, out)
}

// scopeRunTags makes a run's Tags count only the album's tags, the ones
// its opened row lists.
func (m *Module) scopeRunTags(ctx context.Context, c *changeJSON, album int64) error {
	if c.Run == nil || album <= 0 {
		return nil
	}
	n, err := m.store.runAlbumTags(ctx, c.ID, album)
	if err != nil {
		return err
	}
	c.Tags = n
	return nil
}

// diffKeys lists the keys whose values differ, in key order.
func diffKeys(before, after map[string][]string) []keyChangeJSON {
	var keys []string
	for k, v := range after {
		if !slices.Equal(before[k], v) {
			keys = append(keys, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	out := make([]keyChangeJSON, len(keys))
	for i, k := range keys {
		out[i] = keyChangeJSON{Key: k, Before: nonNil(before[k]), After: nonNil(after[k])}
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
