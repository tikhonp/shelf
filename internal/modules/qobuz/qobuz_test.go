package qobuz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qobuzdl "github.com/tikhonp/qobuz-dl-go"
	"github.com/tikhonp/qobuz-dl-go/qobuzdltest"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/source"
)

var bg = context.Background()

type memHistory struct {
	mu   sync.Mutex
	rows map[source.Ref]downloads.Downloaded
	has  []source.Ref
	err  error
}

func newMemHistory() *memHistory { return &memHistory{rows: map[source.Ref]downloads.Downloaded{}} }

func (h *memHistory) IsDownloaded(_ context.Context, r source.Ref) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.has = append(h.has, r)
	_, ok := h.rows[r]
	return ok, h.err
}

func (h *memHistory) RecordDownloaded(_ context.Context, d downloads.Downloaded) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rows[d.Ref] = d
	return nil
}

func (h *memHistory) asked() []source.Ref {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.has)
}

func (h *memHistory) row(r source.Ref) (downloads.Downloaded, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.rows[r]
	return d, ok
}

type rig struct {
	t       *testing.T
	srv     *qobuzdltest.Server
	m       *Module
	s       *Source
	cfg     *config.Config
	hub     *hub.Hub
	history *memHistory
	log     *slog.Logger
	stop    context.CancelFunc
	done    chan struct{}
}

func newRig(t *testing.T, change ...func(*rig)) *rig {
	t.Helper()
	r := &rig{
		t: t, srv: qobuzdltest.New(t), history: newMemHistory(), hub: hub.New(), log: dbtest.Discard,
		cfg: &config.Config{MusicDir: t.TempDir(), DownloadsEnabled: true, Qobuz: config.Qobuz{
			Token: "from-the-fake", Dir: "qobuz", Quality: 27, Fallback: true, Workers: 3,
		}},
	}
	r.m = New(r.history)
	r.m.Options = func(o *qobuzdl.Options) { r.srv.Configure(o) }
	for _, c := range change {
		c(r)
	}
	if err := r.m.Init(module.Deps{Cfg: r.cfg, Log: r.log, Hub: r.hub}); err != nil {
		t.Fatal(err)
	}
	r.s = r.m.Source()
	return r
}

func (r *rig) run() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(bg)
	r.stop, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		if err := r.m.Run(ctx); err != nil {
			r.t.Errorf("Run: %v", err)
		}
	}()
	r.t.Cleanup(func() { cancel(); <-r.done })
}

func (r *rig) up() *rig {
	r.t.Helper()
	r.run()
	r.waitHealth(func(h source.Health) bool { return h.OK })
	return r
}

