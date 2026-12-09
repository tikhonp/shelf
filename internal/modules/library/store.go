package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
)

type countsCache struct {
	mu  sync.Mutex
	gen uint64
	ok  bool
	val counts
}

// store keeps the index in the module's tables.
type store struct {
	db            *db.DB
	historyReader libraryport.HistoryReader
	countsCache   *countsCache
}

type fileRow struct {
	ID        int64   `db:"id"`
	Path      string  `db:"path"`
	Size      int64   `db:"size"`
	ModNS     int64   `db:"mtime_ns"`
	Revision  string  `db:"revision"`
	Rules     string  `db:"rules"`
	Version   int     `db:"version"`
	Error     string  `db:"error"`
	FirstSeen db.Time `db:"first_seen"`
	Facts     string  `db:"facts"`
	AlbumID   *int64  `db:"album_id"`
}

func (r fileRow) file() (*file, error) {
	f := &file{ID: r.ID, Path: r.Path, Size: r.Size, ModNS: r.ModNS, Revision: r.Revision, Rules: r.Rules,
		Version: r.Version, Error: r.Error, FirstSeen: r.FirstSeen.Time}
	if err := json.Unmarshal([]byte(r.Facts), &f.Facts); err != nil {
		return nil, fmt.Errorf("library: facts of %s: %w", r.Path, err)
	}
	return f, nil
}

func decodeFiles(rows []fileRow) ([]*file, error) {
	out := make([]*file, 0, len(rows))
	for _, r := range rows {
		f, err := r.file()
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

const (
	fileCols      = `id, path, size, mtime_ns, revision, rules, version, error, first_seen, facts, album_id`
	albumCols     = `id, folder, nd_id, title, artist, year, tracks, quality, length_ms, size, added_at, has_mbid, lamp, issues, source_info, cover_v`
	rulesKey      = "navidrome_config"
	sqlBatchLimit = 500
)

var errNotFound = errors.New("library: not found")

func mapNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound
	}
	return err
}

func uniqKeys[K comparable](keys []K) []K {
	seen := make(map[K]struct{}, len(keys))
	out := make([]K, 0, len(keys))
	for _, k := range keys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	return out
}

