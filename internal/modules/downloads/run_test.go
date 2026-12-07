package downloads

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/source"
)

type nopLog struct{}

func (nopLog) Debug(string, ...any) {}
func (nopLog) Info(string, ...any)  {}
func (nopLog) Warn(string, ...any)  {}
func (nopLog) Error(string, ...any) {}

type countingNotifier struct {
	mu    sync.Mutex
	calls []Download
}

func (n *countingNotifier) Notify(_ context.Context, d Download) error {
	n.mu.Lock()
	n.calls = append(n.calls, d)
	n.mu.Unlock()
	return nil
}

func (n *countingNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.calls)
}

type upcomingSource struct {
	id         string
	availCount atomic.Int32
	failAlbum  atomic.Bool
}

func (u *upcomingSource) ID() string                           { return u.id }
func (u *upcomingSource) Name() string                         { return "Upcoming" }
func (u *upcomingSource) Health(context.Context) source.Health { return source.Health{OK: true} }
func (u *upcomingSource) Formats() []source.Format {
	return []source.Format{{ID: u.id + ":flac", Label: "FLAC", Description: "FLAC", Default: true}}
}

func (u *upcomingSource) Item(_ context.Context, ref source.Ref) (source.Item, error) {
	if ref.Kind == source.KindArtist {
		items := []source.Item{{Ref: source.Ref{Source: u.id, Kind: source.KindAlbum, ID: "alb-1"}, Title: "Upcoming Score", Artist: "Justice"}}
		if u.failAlbum.Load() {
			items = append(items, source.Item{Ref: source.Ref{Source: u.id, Kind: source.KindAlbum, ID: "alb-fail"}, Title: "Broken Album", Artist: "Justice"})
		} else {
			items = append(items, source.Item{Ref: source.Ref{Source: u.id, Kind: source.KindAlbum, ID: "alb-done"}, Title: "Done Album", Artist: "Justice"})
		}
		return source.Item{Ref: ref, Title: "Justice", Artist: "Justice", Sections: []source.Section{{ID: "albums", Title: "Albums", Items: items}}}, nil
	}
	if ref.ID == "alb-fail" {
		return source.Item{}, errors.New("lookup failed")
	}
	if ref.ID == "alb-done" {
		return source.Item{Ref: ref, Title: "Done Album", Artist: "Justice", TrackCount: 1, Tracks: []source.Track{{ID: "d1", Position: 1, Disc: 1, Title: "Only Track"}}}, nil
	}
	n := int(u.availCount.Load())
	return source.Item{
		Ref: ref, Title: "Upcoming Score", Artist: "Justice", TrackCount: 3,
		Tracks: []source.Track{
			{ID: "t1", Position: 1, Disc: 1, Title: "Opening", Unavailable: n < 1},
			{ID: "t2", Position: 2, Disc: 1, Title: "Track 2", Unavailable: n < 2},
			{ID: "t3", Position: 3, Disc: 1, Title: "Track 3", Unavailable: n < 3},
		},
	}, nil
}

func (u *upcomingSource) Download(_ context.Context, req source.DownloadRequest, rep source.Reporter) (source.DownloadResult, error) {
	q := source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100}
	if req.Ref.ID == "alb-done" {
		folder := filepath.Join(u.id, "Justice - Done Album")
		_ = os.MkdirAll(filepath.Join(req.MusicDir, folder), 0o755)
		rel := filepath.Join(folder, "01. Only Track.flac")
		_ = os.WriteFile(filepath.Join(req.MusicDir, rel), []byte("audio"), 0o644)
		rep.Done(1, source.TrackResult{Path: rel, Quality: q, Size: 5})
		return source.DownloadResult{Folders: []string{folder}, Files: []string{rel}, Tool: "test"}, nil
	}
	n := int(u.availCount.Load())
	folder := filepath.Join(u.id, "Justice - Upcoming Score")
	_ = os.MkdirAll(filepath.Join(req.MusicDir, folder), 0o755)
	res := source.DownloadResult{Folders: []string{folder}, Tool: "test"}
	names := []string{"01. Opening.flac", "02. Track 2.flac", "03. Track 3.flac"}
	for pos := 1; pos <= 3; pos++ {
		if pos > n {
			rep.Done(pos, source.TrackResult{Unavailable: true})
			continue
		}
		rel := filepath.Join(folder, names[pos-1])
		full := filepath.Join(req.MusicDir, rel)
		_, err := os.Stat(full)
		skipped := err == nil
		if !skipped {
			_ = os.WriteFile(full, []byte("audio"), 0o644)
		}
		res.Files = append(res.Files, rel)
		rep.Done(pos, source.TrackResult{Path: rel, Quality: q, Size: 5, Skipped: skipped})
	}
	return res, nil
}

