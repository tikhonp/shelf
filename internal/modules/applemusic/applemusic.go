// Package applemusic is the Apple Music source: catalog API client, amdl
// download runner, wrapper-lite status/sign-in integration, and /api/applemusic/wrapper.
package applemusic

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/applemusic/amdl"
	"github.com/tikhonp/shelf/internal/modules/applemusic/wrapper"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/source"
	"github.com/tikhonp/shelf/internal/wrapperapi"
)

const (
	ID             = "applemusic"
	Name           = "applemusic"
	SourceTopic    = "source"
	PollEvery      = 15 * time.Second
	PollBusy       = 2 * time.Second
	wrapperTimeout = 10 * time.Second
	killAfter      = 5 * time.Second

	textOff       = "Apple Music is not set up in Shelf"
	textWaiting   = "Waiting for the wrapper"
	textNoAnswer  = "The wrapper does not answer"
	textBadToken  = "The wrapper refused Shelf's token. Check SHELF_WRAPPER_TOKEN."
	textSignedOut = "The wrapper is signed out"
	textStarting  = "The wrapper is starting"
	textSigningIn = "Signing in"
	textAwaiting  = "Waiting for the code"
)

type Module struct {
	AMDL      string
	HTTP      *http.Client
	PollEvery time.Duration
	PollBusy  time.Duration

	enabled bool
	src     *Source
	log     *slog.Logger
	hub     *hub.Hub
	wrapper *wrapper.Client
	kick    chan struct{}
}

func New() *Module {
	return &Module{
		AMDL: "amdl", HTTP: &http.Client{}, PollEvery: PollEvery, PollBusy: PollBusy,
		src: &Source{off: true}, kick: make(chan struct{}, 1),
	}
}

func (*Module) Name() string               { return Name }
func (*Module) Migrations() fs.FS          { return nil }
func (m *Module) Sources() []source.Source { return []source.Source{m.src} }
func (m *Module) Source() *Source          { return m.src }

func (m *Module) Init(d module.Deps) error {
	m.enabled, m.log, m.hub = d.Cfg.DownloadsEnabled, d.Log, d.Hub
	cfg := d.Cfg.Apple
	m.src.folder = filepath.ToSlash(cfg.Dir)
	if !m.enabled || !cfg.Enabled() {
		return nil
	}
	m.wrapper = wrapper.New(cfg.WrapperControlURL, cfg.WrapperURL, cfg.WrapperToken, &http.Client{Timeout: wrapperTimeout})
	dir := filepath.Join(d.Cfg.DataDir, "amdl")
	s := m.src
	s.dir = cfg.Dir
	s.render = &amdl.Renderer{
		BasePath: cfg.AMDLConfig, Path: filepath.Join(dir, "config.yaml"),
		Settings: amdl.Settings{LiteServer: cfg.WrapperURL.String(), Folder: filepath.Join(d.Cfg.MusicDir, cfg.Dir)},
	}
	base, err := s.render.Load()
	if err != nil {
		m.log.Error("applemusic: Apple Music is off", "error", err)
		return nil
	}
	s.base.Store(&base)
	s.runner = &amdl.Runner{Bin: m.AMDL, Config: s.render.Path, WorkDir: dir, Timeout: cfg.AMDLTimeout, KillAfter: killAfter}
	s.store = &storefront{regions: m.wrapper.Regions, fallback: func() string { return s.baseNow().Storefront }, now: time.Now, ttl: storefrontTTL}
	s.catalog = newCatalog(m.HTTP, s.store.get, func() string { return s.baseNow().Language })
	s.off = false
	return nil
}

type Source struct {
	off     bool
	dir     string
	folder  string
	catalog *Catalog
	runner  *amdl.Runner
	render  *amdl.Renderer
	store   *storefront
	base    atomic.Pointer[amdl.Base]

	mu       sync.Mutex
	known    bool
	wrapper  wrapperapi.Status
	wrapErr  error
	lastSent *SourceEvent
}

func (s *Source) ID() string     { return ID }
func (s *Source) Name() string   { return "Apple Music" }
func (s *Source) Enabled() bool  { return !s.off }
func (s *Source) Folder() string { return s.folder }

func (s *Source) baseNow() amdl.Base {
	if b := s.base.Load(); b != nil {
		return *b
	}
	return amdl.Base{}
}

func (s *Source) Health(context.Context) source.Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthLocked()
}

