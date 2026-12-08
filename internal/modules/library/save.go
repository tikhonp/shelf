package library

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/musicbrainz"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/jobs"
)

const (
	WriteJob           = "library.write"
	maxEdits           = 2000
	ConfirmSplit       = "split"
	ConfirmMerge       = "merge"
	ConfirmArtist      = "album_artist"
	ConfirmSharedCover = "shared_cover"
)

type saveBody struct {
	Tracks  []trackEdits `json:"tracks"`
	Confirm []string     `json:"confirm"`
	Cover   *coverEdit   `json:"cover"`
}

type coverEdit struct {
	Upload      string `json:"upload"`
	Delete      bool   `json:"delete"`
	EveryTrack  bool   `json:"every_track"`
	doneChanges []int64
}

type trackEdits struct {
	ID       int64      `json:"id"`
	Revision string     `json:"revision"`
	Edits    []editJSON `json:"edits"`
}

type editJSON struct {
	Field  string   `json:"field,omitempty"`
	Key    string   `json:"key,omitempty"`
	Values []string `json:"values"`
	Anchor string   `json:"anchor,omitempty"`
}

func (e editJSON) edit() tagio.Edit { return tagio.Edit{Field: e.Field, Key: e.Key, Values: e.Values} }

type warning struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type refusal struct {
	Error     string         `json:"error"`
	Reason    string         `json:"reason"`
	Track     int64          `json:"track,omitempty"`
	Field     string         `json:"field,omitempty"`
	Key       string         `json:"key,omitempty"`
	Confirm   []warning      `json:"confirm,omitempty"`
	Conflicts []conflictJSON `json:"conflicts,omitempty"`
}

func (m *Module) save(c *echo.Context) error {
	id, err := idParam(c, "album")
	if err != nil {
		return err
	}
	var b saveBody
	if err := json.NewDecoder(c.Request().Body).Decode(&b); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "the body is not JSON with tracks")
	}
	if len(b.Tracks) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "a save names at least one track")
	}
	edits := 0
	for _, t := range b.Tracks {
		edits += len(t.Edits)
	}
	if edits > maxEdits {
		return echo.NewHTTPError(http.StatusBadRequest, "a save holds up to "+strconv.Itoa(maxEdits)+" edits")
	}
	if _, msg := saveAnchor(b); msg != "" {
		return c.JSON(http.StatusUnprocessableEntity, refusal{Error: msg, Reason: ReasonRefused})
	}
	ctx := c.Request().Context()
	row, err := m.store.album(ctx, id)
	if errors.Is(err, errNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "no such album")
	}
	if err != nil {
		return err
	}
	files, err := m.store.albumFiles(ctx, id)
	if err != nil {
		return err
	}
	ps, stop, err := m.planSave(ctx, row, files, b)
	if err != nil {
		return err
	}
	if stop != nil {
		if stop.plain {
			return echo.NewHTTPError(stop.status, stop.body.Error)
		}
		return c.JSON(stop.status, stop.body)
	}
	if ok, err := confirmed(c, ps.warns, b.Confirm); !ok {
		return err
	}
	cr, err := ps.changeRow()
	if err != nil {
		return err
	}
	if err := m.queueChange(ctx, &cr, "web"); err != nil {
		return err
	}
	return c.JSON(http.StatusAccepted, m.changeJSON(ctx, cr))
}

type plannedSave struct {
	row     albumRow
	stored  storedChange
	planned tagio.Result
	warns   []warning
}

func (ps plannedSave) changeRow() (changeRow, error) {
	req, err := json.Marshal(ps.stored)
	if err != nil {
		return changeRow{}, err
	}
	return changeRow{Kind: KindSave, AlbumID: ps.row.ID, Folder: ps.row.Folder, Title: ps.row.Title, Artist: ps.row.Artist,
		State: StateQueued, Request: string(req), CreatedAt: db.At(time.Now())}, nil
}

