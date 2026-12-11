// Package downloads is the downloads module: every request to fetch an item,
// its job, its tracks, the registry of items already downloaded, and the
// provenance file each download writes. The web, the bot and manage commands
// all queue through Service.Queue.
package downloads

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Name is the module's name.
const Name = "downloads"

// Module is the downloads module. Its Service exists from New, so main can
// wire the ports before Init; it works after Init. The module is always
// registered so migrations run and records survive toggling the feature off;
// SHELF_DOWNLOADS_ENABLED decides whether its routes and downloads run.
type Module struct {
	// KeepAlive is how often the log stream sends a comment while idle.
	// Tests make it short.
	KeepAlive time.Duration

	enabled bool
	svc     *Service
	closing <-chan struct{}
}

// New returns the module.
func New() *Module {
	return &Module{KeepAlive: web.KeepAlive, svc: &Service{Now: time.Now, PurgeWait: DefaultPurgeWait}}
}

func (*Module) Name() string { return Name }

func (*Module) Migrations() fs.FS {
	sub, _ := fs.Sub(migrationFiles, "migrations")
	return sub
}

// Init gives the service the platform.
func (m *Module) Init(d module.Deps) error {
	m.enabled = d.Cfg.DownloadsEnabled
	m.svc.init(d)
	m.closing = d.Closing
	return nil
}

// Enabled reports whether SHELF_DOWNLOADS_ENABLED is on.
func (m *Module) Enabled() bool { return m.enabled }

// Service is the module's service, for the modules that queue downloads.
func (m *Module) Service() *Service { return m.svc }

// JobTypes are the download, notify, and superseded-folder purge jobs. The
// module registers them in every mode so queued jobs settle cleanly after
// downloads are switched off.
func (m *Module) JobTypes() []jobs.Type { return m.svc.jobTypes() }

// Schedules: none.
func (*Module) Schedules() []jobs.Schedule { return nil }

// Routes serves /api/downloads when the feature is on.
func (m *Module) Routes(api *echo.Group) {
	if m.enabled {
		m.routes(api)
	}
}

// Statuses is the catalog's port: what shelf knows of each item's downloads.
func (m *Module) Statuses(ctx context.Context, refs []source.Ref) (map[source.Ref]source.Status, error) {
	return m.svc.Statuses(ctx, refs)
}

// Status is where a download is: queued, then running, then done, partial,
// failed or canceled. Skipped is set at creation and never changes.
type Status string

const (
	Queued   Status = "queued"
	Running  Status = "running"
	Done     Status = "done"
	Partial  Status = "partial"
	Failed   Status = "failed"
	Canceled Status = "canceled"
	Skipped  Status = "skipped"
)

// Final reports whether the download has ended.
func (s Status) Final() bool { return s != Queued && s != Running }

// Retryable reports whether Retry accepts a download in this status.
func (s Status) Retryable() bool { return s == Failed || s == Partial || s == Canceled }

// Origins.
const (
	OriginWeb      = "web"
	OriginTelegram = "telegram"
	OriginCLI      = "cli"
)

// OriginRef is what the bot needs to edit its status message. It never
// holds tokens.
type OriginRef struct {
	ChatID           int64  `json:"chat_id,omitempty"`
	RequestMessageID int    `json:"request_message_id,omitempty"`
	StatusMessageID  int    `json:"status_message_id,omitempty"`
	StatusIsText     bool   `json:"status_is_text,omitempty"`
	UserID           int64  `json:"user_id,omitempty"`
	Username         string `json:"username,omitempty"`
}

// Download is one request to fetch an item.
type Download struct {
	AuthorID                                                 *string
	Author                                                   string
	ID, ParentID, JobID                                      int64
	Ref                                                      source.Ref
	URL, Format                                              string
	Force                                                    bool
	Title, Artist, CoverURL                                  string
	Status                                                   Status
	Error                                                    string
	TracksTotal, TracksDone, TracksFailed, TracksUnavailable int
	Bytes                                                    int64
	Folder                                                   string
	Origin                                                   string
	OriginRef                                                OriginRef
	Notified                                                 bool
	CreatedAt, StartedAt, FinishedAt                         time.Time
}