func (s *Source) healthLocked() source.Health {
	switch {
	case !s.known:
		return source.Health{Message: textWaiting}
	case s.wrapErr != nil:
		if isAuth(s.wrapErr) {
			return source.Health{Message: textBadToken}
		}
		return source.Health{Message: textNoAnswer}
	}
	st := s.wrapper
	h := source.Health{Detail: st}
	switch st.State {
	case wrapperapi.Running:
		h.OK, h.Message = true, "Signed in, storefront "+strings.ToUpper(st.Storefront)
	case wrapperapi.SignedOut:
		h.Message = textSignedOut
	case wrapperapi.Starting:
		h.Message = textStarting
	case wrapperapi.SigningIn:
		h.Message = textSigningIn
	case wrapperapi.AwaitingCode:
		h.Message = textAwaiting
	default:
		h.Message = st.Error
	}
	return h
}

type SourceEvent struct {
	ID      string             `json:"id"`
	OK      bool               `json:"ok"`
	Message string             `json:"message"`
	Wrapper *wrapperapi.Status `json:"wrapper"`
}

func (s *Source) seen(st wrapperapi.Status, err error) *SourceEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known, s.wrapErr = true, err
	if err == nil {
		s.wrapper = st
	}
	h := s.healthLocked()
	e := &SourceEvent{ID: ID, OK: h.OK, Message: h.Message}
	if err == nil {
		w := st
		e.Wrapper = &w
	}
	if s.lastSent != nil && sameEvent(*s.lastSent, *e) {
		return nil
	}
	s.lastSent = e
	return e
}

func sameEvent(a, b SourceEvent) bool {
	if a.OK != b.OK || a.Message != b.Message || (a.Wrapper == nil) != (b.Wrapper == nil) {
		return false
	}
	if a.Wrapper == nil {
		return true
	}
	x, y := *a.Wrapper, *b.Wrapper
	return x.State == y.State && x.Storefront == y.Storefront && x.Error == y.Error && x.Since.Equal(y.Since) &&
		(x.CodeDeadline == nil) == (y.CodeDeadline == nil)
}

func (m *Module) Run(ctx context.Context) error {
	if m.wrapper == nil {
		return nil
	}
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-m.kick:
		}
		rctx, cancel := context.WithTimeout(ctx, wrapperTimeout)
		st, err := m.wrapper.State(rctx)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		m.record(st, err)
		every := m.PollEvery
		if err == nil && st.State != wrapperapi.Running && st.State != wrapperapi.SignedOut && st.State != wrapperapi.Error {
			every = m.PollBusy
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(every)
	}
}

func (m *Module) record(st wrapperapi.Status, err error) {
	if e := m.src.seen(st, err); e != nil {
		if err != nil {
			m.log.Warn("applemusic: wrapper state", "error", err)
		}
		m.hub.Publish(SourceTopic, *e)
	}
}

func (m *Module) Routes(api *echo.Group) {
	if !m.enabled {
		return
	}
	g := api.Group("/applemusic/wrapper")
	g.GET("", m.getState)
	g.POST("/login", m.postLogin)
	g.POST("/code", m.postCode)
	g.POST("/restart", m.postRestart)
	g.GET("/log", m.getLog)
}

func (m *Module) client() (*wrapper.Client, error) {
	if m.wrapper == nil {
		return nil, echo.NewHTTPError(http.StatusUnprocessableEntity, textOff)
	}
	return m.wrapper, nil
}

func (m *Module) callWrapper(c *echo.Context, status int, fn func(context.Context, *wrapper.Client) (wrapperapi.Status, error)) error {
	w, err := m.client()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), wrapperTimeout)
	defer cancel()
	st, err := fn(ctx, w)
	if err != nil {
		if errors.Is(err, wrapper.ErrUnreachable) || isAuth(err) {
			m.record(st, err)
		}
		return m.wrapperError(c.Request().Context(), err)
	}
	m.record(st, nil)
	select {
	case m.kick <- struct{}{}:
	default:
	}
	return c.JSON(status, st)
}

func isAuth(err error) bool {
	var ae *wrapper.APIError
	return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized
}

func (m *Module) wrapperError(ctx context.Context, err error) error {
	var ae *wrapper.APIError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case isAuth(err):
		m.log.Error("applemusic: the wrapper refused shelf's token")
		return echo.NewHTTPError(http.StatusBadGateway, textBadToken)
	case errors.As(err, &ae) && ae.Status < 500:
		return echo.NewHTTPError(ae.Status, ae.Message)
	case errors.Is(err, wrapper.ErrUnreachable):
		m.log.Warn("applemusic: wrapper", "error", err)
		return echo.NewHTTPError(http.StatusServiceUnavailable, textNoAnswer)
	}
	m.log.Warn("applemusic: wrapper", "error", err)
	return echo.NewHTTPError(http.StatusBadGateway, "The wrapper failed")
}