type saveStop struct {
	status    int
	body      refusal
	plain     bool
	unchanged bool
}

func (m *Module) planSave(ctx context.Context, row albumRow, files []*file, b saveBody) (plannedSave, *saveStop, error) {
	return m.planSaveWithCache(ctx, row, files, b, nil)
}

func (m *Module) planSaveWithCache(ctx context.Context, row albumRow, files []*file, b saveBody, cache *tagio.ReadCache) (plannedSave, *saveStop, error) {
	anchor, msg := saveAnchor(b)
	if msg != "" {
		return plannedSave{}, &saveStop{status: http.StatusUnprocessableEntity, body: refusal{Error: msg, Reason: ReasonRefused}}, nil
	}
	byID := make(map[int64]*file, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	var ch tagio.Change
	stored := storedChange{}
	trackOf := map[string]int64{}
	for _, t := range b.Tracks {
		f := byID[t.ID]
		if f == nil {
			return plannedSave{}, &saveStop{status: http.StatusUnprocessableEntity, plain: true, body: refusal{
				Error: fmt.Sprintf("track %d is not on this album", t.ID), Reason: ReasonRefused, Track: t.ID}}, nil
		}
		abs := m.abs(f.Path)
		fc := tagio.FileChange{Path: abs, Revision: t.Revision}
		for _, e := range t.Edits {
			fc.Edits = append(fc.Edits, e.edit())
		}
		ch.Files = append(ch.Files, fc)
		stored.Files = append(stored.Files, storedFile{Path: f.Path, Revision: t.Revision, Edits: t.Edits})
		trackOf[abs] = t.ID
	}
	if b.Cover != nil {
		if err := m.planCover(ctx, row, files, b, &ch, &stored, cache); err != nil {
			return m.stopFor(err, trackOf)
		}
	}
	w := m.writer(nil)
	w.Cache = cache
	planned, err := w.Check(ch)
	if err != nil {
		return m.stopFor(err, trackOf)
	}
	if len(planned.Files) == 0 && len(stored.Folder) == 0 {
		return plannedSave{}, &saveStop{status: http.StatusUnprocessableEntity, unchanged: true, body: refusal{Error: "nothing to change", Reason: ReasonRefused}}, nil
	}
	if anchor != "" {
		if t := m.otherRelease(files, planned, anchor); t != 0 {
			return plannedSave{}, &saveStop{status: http.StatusUnprocessableEntity, body: refusal{Track: t, Reason: ReasonRefused,
				Error: "These suggestions come from another MusicBrainz release than the album ID the tracks would keep. Accept that release's album ID too."}}, nil
		}
	}
	warns, err := m.identity(ctx, []albumFiles{{row, files}}, planned)
	if err != nil {
		return plannedSave{}, nil, err
	}
	shared, err := m.sharedCover(ctx, row, stored)
	if err != nil {
		return plannedSave{}, nil, err
	}
	return plannedSave{row: row, stored: stored, planned: planned, warns: append(warns, shared...)}, nil, nil
}

func (m *Module) stopFor(err error, trackOf map[string]int64) (plannedSave, *saveStop, error) {
	reason := reasonOf(err)
	status := http.StatusConflict
	switch reason {
	case ReasonRefused:
		status = http.StatusUnprocessableEntity
	case ReasonError:
		return plannedSave{}, nil, err
	}
	out := refusal{Error: (&journal{root: m.root}).message(err), Reason: reason}
	var fe *tagio.FileError
	if errors.As(err, &fe) {
		out.Track = trackOf[fe.Path]
	}
	var ee *tagio.EditError
	if errors.As(err, &ee) {
		out.Field, out.Key = ee.Field, ee.Key
	}
	return plannedSave{}, &saveStop{status: status, body: out}, nil
}

func saveAnchor(b saveBody) (anchor, msg string) {
	for _, t := range b.Tracks {
		for _, e := range t.Edits {
			switch {
			case e.Anchor == "" || e.Anchor == anchor:
			case !musicbrainz.IsID(e.Anchor):
				return "", "anchor " + strconv.Quote(e.Anchor) + " is not a MusicBrainz ID"
			case anchor != "":
				return "", "These suggestions come from two MusicBrainz releases. Save them one release at a time."
			default:
				anchor = e.Anchor
			}
		}
	}
	return anchor, ""
}

func (m *Module) otherRelease(files []*file, planned tagio.Result, anchor string) int64 {
	rules := m.currentRules()
	after := map[string]string{}
	for _, pf := range planned.Files {
		rel := m.rel(pf.Path)
		after[rel] = rules.View(tagio.File{Path: pf.Path, Format: tagio.FormatOf(pf.Path), Tags: pf.After}, rel).First("musicbrainz_albumid")
	}
	for _, f := range files {
		id, ok := after[f.Path]
		if !ok {
			id = f.Facts.MBAlbumID
		}
		if id != "" && id != anchor {
			return f.ID
		}
	}
	return 0
}

func (m *Module) loadCoverEdit(ctx context.Context, ce *coverEdit) (full, emb []byte, donePaths map[string]bool, err error) {
	if ce.Upload != "" {
		if full, err = m.covers.get(ce.Upload); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: no such upload", tagio.ErrRefused)
		}
		if emb, err = m.embeddedCover(ce.Upload, full); err != nil {
			return nil, nil, nil, err
		}
	}
	if ce.Delete && len(ce.doneChanges) > 0 {
		if donePaths, err = m.writtenCoverDeletes(ctx, ce.doneChanges); err != nil {
			return nil, nil, nil, err
		}
	}
	return full, emb, donePaths, nil
}

