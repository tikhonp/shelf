// Package library is the tag editor's module. It keeps an index of the
// music folder, read the way Navidrome reads it, with the albums it forms and
// the checks they fail, serves it under /api/library, and saves edits through
// jobs on the tags queue. The reading and writing of tags is in tagio.
package library

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library/acoustid"
	"github.com/tikhonp/shelf/internal/modules/library/lrclib"
	"github.com/tikhonp/shelf/internal/modules/library/musicbrainz"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/obs"
	"github.com/tikhonp/shelf/internal/source"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Name is the module's name.
const Name = "library"

// Module is the library module.
type Module struct {
	// coverInputMu bounds allocations while decoding externally supplied artwork.
	coverInputMu sync.Mutex

	Every       time.Duration
	FFmpeg      string
	MB          *musicbrainz.Client
	Lyrics      *lrclib.Client
	HTTP        *http.Client
	Prints      *acoustid.Client
	DeleteWait  time.Duration
	afterSlice  func()
	afterBegin  func(context.Context)
	cleanupOnce sync.Once

	historyReader libraryport.HistoryReader
	root          string
	uploadDir     string
	playlists     playlistStore
	uploads       *uploadManager
	log           *slog.Logger
	store         store
	ix            *index
	jobs          *jobs.System
	hub           *hub.Hub
	covers        coverStore
	thumbs        *thumbCache
	embCache      *byteLRU
	judgeMu       sync.Mutex
	judgeRes      map[string]string
	judgeFileRes  map[string]judgeFileVerdict
	transcodes    *transcodeCache
	sources       *source.Registry
	lookups       lookups
	userAgent     string
	kick          chan struct{}
	mb            mbProbe

	mu            sync.Mutex
	config        ConfigReader
	recs          RecordsReader
	busy          func(dir string) bool
	scan          func(ctx context.Context) error
	nav           *Navidrome
	forget        func(ctx context.Context, folder string) (int64, error)
	checkedCovers map[string]time.Time
}

// New returns the module.
func New() *Module {
	return &Module{Every: IndexEvery, DeleteWait: DeleteWait, FFmpeg: "ffmpeg", kick: make(chan struct{}, 1)}
}

func (*Module) Name() string { return Name }

func (*Module) Migrations() fs.FS {
	sub, _ := fs.Sub(migrationFiles, "migrations")
	return sub
}

func (m *Module) withLock(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn()
}

func (m *Module) SetHistoryReader(r libraryport.HistoryReader) { m.historyReader = r }
func (m *Module) SetConfig(c ConfigReader)                     { m.withLock(func() { m.config = c }) }
func (m *Module) SetRecords(r RecordsReader)                   { m.withLock(func() { m.recs = r }) }
func (m *Module) SetBusy(busy func(dir string) bool)           { m.withLock(func() { m.busy = busy }) }
func (m *Module) SetScanner(scan func(context.Context) error)  { m.withLock(func() { m.scan = scan }) }
func (m *Module) SetNavidrome(n Navidrome)                     { m.withLock(func() { m.nav = &n }) }
func (m *Module) SetForget(f func(context.Context, string) (int64, error)) {
	m.withLock(func() { m.forget = f })
}

func (m *Module) scanner() func(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scan
}

func (m *Module) navidrome() *Navidrome {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nav
}

func (m *Module) currentRules() *tagio.Rules {
	if m.ix != nil {
		if r := m.ix.current(); r != nil {
			return r
		}
	}
	return tagio.DefaultRules()
}

// Init keeps the music folder's path and the database. The walk reads the
// whole library, so it waits for Run, which only serve calls.
func (m *Module) Init(d module.Deps) error {
	m.root, m.log, m.jobs, m.hub = d.Cfg.MusicDir, d.Log, d.Jobs, d.Hub
	m.playlists.root, m.playlists.folder = m.root, d.Cfg.PlaylistDir
	m.uploadDir = cmp.Or(d.Cfg.UploadDir, "uploads")
	m.uploads = newUploadManager(m.root)
	m.store = store{db: d.DB, historyReader: m.historyReader, countsCache: &countsCache{}}
	m.covers = coverStore{dir: filepath.Join(d.Cfg.DataDir, "library", "covers")}
	m.thumbs = newThumbCache(filepath.Join(d.Cfg.DataDir, "library", "thumbs"))
	m.embCache = newByteLRU(16 << 20)
	m.judgeRes = map[string]string{}
	m.transcodes = newTranscodeCache(filepath.Join(d.Cfg.DataDir, "library", "transcodes"))
	m.sources = d.Sources
	m.userAgent = userAgent(d.Cfg.PublicURL)
	cache := lookups{db: d.DB, now: time.Now}
	m.MB = musicbrainz.New(m.userAgent, cache)
	m.Lyrics = lrclib.New(m.userAgent, cache)
	m.HTTP = &http.Client{}
	if d.Cfg.AcoustIDKey != "" {
		m.Prints = acoustid.New(d.Cfg.AcoustIDKey.Reveal(), m.userAgent)
	}
	m.lookups = cache
	m.mu.Lock()
	config, recs := m.config, m.recs
	m.mu.Unlock()
	m.ix = &index{root: m.root, uploadDir: m.uploadDir, uid: os.Getuid(), store: m.store, config: config, recs: recs, sources: d.Sources, log: d.Log,
		state: Status{UploadDir: m.uploadDir, CoverNames: nonNil(tagio.DefaultRules().CoverNames())},
		publish: func(s Status) {
			if d.Hub != nil {
				d.Hub.Publish(Topic, s)
			}
		}}
	return nil
}

