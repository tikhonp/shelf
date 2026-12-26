package library

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
)

func (m *Module) routes(api *echo.Group) {
	m.playlistRoutes(api)
	api.GET("/library/index", m.getIndex)
	api.POST("/library/index", m.postIndex)
	api.GET("/library/musicbrainz", m.getMusicBrainz)
	api.GET("/library/filters", m.filters)
	api.GET("/library/genres", m.genres)
	api.GET("/library/keys", m.keys)
	api.GET("/library/albums", m.list)
	api.GET("/library/albums/:id", m.get)
	api.GET("/library/tracks/:id/audio", m.audio)
	api.POST("/library/albums/:id/save", m.save)
	api.POST("/library/albums/:id/delete", m.deleteAlbum)
	api.GET("/library/changes/:id", m.getChange)
	api.POST("/library/changes/:id/undo", m.undo)
	api.POST("/library/changes/:id/redo", m.redo)
	api.POST("/library/covers", m.upload)
	api.GET("/library/covers/:id", m.getCover)
	api.GET("/library/albums/:id/cover", m.albumCover)
	api.POST("/library/albums/:id/cover/repair", m.repair)
	api.GET("/library/history", m.history)
	api.DELETE("/library/history", m.clearHistory)
	api.GET("/library/albums/:id/suggestions", m.suggestions)
	api.GET("/library/tracks/:id/suggestions", m.trackSuggestions)
	api.POST("/library/runs/preview", m.previewRun)
	api.POST("/library/runs", m.startRun)
	api.GET("/library/runs/current", m.currentRun)
	api.GET("/library/runs/:id", m.getRun)
	api.POST("/library/runs/:id/cancel", m.cancelRun)
	api.GET("/library/remote/:id", m.remoteImage)
	api.POST("/library/remote/:id/cover", m.remoteCover)
	api.GET("/library/uploads/check", m.checkUpload)
	api.POST("/library/uploads", m.createUpload)
	api.GET("/library/uploads/:id", m.getUpload)
	api.PUT("/library/uploads/:id/files/:file", m.putUploadChunk)
	api.POST("/library/uploads/:id/finish", m.finishUpload)
	api.DELETE("/library/uploads/:id", m.cancelUpload)
}

func (m *Module) getIndex(c *echo.Context) error {
	st := m.ix.status()
	st.UploadDir = m.resolvedUploadDir()
	st.CoverNames = nonNil(m.currentRules().CoverNames())
	return c.JSON(http.StatusOK, st)
}

func (m *Module) postIndex(c *echo.Context) error {
	st := m.ix.status()
	m.Kick()
	st.UploadDir = m.resolvedUploadDir()
	st.CoverNames = nonNil(m.currentRules().CoverNames())
	return c.JSON(http.StatusAccepted, st)
}

func httpNotFound(err error, what string) error {
	if errors.Is(err, errNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "no such "+what)
	}
	return err
}

func decodeConfirm(c *echo.Context) ([]string, error) {
	var b struct {
		Confirm []string `json:"confirm"`
	}
	if err := json.NewDecoder(c.Request().Body).Decode(&b); err != nil && !errors.Is(err, io.EOF) {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "the body is not JSON")
	}
	return b.Confirm, nil
}

type albumJSON struct {
	ID          int64       `json:"id"`
	Folder      string      `json:"folder"`
	Title       string      `json:"title"`
	Artist      string      `json:"artist"`
	Year        int         `json:"year"`
	Tracks      int         `json:"tracks"`
	Quality     string      `json:"quality"`
	Duration    float64     `json:"duration"`
	Size        int64       `json:"size"`
	AddedAt     string      `json:"added_at"`
	NavidromeID string      `json:"navidrome_id"`
	HasMBID     bool        `json:"has_mbid"`
	Lamp        bool        `json:"lamp"`
	Issues      []Issue     `json:"issues"`
	Source      AlbumSource `json:"source"`
	CoverV      string      `json:"cover_v,omitempty"`
}

