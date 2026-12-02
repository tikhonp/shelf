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

func TestProgressThrottled(t *testing.T) {
	r := newRig(t)
	d := r.queue(QueueRequest{Ref: album("album-1")})
	// Fewer events than the hub buffers, so the test needn't read them as
	// they come.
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
	if n := writes.Load(); n != 0 {
		t.Fatalf("%d writes before the first tick", n)
	}
	tick <- time.Time{} // a second passes
	tick <- time.Time{} // and another, with nothing new
	h := r.get(d.ID)
	if n := writes.Load(); n != 1 {
		t.Fatalf("%d writes, want one per second with changes", n)
	}
	if h.TracksDone != 1 || h.TracksTotal != 2 || h.Bytes != 5000 || len(h.Tracks) != 2 || h.Tracks[0].Path != "fake/x/01.flac" ||
		h.Tracks[0].BitDepth != 24 || h.Tracks[1].Status != "pending" {
		t.Fatalf("stored %+v", h)
	}
	p.Start(2)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := writes.Load(); n != 2 {
		t.Fatalf("%d writes: stop must write the last state", n)
	}
	if st := r.get(d.ID).Tracks[1].Status; st != "running" {
		t.Fatalf("track 2 is %s", st)
	}
	// Every change reached the hub: the plan, 20 starts, 20 byte counts,
	// the end of track 1 and the start of track 2.
	stopEvents()
	var got []Event
	for e := range events {
		got = append(got, e.Data.(Event))
	}
	if len(got) != 43 {
		t.Fatalf("%d events", len(got))
	}
	if last := got[42]; last.Current != "Two" || last.TracksDone != 1 || last.ID != d.ID {
		t.Fatalf("last event %+v", last)
	}
}

func TestFinishDone(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Done || det.TracksDone != 3 || det.TracksTotal != 3 || det.TracksFailed != 0 || det.Bytes != 3*1024 ||
		det.Title != "Low Tide Hymns" || det.Artist != "Northern Static" || det.CoverURL == "" || det.StartedAt.IsZero() ||
		det.FinishedAt.IsZero() || det.Folder != "fake/Northern Static - Low Tide Hymns" ||
		det.ProvenancePath != "fake/Northern Static - Low Tide Hymns/shelf.txt" {
		t.Fatalf("%+v", det.Download)
	}
	for _, tr := range det.Tracks {
		if tr.Status != "done" || tr.Path == "" || tr.Codec != "flac" || tr.SampleRate != 96000 || tr.ISRC == "" {
			t.Fatalf("%+v", tr)
		}
	}
	var item struct {
		DownloadID int64  `db:"download_id"`
		Quality    string `db:"quality"`
		Path       string `db:"path"`
		Imported   bool   `db:"imported"`
	}
	if err := r.h.DB.R.Get(&item, `SELECT download_id, quality, path, imported FROM downloaded_items WHERE source = 'fake' AND kind = 'album' AND item_id = 'album-1'`); err != nil {
		t.Fatal(err)
	}
	if item.DownloadID != d.ID || item.Quality != "FLAC 24/96" || item.Path != det.Folder || item.Imported {
		t.Fatalf("%+v", item)
	}
	recs, err := r.svc.Records(bg)
	if err != nil || len(recs) != 1 {
		t.Fatalf("records %+v: %v", recs, err)
	}
	if rec := recs[0]; rec.Ref != album("album-1") || rec.DownloadID != d.ID || rec.Path != det.Folder ||
		rec.Quality != "FLAC 24/96" || rec.Imported || rec.At.IsZero() {
		t.Fatalf("record %+v", rec)
	}
	txt, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, det.ProvenancePath))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(txt), "Music Shelf download 1\n") || !strings.Contains(string(txt), "Delivered: FLAC 24-bit 96 kHz\n") {
		t.Fatalf("shelf.txt:\n%s", txt)
	}
	if fi, _ := os.Stat(filepath.Join(r.cfg.MusicDir, det.ProvenancePath)); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if st := r.job(d.JobID).State; st != jobs.Succeeded {
		t.Fatalf("job %s", st)
	}
}

