package downloads

import (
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

// Notifier gives a download's Telegram status message its final text. The
// notify step calls it once, when the download came from Telegram.
type Notifier interface {
	Notify(ctx context.Context, d Download) error
}

// Scanner asks the library to scan soon after downloads end. The library
// waits for a burst of downloads to finish.
type Scanner interface {
	RequestScan(ctx context.Context) error
}

// QueueRequest asks for a download, by ref or by link.
type QueueRequest struct {
	Ref       source.Ref // or URL
	URL       string
	Format    string // empty: the source's default
	Force     bool
	Origin    string // "web", "telegram", "cli"
	OriginRef OriginRef
}

// Service holds downloads.
type Service struct {
	// Now is the clock; tests replace it.
	Now func() time.Time

	enabled bool
	cfg     *config.Config
	db      *db.DB
	jobs    *jobs.System
	hub     *hub.Hub
	sources *source.Registry
	log     *slog.Logger
	// lookupWait is defaultLookupWait; tests shorten it.
	lookupWait time.Duration

	mu       sync.Mutex
	notifier Notifier
	scanner  Scanner
	// working maps a running download to the folders its source writes in.
	working map[int64][]string
}

func (s *Service) init(d module.Deps) {
	s.enabled = d.Cfg.DownloadsEnabled
	s.cfg, s.db, s.jobs, s.hub, s.sources, s.log = d.Cfg, d.DB, d.Jobs, d.Hub, d.Sources, d.Log
	s.lookupWait = defaultLookupWait
}

func (s *Service) now() db.Time { return db.At(s.Now()) }

// SetNotifier wires the bot. Until then the notify step does nothing.
func (s *Service) SetNotifier(n Notifier) {
	s.mu.Lock()
	s.notifier = n
	s.mu.Unlock()
}

// SetScanner wires the library. Until then finished downloads start no scan.
func (s *Service) SetScanner(sc Scanner) {
	s.mu.Lock()
	s.scanner = sc
	s.mu.Unlock()
}

func (s *Service) ports() (Notifier, Scanner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notifier, s.scanner
}

// target finds the item and the source a request names, and checks that the
// source is switched on and can download.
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

// format picks the requested format, or the source's default.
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

// defaultLookupWait bounds the lookup behind a skipped download, which the
// person who queued it is waiting on. Qobuz can hold a call for a minute.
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
	nd := newDownload{author: a, ref: ref, url: r.URL, format: f, force: r.Force, origin: r.Origin, originRef: r.OriginRef,
		createdBy: identity.Job(ctx, createdBy(r.Origin, r.OriginRef))}
	var id int64
	err = s.db.Write(ctx, func(tx *sqlx.Tx) (err error) {
		id, err = s.create(ctx, tx, nd)
		return err
	})
	if err != nil {
		return Download{}, err
	}
	s.jobs.Kick()
	d, err := s.load(ctx, id)
	if err != nil {
		return d, err
	}
	d = s.fillSkipped(ctx, d, dl)
	s.publish(d, "")
	return d, nil
}

// fillSkipped asks the source for what a skipped download doesn't know, such
// as the cover of an imported album. It runs after the transaction because it
// reaches the network. The download stays skipped without it, so a failure
// is only logged.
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
	title, artist, cover := first(d.Title, item.Title), first(d.Artist, item.Artist), first(d.CoverURL, item.CoverURL)
	err = s.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE downloads SET title = ?, artist = ?, cover_url = ? WHERE id = ?`,
			title, artist, cover, d.ID)
		return err
	})
	if err != nil {
		s.log.Error("downloads: store a skipped item", "download", d.ID, "error", err)
		return d
	}
	d.Title, d.Artist, d.CoverURL = title, artist, cover
	return d
}

type newDownload struct {
	author    identity.Author
	ref       source.Ref
	url       string
	format    string
	force     bool
	origin    string
	originRef OriginRef
	parentID  int64
	createdBy string
	// title, artist and cover, when the caller knows them already
	title, artist, cover string
}

// create inserts a download, and its job unless the item is already in the
// library. It runs inside the caller's write transaction.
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
	now := s.now()
	var parent any
	if nd.parentID != 0 {
		parent = nd.parentID
	}

	if !nd.force && !nd.ref.Kind.Collection() {
		var have struct {
			Path   string `db:"path"`
			Title  string `db:"title"`
			Artist string `db:"artist"`
		}
		err := tx.GetContext(ctx, &have, `SELECT path, title, artist FROM downloaded_items WHERE source = ? AND kind = ? AND item_id = ?`,
			nd.ref.Source, nd.ref.Kind, nd.ref.ID)
		if err == nil {
			// The last download of the item knows its title and cover.
			var last struct {
				Title    string `db:"title"`
				Artist   string `db:"artist"`
				CoverURL string `db:"cover_url"`
			}
			_ = tx.GetContext(ctx, &last, `
				SELECT title, artist, cover_url FROM downloads
				WHERE source = ? AND kind = ? AND item_id = ? AND title != '' ORDER BY id DESC LIMIT 1`,
				nd.ref.Source, nd.ref.Kind, nd.ref.ID)
			last.Title, last.Artist = first(last.Title, have.Title), first(last.Artist, have.Artist)
			last.Title, last.Artist, last.CoverURL = first(nd.title, last.Title), first(nd.artist, last.Artist), first(nd.cover, last.CoverURL)
			res, err := tx.ExecContext(ctx, `
				INSERT INTO downloads (parent_id, source, kind, item_id, url, format, force, title, artist, cover_url,
					status, folder, origin, origin_ref, created_at, finished_at, author_id, author)
				VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, 'skipped', ?, ?, ?, ?, ?, ?, ?)`,
				parent, nd.ref.Source, nd.ref.Kind, nd.ref.ID, nd.url, nd.format, last.Title, last.Artist, last.CoverURL,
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

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// enqueue starts a job for download id on its source's queue.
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

// queueFor is the queue named after the source, so each source runs one
// download at a time and two sources run side by side. A source without
// its own queue, such as the fake one, uses system.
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
	err := sqlx.GetContext(ctx, q, &r, `SELECT `+columns+` FROM downloads WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Download{}, ErrNotFound
	}
	if err != nil {
		return Download{}, err
	}
	return r.download(), nil
}