func TestProgressAndCutOff(t *testing.T) {
	r := newRig(t)
	d := r.queue(QueueRequest{Ref: album("album-1")})
	events, stopEvents := r.hub.Subscribe(Topic)
	p := newProgress(bg, r.svc, d, nil, nopLog{})
	var writes atomic.Int32
	store := p.write
	p.write = func(ctx context.Context, s snapshot) error { writes.Add(1); return store(ctx, s) }
	tick := make(chan time.Time)
	stop := p.run(bg, tick)
	p.Plan([]source.Track{{ID: "a", Position: 1, Title: "One"}, {ID: "b", Position: 2, Title: "Two"}})
	for i := range 20 {
		p.Start(1)
		p.Progress(1, int64(i*100))
	}
	p.Done(1, source.TrackResult{Path: "fake/x/01.flac", Size: 5000, Quality: source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 96000}})
	if writes.Load() != 0 {
		t.Fatal("wrote before tick")
	}
	tick <- time.Time{}
	tick <- time.Time{}
	h := r.get(d.ID)
	if writes.Load() != 1 || h.TracksDone != 1 || h.TracksTotal != 2 || h.Bytes != 5000 || h.Tracks[0].BitDepth != 24 || h.Tracks[1].Status != "pending" {
		t.Fatalf("writes=%d stored=%+v", writes.Load(), h)
	}
	p.Start(2)
	if err := stop(); err != nil || writes.Load() != 2 || r.get(d.ID).Tracks[1].Status != "running" {
		t.Fatalf("stop: %v writes=%d", err, writes.Load())
	}
	stopEvents()
	var got []Event
	for e := range events {
		got = append(got, e.Data.(Event))
	}
	if len(got) != 43 || got[42].Current != "Two" || got[42].TracksDone != 1 {
		t.Fatalf("events=%d last=%+v", len(got), got[len(got)-1])
	}
	// Failure before cancel stays; cutOff puts running track back to pending.
	ctx, cancel := context.WithCancel(bg)
	p2 := newProgress(ctx, r.svc, d, nil, nopLog{})
	p2.Plan([]source.Track{{ID: "a", Position: 1, Title: "One"}, {ID: "b", Position: 2, Title: "Two"}, {ID: "c", Position: 3, Title: "Three"}})
	p2.Done(1, source.TrackResult{Err: errors.New("no such file")})
	p2.Start(2)
	cancel()
	p2.Done(1, source.TrackResult{Err: context.Canceled})
	p2.Done(3, source.TrackResult{Err: context.Canceled})
	p2.cutOff()
	if p2.d.TracksFailed != 1 || p2.tracks[1].Status != "failed" || p2.tracks[2].Status != "pending" || !p2.dirty[2] || p2.tracks[3].Status != "pending" {
		t.Fatalf("cutOff: %+v", p2.tracks)
	}
}