func TestFinishPartial(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-6-fail")})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Partial || det.TracksDone != 2 || det.TracksFailed != 1 || det.Tracks[1].Status != "failed" ||
		det.Tracks[1].Error != "fake failure" {
		t.Fatalf("%+v %+v", det.Download, det.Tracks)
	}
	txt, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, det.ProvenancePath))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(txt), "  2  Undertow  track album-6-fail-t2  ISRC XX0000000002  failed\n") {
		t.Fatalf("shelf.txt:\n%s", txt)
	}
	if n := r.count(`SELECT count(*) FROM downloaded_items`); n != 0 {
		t.Fatal("a partial download was recorded as downloaded")
	}
}

type upcomingSource struct {
	id         string
	availCount atomic.Int32 // how many of 3 tracks are available (1..3)
	failAlbum  atomic.Bool  // makes alb-fail fail during Item()
}

func (u *upcomingSource) ID() string                           { return u.id }
func (u *upcomingSource) Name() string                         { return "Upcoming" }
func (u *upcomingSource) Health(context.Context) source.Health { return source.Health{OK: true} }
func (u *upcomingSource) Formats() []source.Format {
	return []source.Format{{ID: u.id + ":flac", Label: "FLAC", Description: "FLAC", Default: true}}
}
func (u *upcomingSource) Item(_ context.Context, ref source.Ref) (source.Item, error) {
	if ref.Kind == source.KindArtist {
		items := []source.Item{
			{Ref: source.Ref{Source: u.id, Kind: source.KindAlbum, ID: "alb-1"}, Title: "Upcoming Score", Artist: "Justice"},
		}
		if u.failAlbum.Load() {
			items = append(items, source.Item{Ref: source.Ref{Source: u.id, Kind: source.KindAlbum, ID: "alb-fail"}, Title: "Broken Album", Artist: "Justice"})
		} else {
			items = append(items, source.Item{Ref: source.Ref{Source: u.id, Kind: source.KindAlbum, ID: "alb-done"}, Title: "Done Album", Artist: "Justice"})
		}
		return source.Item{
			Ref: ref, Title: "Justice", Artist: "Justice",
			Sections: []source.Section{{ID: "albums", Title: "Albums", Items: items}},
		}, nil
	}
	if ref.ID == "alb-fail" {
		return source.Item{}, errors.New("lookup failed")
	}
	if ref.ID == "alb-done" {
		return source.Item{
			Ref: ref, Title: "Done Album", Artist: "Justice", TrackCount: 1,
			Tracks: []source.Track{{ID: "d1", Position: 1, Disc: 1, Title: "Only Track"}},
		}, nil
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
	if req.Ref.ID == "alb-done" {
		folder := filepath.Join(u.id, "Justice - Done Album")
		abs := filepath.Join(req.MusicDir, folder)
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return source.DownloadResult{}, err
		}
		rel := filepath.Join(folder, "01. Only Track.flac")
		if err := os.WriteFile(filepath.Join(req.MusicDir, rel), []byte("audio"), 0o644); err != nil {
			return source.DownloadResult{}, err
		}
		rep.Done(1, source.TrackResult{Path: rel, Quality: source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100}, Size: 5})
		return source.DownloadResult{Folders: []string{folder}, Files: []string{rel}, Tool: "test"}, nil
	}
	n := int(u.availCount.Load())
	folder := filepath.Join(u.id, "Justice - Upcoming Score")
	abs := filepath.Join(req.MusicDir, folder)
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return source.DownloadResult{}, err
	}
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
			if err := os.WriteFile(full, []byte("audio"), 0o644); err != nil {
				return res, err
			}
		}
		res.Files = append(res.Files, rel)
		rep.Done(pos, source.TrackResult{Path: rel, Quality: source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100}, Size: 5, Skipped: skipped})
	}
	return res, nil
}