func (r *rig) waitHealth(ok func(source.Health) bool) source.Health {
	r.t.Helper()
	deadline := testwait.Deadline(10 * time.Second)
	for {
		if h := r.s.Health(bg); ok(h) {
			return h
		} else if time.Now().After(deadline) {
			r.t.Fatalf("health stayed %+v", h)
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *rig) item(kind source.Kind, id string) source.Item {
	r.t.Helper()
	it, err := r.s.Item(bg, ref(kind, id))
	if err != nil {
		r.t.Fatalf("%s %s: %v", kind, id, err)
	}
	return it
}

func (r *rig) request(kind source.Kind, id, format string, force bool) source.DownloadRequest {
	return source.DownloadRequest{DownloadID: 1, Ref: ref(kind, id), Format: format, Force: force, MusicDir: r.cfg.MusicDir}
}

func (r *rig) download(kind source.Kind, id, format string, force bool) (*recorder, source.DownloadResult, error) {
	r.t.Helper()
	rec := newRecorder()
	res, err := r.s.Download(bg, r.request(kind, id, format, force), rec)
	return rec, res, err
}

func (r *rig) calls(endpoint string) []qobuzdltest.Request {
	var out []qobuzdltest.Request
	for _, q := range r.srv.Requests() {
		if strings.HasSuffix(q.Path, "/"+endpoint) {
			out = append(out, q)
		}
	}
	return out
}

func (r *rig) exists(p string) bool {
	_, err := os.Stat(filepath.Join(r.cfg.MusicDir, p))
	return err == nil
}

type recorder struct {
	mu      sync.Mutex
	plan    []source.Track
	starts  map[int]int
	written map[int]int64
	dones   map[int][]source.TrackResult
	lines   []string
	working []string
	onStart func()
}

func newRecorder() *recorder {
	return &recorder{starts: map[int]int{}, written: map[int]int64{}, dones: map[int][]source.TrackResult{}}
}

func (r *recorder) Plan(tracks []source.Track) { r.mu.Lock(); r.plan = tracks; r.mu.Unlock() }
func (r *recorder) Start(pos int) {
	r.mu.Lock()
	r.starts[pos]++
	r.mu.Unlock()
	if r.onStart != nil {
		r.onStart()
	}
}
func (r *recorder) Progress(pos int, n int64) { r.mu.Lock(); r.written[pos] = n; r.mu.Unlock() }
func (r *recorder) Done(pos int, tr source.TrackResult) {
	r.mu.Lock()
	r.dones[pos] = append(r.dones[pos], tr)
	r.mu.Unlock()
}
func (r *recorder) Log() source.Logger { return (*recLog)(r) }
func (r *recorder) Working(f string)   { r.mu.Lock(); r.working = append(r.working, f); r.mu.Unlock() }

func (r *recorder) last(pos int) source.TrackResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out source.TrackResult
	for _, d := range r.dones[pos] {
		p := out.Path
		out = d
		if out.Path == "" {
			out.Path = p
		}
	}
	return out
}

type recLog recorder

func (l *recLog) add(level, format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, level+" "+fmt.Sprintf(format, args...))
	l.mu.Unlock()
}
func (l *recLog) Debug(f string, a ...any) { l.add("debug", f, a...) }
func (l *recLog) Info(f string, a ...any)  { l.add("info", f, a...) }
func (l *recLog) Warn(f string, a ...any)  { l.add("warn", f, a...) }
func (l *recLog) Error(f string, a ...any) { l.add("error", f, a...) }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func ownClient(r *rig, seen func(*qobuzdl.Options)) {
	c := r.srv.ClientOptions()
	r.m.Options = func(o *qobuzdl.Options) {
		o.APIBase, o.PlayBase, o.Settings.UserAuthToken, o.TrackPause = c.APIBase, c.PlayBase, c.UserAuthToken, 0
		if seen != nil {
			seen(o)
		}
	}
}

func assertExpired(t *testing.T, what string, err error) {
	t.Helper()
	var un *source.Unavailable
	if !errors.As(err, &un) || un.Reason != "token expired" {
		t.Errorf("%s: %v", what, err)
	}
}