// Track is one track of a download.
type Track struct {
	Position   int    `db:"position" json:"position"`
	Disc       int    `db:"disc" json:"disc"`
	ItemID     string `db:"item_id" json:"item_id"`
	Title      string `db:"title" json:"title"`
	Artist     string `db:"artist" json:"artist"`
	ISRC       string `db:"isrc" json:"isrc"`
	Status     string `db:"status" json:"status"` // pending, running, done, skipped, unavailable, failed
	Path       string `db:"path" json:"path"`
	Codec      string `db:"codec" json:"codec"`
	BitDepth   int    `db:"bit_depth" json:"bit_depth"`
	SampleRate int    `db:"sample_rate" json:"sample_rate"`
	Size       int64  `db:"size" json:"size"`
	Error      string `db:"error" json:"error"`
}

func (t Track) quality() source.Quality {
	return source.Quality{Codec: t.Codec, BitDepth: t.BitDepth, SampleRate: t.SampleRate}
}

// Detail is a download with its tracks and children.
type Detail struct {
	Download
	Tracks         []Track
	Children       []Download
	ProvenancePath string
}

// Filter narrows List.
type Filter struct {
	Statuses []Status
	Source   string
	Folder   string
	Before   int64
	Limit    int
}

// Event is the hub's download event.
type Event struct {
	Author            string  `json:"author"`
	AuthorID          *string `json:"author_id"`
	ID                int64   `json:"id"`
	ParentID          *int64  `json:"parent_id"`
	Status            Status  `json:"status"`
	TracksDone        int     `json:"tracks_done"`
	TracksTotal       int     `json:"tracks_total"`
	TracksFailed      int     `json:"tracks_failed"`
	TracksUnavailable int     `json:"tracks_unavailable"`
	Current           string  `json:"current"`
	Bytes             int64   `json:"bytes"`
	Error             string  `json:"error"`
}

// Topic is the hub topic of download events.
const Topic = "download"

var (
	ErrDisabled      = errors.New("downloads: downloads are not enabled in Shelf")
	ErrUnknownLink   = errors.New("downloads: link not from a known source")
	ErrRefusedLink   = errors.New("downloads: refused link")
	ErrUnknownSource = errors.New("downloads: unknown or disabled source")
	ErrNotRetryable  = errors.New("downloads: only failed, partial or canceled downloads can be retried")
	ErrUnknownFormat = errors.New("downloads: the source has no such format")
	ErrBadRequest    = errors.New("downloads: bad request")
	ErrNotFound      = errors.New("downloads: no such download")
	ErrNotActive     = errors.New("downloads: the download has already ended")
)

type row struct {
	AuthorID          *string       `db:"author_id"`
	Author            string        `db:"author"`
	ID                int64         `db:"id"`
	ParentID          sql.NullInt64 `db:"parent_id"`
	JobID             sql.NullInt64 `db:"job_id"`
	Source            string        `db:"source"`
	Kind              string        `db:"kind"`
	ItemID            string        `db:"item_id"`
	URL               string        `db:"url"`
	Format            string        `db:"format"`
	Force             bool          `db:"force"`
	Title             string        `db:"title"`
	Artist            string        `db:"artist"`
	CoverURL          string        `db:"cover_url"`
	Status            string        `db:"status"`
	Error             string        `db:"error"`
	TracksTotal       int           `db:"tracks_total"`
	TracksDone        int           `db:"tracks_done"`
	TracksFailed      int           `db:"tracks_failed"`
	TracksUnavailable int           `db:"tracks_unavailable"`
	Bytes             int64         `db:"bytes"`
	Folder            string        `db:"folder"`
	Origin            string        `db:"origin"`
	OriginRef         string        `db:"origin_ref"`
	Notified          bool          `db:"notified"`
	CreatedAt         db.Time       `db:"created_at"`
	StartedAt         db.Time       `db:"started_at"`
	FinishedAt        db.Time       `db:"finished_at"`
}