// selectIn executes a query containing one IN (?) placeholder across chunks of sqlBatchLimit.
func selectIn[T any, K comparable](ctx context.Context, q sqlx.QueryerContext, query string, keys []K, extra ...any) ([]T, error) {
	uniq := uniqKeys(keys)
	if len(uniq) == 0 {
		return nil, nil
	}
	var out []T
	for start := 0; start < len(uniq); start += sqlBatchLimit {
		inArgs := append([]any{uniq[start:min(start+sqlBatchLimit, len(uniq))]}, extra...)
		sqlStr, args, err := sqlx.In(query, inArgs...)
		if err != nil {
			return nil, err
		}
		var chunk []T
		if err := sqlx.SelectContext(ctx, q, &chunk, sqlStr, args...); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

func (s store) files(ctx context.Context) ([]*file, error) {
	var rows []fileRow
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT `+fileCols+` FROM library_files`); err != nil {
		return nil, err
	}
	return decodeFiles(rows)
}

func (s store) albumFiles(ctx context.Context, albumID int64) ([]*file, error) {
	var rows []fileRow
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT `+fileCols+` FROM library_files WHERE album_id = ?`, albumID); err != nil {
		return nil, err
	}
	return decodeFiles(rows)
}

func (s store) fileByID(ctx context.Context, id int64) (*file, error) {
	var r fileRow
	if err := s.db.R.GetContext(ctx, &r, `SELECT `+fileCols+` FROM library_files WHERE id = ?`, id); err != nil {
		return nil, mapNoRows(err)
	}
	return r.file()
}

// saveFiles writes changed files and removes gone ones. A new file gets its row ID here.
func (s store) saveFiles(ctx context.Context, changed []*file, gone []int64) error {
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		for _, id := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM library_files WHERE id = ?`, id); err != nil {
				return err
			}
		}
		for _, f := range changed {
			facts, err := json.Marshal(f.Facts)
			if err != nil {
				return err
			}
			if f.ID == 0 {
				err = tx.GetContext(ctx, &f.ID, `INSERT INTO library_files (path, size, mtime_ns, revision, rules, version, error, first_seen, facts)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
					f.Path, f.Size, f.ModNS, f.Revision, f.Rules, f.Version, cut(f.Error, 1000), db.At(f.FirstSeen), string(facts))
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE library_files SET size = ?, mtime_ns = ?, revision = ?, rules = ?, version = ?,
					error = ?, facts = ? WHERE id = ?`,
					f.Size, f.ModNS, f.Revision, f.Rules, f.Version, cut(f.Error, 1000), string(facts), f.ID)
			}
			if err != nil {
				return fmt.Errorf("library: save %s: %w", f.Path, err)
			}
		}
		return nil
	})
}

// saveAlbums replaces the albums with the ones a walk found. An album keeps
// its row ID while its folder and Navidrome ID stay.
func (s store) saveAlbums(ctx context.Context, albums []*album) error {
	defer s.invalidateCounts()
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		for _, q := range []string{
			`CREATE TEMP TABLE IF NOT EXISTS library_keep (id INTEGER PRIMARY KEY)`,
			`DELETE FROM temp.library_keep`,
			// A file that left its album, or can't be read, belongs to none.
			`UPDATE library_files SET album_id = NULL WHERE album_id IS NOT NULL`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		for _, a := range albums {
			issues, err := json.Marshal(a.Issues)
			if err != nil {
				return err
			}
			src, err := json.Marshal(a.Source)
			if err != nil {
				return err
			}
			kinds := ","
			for _, is := range a.Issues {
				kinds += string(is.Kind) + ","
			}
			types := ","
			if len(a.Types) > 0 {
				types += strings.Join(a.Types, ",") + ","
			}
			genres, err := json.Marshal(nonNil(a.Genres))
			if err != nil {
				return err
			}
			var id int64
			err = tx.GetContext(ctx, &id, `INSERT INTO library_albums
				(folder, nd_id, title, artist, year, tracks, quality, length_ms, size, added_at, has_mbid, lamp, issues, kinds, search,
				source, source_info, types, genres, cover_v)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (folder, nd_id) DO UPDATE SET title = excluded.title, artist = excluded.artist, year = excluded.year,
					tracks = excluded.tracks, quality = excluded.quality, length_ms = excluded.length_ms, size = excluded.size,
					added_at = excluded.added_at, has_mbid = excluded.has_mbid, lamp = excluded.lamp, issues = excluded.issues,
					kinds = excluded.kinds, search = excluded.search, source = excluded.source, source_info = excluded.source_info,
					types = excluded.types, genres = excluded.genres, cover_v = excluded.cover_v
				RETURNING id`,
				a.Folder, a.AlbumID, a.Title, a.Artist, a.Year, len(a.Files), a.Quality, a.LengthMS, a.Size, db.At(a.Added),
				a.HasMBID, a.lamp(), string(issues), kinds, searchText(a.Title, a.Artist, a.Folder), a.Source.ID, string(src), types, string(genres), a.CoverV)
			if err != nil {
				return fmt.Errorf("library: save album %s: %w", a.Folder, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO temp.library_keep (id) VALUES (?)`, id); err != nil {
				return err
			}
			for _, f := range a.Files {
				if _, err := tx.ExecContext(ctx, `UPDATE library_files SET album_id = ? WHERE id = ?`, id, f.ID); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM library_albums WHERE id NOT IN (SELECT id FROM temp.library_keep)`)
		return err
	})
}

func (s store) invalidateCounts() {
	if s.countsCache == nil {
		return
	}
	s.countsCache.mu.Lock()
	s.countsCache.gen++
	s.countsCache.ok = false
	s.countsCache.mu.Unlock()
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// searchText is what a search matches, folded, so a search for "guns n' roses"
// finds a typographic apostrophe too.
func searchText(parts ...string) string { return fold(strings.Join(parts, "\n")) }

func fold(s string) string { return tagio.Fold(s) }

func (s store) stateGet(ctx context.Context, q sqlx.QueryerContext, key string) (string, bool, error) {
	var v string
	err := sqlx.GetContext(ctx, q, &v, `SELECT value FROM library_state WHERE key = ?`, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s store) cachedConfig(ctx context.Context) (tagio.NavidromeConfig, bool, error) {
	v, ok, err := s.stateGet(ctx, s.db.R, rulesKey)
	if !ok || err != nil {
		return tagio.NavidromeConfig{}, false, err
	}
	var c tagio.NavidromeConfig
	if err = json.Unmarshal([]byte(v), &c); err != nil {
		return tagio.NavidromeConfig{}, false, err
	}
	return c, true, nil
}

func (s store) cacheConfig(ctx context.Context, c tagio.NavidromeConfig) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.execWrite(ctx, `INSERT INTO library_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, rulesKey, string(b))
}

// albumRow is an album as the list reads it.
type albumRow struct {
	ID         int64   `db:"id"`
	Folder     string  `db:"folder"`
	NDID       string  `db:"nd_id"`
	Title      string  `db:"title"`
	Artist     string  `db:"artist"`
	Year       int     `db:"year"`
	Tracks     int     `db:"tracks"`
	Quality    string  `db:"quality"`
	LengthMS   int64   `db:"length_ms"`
	Size       int64   `db:"size"`
	AddedAt    db.Time `db:"added_at"`
	HasMBID    bool    `db:"has_mbid"`
	Lamp       bool    `db:"lamp"`
	Issues     string  `db:"issues"`
	SourceInfo string  `db:"source_info"`
	CoverV     string  `db:"cover_v"`
}