func (m *Module) trackNeedsCoverEdit(abs string, ce *coverEdit, emb []byte, cache *tagio.ReadCache) (bool, error) {
	tf, err := cacheRead(cache, abs)
	if err != nil {
		return false, err
	}
	if !tf.HasFrontCover() && (ce.Delete || !ce.EveryTrack) {
		return false, nil
	}
	if ce.Upload != "" && tf.HasFrontCover() {
		before, err := cacheFrontCover(cache, abs)
		if err != nil {
			return false, err
		}
		if bytes.Equal(before, emb) {
			return false, nil
		}
	}
	return true, nil
}

func (m *Module) planCover(ctx context.Context, row albumRow, files []*file, b saveBody, ch *tagio.Change, stored *storedChange, cache *tagio.ReadCache) error {
	ce := b.Cover
	refuse := func(msg string) error { return fmt.Errorf("%w: %s", tagio.ErrRefused, msg) }
	if (ce.Upload == "") == !ce.Delete {
		return refuse("a cover edit has an upload or deletes the cover")
	}
	if len(b.Tracks) != len(files) {
		return refuse("a cover edit names every track of the album")
	}
	full, emb, donePaths, err := m.loadCoverEdit(ctx, ce)
	if err != nil {
		return err
	}
	embID := ""
	if ce.Upload != "" {
		if embID, err = m.covers.put(emb); err != nil {
			return err
		}
	}
	for i := range ch.Files {
		if ce.Delete && donePaths[stored.Files[i].Path] {
			continue
		}
		need, err := m.trackNeedsCoverEdit(ch.Files[i].Path, ce, emb, cache)
		if err != nil {
			return &tagio.FileError{Path: ch.Files[i].Path, Err: err}
		}
		if need {
			ch.Files[i].Cover = &tagio.Cover{Data: emb}
			stored.Files[i].Cover = &storedCover{ID: embID}
		}
	}
	busy := m.writer(nil).Busy
	if release := m.abs(row.Folder); busy != nil && busy(release) {
		return &tagio.FileError{Path: release, Err: tagio.ErrBusy}
	}
	target, rels, err := m.coverFolderTargets(ctx, row, files, ce, full)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		abs := m.abs(rel)
		was, _, err := fileHash(abs)
		if err != nil {
			return &tagio.FileError{Path: abs, Err: err}
		}
		op := folderOp{Path: rel, Was: was}
		if rel == target {
			op.ID = ce.Upload
		}
		if op.ID == op.Was {
			continue
		}
		if busy != nil && busy(filepath.Dir(abs)) {
			return &tagio.FileError{Path: abs, Err: tagio.ErrBusy}
		}
		if err := tagio.CheckFile(abs, os.Getuid()); err != nil {
			return &tagio.FileError{Path: abs, Err: err}
		}
		stored.Folder = append(stored.Folder, op)
	}
	return nil
}