func TestFinishOutcomesAndUpcoming(t *testing.T) {
	t.Run("done, partial, failed", func(t *testing.T) {
		r := newRig(t)
		r.start()
		d := r.queue(QueueRequest{Ref: album("album-1")})
		pf := r.queue(QueueRequest{Ref: album("album-6-fail")})
		miss := r.queue(QueueRequest{Ref: album("missing-7")})
		r.h.Drain()
		det := r.get(d.ID)
		if det.Status != Done || det.TracksDone != 3 || det.Bytes != 3*1024 || det.Title != "Low Tide Hymns" ||
			det.ProvenancePath != "fake/Northern Static - Low Tide Hymns/shelf.txt" || r.job(d.JobID).State != jobs.Succeeded {
			t.Fatalf("done: %+v", det.Download)
		}
		for _, tr := range det.Tracks {
			if tr.Status != "done" || tr.Path == "" || tr.Codec != "flac" || tr.SampleRate != 96000 || tr.ISRC == "" {
				t.Fatalf("track: %+v", tr)
			}
		}
		if recs, err := r.svc.Records(bg); err != nil || len(recs) != 1 || recs[0].Quality != "FLAC 24/96" || recs[0].DownloadID != d.ID {
			t.Fatalf("records: %+v %v", recs, err)
		}
		if txt, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, det.ProvenancePath)); err != nil || !strings.Contains(string(txt), "Delivered: FLAC 24-bit 96 kHz\n") {
			t.Fatalf("shelf.txt: %v", err)
		}
		if fi, _ := os.Stat(filepath.Join(r.cfg.MusicDir, det.ProvenancePath)); fi.Mode().Perm() != 0o644 {
			t.Fatalf("mode %v", fi.Mode().Perm())
		}
		pdet := r.get(pf.ID)
		if pdet.Status != Partial || pdet.TracksDone != 2 || pdet.TracksFailed != 1 || pdet.Tracks[1].Error != "fake failure" {
			t.Fatalf("partial: %+v", pdet.Download)
		}
		if txt, _ := os.ReadFile(filepath.Join(r.cfg.MusicDir, pdet.ProvenancePath)); !strings.Contains(string(txt), "  2  Undertow  track album-6-fail-t2  ISRC XX0000000002  failed\n") {
			t.Fatalf("partial shelf.txt:\n%s", txt)
		}
		if mdet := r.get(miss.ID); mdet.Status != Failed || mdet.Error != "Fake has no such item" {
			t.Fatalf("missing: %+v", mdet.Download)
		}
		// Failed without files writes no shelf.txt or downloaded_items.
		r2 := newRig(t)
		r2.src.Hook = func(context.Context, source.Ref, int) error { return errors.New("the CDN refused") }
		r2.start()
		fd := r2.queue(QueueRequest{Ref: album("album-1")})
		r2.h.Drain()
		if fdet := r2.get(fd.ID); fdet.Status != Failed || fdet.Error != "Download failed: the CDN refused" || fdet.TracksFailed != 3 || fdet.ProvenancePath != "" || r2.count(`SELECT count(*) FROM downloaded_items`) != 0 {
			t.Fatalf("failed: %+v", fdet.Download)
		}
	})
	t.Run("unavailable tracks and collection parent", func(t *testing.T) {
		r := newRig(t)
		up := &upcomingSource{id: "upcoming"}
		up.availCount.Store(1)
		_ = r.reg.Add(up)
		r.start()
		ref := source.Ref{Source: "upcoming", Kind: source.KindAlbum, ID: "alb-1"}
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		det := r.get(d.ID)
		if det.Status != Partial || det.TracksDone != 1 || det.TracksFailed != 0 || det.TracksUnavailable != 2 || det.Error != "" || det.Tracks[1].Status != "unavailable" || r.count(`SELECT count(*) FROM downloaded_items`) != 0 {
			t.Fatalf("upcoming 1: %+v", det)
		}
		if st, _ := r.svc.Statuses(bg, []source.Ref{ref}); st[ref].State != "partial" || st[ref].TracksUnavailable != 2 || st[ref].Error != "" {
			t.Fatalf("status: %+v", st[ref])
		}
		// Track 2 releases: fresh queue runs again instead of skipping.
		up.availCount.Store(2)
		d2 := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		if det2 := r.get(d2.ID); d2.Status == Skipped || det2.Status != Partial || det2.TracksDone != 2 || det2.TracksUnavailable != 1 || det2.Tracks[0].Status != "skipped" || det2.Tracks[1].Status != "done" || r.count(`SELECT count(*) FROM downloaded_items`) != 0 {
			t.Fatalf("upcoming 2: %+v", det2)
		}
		// Track 3 releases: retry completes and appends block.
		up.availCount.Store(3)
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		det = r.get(d.ID)
		txt, _ := os.ReadFile(filepath.Join(r.cfg.MusicDir, det.ProvenancePath))
		if det.Status != Done || det.TracksDone != 3 || det.TracksUnavailable != 0 || r.count(`SELECT count(*) FROM downloaded_items`) != 1 ||
			strings.Count(string(txt), "Music Shelf download 1\n") != 2 || !strings.Contains(string(txt), "  3  03. Track 3.flac  track t3  FLAC 16/44.1  done\n") {
			t.Fatalf("upcoming 3: %+v\n%s", det.Download, txt)
		}
		// Parent collection with incomplete vs failed child.
		r2 := newRig(t)
		up2 := &upcomingSource{id: "upcoming"}
		up2.availCount.Store(1)
		_ = r2.reg.Add(up2)
		r2.start()
		a1 := r2.queue(QueueRequest{Ref: source.Ref{Source: "upcoming", Kind: source.KindArtist, ID: "art-1"}})
		r2.h.Drain()
		if det := r2.get(a1.ID); det.Status != Partial || det.TracksDone != 2 || det.TracksFailed != 0 || det.TracksUnavailable != 2 || det.Error != "" {
			t.Fatalf("incomplete artist: %+v", det.Download)
		}
		up2.failAlbum.Store(true)
		a2Ref := source.Ref{Source: "upcoming", Kind: source.KindArtist, ID: "art-2"}
		a2 := r2.queue(QueueRequest{Ref: a2Ref})
		r2.h.Drain()
		if det := r2.get(a2.ID); det.Status != Partial || det.TracksUnavailable != 2 || det.TracksFailed != 0 || det.Error != "1 album failed" {
			t.Fatalf("failed child artist: %+v", det.Download)
		}
		if st, _ := r2.svc.Statuses(bg, []source.Ref{a2Ref}); st[a2Ref].Error != "1 album failed" {
			t.Fatalf("catalog status: %+v", st[a2Ref])
		}
	})
}