func TestParseLinks(t *testing.T) {
	s := New(nil).Source()
	for _, tc := range []struct {
		link string
		kind source.Kind
		id   string
	}{
		{"https://play.qobuz.com/album/0634904080853", source.KindAlbum, "0634904080853"},
		{"https://open.qobuz.com/album/evz7usmruz35a", source.KindAlbum, "evz7usmruz35a"},
		{"https://play.qobuz.com/track/20273753", source.KindTrack, "20273753"},
		{"https://open.qobuz.com/playlist/2082798", source.KindPlaylist, "2082798"},
		{"https://play.qobuz.com/artist/50782", source.KindArtist, "50782"},
		{"https://open.qobuz.com/label/572190", source.KindLabel, "572190"},
		{"https://www.qobuz.com/album/com-lag-2-25-radiohead/0634904080853", source.KindAlbum, "0634904080853"},
		{"https://www.qobuz.com/us-en/album/com-lag-2-25-radiohead/0634904080853", source.KindAlbum, "0634904080853"},
		{"https://www.qobuz.com/fr-fr/track/so-what/20273753", source.KindTrack, "20273753"},
		{"https://www.qobuz.com/gb-en/playlist/top-10-operas/2082798", source.KindPlaylist, "2082798"},
		{"https://www.qobuz.com/us-en/artist/tord-gustavsen-trio/50782", source.KindArtist, "50782"},
		{"https://www.qobuz.com/us-en/label/naked-jain-records/572190", source.KindLabel, "572190"},
		{"https://www.qobuz.com/us-en/interpreter/tord-gustavsen-trio/50782", source.KindArtist, "50782"},
		{"https://www.qobuz.com/interpreter/tord-gustavsen-trio/50782", source.KindArtist, "50782"},
		{"https://www.qobuz.com/us-en/playlists/top-10-operas/2082798", source.KindPlaylist, "2082798"},
		{"https://www.qobuz.com/playlists/2082798", source.KindPlaylist, "2082798"},
		{"https://www.qobuz.com/us-en/label/naked-jain-records/download-streaming-albums/572190", source.KindLabel, "572190"},
		{"  https://play.qobuz.com/album/0634904080853\n", source.KindAlbum, "0634904080853"},
		{"https://play.qobuz.com/album/0634904080853/", source.KindAlbum, "0634904080853"},
		{"https://play.qobuz.com/album/0634904080853?utm_source=share#top", source.KindAlbum, "0634904080853"},
		{"http://WWW.Qobuz.com/album/com-lag/0634904080853", source.KindAlbum, "0634904080853"},
		{"https://qobuz.com/album/com-lag/0634904080853", source.KindAlbum, "0634904080853"},
	} {
		if got, ok := s.ParseLink(tc.link); !ok || got != ref(tc.kind, tc.id) {
			t.Errorf("%q = %+v, %v", tc.link, got, ok)
		}
	}
	for _, bad := range []string{
		"", "not a link", "/album/slug/0634904080853", "ftp://www.qobuz.com/album/slug/0634904080853",
		"https://music.apple.com/ru/album/in-rainbows/1109714933", "https://example.com/album/slug/0634904080853",
		"https://www.qobuz.com.example.com/album/0634904080853", "https://example.com/www.qobuz.com/album/0634904080853",
		"https://example.com/?u=https://play.qobuz.com/album/0634904080853", "https://www.qobuz.com/",
		"https://www.qobuz.com/us-en/discover", "https://www.qobuz.com/us-en/shop?next=/album/slug/0634904080853",
		"https://www.qobuz.com/us-en/album/slug/0634904080853/reviews",
		"https://www.qobuz.com/us-en/label/slug/download-streaming-albums",
		"https://www.qobuz.com/us-en/interpreter/slug/download-streaming-albums",
		"https://www.qobuz.com/us-en/playlists/category/classical",
	} {
		if got, ok := s.ParseLink(bad); ok {
			t.Errorf("%q claimed as %+v", bad, got)
		}
	}
}

