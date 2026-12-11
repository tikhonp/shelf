package downloads

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/source"
)

// Notifier gives a download's Telegram status message its final text.
type Notifier interface {
	Notify(ctx context.Context, d Download) error
}

// Scanner asks the library to scan soon after downloads end.
type Scanner interface {
	RequestScan(ctx context.Context) error
}

// MissingRemover asks Navidrome to forget tracks whose files were removed with
// a superseded release folder.
type MissingRemover interface {
	RemoveMissing(ctx context.Context, folder string) (removed int, purges bool, err error)
}

// QueueRequest asks for a download, by ref or by link.
type QueueRequest struct {
	Ref       source.Ref
	URL       string
	Format    string
	Force     bool
	Origin    string
	OriginRef OriginRef
}

// Service holds downloads.
type Service struct {
	Now       func() time.Time
	PurgeWait time.Duration

	enabled    bool
	cfg        *config.Config
	db         *db.DB
	jobs       *jobs.System
	hub        *hub.Hub
	sources    *source.Registry
	log        *slog.Logger
	lookupWait time.Duration

	mu       sync.Mutex
	notifier Notifier
	scanner  Scanner
	missing  MissingRemover
	working  map[int64][]string
}

func (s *Service) init(d module.Deps) {
	s.enabled = d.Cfg.DownloadsEnabled
	s.cfg, s.db, s.jobs, s.hub, s.sources, s.log = d.Cfg, d.DB, d.Jobs, d.Hub, d.Sources, d.Log
	s.lookupWait = defaultLookupWait
}

func (s *Service) now() db.Time { return db.At(s.Now()) }

// SetNotifier wires the bot.
func (s *Service) SetNotifier(n Notifier) {
	s.mu.Lock()
	s.notifier = n
	s.mu.Unlock()
}

// SetScanner wires the library.
func (s *Service) SetScanner(sc Scanner) {
	s.mu.Lock()
	s.scanner = sc
	s.mu.Unlock()
}

// SetMissingRemover wires Navidrome missing-track cleanup for superseded folders.
func (s *Service) SetMissingRemover(m MissingRemover) {
	s.mu.Lock()
	s.missing = m
	s.mu.Unlock()
}

func (s *Service) ports() (Notifier, Scanner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notifier, s.scanner
}

func (s *Service) missingPort() MissingRemover {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.missing
}

func (s *Service) target(r QueueRequest) (source.Ref, source.Downloader, error) {
	ref := r.Ref
	var src source.Source
	if r.URL != "" {
		var ok bool
		if ref, src, ok = s.sources.ParseLink(r.URL); !ok {
			if _, refused := s.sources.RefusedLink(r.URL); refused {
				return ref, nil, ErrRefusedLink
			}
			return ref, nil, ErrUnknownLink
		}
	} else {
		if !ref.Valid() {
			return ref, nil, fmt.Errorf("%w: a download needs a link or a source, kind and ID", ErrBadRequest)
		}
		var ok bool
		if src, ok = s.sources.Get(ref.Source); !ok {
			return ref, nil, fmt.Errorf("%w: no source %q", ErrUnknownSource, ref.Source)
		}
	}
	if !source.IsEnabled(src) {
		return ref, nil, fmt.Errorf("%w: %s is not set up in Shelf", ErrUnknownSource, src.Name())
	}
	dl, ok := src.(source.Downloader)
	if !ok {
		return ref, nil, fmt.Errorf("%w: %s can't download", ErrUnknownSource, src.Name())
	}
	return ref, dl, nil
}

func format(dl source.Downloader, ref source.Ref, id string) (string, error) {
	formats := dl.Formats()
	if id == "" {
		f, ok := source.DefaultFormat(formats)
		if !ok {
			return "", fmt.Errorf("%w: %s lists none", ErrUnknownFormat, ref.Source)
		}
		return f.ID, nil
	}
	if !strings.Contains(id, ":") {
		id = ref.Source + ":" + id
	}
	if _, ok := source.FindFormat(formats, id); !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownFormat, id)
	}
	return id, nil
}

const defaultLookupWait = 5 * time.Second