func (m *Module) coverFolderTargets(ctx context.Context, row albumRow, files []*file, ce *coverEdit, full []byte) (target string, rels []string, err error) {
	if full != nil {
		target = path.Join(row.Folder, "cover"+storeExt(full))
	}
	for _, dir := range albumFolders(row.Folder, pathsOf(files)) {
		names, err := m.folderCoversErr(dir)
		if err != nil {
			return "", nil, &tagio.FileError{Path: m.abs(dir), Err: err}
		}
		for _, name := range names {
			// Replace disc-folder covers only when damaged; Delete removes them so Navidrome doesn't fall back.
			if rel := path.Join(dir, name); dir == row.Folder || ce.Delete || m.damaged(ctx, rel) {
				rels = append(rels, rel)
			}
		}
	}
	if target != "" && !slices.Contains(rels, target) {
		rels = append(rels, target)
	}
	return target, rels, nil
}

func (m *Module) writtenCoverDeletes(ctx context.Context, changeIDs []int64) (map[string]bool, error) {
	paths, err := selectIn[string](ctx, m.store.db.R, `SELECT DISTINCT f.path FROM library_change_files f
		JOIN library_changes c ON c.id = f.change_id
		WHERE f.change_id IN (?) AND c.undone = 0 AND f.kind = ? AND f.written = 1 AND f.cover_before != '' AND f.cover_after = ''`,
		changeIDs, fileAudio)
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	out := make(map[string]bool, len(paths))
	for _, p := range paths {
		out[p] = true
	}
	return out, nil
}

func (m *Module) coverMatches(ctx context.Context, row albumRow, files []*file, ce *coverEdit, cache *tagio.ReadCache) (bool, error) {
	if (ce.Upload == "") == !ce.Delete {
		return false, nil
	}
	full, emb, donePaths, err := m.loadCoverEdit(ctx, ce)
	if err != nil {
		if errors.Is(err, tagio.ErrRefused) {
			return false, nil
		}
		return false, err
	}
	for _, f := range files {
		if ce.Delete && donePaths[f.Path] {
			continue
		}
		need, err := m.trackNeedsCoverEdit(m.abs(f.Path), ce, emb, cache)
		if err != nil || need {
			return false, nil
		}
	}
	target, rels, err := m.coverFolderTargets(ctx, row, files, ce, full)
	if err != nil {
		return false, nil
	}
	for _, rel := range rels {
		was, _, err := fileHash(m.abs(rel))
		if err != nil {
			return false, nil
		}
		want := ""
		if rel == target {
			want = ce.Upload
		}
		if want != was {
			return false, nil
		}
	}
	return true, nil
}

func (m *Module) sharedCover(ctx context.Context, row albumRow, stored storedChange) ([]warning, error) {
	if len(stored.Folder) == 0 {
		return nil, nil
	}
	albums, err := m.store.folderAlbums(ctx, row.Folder)
	if err != nil {
		return nil, err
	}
	others := 0
	for _, a := range albums {
		if a.ID != row.ID {
			others++
		}
	}
	switch others {
	case 0:
		return nil, nil
	case 1:
		return []warning{{Kind: ConfirmSharedCover, Message: "Another album shares this folder, and Navidrome shows the folder's cover for it too, so this changes that album's cover."}}, nil
	}
	return []warning{{Kind: ConfirmSharedCover, Message: fmt.Sprintf(
		"%d other albums share this folder, and Navidrome shows the folder's cover for them too, so this changes their covers.", others)}}, nil
}