func TestSearchAndQuality(t *testing.T) {
	cd := source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100, Badge: "CD 16/44.1"}
	for _, tc := range []struct {
		hires bool
		bits  int
		khz   float64
		want  source.Quality
	}{
		{true, 24, 192, source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 192000, HiRes: true, Badge: "Hi-Res 24/192"}},
		{true, 24, 96, source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 96000, HiRes: true, Badge: "Hi-Res 24/96"}},
		{true, 24, 88.2, source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 88200, HiRes: true, Badge: "Hi-Res 24/88.2"}},
		{true, 24, 44.1, source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 44100, HiRes: true, Badge: "Hi-Res 24/44.1"}},
		{false, 24, 96, cd}, {false, 16, 44.1, cd}, {true, 16, 44.1, cd}, {true, 0, 0, cd},
	} {
		if got := quality(tc.hires, tc.bits, tc.khz); got != tc.want {
			t.Errorf("%v %d %v = %+v", tc.hires, tc.bits, tc.khz, got)
		}
	}

	r := newRig(t).up()
	for _, tc := range []struct {
		kind                                    source.Kind
		typ, id, title, artist, badge, urlStart string
	}{
		{source.KindAlbum, "albums", "5099749522428", "Kind Of Blue", "Miles Davis", "Hi-Res 24/192", "https://www.qobuz.com/"},
		{source.KindTrack, "tracks", "13176083", "So What", "Miles Davis", "Hi-Res 24/192", "https://play.qobuz.com/track/13176083"},
		{source.KindArtist, "artists", "6760", "Miles Davis", "Miles Davis", "", "https://play.qobuz.com/artist/6760"},
		{source.KindPlaylist, "playlists", "17495305", "Qobuz Club: Jazz For A Rainy Day", "Qobuz Club", "", "https://play.qobuz.com/playlist/17495305"},
	} {
		page, err := r.s.Search(bg, source.Query{Kind: tc.kind, Text: "  kind of blue ", Limit: 2, Offset: 1})
		if err != nil || page.Limit != 2 || page.Offset != 1 || page.Total == 0 || len(page.Items) == 0 {
			t.Fatalf("%s: %+v, %v", tc.kind, page, err)
		}
		calls := r.calls("catalog/search")
		q := calls[len(calls)-1].Query
		if q.Get("type") != tc.typ || q.Get("query") != "kind of blue" || q.Get("limit") != "2" || q.Get("offset") != "1" {
			t.Errorf("%s: asked %v", tc.kind, q)
		}
		page, err = r.s.Search(bg, source.Query{Kind: tc.kind, Text: "kind of blue"})
		if err != nil {
			t.Fatal(err)
		}
		it := page.Items[0]
		if page.Limit != searchLimit || it.Ref != ref(tc.kind, tc.id) || it.Title != tc.title || it.Artist != tc.artist ||
			it.Quality.Badge != tc.badge || !strings.HasPrefix(it.URL, tc.urlStart) || it.CoverURL == "" {
			t.Errorf("%s: %+v", tc.kind, it)
		}
	}
	if _, err := r.s.Search(bg, source.Query{Kind: source.KindLabel, Text: "columbia"}); err == nil {
		t.Error("label search ran")
	}
	if len(r.s.SearchKinds()) != 4 {
		t.Errorf("SearchKinds = %v", r.s.SearchKinds())
	}

	r.srv.Reset()
	for _, text := range []string{"", "a", "ab", "  ab  ", "ми"} {
		page, err := r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: text, Limit: 5, Offset: 10})
		if err != nil || page.Items == nil || len(page.Items) != 0 || page.Total != 0 || page.Limit != 5 || page.Offset != 10 {
			t.Errorf("%q: %+v, %v", text, page, err)
		}
	}
	if len(r.calls("catalog/search")) != 0 {
		t.Fatal("short queries reached Qobuz")
	}
	if _, err := r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: "мир"}); err != nil || len(r.calls("catalog/search")) != 1 {
		t.Fatalf("3-rune search: %v, calls=%d", err, len(r.calls("catalog/search")))
	}
}

