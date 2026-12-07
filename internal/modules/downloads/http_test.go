package downloads

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/obs"
	"github.com/tikhonp/shelf/internal/source"
)

type sse struct {
	t  *testing.T
	sc *bufio.Scanner
}

type sseEvent struct {
	event, id, data string
	comment         bool
}

func (s *sse) next() sseEvent {
	s.t.Helper()
	var e sseEvent
	for s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case line == "":
			if e.event != "" || e.data != "" || e.comment {
				return e
			}
		case strings.HasPrefix(line, ":"):
			e.comment = true
		case strings.HasPrefix(line, "event: "):
			e.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			e.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			e.data = strings.TrimPrefix(line, "data: ")
		}
	}
	s.t.Fatalf("stream ended: %v", s.sc.Err())
	return e
}

func (r *rig) stream(path string, header map[string]string) (*http.Response, *sse) {
	r.t.Helper()
	srv := httptest.NewServer(r.http())
	r.t.Cleanup(srv.Close)
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, &sse{t: r.t, sc: bufio.NewScanner(resp.Body)}
}

func TestLogStreamResumes(t *testing.T) {
	r := newRig(t)
	r.start()
	d := r.queue(QueueRequest{Ref: album("album-1")})
	r.h.Drain()
	read := func(header map[string]string) []sseEvent {
		_, s := r.stream("/api/downloads/"+strconv.FormatInt(d.ID, 10)+"/log", header)
		var out []sseEvent
		for {
			e := s.next()
			if e.comment {
				continue
			}
			out = append(out, e)
			if e.event == "done" {
				return out
			}
		}
	}
	all := read(nil)
	var first LogLine
	if len(all) < 6 || all[0].event != "line" || all[len(all)-1].data != `{"state":"succeeded"}` ||
		json.Unmarshal([]byte(all[0].data), &first) != nil || first.Level != "step" || first.Text != "resolve" {
		t.Fatalf("%+v", all)
	}
	if resumed := read(map[string]string{"Last-Event-ID": all[2].id}); len(resumed) != len(all)-3 || resumed[0].id != all[3].id {
		t.Fatalf("resumed: %+v", resumed)
	}
	sk := r.queue(QueueRequest{Ref: album("album-1")})
	_, s := r.stream("/api/downloads/"+strconv.FormatInt(sk.ID, 10)+"/log", nil)
	if e := s.next(); e.event != "done" || e.data != `{"state":"skipped"}` {
		t.Fatalf("%+v", e)
	}
	if rec := r.do(http.MethodGet, "/api/downloads/999/log", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("%d", rec.Code)
	}
}