func (m *Module) queueChange(ctx context.Context, cr *changeRow, by string) error {
	return m.queueJob(ctx, cr, by, WriteJob)
}

func (m *Module) queueJob(ctx context.Context, cr *changeRow, by, job string) error {
	if err := m.store.db.Write(ctx, func(tx *sqlx.Tx) error { return m.queueJobTx(ctx, tx, cr, by, job) }); err != nil {
		return err
	}
	m.jobs.Kick()
	m.publishChange(ctx, *cr)
	return nil
}

func hasActiveChange(ctx context.Context, tx *sqlx.Tx, cond string, args ...any) (bool, error) {
	var n int
	err := tx.GetContext(ctx, &n, `SELECT count(*) FROM library_changes WHERE `+cond+` AND state IN (?, ?)`, append(args, StateQueued, StateWriting)...)
	return n > 0, err
}

func (m *Module) queueJobTx(ctx context.Context, tx *sqlx.Tx, cr *changeRow, by, job string) error {
	if cr.Target != nil {
		if busy, err := hasActiveChange(ctx, tx, `target = ?`, *cr.Target); err != nil || busy {
			return cmp.Or(err, errReversing)
		}
		if cr.AlbumID != 0 {
			if busy, err := hasActiveChange(ctx, tx, `album_id = ?`, cr.AlbumID); err != nil || busy {
				return cmp.Or(err, errAlbumWriting)
			}
		}
	}
	if cr.Kind == KindDelete {
		if busy, err := hasActiveChange(ctx, tx, `kind = ? AND folder = ?`, KindDelete, cr.Folder); err != nil || busy {
			return cmp.Or(err, errDeleting)
		}
	}
	if err := m.store.insertChange(ctx, tx, cr); err != nil {
		return err
	}
	e, err := m.jobs.Enqueue(ctx, tx, jobs.Request{Type: job, Payload: writePayload{Change: cr.ID}, CreatedBy: by})
	if err != nil {
		return err
	}
	cr.JobID = &e.ID
	_, err = tx.ExecContext(ctx, `UPDATE library_changes SET job_id = ? WHERE id = ?`, e.ID, cr.ID)
	return err
}

func (m *Module) refuse(c *echo.Context, err error, trackOf map[string]int64) error {
	_, stop, err := m.stopFor(err, trackOf)
	if err != nil {
		return err
	}
	return c.JSON(stop.status, stop.body)
}

type albumFiles struct {
	row   albumRow
	files []*file
}

func (m *Module) identity(ctx context.Context, albums []albumFiles, planned tagio.Result) ([]warning, error) {
	rules := m.currentRules()
	ends := map[string]string{}
	var before, now []string
	for _, pf := range planned.Files {
		rel := m.rel(pf.Path)
		ft := tagio.FormatOf(pf.Path)
		was := rules.View(tagio.File{Path: pf.Path, Format: ft, Tags: pf.Before}, rel)
		will := rules.View(tagio.File{Path: pf.Path, Format: ft, Tags: pf.After}, rel)
		ends[rel] = will.AlbumID()
		before = appendNew(before, was.AlbumArtists()...)
		now = appendNew(now, will.AlbumArtists()...)
	}
	var out []warning
	add := func(w warning) {
		if !slices.ContainsFunc(out, func(o warning) bool { return o.Kind == w.Kind }) {
			out = append(out, w)
		}
	}
	for _, a := range albums {
		var ids []string
		for _, f := range a.files {
			id, ok := ends[f.Path]
			if !ok {
				id = f.Facts.AlbumID
			}
			ids = appendNew(ids, id)
		}
		if len(ids) > 1 {
			add(warning{Kind: ConfirmSplit, Message: fmt.Sprintf(
				"Navidrome will show these tracks as %d albums. The album's star and rating go with the tracks that move, and an undo leaves them on neither album.", len(ids))})
		}
		for _, id := range ids {
			if id == a.row.NDID {
				continue
			}
			taken, err := m.store.albumIDTaken(ctx, id, a.row.ID)
			if err != nil {
				return nil, err
			}
			if taken {
				add(warning{Kind: ConfirmMerge, Message: "Navidrome will merge these tracks into another album. If both albums have a star or a rating, this album's is lost."})
			}
		}
	}
	slices.Sort(before)
	slices.Sort(now)
	if !slices.Equal(before, now) {
		add(warning{Kind: ConfirmArtist, Message: "This renames the album artist in Navidrome. The old name keeps its star and rating, and an undo brings them back."})
	}
	order := []string{ConfirmSplit, ConfirmMerge, ConfirmArtist}
	slices.SortStableFunc(out, func(a, b warning) int { return slices.Index(order, a.Kind) - slices.Index(order, b.Kind) })
	return out, nil
}