// Queue creates a download and its job. An album, playlist or track that is
// already in downloaded_items gives a skipped download unless r.Force.
func (s *Service) Queue(ctx context.Context, r QueueRequest) (Download, error) {
	if !s.enabled {
		return Download{}, ErrDisabled
	}
	switch r.Origin {
	case OriginWeb, OriginTelegram, OriginCLI:
	default:
		return Download{}, fmt.Errorf("%w: unknown origin %q", ErrBadRequest, r.Origin)
	}
	ref, dl, err := s.target(r)
	if err != nil {
		return Download{}, err
	}
	f, err := format(dl, ref, r.Format)
	if err != nil {
		return Download{}, err
	}
	a := identity.From(ctx)
	if r.Origin == OriginTelegram && r.OriginRef.UserID != 0 {
		a = identity.Telegram(r.OriginRef.UserID, r.OriginRef.Username)
	}
	if a.ID == "" {
		if r.Origin == OriginCLI {
			a = identity.Author{ID: "cli", Name: "CLI"}
		} else {
			a = identity.Author{ID: "anonymous", Name: "Anonymous"}
		}
	}
	nd := newDownload{
		author: a, ref: ref, url: r.URL, format: f, force: r.Force, origin: r.Origin, originRef: r.OriginRef,
		createdBy: identity.Job(ctx, createdBy(r.Origin, r.OriginRef)),
	}
	var d Download
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		id, err := s.create(ctx, tx, nd)
		if err != nil {
			return err
		}
		d, err = loadWith(ctx, tx, id)
		return err
	}); err != nil {
		return Download{}, err
	}
	d = s.fillSkipped(ctx, d, dl)
	s.publish(d, "")
	if d.Status != Skipped {
		s.jobs.Kick()
	}
	return d, nil
}

func (s *Service) fillSkipped(ctx context.Context, d Download, dl source.Downloader) Download {
	if d.Status != Skipped || (d.Title != "" && d.Artist != "" && d.CoverURL != "") {
		return d
	}
	res, ok := dl.(source.Resolver)
	if !ok {
		return d
	}
	lookup, cancel := context.WithTimeout(ctx, s.lookupWait)
	defer cancel()
	item, err := res.Item(lookup, d.Ref)
	if err != nil {
		s.log.Warn("downloads: lookup of a skipped item", "download", d.ID, "error", err)
		return d
	}
	title, artist, cover := cmp.Or(d.Title, item.Title), cmp.Or(d.Artist, item.Artist), cmp.Or(d.CoverURL, item.CoverURL)
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE downloads SET title = ?, artist = ?, cover_url = ? WHERE id = ?`,
			title, artist, cover, d.ID)
		return err
	}); err != nil {
		s.log.Error("downloads: store a skipped item", "download", d.ID, "error", err)
		return d
	}
	d.Title, d.Artist, d.CoverURL = title, artist, cover
	return d
}

type newDownload struct {
	author               identity.Author
	ref                  source.Ref
	url, format          string
	force                bool
	origin               string
	originRef            OriginRef
	parentID             int64
	createdBy            string
	title, artist, cover string
}

func (s *Service) create(ctx context.Context, tx *sqlx.Tx, nd newDownload) (int64, error) {
	if nd.parentID != 0 {
		var parent struct {
			ID   string `db:"author_id"`
			Name string `db:"author"`
		}
		if err := tx.GetContext(ctx, &parent, `SELECT COALESCE(author_id,'') AS author_id, author FROM downloads WHERE id=?`, nd.parentID); err != nil {
			return 0, err
		}
		nd.author = identity.Author{ID: parent.ID, Name: parent.Name}
	}
	oref, err := json.Marshal(nd.originRef)
	if err != nil {
		return 0, err
	}
	now, parent := s.now(), nullable(nd.parentID)
	if !nd.force && !nd.ref.Kind.Collection() {
		var have struct {
			Path, Title, Artist string
		}
		err := tx.GetContext(ctx, &have, `SELECT path, title, artist FROM downloaded_items WHERE source = ? AND kind = ? AND item_id = ?`,
			nd.ref.Source, nd.ref.Kind, nd.ref.ID)
		if err == nil {
			var last struct {
				Title    string `db:"title"`
				Artist   string `db:"artist"`
				CoverURL string `db:"cover_url"`
			}
			_ = tx.GetContext(ctx, &last, `
				SELECT title, artist, cover_url FROM downloads
				WHERE source = ? AND kind = ? AND item_id = ? AND title != '' ORDER BY id DESC LIMIT 1`,
				nd.ref.Source, nd.ref.Kind, nd.ref.ID)
			res, err := tx.ExecContext(ctx, `
				INSERT INTO downloads (parent_id, source, kind, item_id, url, format, force, title, artist, cover_url,
					status, folder, origin, origin_ref, created_at, finished_at, author_id, author)
				VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, 'skipped', ?, ?, ?, ?, ?, ?, ?)`,
				parent, nd.ref.Source, nd.ref.Kind, nd.ref.ID, nd.url, nd.format,
				cmp.Or(nd.title, last.Title, have.Title), cmp.Or(nd.artist, last.Artist, have.Artist), cmp.Or(nd.cover, last.CoverURL),
				have.Path, nd.origin, string(oref), now, now, authorID(nd.author.ID), nd.author.Name)
			if err != nil {
				return 0, err
			}
			return res.LastInsertId()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO downloads (parent_id, source, kind, item_id, url, format, force, title, artist, cover_url,
			status, origin, origin_ref, created_at, author_id, author)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?)`,
		parent, nd.ref.Source, nd.ref.Kind, nd.ref.ID, nd.url, nd.format, nd.force, nd.title, nd.artist, nd.cover,
		nd.origin, string(oref), now, authorID(nd.author.ID), nd.author.Name)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, s.enqueue(ctx, tx, id, nd.ref, nd.createdBy)
}

