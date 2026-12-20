package library

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"github.com/tikhonp/shelf/internal/platform/jobs"
)

const (
	KindSave   = "save"
	KindUndo   = "undo"
	KindRedo   = "redo"
	KindDelete = "delete"
	KindUpload = "upload"

	StateQueued  = "queued"
	StateWriting = "writing"
	StateDone    = "done"
	StatePartial = "partial"
	StateFailed  = "failed"

	ReasonConflict    = "conflict"
	ReasonLocked      = "locked"
	ReasonBusy        = "busy"
	ReasonRefused     = "refused"
	ReasonVerify      = "verify"
	ReasonInterrupted = "interrupted"
	ReasonCancelled   = "cancelled"
	ReasonError       = "error"

	ChangeTopic  = "change"
	HistoryLimit = 1000
	RetentionJob = "library.retention"

	fileAudio   = "audio"
	fileCover   = "cover"
	trimmedKey  = "history_trimmed_through"
	originGrace = 10 * time.Minute
	changeCols  = `origin, author_id, author, id, kind, target, parent, album_id, folder, title, artist, state, reason, error, undone, request,
	conflicts, tags, job_id, created_at, finished_at`
)

var (
	errReversing    = errors.New("an undo or redo of this save hasn't finished")
	errAlbumWriting = errors.New("another change for this album hasn't finished")
	releaseGroup    = []string{
		"musicbrainz_albumid", "musicbrainz_releasegroupid", "musicbrainz_albumartistid",
		"musicbrainz_trackid", "musicbrainz_discid",
	}
)

type changeRow struct {
	Origin     *string `db:"origin"`
	AuthorID   *string `db:"author_id"`
	Author     string  `db:"author"`
	ID         int64   `db:"id"`
	Kind       string  `db:"kind"`
	Target     *int64  `db:"target"`
	Parent     *int64  `db:"parent"`
	AlbumID    int64   `db:"album_id"`
	Folder     string  `db:"folder"`
	Title      string  `db:"title"`
	Artist     string  `db:"artist"`
	State      string  `db:"state"`
	Reason     string  `db:"reason"`
	Error      string  `db:"error"`
	Undone     bool    `db:"undone"`
	Request    string  `db:"request"`
	Conflicts  string  `db:"conflicts"`
	Tags       int     `db:"tags"`
	JobID      *int64  `db:"job_id"`
	CreatedAt  db.Time `db:"created_at"`
	FinishedAt db.Time `db:"finished_at"`
}

type changeFile struct {
	Path            string
	Kind            string
	Before          map[string][]string
	After           map[string][]string
	Revision        string
	Written         bool
	CoverBefore     string
	CoverAfter      string
	CoverBeforeDesc string
	CoverAfterDesc  string
}

type changeFileRow struct {
	Path            string `db:"path"`
	Kind            string `db:"kind"`
	Before          string `db:"before"`
	After           string `db:"after"`
	Revision        string `db:"revision"`
	Written         bool   `db:"written"`
	CoverBefore     string `db:"cover_before"`
	CoverAfter      string `db:"cover_after"`
	CoverBeforeDesc string `db:"cover_before_description"`
	CoverAfterDesc  string `db:"cover_after_description"`
}

type storedChange struct {
	Files  []storedFile `json:"files"`
	Folder []folderOp   `json:"folder,omitempty"`
}

type storedFile struct {
	Path     string       `json:"path"`
	Revision string       `json:"revision"`
	Edits    []editJSON   `json:"edits"`
	Cover    *storedCover `json:"cover,omitempty"`
}

type storedCover struct {
	ID          string `json:"id"`
	Description string `json:"description,omitempty"`
}

type coverRecord struct {
	before, after         string
	beforeDesc, afterDesc string
}

type folderOp struct {
	Path string `json:"path"`
	ID   string `json:"id"`
	Was  string `json:"was"`
}

func (s store) change(ctx context.Context, q sqlx.QueryerContext, id int64) (changeRow, error) {
	var r changeRow
	err := sqlx.GetContext(ctx, q, &r, `SELECT `+changeCols+` FROM library_changes WHERE id = ?`, id)
	return r, mapNoRows(err)
}