func confirmed(c *echo.Context, warns []warning, confirm []string) (bool, error) {
	var missing []warning
	for _, w := range warns {
		if !slices.Contains(confirm, w.Kind) {
			missing = append(missing, w)
		}
	}
	if missing == nil {
		return true, nil
	}
	return false, c.JSON(http.StatusConflict, refusal{Error: "confirm what Navidrome will do", Reason: "confirm", Confirm: missing})
}

func appendNew(ss []string, vs ...string) []string {
	for _, v := range vs {
		if !slices.Contains(ss, v) {
			ss = append(ss, v)
		}
	}
	return ss
}

type writePayload struct {
	Change int64 `json:"change"`
}

func (m *Module) JobTypes() []jobs.Type {
	return []jobs.Type{
		{Name: WriteJob, Queue: jobs.QueueTags, MaxAttempts: 1, OnCancelled: m.writeCancelled, AfterCancelled: m.writeAfterCancelled, Steps: []jobs.Step{{Name: "write", Run: m.write}}},
		{Name: DeleteJob, Queue: jobs.QueueTags, MaxAttempts: 1, Steps: []jobs.Step{{Name: "delete", Run: m.deleteStep}, {Name: "navidrome", Run: m.navidromeStep}}},
		{Name: RunJob, Queue: jobs.QueueTags, MaxAttempts: 1, OnFailed: m.runFailed, OnCancelled: m.runCancelled, Steps: []jobs.Step{{Name: "album", Run: m.runSlice}}},
		{Name: AnalyzeJob, Queue: jobs.QueueAnalysis, MaxAttempts: 1, OnFailed: m.runFailed, Steps: []jobs.Step{{Name: "album", Run: m.analyzeSlice}}},
		{Name: FingerprintJob, Queue: jobs.QueueAnalysis, MaxAttempts: 1, Quiet: true, Steps: []jobs.Step{{Name: "listen", Run: m.fingerprint}}},
		{Name: RetentionJob, Queue: jobs.QueueSystem, MaxAttempts: 1, Quiet: true, Steps: []jobs.Step{{Name: "trim", Run: m.retain}}},
	}
}

func (*Module) Schedules() []jobs.Schedule {
	return []jobs.Schedule{{Name: RetentionJob, At: "05:15", Request: func(context.Context) (jobs.Request, error) {
		return jobs.Request{Type: RetentionJob}, nil
	}}}
}

func (m *Module) writeCancelled(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
	// Only finalize queued rows: pre-rename cancels already reset writing -> queued,
	// while a hard-stopped writing row must stay for reconcileAll to inspect disk.
	_, err := tx.ExecContext(ctx, `UPDATE library_changes SET state = ?, reason = ?, error = ?, finished_at = ? WHERE job_id = ? AND state = ?`,
		StateFailed, ReasonCancelled, "The write was cancelled.", db.Now(), j.ID, StateQueued)
	return err
}