func (s *Service) enqueue(ctx context.Context, tx *sqlx.Tx, id int64, ref source.Ref, by string) error {
	e, err := s.jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobType, Queue: queueFor(ref.Source), Payload: payload{DownloadID: id},
		ResourceKey: "item:" + ref.String(), CreatedBy: by,
	})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE downloads SET job_id = ? WHERE id = ?`, e.ID, id)
	return err
}

func queueFor(sourceID string) jobs.Queue {
	if q := jobs.Queue(sourceID); jobs.Concurrency[q] > 0 && q != jobs.QueueLibrary && q != jobs.QueueTags {
		return q
	}
	return jobs.QueueSystem
}

func (s *Service) load(ctx context.Context, id int64) (Download, error) {
	return loadWith(ctx, s.db.R, id)
}

func loadWith(ctx context.Context, q sqlx.QueryerContext, id int64) (Download, error) {
	var r row
	if err := sqlx.GetContext(ctx, q, &r, `SELECT `+columns+` FROM downloads WHERE id = ?`, id); errors.Is(err, sql.ErrNoRows) {
		return Download{}, ErrNotFound
	} else if err != nil {
		return Download{}, err
	}
	return r.download(), nil
}

func (s *Service) tracks(ctx context.Context, q sqlx.QueryerContext, id int64) ([]Track, error) {
	var out []Track
	err := sqlx.SelectContext(ctx, q, &out, `SELECT `+trackColumns+` FROM download_tracks WHERE download_id = ? ORDER BY position`, id)
	return out, err
}

func (s *Service) children(ctx context.Context, id int64) ([]Download, error) {
	return selectDownloads(ctx, s.db.R, `SELECT `+columns+` FROM downloads WHERE parent_id = ? ORDER BY id`, id)
}

func selectDownloads(ctx context.Context, q sqlx.QueryerContext, query string, args ...any) ([]Download, error) {
	var rows []row
	if err := sqlx.SelectContext(ctx, q, &rows, query, args...); err != nil {
		return nil, err
	}
	out := make([]Download, len(rows))
	for i, r := range rows {
		out[i] = r.download()
	}
	return out, nil
}

// Get reads one download with its tracks and children.
func (s *Service) Get(ctx context.Context, id int64) (Detail, error) {
	d, err := s.load(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	det := Detail{Download: d}
	if det.Tracks, err = s.tracks(ctx, s.db.R, id); err != nil {
		return Detail{}, err
	}
	if det.Children, err = s.children(ctx, id); err != nil {
		return Detail{}, err
	}
	if (d.Status == Done || d.Status == Partial) && d.Folder != "" && !d.Ref.Kind.Collection() {
		det.ProvenancePath = path.Join(d.Folder, ProvenanceFile)
	}
	return det, nil
}

// List returns top-level downloads, newest first, or with a Folder every
// download of that folder.
func (s *Service) List(ctx context.Context, f Filter) ([]Download, error) {
	var where []string
	var args []any
	if f.Folder != "" {
		where, args = append(where, "folder = ?"), append(args, f.Folder)
	} else {
		where = append(where, "parent_id IS NULL")
	}
	if len(f.Statuses) > 0 {
		for _, st := range f.Statuses {
			args = append(args, string(st))
		}
		where = append(where, "status IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Statuses)), ",")+")")
	}
	if f.Source != "" {
		where, args = append(where, "source = ?"), append(args, f.Source)
	}
	if f.Before > 0 {
		where, args = append(where, "id < ?"), append(args, f.Before)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	return selectDownloads(ctx, s.db.R,
		`SELECT `+columns+` FROM downloads WHERE `+strings.Join(where, " AND ")+` ORDER BY id DESC LIMIT ?`,
		append(args, limit)...)
}

// Cancel stops a queued or running download. An artist or label cancels its albums.
func (s *Service) Cancel(ctx context.Context, id int64, by string) error {
	d, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	if d.Status.Final() {
		return ErrNotActive
	}
	targets := []Download{d}
	if d.Ref.Kind.Collection() {
		kids, err := s.children(ctx, id)
		if err != nil {
			return err
		}
		targets = append(targets, kids...)
	}
	for _, t := range targets {
		if t.Status.Final() || t.JobID == 0 {
			continue
		}
		if err := s.jobs.Cancel(ctx, t.JobID, by); err != nil && !errors.Is(err, jobs.ErrNotActive) {
			return err
		}
	}
	return nil
}

// Retry queues a failed, partial or canceled download again, with a new job.
func (s *Service) Retry(ctx context.Context, id int64, by string) (Download, error) {
	if !s.enabled {
		return Download{}, ErrDisabled
	}
	var updated []Download
	var ret Download
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		d, err := loadWith(ctx, tx, id)
		if err != nil {
			return err
		}
		if !d.Status.Retryable() {
			return ErrNotRetryable
		}
		if d.ParentID != 0 {
			return fmt.Errorf("%w: retry the artist or label download %d instead", ErrNotRetryable, d.ParentID)
		}
		var kids []Download
		if d.Ref.Kind.Collection() {
			if kids, err = selectDownloads(ctx, tx, `SELECT `+columns+` FROM downloads WHERE parent_id = ? ORDER BY id`, id); err != nil {
				return err
			}
		}
		var touched []int64
		if len(kids) == 0 {
			touched = append(touched, id)
			if err := s.requeue(ctx, tx, d, by); err != nil {
				return err
			}
		} else {
			for _, kd := range kids {
				if !kd.Status.Retryable() {
					continue
				}
				touched = append(touched, kd.ID)
				if err := s.requeue(ctx, tx, kd, by); err != nil {
					return err
				}
			}
			touched = append(touched, id)
			if _, err := tx.ExecContext(ctx, `UPDATE downloads SET status = 'running', error = '', finished_at = NULL, notified = 0 WHERE id = ?`, id); err != nil {
				return err
			}
			if _, err := s.refreshParent(ctx, tx, id, false); err != nil {
				return err
			}
		}
		// Snapshot committed rows before kicking the runner so the caller and
		// SSE stream do not observe an already-claimed running row or out-of-order event.
		updated = make([]Download, 0, len(touched))
		for _, t := range touched {
			row, err := loadWith(ctx, tx, t)
			if err != nil {
				return err
			}
			updated = append(updated, row)
			if t == id {
				ret = row
			}
		}
		return nil
	}); err != nil {
		return Download{}, err
	}
	for _, d := range updated {
		s.publish(d, "")
	}
	s.jobs.Kick()
	return ret, nil
}

func (s *Service) requeue(ctx context.Context, tx *sqlx.Tx, d Download, by string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE downloads SET status = 'queued', error = '', tracks_done = 0, tracks_failed = 0, tracks_unavailable = 0, bytes = 0,
			started_at = NULL, finished_at = NULL, notified = 0
		WHERE id = ?`, d.ID); err != nil {
		return err
	}
	return s.enqueue(ctx, tx, d.ID, d.Ref, by)
}

