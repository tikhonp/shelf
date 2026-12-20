package library

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
)

const (
	portPageAlbums  = 100
	portPageHistory = 50
	historyFiles    = 200
	checkedKeep     = 23 * time.Hour
)

func (m *Module) Port() libraryport.Port { return port{m} }

type port struct{ m *Module }

var _ libraryport.Port = port{}

func (m *Module) checked(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checkedCovers == nil {
		m.checkedCovers = map[string]time.Time{}
	}
	now := time.Now()
	for k, at := range m.checkedCovers {
		if now.Sub(at) > checkedKeep {
			delete(m.checkedCovers, k)
		}
	}
	m.checkedCovers[id] = now
}

func (m *Module) recentlyChecked(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	at, ok := m.checkedCovers[id]
	return ok && time.Since(at) <= checkedKeep
}

func refused(err error) error {
	return fmt.Errorf("%w: %s", libraryport.ErrRefused, strings.TrimPrefix(err.Error(), tagio.ErrRefused.Error()+": "))
}

func notFound(err error) error {
	if errors.Is(err, errNotFound) {
		return libraryport.ErrNotFound
	}
	return err
}

func cacheRead(cache *tagio.ReadCache, abs string) (tagio.File, error) {
	if cache != nil {
		return cache.Read(abs)
	}
	return tagio.Read(abs)
}

func cacheFrontCover(cache *tagio.ReadCache, abs string) ([]byte, error) {
	if cache != nil {
		return cache.FrontCover(abs)
	}
	return tagio.FrontCover(abs)
}

func (p port) Albums(ctx context.Context, q libraryport.AlbumQuery) (libraryport.AlbumPage, error) {
	m := p.m
	lq := listQuery{Search: strings.TrimSpace(q.Search), Folder: strings.Trim(q.Folder, "/"), Source: q.Source,
		Sort: cmp.Or(q.Sort, "album"), Desc: q.Desc, Limit: cmp.Or(q.Limit, portPageAlbums), Offset: q.Offset}
	bad := func(msg string) (libraryport.AlbumPage, error) {
		return libraryport.AlbumPage{}, fmt.Errorf("%w: %s", libraryport.ErrRefused, msg)
	}
	if lq.Limit < 1 || lq.Limit > portPageAlbums || lq.Offset < 0 {
		return bad("limit must be 1 to " + strconv.Itoa(portPageAlbums) + " and offset at least 0")
	}
	if !m.validSource(lq.Source) {
		return bad("unknown source " + strconv.Quote(lq.Source))
	}
	if !validFilter(q.Filter) {
		return bad("unknown filter " + strconv.Quote(q.Filter))
	}
	if q.Filter != "" && q.Filter != "all" {
		lq.Filter = q.Filter
	}
	if !slices.Contains([]string{"album", "artist", "year", "added"}, lq.Sort) {
		return bad("sort must be album, artist, year or added")
	}
	rows, total, err := m.store.albums(ctx, lq)
	if err != nil {
		return libraryport.AlbumPage{}, err
	}
	out := libraryport.AlbumPage{Albums: make([]libraryport.AlbumSummary, len(rows)), Total: total}
	for i, r := range rows {
		out.Albums[i] = summary(toJSON(r))
	}
	return out, nil
}

func summary(a albumJSON) libraryport.AlbumSummary {
	return libraryport.AlbumSummary{ID: a.ID, Folder: a.Folder, Title: a.Title, Artist: a.Artist, Year: a.Year, Tracks: a.Tracks,
		Quality: a.Quality, HasMBID: a.HasMBID, Issues: portIssues(a.Issues), Source: a.Source.ID, CoverV: a.CoverV}
}

func portIssues(is []Issue) []libraryport.Issue {
	out := make([]libraryport.Issue, len(is))
	for i, x := range is {
		out[i] = libraryport.Issue{Kind: string(x.Kind), Fields: x.Fields}
	}
	return out
}

func (port) Fields() []libraryport.Field {
	fs := tagio.Fields()
	out := make([]libraryport.Field, len(fs))
	for i, f := range fs {
		out[i] = libraryport.Field{Name: f.Name, Key: f.Key, Album: f.Album, Type: f.Type}
	}
	return out
}