func (s store) changeFiles(ctx context.Context, id int64) ([]changeFile, error) {
	var rows []changeFileRow
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT path, kind, before, after, revision, written, cover_before, cover_after,
		cover_before_description, cover_after_description FROM library_change_files WHERE change_id = ? ORDER BY kind, path`, id); err != nil {
		return nil, err
	}
	out := make([]changeFile, len(rows))
	for i, r := range rows {
		out[i] = changeFile{Path: r.Path, Kind: r.Kind, Revision: r.Revision, Written: r.Written,
			CoverBefore: r.CoverBefore, CoverAfter: r.CoverAfter, CoverBeforeDesc: r.CoverBeforeDesc, CoverAfterDesc: r.CoverAfterDesc}
		if err := json.Unmarshal([]byte(r.Before), &out[i].Before); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(r.After), &out[i].After); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s store) insertChange(ctx context.Context, tx *sqlx.Tx, c *changeRow) error {
	if c.Parent != nil {
		var parent struct {
			ID   *string `db:"author_id"`
			Name string  `db:"author"`
		}
		if err := tx.GetContext(ctx, &parent, `SELECT author_id, author FROM library_changes WHERE id=?`, *c.Parent); err != nil {
			return err
		}
		c.AuthorID, c.Author = parent.ID, parent.Name
	} else if a := identity.From(ctx); a.ID != "" {
		c.AuthorID, c.Author = &a.ID, a.Name
	}
	c.Conflicts = cmp.Or(c.Conflicts, "[]")
	return tx.GetContext(ctx, &c.ID, `INSERT INTO library_changes
		(kind, target, parent, album_id, folder, title, artist, state, request, conflicts, created_at, author_id, author, origin)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		c.Kind, c.Target, c.Parent, c.AlbumID, c.Folder, c.Title, c.Artist, c.State, c.Request, c.Conflicts, c.CreatedAt, c.AuthorID, c.Author, c.Origin)
}

func (s store) writingChanges(ctx context.Context) ([]changeRow, error) {
	var rows []changeRow
	err := s.db.R.SelectContext(ctx, &rows, `SELECT `+changeCols+` FROM library_changes WHERE state = ?
		AND kind NOT IN (?, ?) AND id NOT IN (SELECT change_id FROM library_runs)`, StateWriting, KindDelete, KindUpload)
	return rows, err
}

func keysChanged(before, after map[string][]string) int {
	n := 0
	for k, v := range after {
		if !slices.Equal(before[k], v) {
			n++
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			n++
		}
	}
	return n
}

type journal struct {
	s          store
	root       string
	id         int64
	now        func() time.Time
	covers     map[string]coverRecord
	folder     []folderOp
	canceled   func() bool
	afterBegin func(context.Context)
	begun      bool
	closed     bool
	requeued   bool
}