func (m *Module) writeAfterCancelled(ctx context.Context, j jobs.Info, _ string) {
	bg := context.WithoutCancel(ctx)
	var c changeRow
	if err := m.store.db.R.GetContext(bg, &c, `SELECT `+changeCols+` FROM library_changes WHERE job_id = ?`, j.ID); err != nil {
		return
	}
	if c.State == StateFailed && c.Reason == ReasonCancelled {
		m.publishChange(bg, c)
	}
}

func (m *Module) write(ctx context.Context, r *jobs.Run) error {
	m.startupCleanup(ctx)
	var p writePayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	c, err := m.store.change(ctx, m.store.db.R, p.Change)
	if errors.Is(err, errNotFound) {
		return jobs.Permanent(err)
	}
	if err != nil {
		return err
	}
	switch c.State {
	case StateQueued:
	case StateWriting:
		r.Log().Warn("The write was cut off; settling it from the files")
		err := m.reconcile(ctx, c)
		m.afterWrite(ctx, c.ID)
		return err
	default:
		return nil
	}
	if err := m.writeChange(ctx, c, r.Log()); err != nil {
		return err
	}
	m.afterWrite(ctx, c.ID)
	return nil
}

func (m *Module) writeChange(ctx context.Context, c changeRow, log *jobs.Logger) error {
	var sc storedChange
	if err := json.Unmarshal([]byte(c.Request), &sc); err != nil {
		return jobs.Permanent(err)
	}
	ch, covers, perr := m.prepare(ctx, sc)
	j := &journal{
		s: m.store, root: m.root, id: c.ID, now: time.Now, covers: covers, folder: sc.Folder,
		canceled: func() bool { return ctx.Err() != nil }, afterBegin: m.afterBegin,
	}
	var res tagio.Result
	werr := perr
	if perr == nil {
		res, werr = m.writer(j).Write(ctx, ch)
	}
	bg := context.WithoutCancel(ctx)
	if !j.begun && ctx.Err() != nil {
		log.Warn("The write stopped: %s", j.message(cmp.Or(werr, ctx.Err())))
		return ctx.Err()
	}
	if j.requeued {
		log.Warn("The write stopped: %s", j.message(cmp.Or(werr, ctx.Err())))
		return cmp.Or(ctx.Err(), werr)
	}
	if !j.begun && werr == nil {
		if _, err := j.Begin(ctx, tagio.Result{}); err != nil {
			if ctx.Err() != nil {
				log.Warn("The write stopped: %s", j.message(err))
				return ctx.Err()
			}
			werr = err
		}
	}
	if !j.begun {
		if err := j.fail(bg, werr); err != nil {
			return err
		}
	} else if !j.closed {
		if werr == nil && len(res.Files) == 0 && ctx.Err() != nil {
			if err := j.reset(bg); err != nil {
				return err
			}
			log.Warn("The write stopped: %s", j.message(ctx.Err()))
			return ctx.Err()
		}
		if werr == nil {
			werr = m.writeFolder(ctx, j)
		}
		if err := j.close(bg, werr); err != nil {
			return err
		}
	}
	if werr != nil {
		log.Warn("The write stopped: %s", j.message(werr))
	} else {
		log.Info("Wrote %d files of %s", len(res.Files), c.Folder)
	}
	return nil
}