func TestFinishUnavailableAndRetryWhenReleased(t *testing.T) {
	r := newRig(t)
	up := &upcomingSource{id: "upcoming"}
	up.availCount.Store(1)
	if err := r.reg.Add(up); err != nil {
		t.Fatal(err)
	}
	r.start()
	ref := source.Ref{Source: "upcoming", Kind: source.KindAlbum, ID: "alb-1"}
	d := r.queue(QueueRequest{Ref: ref})
	r.h.Drain()

	det := r.get(d.ID)
	if det.Status != Partial || det.TracksDone != 1 || det.TracksFailed != 0 || det.TracksUnavailable != 2 || det.Error != "" {
		t.Fatalf("%+v", det.Download)
	}
	if det.Tracks[0].Status != "done" || det.Tracks[1].Status != "unavailable" || det.Tracks[1].Error != "" || det.Tracks[2].Status != "unavailable" {
		t.Fatalf("%+v", det.Tracks)
	}
	if n := r.count(`SELECT count(*) FROM downloaded_items`); n != 0 {
		t.Fatal("an incomplete album was recorded in downloaded_items")
	}
	st, err := r.svc.Statuses(bg, []source.Ref{ref})
	if err != nil {
		t.Fatal(err)
	}
	if s := st[ref]; s.State != "partial" || s.TracksDone != 1 || s.TracksTotal != 3 || s.TracksFailed != 0 || s.TracksUnavailable != 2 || s.Error != "" {
		t.Fatalf("status %+v", s)
	}

	// Track 2 releases: a fresh Queue (without Force) runs again instead of
	// skipping, keeps track 1 skipped, fetches track 2, and remains partial.
	up.availCount.Store(2)
	d2 := r.queue(QueueRequest{Ref: ref})
	if d2.Status == Skipped {
		t.Fatal("fresh queue after incomplete download was skipped")
	}
	r.h.Drain()
	det2 := r.get(d2.ID)
	if det2.Status != Partial || det2.TracksDone != 2 || det2.TracksFailed != 0 || det2.TracksUnavailable != 1 {
		t.Fatalf("partial->partial: %+v", det2.Download)
	}
	if det2.Tracks[0].Status != "skipped" || det2.Tracks[1].Status != "done" || det2.Tracks[2].Status != "unavailable" {
		t.Fatalf("tracks after fresh queue: %+v", det2.Tracks)
	}
	if n := r.count(`SELECT count(*) FROM downloaded_items`); n != 0 {
		t.Fatal("partial->partial was recorded in downloaded_items")
	}

	// Track 3 releases: retrying download 1 within the same clock second still
	// completes, records downloaded_items, and appends an updated block to shelf.txt.
	up.availCount.Store(3)
	if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
		t.Fatal(err)
	}
	r.h.Drain()

	det = r.get(d.ID)
	if det.Status != Done || det.TracksDone != 3 || det.TracksFailed != 0 || det.TracksUnavailable != 0 {
		t.Fatalf("after retry: %+v", det.Download)
	}
	if det.Tracks[0].Status != "skipped" || det.Tracks[1].Status != "skipped" || det.Tracks[2].Status != "done" {
		t.Fatalf("tracks after retry: %+v", det.Tracks)
	}
	if n := r.count(`SELECT count(*) FROM downloaded_items`); n != 1 {
		t.Fatalf("downloaded_items=%d, want 1", n)
	}
	st, err = r.svc.Statuses(bg, []source.Ref{ref})
	if err != nil {
		t.Fatal(err)
	}
	if st[ref].State != "in_library" {
		t.Fatalf("status after done: %+v", st[ref])
	}
	txt, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, det.ProvenancePath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(txt), "Music Shelf download 1\n") != 2 || strings.Count(string(txt), "Music Shelf download 2\n") != 1 ||
		!strings.Contains(string(txt), "  3  Track 3  track t3  unavailable\n") ||
		!strings.Contains(string(txt), "  3  03. Track 3.flac  track t3  FLAC 16/44.1  done\n") {
		t.Fatalf("shelf.txt:\n%s", txt)
	}
}

