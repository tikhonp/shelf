package downloads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/fakesource"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/jobs/jobstest"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
)

var bg = context.Background()

type rig struct {
	t       *testing.T
	h       *jobstest.Harness
	m       *Module
	svc     *Service
	src     *fakesource.Source
	reg     *source.Registry
	hub     *hub.Hub
	cfg     *config.Config
	closing chan struct{}
	stop    func()
}

func newRig(t *testing.T) *rig {
	t.Helper()
	h := jobstest.New(t, New())
	moscow, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{
		t: t, h: h, reg: source.NewRegistry(), hub: hub.New(), closing: make(chan struct{}),
		src: fakesource.NewSource("fake", "Fake"),
		cfg: &config.Config{MusicDir: t.TempDir(), TZ: moscow, DownloadsEnabled: true},
	}
	if err := r.reg.Add(r.src); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-r.closing:
		default:
			close(r.closing)
		}
	})
	r.m = r.module(h.Sys)
	r.svc = r.m.svc
	return r
}

func (r *rig) module(sys *jobs.System) *Module {
	r.t.Helper()
	m := New()
	m.KeepAlive = 20 * time.Millisecond
	if err := m.Init(module.Deps{Cfg: r.cfg, Log: dbtest.Discard, DB: r.h.DB, Jobs: sys, Hub: r.hub, Sources: r.reg, Closing: r.closing}); err != nil {
		r.t.Fatal(err)
	}
	m.svc.Now = r.h.Clock.Now
	if err := sys.Register(Name, m.JobTypes()...); err != nil {
		r.t.Fatal(err)
	}
	return m
}

func (r *rig) start() { r.stop = r.h.Start(r.h.Sys) }

func (r *rig) restart() {
	r.t.Helper()
	r.stop()
	sys := r.h.NewSystem()
	r.m = r.module(sys)
	r.svc, r.h.Sys = r.m.svc, sys
	r.start()
}

func album(id string) source.Ref  { return source.Ref{Source: "fake", Kind: source.KindAlbum, ID: id} }
func artist(id string) source.Ref { return source.Ref{Source: "fake", Kind: source.KindArtist, ID: id} }

func (r *rig) queue(q QueueRequest) Download {
	r.t.Helper()
	if q.Origin == "" {
		q.Origin = OriginWeb
	}
	d, err := r.svc.Queue(bg, q)
	if err != nil {
		r.t.Fatalf("queue: %v", err)
	}
	return d
}