func TestResolve(t *testing.T) {
	r := newRig(t).up()
	a := r.item(source.KindAlbum, qobuzdltest.AlbumMultiDisc)
	if a.Title != "Ummagumma" || a.Artist != "Pink Floyd" || a.Label != "Pink Floyd Records" || a.UPC != "0886445613223" ||
		a.ReleaseDate != "1969-10-25" || a.Year != 1969 || a.Genre != "Rock" || a.TrackCount != 16 || len(a.Tracks) != 16 ||
		a.Quality.Badge != "Hi-Res 24/192" || !strings.HasPrefix(a.URL, "https://www.qobuz.com/") || a.CoverURL == "" {
		t.Fatalf("album %+v", a)
	}
	if f, l := a.Tracks[0], a.Tracks[15]; f.Position != 1 || f.Disc != 1 || f.ID != "47683510" || f.ISRC != "GBN9Y1100044" ||
		f.Version != "Live" || f.Artist != "Pink Floyd" || f.Quality.Badge != "Hi-Res 24/192" || l.Position != 16 || l.Disc != 2 {
		t.Errorf("tracks: %+v / %+v", f, l)
	}
	tr := r.item(source.KindTrack, qobuzdltest.TrackSingle)
	if tr.Title != "So What" || tr.Version != "Mono Version" || tr.Artist != "Miles Davis" || tr.Album != "Kind of Blue (Mono)" ||
		tr.ISRC != "USSM11304993" || tr.Label != "Columbia/Legacy" || tr.ReleaseDate != "1959-08-17" ||
		tr.URL != "https://play.qobuz.com/track/20273753" || tr.CoverURL == "" {
		t.Errorf("track %+v", tr)
	}
	p := r.item(source.KindPlaylist, qobuzdltest.Playlist)
	if p.Title != "Top 10 Operas" || p.Artist != "gramophonemagazine" || p.TrackCount != 10 || len(p.Tracks) != 10 ||
		p.Tracks[9].Position != 10 || p.Tracks[0].Disc != 0 || p.Tracks[0].Artist != "Véronique Gens" || !strings.HasSuffix(p.CoverURL, "_300.jpg") {
		t.Errorf("playlist %+v", p)
	}
	if long := r.item(source.KindPlaylist, qobuzdltest.PlaylistLong); len(long.Tracks) != 120 || long.Tracks[119].Position != 120 {
		t.Errorf("long playlist: %d", len(long.Tracks))
	}
	for _, tc := range []struct {
		kind  source.Kind
		id    string
		title string
		n     int
	}{
		{source.KindArtist, qobuzdltest.ArtistAlbums, "Norah Jones", 3},
		{source.KindArtist, qobuzdltest.Artist, "Tord Gustavsen Trio", 8},
		{source.KindArtist, qobuzdltest.ArtistLong, "", 120},
		{source.KindLabel, qobuzdltest.Label, "Naked Jain Records", 15},
	} {
		it := r.item(tc.kind, tc.id)
		if (tc.title != "" && it.Title != tc.title) || len(it.Sections) != 1 || it.Sections[0].ID != "albums" || len(it.Sections[0].Items) != tc.n {
			t.Fatalf("%s %s: %+v", tc.kind, tc.id, it)
		}
		items := it.Sections[0].Items
		if items[0].Ref.Source != ID || items[0].Ref.Kind != source.KindAlbum {
			t.Errorf("%s %s: %+v", tc.kind, tc.id, items[0].Ref)
		}
		if !slices.IsSortedFunc(items, func(a, b source.Item) int { return strings.Compare(b.ReleaseDate, a.ReleaseDate) }) {
			t.Errorf("%s %s not newest first", tc.kind, tc.id)
		}
	}
	for _, tc := range []struct {
		kind source.Kind
		id   string
	}{{source.KindArtist, qobuzdltest.ArtistEmpty}, {source.KindLabel, qobuzdltest.LabelEmpty}} {
		if it := r.item(tc.kind, tc.id); it.Ref != ref(tc.kind, tc.id) || len(it.Sections) != 1 || len(it.Sections[0].Items) != 0 {
			t.Errorf("empty %s: %+v", tc.kind, it)
		}
	}
	if it := r.item(source.KindPlaylist, qobuzdltest.PlaylistEmpty); it.Ref != ref(source.KindPlaylist, qobuzdltest.PlaylistEmpty) || len(it.Tracks) != 0 {
		t.Errorf("empty playlist: %+v", it)
	}
	for _, k := range source.Kinds {
		if _, err := r.s.Item(bg, ref(k, "nothing-here")); !errors.Is(err, source.ErrNotFound) {
			t.Errorf("unknown %s: %v", k, err)
		}
	}
}