func (j *journal) rel(abs string) string {
	rel, err := filepath.Rel(j.root, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(rel)
}

func (j *journal) Begin(ctx context.Context, r tagio.Result) (int64, error) {
	err := j.s.db.Write(ctx, func(tx *sqlx.Tx) error {
		tags := 0
		for _, f := range r.Files {
			before, err := json.Marshal(f.Before)
			if err != nil {
				return err
			}
			after, err := json.Marshal(f.After)
			if err != nil {
				return err
			}
			rel := j.rel(f.Path)
			cv := j.covers[rel]
			if _, err := tx.ExecContext(ctx, `INSERT INTO library_change_files (change_id, path, kind, before, after,
				cover_before, cover_after, cover_before_description, cover_after_description)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, j.id, rel, fileAudio, string(before), string(after),
				cv.before, cv.after, cv.beforeDesc, cv.afterDesc); err != nil {
				return err
			}
			tags += keysChanged(f.Before, f.After)
		}
		for _, op := range j.folder {
			if _, err := tx.ExecContext(ctx, `INSERT INTO library_change_files (change_id, path, kind, before, after, cover_before, cover_after)
				VALUES (?, ?, ?, '{}', '{}', ?, ?)`, j.id, op.Path, fileCover, op.Was, op.ID); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE library_changes SET state = ?, tags = ? WHERE id = ? AND state = ?`,
			StateWriting, tags, j.id, StateQueued)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("the change isn't queued")
		}
		return nil
	})
	if err == nil {
		j.begun = true
		if j.afterBegin != nil {
			j.afterBegin(ctx)
		}
	}
	return j.id, err
}

func (j *journal) End(ctx context.Context, _ int64, r tagio.Result, werr error) error {
	// Cancellation before any file rename leaves the originals untouched, so reset
	// the change back to queued and let the jobs runner interrupt or cancel it cleanly.
	if isCanceled(werr) && (j.canceled == nil || j.canceled()) && !anyWritten(r.Files) {
		return j.reset(ctx)
	}
	err := j.s.db.Write(ctx, func(tx *sqlx.Tx) error {
		for _, f := range r.Files {
			after, err := json.Marshal(f.After)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE library_change_files SET after = ?, revision = ?, written = ?
				WHERE change_id = ? AND path = ?`, string(after), f.Revision, f.Written, j.id, j.rel(f.Path)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || len(j.folder) > 0 {
		return err
	}
	return j.close(ctx, werr)
}

func (j *journal) close(ctx context.Context, werr error) error {
	j.closed = true
	return j.s.db.Write(ctx, func(tx *sqlx.Tx) error {
		var n struct {
			Files   int `db:"files"`
			Written int `db:"written"`
		}
		if err := tx.GetContext(ctx, &n, `SELECT count(*) AS files, coalesce(sum(written), 0) AS written
			FROM library_change_files WHERE change_id = ?`, j.id); err != nil {
			return err
		}
		reason, msg := "", ""
		if werr != nil {
			reason, msg = reasonOf(werr), j.message(werr)
		}
		var out changeRow
		return j.s.finish(ctx, tx, j.id, stateOf(n.Written, n.Files), reason, msg, j.now(), &out)
	})
}

func (j *journal) fail(ctx context.Context, werr error) error {
	j.closed = true
	return j.s.db.Write(ctx, func(tx *sqlx.Tx) error {
		var out changeRow
		return j.s.finish(ctx, tx, j.id, StateFailed, reasonOf(werr), j.message(werr), j.now(), &out)
	})
}

func (j *journal) reset(ctx context.Context) error {
	err := j.s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_change_files WHERE change_id = ?`, j.id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE library_changes SET state = ?, tags = 0 WHERE id = ? AND state = ?`,
			StateQueued, j.id, StateWriting)
		return err
	})
	if err == nil {
		j.closed = true
		j.requeued = true
	}
	return err
}

func isCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func anyWritten(files []tagio.FileResult) bool {
	return slices.ContainsFunc(files, func(f tagio.FileResult) bool { return f.Written })
}

func (j *journal) wrote(ctx context.Context, path string) error {
	return j.s.execWrite(ctx, `UPDATE library_change_files SET written = 1 WHERE change_id = ? AND path = ?`, j.id, path)
}

func (j *journal) message(err error) string {
	return strings.ReplaceAll(err.Error(), j.root+string(filepath.Separator), "")
}

func stateOf(written, files int) string {
	switch {
	case written == files:
		return StateDone
	case written > 0:
		return StatePartial
	}
	return StateFailed
}

func (s store) finish(ctx context.Context, tx *sqlx.Tx, id int64, state, reason, msg string, at time.Time, out *changeRow) error {
	if _, err := tx.ExecContext(ctx, `UPDATE library_changes SET state = ?, reason = ?, error = ?, finished_at = ? WHERE id = ?`,
		state, reason, cut(msg, 4000), db.At(at), id); err != nil {
		return err
	}
	c, err := s.change(ctx, tx, id)
	if err != nil {
		return err
	}
	if c.Target != nil && state != StateFailed {
		if _, err := tx.ExecContext(ctx, `UPDATE library_changes SET undone = ? WHERE id = ?`, c.Kind == KindUndo, *c.Target); err != nil {
			return err
		}
	}
	*out = c
	return nil
}

func reasonOf(err error) string {
	switch {
	case isCanceled(err):
		return ReasonCancelled
	case errors.Is(err, tagio.ErrConflict), errors.Is(err, fs.ErrNotExist):
		return ReasonConflict
	case errors.Is(err, tagio.ErrLocked), errors.Is(err, fs.ErrPermission):
		return ReasonLocked
	case errors.Is(err, tagio.ErrBusy):
		return ReasonBusy
	case errors.Is(err, tagio.ErrRefused):
		return ReasonRefused
	case errors.Is(err, tagio.ErrVerify):
		return ReasonVerify
	}
	return ReasonError
}

func (m *Module) reconcile(ctx context.Context, c changeRow) error {
	files, err := m.store.changeFiles(ctx, c.ID)
	if err != nil {
		return err
	}
	landed := map[string]string{}
	for _, f := range files {
		abs := m.abs(f.Path)
		if f.Kind == fileCover {
			if h, _, err := fileHash(abs); err == nil && h == f.CoverAfter {
				landed[f.Path] = ""
			}
			continue
		}
		tf, err := tagio.Read(abs)
		if err != nil || !sameTags(tf.Tags, f.After) {
			continue
		}
		if f.CoverBefore != f.CoverAfter {
			if b, err := tagio.FrontCover(abs); err != nil || coverHash(b) != f.CoverAfter {
				continue
			}
		}
		landed[f.Path] = tf.Revision()
	}
	return m.store.db.Write(ctx, func(tx *sqlx.Tx) error {
		if now, err := m.store.change(ctx, tx, c.ID); err != nil || now.State != StateWriting {
			return err
		}
		for p, rev := range landed {
			if _, err := tx.ExecContext(ctx, `UPDATE library_change_files SET revision = ?, written = 1 WHERE change_id = ? AND path = ?`, rev, c.ID, p); err != nil {
				return err
			}
		}
		var out changeRow
		if err := m.store.finish(ctx, tx, c.ID, stateOf(len(landed), len(files)), ReasonInterrupted,
			"shelf stopped while it wrote these files", time.Now(), &out); err != nil {
			return err
		}
		m.log.Info("library: settled an interrupted change", "change", c.ID, "state", out.State, "written", len(landed), "files", len(files))
		return nil
	})
}

func (m *Module) reconcileAll(ctx context.Context) error {
	rows, err := m.store.writingChanges(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range rows {
		errs = append(errs, m.reconcile(ctx, c))
	}
	return errors.Join(errs...)
}

func sameTags(a, b map[string][]string) bool { return len(a) == len(b) && keysChanged(a, b) == 0 }

func inReleaseGroup(ft *tagio.Format, key string) bool {
	return slices.ContainsFunc(tagio.FieldsOf(ft, key), func(f tagio.Field) bool { return slices.Contains(releaseGroup, f.Name) })
}

type reversal struct {
	change    tagio.Change
	stored    storedChange
	trackOf   map[string]int64
	conflicts []conflictJSON
}

func (m *Module) reverse(ctx context.Context, kind string, files []changeFile) reversal {
	type op struct {
		path, key string
		values    []string
		group     bool
		cover     *string
		coverDesc string
	}
	var ops []op
	var conflicts []conflictJSON
	out := reversal{trackOf: map[string]int64{}}
	groupConflict := false
	revs := map[string]string{}
	for _, f := range files {
		if !f.Written {
			continue
		}
		from, to := f.After, f.Before
		fromC, toC, toDesc := f.CoverAfter, f.CoverBefore, f.CoverBeforeDesc
		if kind == KindRedo {
			from, to = f.Before, f.After
			fromC, toC, toDesc = toC, fromC, f.CoverAfterDesc
		}
		abs := m.abs(f.Path)
		if f.Kind == fileCover {
			switch h, _, err := fileHash(abs); {
			case err == nil && h == toC:
			case err == nil && h == fromC:
				out.stored.Folder = append(out.stored.Folder, folderOp{Path: f.Path, ID: toC, Was: fromC})
			default:
				conflicts = append(conflicts, conflictJSON{Path: f.Path, Key: "cover"})
			}
			continue
		}
		if fromC != toC {
			b, err := tagio.FrontCover(abs)
			switch h := coverHash(b); {
			case err == nil && h == toC:
			case err == nil && h == fromC:
				ops = append(ops, op{path: f.Path, cover: &toC, coverDesc: toDesc})
			default:
				conflicts = append(conflicts, conflictJSON{Path: f.Path, Key: "cover"})
			}
		}
		ft := tagio.FormatOf(abs)
		tf, err := tagio.Read(abs)
		for _, k := range diffKeys(f.Before, f.After) {
			group := inReleaseGroup(ft, k.Key)
			var cur []string
			if err == nil {
				cur = tf.Tags[k.Key]
			}
			switch {
			case err == nil && slices.Equal(cur, to[k.Key]):
			case err == nil && slices.Equal(cur, from[k.Key]):
				ops = append(ops, op{path: f.Path, key: k.Key, values: to[k.Key], group: group})
			default:
				conflicts = append(conflicts, conflictJSON{Path: f.Path, Key: k.Key})
				groupConflict = groupConflict || group
			}
		}
		if err == nil {
			revs[f.Path] = tf.Revision()
		}
	}
	byPath := map[string]int{}
	for _, o := range ops {
		if o.group && groupConflict {
			conflicts = append(conflicts, conflictJSON{Path: o.path, Key: o.key})
			continue
		}
		i, ok := byPath[o.path]
		if !ok {
			i = len(out.stored.Files)
			byPath[o.path] = i
			out.stored.Files = append(out.stored.Files, storedFile{Path: o.path, Revision: revs[o.path]})
			out.change.Files = append(out.change.Files, tagio.FileChange{Path: m.abs(o.path), Revision: revs[o.path]})
			if id, err := m.store.fileByPath(ctx, o.path); err == nil {
				out.trackOf[m.abs(o.path)] = id
			}
		}
		if o.cover != nil {
			var data []byte
			if *o.cover != "" {
				b, err := m.covers.get(*o.cover)
				if err != nil {
					conflicts = append(conflicts, conflictJSON{Path: o.path, Key: "cover"})
					continue
				}
				data = b
			}
			out.stored.Files[i].Cover = &storedCover{ID: *o.cover, Description: o.coverDesc}
			out.change.Files[i].Cover = &tagio.Cover{Data: data, Description: o.coverDesc}
			continue
		}
		out.stored.Files[i].Edits = append(out.stored.Files[i].Edits, editJSON{Key: o.key, Values: o.values})
		out.change.Files[i].Edits = append(out.change.Files[i].Edits, tagio.Edit{Key: o.key, Values: o.values})
	}
	slices.SortFunc(conflicts, func(a, b conflictJSON) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Key, b.Key))
	})
	out.conflicts = conflicts
	return out
}

func (m *Module) undo(c *echo.Context) error { return m.reverseSave(c, KindUndo) }
func (m *Module) redo(c *echo.Context) error { return m.reverseSave(c, KindRedo) }

func (m *Module) reverseSave(c *echo.Context, kind string) error {
	id, err := idParam(c, "change")
	if err != nil {
		return err
	}
	confirm, err := decodeConfirm(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	save, err := m.store.change(ctx, m.store.db.R, id)
	if errors.Is(err, errNotFound) || err == nil && save.Kind != KindSave {
		return echo.NewHTTPError(http.StatusNotFound, "no such save")
	}
	if err != nil {
		return err
	}
	switch {
	case save.Parent != nil:
		return echo.NewHTTPError(http.StatusConflict, "this save is part of a run, and a run undoes as one step")
	case save.State != StateDone && save.State != StatePartial:
		return echo.NewHTTPError(http.StatusConflict, "this save wrote nothing")
	case kind == KindUndo && save.Undone:
		return echo.NewHTTPError(http.StatusConflict, "this save is undone already")
	case kind == KindRedo && !save.Undone:
		return echo.NewHTTPError(http.StatusConflict, "this save isn't undone")
	}
	isRun, err := m.store.isRun(ctx, id)
	if err != nil {
		return err
	}
	if isRun {
		return m.reverseRun(c, save, kind)
	}
	files, err := m.store.changeFiles(ctx, id)
	if err != nil {
		return err
	}
	rv := m.reverse(ctx, kind, files)
	if len(rv.change.Files) == 0 && len(rv.stored.Folder) == 0 {
		return c.JSON(http.StatusConflict, refusal{Error: "every tag this save changed has changed since", Reason: ReasonConflict, Conflicts: rv.conflicts})
	}
	planned, err := m.writer(nil).Check(rv.change)
	if err != nil {
		return m.refuse(c, err, rv.trackOf)
	}
	albums, err := m.albumsOf(ctx, rv.stored)
	if err != nil {
		return err
	}
	warns, err := m.identity(ctx, albums, planned)
	if err != nil {
		return err
	}
	if ok, err := confirmed(c, warns, confirm); !ok {
		return err
	}
	req, err := json.Marshal(rv.stored)
	if err != nil {
		return err
	}
	conflicts, err := json.Marshal(rv.conflicts)
	if err != nil {
		return err
	}
	cr := changeRow{Kind: kind, Target: &save.ID, AlbumID: save.AlbumID, Folder: save.Folder, Title: save.Title,
		Artist: save.Artist, State: StateQueued, Request: string(req), Conflicts: string(conflicts), CreatedAt: db.At(time.Now())}
	if len(albums) > 0 {
		cr.AlbumID = albums[0].row.ID
	}
	if err := m.queueChange(ctx, &cr, "web"); errors.Is(err, errReversing) || errors.Is(err, errAlbumWriting) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	} else if err != nil {
		return err
	}
	return c.JSON(http.StatusAccepted, m.changeJSON(ctx, cr))
}

func (m *Module) albumsOf(ctx context.Context, sc storedChange) ([]albumFiles, error) {
	paths := make([]string, len(sc.Files))
	for i, f := range sc.Files {
		paths[i] = f.Path
	}
	byPath, err := m.store.albumsOf(ctx, paths)
	if err != nil {
		return nil, err
	}
	var out []albumFiles
	seen := map[int64]bool{}
	for _, p := range paths {
		id := byPath[p]
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		row, err := m.store.album(ctx, id)
		if err != nil {
			return nil, err
		}
		files, err := m.store.albumFiles(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, albumFiles{row, files})
	}
	return out, nil
}

type historyJSON struct {
	Changes []changeJSON `json:"changes"`
	Next    *int64       `json:"next"`
}

func (m *Module) history(c *echo.Context) error {
	limit, err := intParam(c, "limit", 50, 1, 200)
	if err != nil {
		return err
	}
	before, err := intParam(c, "before", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	album, err := intParam(c, "album", 0, 1, 1<<62)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	rows, err := m.store.saves(ctx, int64(before), limit+1, int64(album))
	if err != nil {
		return err
	}
	out := historyJSON{Changes: []changeJSON{}}
	if len(rows) > limit {
		rows = rows[:limit]
		next := rows[limit-1].ID
		out.Next = &next
	}
	items := m.changesJSON(ctx, rows)
	for i := range items {
		if err := m.scopeRunTags(ctx, &items[i], int64(album)); err != nil {
			return err
		}
	}
	out.Changes = items
	return c.JSON(http.StatusOK, out)
}

func (m *Module) clearHistory(c *echo.Context) error {
	n, err := m.store.trim(c.Request().Context(), 0, time.Now())
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]int64{"deleted": n})
}

func (s store) saves(ctx context.Context, before int64, limit int, album int64) ([]changeRow, error) {
	q := `SELECT ` + changeCols + ` FROM library_changes WHERE kind IN ('save', 'delete', 'upload') AND parent IS NULL`
	var args []any
	if album > 0 {
		q += ` AND id IN (
			SELECT id FROM library_changes WHERE album_id = ? AND parent IS NULL
			UNION
			SELECT parent FROM library_changes WHERE album_id = ? AND parent IS NOT NULL
			UNION
			SELECT f.change_id FROM library_files lf JOIN library_change_files f ON f.path = lf.path WHERE lf.album_id = ?
			UNION
			SELECT k.parent FROM library_files lf JOIN library_change_files f ON f.path = lf.path JOIN library_changes k ON k.id = f.change_id WHERE lf.album_id = ? AND k.parent IS NOT NULL
			UNION
			SELECT c.id FROM library_changes c JOIN library_albums a ON a.id = ?
			WHERE c.kind = 'upload' AND c.parent IS NULL
				AND (a.folder = c.folder OR substr(a.folder, 1, length(c.folder) + 1) = c.folder || '/')
		)`
		args = append(args, album, album, album, album, album)
	}
	if before > 0 {
		q += ` AND id < ?`
		args = append(args, before)
	}
	var rows []changeRow
	err := s.db.R.SelectContext(ctx, &rows, q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	return rows, err
}

func (s store) trim(ctx context.Context, keep int, now time.Time) (int64, error) {
	through := int64(math.MaxInt64)
	if s.historyReader != nil {
		if err := s.db.R.GetContext(ctx, &through, `SELECT min(
			coalesce(max(id),0),
			coalesce(min(CASE WHEN state IN ('queued','writing') THEN id END)-1,?))
			FROM library_changes WHERE parent IS NULL`, int64(math.MaxInt64)); err != nil {
			return 0, err
		}
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		confirmed, err := s.historyReader.CatchUpHistory(readCtx, through)
		if err == nil {
			err = readCtx.Err()
		}
		cancel()
		if err != nil {
			return 0, err
		}
		through = min(through, confirmed)
	}
	var n int64
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		cond := `parent IS NULL AND state NOT IN ('queued', 'writing') AND NOT EXISTS (SELECT 1 FROM library_changes x
			WHERE x.target = library_changes.id AND x.state IN ('queued', 'writing'))
			AND NOT (origin IS NOT NULL AND EXISTS (SELECT 1 FROM library_changes x
				WHERE (x.id = library_changes.id OR x.target = library_changes.id) AND x.finished_at > ?))`
		args := []any{db.At(now.Add(-originGrace))}
		if s.historyReader != nil {
			cond += ` AND id <= ? AND NOT EXISTS (SELECT 1 FROM library_changes x WHERE x.target=library_changes.id AND x.id > ?)`
			args = append(args, through, through)
		}
		if keep != 0 {
			cond = `kind IN ('save', 'delete', 'upload') AND ` + cond + ` AND id < (
				SELECT id FROM library_changes WHERE kind IN ('save', 'delete', 'upload') AND parent IS NULL ORDER BY id DESC LIMIT 1 OFFSET ?)`
			args = append(args, keep-1)
		}
		var highest int64
		if err := tx.GetContext(ctx, &highest, `SELECT coalesce(max(id), 0) FROM library_changes WHERE parent IS NULL AND (
			id IN (SELECT id FROM library_changes WHERE `+cond+`) OR target IN (SELECT id FROM library_changes WHERE `+cond+`))`,
			append(append([]any{}, args...), args...)...); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM library_changes WHERE `+cond, args...)
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		if highest == 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO library_state (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = CAST(max(CAST(value AS INTEGER), CAST(excluded.value AS INTEGER)) AS TEXT)`,
			trimmedKey, strconv.FormatInt(highest, 10))
		return err
	})
	return n, err
}

func (s store) trimmedThrough(ctx context.Context, q sqlx.QueryerContext) (int64, error) {
	v, ok, err := s.stateGet(ctx, q, trimmedKey)
	if !ok || err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

func (m *Module) retain(ctx context.Context, r *jobs.Run) error {
	now := time.Now()
	if n, err := m.store.trim(ctx, HistoryLimit, now); err != nil {
		return err
	} else if n > 0 {
		r.Log().Info("Removed %s old changes from the history", strconv.FormatInt(n, 10))
	}
	used, err := m.store.coverIDs(ctx)
	if err != nil {
		return err
	}
	sweep := func(fn func() (int, error), msg string) error {
		n, err := fn()
		if n > 0 {
			r.Log().Info(msg, n)
		}
		return err
	}
	if err := sweep(func() (int, error) { return m.covers.sweep(used, now) }, "Removed %d covers no change needs"); err != nil {
		return err
	}
	if err := sweep(func() (int, error) { return m.transcodes.sweep(now) }, "Removed %d old transcoded tracks"); err != nil {
		return err
	}
	if m.thumbs != nil {
		if err := sweep(func() (int, error) { return m.thumbs.sweep(now) }, "Removed %d old cover thumbnails"); err != nil {
			return err
		}
	}
	if m.uploads != nil {
		if n := m.uploads.sweepExpired(); n > 0 {
			r.Log().Info("Removed %d expired album uploads", n)
		}
	}
	old, err := m.store.trimLookups(ctx, now)
	if old > 0 {
		r.Log().Info("Removed %d old lookups", old)
	}
	return err
}

func (s store) coverIDs(ctx context.Context) (map[string]bool, error) {
	var ids []string
	if err := s.db.R.SelectContext(ctx, &ids, `SELECT cover_before FROM library_change_files WHERE cover_before != ''
		UNION SELECT cover_after FROM library_change_files WHERE cover_after != ''
		UNION SELECT cover FROM library_cover_pins`); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	var reqs []string
	if err := s.db.R.SelectContext(ctx, &reqs, `SELECT request FROM library_changes WHERE state IN ('queued', 'writing')`); err != nil {
		return nil, err
	}
	for _, r := range reqs {
		var sc storedChange
		if json.Unmarshal([]byte(r), &sc) != nil {
			continue
		}
		for _, f := range sc.Files {
			if f.Cover != nil && f.Cover.ID != "" {
				out[f.Cover.ID] = true
			}
		}
		for _, op := range sc.Folder {
			out[op.ID], out[op.Was] = true, true
		}
	}
	delete(out, "")
	return out, nil
}