// listQuery is what the album list asks for.
type listQuery struct {
	Search string
	Filter string // "", "issues", "guide", "no_mbid" or a check's kind
	Folder string // top folder, such as "qobuz"
	Source string // source ID, or "none"
	Type   string // release type, lower case, or "none"
	Sort   string // "album", "artist", "year" or "added"
	Desc   bool
	Limit  int
	Offset int
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func like(s string) string { return likeEscaper.Replace(s) }

var albumOrders = map[string]string{
	"album":  "title COLLATE NOCASE %[1]s, artist COLLATE NOCASE %[1]s",
	"artist": "artist COLLATE NOCASE %[1]s, year %[1]s, title COLLATE NOCASE %[1]s",
	"year":   "year %[1]s, artist COLLATE NOCASE %[1]s, title COLLATE NOCASE %[1]s",
	"added":  "added_at %[1]s, folder %[1]s",
}

func (s store) albums(ctx context.Context, q listQuery) ([]albumRow, int, error) {
	var where []string
	var args []any
	add := func(cond string, a ...any) {
		where = append(where, cond)
		args = append(args, a...)
	}
	for _, w := range strings.Fields(fold(q.Search)) {
		add(`search LIKE ? ESCAPE '\'`, "%"+like(w)+"%")
	}
	switch q.Filter {
	case "":
	case "issues":
		add(`lamp = 1`)
	case "guide":
		add(`kinds LIKE '%,guide\_%' ESCAPE '\'`)
	case "no_mbid":
		add(`has_mbid = 0`)
	default:
		add(`kinds LIKE ? ESCAPE '\'`, "%,"+like(q.Filter)+",%")
	}
	if q.Folder != "" {
		add(`(folder = ? OR substr(folder, 1, ?) = ?)`, q.Folder, len(q.Folder)+1, q.Folder+"/")
	}
	switch q.Source {
	case "":
	case "none":
		add(`source = ''`)
	default:
		add(`source = ?`, q.Source)
	}
	switch q.Type {
	case "":
	case "none":
		add(`types = ','`)
	default:
		add(`types LIKE ? ESCAPE '\'`, "%,"+like(q.Type)+",%")
	}
	cond := ""
	if where != nil {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.db.R.GetContext(ctx, &total, `SELECT count(*) FROM library_albums`+cond, args...); err != nil {
		return nil, 0, err
	}
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	var rows []albumRow
	err := s.db.R.SelectContext(ctx, &rows, `SELECT `+albumCols+` FROM library_albums`+cond+
		` ORDER BY `+fmt.Sprintf(albumOrders[q.Sort], dir)+`, id `+dir+` LIMIT ? OFFSET ?`, append(args, q.Limit, q.Offset)...)
	return rows, total, err
}

func (s store) album(ctx context.Context, id int64) (albumRow, error) {
	var r albumRow
	err := s.db.R.GetContext(ctx, &r, `SELECT `+albumCols+` FROM library_albums WHERE id = ?`, id)
	return r, mapNoRows(err)
}

func (s store) folderAlbums(ctx context.Context, folder string) ([]albumRow, error) {
	var rows []albumRow
	err := s.db.R.SelectContext(ctx, &rows, `SELECT `+albumCols+` FROM library_albums WHERE folder = ?`, folder)
	return rows, err
}

// counts are the numbers the filter menu and genre list show.
type counts struct {
	Albums  int
	Issues  int
	Kinds   map[Kind]int
	Folders map[string]int
	Sources map[string]int
	Types   map[string]int
	Genres  map[string]int
	NoMBID  int
}

func (s store) counts(ctx context.Context) (counts, error) {
	var gen uint64
	if s.countsCache != nil {
		s.countsCache.mu.Lock()
		if s.countsCache.ok {
			val := s.countsCache.val
			s.countsCache.mu.Unlock()
			return val, nil
		}
		gen = s.countsCache.gen
		s.countsCache.mu.Unlock()
	}
	c := counts{Kinds: map[Kind]int{}, Folders: map[string]int{}, Sources: map[string]int{}, Types: map[string]int{}, Genres: map[string]int{}}
	var rows []struct {
		Folder  string `db:"folder"`
		Kinds   string `db:"kinds"`
		HasMBID bool   `db:"has_mbid"`
		Lamp    bool   `db:"lamp"`
		Source  string `db:"source"`
		Types   string `db:"types"`
		Genres  string `db:"genres"`
	}
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT folder, kinds, has_mbid, lamp, source, types, genres FROM library_albums`); err != nil {
		return c, err
	}
	for _, r := range rows {
		c.Albums++
		if r.Lamp {
			c.Issues++
		}
		top, _, _ := strings.Cut(r.Folder, "/")
		if r.Folder == "." {
			top = ""
		}
		c.Folders[top]++
		c.Sources[r.Source]++
		if r.Types == "," {
			c.Types["none"]++
		}
		for t := range strings.SplitSeq(strings.Trim(r.Types, ","), ",") {
			if t != "" {
				c.Types[t]++
			}
		}
		var gs []string
		if json.Unmarshal([]byte(r.Genres), &gs) == nil {
			for _, g := range gs {
				if g != "" {
					c.Genres[g]++
				}
			}
		}
		for k := range strings.SplitSeq(strings.Trim(r.Kinds, ","), ",") {
			if k != "" {
				c.Kinds[Kind(k)]++
			}
		}
		if !r.HasMBID {
			c.NoMBID++
		}
	}
	if s.countsCache != nil {
		s.countsCache.mu.Lock()
		if s.countsCache.gen == gen {
			s.countsCache.val = c
			s.countsCache.ok = true
		}
		s.countsCache.mu.Unlock()
	}
	return c, nil
}

func (s store) navidromeAlbums(ctx context.Context) (int, error) {
	var n int
	err := s.db.R.GetContext(ctx, &n, `SELECT count(DISTINCT nd_id) FROM library_albums`)
	return n, err
}

// albumIDTaken reports whether an album other than except has a Navidrome
// album ID, so a Save that moves tracks to it merges them in Navidrome.
func (s store) albumIDTaken(ctx context.Context, ndID string, except int64) (bool, error) {
	var n int
	err := s.db.R.GetContext(ctx, &n, `SELECT count(*) FROM library_albums WHERE nd_id = ? AND id != ?`, ndID, except)
	return n > 0, err
}

func (s store) albumOf(ctx context.Context, path string) (int64, error) {
	var id sql.NullInt64
	err := s.db.R.GetContext(ctx, &id, `SELECT album_id FROM library_files WHERE path = ?`, path)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id.Int64, err
}

func (s store) fileByPath(ctx context.Context, path string) (int64, error) {
	var id int64
	err := s.db.R.GetContext(ctx, &id, `SELECT id FROM library_files WHERE path = ?`, path)
	return id, mapNoRows(err)
}

func (s store) albumsOf(ctx context.Context, paths []string) (map[string]int64, error) {
	out := make(map[string]int64, len(paths))
	for _, p := range paths {
		out[p] = 0
	}
	type row struct {
		Path    string        `db:"path"`
		AlbumID sql.NullInt64 `db:"album_id"`
	}
	rows, err := selectIn[row](ctx, s.db.R, `SELECT path, album_id FROM library_files WHERE path IN (?)`, paths)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Path] = r.AlbumID.Int64
	}
	return out, nil
}

func (s store) filesByPaths(ctx context.Context, paths []string) (map[string]int64, error) {
	type row struct {
		ID   int64  `db:"id"`
		Path string `db:"path"`
	}
	rows, err := selectIn[row](ctx, s.db.R, `SELECT id, path FROM library_files WHERE path IN (?)`, paths)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Path] = r.ID
	}
	return out, nil
}

func (s store) filesByIDs(ctx context.Context, ids []int64) (map[int64]*file, error) {
	rows, err := selectIn[fileRow](ctx, s.db.R, `SELECT `+fileCols+` FROM library_files WHERE id IN (?)`, ids)
	if err != nil {
		return nil, err
	}
	files, err := decodeFiles(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*file, len(files))
	for _, f := range files {
		out[f.ID] = f
	}
	return out, nil
}

// albumTrackPaths returns track ID to relative path for an indexed album
// without reading any files from disk.
func (s store) albumTrackPaths(ctx context.Context, albumID int64) (map[int64]string, error) {
	var exists int
	if err := s.db.R.GetContext(ctx, &exists, `SELECT 1 FROM library_albums WHERE id = ?`, albumID); err != nil {
		return nil, mapNoRows(err)
	}
	var rows []struct {
		ID   int64  `db:"id"`
		Path string `db:"path"`
	}
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT id, path FROM library_files WHERE album_id = ?`, albumID); err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(rows))
	for _, r := range rows {
		out[r.ID] = r.Path
	}
	return out, nil
}

func (s store) albumCovers(ctx context.Context, ids []int64) (map[int64]string, error) {
	pos := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			pos = append(pos, id)
		}
	}
	type row struct {
		ID     int64  `db:"id"`
		CoverV string `db:"cover_v"`
	}
	rows, err := selectIn[row](ctx, s.db.R, `SELECT id, cover_v FROM library_albums WHERE id IN (?)`, pos)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(rows))
	for _, r := range rows {
		if r.CoverV != "" {
			out[r.ID] = r.CoverV
		}
	}
	return out, nil
}