func (m *Module) getState(c *echo.Context) error {
	return m.callWrapper(c, http.StatusOK, func(ctx context.Context, w *wrapper.Client) (wrapperapi.Status, error) {
		return w.State(ctx)
	})
}

func (m *Module) postLogin(c *echo.Context) error {
	if _, err := m.client(); err != nil {
		return err
	}
	var b struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(c.Request().Body).Decode(&b); err != nil || strings.TrimSpace(b.Username) == "" || b.Password == "" {
		return echo.NewHTTPError(http.StatusBadRequest, `send {"username", "password"}`)
	}
	return m.callWrapper(c, http.StatusAccepted, func(ctx context.Context, w *wrapper.Client) (wrapperapi.Status, error) {
		return w.Login(ctx, strings.TrimSpace(b.Username), b.Password)
	})
}

func (m *Module) postCode(c *echo.Context) error {
	if _, err := m.client(); err != nil {
		return err
	}
	var b struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(c.Request().Body).Decode(&b); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, `send {"code"}`)
	}
	return m.callWrapper(c, http.StatusOK, func(ctx context.Context, w *wrapper.Client) (wrapperapi.Status, error) {
		return w.Code(ctx, strings.TrimSpace(b.Code))
	})
}

func (m *Module) postRestart(c *echo.Context) error {
	return m.callWrapper(c, http.StatusAccepted, func(ctx context.Context, w *wrapper.Client) (wrapperapi.Status, error) {
		return w.Restart(ctx)
	})
}

func (m *Module) getLog(c *echo.Context) error {
	w, err := m.client()
	if err != nil {
		return err
	}
	var after int64
	if v := c.QueryParam("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return echo.NewHTTPError(http.StatusBadRequest, "after must be a line number")
		}
		after = n
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), wrapperTimeout)
	defer cancel()
	page, err := w.Log(ctx, after)
	if err != nil {
		return m.wrapperError(c.Request().Context(), err)
	}
	if page.Lines == nil {
		page.Lines = []wrapperapi.LogLine{}
	}
	return c.JSON(http.StatusOK, page)
}

var (
	hosts = map[string]bool{
		"music.apple.com": true, "geo.music.apple.com": true, "beta.music.apple.com": true,
		"classical.music.apple.com": true, "itunes.apple.com": true,
	}
	numericID         = regexp.MustCompile(`^(?:id)?([0-9]+)$`)
	playlistID        = regexp.MustCompile(`^pl\.[A-Za-z0-9_-]+$`)
	storefrontPattern = regexp.MustCompile(`^[a-zA-Z]{2}$`)
)

func link(raw string) (kind, id string, q url.Values, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !hosts[strings.ToLower(u.Hostname())] {
		return "", "", nil, false
	}
	var segs []string
	for s := range strings.SplitSeq(u.Path, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) > 0 && storefrontPattern.MatchString(segs[0]) {
		segs = segs[1:]
	}
	if len(segs) < 2 || len(segs) > 3 {
		return "", "", nil, false
	}
	return segs[0], segs[len(segs)-1], u.Query(), true
}

func (s *Source) ParseLink(raw string) (source.Ref, bool) {
	kind, id, q, ok := link(raw)
	if !ok {
		return source.Ref{}, false
	}
	num := ""
	if m := numericID.FindStringSubmatch(id); m != nil {
		num = m[1]
	}
	switch kind {
	case "album":
		if num == "" {
			return source.Ref{}, false
		}
		if m := numericID.FindStringSubmatch(q.Get("i")); m != nil {
			return s.ref(source.KindTrack, m[1]), true
		}
		return s.ref(source.KindAlbum, num), true
	case "song":
		if num != "" {
			return s.ref(source.KindTrack, num), true
		}
	case "artist":
		if num != "" {
			return s.ref(source.KindArtist, num), true
		}
	case "playlist":
		if playlistID.MatchString(id) {
			return s.ref(source.KindPlaylist, id), true
		}
	}
	return source.Ref{}, false
}

func (s *Source) RefuseLink(raw string) bool {
	kind, _, _, ok := link(raw)
	return ok && (kind == "music-video" || kind == "station")
}

func downloadLink(sf string, ref source.Ref) string {
	seg := map[source.Kind]string{source.KindAlbum: "album", source.KindTrack: "song", source.KindPlaylist: "playlist"}[ref.Kind]
	return webBase + "/" + url.PathEscape(sf) + "/" + seg + "/" + url.PathEscape(ref.ID)
}