func userAgent(public *url.URL) string {
	contact := "https://github.com/tikhonp/shelf"
	if public != nil {
		contact = public.String()
	}
	return "MusicShelf/" + obs.AppVersion + " ( " + contact + " )"
}

func (m *Module) Routes(api *echo.Group) { m.routes(api) }

func (m *Module) RequestScan(context.Context) error {
	m.Kick()
	return nil
}

func (m *Module) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// startupCleanup sweeps leftover tag temp files and settles hard-stopped
// writes once per process start so resumed jobs cannot race with startup cleanup.
func (m *Module) startupCleanup(ctx context.Context) {
	m.cleanupOnce.Do(func() {
		bg := context.WithoutCancel(ctx)
		removed, err := tagio.Sweep(m.root, os.Getuid())
		for _, p := range removed {
			m.log.Info("removed a temp file", "path", p)
		}
		if err != nil {
			m.log.Warn("temp sweep", "error", err)
		}
		if n, err := sweepUploadStaging(m.root, m.uploadDir, os.Getuid()); err != nil {
			m.log.Warn("upload staging sweep", "error", err)
		} else if n > 0 {
			m.log.Info("removed leftover upload staging folders", "count", n)
		}
		if err := m.reconcileAll(bg); err != nil {
			m.log.Error("library: settle interrupted changes", "error", err)
		}
	})
}

// Run sweeps leftover temp files, settles interrupted changes, probes top
// folders, then walks the music folder at start, every m.Every, and on Kick.
func (m *Module) Run(ctx context.Context) error {
	defer m.uploads.closeAll()
	sweep := func(name string, fn func() (int, error)) {
		if n, err := fn(); err != nil {
			m.log.Warn(name+" temp sweep", "error", err)
		} else if n > 0 {
			m.log.Info("removed leftover "+name+" temp files", "count", n)
		}
	}
	sweep("transcode", m.transcodes.sweepTmp)
	sweep("thumbnail", m.thumbs.sweepTmp)
	m.startupCleanup(ctx)
	if err := m.ix.load(ctx); err != nil {
		return err
	}
	m.ix.probe()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-m.kick:
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		}
		if err := m.ix.walk(ctx); err != nil && ctx.Err() == nil {
			m.log.Warn("library: index", "error", err)
		}
		t.Reset(m.Every)
	}
}

// MusicBrainzJSON is the answer of GET /api/library/musicbrainz.
type MusicBrainzJSON struct {
	OK        bool      `json:"ok"`
	Message   string    `json:"message"`
	LatencyMS int64     `json:"latency_ms"`
	CheckedAt time.Time `json:"checked_at"`
}

const (
	textMBDown    = "MusicBrainz is not answering"
	textMBBusy    = "MusicBrainz is busy"
	textMBFailing = "MusicBrainz answers with errors"

	mbFresh       = 30 * time.Second
	mbFailedFresh = 10 * time.Second
	mbTimeout     = 10 * time.Second
)

// mbProbe keeps the last probe so concurrent callers share one MusicBrainz ping.
type mbProbe struct {
	mu      sync.Mutex
	last    MusicBrainzJSON
	timeout time.Duration
}

func (m *Module) getMusicBrainz(c *echo.Context) error {
	return c.JSON(http.StatusOK, m.pingMB(c.Request().Context()))
}

func (m *Module) pingMB(ctx context.Context) MusicBrainzJSON {
	p := &m.mb
	p.mu.Lock()
	defer p.mu.Unlock()
	fresh := mbFresh
	if !p.last.OK {
		fresh = mbFailedFresh
	}
	if !p.last.CheckedAt.IsZero() && time.Since(p.last.CheckedAt) < fresh {
		return p.last
	}
	timeout := mbTimeout
	if p.timeout > 0 {
		timeout = p.timeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	took, err := m.MB.Ping(ctx)
	out := MusicBrainzJSON{OK: err == nil, LatencyMS: took.Milliseconds(), CheckedAt: time.Now().UTC()}
	if err != nil {
		m.log.Warn("musicbrainz: ping", "error", err)
		out.Message = textMBDown
		var code *musicbrainz.StatusError
		switch {
		case errors.Is(err, musicbrainz.ErrBusy):
			out.Message = textMBBusy
		case errors.As(err, &code):
			out.Message = textMBFailing
		}
	}
	p.last = out
	return out
}