func TestListFiltersAndOrigin(t *testing.T) {
	r := newRig(t)
	for i := range 5 {
		r.queue(QueueRequest{Ref: album("album-" + strconv.Itoa(i))})
	}
	_ = r.svc.Cancel(bg, 2, "web")
	var page listJSON
	rec := r.do(http.MethodGet, "/api/downloads?limit=2", nil)
	if json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Downloads) != 2 || page.Downloads[0].ID != 5 || page.Next == nil || *page.Next != 4 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = r.do(http.MethodGet, "/api/downloads?limit=2&before=2", nil)
	if json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Downloads) != 1 || page.Downloads[0].ID != 1 || page.Next != nil {
		t.Fatalf("%s", rec.Body)
	}
	rec = r.do(http.MethodGet, "/api/downloads?status=canceled,failed&source=fake", nil)
	if json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Downloads) != 1 || page.Downloads[0].ID != 2 {
		t.Fatalf("%s", rec.Body)
	}
	for _, bad := range []string{"?status=lost", "?limit=0", "?limit=500", "?before=x"} {
		if rec := r.do(http.MethodGet, "/api/downloads"+bad, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}
	var det detailJSON
	if rec := r.do(http.MethodGet, "/api/downloads/3", nil); json.Unmarshal(rec.Body.Bytes(), &det) != nil || det.ID != 3 || det.Tracks == nil || det.Children == nil {
		t.Fatalf("%s", rec.Body)
	}
	if rec := r.do(http.MethodGet, "/api/downloads/x", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("%d", rec.Code)
	}

	// Folder filter includes children; empty folder excludes children.
	r2 := newRig(t)
	top := r2.queue(QueueRequest{Ref: album("album-1"), Origin: OriginTelegram, OriginRef: OriginRef{UserID: 7, Username: "tikhon"}})
	parent := r2.queue(QueueRequest{Ref: artist("artist-1")})
	other := r2.queue(QueueRequest{Ref: album("album-2")})
	child := r2.queue(QueueRequest{Ref: album("album-3")})
	_, _ = r2.svc.db.W.ExecContext(bg, `UPDATE downloads SET folder = 'qobuz/Blue' WHERE id = ?`, top.ID)
	_, _ = r2.svc.db.W.ExecContext(bg, `UPDATE downloads SET folder = 'qobuz/Hejira', parent_id = ? WHERE id = ?`, parent.ID, child.ID)
	_, _ = r2.svc.db.W.ExecContext(bg, `UPDATE downloads SET folder = 'qobuz/Mingus' WHERE id = ?`, other.ID)
	ids := func(q string) []int64 {
		var p listJSON
		rec := r2.do(http.MethodGet, "/api/downloads"+q, nil)
		if json.Unmarshal(rec.Body.Bytes(), &p) != nil || rec.Code != http.StatusOK || p.Downloads == nil {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
		out := make([]int64, len(p.Downloads))
		for i, d := range p.Downloads {
			out[i] = d.ID
		}
		return out
	}
	if !slices.Equal(ids("?folder=qobuz/Blue"), []int64{top.ID}) || !slices.Equal(ids("?folder=qobuz/Hejira"), []int64{child.ID}) ||
		len(ids("?folder=qobuz/Blue&status=failed")) != 0 || len(ids("?folder=qobuz/Nothing")) != 0 ||
		slices.Contains(ids("?folder="), child.ID) || len(ids("?folder=")) != 3 {
		t.Fatal("folder filter mismatch")
	}
	var got downloadJSON
	if rec := r2.do(http.MethodGet, "/api/downloads/"+strconv.FormatInt(top.ID, 10), nil); json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Origin != OriginTelegram || got.OriginUser != "tikhon" {
		t.Fatalf("origin_user: %d %s", rec.Code, rec.Body)
	}
}

func TestStatusesAndDisabled(t *testing.T) {
	r := newRig(t)
	r.start()
	done := r.queue(QueueRequest{Ref: album("album-1")})
	failed := r.queue(QueueRequest{Ref: album("album-6-fail")})
	r.h.Drain()
	r.stop()
	queued := r.queue(QueueRequest{Ref: album("album-2")})
	again := r.queue(QueueRequest{Ref: album("album-1"), Force: true})
	got, err := r.svc.Statuses(bg, []source.Ref{album("album-1"), album("album-2"), album("album-6-fail"), album("album-9"), album("album-2")})
	if err != nil || got[album("album-1")].State != "queued" || got[album("album-1")].DownloadID != again.ID ||
		got[album("album-2")].DownloadID != queued.ID || got[album("album-6-fail")].State != "partial" ||
		got[album("album-6-fail")].DownloadID != failed.ID || got[album("album-6-fail")].TracksDone != 2 || len(got) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	_ = r.svc.Cancel(bg, again.ID, "web")
	if got, _ := r.svc.Statuses(bg, []source.Ref{album("album-1")}); got[album("album-1")] != (source.Status{State: "in_library", DownloadID: done.ID}) {
		t.Fatalf("after cancel: %+v", got)
	}

	// Disabled downloads settle leftover queued, resuming fetch, and unexpanded artist jobs as failed.
	r2 := newRig(t)
	reached := make(chan struct{}, 1)
	r2.src.Hook = func(ctx context.Context, ref source.Ref, pos int) error {
		if ref.ID == "album-2" && pos == 1 {
			select {
			case reached <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	r2.start()
	resuming := r2.queue(QueueRequest{Ref: album("album-2")})
	<-reached
	r2.stop()
	r2.src.Hook = nil
	queuedAlbum := r2.queue(QueueRequest{Ref: album("album-1")})
	queuedArtist := r2.queue(QueueRequest{Ref: artist("artist-1")})
	_, _ = r2.h.Sys.EnqueueNow(bg, jobs.Request{Type: NotifyJobType, Payload: payload{DownloadID: queuedAlbum.ID}, CreatedBy: "cli"})
	r2.cfg.DownloadsEnabled = false
	sys := r2.h.NewSystem()
	r2.m = r2.module(sys)
	r2.svc, r2.h.Sys = r2.m.svc, sys
	notifier := &countingNotifier{}
	r2.svc.SetNotifier(notifier)
	if r2.m.Enabled() {
		t.Fatal("enabled")
	}
	if _, err := r2.svc.Queue(bg, QueueRequest{Ref: album("album-3"), Origin: OriginWeb}); err != ErrDisabled {
		t.Fatalf("Queue: %v", err)
	}
	for _, p := range []string{"/api/downloads", "/api/downloads/1", "/api/downloads/1/log"} {
		if rec := r2.do(http.MethodGet, p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
	r2.start()
	r2.h.Drain()
	for _, id := range []int64{resuming.ID, queuedAlbum.ID, queuedArtist.ID} {
		if d := r2.get(id); d.Status != Failed || !strings.Contains(d.Error, "not enabled") {
			t.Fatalf("leftover %d: %+v", id, d.Download)
		}
	}
	if notifier.count() != 0 {
		t.Fatalf("notifier=%d", notifier.count())
	}
	if _, err := r2.svc.Retry(bg, queuedAlbum.ID, "web"); err != ErrDisabled {
		t.Fatalf("Retry: %v", err)
	}
}

func TestProvenance(t *testing.T) {
	r := newRig(t)
	d := Download{
		ID: 418, Ref: source.Ref{Source: "fake", Kind: source.KindAlbum, ID: "123456789"}, Format: "fake:flac",
		Title: "Low Tide Hymns", Artist: "Northern Static", Origin: OriginTelegram,
		OriginRef: OriginRef{UserID: 123456, Username: "name"},
		StartedAt: time.Date(2026, 11, 3, 11, 1, 52, 0, time.UTC), FinishedAt: time.Date(2026, 11, 3, 11, 5, 11, 0, time.UTC),
	}
	p := payload{
		DownloadID: 418,
		Item:       &itemFacts{URL: "https://www.qobuz.com/album/example/123456789", Label: "Example Label", ReleaseDate: "2019-03-01", UPC: "0000000000000", ISRC: "XX0000000009"},
		Result:     &resultInfo{Folders: []string{"qobuz/Northern Static - Low Tide Hymns"}, Tool: "qobuz-dl-go v0.1.0 porting qobuz-dl 2.5.9"},
	}
	tracks := []Track{
		{Position: 1, ItemID: "11111111", ISRC: "XX0000000001", Status: "done", Path: "qobuz/Northern Static - Low Tide Hymns/01 - Shoreline.flac", Codec: "flac", BitDepth: 24, SampleRate: 96000},
		{Position: 2, ItemID: "11111112", ISRC: "XX0000000002", Status: "skipped", Path: "qobuz/Northern Static - Low Tide Hymns/02 - Undertow.flac", Codec: "flac", BitDepth: 24, SampleRate: 96000},
		{Position: 3, ItemID: "11111113", Title: "Breakwater", Status: "failed", Error: "refused"},
		{Position: 4, ItemID: "11111114", Title: "Track 4", Status: "unavailable"},
	}
	if noPub := r.svc.provenance(d, p, tracks); strings.Contains(noPub, "Shelf link") || !strings.HasPrefix(noPub, "Music Shelf download 418\nSource: Fake\n") {
		t.Fatalf("without PublicURL:\n%s", noPub)
	}
	r.cfg.PublicURL = mustURL(t, "https://shelf.example.com/")
	want := `Music Shelf download 418
Shelf link: https://shelf.example.com/downloads/418
Source: Fake
Kind: album
Source ID: 123456789
Source link: https://www.qobuz.com/album/example/123456789
Title: Low Tide Hymns
Artist: Northern Static
Label: Example Label
Release date: 2019-03-01
UPC: 0000000000000
Requested format: Fake FLAC, 24-bit 96 kHz
Delivered: FLAC 24-bit 96 kHz
Requested by: Telegram @name, user 123456
Started: 2026-11-03T14:01:52+03:00
Finished: 2026-11-03T14:05:11+03:00
Tools: shelf ` + obs.AppVersion + `, qobuz-dl-go v0.1.0 porting qobuz-dl 2.5.9
Tracks:
  1  01 - Shoreline.flac  track 11111111  ISRC XX0000000001  FLAC 24/96  done
  2  02 - Undertow.flac  track 11111112  ISRC XX0000000002  FLAC 24/96  skipped
  3  Breakwater  track 11111113  failed
  4  Track 4  track 11111114  unavailable
`
	if got := r.svc.provenance(d, p, tracks); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	d.Ref.Kind, d.Origin, p.Result.TrackNoun = source.KindTrack, OriginWeb, "song"
	if got := r.svc.provenance(d, p, tracks[:1]); !strings.Contains(got, "ISRC: XX0000000009\n") || !strings.Contains(got, "Requested by: Web\n") || !strings.Contains(got, "  1  01 - Shoreline.flac  song 11111111  ") || strings.Contains(got, "UPC:") {
		t.Fatalf("track provenance:\n%s", got)
	}

	// Appends in shared folder + idempotent dedupe + retry fingerprint + preserve mode.
	r.start()
	a := r.queue(QueueRequest{Ref: source.Ref{Source: "fake", Kind: source.KindTrack, ID: "track-a"}})
	b := r.queue(QueueRequest{Ref: source.Ref{Source: "fake", Kind: source.KindTrack, ID: "track-b"}})
	r.h.Drain()
	da, db := r.get(a.ID), r.get(b.ID)
	txt, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, da.ProvenancePath))
	if err != nil || da.ProvenancePath != "fake/Singles/shelf.txt" || db.ProvenancePath != da.ProvenancePath ||
		len(strings.Split(string(txt), "\n\n")) != 2 || !strings.HasSuffix(string(txt), " done\n") {
		t.Fatalf("shared folder: %v\n%s", err, txt)
	}
	dir := t.TempDir()
	blk := "Music Shelf download 7\nSource: Fake\nTracks:\n"
	other := "Music Shelf download 8\nTitle: Music Shelf download 7\nTracks:\n"
	for _, tc := range []struct {
		id int64
		b  string
	}{{7, blk}, {7, blk}, {8, other}, {8, other}} {
		if err := AppendProvenance(dir, tc.id, tc.b); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, ProvenanceFile)
	if got, _ := os.ReadFile(file); string(got) != blk+"\n"+other {
		t.Fatalf("dedupe: %q", got)
	}
	_ = os.Remove(file)
	_ = os.WriteFile(file, []byte("Notes by hand"), 0o600)
	_ = AppendProvenance(dir, 9, "Music Shelf download 9\n")
	if got, _ := os.ReadFile(file); string(got) != "Notes by hand\n\nMusic Shelf download 9\n" {
		t.Fatalf("manual file: %q", got)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	_ = os.Remove(file)
	run1 := "Music Shelf download 10\nStarted: 2026-12-03T00:42:26+03:00\nFinished: 2026-12-03T00:43:15+03:00\nTracks:\n  1  a.flac  done\n  2  Track 2  unavailable\n"
	run1Resumed := "Music Shelf download 10\nStarted: 2026-12-03T00:42:26+03:00\nFinished: 2026-12-03T00:43:19+03:00\nTracks:\n  1  a.flac  done\n  2  Track 2  unavailable\n"
	run2SameSec := "Music Shelf download 10\nStarted: 2026-12-03T00:42:26+03:00\nFinished: 2026-12-03T00:43:20+03:00\nTracks:\n  1  a.flac  skipped\n  2  b.flac  done\n"
	run3Later := "Music Shelf download 10\nStarted: 2026-12-11T10:00:00+03:00\nFinished: 2026-12-11T10:00:40+03:00\nTracks:\n  1  a.flac  skipped\n  2  b.flac  skipped\n"
	for _, b := range []string{run1, run1Resumed, run2SameSec, run2SameSec, run3Later} {
		if err := AppendProvenance(dir, 10, b); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(file); string(got) != run1+"\n"+run2SameSec+"\n"+run3Later {
		t.Fatalf("retry provenance: %q", got)
	}
}