func (m *Module) prepare(ctx context.Context, sc storedChange) (tagio.Change, map[string]coverRecord, error) {
	var ch tagio.Change
	covers := map[string]coverRecord{}
	for _, f := range sc.Files {
		abs := m.abs(f.Path)
		fc := tagio.FileChange{Path: abs, Revision: f.Revision}
		for _, e := range f.Edits {
			fc.Edits = append(fc.Edits, e.edit())
		}
		if f.Cover != nil {
			var data []byte
			if f.Cover.ID != "" {
				b, err := m.covers.get(f.Cover.ID)
				if err != nil {
					return ch, nil, fmt.Errorf("the cover to write: %w", err)
				}
				data = b
			}
			fc.Cover = &tagio.Cover{Data: data, Description: f.Cover.Description}
			old, pic, err := tagio.FrontPicture(abs)
			if err != nil {
				return ch, nil, &tagio.FileError{Path: abs, Err: err}
			}
			cv := coverRecord{after: f.Cover.ID}
			if old != nil {
				if cv.before, err = m.covers.put(old); err != nil {
					return ch, nil, err
				}
				cv.beforeDesc = pic.Description
			}
			if data != nil {
				cv.afterDesc = f.Cover.Description
				if old != nil {
					cv.afterDesc = cv.beforeDesc
				}
			}
			covers[f.Path] = cv
		}
		ch.Files = append(ch.Files, fc)
	}
	for _, op := range sc.Folder {
		abs := m.abs(op.Path)
		h, b, err := fileHash(abs)
		if err != nil {
			return ch, nil, &tagio.FileError{Path: abs, Err: err}
		}
		if h != op.Was {
			return ch, nil, &tagio.FileError{Path: abs, Err: tagio.ErrConflict}
		}
		if err := tagio.CheckFile(abs, os.Getuid()); err != nil {
			return ch, nil, &tagio.FileError{Path: abs, Err: err}
		}
		if b != nil {
			if _, err := m.covers.put(b); err != nil {
				return ch, nil, err
			}
		}
		if op.ID != "" {
			if _, err := m.covers.get(op.ID); err != nil {
				return ch, nil, fmt.Errorf("the cover to write: %w", err)
			}
		}
	}
	return ch, covers, nil
}

func (m *Module) writeFolder(ctx context.Context, j *journal) error {
	ops := slices.Clone(j.folder)
	slices.SortStableFunc(ops, func(a, b folderOp) int { return cmp.Compare(boolInt(a.ID == ""), boolInt(b.ID == "")) })
	busy := m.writer(nil).Busy
	for _, op := range ops {
		abs := m.abs(op.Path)
		fail := func(err error) error { return &tagio.FileError{Path: abs, Err: err} }
		if busy != nil && busy(filepath.Dir(abs)) {
			return fail(tagio.ErrBusy)
		}
		if h, _, err := fileHash(abs); err != nil || h != op.Was {
			return fail(cmp.Or(err, tagio.ErrConflict))
		}
		if op.ID == "" {
			if err := tagio.RemoveFile(abs, os.Getuid()); err != nil {
				return fail(err)
			}
		} else {
			b, err := m.covers.get(op.ID)
			if err != nil {
				return fail(err)
			}
			if err := tagio.ReplaceFile(abs, b, os.Getuid()); err != nil {
				return fail(err)
			}
		}
		if err := j.wrote(context.WithoutCancel(ctx), op.Path); err != nil {
			return err
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (m *Module) triggerScan(ctx context.Context) {
	m.Kick()
	if scan := m.scanner(); scan != nil {
		if err := scan(ctx); err != nil {
			m.log.Warn("library: ask Navidrome to scan", "error", err)
		}
	}
}

func (m *Module) afterWrite(ctx context.Context, id int64) {
	ctx = context.WithoutCancel(ctx)
	c, err := m.store.change(ctx, m.store.db.R, id)
	if err != nil {
		m.log.Error("library: read a change", "change", id, "error", err)
		return
	}
	m.publishChange(ctx, c)
	if c.State != StateFailed {
		m.triggerScan(ctx)
	}
}

func (m *Module) abs(rel string) string { return filepath.Join(m.root, filepath.FromSlash(rel)) }

func (m *Module) rel(abs string) string {
	if rel, err := filepath.Rel(m.root, abs); err == nil {
		return filepath.ToSlash(rel)
	}
	return abs
}

func (m *Module) writer(j tagio.Journal) *tagio.Writer {
	w := tagio.NewWriter()
	m.mu.Lock()
	w.Busy = m.busy
	m.mu.Unlock()
	w.Journal = j
	return w
}