func TestCollectionParentUnavailableVsFailedChild(t *testing.T) {
	// Done child + incomplete child: parent is Partial with TracksUnavailable > 0,
	// TracksFailed == 0, and no error.
	r := newRig(t)
	up := &upcomingSource{id: "upcoming"}
	up.availCount.Store(1)
	if err := r.reg.Add(up); err != nil {
		t.Fatal(err)
	}
	r.start()
	artRef := source.Ref{Source: "upcoming", Kind: source.KindArtist, ID: "art-1"}
	d := r.queue(QueueRequest{Ref: artRef})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Partial || det.TracksDone != 2 || det.TracksFailed != 0 || det.TracksUnavailable != 2 || det.Error != "" {
		t.Fatalf("incomplete artist: %+v", det.Download)
	}

	// Incomplete child + child that failed during resolve (0 tracks failed):
	// parent records an error so UI/Telegram/catalog do not call it Incomplete.
	up.failAlbum.Store(true)
	d2 := r.queue(QueueRequest{Ref: source.Ref{Source: "upcoming", Kind: source.KindArtist, ID: "art-2"}})
	r.h.Drain()
	det2 := r.get(d2.ID)
	if det2.Status != Partial || det2.TracksUnavailable != 2 || det2.TracksFailed != 0 || det2.Error != "1 album failed" {
		t.Fatalf("artist with failed child: %+v", det2.Download)
	}
	st, err := r.svc.Statuses(bg, []source.Ref{{Source: "upcoming", Kind: source.KindArtist, ID: "art-2"}})
	if err != nil {
		t.Fatal(err)
	}
	if s := st[source.Ref{Source: "upcoming", Kind: source.KindArtist, ID: "art-2"}]; s.Error != "1 album failed" {
		t.Fatalf("catalog status for artist with failed child: %+v", s)
	}
}