func (p port) Album(ctx context.Context, id int64) (libraryport.Album, error) {
	m := p.m
	d, opened, err := m.openAlbum(ctx, id)
	if err != nil {
		return libraryport.Album{}, notFound(err)
	}
	if d.Stale {
		m.Kick()
	}
	out := libraryport.Album{AlbumSummary: summary(d.albumJSON), Stale: d.Stale, Tracks: make([]libraryport.Track, len(d.Tracks))}
	for i, t := range d.Tracks {
		pt := libraryport.Track{ID: t.ID, Path: t.Path, Revision: t.Revision, Disc: t.Disc, Track: t.Track, Title: t.Title,
			Artist: t.Artist, Format: t.Format, Quality: t.Quality, Error: t.Error, Issues: portIssues(t.Issues),
			Tags: []libraryport.Tag{}, HasCover: opened.front[t.ID]}
		for _, k := range t.Standard {
			pt.Tags = append(pt.Tags, libraryport.Tag{Key: k.Key, Fields: k.Fields, Values: nonNil(k.Values), ReadOnly: k.ReadOnly})
		}
		for _, k := range t.Extended {
			pt.Tags = append(pt.Tags, libraryport.Tag{Key: k.Key, Values: nonNil(k.Values), Extended: true})
		}
		out.Tracks[i] = pt
	}
	return out, nil
}

func (p port) AlbumsOf(ctx context.Context, paths []string) (map[string]int64, error) {
	return p.m.store.albumsOf(ctx, paths)
}

func (p port) AlbumTrackPaths(ctx context.Context, albumID int64) (map[int64]string, error) {
	paths, err := p.m.store.albumTrackPaths(ctx, albumID)
	return paths, notFound(err)
}

func (p port) AlbumCovers(ctx context.Context, albumIDs []int64) (map[int64]string, error) {
	return p.m.store.albumCovers(ctx, albumIDs)
}