func toJSON(r albumRow) albumJSON {
	j := albumJSON{ID: r.ID, Folder: r.Folder, Title: r.Title, Artist: r.Artist, Year: r.Year, Tracks: r.Tracks,
		Quality: r.Quality, Duration: float64(r.LengthMS) / 1000, Size: r.Size,
		AddedAt: r.AddedAt.UTC().Format(time.RFC3339), NavidromeID: r.NDID, HasMBID: r.HasMBID, Lamp: r.Lamp, CoverV: r.CoverV}
	if err := json.Unmarshal([]byte(r.Issues), &j.Issues); err != nil || j.Issues == nil {
		j.Issues = []Issue{}
	}
	_ = json.Unmarshal([]byte(r.SourceInfo), &j.Source)
	return j
}

type listJSON struct {
	Albums []albumJSON `json:"albums"`
	Total  int         `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
}

func (m *Module) list(c *echo.Context) error {
	q := listQuery{Search: strings.TrimSpace(c.QueryParam("q")), Folder: strings.Trim(c.QueryParam("folder"), "/"),
		Source: c.QueryParam("source"), Sort: "album", Limit: 100}
	if !m.validSource(q.Source) {
		return echo.NewHTTPError(http.StatusBadRequest, "unknown source "+strconv.Quote(q.Source))
	}
	if c.QueryParams().Has("type") {
		t, ok := releaseType(c.QueryParam("type"))
		if !ok || t == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "type must be a release type, such as ep, or none")
		}
		q.Type = t
	}
	switch f := c.QueryParam("filter"); {
	case f == "" || f == "all":
	case f == "issues" || f == "guide" || f == "no_mbid" || slices.Contains(Kinds, Kind(f)):
		q.Filter = f
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "unknown filter "+strconv.Quote(f))
	}
	switch s := c.QueryParam("sort"); s {
	case "":
	case "album", "artist", "year", "added":
		q.Sort = s
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "sort must be album, artist, year or added")
	}
	switch o := c.QueryParam("order"); o {
	case "", "asc":
	case "desc":
		q.Desc = true
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "order must be asc or desc")
	}
	var err error
	if q.Limit, err = intParam(c, "limit", 100, 1, 500); err != nil {
		return err
	}
	if q.Offset, err = intParam(c, "offset", 0, 0, 1<<30); err != nil {
		return err
	}
	rows, total, err := m.store.albums(c.Request().Context(), q)
	if err != nil {
		return err
	}
	out := listJSON{Albums: make([]albumJSON, len(rows)), Total: total, Limit: q.Limit, Offset: q.Offset}
	for i, r := range rows {
		out.Albums[i] = toJSON(r)
	}
	return c.JSON(http.StatusOK, out)
}

func intParam(c *echo.Context, name string, def, lo, hi int) (int, error) {
	v := c.QueryParam(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, echo.NewHTTPError(http.StatusBadRequest, name+" must be "+strconv.Itoa(lo)+" to "+strconv.Itoa(hi))
	}
	return n, nil
}

type countJSON struct {
	Name   string `json:"name"`
	Albums int    `json:"albums"`
}

type sourceCountJSON struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Albums int    `json:"albums"`
}

type filtersJSON struct {
	Albums   int               `json:"albums"`
	Issues   int               `json:"issues"`
	NoMBID   int               `json:"no_mbid"`
	Kinds    []countJSON       `json:"kinds"`
	Folders  []countJSON       `json:"folders"`
	Sources  []sourceCountJSON `json:"sources"`
	NoSource int               `json:"no_source"`
	Types    []countJSON       `json:"types"`
}

func releaseType(t string) (string, bool) {
	t = strings.ToLower(strings.TrimSpace(t))
	return t, !strings.ContainsFunc(t, func(r rune) bool { return r == ',' || unicode.IsControl(r) })
}

func (m *Module) validSource(id string) bool {
	if id == "" || id == "none" || id == UploadSourceID {
		return true
	}
	if m.sources == nil {
		return false
	}
	_, ok := m.sources.Get(id)
	return ok
}

func (m *Module) filters(c *echo.Context) error {
	n, err := m.store.counts(c.Request().Context())
	if err != nil {
		return err
	}
	out := filtersJSON{Albums: n.Albums, Issues: n.Issues, NoMBID: n.NoMBID, Kinds: []countJSON{}, Folders: []countJSON{},
		Sources: []sourceCountJSON{}, NoSource: n.Sources[""], Types: []countJSON{}}
	for _, s := range sourcesOf(m.sources) {
		if a := n.Sources[s.id]; a > 0 {
			out.Sources = append(out.Sources, sourceCountJSON{ID: s.id, Name: s.name, Albums: a})
		}
	}
	if a := n.Sources[UploadSourceID]; a > 0 {
		out.Sources = append(out.Sources, sourceCountJSON{ID: UploadSourceID, Name: UploadSourceName, Albums: a})
	}
	for _, k := range Kinds {
		out.Kinds = append(out.Kinds, countJSON{Name: string(k), Albums: n.Kinds[k]})
	}
	for f, a := range n.Folders {
		if f != "" {
			out.Folders = append(out.Folders, countJSON{Name: f, Albums: a})
		}
	}
	slices.SortFunc(out.Folders, func(a, b countJSON) int { return strings.Compare(a.Name, b.Name) })
	for t, a := range n.Types {
		out.Types = append(out.Types, countJSON{Name: t, Albums: a})
	}
	slices.SortFunc(out.Types, func(a, b countJSON) int {
		if (a.Name == "none") != (b.Name == "none") {
			if a.Name == "none" {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return c.JSON(http.StatusOK, out)
}

type genresJSON struct {
	Genres     []countJSON `json:"genres"`
	Separators []string    `json:"separators"`
	Ready      bool        `json:"ready"`
}

func (m *Module) genres(c *echo.Context) error {
	n, err := m.store.counts(c.Request().Context())
	if err != nil {
		return err
	}
	seps := m.currentRules().GenreSplit()
	if seps == nil {
		seps = []string{}
	}
	out := genresJSON{Genres: make([]countJSON, 0, len(n.Genres)), Separators: seps, Ready: m.ix.genresAreReady()}
	for name, albums := range n.Genres {
		if name != "" {
			out.Genres = append(out.Genres, countJSON{Name: name, Albums: albums})
		}
	}
	slices.SortFunc(out.Genres, func(a, b countJSON) int {
		return cmp.Or(
			cmp.Compare(b.Albums, a.Albums),
			strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)),
			strings.Compare(a.Name, b.Name),
		)
	})
	return c.JSON(http.StatusOK, out)
}

type keyField struct {
	Name  string `json:"name"`
	Key   string `json:"key"`
	Multi bool   `json:"multi"`
}

func (m *Module) keys(c *echo.Context) error {
	out := []keyField{}
	for _, f := range tagio.Fields() {
		out = append(out, keyField{Name: f.Name, Key: f.Key, Multi: f.Multi()})
	}
	return c.JSON(http.StatusOK, map[string][]keyField{"fields": out})
}

func idParam(c *echo.Context, what string) (int64, error) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, echo.NewHTTPError(http.StatusNotFound, "no such "+what)
	}
	return id, nil
}

type keyJSON struct {
	Key      string   `json:"key"`
	Fields   []string `json:"fields,omitempty"`
	Values   []string `json:"values"`
	ReadOnly bool     `json:"read_only,omitempty"`
}

type pictureJSON struct {
	Type        string `json:"type"`
	MIME        string `json:"mime"`
	Description string `json:"description"`
}

type trackJSON struct {
	ID       int64         `json:"id"`
	Path     string        `json:"path"`
	Disc     int           `json:"disc"`
	Track    int           `json:"track"`
	Title    string        `json:"title"`
	Artist   string        `json:"artist"`
	Duration float64       `json:"duration"`
	Quality  string        `json:"quality"`
	Format   string        `json:"format"`
	Size     int64         `json:"size"`
	Revision string        `json:"revision"`
	Error    string        `json:"error"`
	Issues   []Issue       `json:"issues"`
	Standard []keyJSON     `json:"standard"`
	Extended []keyJSON     `json:"extended"`
	Pictures []pictureJSON `json:"pictures"`
}

type detailJSON struct {
	albumJSON
	Tracks []trackJSON `json:"tracks"`
	Stale  bool        `json:"stale"`
}

func (m *Module) get(c *echo.Context) error {
	id, err := idParam(c, "album")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	out, opened, err := m.openAlbum(ctx, id)
	if err != nil {
		return httpNotFound(err, "album")
	}
	if bad := m.badCoversFor(ctx, out.Folder, opened.paths, opened.frontPaths); bad != nil {
		out.Issues = append(out.Issues, Issue{Kind: BadCover, Fields: bad})
		out.Lamp = true
	}
	if out.Stale {
		m.Kick()
	}
	return c.JSON(http.StatusOK, out)
}

type openedAlbum struct {
	paths      []string
	frontPaths []string
	front      map[int64]bool
}

func (m *Module) openAlbum(ctx context.Context, id int64) (detailJSON, openedAlbum, error) {
	opened := openedAlbum{front: map[int64]bool{}}
	row, err := m.store.album(ctx, id)
	if err != nil {
		return detailJSON{}, opened, err
	}
	indexed, err := m.store.albumFiles(ctx, id)
	if err != nil {
		return detailJSON{}, opened, err
	}
	rules := m.currentRules()
	out := detailJSON{albumJSON: toJSON(row), Tracks: []trackJSON{}}
	reads := tagio.NewReadCache()
	absPaths := make([]string, len(indexed))
	for i, old := range indexed {
		absPaths[i] = filepath.Join(m.root, filepath.FromSlash(old.Path))
	}
	reads.Prefetch(absPaths)
	var fresh []*file
	for i, old := range indexed {
		abs := absPaths[i]
		tj := trackJSON{ID: old.ID, Path: old.Path, Issues: []Issue{}, Standard: []keyJSON{}, Extended: []keyJSON{}, Pictures: []pictureJSON{}}
		tf, err := reads.Read(abs)
		if err != nil {
			tj.Error = strings.ReplaceAll(err.Error(), abs+": ", "")
			out.Stale = out.Stale || old.Error == ""
			out.Tracks = append(out.Tracks, tj)
			continue
		}
		f := &file{ID: old.ID, Path: old.Path, Size: tf.Size, ModNS: tf.ModTime.UnixNano(), Revision: tf.Revision(),
			FirstSeen: old.FirstSeen, Facts: read(rules, tf, old.Path)}
		out.Stale = out.Stale || f.Revision != old.Revision || f.Facts.AlbumID != row.NDID
		fresh = append(fresh, f)
		fc := f.Facts
		tj.Disc, tj.Track, tj.Title, tj.Artist = fc.Disc, fc.Track, fc.Title, fc.Artist
		tj.Duration, tj.Quality, tj.Format, tj.Size, tj.Revision = float64(fc.LengthMS)/1000, fc.quality().Short(), tf.Format.Name, tf.Size, f.Revision
		if fc.Issues != nil {
			tj.Issues = fc.Issues
		}
		standard, extended := tf.Groups()
		for _, k := range standard {
			kj := keyJSON{Key: k, Values: tf.Tags[k], ReadOnly: tf.Format.ReadOnly(k)}
			for _, fd := range tagio.FieldsOf(tf.Format, k) {
				kj.Fields = append(kj.Fields, fd.Name)
			}
			tj.Standard = append(tj.Standard, kj)
		}
		for _, k := range extended {
			tj.Extended = append(tj.Extended, keyJSON{Key: k, Values: tf.Tags[k]})
		}
		opened.front[old.ID] = tf.HasFrontCover()
		for _, p := range tf.Pictures {
			tj.Pictures = append(tj.Pictures, pictureJSON{Type: p.Type, MIME: p.MIME, Description: p.Description})
		}
		out.Tracks = append(out.Tracks, tj)
	}
	slices.SortFunc(out.Tracks, func(a, b trackJSON) int {
		return cmp.Or(cmp.Compare(a.Disc, b.Disc), cmp.Compare(a.Track, b.Track), strings.Compare(a.Path, b.Path))
	})
	if len(fresh) > 0 {
		a, err := m.recheck(ctx, row, fresh, rules)
		if err != nil {
			return detailJSON{}, opened, err
		}
		out.Issues = a.Issues
		if out.Issues == nil {
			out.Issues = []Issue{}
		}
		out.Lamp, out.CoverV = a.lamp(), a.CoverV
	}
	for _, f := range fresh {
		opened.paths = append(opened.paths, f.Path)
		if opened.front[f.ID] {
			opened.frontPaths = append(opened.frontPaths, f.Path)
		}
	}
	return out, opened, nil
}

func (m *Module) recheck(ctx context.Context, row albumRow, fresh []*file, rules *tagio.Rules) (*album, error) {
	a := &album{Folder: row.Folder, AlbumID: row.NDID, Files: fresh}
	a.summarize()
	imgs, meta := folderImagesMeta(m.root, a.folders())
	a.check(imgs, rules)
	a.CoverV = computeAlbumCoverV(a, meta, rules)
	others, err := m.store.folderAlbums(ctx, row.Folder)
	if err != nil {
		return nil, err
	}
	all := []*album{a}
	for _, o := range others {
		if o.ID == row.ID {
			continue
		}
		files, err := m.store.albumFiles(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		if files = slices.DeleteFunc(files, func(f *file) bool { return f.Error != "" }); len(files) > 0 {
			all = append(all, &album{Folder: o.Folder, AlbumID: o.NDID, Files: files})
		}
	}
	splits(all)
	sortIssues(a.Issues)
	return a, nil
}

func folderImagesMeta(root string, dirs []string) (map[string][]string, map[string][]imageEntry) {
	out, meta := map[string][]string{}, map[string][]imageEntry{}
	for _, d := range dirs {
		checker, skipAll := ignoreForDir(root, d)
		if skipAll {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(d)))
		if err != nil {
			continue
		}
		for _, e := range entries {
			n := e.Name()
			if e.Type().IsRegular() && !dotEntry(n) && imageExts[strings.ToLower(path.Ext(n))] && !checker.ignored(path.Join(d, n)) {
				lower := strings.ToLower(n)
				out[d] = append(out[d], lower)
				if info, err := e.Info(); err == nil {
					meta[d] = append(meta[d], imageEntry{name: n, lower: lower, identity: tagio.FileIdentity(info)})
				}
			}
		}
		slices.SortFunc(meta[d], func(a, b imageEntry) int { return strings.Compare(a.name, b.name) })
	}
	return out, meta
}

var audioTypes = map[string]string{
	"flac": "audio/flac", "m4a": "audio/mp4", "mp3": "audio/mpeg", "ogg": "audio/ogg", "opus": "audio/ogg",
	"wav": "audio/wav", "aiff": "audio/aiff", "wma": "audio/x-ms-wma",
}

func (m *Module) transcode(c *echo.Context, rel string, fh *os.File, st os.FileInfo) error {
	key := transcodeKey(rel, st.Size(), st.ModTime())
	tf, err := m.transcodes.openPrepared(c.Request().Context(), key, func() (func(context.Context, string) error, func(), error) {
		dup, err := dupFile(fh)
		if err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, dst string) error {
			return m.encodeMP3(ctx, rel, dup, dst)
		}, func() { _ = dup.Close() }, nil
	})
	if errors.Is(err, errTranscodeFailed) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "ffmpeg can't read this file")
	}
	if err != nil {
		if c.Request().Context().Err() != nil {
			return nil
		}
		return err
	}
	defer func() { _ = tf.Close() }()
	w := c.Response()
	w.Header().Set("Content-Type", audioTypes["mp3"])
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", `"`+key+`"`)
	name := strings.TrimSuffix(path.Base(rel), path.Ext(rel)) + ".mp3"
	http.ServeContent(w, c.Request(), name, st.ModTime(), tf)
	return nil
}

func (m *Module) audio(c *echo.Context) error {
	id, err := idParam(c, "track")
	if err != nil {
		return err
	}
	f, err := m.store.fileByID(c.Request().Context(), id)
	if err != nil {
		return httpNotFound(err, "track")
	}
	fh, st, err := openNoFollowUnder(m.root, f.Path)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "the track's file is gone")
	}
	defer func() { _ = fh.Close() }()
	if c.QueryParam("transcode") != "" {
		return m.transcode(c, f.Path, fh, st)
	}
	w := c.Response()
	if ft := tagio.FormatOf(f.Path); ft != nil {
		w.Header().Set("Content-Type", audioTypes[ft.Name])
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, c.Request(), path.Base(f.Path), st.ModTime(), fh)
	return nil
}

type changeJSON struct {
	Origin     *string          `json:"origin"`
	Author     string           `json:"author"`
	AuthorID   *string          `json:"author_id"`
	ID         int64            `json:"id"`
	Kind       string           `json:"kind"`
	Target     *int64           `json:"target"`
	AlbumID    int64            `json:"album_id"`
	Folder     string           `json:"folder"`
	Title      string           `json:"title"`
	Artist     string           `json:"artist"`
	State      string           `json:"state"`
	Reason     string           `json:"reason"`
	Error      string           `json:"error"`
	Undone     bool             `json:"undone"`
	Tags       int              `json:"tags"`
	Cover      bool             `json:"cover"`
	Tracks     int              `json:"tracks"`
	Conflicts  []conflictJSON   `json:"conflicts"`
	JobID      *int64           `json:"job_id"`
	CreatedAt  string           `json:"created_at"`
	FinishedAt *string          `json:"finished_at"`
	Files      []changeFileJSON `json:"files,omitempty"`
	Run        *runSummaryJSON  `json:"run,omitempty"`
	Deleted    *storedDelete    `json:"deleted,omitempty"`
	Uploaded   *storedUpload    `json:"uploaded,omitempty"`
}

type conflictJSON struct {
	Path string `json:"path"`
	Key  string `json:"key"`
}

type changeFileJSON struct {
	TrackID     int64           `json:"track_id"`
	Path        string          `json:"path"`
	Kind        string          `json:"kind"`
	Written     bool            `json:"written"`
	Revision    string          `json:"revision"`
	Keys        []keyChangeJSON `json:"keys"`
	CoverBefore string          `json:"cover_before"`
	CoverAfter  string          `json:"cover_after"`
}

type keyChangeJSON struct {
	Key    string   `json:"key"`
	Before []string `json:"before"`
	After  []string `json:"after"`
}

func (m *Module) changeJSON(ctx context.Context, c changeRow) changeJSON {
	return m.changesJSON(ctx, []changeRow{c})[0]
}

func (m *Module) changesJSON(ctx context.Context, rows []changeRow) []changeJSON {
	out := make([]changeJSON, len(rows))
	if len(rows) == 0 {
		return out
	}
	firstPaths := make([]string, 0, len(rows))
	rowFirstPath := make([]string, len(rows))
	runCheckIDs := make([]int64, 0, len(rows))

	for i, c := range rows {
		j := changeJSON{Origin: c.Origin, Author: cmp.Or(c.Author, "Unknown"), AuthorID: c.AuthorID, ID: c.ID, Kind: c.Kind,
			Target: c.Target, AlbumID: c.AlbumID, Folder: c.Folder, Title: c.Title, Artist: c.Artist, State: c.State,
			Reason: c.Reason, Error: c.Error, Undone: c.Undone, Tags: c.Tags, JobID: c.JobID,
			CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339), Conflicts: []conflictJSON{}}
		if !c.FinishedAt.IsZero() {
			s := c.FinishedAt.UTC().Format(time.RFC3339)
			j.FinishedAt = &s
		}
		if _ = json.Unmarshal([]byte(c.Conflicts), &j.Conflicts); j.Conflicts == nil {
			j.Conflicts = []conflictJSON{}
		}
		if c.Kind == KindDelete {
			var sd storedDelete
			if json.Unmarshal([]byte(c.Request), &sd) == nil {
				if sd.Albums == nil {
					sd.Albums = []deletedAlbum{}
				}
				j.Deleted = &sd
			}
			out[i] = j
			continue
		}
		if c.Kind == KindUpload {
			var su storedUpload
			if json.Unmarshal([]byte(c.Request), &su) == nil {
				j.Uploaded = &su
				j.Tracks = su.AudioFiles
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
			j.Cover = len(sc.Folder) > 0 || slices.ContainsFunc(sc.Files, func(f struct {
				Path  string          `json:"path"`
				Cover json.RawMessage `json:"cover,omitempty"`
			}) bool {
				return len(f.Cover) > 0 && string(f.Cover) != "null"
			})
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
				if id := albumByPath[p]; id != 0 {
					out[i].AlbumID = id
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
	if err != nil {
		return httpNotFound(err, "change")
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
		out.Files = append(out.Files, changeFileJSON{Path: f.Path, Kind: f.Kind, Written: f.Written, Revision: f.Revision,
			Keys: diffKeys(f.Before, f.After), CoverBefore: f.CoverBefore, CoverAfter: f.CoverAfter, TrackID: trackIDs[f.Path]})
	}
	return c.JSON(http.StatusOK, out)
}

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