const columns = `author_id, author, id, parent_id, job_id, source, kind, item_id, url, format, force, title, artist, cover_url, status,
	error, tracks_total, tracks_done, tracks_failed, tracks_unavailable, bytes, folder, origin, origin_ref, notified, created_at,
	started_at, finished_at`

const trackColumns = `position, disc, item_id, title, artist, isrc, status, path, codec,
	COALESCE(bit_depth, 0) AS bit_depth, COALESCE(sample_rate, 0) AS sample_rate, COALESCE(size, 0) AS size, error`

func (r row) download() Download {
	d := Download{
		AuthorID: r.AuthorID, Author: r.Author, ID: r.ID, ParentID: r.ParentID.Int64, JobID: r.JobID.Int64,
		Ref: source.Ref{Source: r.Source, Kind: source.Kind(r.Kind), ID: r.ItemID}, URL: r.URL, Format: r.Format,
		Force: r.Force, Title: r.Title, Artist: r.Artist, CoverURL: r.CoverURL, Status: Status(r.Status), Error: r.Error,
		TracksTotal: r.TracksTotal, TracksDone: r.TracksDone, TracksFailed: r.TracksFailed, TracksUnavailable: r.TracksUnavailable,
		Bytes: r.Bytes, Folder: r.Folder, Origin: r.Origin, Notified: r.Notified,
		CreatedAt: r.CreatedAt.Time, StartedAt: r.StartedAt.Time, FinishedAt: r.FinishedAt.Time,
	}
	_ = json.Unmarshal([]byte(r.OriginRef), &d.OriginRef)
	return d
}

func (d Download) event(current string) Event {
	e := Event{
		Author: d.authorName(), AuthorID: d.AuthorID, ID: d.ID, Status: d.Status,
		TracksDone: d.TracksDone, TracksTotal: d.TracksTotal, TracksFailed: d.TracksFailed,
		TracksUnavailable: d.TracksUnavailable, Current: current, Bytes: d.Bytes, Error: d.Error,
	}
	if d.ParentID != 0 {
		p := d.ParentID
		e.ParentID = &p
	}
	return e
}

func createdBy(origin string, ref OriginRef) string {
	if origin == OriginTelegram && ref.UserID != 0 {
		return "telegram:" + strconv.FormatInt(ref.UserID, 10)
	}
	return origin
}

func nullable[T int | int64](v T) any {
	if v == 0 {
		return nil
	}
	return v
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func (d Download) authorName() string {
	if d.Author != "" {
		return d.Author
	}
	if d.OriginRef.UserID != 0 {
		return identity.Telegram(d.OriginRef.UserID, d.OriginRef.Username).Name
	}
	return "Unknown"
}

func (s *Service) work(id int64, folder string) {
	rel := filepath.ToSlash(filepath.Clean(folder))
	if !filepath.IsLocal(rel) && rel != "." {
		s.log.Warn("downloads: a working folder outside the music folder", "download", id, "folder", folder)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.working == nil {
		s.working = map[int64][]string{}
	}
	if !slices.Contains(s.working[id], rel) {
		s.working[id] = append(s.working[id], rel)
	}
}

func (s *Service) workDone(id int64) {
	s.mu.Lock()
	delete(s.working, id)
	s.mu.Unlock()
}

// Busy reports whether a running download writes in dir, an absolute
// folder, or in a folder above it.
func (s *Service) Busy(dir string) bool { return s.busy(0, dir, false) }

// busyOther reports whether any download other than excludeID writes in dir
// or in a folder above or below it.
func (s *Service) busyOther(excludeID int64, dir string) bool { return s.busy(excludeID, dir, true) }

func (s *Service) busy(excludeID int64, dir string, includeChildren bool) bool {
	rel, err := filepath.Rel(s.cfg.MusicDir, dir)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, folders := range s.working {
		if excludeID != 0 && id == excludeID {
			continue
		}
		for _, w := range folders {
			if w == "." || rel == w || strings.HasPrefix(rel, w+"/") || (includeChildren && strings.HasPrefix(w, rel+"/")) {
				return true
			}
		}
	}
	return false
}