func (r *rig) get(id int64) Detail {
	r.t.Helper()
	d, err := r.svc.Get(bg, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) waitStatus(id int64, want Status) Download {
	r.t.Helper()
	var d Download
	r.h.WaitFor("download "+string(want), func() bool { d = r.get(id).Download; return d.Status == want })
	return d
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.h.DB.R.Get(&n, query, args...); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) job(id int64) jobs.Job {
	r.t.Helper()
	j, err := r.h.Sys.Job(bg, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return j
}

func (r *rig) http() *echo.Echo {
	e := echo.New()
	e.HTTPErrorHandler = web.ErrorHandler
	r.m.Routes(e.Group("/api"))
	return e
}

func (r *rig) do(method, path string, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	var b bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&b).Encode(body); err != nil {
			r.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &b)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.http().ServeHTTP(rec, req)
	return rec
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type gate struct {
	reached, release chan struct{}
}

func newGate() *gate { return &gate{reached: make(chan struct{}, 16), release: make(chan struct{})} }

func (g *gate) wait(ctx context.Context) error {
	g.reached <- struct{}{}
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("never reached gate")
	}
}

type slowResolver struct{ source.Downloader }

func (slowResolver) Item(ctx context.Context, _ source.Ref) (source.Item, error) {
	<-ctx.Done()
	return source.Item{}, ctx.Err()
}

// Not parallel: temporarily mutates global jobs.Concurrency[QueueSystem].
func TestSameItemRunsOneAtATime(t *testing.T) {
	r := newRig(t)
	jobs.Concurrency[jobs.QueueSystem] = 2
	t.Cleanup(func() { jobs.Concurrency[jobs.QueueSystem] = 1 })
	ga, gb := newGate(), newGate()
	r.src.Hook = func(ctx context.Context, ref source.Ref, pos int) error {
		switch {
		case pos != 1:
		case ref.ID == "album-a":
			return ga.wait(ctx)
		case ref.ID == "album-b":
			return gb.wait(ctx)
		}
		return nil
	}
	a1, a2, b := r.queue(QueueRequest{Ref: album("album-a")}), r.queue(QueueRequest{Ref: album("album-a")}), r.queue(QueueRequest{Ref: album("album-b")})
	r.start()
	ga.waitReached(t)
	gb.waitReached(t)
	if st := r.job(a2.JobID).State; st != jobs.Queued {
		t.Fatalf("second download of same item is %s", st)
	}
	close(ga.release)
	close(gb.release)
	r.h.Drain()
	for _, id := range []int64{a1.ID, a2.ID, b.ID} {
		if r.get(id).Status != Done {
			t.Fatalf("download %d: %s", id, r.get(id).Status)
		}
	}
	if len(ga.reached) != 1 {
		t.Fatalf("%d left at gate", len(ga.reached))
	}
}

func TestQueueAndValidation(t *testing.T) {
	r := newRig(t)
	d := r.queue(QueueRequest{Ref: album("album-1")})
	j := r.job(d.JobID)
	if d.Status != Queued || d.Format != "fake:flac" || d.Origin != OriginWeb || d.Ref != album("album-1") ||
		j.Type != JobType || j.Queue != jobs.QueueSystem || j.ResourceKey != "item:fake:album:album-1" || j.CreatedBy != "web" || string(j.Payload) != `{"download_id":1}` {
		t.Fatalf("d=%+v j=%+v", d, j)
	}
	if d2 := r.queue(QueueRequest{Ref: album("album-2"), Format: "mp3"}); d2.Format != "fake:mp3" {
		t.Fatalf("format %q", d2.Format)
	}
	if _, err := r.svc.Queue(bg, QueueRequest{Ref: album("album-2"), Format: "fake:ogg", Origin: OriginWeb}); !errors.Is(err, ErrUnknownFormat) {
		t.Fatalf("unknown format: %v", err)
	}
	rec := r.do(http.MethodPost, "/api/downloads", map[string]any{"ref": map[string]string{"source": "fake", "kind": "album", "id": "album-3"}})
	var body downloadJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusCreated || body.Status != Queued || body.ItemID != "album-3" || body.ParentID != nil || body.StartedAt != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := r.do(http.MethodPost, "/api/downloads", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty: %d", rec.Code)
	}
	// Link & Telegram origin.
	link := "https://fake.test/playlist/pl-7"
	pl := r.queue(QueueRequest{URL: link, Origin: OriginTelegram, OriginRef: OriginRef{ChatID: 5, UserID: 42, Username: "name"}})
	if pl.Ref != (source.Ref{Source: "fake", Kind: source.KindPlaylist, ID: "pl-7"}) || pl.URL != link || r.job(pl.JobID).CreatedBy != "telegram:42" {
		t.Fatalf("%+v", pl)
	}
	if rec := r.do(http.MethodPost, "/api/downloads", map[string]any{"url": "https://fake.test/album/album-9"}); rec.Code != http.StatusCreated {
		t.Fatalf("link http: %d", rec.Code)
	}
	// Refused, unknown, and disabled sources.
	off := fakesource.NewSource("dark", "Dark Music")
	off.Off = true
	_ = r.reg.Add(off)
	for name, tc := range map[string]struct {
		req  QueueRequest
		want error
	}{
		"refused":       {QueueRequest{URL: "https://fake.test/video/v-1"}, ErrRefusedLink},
		"unknown link":  {QueueRequest{URL: "https://example.com/album/1"}, ErrUnknownLink},
		"unknown ref":   {QueueRequest{Ref: source.Ref{Source: "nope", Kind: source.KindAlbum, ID: "1"}}, ErrUnknownSource},
		"disabled ref":  {QueueRequest{Ref: source.Ref{Source: "dark", Kind: source.KindAlbum, ID: "1"}}, ErrUnknownSource},
		"disabled link": {QueueRequest{URL: off.Link(source.KindAlbum, "1")}, ErrUnknownSource},
	} {
		tc.req.Origin = OriginWeb
		if _, err := r.svc.Queue(bg, tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if rec := r.do(http.MethodPost, "/api/downloads", map[string]any{"url": "https://fake.test/station/s-1"}); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), source.RefusedLinkText) {
		t.Fatalf("refused http: %d %s", rec.Code, rec.Body)
	}
	if rec := r.do(http.MethodPost, "/api/downloads", map[string]any{"url": "https://example.com/album/1"}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown http: %d", rec.Code)
	}
	rec = r.do(http.MethodPost, "/api/downloads", map[string]any{"url": off.Link(source.KindAlbum, "1")})
	var eb struct{ Error string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &eb); rec.Code != http.StatusUnprocessableEntity || eb.Error != "unknown or disabled source: Dark Music is not set up in Shelf" {
		t.Fatalf("disabled http: %d %s", rec.Code, rec.Body)
	}
}

func TestSkippedAndForce(t *testing.T) {
	r := newRig(t)
	r.start()
	first := r.queue(QueueRequest{Ref: album("album-1")})
	r.h.Drain()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	if d.Status != Skipped || d.JobID != 0 || d.Folder != "fake/Northern Static - Low Tide Hymns" || d.Title != "Low Tide Hymns" || d.FinishedAt.IsZero() {
		t.Fatalf("skip: %+v", d)
	}
	_, _ = r.h.DB.W.Exec(`INSERT INTO downloaded_items (source, kind, item_id, path, imported, at) VALUES ('fake', 'track', 't-9', 'old/path', 1, '2026-01-01T00:00:00.000Z')`)
	if dt := r.queue(QueueRequest{Ref: source.Ref{Source: "fake", Kind: source.KindTrack, ID: "t-9"}}); dt.Status != Skipped || dt.Folder != "old/path" || r.count(`SELECT count(*) FROM jobs`) != 1 {
		t.Fatalf("imported skip: %+v", dt)
	}
	// Force skips complete files, re-fetches removed file.
	again := r.queue(QueueRequest{Ref: album("album-1"), Force: true})
	r.h.Drain()
	det := r.get(again.ID)
	if det.Status != Done || det.Tracks[0].Status != "skipped" {
		t.Fatalf("force: %+v", det)
	}
	var by int64
	if err := r.h.DB.R.Get(&by, `SELECT download_id FROM downloaded_items WHERE item_id = 'album-1'`); err != nil || by != again.ID || first.ID == again.ID {
		t.Fatalf("downloaded_items=%d want %d", by, again.ID)
	}
	_ = os.Remove(filepath.Join(r.cfg.MusicDir, det.Tracks[1].Path))
	third := r.queue(QueueRequest{Ref: album("album-1"), Force: true})
	r.h.Drain()
	det = r.get(third.ID)
	if det.Status != Done || det.Tracks[0].Status != "skipped" || det.Tracks[1].Status != "done" || det.Tracks[2].Status != "skipped" {
		t.Fatalf("force missing: %+v", det.Tracks)
	}

	// fillSkipped enrichment, timeout, and retry on failure.
	r2 := newRig(t)
	ref := album("album-1")
	_, _ = r2.svc.ImportDownloaded(bg, []Downloaded{{Ref: ref, Path: "old/path", Title: "Old Title"}})
	calls := r2.src.ItemCalls()
	s1 := r2.queue(QueueRequest{Ref: ref})
	if s1.Status != Skipped || s1.Title != "Old Title" || s1.Artist != "Northern Static" || s1.CoverURL == "" || r2.get(s1.ID).CoverURL != s1.CoverURL {
		t.Fatalf("fillSkipped: %+v", s1)
	}
	if s2 := r2.queue(QueueRequest{Ref: ref}); s2.CoverURL == "" || r2.src.ItemCalls() != calls+1 {
		t.Fatalf("cached skip made extra call: %d", r2.src.ItemCalls()-calls)
	}
	r2.svc.lookupWait = time.Millisecond
	if got := r2.svc.fillSkipped(bg, Download{ID: 1, Ref: ref, Status: Skipped, Title: "Old Title"}, slowResolver{}); got.Title != "Old Title" || got.CoverURL != "" {
		t.Fatalf("slow fillSkipped: %+v", got)
	}
	r3 := newRig(t)
	_, _ = r3.svc.ImportDownloaded(bg, []Downloaded{{Ref: ref, Path: "old/path", Title: "Old Title", Artist: "Old Artist"}})
	r3.src.Fail = errors.New("no answer")
	if got := r3.queue(QueueRequest{Ref: ref}); got.Status != Skipped || got.CoverURL != "" {
		t.Fatalf("failing fillSkipped: %+v", got)
	}
	r3.src.Fail = nil
	if got := r3.queue(QueueRequest{Ref: ref}); got.CoverURL == "" {
		t.Fatalf("retry fillSkipped: %+v", got)
	}
}

func TestSourcesRunInParallel(t *testing.T) {
	r := newRig(t)
	other := fakesource.NewSource("qobuz", "Fake Qobuz")
	_ = r.reg.Add(other)
	var mu sync.Mutex
	running := map[string]bool{}
	both, release := make(chan struct{}), make(chan struct{})
	hook := func(ctx context.Context, ref source.Ref, pos int) error {
		if pos != 1 {
			return nil
		}
		mu.Lock()
		running[ref.Source] = true
		if len(running) == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.src.Hook, other.Hook = hook, hook
	f := r.queue(QueueRequest{Ref: album("album-1")})
	q := r.queue(QueueRequest{Ref: source.Ref{Source: "qobuz", Kind: source.KindAlbum, ID: "album-1"}})
	if r.job(q.JobID).Queue != jobs.QueueQobuz {
		t.Fatalf("queue %s", r.job(q.JobID).Queue)
	}
	r.start()
	r.h.WaitFor("both running", func() bool {
		select {
		case <-both:
			return true
		default:
			return false
		}
	})
	close(release)
	r.h.Drain()
	if r.get(f.ID).Status != Done || r.get(q.ID).Status != Done {
		t.Fatal("not done")
	}
}

func TestAheadHistoryRecordsAndForget(t *testing.T) {
	r := newRig(t)
	_ = r.reg.Add(fakesource.NewSource("other", "Other"))
	first := r.queue(QueueRequest{Ref: album("album-1")})
	r.queue(QueueRequest{Ref: album("album-2")})
	r.queue(QueueRequest{Ref: artist("artist-1")})
	r.queue(QueueRequest{Ref: source.Ref{Source: "other", Kind: source.KindAlbum, ID: "album-1"}})
	third := r.queue(QueueRequest{Ref: album("album-3"), Origin: OriginTelegram, OriginRef: OriginRef{ChatID: 1, StatusMessageID: 5, StatusIsText: true}})
	for id, want := range map[int64]int{first.ID: 0, third.ID: 2} {
		if n, err := r.svc.Ahead(bg, id); err != nil || n != want {
			t.Fatalf("ahead(%d) = %d, %v", id, n, err)
		}
	}
	if _, err := r.svc.Ahead(bg, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown ahead: %v", err)
	}
	if ref := r.get(third.ID).OriginRef; !ref.StatusIsText || ref.StatusMessageID != 5 {
		t.Fatalf("origin %+v", ref)
	}
	if _, err := r.svc.DownloadedAt(bg, album("album-9")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DownloadedAt before: %v", err)
	}
	// Records & Forget.
	rows := []Downloaded{
		{Ref: album("album-10"), Path: "qobuz/Album", Quality: "FLAC 16/44.1"},
		{Ref: source.Ref{Source: "fake", Kind: source.KindTrack, ID: "track-1"}, Path: "qobuz/Album/CD 2"},
		{Ref: album("album-11"), Path: "qobuz/Album Two"},
		{Ref: album("album-12")},
	}
	_, _ = r.svc.ImportDownloaded(bg, rows)
	_ = r.svc.RecordDownloaded(bg, Downloaded{Ref: source.Ref{Source: "fake", Kind: source.KindTrack, ID: "t-1"}, Path: "fake/List"})
	recs, err := r.svc.Records(bg)
	if err != nil || len(recs) != 4 {
		t.Fatalf("records=%d %v", len(recs), err)
	}
	if at, err := r.svc.DownloadedAt(bg, album("album-10")); err != nil || !at.Equal(r.h.Clock.Now()) {
		t.Fatalf("DownloadedAt: %v %v", at, err)
	}
	if n, err := r.svc.Forget(bg, "qobuz/Album"); err != nil || n != 2 {
		t.Fatalf("forget: %d %v", n, err)
	}
	for i, want := range []bool{false, false, true, true} {
		if got, _ := r.svc.IsDownloaded(bg, rows[i].Ref); got != want {
			t.Errorf("%s: %v want %v", rows[i].Path, got, want)
		}
	}
	if r.queue(QueueRequest{Ref: album("album-10")}).Status == Skipped {
		t.Error("forgotten album skipped")
	}
	if n, _ := r.svc.Forget(bg, "."); n != 0 {
		t.Errorf("forget root: %d", n)
	}
}

func TestAuthorsAndWorking(t *testing.T) {
	for _, d := range []Download{
		{OriginRef: OriginRef{UserID: 123, Username: "alice_tg"}}, {OriginRef: OriginRef{UserID: 123}},
		{Author: "Alice", OriginRef: OriginRef{UserID: 123, Username: "old"}}, {},
	} {
		if resp, ev := toJSON(d), d.event(""); resp.Author != ev.Author || (d.OriginRef.UserID != 0 && ev.Author == "Unknown") {
			t.Fatalf("author mismatch: %q vs %q", resp.Author, ev.Author)
		}
	}
	r := newRig(t)
	alice := identity.Account(17, "Alice")
	ctx := identity.With(bg, alice)
	d, err := r.svc.Queue(ctx, QueueRequest{Origin: OriginWeb, Ref: album("album-1")})
	if err != nil || d.AuthorID == nil || *d.AuthorID != alice.ID || d.Author != "Alice" || r.job(d.JobID).CreatedBy != alice.ID {
		t.Fatalf("author: %+v %v", d, err)
	}
	_, _ = r.h.DB.W.Exec(`INSERT INTO accounts(id,username,password_hash,user_handle,created_at) VALUES(17,'Alice','unused',x'17','2026-01-01T00:00:00.000Z')`)
	_, _ = r.h.DB.W.Exec(`DELETE FROM accounts WHERE id=17`)
	if r.get(d.ID).Author != "Alice" {
		t.Fatal("lost author after account delete")
	}
	group, err := r.svc.Queue(ctx, QueueRequest{Origin: OriginWeb, Ref: artist("artist-1")})
	if err != nil {
		t.Fatal(err)
	}
	// Working folder tracking while downloading.
	reached, release := make(chan struct{}), make(chan struct{})
	r.src.Hook = func(_ context.Context, ref source.Ref, pos int) error {
		if ref.ID == "album-1" && pos == 2 {
			close(reached)
			<-release
		}
		return nil
	}
	r.start()
	<-reached
	dir := filepath.Join(r.cfg.MusicDir, "fake")
	folder := filepath.Join(dir, "Northern Static - Low Tide Hymns")
	for p, want := range map[string]bool{
		folder: true, filepath.Join(folder, "CD 2"): true,
		dir: false, folder + " (Deluxe)": false, filepath.Join(r.cfg.MusicDir, "jazz", "Kind of Blue"): false,
	} {
		if r.svc.Busy(p) != want {
			t.Errorf("Busy(%s) != %v", p, want)
		}
	}
	r.svc.work(99, "../elsewhere")
	r.svc.work(99, "/abs")
	if r.svc.Busy(filepath.Join(filepath.Dir(r.cfg.MusicDir), "elsewhere")) || r.svc.Busy(r.cfg.MusicDir) {
		t.Fatal("outside working folder counted")
	}
	r.src.Hook = nil
	close(release)
	r.waitStatus(group.ID, Done)
	r.waitStatus(d.ID, Done)
	if r.svc.Busy(folder) {
		t.Fatal("still busy after download")
	}
	for _, child := range r.get(group.ID).Children {
		if child.AuthorID == nil || *child.AuthorID != alice.ID || child.Author != "Alice" {
			t.Fatalf("child author: %+v", child)
		}
	}
	_, _ = r.h.DB.W.Exec(`UPDATE downloads SET status='failed' WHERE id=?`, d.ID)
	bob := identity.Account(18, "Bob")
	if retried, err := r.svc.Retry(identity.With(bg, bob), d.ID, "web"); err != nil || retried.Author != "Alice" || r.job(retried.JobID).CreatedBy != bob.ID {
		t.Fatalf("retry author: %+v %v", retried, err)
	}
	if tg, err := r.svc.Queue(bg, QueueRequest{Origin: OriginTelegram, OriginRef: OriginRef{UserID: 123, Username: "tg_user"}, Ref: album("album-2")}); err != nil || tg.Author != "tg_user" {
		t.Fatalf("tg author: %+v %v", tg, err)
	}
}

func TestUnavailableMigrationUpDown(t *testing.T) {
	d := dbtest.Open(t, New())
	dbtest.DownTo(t, d, New(), 3)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.W.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string) int {
		var n int
		if err := d.W.Get(&n, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	const at = "2026-12-03T00:42:26.000Z"
	exec(`INSERT INTO downloads (id, source, kind, item_id, format, status, tracks_total, tracks_done, tracks_failed, origin, created_at)
		VALUES (1, 'applemusic', 'album', 'alb-1', 'applemusic:alac', 'partial', 3, 2, 1, 'web', ?)`, at)
	exec(`INSERT INTO download_tracks (download_id, position, disc, item_id, title, status, error)
		VALUES (1, 1, 1, 't1', 'Opening', 'done', ''), (1, 2, 1, 't2', 'Middle', 'done', ''), (1, 3, 1, 't3', 'End', 'failed', 'err')`)
	if err := db.MigrateUp(bg, d, dbtest.Discard, New()); err != nil || count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || count(`PRAGMA foreign_keys`) != 1 || count(`SELECT count(*) FROM download_tracks WHERE download_id = 1`) != 3 {
		t.Fatalf("up: %v", err)
	}
	exec(`INSERT INTO downloads (id, source, kind, item_id, format, status, tracks_total, tracks_done, tracks_failed, tracks_unavailable, origin, created_at)
		VALUES (2, 'applemusic', 'artist', 'art-1', 'applemusic:alac', 'partial', 3, 1, 0, 2, 'web', ?),
		       (3, 'applemusic', 'album', 'alb-2', 'applemusic:alac', 'partial', 3, 1, 0, 2, 'web', ?)`, at, at)
	exec(`UPDATE downloads SET parent_id = 2 WHERE id = 3`)
	exec(`INSERT INTO download_tracks (download_id, position, disc, item_id, title, status)
		VALUES (3, 1, 1, 'u1', 'Available', 'done'), (3, 2, 1, 'u2', 'Track 2', 'unavailable'), (3, 3, 1, 'u3', 'Track 3', 'unavailable')`)
	exec(`DELETE FROM downloads WHERE id = 1`)
	if count(`SELECT count(*) FROM download_tracks WHERE download_id = 1`) != 0 {
		t.Fatal("cascade failed")
	}
	dbtest.DownTo(t, d, New(), 3)
	if count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || count(`PRAGMA foreign_keys`) != 1 ||
		count(`SELECT tracks_failed FROM downloads WHERE id = 3`) != 2 ||
		count(`SELECT tracks_failed FROM downloads WHERE id = 2`) != 2 ||
		count(`SELECT count(*) FROM download_tracks WHERE download_id = 3 AND status = 'failed' AND error = 'unavailable'`) != 2 {
		t.Fatal("down check failed")
	}
	if err := db.MigrateUp(bg, d, dbtest.Discard, New()); err != nil || count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 {
		t.Fatalf("second up: %v", err)
	}
}