func TestFinishFailedWithoutFiles(t *testing.T) {
	r := newRig(t)
	r.src.Hook = func(context.Context, source.Ref, int) error { return errors.New("the CDN refused") }
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Failed || det.Error != "Download failed: the CDN refused" || det.TracksFailed != 3 || det.ProvenancePath != "" {
		t.Fatalf("%+v", det.Download)
	}
	if _, err := os.Stat(filepath.Join(r.cfg.MusicDir, "fake", "Northern Static - Low Tide Hymns", ProvenanceFile)); !os.IsNotExist(err) {
		t.Fatalf("shelf.txt written: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM downloaded_items`); n != 0 {
		t.Fatal("a failed download was recorded as downloaded")
	}
	// A lookup that fails ends the same way.
	d = r.queue(QueueRequest{Ref: album("missing-7")})
	r.h.Drain()
	if det := r.get(d.ID); det.Status != Failed || det.Error != "Fake has no such item" {
		t.Fatalf("%+v", det.Download)
	}
}

func TestCancelQueued(t *testing.T) {
	r := newRig(t)
	var ran atomic.Int32
	r.src.Hook = func(context.Context, source.Ref, int) error { ran.Add(1); return nil }
	d := r.queue(QueueRequest{Ref: album("album-1")})
	if rec := r.do("POST", "/api/downloads/1/cancel", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"canceled"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if st := r.job(d.JobID).State; st != jobs.Cancelled {
		t.Fatalf("job %s", st)
	}
	r.start()
	r.h.Drain()
	if ran.Load() != 0 || r.get(d.ID).Status != Canceled {
		t.Fatalf("ran %d, status %s", ran.Load(), r.get(d.ID).Status)
	}
	if err := r.svc.Cancel(bg, d.ID, "web"); !errors.Is(err, ErrNotActive) {
		t.Fatalf("second cancel: %v", err)
	}
	if rec := r.do("POST", "/api/downloads/1/cancel", nil); rec.Code != 409 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestCancelRunning(t *testing.T) {
	r := newRig(t)
	reached := make(chan struct{})
	var cause atomic.Value
	r.src.Hook = func(ctx context.Context, _ source.Ref, pos int) error {
		if pos != 2 {
			return nil
		}
		close(reached)
		<-ctx.Done()
		cause.Store(ctx.Err())
		return ctx.Err()
	}
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	<-reached
	if err := r.svc.Cancel(bg, d.ID, "web"); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(d.ID, Canceled)
	r.h.Drain()
	if err, _ := cause.Load().(error); !errors.Is(err, context.Canceled) {
		t.Fatalf("the source's context ended with %v", err)
	}
	det := r.get(d.ID)
	if det.Tracks[0].Status != "done" || det.FinishedAt.IsZero() {
		t.Fatalf("%+v", det)
	}
	// The source ended the other tracks as failed, but none of them failed.
	if det.TracksDone != 1 || det.TracksFailed != 0 || det.Tracks[1].Status != "pending" || det.Tracks[1].Error != "" {
		t.Fatalf("%+v", det)
	}
	if j := r.job(d.JobID); j.State != jobs.Cancelled || j.CancelRequestedBy != "web" {
		t.Fatalf("%+v", j)
	}
}

func TestFailureBeforeACancelStays(t *testing.T) {
	r := newRig(t)
	d := r.queue(QueueRequest{Ref: album("album-1")})
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	p := newProgress(ctx, r.svc, d, nil, nopLog{})
	p.Plan([]source.Track{{ID: "a", Position: 1, Title: "One"}, {ID: "b", Position: 2, Title: "Two"}})
	p.Done(1, source.TrackResult{Err: errors.New("no such file")})
	cancel()
	p.Done(1, source.TrackResult{Err: context.Canceled})
	p.Done(2, source.TrackResult{Err: context.Canceled})
	if p.d.TracksFailed != 1 || p.tracks[1].Status != "failed" || p.tracks[2].Status != "pending" {
		t.Fatalf("%+v, %+v, %+v", p.d, p.tracks[1], p.tracks[2])
	}
}

func TestCutOffTrackGoesBackToPending(t *testing.T) {
	r := newRig(t)
	d := r.queue(QueueRequest{Ref: album("album-1")})
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	p := newProgress(ctx, r.svc, d, nil, nopLog{})
	p.Plan([]source.Track{{ID: "a", Position: 1, Title: "One"}, {ID: "b", Position: 2, Title: "Two"}, {ID: "c", Position: 3, Title: "Three"}})
	p.Start(1)
	p.Done(1, source.TrackResult{})
	p.Start(2)
	cancel()
	p.cutOff()
	if p.tracks[1].Status != "done" || p.tracks[2].Status != "pending" || p.tracks[3].Status != "pending" {
		t.Fatalf("%+v, %+v, %+v", p.tracks[1], p.tracks[2], p.tracks[3])
	}
	if !p.dirty[2] {
		t.Fatal("the track's new status would never reach the database")
	}
}

// amdl dies with its context, so the track it was on never reaches Done. The
// fake's -slow albums stop the same way.
func TestCancelLeavesNoTrackRunning(t *testing.T) {
	r := newRig(t)
	reached := make(chan struct{})
	r.src.Hook = func(_ context.Context, _ source.Ref, pos int) error {
		if pos == 2 {
			close(reached)
		}
		return nil
	}
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-4-slow")})
	<-reached
	if err := r.svc.Cancel(bg, d.ID, "web"); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(d.ID, Canceled)
	r.h.Drain()
	det := r.get(d.ID)
	if det.Tracks[0].Status != "done" || det.Tracks[1].Status != "pending" || det.TracksFailed != 0 {
		t.Fatalf("%+v", det)
	}
}

func TestRetryFailed(t *testing.T) {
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
	if st := r.get(d.ID).Status; st != Failed {
		t.Fatalf("status %s", st)
	}
	oldJob := d.JobID
	fail.Store(false)
	rec := r.do("POST", "/api/downloads/1/retry", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"queued"`) || !strings.Contains(rec.Body.String(), `"error":""`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Done || det.JobID == oldJob || det.TracksDone != 3 {
		t.Fatalf("%+v", det.Download)
	}
	old, err := r.h.Sys.LogAfter(bg, oldJob, 0, 100)
	if err != nil || len(old) == 0 {
		t.Fatalf("the old job's log is gone: %v", err)
	}
	found := false
	for _, l := range old {
		found = found || strings.Contains(l.Text, "network down")
	}
	if !found {
		t.Fatal("the old log lost the failure")
	}
	if j := r.job(det.JobID); j.CreatedBy != "web" || j.ResourceKey != "item:fake:album:album-1" {
		t.Fatalf("%+v", j)
	}
}

func TestRetryDoneRefused(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	r.h.Drain()
	if _, err := r.svc.Retry(bg, d.ID, "web"); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("err = %v", err)
	}
	if rec := r.do("POST", "/api/downloads/1/retry", nil); rec.Code != 409 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := r.do("POST", "/api/downloads/99/retry", nil); rec.Code != 404 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestResumeAfterRestart(t *testing.T) {
	r := newRig(t)
	var hold atomic.Bool
	hold.Store(true)
	reached := make(chan struct{}, 1)
	r.src.Hook = func(ctx context.Context, _ source.Ref, pos int) error {
		if pos == 2 && hold.Load() {
			reached <- struct{}{}
			<-ctx.Done() // the shutdown cuts the step
			return ctx.Err()
		}
		return nil
	}
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	<-reached
	hold.Store(false)
	r.restart()
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Done || det.TracksDone != 3 {
		t.Fatalf("%+v", det.Download)
	}
	if st := []string{det.Tracks[0].Status, det.Tracks[1].Status, det.Tracks[2].Status}; st[0] != "skipped" || st[1] != "done" || st[2] != "done" {
		t.Fatalf("track states %v", st)
	}
	if n := r.src.ItemCalls(); n != 1 {
		t.Fatalf("resolve ran %d times, want once", n)
	}
	lines, _ := r.h.Sys.LogAfter(bg, d.JobID, 0, 500)
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.Text)
	}
	if !strings.Contains(strings.Join(texts, "\n"), "Interrupted by restart") {
		t.Fatalf("log: %q", texts)
	}
	if j := r.job(d.JobID); j.Attempt != 1 {
		t.Fatalf("attempt %d", j.Attempt)
	}
}

func artist(id string) source.Ref { return source.Ref{Source: "fake", Kind: source.KindArtist, ID: id} }

func TestArtistExpands(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: artist("artist-1"), Format: "fake:mp3"})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Done || len(det.Children) != 2 || len(det.Tracks) != 0 || det.Title != "Northern Static" {
		t.Fatalf("%+v", det)
	}
	for i, c := range det.Children {
		if c.ParentID != d.ID || c.Status != Done || c.Ref != album([]string{"album-1", "album-2"}[i]) || c.Format != "fake:mp3" ||
			c.Origin != OriginWeb {
			t.Fatalf("%+v", c)
		}
		if j := r.job(c.JobID); j.CreatedBy != "job:"+itoa(d.JobID) {
			t.Fatalf("child created by %q", j.CreatedBy)
		}
	}
	if det.TracksTotal != 6 || det.TracksDone != 6 || det.Bytes != 6*1024 {
		t.Fatalf("counts %+v", det.Download)
	}
	// The list shows the artist, not its albums.
	list, err := r.svc.List(bg, Filter{})
	if err != nil || len(list) != 1 || list[0].ID != d.ID {
		t.Fatalf("%+v %v", list, err)
	}
	// An artist download writes no shelf.txt and no downloaded_items row
	// itself; each album does.
	if n := r.count(`SELECT count(*) FROM downloaded_items`); n != 2 {
		t.Fatalf("%d rows", n)
	}
	if det.ProvenancePath != "" {
		t.Fatal(det.ProvenancePath)
	}
}

func TestParentFollowsChildren(t *testing.T) {
	r := newRig(t)
	g := newGate()
	r.src.Hook = func(ctx context.Context, ref source.Ref, pos int) error {
		if ref.ID == "pa-a1" && pos == 1 {
			return g.wait(ctx)
		}
		if ref.ID == "pa-a2" {
			return errors.New("refused")
		}
		return nil
	}
	r.start()
	d := r.queue(QueueRequest{Ref: artist("pa")})
	g.waitReached(t)
	det := r.get(d.ID)
	if det.Status != Running || len(det.Children) != 2 || det.TracksTotal != 3 {
		t.Fatalf("while the first album runs: %+v", det.Download)
	}
	close(g.release)
	r.h.Drain()
	det = r.get(d.ID)
	if det.Status != Partial || det.TracksDone != 3 || det.TracksFailed != 3 || det.TracksTotal != 6 || det.FinishedAt.IsZero() {
		t.Fatalf("%+v", det.Download)
	}
	if det.Children[0].Status != Done || det.Children[1].Status != Failed {
		t.Fatalf("%+v", det.Children)
	}
	// Retry of the artist retries the album that failed.
	r.src.Hook = nil
	rd, err := r.svc.Retry(bg, d.ID, "web")
	if err != nil || rd.Status != Running {
		t.Fatalf("%+v %v", rd, err)
	}
	r.h.Drain()
	if det := r.get(d.ID); det.Status != Done || det.TracksDone != 6 {
		t.Fatalf("after retry %+v", det.Download)
	}
	if _, err := r.svc.Retry(bg, det.Children[0].ID, "web"); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("retry of a child: %v", err)
	}
}

func TestArtistWithoutAlbums(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: artist("artist-3-empty")})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Done || det.Error != "nothing to download" || len(det.Children) != 0 || det.FinishedAt.IsZero() {
		t.Fatalf("%+v", det)
	}
}

func TestArtistResolveFailed(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: artist("missing-artist")})
	r.h.Drain()
	det := r.get(d.ID)
	if det.Status != Failed || det.Error != "Fake has no such item" || len(det.Children) != 0 || det.FinishedAt.IsZero() {
		t.Fatalf("%+v", det)
	}
}

type countingNotifier struct {
	mu    sync.Mutex
	calls []Download
}

func (n *countingNotifier) Notify(_ context.Context, d Download) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, d)
	return nil
}

func (n *countingNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.calls)
}

func TestNotifyOnce(t *testing.T) {
	r := newRig(t)
	n := &countingNotifier{}
	r.svc.SetNotifier(n)
	r.start()
	tg := QueueRequest{Ref: album("album-1"), Origin: OriginTelegram, OriginRef: OriginRef{ChatID: 1, UserID: 2}}
	d := r.queue(tg)
	web := r.queue(QueueRequest{Ref: album("album-2")})
	r.h.Drain()
	if n.count() != 1 || n.calls[0].ID != d.ID || n.calls[0].Status != Done || !r.get(d.ID).Notified || r.get(web.ID).Notified {
		t.Fatalf("calls %+v", n.calls)
	}

	// After a restart the step may run again; the flag stops a second call.
	r.restart()
	r.svc.SetNotifier(n)
	if _, err := r.h.Sys.EnqueueNow(bg, jobs.Request{Type: NotifyJobType, Payload: payload{DownloadID: d.ID}, CreatedBy: "cli"}); err != nil {
		t.Fatal(err)
	}
	r.h.Drain()
	if n.count() != 1 {
		t.Fatalf("%d calls", n.count())
	}

	// A canceled download never reaches its notify step; a notify job
	// gives it the final text.
	r.src.Hook = func(ctx context.Context, _ source.Ref, _ int) error { <-ctx.Done(); return ctx.Err() }
	c := r.queue(QueueRequest{Ref: album("album-3"), Origin: OriginTelegram, OriginRef: OriginRef{ChatID: 1, UserID: 2}})
	r.h.WaitFor("running", func() bool { return r.get(c.ID).Status == Running })
	if err := r.svc.Cancel(bg, c.ID, "telegram:2"); err != nil {
		t.Fatal(err)
	}
	r.h.Drain()
	if n.count() != 2 || n.calls[1].ID != c.ID || n.calls[1].Status != Canceled {
		t.Fatalf("calls %+v", n.calls)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
