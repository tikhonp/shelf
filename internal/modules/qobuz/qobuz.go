// Package qobuz is the Qobuz source, an adapter over qobuz-dl-go.
package qobuz

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	qobuzdl "github.com/tikhonp/qobuz-dl-go"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	ID          = "qobuz"
	Name        = "qobuz"
	SourceTopic = "source"
	RetryEvery  = 5 * time.Minute
	StartWait   = 15 * time.Second
	minQuery    = 3
	searchLimit = 20

	textOff      = "not set up"
	textStarting = "starting"
	textExpired  = "token expired"
	textNoAnswer = "no answer, trying again every 5 minutes"
	textProxy    = ", through the proxy"
)

type phase int

const (
	phaseStarting phase = iota
	phaseUp
	phaseDown
	phaseExpired
)

type Detail struct {
	Label string `json:"label"`
	Proxy bool   `json:"proxy"`
}

type SourceEvent struct {
	ID      string `json:"id"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type Module struct {
	RetryEvery time.Duration
	StartWait  time.Duration
	Options    func(*qobuzdl.Options)

	src *Source
	log *slog.Logger
}

func New(history History) *Module {
	return &Module{
		RetryEvery: RetryEvery, StartWait: StartWait,
		src: &Source{off: true, history: history, started: make(chan struct{}), dls: map[variant]*qobuzdl.DL{}},
	}
}

func (*Module) Name() string               { return Name }
func (*Module) Migrations() fs.FS          { return nil }
func (m *Module) Sources() []source.Source { return []source.Source{m.src} }
func (m *Module) Source() *Source          { return m.src }

func (m *Module) Init(d module.Deps) error {
	m.log = d.Log
	s := m.src
	s.log, s.hub, s.quality = d.Log, d.Hub, d.Cfg.Qobuz.Quality
	s.folder = filepath.ToSlash(d.Cfg.Qobuz.Dir)
	if !d.Cfg.DownloadsEnabled || !d.Cfg.Qobuz.Enabled() {
		return nil
	}
	root, err := filepath.Abs(d.Cfg.MusicDir)
	if err != nil {
		return fmt.Errorf("qobuz: music folder: %w", err)
	}
	s.cfg, s.root, s.dir = d.Cfg.Qobuz, root, filepath.Join(root, d.Cfg.Qobuz.Dir)
	s.http, s.tweak, s.startWait = httpClient(d.Cfg), m.Options, m.StartWait
	s.off = false
	return nil
}

func httpClient(cfg *config.Config) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	if cfg.Qobuz.UseProxy && cfg.Proxy != nil {
		t.Proxy = http.ProxyURL(cfg.Proxy)
	}
	return &http.Client{Transport: t}
}

func (m *Module) Run(ctx context.Context) error {
	s := m.src
	if s.off {
		return nil
	}
	for {
		err := s.start(ctx)
		if ctx.Err() != nil {
			return nil
		}
		s.startEnded(err)
		if err == nil {
			return nil
		}
		if isExpired(err) {
			m.log.Error("qobuz: the token expired. Replace SHELF_QOBUZ_TOKEN and restart shelf.")
			return nil
		}
		m.log.Warn("qobuz: start failed", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(m.RetryEvery):
		}
	}
}

type variant struct {
	quality int
	noDB    bool
}

type Source struct {
	off       bool
	cfg       config.Qobuz
	quality   int
	root, dir string
	folder    string
	http      *http.Client
	history   History
	tweak     func(*qobuzdl.Options)
	log       *slog.Logger
	hub       *hub.Hub
	startWait time.Duration

	started chan struct{}
	once    sync.Once

	mu       sync.Mutex
	phase    phase
	api      *qobuzdl.Client
	lastSent *SourceEvent

	dlMu sync.Mutex
	dls  map[variant]*qobuzdl.DL
}

func (s *Source) ID() string     { return ID }
func (s *Source) Name() string   { return "Qobuz" }
func (s *Source) Enabled() bool  { return !s.off }
func (s *Source) Folder() string { return s.folder }

func (s *Source) options(v variant) qobuzdl.Options {
	o := qobuzdl.DefaultOptions()
	// Even a forced download may only fill in missing tracks.
	o.PreserveExistingFiles = true
	o.Directory, o.Quality, o.QualityFallback = s.dir, v.quality, s.cfg.Fallback
	o.Settings.MaxWorkers, o.Settings.Delay, o.Settings.UserAuthToken = s.cfg.Workers, s.cfg.Delay, s.cfg.Token.Reveal()
	o.HTTPClient, o.Logger = s.http, s.log
	if !v.noDB && s.history != nil {
		o.DownloadsDB = downloadsDB{history: s.history, root: s.root}
	}
	if s.tweak != nil {
		s.tweak(&o)
	}
	return o
}

func (s *Source) start(ctx context.Context) error {
	v := variant{quality: s.quality}
	d, err := qobuzdl.New(s.options(v))
	if err != nil {
		return err
	}
	if err := d.GetTokens(ctx); err != nil {
		return err
	}
	if err := d.InitializeClient(ctx, "", "", d.AppID(), d.Secrets()); err != nil {
		return err
	}
	s.dlMu.Lock()
	s.dls[v] = d
	s.dlMu.Unlock()
	s.mu.Lock()
	s.api = d.Client()
	s.mu.Unlock()
	return nil
}

func (s *Source) ready(ctx context.Context) error {
	if s.off {
		return &source.Unavailable{Reason: textOff}
	}
	if source.WaitsForStart(ctx) {
		select {
		case <-s.started:
		case <-ctx.Done():
			return ctx.Err()
		}
	} else {
		wait := time.NewTimer(s.startWait)
		defer wait.Stop()
		select {
		case <-s.started:
		case <-wait.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != phaseUp {
		return &source.Unavailable{Reason: s.healthLocked().Message}
	}
	return nil
}

func (s *Source) client(ctx context.Context) (*qobuzdl.Client, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.api, nil
}

func (s *Source) downloader(ctx context.Context, quality int, force bool) (*qobuzdl.DL, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	v := variant{quality: quality, noDB: force}
	s.dlMu.Lock()
	defer s.dlMu.Unlock()
	if d, ok := s.dls[v]; ok {
		return d, nil
	}
	s.mu.Lock()
	api := s.api
	s.mu.Unlock()
	o := s.options(v)
	o.Client = api
	d, err := qobuzdl.New(o)
	if err != nil {
		return nil, err
	}
	s.dls[v] = d
	return d, nil
}

func (s *Source) Health(context.Context) source.Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthLocked()
}

func (s *Source) healthLocked() source.Health {
	if s.off {
		return source.Health{Message: textOff}
	}
	switch s.phase {
	case phaseUp:
		label := s.api.Label()
		msg := label
		if s.cfg.UseProxy {
			msg += textProxy
		}
		return source.Health{OK: true, Message: msg, Detail: Detail{Label: label, Proxy: s.cfg.UseProxy}}
	case phaseDown:
		return source.Health{Message: textNoAnswer}
	case phaseExpired:
		return source.Health{Message: textExpired}
	}
	return source.Health{Message: textStarting}
}

func (s *Source) startEnded(err error) {
	switch {
	case err == nil:
		s.set(phaseUp)
	case isExpired(err):
		s.set(phaseExpired)
	default:
		s.set(phaseDown)
	}
	s.once.Do(func() { close(s.started) })
}

func (s *Source) set(p phase) bool {
	s.mu.Lock()
	s.phase = p
	h := s.healthLocked()
	e := SourceEvent{ID: ID, OK: h.OK, Message: h.Message}
	if s.lastSent != nil && *s.lastSent == e {
		s.mu.Unlock()
		return false
	}
	s.lastSent = &e
	s.mu.Unlock()
	s.hub.Publish(SourceTopic, e)
	return true
}

func isExpired(err error) bool {
	var ae *qobuzdl.APIError
	return errors.Is(err, qobuzdl.ErrAuthentication) || (errors.As(err, &ae) && ae.Status == http.StatusUnauthorized)
}

func (s *Source) failed(err error) error {
	var ae *qobuzdl.APIError
	switch {
	case err == nil:
		return nil
	case isExpired(err):
		if s.set(phaseExpired) {
			s.log.Error("qobuz: the token expired. Replace SHELF_QOBUZ_TOKEN and restart shelf.")
		}
		return &source.Unavailable{Reason: textExpired}
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
		return source.ErrNotFound
	}
	return err
}

var (
	hosts   = map[string]bool{"qobuz.com": true, "www.qobuz.com": true, "play.qobuz.com": true, "open.qobuz.com": true}
	locale  = regexp.MustCompile(`^[a-z]{2}-[a-z]{2}$`)
	numeric = regexp.MustCompile(`^[0-9]+$`)
)

func (s *Source) ParseLink(raw string) (source.Ref, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !hosts[strings.ToLower(u.Hostname())] {
		return source.Ref{}, false
	}
	segs := segments(u.Path)
	if len(segs) < 2 {
		return source.Ref{}, false
	}
	last := segs[len(segs)-1]
	short := len(segs) <= 3 && numeric.MatchString(last)
	switch {
	case segs[0] == "interpreter" && short:
		return ref(source.KindArtist, last), true
	case segs[0] == "playlists" && short:
		return ref(source.KindPlaylist, last), true
	case len(segs) == 4 && segs[0] == "label" && segs[2] == "download-streaming-albums" && numeric.MatchString(last):
		return ref(source.KindLabel, last), true
	}
	kind, id, err := qobuzdl.GetURLInfo(raw)
	if err != nil || id != last {
		return source.Ref{}, false
	}
	return ref(source.Kind(kind), id), true
}

func segments(path string) []string {
	var segs []string
	for s := range strings.SplitSeq(path, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) > 0 && locale.MatchString(segs[0]) {
		segs = segs[1:]
	}
	return segs
}

func ref(kind source.Kind, id string) source.Ref { return source.Ref{Source: ID, Kind: kind, ID: id} }
func playLink(kind source.Kind, id string) string {
	return "https://play.qobuz.com/" + string(kind) + "/" + id
}

func (s *Source) SearchKinds() []source.Kind {
	return []source.Kind{source.KindAlbum, source.KindTrack, source.KindArtist, source.KindPlaylist}
}

func (s *Source) Search(ctx context.Context, q source.Query) (source.Page, error) {
	switch q.Kind {
	case source.KindAlbum, source.KindTrack, source.KindArtist, source.KindPlaylist:
	default:
		return source.Page{}, fmt.Errorf("qobuz: can't search for %q", q.Kind)
	}
	q.Text = strings.TrimSpace(q.Text)
	if utf8.RuneCountInString(q.Text) < minQuery {
		return source.Page{Items: []source.Item{}, Limit: q.Limit, Offset: q.Offset}, nil
	}
	if q.Limit <= 0 {
		q.Limit = searchLimit
	}
	c, err := s.client(ctx)
	if err != nil {
		return source.Page{}, err
	}
	switch q.Kind {
	case source.KindAlbum:
		return search(ctx, s, q, c.SearchAlbums, albumItem)
	case source.KindTrack:
		return search(ctx, s, q, c.SearchTracks, trackItem)
	case source.KindArtist:
		return search(ctx, s, q, c.SearchArtists, artistItem)
	}
	return search(ctx, s, q, c.SearchPlaylists, playlistItem)
}

func search[T any](ctx context.Context, s *Source, q source.Query, find func(context.Context, string, int, int) (*qobuzdl.SearchPage[T], error), item func(*T) source.Item) (source.Page, error) {
	p, err := find(ctx, q.Text, q.Limit, q.Offset)
	if err != nil {
		return source.Page{}, s.failed(err)
	}
	page := source.Page{Items: make([]source.Item, len(p.Items)), Total: p.Total, Limit: q.Limit, Offset: q.Offset}
	for i := range p.Items {
		page.Items[i] = item(&p.Items[i])
	}
	return page, nil
}

func hz(khz float64) int { return int(math.Round(khz * 1000)) }

func quality(hires bool, bits int, khz float64) source.Quality {
	if !hires || bits <= 16 || khz <= 0 {
		return source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100, Badge: "CD 16/44.1"}
	}
	rate := hz(khz)
	return source.Quality{
		Codec: "flac", BitDepth: bits, SampleRate: rate, HiRes: true,
		Badge: "Hi-Res " + strconv.Itoa(bits) + "/" + source.KHz(rate),
	}
}

func year(date string) int {
	if len(date) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(date[:4])
	return y
}

func cover(i qobuzdl.Image) string { return cmp.Or(i.Large, i.Small, i.Thumbnail) }

func albumItem(a *qobuzdl.Album) source.Item {
	return source.Item{
		Ref: ref(source.KindAlbum, a.ID), Title: a.Title, Version: a.Version, Artist: a.Artist.Name,
		Year: year(a.ReleaseDateOriginal), ReleaseDate: a.ReleaseDateOriginal, Label: a.Label.Name, UPC: a.UPC,
		Genre: a.Genre, Explicit: a.ParentalWarning, TrackCount: a.TracksCount, Duration: a.Duration,
		CoverURL: cover(a.Image), URL: cmp.Or(a.URL, playLink(source.KindAlbum, a.ID)),
		Quality: quality(a.HiresStreamable, a.MaximumBitDepth, a.MaximumSamplingRate),
	}
}

func trackItem(t *qobuzdl.Track) source.Item {
	it := source.Item{
		Ref: ref(source.KindTrack, t.ID), Title: t.Title, Version: t.Version, Artist: t.Performer.Name,
		Year: year(t.ReleaseDateOriginal), ReleaseDate: t.ReleaseDateOriginal, ISRC: t.ISRC,
		Explicit: t.ParentalWarning, TrackCount: 1, Duration: t.Duration, URL: playLink(source.KindTrack, t.ID),
		Quality: quality(t.HiresStreamable, t.MaximumBitDepth, t.MaximumSamplingRate),
	}
	if a := t.Album; a != nil {
		it.Album, it.Label, it.Genre, it.CoverURL = a.Title, a.Label.Name, a.Genre, cover(a.Image)
		it.Artist = cmp.Or(it.Artist, a.Artist.Name)
		it.ReleaseDate = cmp.Or(it.ReleaseDate, a.ReleaseDateOriginal)
		it.Year = year(it.ReleaseDate)
	}
	return it
}

func artistItem(a *qobuzdl.Artist) source.Item {
	return source.Item{
		Ref: ref(source.KindArtist, a.ID), Title: a.Name, Artist: a.Name,
		CoverURL: cover(a.Image), URL: playLink(source.KindArtist, a.ID),
	}
}

func playlistItem(p *qobuzdl.Playlist) source.Item {
	return source.Item{
		Ref: ref(source.KindPlaylist, p.ID), Title: p.Name, Artist: p.Owner, TrackCount: p.TracksCount,
		Duration: p.Duration, CoverURL: playlistCover(p), URL: playLink(source.KindPlaylist, p.ID),
	}
}

func playlistCover(p *qobuzdl.Playlist) string {
	var raw struct {
		Images []string `json:"images300"`
	}
	if json.Unmarshal(p.Raw, &raw) == nil && len(raw.Images) > 0 {
		return raw.Images[0]
	}
	if len(p.Images) > 0 {
		return p.Images[0]
	}
	return ""
}

func sourceTrack(t *qobuzdl.Track, pos int, fallback string) source.Track {
	return source.Track{
		ID: t.ID, Position: pos, Disc: t.MediaNumber, Title: t.Title, Version: t.Version,
		Artist: cmp.Or(t.Performer.Name, fallback), ISRC: t.ISRC, Explicit: t.ParentalWarning, Duration: t.Duration,
		Quality: quality(t.HiresStreamable, t.MaximumBitDepth, t.MaximumSamplingRate), Unavailable: !t.Streamable,
	}
}

func albumTracks(a *qobuzdl.Album) []source.Track {
	out := make([]source.Track, len(a.Tracks))
	for i := range a.Tracks {
		out[i] = sourceTrack(&a.Tracks[i], i+1, a.Artist.Name)
	}
	return out
}

func playlistTracks(p *qobuzdl.Playlist) []source.Track {
	out := make([]source.Track, len(p.Tracks))
	for i := range p.Tracks {
		out[i] = sourceTrack(&p.Tracks[i], i+1, "")
		out[i].Disc = 0
	}
	return out
}

func section(albums []qobuzdl.Album) []source.Section {
	items := make([]source.Item, len(albums))
	for i := range albums {
		items[i] = albumItem(&albums[i])
	}
	slices.SortStableFunc(items, func(a, b source.Item) int { return cmp.Compare(b.ReleaseDate, a.ReleaseDate) })
	return []source.Section{{ID: "albums", Title: "Albums", Items: items}}
}

func (s *Source) Item(ctx context.Context, r source.Ref) (source.Item, error) {
	c, err := s.client(ctx)
	if err != nil {
		return source.Item{}, err
	}
	switch r.Kind {
	case source.KindAlbum:
		a, err := c.GetAlbumMeta(ctx, r.ID)
		if err != nil {
			return source.Item{}, s.failed(err)
		}
		it := albumItem(a)
		it.Tracks = albumTracks(a)
		return it, nil
	case source.KindTrack:
		t, err := c.GetTrackMeta(ctx, r.ID)
		if err != nil {
			return source.Item{}, s.failed(err)
		}
		return trackItem(t), nil
	case source.KindPlaylist:
		p, err := c.GetPlaylistMeta(ctx, r.ID)
		if errors.Is(err, qobuzdl.ErrEmptyContent) {
			return source.Item{Ref: r, URL: playLink(r.Kind, r.ID)}, nil
		}
		if err != nil {
			return source.Item{}, s.failed(err)
		}
		it := playlistItem(p)
		it.Tracks = playlistTracks(p)
		return it, nil
	case source.KindArtist:
		a, err := c.GetArtistMeta(ctx, r.ID)
		if errors.Is(err, qobuzdl.ErrEmptyContent) {
			return source.Item{Ref: r, URL: playLink(r.Kind, r.ID), Sections: section(nil)}, nil
		}
		if err != nil {
			return source.Item{}, s.failed(err)
		}
		it := artistItem(a)
		it.Sections = section(a.Albums)
		return it, nil
	case source.KindLabel:
		l, err := c.GetLabelMeta(ctx, r.ID)
		if errors.Is(err, qobuzdl.ErrEmptyContent) {
			return source.Item{Ref: r, URL: playLink(r.Kind, r.ID), Sections: section(nil)}, nil
		}
		if err != nil {
			return source.Item{}, s.failed(err)
		}
		return source.Item{Ref: ref(source.KindLabel, l.ID), Title: l.Name, URL: playLink(source.KindLabel, l.ID), Sections: section(l.Albums)}, nil
	}
	return source.Item{}, fmt.Errorf("qobuz: can't read a %s", r.Kind)
}