func TestHTTPClientProxyAndSettings(t *testing.T) {
	t.Run("no timeout", func(t *testing.T) {
		var client atomic.Pointer[http.Client]
		r := newRig(t, func(r *rig) { ownClient(r, func(o *qobuzdl.Options) { client.Store(o.HTTPClient) }) }).up()
		if client.Load() != r.s.http || client.Load().Timeout != 0 {
			t.Fatalf("client=%v", client.Load())
		}
		if _, _, err := r.download(source.KindAlbum, qobuzdltest.AlbumHiRes96, formatMax, false); err != nil {
			t.Fatal(err)
		}
	})
	for _, use := range []bool{true, false} {
		t.Run(fmt.Sprintf("proxy=%v", use), func(t *testing.T) {
			var through atomic.Int32
			r := newRig(t, func(r *rig) {
				target, _ := url.Parse(r.srv.URL)
				forward := httputil.NewSingleHostReverseProxy(target)
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
					through.Add(1)
					forward.ServeHTTP(w, q)
				}))
				t.Cleanup(proxy.Close)
				r.cfg.Proxy, _ = url.Parse(proxy.URL)
				r.cfg.Qobuz.UseProxy = use
				ownClient(r, nil)
			}).up()
			if _, err := r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: "kind of blue"}); err != nil {
				t.Fatal(err)
			}
			h := r.s.Health(bg)
			if use && (through.Load() == 0 || h.Message != "Studio, through the proxy" || h.Detail != (Detail{Label: "Studio", Proxy: true})) {
				t.Errorf("proxy on: through=%d %+v", through.Load(), h)
			}
			if !use && (through.Load() != 0 || h.Message != "Studio" || h.Detail != (Detail{Label: "Studio"})) {
				t.Errorf("proxy off: through=%d %+v", through.Load(), h)
			}
		})
	}
	t.Run("options and secrets", func(t *testing.T) {
		r := newRig(t, func(r *rig) {
			r.m.Options = nil
			r.cfg.Qobuz.Workers, r.cfg.Qobuz.Delay, r.cfg.Qobuz.Dir = 5, 2*time.Second, "music/qobuz"
			r.cfg.Qobuz.Token = config.Secret("the-token")
		})
		o := r.s.options(variant{quality: 7})
		if o.Quality != 7 || !o.QualityFallback || o.Settings.MaxWorkers != 5 || o.Settings.Delay != 2*time.Second ||
			o.Settings.UserAuthToken != "the-token" || o.Directory != filepath.Join(r.s.root, "music/qobuz") || o.HTTPClient != r.s.http ||
			o.FolderFormat != "{artist} - {album} ({year}) [{bit_depth}B-{sampling_rate}kHz]" || o.TrackFormat != "{track_number} - {track_title}" ||
			o.EmbedArt || o.Settings.EmbedArt || o.SmartDiscography || o.NoM3UForPlaylists || o.IgnoreSinglesEPs || o.Settings.SavedArtSize != "org" || o.DownloadsDB == nil {
			t.Fatalf("%+v", o)
		}
		if r.s.options(variant{quality: 7, noDB: true}).DownloadsDB != nil {
			t.Fatal("forced download has DB")
		}
		var logs bytes.Buffer
		r2 := newRig(t, func(r *rig) {
			r.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		}).up()
		rec, _, err := r2.download(source.KindAlbum, qobuzdltest.AlbumCD, formatMax, false)
		if err != nil {
			t.Fatal(err)
		}
		r2.srv.ExpireToken()
		_, _, err = r2.download(source.KindAlbum, qobuzdltest.AlbumHiRes96, formatMax, false)
		all := logs.String() + strings.Join(rec.lines, "\n") + err.Error()
		if strings.Contains(all, qobuzdltest.Token) || strings.Contains(all, qobuzdltest.Secret) {
			t.Fatal("secret reached logs")
		}
	})
}