func (s *Service) publish(d Download, current string) {
	s.hub.Publish(Topic, d.event(current))
}

// Ahead counts the downloads of the same source that run or wait before this queued one.
func (s *Service) Ahead(ctx context.Context, id int64) (int, error) {
	d, err := s.load(ctx, id)
	if err != nil {
		return 0, err
	}
	var n int
	err = s.db.R.GetContext(ctx, &n, `
		SELECT count(*) FROM downloads
		WHERE source = ? AND id < ? AND status IN ('queued', 'running') AND kind NOT IN ('artist', 'label')`,
		d.Ref.Source, id)
	return n, err
}

// DownloadedAt says when ref went into downloaded_items. ErrNotFound when absent.
func (s *Service) DownloadedAt(ctx context.Context, ref source.Ref) (time.Time, error) {
	var at db.Time
	err := s.db.R.GetContext(ctx, &at, `SELECT at FROM downloaded_items WHERE source = ? AND kind = ? AND item_id = ?`,
		ref.Source, string(ref.Kind), ref.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	return at.Time, err
}

func authorID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

// Downloaded is a row of downloaded_items that didn't come from a download's finish step.
type Downloaded struct {
	Ref           source.Ref
	Quality       string
	Path          string
	Title, Artist string
}

// IsDownloaded reports whether ref is in downloaded_items at any quality.
func (s *Service) IsDownloaded(ctx context.Context, ref source.Ref) (bool, error) {
	var n int
	err := s.db.R.GetContext(ctx, &n, `SELECT count(*) FROM downloaded_items WHERE source = ? AND kind = ? AND item_id = ?`,
		ref.Source, string(ref.Kind), ref.ID)
	return n > 0, err
}

// RecordDownloaded adds an item a source wrote inside another download.
func (s *Service) RecordDownloaded(ctx context.Context, d Downloaded) error {
	_, err := s.addDownloaded(ctx, []Downloaded{d}, false)
	return err
}

// ImportDownloaded adds rows from an older tool's history, marked imported.
func (s *Service) ImportDownloaded(ctx context.Context, rows []Downloaded) (int, error) {
	return s.addDownloaded(ctx, rows, true)
}

func (s *Service) addDownloaded(ctx context.Context, rows []Downloaded, imported bool) (int, error) {
	added := 0
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		now := s.now()
		for _, d := range rows {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO downloaded_items (source, kind, item_id, quality, path, title, artist, imported, at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (source, kind, item_id) DO NOTHING`,
				d.Ref.Source, string(d.Ref.Kind), d.Ref.ID, d.Quality, d.Path, d.Title, d.Artist, imported, now)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			added += int(n)
		}
		return nil
	})
	return added, err
}

// Record is a downloaded item and the release folder it went to.
type Record struct {
	Ref        source.Ref
	Path       string
	DownloadID int64
	Quality    string
	Imported   bool
	At         time.Time
}

// Records lists the downloaded items that name a release folder.
func (s *Service) Records(ctx context.Context) ([]Record, error) {
	var rows []struct {
		Source     string  `db:"source"`
		Kind       string  `db:"kind"`
		ItemID     string  `db:"item_id"`
		DownloadID int64   `db:"download_id"`
		Quality    string  `db:"quality"`
		Path       string  `db:"path"`
		Imported   bool    `db:"imported"`
		At         db.Time `db:"at"`
	}
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT source, kind, item_id, COALESCE(download_id, 0) AS download_id, quality, path, imported, at
		FROM downloaded_items WHERE path <> '' ORDER BY at, source, kind, item_id`); err != nil {
		return nil, err
	}
	out := make([]Record, len(rows))
	for i, r := range rows {
		out[i] = Record{
			Ref:  source.Ref{Source: r.Source, Kind: source.Kind(r.Kind), ID: r.ItemID},
			Path: r.Path, DownloadID: r.DownloadID, Quality: r.Quality, Imported: r.Imported, At: r.At.Time,
		}
	}
	return out, nil
}

// Forget drops the downloaded items in folder and under it.
func (s *Service) Forget(ctx context.Context, folder string) (int64, error) {
	folder = strings.Trim(folder, "/")
	if folder == "" || folder == "." {
		return 0, nil
	}
	prefix := folder + "/"
	var n int64
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_folders WHERE folder = ? OR substr(folder, 1, length(?)) = ?`,
			folder, prefix, prefix); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM downloaded_items WHERE path = ? OR substr(path, 1, length(?)) = ?`,
			folder, prefix, prefix)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

const statusBatch = 300

// Statuses says what shelf knows of each item's downloads.
func (s *Service) Statuses(ctx context.Context, refs []source.Ref) (map[source.Ref]source.Status, error) {
	out := map[source.Ref]source.Status{}
	seen := make(map[source.Ref]bool, len(refs))
	uniq := make([]source.Ref, 0, len(refs))
	for _, r := range refs {
		if !seen[r] {
			seen[r] = true
			uniq = append(uniq, r)
		}
	}
	for len(uniq) > 0 {
		batch := uniq[:min(statusBatch, len(uniq))]
		uniq = uniq[len(batch):]
		if err := s.statuses(ctx, batch, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) statuses(ctx context.Context, refs []source.Ref, out map[source.Ref]source.Status) error {
	values := strings.TrimSuffix(strings.Repeat("(?, ?, ?),", len(refs)), ",")
	args := make([]any, 0, 3*len(refs))
	for _, r := range refs {
		args = append(args, r.Source, string(r.Kind), r.ID)
	}
	var rows []struct {
		ID                int64  `db:"id"`
		Source            string `db:"source"`
		Kind              string `db:"kind"`
		ItemID            string `db:"item_id"`
		Status            string `db:"status"`
		Error             string `db:"error"`
		TracksDone        int    `db:"tracks_done"`
		TracksTotal       int    `db:"tracks_total"`
		TracksFailed      int    `db:"tracks_failed"`
		TracksUnavailable int    `db:"tracks_unavailable"`
	}
	if err := s.db.R.SelectContext(ctx, &rows, `
		SELECT id, source, kind, item_id, status, error, tracks_done, tracks_total, tracks_failed, tracks_unavailable FROM downloads
		WHERE (source, kind, item_id) IN (VALUES `+values+`) ORDER BY id`, args...); err != nil {
		return err
	}
	var have []struct {
		Source     string `db:"source"`
		Kind       string `db:"kind"`
		ItemID     string `db:"item_id"`
		DownloadID int64  `db:"download_id"`
	}
	if err := s.db.R.SelectContext(ctx, &have, `
		SELECT source, kind, item_id, COALESCE(download_id, 0) AS download_id FROM downloaded_items
		WHERE (source, kind, item_id) IN (VALUES `+values+`)`, args...); err != nil {
		return err
	}
	active, last := map[source.Ref]source.Status{}, map[source.Ref]source.Status{}
	for _, r := range rows {
		ref := source.Ref{Source: r.Source, Kind: source.Kind(r.Kind), ID: r.ItemID}
		st := source.Status{
			State: r.Status, DownloadID: r.ID, TracksDone: r.TracksDone, TracksTotal: r.TracksTotal,
			TracksFailed: r.TracksFailed, TracksUnavailable: r.TracksUnavailable, Error: r.Error,
		}
		if !Status(r.Status).Final() {
			active[ref] = st
		}
		last[ref] = st
	}
	inLibrary := make(map[source.Ref]int64, len(have))
	for _, h := range have {
		inLibrary[source.Ref{Source: h.Source, Kind: source.Kind(h.Kind), ID: h.ItemID}] = h.DownloadID
	}
	for _, ref := range refs {
		if st, ok := active[ref]; ok {
			out[ref] = st
		} else if id, ok := inLibrary[ref]; ok {
			out[ref] = source.Status{State: "in_library", DownloadID: id}
		} else if st, ok := last[ref]; ok && (st.State == string(Failed) || st.State == string(Partial)) {
			out[ref] = st
		}
	}
	return nil
}