func TestCancelRetryAndRestart(t *testing.T) {
	t.Run("cancel queued and running", func(t *testing.T) {
		r := newRig(t)
		var ran atomic.Int32
		r.src.Hook = func(context.Context, source.Ref, int) error { ran.Add(1); return nil }
		d := r.queue(QueueRequest{Ref: album("album-1")})
		if rec := r.do("POST", "/api/downloads/1/cancel", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"canceled"`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		r.start()
		r.h.Drain()
		if ran.Load() != 0 || r.get(d.ID).Status != Canceled || !errors.Is(r.svc.Cancel(bg, d.ID, "web"), ErrNotActive) || r.do("POST", "/api/downloads/1/cancel", nil).Code != 409 {
			t.Fatal("queued cancel")
		}
		// Cancel running via Hook and via AfterStart.
		for _, afterStart := range []bool{false, true} {
			r2 := newRig(t)
			reached := make(chan struct{})
			fn := func(ctx context.Context, _ source.Ref, pos int) error {
				if pos != 2 {
					return nil
				}
				close(reached)
				<-ctx.Done()
				return ctx.Err()
			}
			if afterStart {
				r2.src.AfterStart = fn
			} else {
				r2.src.Hook = fn
			}
			r2.start()
			d := r2.queue(QueueRequest{Ref: album("album-1")})
			<-reached
			_ = r2.svc.Cancel(bg, d.ID, "web")
			r2.waitStatus(d.ID, Canceled)
			r2.h.Drain()
			det := r2.get(d.ID)
			if det.Tracks[0].Status != "done" || det.Tracks[1].Status != "pending" || det.TracksFailed != 0 || r2.job(d.JobID).CancelRequestedBy != "web" {
				t.Fatalf("afterStart=%v: %+v", afterStart, det)
			}
		}
	})
	t.Run("retry and resume after restart", func(t *testing.T) {
		r := newRig(t)
		var fail atomic.Bool
		fail.Store(true)
		r.src.Hook = func(context.Context, source.Ref, int) error {
			if fail.Load() {
				return errors.New("network down")
			}
			return nil
		}
		r.start()
		d := r.queue(QueueRequest{Ref: album("album-1")})
		r.h.Drain()
		oldJob := d.JobID
		fail.Store(false)
		if rec := r.do("POST", "/api/downloads/1/retry", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"queued"`) {
			t.Fatalf("retry: %d %s", rec.Code, rec.Body)
		}
		r.h.Drain()
		det := r.get(d.ID)
		old, _ := r.h.Sys.LogAfter(bg, oldJob, 0, 100)
		found := false
		for _, l := range old {
			found = found || strings.Contains(l.Text, "network down")
		}
		if det.Status != Done || det.JobID == oldJob || !found || !errors.Is(func() error { _, err := r.svc.Retry(bg, d.ID, "web"); return err }(), ErrNotRetryable) ||
			r.do("POST", "/api/downloads/1/retry", nil).Code != 409 || r.do("POST", "/api/downloads/99/retry", nil).Code != 404 {
			t.Fatalf("retry check failed: %+v", det.Download)
		}
		// Resume after restart.
		r2 := newRig(t)
		var hold atomic.Bool
		hold.Store(true)
		reached := make(chan struct{}, 1)
		r2.src.Hook = func(ctx context.Context, _ source.Ref, pos int) error {
			if pos == 2 && hold.Load() {
				reached <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		r2.start()
		rd := r2.queue(QueueRequest{Ref: album("album-1")})
		<-reached
		hold.Store(false)
		r2.restart()
		r2.h.Drain()
		rdet := r2.get(rd.ID)
		lines, _ := r2.h.Sys.LogAfter(bg, rd.JobID, 0, 500)
		var texts []string
		for _, l := range lines {
			texts = append(texts, l.Text)
		}
		if rdet.Status != Done || rdet.Tracks[0].Status != "skipped" || rdet.Tracks[1].Status != "done" ||
			r2.src.ItemCalls() != 1 || !strings.Contains(strings.Join(texts, "\n"), "Interrupted by restart") || r2.job(rd.JobID).Attempt != 1 {
			t.Fatalf("restart: %+v calls=%d", rdet, r2.src.ItemCalls())
		}
	})
}

func TestCollectionsAndNotify(t *testing.T) {
	t.Run("artist expand, empty, missing, partial+retry", func(t *testing.T) {
		r := newRig(t)
		r.start()
		d := r.queue(QueueRequest{Ref: artist("artist-1"), Format: "fake:mp3"})
		empty := r.queue(QueueRequest{Ref: artist("artist-3-empty")})
		miss := r.queue(QueueRequest{Ref: artist("missing-artist")})
		r.h.Drain()
		det := r.get(d.ID)
		if det.Status != Done || len(det.Children) != 2 || det.TracksTotal != 6 || det.TracksDone != 6 || det.Bytes != 6*1024 || det.ProvenancePath != "" || r.count(`SELECT count(*) FROM downloaded_items`) != 2 {
			t.Fatalf("artist: %+v", det)
		}
		if r.job(det.Children[0].JobID).CreatedBy != "job:"+strconv.FormatInt(d.JobID, 10) {
			t.Fatalf("child created_by")
		}
		if list, _ := r.svc.List(bg, Filter{}); len(list) != 3 {
			t.Fatalf("list includes children: %d", len(list))
		}
		if ed := r.get(empty.ID); ed.Status != Done || ed.Error != "nothing to download" {
			t.Fatalf("empty artist: %+v", ed.Download)
		}
		if md := r.get(miss.ID); md.Status != Failed || md.Error != "Fake has no such item" {
			t.Fatalf("missing artist: %+v", md.Download)
		}
		// Partial parent follows children & retries failed child.
		r2 := newRig(t)
		g := newGate()
		r2.src.Hook = func(ctx context.Context, ref source.Ref, pos int) error {
			if ref.ID == "pa-a1" && pos == 1 {
				return g.wait(ctx)
			}
			if ref.ID == "pa-a2" {
				return errors.New("refused")
			}
			return nil
		}
		r2.start()
		pa := r2.queue(QueueRequest{Ref: artist("pa")})
		g.waitReached(t)
		if cur := r2.get(pa.ID); cur.Status != Running || len(cur.Children) != 2 || cur.TracksTotal != 3 {
			t.Fatalf("mid-run: %+v", cur.Download)
		}
		close(g.release)
		r2.h.Drain()
		if cur := r2.get(pa.ID); cur.Status != Partial || cur.TracksDone != 3 || cur.TracksFailed != 3 || cur.Children[0].Status != Done || cur.Children[1].Status != Failed {
			t.Fatalf("partial parent: %+v", cur)
		}
		r2.src.Hook = nil
		if rd, err := r2.svc.Retry(bg, pa.ID, "web"); err != nil || rd.Status != Running {
			t.Fatalf("retry parent: %+v %v", rd, err)
		}
		r2.h.Drain()
		if cur := r2.get(pa.ID); cur.Status != Done || cur.TracksDone != 6 {
			t.Fatalf("after retry: %+v", cur.Download)
		}
		if _, err := r2.svc.Retry(bg, r2.get(pa.ID).Children[0].ID, "web"); !errors.Is(err, ErrNotRetryable) {
			t.Fatalf("child retry: %v", err)
		}
	})
	t.Run("notify once and on cancel", func(t *testing.T) {
		r := newRig(t)
		n := &countingNotifier{}
		r.svc.SetNotifier(n)
		r.start()
		d := r.queue(QueueRequest{Ref: album("album-1"), Origin: OriginTelegram, OriginRef: OriginRef{ChatID: 1, UserID: 2}})
		web := r.queue(QueueRequest{Ref: album("album-2")})
		r.h.Drain()
		if n.count() != 1 || n.calls[0].ID != d.ID || !r.get(d.ID).Notified || r.get(web.ID).Notified {
			t.Fatalf("calls %+v", n.calls)
		}
		r.restart()
		r.svc.SetNotifier(n)
		_, _ = r.h.Sys.EnqueueNow(bg, jobs.Request{Type: NotifyJobType, Payload: payload{DownloadID: d.ID}, CreatedBy: "cli"})
		r.h.Drain()
		if n.count() != 1 {
			t.Fatalf("notified twice: %d", n.count())
		}
		r.src.Hook = func(ctx context.Context, _ source.Ref, _ int) error { <-ctx.Done(); return ctx.Err() }
		c := r.queue(QueueRequest{Ref: album("album-3"), Origin: OriginTelegram, OriginRef: OriginRef{ChatID: 1, UserID: 2}})
		r.h.WaitFor("running", func() bool { return r.get(c.ID).Status == Running })
		_ = r.svc.Cancel(bg, c.ID, "telegram:2")
		r.h.Drain()
		if n.count() != 2 || n.calls[1].ID != c.ID || n.calls[1].Status != Canceled {
			t.Fatalf("cancel notify: %+v", n.calls)
		}
	})
}