func (p port) Suggestions(ctx context.Context, albumID int64, external bool) (json.RawMessage, error) {
	s, err := p.m.readSubject(ctx, albumID)
	if err != nil {
		return nil, notFound(err)
	}
	s.noPrints = true
	out, err := p.m.suggestFrom(ctx, s, "", external)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (p port) AlbumCover(ctx context.Context, albumID int64) ([]byte, string, error) {
	row, err := p.m.store.album(ctx, albumID)
	if err != nil {
		return nil, "", notFound(err)
	}
	files, err := p.m.store.albumFiles(ctx, albumID)
	if err != nil {
		return nil, "", err
	}
	b := p.m.shownCover(row.Folder, files)
	if b == nil {
		return nil, "", libraryport.ErrNotFound
	}
	return b, http.DetectContentType(b), nil
}

func (p port) History(ctx context.Context, after int64, limit int) (libraryport.HistoryPage, error) {
	return p.history(ctx, after, limit, false)
}

func (p port) SaveHistory(ctx context.Context, after int64, limit int) (libraryport.HistoryPage, error) {
	return p.history(ctx, after, limit, true)
}

func (p port) history(ctx context.Context, after int64, limit int, review bool) (libraryport.HistoryPage, error) {
	m := p.m
	if limit < 1 || limit > portPageHistory {
		limit = portPageHistory
	}
	// Hold barrier below any pending write so Clear never lets learning skip it.
	var barrier int64
	if err := m.store.db.R.GetContext(ctx, &barrier, `SELECT coalesce(min(id),9223372036854775807) FROM library_changes WHERE parent IS NULL AND id > ? AND state IN ('queued','writing')`, after); err != nil {
		return libraryport.HistoryPage{}, err
	}
	var rows []changeRow
	if err := m.store.db.R.SelectContext(ctx, &rows, `SELECT `+changeCols+` FROM library_changes
		WHERE parent IS NULL AND id > ? AND id < ? ORDER BY id LIMIT ?`, after, barrier, limit); err != nil {
		return libraryport.HistoryPage{}, err
	}
	trimmed, err := m.store.trimmedThrough(ctx, m.store.db.R)
	if err != nil {
		return libraryport.HistoryPage{}, err
	}
	out := libraryport.HistoryPage{Changes: []libraryport.HistoryChange{}, Next: after, TrimmedThrough: min(trimmed, barrier-1)}
	for _, r := range rows {
		hc, err := p.historyChange(ctx, r, review)
		if err != nil {
			return libraryport.HistoryPage{}, err
		}
		out.Changes = append(out.Changes, hc)
		out.Next = r.ID
	}
	return out, nil
}

func (p port) historyChange(ctx context.Context, r changeRow, review bool) (libraryport.HistoryChange, error) {
	m := p.m
	j := m.changeJSON(ctx, r)
	hc := libraryport.HistoryChange{ID: r.ID, Kind: r.Kind, Target: r.Target, Origin: deref(r.Origin), AuthorID: deref(r.AuthorID),
		Author: j.Author, Folder: r.Folder, Title: r.Title, Artist: r.Artist, State: r.State, Undone: r.Undone,
		CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339Nano), Files: []libraryport.HistoryFile{}}
	if j.Run != nil {
		if r.Kind == KindSave {
			hc.Kind = "run"
		}
		return hc, nil
	}
	if r.Kind == KindDelete || r.Kind == KindUpload {
		return hc, nil
	}
	files, err := m.store.changeFiles(ctx, r.ID)
	if err != nil {
		return hc, err
	}
	if !review && len(files) > historyFiles {
		files, hc.Truncated = files[:historyFiles], true
	}
	for _, f := range files {
		pf := libraryport.PreviewFile{Path: f.Path, Keys: portKeys(diffKeys(f.Before, f.After)), CoverBefore: f.CoverBefore, CoverAfter: f.CoverAfter}
		if f.Kind == fileAudio {
			if id, err := m.store.fileByPath(ctx, f.Path); err == nil {
				pf.TrackID = id
			}
		}
		hf := libraryport.HistoryFile{PreviewFile: pf, Written: f.Written}
		if review && f.Kind == fileAudio {
			keys := map[string][]string{}
			for k, vs := range f.After {
				keys[k] = vs
			}
			for k := range f.Before {
				if _, ok := keys[k]; !ok {
					keys[k] = nil
				}
			}
			ft := tagio.FormatOf(f.Path)
			for k, vs := range keys {
				tag := libraryport.Tag{Key: k, Values: vs}
				for _, field := range tagio.FieldsOf(ft, k) {
					tag.Fields = append(tag.Fields, field.Name)
				}
				hf.Tags = append(hf.Tags, tag)
			}
		}
		hc.Files = append(hc.Files, hf)
	}
	return hc, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func portKeys(ks []keyChangeJSON) []libraryport.KeyChange {
	out := make([]libraryport.KeyChange, len(ks))
	for i, k := range ks {
		out[i] = libraryport.KeyChange{Key: k.Key, Before: k.Before, After: k.After}
	}
	return out
}

func (p port) Changes(ctx context.Context, ids []int64) (map[int64]libraryport.ChangeStatus, error) {
	return p.changes(ctx, p.m.store.db.R, ids)
}

func (p port) ChangesTx(ctx context.Context, tx *sqlx.Tx, ids []int64) (map[int64]libraryport.ChangeStatus, error) {
	return p.changes(ctx, tx, ids)
}

func (p port) changes(ctx context.Context, q sqlx.QueryerContext, ids []int64) (map[int64]libraryport.ChangeStatus, error) {
	out := map[int64]libraryport.ChangeStatus{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := selectIn[changeRow](ctx, q, `SELECT `+changeCols+` FROM library_changes WHERE id IN (?)`, ids)
	if err != nil || len(rows) == 0 {
		return out, err
	}
	foundIDs := make([]int64, 0, len(rows))
	targets := make([]int64, 0, len(rows)*2)
	for _, c := range rows {
		foundIDs = append(foundIDs, c.ID)
		targets = append(targets, c.ID)
		if c.Parent != nil {
			targets = append(targets, *c.Parent)
		}
	}
	type fileCount struct {
		ID      int64 `db:"id"`
		Files   int   `db:"files"`
		Written int   `db:"written"`
	}
	drows, err := selectIn[fileCount](ctx, q, `SELECT change_id AS id, count(*) AS files, coalesce(sum(written), 0) AS written FROM library_change_files WHERE change_id IN (?) GROUP BY change_id`, foundIDs)
	if err != nil {
		return nil, err
	}
	crows, err := selectIn[fileCount](ctx, q, `SELECT c.parent AS id, count(*) AS files, coalesce(sum(f.written), 0) AS written FROM library_change_files f JOIN library_changes c ON c.id = f.change_id WHERE c.parent IN (?) GROUP BY c.parent`, foundIDs)
	if err != nil {
		return nil, err
	}
	ut, err := selectIn[int64](ctx, q, `SELECT DISTINCT target FROM library_changes WHERE target IN (?) AND kind = ? AND state IN (?, ?)`, targets, KindUndo, StateQueued, StateWriting)
	if err != nil {
		return nil, err
	}
	counts := map[int64]fileCount{}
	for _, r := range append(drows, crows...) {
		fc := counts[r.ID]
		fc.Files += r.Files
		fc.Written += r.Written
		counts[r.ID] = fc
	}
	undoing := map[int64]bool{}
	for _, t := range ut {
		undoing[t] = true
	}
	for _, c := range rows {
		fc := counts[c.ID]
		st := libraryport.ChangeStatus{ID: c.ID, State: c.State, Reason: c.Reason, Error: c.Error, Undone: c.Undone,
			Undoing: undoing[c.ID] || (c.Parent != nil && undoing[*c.Parent]), Files: fc.Files, Written: fc.Written}
		if !c.FinishedAt.IsZero() {
			s := c.FinishedAt.UTC().Format(time.RFC3339)
			st.FinishedAt = &s
		}
		out[c.ID] = st
	}
	return out, nil
}

func (m *Module) keep(b []byte) (libraryport.Image, error) {
	m.coverInputMu.Lock()
	defer m.coverInputMu.Unlock()
	return m.keepUnlocked(b)
}

func (m *Module) keepUnlocked(b []byte) (libraryport.Image, error) {
	info, err := inspect(b)
	if err != nil {
		return libraryport.Image{}, refused(err)
	}
	// Bound dimensions before decoding untrusted artwork to prevent memory exhaustion.
	if info.Width < 1 || info.Height < 1 || info.Width > 16384 || info.Height > 16384 || int64(info.Width)*int64(info.Height) > 40_000_000 {
		return libraryport.Image{}, fmt.Errorf("%w: artwork is limited to 40 million pixels and 16384 pixels per side", libraryport.ErrRefused)
	}
	if _, _, err := image.Decode(bytes.NewReader(b)); err != nil {
		return libraryport.Image{}, fmt.Errorf("%w: the image cannot be decoded", libraryport.ErrRefused)
	}
	if err := m.keepPreviewCover(b); err != nil {
		return libraryport.Image{}, err
	}
	return libraryport.Image{ID: info.ID, MIME: info.MIME, Width: info.Width, Height: info.Height, Size: info.Size}, nil
}

func (p port) PutCover(_ context.Context, b []byte) (libraryport.Image, error) {
	if len(b) > uploadLimit {
		return libraryport.Image{}, fmt.Errorf("%w: a cover is up to 32 MiB", libraryport.ErrRefused)
	}
	return p.m.keep(b)
}

func (p port) MaterializeOffer(ctx context.Context, offer string) (libraryport.Image, error) {
	r, err := p.m.store.remote(ctx, offer)
	if err != nil {
		return libraryport.Image{}, notFound(err)
	}
	b, err := p.m.fetchImage(ctx, r.URL)
	if errors.Is(err, tagio.ErrRefused) {
		return libraryport.Image{}, fmt.Errorf("%w: the image is over 32 MiB", libraryport.ErrRefused)
	}
	if err != nil {
		p.m.log.Warn("library: fetch a suggested cover", "error", err)
		return libraryport.Image{}, errors.New("the image can't be fetched")
	}
	return p.m.keep(b)
}

func (p port) CoverInfo(_ context.Context, id string) (libraryport.Image, error) {
	p.m.coverInputMu.Lock()
	defer p.m.coverInputMu.Unlock()
	b, err := p.m.covers.get(id)
	if err != nil {
		return libraryport.Image{}, notFound(err)
	}
	return p.m.keepUnlocked(b)
}

func (p port) CoverBytes(_ context.Context, id string) ([]byte, error) {
	b, err := p.m.covers.get(id)
	return b, notFound(err)
}

func (p port) Pin(ctx context.Context, tx *sqlx.Tx, holder string, ids []string) error {
	if holder == "" || len(holder) > 200 {
		return fmt.Errorf("%w: a pin's holder is 1 to 200 characters", libraryport.ErrRefused)
	}
	now := db.At(time.Now())
	for _, id := range ids {
		if !coverID.MatchString(id) {
			return fmt.Errorf("%w: cover %q", libraryport.ErrNotFound, id)
		}
		if !p.m.recentlyChecked(id) {
			var n int
			if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM library_cover_pins WHERE cover = ?`, id); err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: cover %s isn't checked; read it with CoverInfo before the transaction", libraryport.ErrNotFound, id)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_cover_pins (holder, cover, created_at) VALUES (?, ?, ?) ON CONFLICT (holder, cover) DO NOTHING`, holder, id, now); err != nil {
			return err
		}
	}
	return nil
}

func (port) Unpin(ctx context.Context, tx *sqlx.Tx, holder string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM library_cover_pins WHERE holder = ?`, holder)
	return err
}

type portStored struct {
	AlbumID int64        `json:"album_id"`
	Folder  string       `json:"folder"`
	Title   string       `json:"title"`
	Artist  string       `json:"artist"`
	Change  storedChange `json:"change"`
}

type planCache struct {
	reads      *tagio.ReadCache
	files      map[int64]*file
	albumOf    map[string]int64
	albums     map[int64]albumRow
	albumFiles map[int64][]*file
}

func newPlanCache() *planCache {
	return &planCache{
		reads: tagio.NewReadCache(), files: map[int64]*file{},
		albumOf: map[string]int64{}, albums: map[int64]albumRow{}, albumFiles: map[int64][]*file{},
	}
}

func (p port) Plan(ctx context.Context, r libraryport.PlanRequest) (libraryport.Plan, error) {
	return p.planOne(ctx, r, newPlanCache())
}

func (p port) PlanBatch(ctx context.Context, rs []libraryport.PlanRequest) ([]libraryport.Plan, error) {
	return p.planBatch(ctx, rs, newPlanCache())
}

func (p port) planBatch(ctx context.Context, rs []libraryport.PlanRequest, cache *planCache) ([]libraryport.Plan, error) {
	if len(rs) == 0 {
		return nil, nil
	}
	if err := p.warmPlanCache(ctx, rs, cache, true); err != nil {
		return nil, err
	}
	out := make([]libraryport.Plan, len(rs))
	for i, r := range rs {
		pl, err := p.planOne(ctx, r, cache)
		if err != nil {
			return nil, err
		}
		out[i] = pl
	}
	return out, nil
}

func (p port) Matches(ctx context.Context, rs []libraryport.PlanRequest) ([]bool, error) {
	if len(rs) == 0 {
		return nil, nil
	}
	cache := newPlanCache()
	if err := p.warmPlanCache(ctx, rs, cache, false); err != nil {
		return nil, err
	}
	out := make([]bool, len(rs))
	for i, r := range rs {
		ok, err := p.matchesOne(ctx, r, cache)
		if err != nil {
			return nil, err
		}
		out[i] = ok
	}
	return out, nil
}

func (p port) warmPlanCache(ctx context.Context, rs []libraryport.PlanRequest, cache *planCache, prefetchAudio bool) error {
	var needIDs []int64
	seenID := map[int64]bool{}
	for _, r := range rs {
		for _, f := range r.Files {
			if _, ok := cache.files[f.TrackID]; !ok && !seenID[f.TrackID] {
				seenID[f.TrackID] = true
				needIDs = append(needIDs, f.TrackID)
			}
		}
	}
	if len(needIDs) > 0 {
		loaded, err := p.m.store.filesByIDs(ctx, needIDs)
		if err != nil {
			return err
		}
		for id, f := range loaded {
			cache.files[id] = f
		}
	}
	var needPaths, absPaths []string
	for _, id := range needIDs {
		if f := cache.files[id]; f != nil {
			if _, ok := cache.albumOf[f.Path]; !ok {
				needPaths = append(needPaths, f.Path)
			}
			if prefetchAudio {
				absPaths = append(absPaths, p.m.abs(f.Path))
			}
		}
	}
	if len(needPaths) > 0 {
		albums, err := p.m.store.albumsOf(ctx, needPaths)
		if err != nil {
			return err
		}
		for path, aid := range albums {
			cache.albumOf[path] = aid
		}
	}
	if prefetchAudio && len(absPaths) > 1 {
		cache.reads.Prefetch(absPaths)
	}
	return nil
}

// resolvePlanTarget validates that all track IDs belong to one live album and loads its files.
func (p port) resolvePlanTarget(ctx context.Context, order []int64, cache *planCache) (row albumRow, files []*file, byID map[int64]*file, refusal *libraryport.Refusal, err error) {
	m := p.m
	regroup := func(msg string, track int64) (albumRow, []*file, map[int64]*file, *libraryport.Refusal, error) {
		return albumRow{}, nil, nil, &libraryport.Refusal{Error: msg, Reason: "regrouped", TrackID: track}, nil
	}
	var albumID int64
	for _, id := range order {
		f, ok := cache.files[id]
		if !ok {
			if f, err = m.store.fileByID(ctx, id); errors.Is(err, errNotFound) {
				return regroup(fmt.Sprintf("track %d is gone from the library", id), id)
			} else if err != nil {
				return albumRow{}, nil, nil, nil, err
			}
			cache.files[id] = f
		}
		a, ok := cache.albumOf[f.Path]
		if !ok {
			if a, err = m.store.albumOf(ctx, f.Path); err != nil {
				return albumRow{}, nil, nil, nil, err
			}
			cache.albumOf[f.Path] = a
		}
		if a == 0 {
			return regroup(fmt.Sprintf("track %d is on no album now", id), id)
		}
		if albumID != 0 && a != albumID {
			return regroup("the tracks are on more than one album now", id)
		}
		albumID = a
	}
	row, ok := cache.albums[albumID]
	if !ok {
		if row, err = m.store.album(ctx, albumID); errors.Is(err, errNotFound) {
			return regroup("the album is gone from the library", 0)
		} else if err != nil {
			return albumRow{}, nil, nil, nil, err
		}
		cache.albums[albumID] = row
	}
	files, ok = cache.albumFiles[albumID]
	if !ok {
		if files, err = m.store.albumFiles(ctx, albumID); err != nil {
			return albumRow{}, nil, nil, nil, err
		}
		cache.albumFiles[albumID] = files
	}
	byID = make(map[int64]*file, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	return row, files, byID, nil, nil
}

func collectPlanEdits(r libraryport.PlanRequest) (order []int64, edits map[int64][]editJSON, total int) {
	edits = map[int64][]editJSON{}
	for _, f := range r.Files {
		if _, ok := edits[f.TrackID]; !ok {
			order = append(order, f.TrackID)
			edits[f.TrackID] = []editJSON{}
		}
		for _, e := range f.Edits {
			edits[f.TrackID] = append(edits[f.TrackID], editJSON{Field: e.Field, Key: e.Key, Values: e.Values, Anchor: e.Anchor})
			total++
		}
	}
	return order, edits, total
}

func (p port) matchesOne(ctx context.Context, r libraryport.PlanRequest, cache *planCache) (bool, error) {
	if len(r.Files) == 0 {
		return false, nil
	}
	order, edits, n := collectPlanEdits(r)
	if n > maxEdits {
		return false, nil
	}
	row, files, byID, ref, err := p.resolvePlanTarget(ctx, order, cache)
	if err != nil || ref != nil {
		return false, err
	}
	prefetch := make([]string, 0, len(order))
	for _, id := range order {
		if (len(edits[id]) > 0 || r.Cover != nil) && byID[id] != nil {
			prefetch = append(prefetch, p.m.abs(byID[id].Path))
		}
	}
	cache.reads.Prefetch(prefetch)
	for _, id := range order {
		f := byID[id]
		if f == nil {
			return false, nil
		}
		if len(edits[id]) == 0 {
			continue
		}
		tf, err := cache.reads.Read(p.m.abs(f.Path))
		if err != nil {
			return false, nil
		}
		te := make([]tagio.Edit, len(edits[id]))
		for i, e := range edits[id] {
			te[i] = e.edit()
		}
		if _, changed, err := tf.Apply(te); err != nil || len(changed) > 0 {
			return false, nil
		}
	}
	if r.Cover != nil {
		ce := &coverEdit{Upload: r.Cover.Image, Delete: r.Cover.Remove, EveryTrack: r.Cover.EveryTrack, doneChanges: r.Cover.DoneChanges}
		return p.m.coverMatches(ctx, row, files, ce, cache.reads)
	}
	return true, nil
}

func (p port) planOne(ctx context.Context, r libraryport.PlanRequest, cache *planCache) (libraryport.Plan, error) {
	m := p.m
	stop := func(albumID int64, reason, msg string, track int64) (libraryport.Plan, error) {
		return libraryport.Plan{AlbumID: albumID, Refusal: &libraryport.Refusal{Error: msg, Reason: reason, TrackID: track}}, nil
	}
	if len(r.Files) == 0 {
		return stop(0, ReasonRefused, "a plan names at least one track", 0)
	}
	order, edits, n := collectPlanEdits(r)
	if n > maxEdits {
		return stop(0, ReasonRefused, "a plan holds up to "+strconv.Itoa(maxEdits)+" edits", 0)
	}
	row, files, byID, ref, err := p.resolvePlanTarget(ctx, order, cache)
	if err != nil {
		return libraryport.Plan{}, err
	}
	if ref != nil {
		return libraryport.Plan{Refusal: ref}, nil
	}
	var b saveBody
	if r.Cover != nil {
		for _, f := range files {
			if _, ok := edits[f.ID]; !ok {
				order = append(order, f.ID)
				edits[f.ID] = []editJSON{}
			}
		}
		b.Cover = &coverEdit{Upload: r.Cover.Image, Delete: r.Cover.Remove, EveryTrack: r.Cover.EveryTrack, doneChanges: r.Cover.DoneChanges}
	}
	prefetch := make([]string, 0, len(order))
	for _, id := range order {
		if f := byID[id]; f != nil {
			prefetch = append(prefetch, m.abs(f.Path))
		}
	}
	cache.reads.Prefetch(prefetch)
	for _, id := range order {
		f := byID[id]
		if f == nil {
			return stop(row.ID, "regrouped", fmt.Sprintf("track %d is not on the album now", id), id)
		}
		abs := m.abs(f.Path)
		tf, err := cache.reads.Read(abs)
		if err != nil {
			_, st, err := m.stopFor(&tagio.FileError{Path: abs, Err: err}, map[string]int64{abs: id})
			if err != nil {
				return libraryport.Plan{}, err
			}
			return stop(row.ID, st.body.Reason, st.body.Error, id)
		}
		b.Tracks = append(b.Tracks, trackEdits{ID: id, Revision: tf.Revision(), Edits: edits[id]})
	}
	ps, st, err := m.planSaveWithCache(ctx, row, files, b, cache.reads)
	if err != nil {
		return libraryport.Plan{}, err
	}
	if st != nil {
		if st.unchanged {
			return stop(row.ID, libraryport.ReasonUnchanged, st.body.Error, 0)
		}
		return stop(row.ID, st.body.Reason, st.body.Error, st.body.Track)
	}
	preview, err := m.preview(ps, byID, cache.reads)
	if err != nil {
		return libraryport.Plan{}, err
	}
	stored, err := json.Marshal(portStored{AlbumID: row.ID, Folder: row.Folder, Title: row.Title, Artist: row.Artist, Change: ps.stored})
	if err != nil {
		return libraryport.Plan{}, err
	}
	out := libraryport.Plan{AlbumID: row.ID, Preview: preview, Stored: stored, Missing: []string{}}
	for _, w := range preview.Warnings {
		if !slices.Contains(r.Confirm, w.Kind) && !slices.Contains(out.Missing, w.Kind) {
			out.Missing = append(out.Missing, w.Kind)
		}
	}
	return out, nil
}

type previewDigestFile struct {
	Path        string                  `json:"path"`
	Keys        []libraryport.KeyChange `json:"keys"`
	CoverBefore string                  `json:"cover_before"`
	CoverAfter  string                  `json:"cover_after"`
}

type previewDigest struct {
	Album    libraryport.PreviewAlbum   `json:"album"`
	Members  []string                   `json:"members"`
	Files    []previewDigestFile        `json:"files"`
	Folder   []libraryport.PreviewCover `json:"folder"`
	Warnings []libraryport.Warning      `json:"warnings"`
}

func (m *Module) preview(ps plannedSave, byID map[int64]*file, cache *tagio.ReadCache) (libraryport.Preview, error) {
	trackOf := make(map[string]int64, len(byID))
	for _, f := range byID {
		trackOf[f.Path] = f.ID
	}
	covers := map[string]string{}
	for _, f := range ps.stored.Files {
		if f.Cover != nil {
			covers[f.Path] = f.Cover.ID
		}
	}
	out := libraryport.Preview{
		Album:    libraryport.PreviewAlbum{ID: ps.row.ID, Folder: ps.row.Folder, Title: ps.row.Title, Artist: ps.row.Artist},
		Files:    []libraryport.PreviewFile{},
		Folder:   []libraryport.PreviewCover{},
		Warnings: []libraryport.Warning{},
	}
	kept := map[string]bool{}
	touchCover := func(id string) error {
		if id == "" || kept[id] {
			return nil
		}
		if !m.covers.exists(id) {
			return errNotFound
		}
		if err := m.covers.touch(id, time.Now()); err != nil {
			return err
		}
		m.checked(id)
		kept[id] = true
		return nil
	}
	keepBytes := func(id string, b []byte) error {
		if len(b) == 0 || kept[id] {
			return nil
		}
		if err := m.keepPreviewCover(b); err != nil {
			return err
		}
		kept[id] = true
		return nil
	}
	for _, pf := range ps.planned.Files {
		rel := m.rel(pf.Path)
		f := libraryport.PreviewFile{TrackID: trackOf[rel], Path: rel, Keys: portKeys(diffKeys(pf.Before, pf.After))}
		if after, ok := covers[rel]; ok {
			before, err := cacheFrontCover(cache, pf.Path)
			if err != nil {
				return out, err
			}
			f.CoverBefore, f.CoverAfter = coverHash(before), after
			if err := keepBytes(f.CoverBefore, before); err != nil {
				return out, err
			}
			if err := touchCover(after); err != nil {
				return out, err
			}
		}
		if len(f.Keys) > 0 || f.CoverBefore != f.CoverAfter {
			out.Files = append(out.Files, f)
		}
	}
	slices.SortFunc(out.Files, func(a, b libraryport.PreviewFile) int { return strings.Compare(a.Path, b.Path) })
	for _, op := range ps.stored.Folder {
		if op.Was != "" {
			hash, b, err := fileHash(m.abs(op.Path))
			if err != nil {
				return out, err
			}
			if hash != op.Was {
				return out, fmt.Errorf("%w: artwork changed during preview", tagio.ErrConflict)
			}
			if err := keepBytes(op.Was, b); err != nil {
				return out, err
			}
		}
		if err := touchCover(op.ID); err != nil {
			return out, err
		}
		out.Folder = append(out.Folder, libraryport.PreviewCover{Path: op.Path, Before: op.Was, After: op.ID})
	}
	slices.SortFunc(out.Folder, func(a, b libraryport.PreviewCover) int { return strings.Compare(a.Path, b.Path) })
	for _, w := range ps.warns {
		out.Warnings = append(out.Warnings, libraryport.Warning{Kind: w.Kind, Message: w.Message})
	}
	slices.SortStableFunc(out.Warnings, func(a, b libraryport.Warning) int { return strings.Compare(a.Kind, b.Kind) })

	d := previewDigest{Album: out.Album, Folder: out.Folder, Warnings: out.Warnings}
	d.Album.ID = 0
	for _, f := range byID {
		d.Members = append(d.Members, f.Path)
	}
	slices.Sort(d.Members)
	for _, f := range out.Files {
		d.Files = append(d.Files, previewDigestFile{f.Path, f.Keys, f.CoverBefore, f.CoverAfter})
	}
	b, err := json.Marshal(d)
	if err != nil {
		return out, err
	}
	sum := sha256.Sum256(b)
	out.Digest = hex.EncodeToString(sum[:])
	return out, nil
}

func (m *Module) keepPreviewCover(b []byte) error {
	id, err := m.covers.put(b)
	if err != nil {
		return err
	}
	if err := m.covers.touch(id, time.Now()); err != nil {
		return err
	}
	m.checked(id)
	return nil
}

func (p port) Enqueue(ctx context.Context, tx *sqlx.Tx, pl libraryport.Plan, origin string) (int64, func(), error) {
	m := p.m
	if pl.Refusal != nil {
		return 0, nil, fmt.Errorf("%w: %s", libraryport.ErrRefused, pl.Refusal.Error)
	}
	if len(pl.Missing) > 0 {
		return 0, nil, fmt.Errorf("%w: %s", libraryport.ErrMissingConfirm, strings.Join(pl.Missing, ", "))
	}
	var ps portStored
	if err := json.Unmarshal(pl.Stored, &ps); err != nil || ps.AlbumID == 0 || len(ps.Change.Files) == 0 && len(ps.Change.Folder) == 0 {
		return 0, nil, fmt.Errorf("%w: the plan holds no change", libraryport.ErrRefused)
	}
	req, err := json.Marshal(ps.Change)
	if err != nil {
		return 0, nil, err
	}
	cr := changeRow{Kind: KindSave, AlbumID: ps.AlbumID, Folder: ps.Folder, Title: ps.Title, Artist: ps.Artist,
		State: StateQueued, Request: string(req), CreatedAt: db.At(time.Now())}
	if origin != "" {
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM library_changes WHERE origin = ?`, origin); err != nil {
			return 0, nil, err
		}
		if n > 0 {
			return 0, nil, libraryport.ErrOriginTaken
		}
		cr.Origin = &origin
	}
	if err := m.queueJobTx(ctx, tx, &cr, "web", WriteJob); err != nil {
		if strings.Contains(err.Error(), "library_changes.origin") {
			return 0, nil, libraryport.ErrOriginTaken
		}
		return 0, nil, err
	}
	return cr.ID, func() { m.jobs.Kick(); m.publishChange(context.WithoutCancel(ctx), cr) }, nil
}

func (cs coverStore) touch(id string, at time.Time) error {
	for _, ext := range storeExts {
		if err := os.Chtimes(filepath.Join(cs.dir, id+ext), at, at); err == nil || !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return errNotFound
}