func TestHealthAndLifecycle(t *testing.T) {
	t.Run("token expired across calls", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			call func(*rig) error
		}{
			{"search", func(r *rig) error {
				_, err := r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: "kind of blue"})
				return err
			}},
			{"item", func(r *rig) error { _, err := r.s.Item(bg, ref(source.KindAlbum, qobuzdltest.AlbumCD)); return err }},
			{"album", func(r *rig) error {
				_, _, err := r.download(source.KindAlbum, qobuzdltest.AlbumCD, formatMax, false)
				return err
			}},
			{"track", func(r *rig) error {
				_, _, err := r.download(source.KindTrack, qobuzdltest.TrackSingle, formatMax, false)
				return err
			}},
			{"playlist", func(r *rig) error {
				_, _, err := r.download(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false)
				return err
			}},
			{"new format", func(r *rig) error {
				_, _, err := r.download(source.KindAlbum, qobuzdltest.AlbumCD, "qobuz:6", false)
				return err
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRig(t).up()
				events, stop := r.hub.Subscribe(SourceTopic)
				defer stop()
				r.srv.ExpireToken()
				assertExpired(t, "first", tc.call(r))
				if h := r.s.Health(bg); h.OK || h.Message != "token expired" {
					t.Fatalf("%+v", h)
				}
				select {
				case e := <-events:
					if got := e.Data.(SourceEvent); got != (SourceEvent{ID: ID, Message: "token expired"}) {
						t.Errorf("%+v", got)
					}
				case <-time.After(testwait.For(5 * time.Second)):
					t.Error("no source event")
				}
				r.srv.Reset()
				assertExpired(t, "next", tc.call(r))
				if len(r.srv.Requests()) != 0 {
					t.Error("requests after expiry")
				}
			})
		}
	})
	t.Run("expired mid playlist", func(t *testing.T) {
		r := newRig(t).up()
		rec := newRecorder()
		var once atomic.Bool
		rec.onStart = func() {
			if once.CompareAndSwap(false, true) {
				r.srv.ExpireToken()
			}
		}
		_, err := r.s.Download(bg, r.request(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false), rec)
		var un *source.Unavailable
		if err != nil && !errors.As(err, &un) {
			t.Fatalf("%v", err)
		}
		if r.s.Health(bg).Message != "token expired" {
			t.Fatalf("%+v", r.s.Health(bg))
		}
		var d source.TrackResult
		for pos := 2; pos <= 10; pos++ {
			if d = rec.last(pos); d.Err != nil {
				break
			}
		}
		assertExpired(t, "later track", d.Err)
	})
	t.Run("expired at start", func(t *testing.T) {
		r := newRig(t, func(r *rig) { r.m.RetryEvery = time.Millisecond })
		r.srv.ExpireToken()
		r.run()
		r.waitHealth(func(h source.Health) bool { return h.Message == "token expired" })
		select {
		case <-r.done:
		case <-time.After(testwait.For(5 * time.Second)):
			t.Fatal("Run kept retrying after expiry")
		}
		r.srv.Reset()
		time.Sleep(10 * time.Millisecond)
		_, err := r.s.Item(bg, ref(source.KindAlbum, qobuzdltest.AlbumCD))
		assertExpired(t, "item", err)
		if len(r.srv.Requests()) != 0 {
			t.Error("requests after startup expiry")
		}
	})
	t.Run("start retries", func(t *testing.T) {
		var down atomic.Bool
		down.Store(true)
		r := newRig(t, func(r *rig) {
			r.m.RetryEvery = time.Millisecond
			r.m.Options = func(o *qobuzdl.Options) {
				r.srv.Configure(o)
				if down.Load() {
					o.PlayBase = "http://127.0.0.1:1"
				}
			}
		})
		events, stop := r.hub.Subscribe(SourceTopic)
		defer stop()
		r.run()
		if h := r.waitHealth(func(h source.Health) bool { return h.Message != "starting" }); h.OK || h.Message != textNoAnswer {
			t.Fatalf("%+v", h)
		}
		var un *source.Unavailable
		if _, err := r.s.Item(bg, ref(source.KindAlbum, qobuzdltest.AlbumCD)); !errors.As(err, &un) || un.Reason != textNoAnswer {
			t.Fatalf("%v", err)
		}
		down.Store(false)
		r.waitHealth(func(h source.Health) bool { return h.OK })
		if r.item(source.KindAlbum, qobuzdltest.AlbumCD).Title == "" {
			t.Fatal("empty title")
		}
		if e := (<-events).Data.(SourceEvent); e.OK || e.Message != textNoAnswer {
			t.Errorf("%+v", e)
		}
		if e := (<-events).Data.(SourceEvent); !e.OK || e.Message != "Studio" {
			t.Errorf("%+v", e)
		}
	})
	t.Run("starting, wait, off and disabled", func(t *testing.T) {
		r := newRig(t, func(r *rig) { r.m.StartWait = time.Millisecond })
		if h := r.s.Health(bg); h.OK || h.Message != "starting" || !r.s.Enabled() || len(r.srv.Requests()) != 0 || r.exists("qobuz") {
			t.Fatalf("init state: %+v", h)
		}
		var un *source.Unavailable
		if _, err := r.s.Item(bg, ref(source.KindAlbum, qobuzdltest.AlbumCD)); !errors.As(err, &un) || un.Reason != "starting" {
			t.Fatalf("%v", err)
		}
		// Calls wait for start; canceled caller doesn't.
		hold, entered := make(chan struct{}), make(chan struct{})
		var once atomic.Bool
		r = newRig(t, func(r *rig) {
			r.m.Options = func(o *qobuzdl.Options) {
				r.srv.Configure(o)
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-hold
				}
			}
		})
		r.run()
		<-entered
		got := make(chan error, 1)
		go func() { _, err := r.s.Item(bg, ref(source.KindAlbum, qobuzdltest.AlbumCD)); got <- err }()
		select {
		case err := <-got:
			t.Fatalf("Item didn't wait: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		close(hold)
		if err := <-got; err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(bg)
		cancel()
		if _, err := newRig(t).s.Item(ctx, ref(source.KindAlbum, qobuzdltest.AlbumCD)); !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
		// Off without token or with DownloadsEnabled=false.
		off := newRig(t, func(r *rig) { r.cfg.Qobuz.Token = "" })
		if off.s.Enabled() || off.s.Health(bg).Message != textOff || off.m.Run(bg) != nil || len(off.srv.Requests()) != 0 {
			t.Fatal("off without token")
		}
		if _, err := off.s.Item(bg, ref(source.KindAlbum, "1")); !errors.As(err, &un) {
			t.Fatalf("%v", err)
		}
		if _, ok := off.s.ParseLink("https://play.qobuz.com/album/1"); !ok {
			t.Fatal("off source must parse links")
		}
		dis := newRig(t, func(r *rig) { r.cfg.DownloadsEnabled = false })
		if dis.s.Enabled() || dis.m.Run(bg) != nil || len(dis.srv.Requests()) != 0 {
			t.Fatal("disabled downloads")
		}
	})
	t.Run("bundle fetched once across format switches", func(t *testing.T) {
		const liveLegacyID, cfgSetupTrackID = "798273057", "5966783"
		var loginHits, bundleHits, userHits, probeHits atomic.Int32
		r := newRig(t, func(r *rig) {
			baseClient := r.srv.ClientOptions().HTTPClient
			proxy := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				cloned := req.Clone(req.Context())
				if cloned.Header.Get("X-App-Id") == liveLegacyID {
					cloned.Header.Set("X-App-Id", qobuzdltest.AppID)
				}
				switch {
				case cloned.URL.Path == "/login":
					loginHits.Add(1)
				case strings.HasSuffix(cloned.URL.Path, "/bundle.js"):
					bundleHits.Add(1)
				case strings.HasSuffix(cloned.URL.Path, "/user/get"):
					userHits.Add(1)
				case strings.HasSuffix(cloned.URL.Path, "/track/getFileUrl") && cloned.URL.Query().Get("track_id") == cfgSetupTrackID:
					probeHits.Add(1)
				}
				resp, err := baseClient.Do(cloned)
				if err != nil || !strings.HasSuffix(cloned.URL.Path, "/bundle.js") {
					return resp, err
				}
				b, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					return nil, err
				}
				patched := strings.ReplaceAll(string(b), qobuzdltest.AppID, liveLegacyID)
				resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(patched)), int64(len(patched))
				return resp, nil
			})}
			r.m.Options = func(o *qobuzdl.Options) { r.srv.Configure(o); o.HTTPClient = proxy }
		}).up()
		startupProbes := probeHits.Load()
		if startupProbes == 0 {
			t.Fatal("expected secret probes")
		}
		if _, _, err := r.download(source.KindTrack, qobuzdltest.TrackSingle, "qobuz:6", false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := r.download(source.KindTrack, qobuzdltest.TrackSingle, "qobuz:5", true); err != nil {
			t.Fatal(err)
		}
		if loginHits.Load() != 1 || bundleHits.Load() != 1 || userHits.Load() != 1 || probeHits.Load() != startupProbes {
			t.Fatalf("login=%d bundle=%d user=%d probes=%d/%d", loginHits.Load(), bundleHits.Load(), userHits.Load(), probeHits.Load(), startupProbes)
		}
	})
}