func (s *Service) tracks(ctx context.Context, q sqlx.QueryerContext, id int64) ([]Track, error) {
	var rows []trackRow
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT `+trackColumns+` FROM download_tracks WHERE download_id = ? ORDER BY position`, id); err != nil {
		return nil, err
	}
	out := make([]Track, len(rows))
	for i, r := range rows {
		out[i] = Track(r)
	}
	return out, nil
}

func (s *Service) children(ctx context.Context, id int64) ([]Download, error) {
	var rows []row
	if err := s.db.R.SelectContext(ctx, &rows, `SELECT `+columns+` FROM downloads WHERE parent_id = ? ORDER BY id`, id); err != nil {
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
// download of that folder. An artist's or label's albums are in its Detail.
func (s *Service) List(ctx context.Context, f Filter) ([]Download, error) {
	var where []string
	var args []any
	if f.Folder != "" {
		where = append(where, "folder = ?")
		args = append(args, f.Folder)
	} else {
		where = append(where, "parent_id IS NULL")
	}
	if len(f.Statuses) > 0 {
		in := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			in[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "status IN ("+strings.Join(in, ",")+")")
	}
	if f.Source != "" {
		where = append(where, "source = ?")
		args = append(args, f.Source)
	}
	if f.Before > 0 {
		where = append(where, "id < ?")
		args = append(args, f.Before)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	var rows []row
	q := `SELECT ` + columns + ` FROM downloads WHERE ` + strings.Join(where, " AND ") + ` ORDER BY id DESC LIMIT ?`
	if err := s.db.R.SelectContext(ctx, &rows, q, append(args, limit)...); err != nil {
		return nil, err
	}
	out := make([]Download, len(rows))
	for i, r := range rows {
		out[i] = r.download()
	}
	return out, nil
}

// Cancel stops a queued or running download. A queued one ends at once; a
// running one ends when its step sees its context end. An artist or label
// cancels its albums.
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
		// The parent's own job has often ended already; its albums carry on.
		if err := s.jobs.Cancel(ctx, t.JobID, by); err != nil && !errors.Is(err, jobs.ErrNotActive) {
			return err
		}
	}
	return nil
}

// Retry queues a failed, partial or canceled download again, with a new job.
// The old job and its log stay. An artist or label retries its albums that
// did not end done.
func (s *Service) Retry(ctx context.Context, id int64, by string) (Download, error) {
	if !s.enabled {
		return Download{}, ErrDisabled
	}
	var touched []int64
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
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
		var kids []row
		if d.Ref.Kind.Collection() {
			if err := tx.SelectContext(ctx, &kids, `SELECT `+columns+` FROM downloads WHERE parent_id = ? ORDER BY id`, id); err != nil {
				return err
			}
		}
		if len(kids) == 0 {
			touched = append(touched, id)
			return s.requeue(ctx, tx, d, by)
		}
		for _, k := range kids {
			kd := k.download()
			if !kd.Status.Retryable() {
				continue
			}
			touched = append(touched, kd.ID)
			if err := s.requeue(ctx, tx, kd, by); err != nil {
				return err
			}
		}
		touched = append(touched, id)
		_, err = tx.ExecContext(ctx, `
			UPDATE downloads SET status = 'running', error = '', finished_at = NULL, notified = 0 WHERE id = ?`, id)
		if err != nil {
			return err
		}
		_, err = s.refreshParent(ctx, tx, id, false)
		return err
	})
	if err != nil {
		return Download{}, err
	}
	s.jobs.Kick()
	for _, t := range touched {
		if d, err := s.load(ctx, t); err == nil {
			s.publish(d, "")
		}
	}
	return s.load(ctx, id)
}

// requeue resets d to queued with a fresh job. The tracks stay until resolve
// plans them again.
func (s *Service) requeue(ctx context.Context, tx *sqlx.Tx, d Download, by string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE downloads SET status = 'queued', error = '', tracks_done = 0, tracks_failed = 0, tracks_unavailable = 0, bytes = 0,
			started_at = NULL, finished_at = NULL, notified = 0
		WHERE id = ?`, d.ID)
	if err != nil {
		return err
	}
	return s.enqueue(ctx, tx, d.ID, d.Ref, by)
}

func (s *Service) publish(d Download, current string) {
	s.hub.Publish(Topic, d.event(current))
}

// Ahead counts the downloads of the same source that run or wait before
// this queued one: the "2 ahead" of the bot's status message. An artist or
// label waits on its albums, so only albums, playlists and tracks count.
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

// DownloadedAt says when ref went into downloaded_items: what a skipped
// download's message shows. ErrNotFound when it is not there.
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
