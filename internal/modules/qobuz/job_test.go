package qobuz

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qobuzdl "github.com/tikhonp/qobuz-dl-go"
	"github.com/tikhonp/qobuz-dl-go/downloadsdb"
	"github.com/tikhonp/qobuz-dl-go/qobuzdltest"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/jobs/jobstest"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/source"
)

func str(s string) *string { return &s }

type jobRig struct {
	*rig
	h   *jobstest.Harness
	svc *downloads.Service
}

func newJobRig(t *testing.T, tweak ...func(*rig)) *jobRig {
	t.Helper()
	h := jobstest.New(t, downloads.New())
	dl := downloads.New()
	dl.KeepAlive = 20 * time.Millisecond
	r := newRig(t, append([]func(*rig){func(r *rig) {
		r.m = New(dl.Service())
		r.m.Options = func(o *qobuzdl.Options) { r.srv.Configure(o) }
	}}, tweak...)...)
	reg := source.NewRegistry()
	if err := reg.Add(r.s); err != nil {
		t.Fatal(err)
	}
	closing := make(chan struct{})
	t.Cleanup(func() { close(closing) })
	if err := dl.Init(module.Deps{Cfg: r.cfg, Log: dbtest.Discard, DB: h.DB, Jobs: h.Sys, Hub: r.hub, Sources: reg, Closing: closing}); err != nil {
		t.Fatal(err)
	}
	dl.Service().Now = h.Clock.Now
	if err := h.Sys.Register(downloads.Name, dl.JobTypes()...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Start(h.Sys))
	return &jobRig{rig: r, h: h, svc: dl.Service()}
}

func (r *jobRig) queue(link string) downloads.Download {
	r.t.Helper()
	d, err := r.svc.Queue(bg, downloads.QueueRequest{URL: link, Origin: downloads.OriginWeb})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *jobRig) wait(id int64) downloads.Detail {
	r.t.Helper()
	var d downloads.Detail
	r.h.WaitFor("download to end", func() bool {
		var err error
		if d, err = r.svc.Get(bg, id); err != nil {
			r.t.Fatal(err)
		}
		return d.Status.Final()
	})
	return d
}

func (r *jobRig) provenance(d downloads.Detail) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, d.Folder, downloads.ProvenanceFile))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

func oldDB(t *testing.T, name string, rows ...qobuzdl.DownloadRecord) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	d, err := downloadsdb.Open(bg, file)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		r.Status = "downloaded"
		if err := d.Add(bg, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	return file
}

type imported struct {
	Source   string `db:"source"`
	Kind     string `db:"kind"`
	ID       string `db:"item_id"`
	Quality  string `db:"quality"`
	Path     string `db:"path"`
	Imported bool   `db:"imported"`
}

func (r *jobRig) items() map[string]imported {
	r.t.Helper()
	var rows []imported
	if err := r.h.DB.R.Select(&rows, `SELECT source, kind, item_id, quality, path, imported FROM downloaded_items`); err != nil {
		r.t.Fatal(err)
	}
	out := make(map[string]imported, len(rows))
	for _, x := range rows {
		out[x.ID] = x
	}
	return out
}

func TestDownloadsDBAndQualityText(t *testing.T) {
	for _, tc := range []struct {
		format    string
		bits, khz *string
		want      string
	}{
		{"FLAC", str("24"), str("96"), "FLAC 24/96"}, {"FLAC", str("24"), str("96.0"), "FLAC 24/96"},
		{"FLAC", str("16"), str("44.1"), "FLAC 16/44.1"}, {"FLAC", nil, nil, "FLAC"},
		{"FLAC", str("None"), str("None"), "FLAC"}, {"MP3", str("16"), str("44.1"), "MP3"},
		{"Unknown", nil, nil, ""}, {"", nil, nil, ""},
	} {
		if got := qualityText(tc.format, tc.bits, tc.khz); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.format, got, tc.want)
		}
	}
	r := newJobRig(t, func(r *rig) { r.m.StartWait = time.Millisecond })
	db := downloadsDB{history: r.svc, root: r.s.root}
	has := func(kind, id string, q int) bool {
		ok, err := db.Has(bg, kind, id, q)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if has("album", "a1", 27) {
		t.Fatal("empty has album")
	}
	rec := qobuzdl.DownloadRecord{ID: "a1", MediaType: "album", Quality: 27, FileFormat: "FLAC", BitDepth: str("24"), SamplingRate: str("96"), SavedPath: r.s.root + "/qobuz/Album"}
	if err := db.Add(bg, rec); err != nil || !has("album", "a1", 27) || !has("album", "a1", 6) || has("track", "a1", 27) {
		t.Fatalf("add/has failed: %v", err)
	}
	rec.SavedPath = r.s.root + "/qobuz/Other"
	if err := db.Add(bg, rec); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(bg, qobuzdl.DownloadRecord{ID: "t1", MediaType: "track", FileFormat: "MP3", SavedPath: "/elsewhere/Track"}); err != nil {
		t.Fatal(err)
	}
	got := r.items()
	if got["a1"].Quality != "FLAC 24/96" || got["a1"].Path != "qobuz/Album" || got["a1"].Imported || got["t1"].Quality != "MP3" || got["t1"].Path != "/elsewhere/Track" {
		t.Fatalf("%+v", got)
	}
	if d, err := r.svc.Queue(bg, downloads.QueueRequest{Ref: ref(source.KindAlbum, "a1"), Origin: downloads.OriginWeb}); err != nil || d.Status != downloads.Skipped || d.Folder != "qobuz/Album" {
		t.Fatalf("%+v, %v", d, err)
	}
}

func TestImport(t *testing.T) {
	t.Run("maps rows read-only", func(t *testing.T) {
		r := newJobRig(t)
		r.up()
		file := oldDB(t, "qobuz dl #1?.db",
			qobuzdl.DownloadRecord{ID: "a1", MediaType: "album", Quality: 27, FileFormat: "FLAC", BitDepth: str("24"), SamplingRate: str("96"), SavedPath: "/downloads/Artist - Album (2019) [24B-96kHz]"},
			qobuzdl.DownloadRecord{ID: "a2", MediaType: "album", Quality: 6, FileFormat: "FLAC", BitDepth: str("16"), SamplingRate: str("44.1"), SavedPath: "/downloads/Two CD"},
			qobuzdl.DownloadRecord{ID: "a2", MediaType: "album", Quality: 27, FileFormat: "FLAC", BitDepth: str("24"), SamplingRate: str("192.0"), SavedPath: "/downloads/Two Max"},
			qobuzdl.DownloadRecord{ID: "t1", MediaType: "track", Quality: 5, FileFormat: "MP3", BitDepth: str("16"), SamplingRate: str("44.1"), SavedPath: r.s.root + "/qobuz/Single"},
			qobuzdl.DownloadRecord{ID: "a3", MediaType: "album", Quality: 27, FileFormat: "Unknown"},
			qobuzdl.DownloadRecord{ID: "a4", MediaType: "album", Quality: 27, FileFormat: "FLAC", SavedPath: "/mnt/old/Album"},
			qobuzdl.DownloadRecord{ID: "p1", MediaType: "playlist", Quality: 27, FileFormat: "FLAC", SavedPath: "/downloads/List"},
			qobuzdl.DownloadRecord{ID: "x1", MediaType: "label", Quality: 27, FileFormat: "FLAC", SavedPath: "/downloads/Label"},
		)
		dir := filepath.Dir(file)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		res, err := Import(bg, file, r.cfg, r.svc, dbtest.Discard)
		if err != nil || res != (ImportResult{Rows: 8, Added: 5, Kept: 1, OtherKinds: 2, Outside: 1}) {
			t.Fatalf("%+v, %v", res, err)
		}
		got := r.items()
		for id, want := range map[string]imported{
			"a1": {ID: "a1", Kind: "album", Quality: "FLAC 24/96", Path: "qobuz/Artist - Album (2019) [24B-96kHz]"},
			"a2": {ID: "a2", Kind: "album", Quality: "FLAC 24/192", Path: "qobuz/Two Max"},
			"t1": {ID: "t1", Kind: "track", Quality: "MP3", Path: "qobuz/Single"},
			"a3": {ID: "a3", Kind: "album"},
			"a4": {ID: "a4", Kind: "album", Quality: "FLAC", Path: "/mnt/old/Album"},
		} {
			want.Source, want.Imported = ID, true
			if got[id] != want {
				t.Errorf("%s: %+v, want %+v", id, got[id], want)
			}
		}
		if _, err := os.Stat(file + "-wal"); err == nil {
			t.Error("import turned file to WAL")
		}
		if d := r.queue("https://play.qobuz.com/album/a1"); d.Status != downloads.Skipped {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("names, old schema, folder, idempotent, invalid", func(t *testing.T) {
		r := newJobRig(t)
		r.up()
		file := oldDB(t, "qobuz_dl.db",
			qobuzdl.DownloadRecord{ID: qobuzdltest.AlbumHiRes96, MediaType: "album", FileFormat: "FLAC", SavedPath: "/downloads/Album", Artist: "Old Artist", Album: "Old Album"},
			qobuzdl.DownloadRecord{ID: "t1", MediaType: "track", FileFormat: "FLAC", SavedPath: "/downloads/Single", Artist: "Old Artist", Album: "Its Album"},
		)
		if _, err := Import(bg, file, r.cfg, r.svc, dbtest.Discard); err != nil {
			t.Fatal(err)
		}
		var track struct {
			Title  string `db:"title"`
			Artist string `db:"artist"`
		}
		if err := r.h.DB.R.Get(&track, `SELECT title, artist FROM downloaded_items WHERE item_id = 't1'`); err != nil || track.Title != "" || track.Artist != "Old Artist" {
			t.Fatalf("track: %+v %v", track, err)
		}
		if d := r.queue("https://play.qobuz.com/album/" + qobuzdltest.AlbumHiRes96); d.Status != downloads.Skipped || d.Title != "Old Album" || d.Artist != "Old Artist" || d.CoverURL == "" {
			t.Fatalf("%+v", d)
		}
		// Old schema without artist/album + custom folder + idempotency.
		r2 := newJobRig(t)
		r2.cfg.Qobuz.Dir = "library/qobuz"
		oldFile := filepath.Join(t.TempDir(), "old.db")
		conn, err := sql.Open("sqlite", oldFile)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(`CREATE TABLE downloads (id text NOT NULL, media_type text NOT NULL, quality integer NOT NULL, file_format text NOT NULL, bit_depth text, sampling_rate text, saved_path text NOT NULL);
			INSERT INTO downloads VALUES ('a1', 'album', 27, 'FLAC', '24', '96', '/downloads/Album')`)
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := r2.svc.RecordDownloaded(bg, downloads.Downloaded{Ref: ref(source.KindAlbum, "a2"), Quality: "FLAC 24/192", Path: "qobuz/Mine"}); err != nil {
			t.Fatal(err)
		}
		if res, err := Import(bg, oldFile, r2.cfg, r2.svc, dbtest.Discard); err != nil || res.Added != 1 || r2.items()["a1"].Path != "library/qobuz/Album" {
			t.Fatalf("old schema: %+v %v", res, err)
		}
		dup := oldDB(t, "dup.db",
			qobuzdl.DownloadRecord{ID: "a1", MediaType: "album", FileFormat: "FLAC", SavedPath: "/downloads/One"},
			qobuzdl.DownloadRecord{ID: "a2", MediaType: "album", FileFormat: "FLAC", SavedPath: "/downloads/Two"},
		)
		if res, err := Import(bg, dup, r2.cfg, r2.svc, dbtest.Discard); err != nil || res.Added != 0 || res.Kept != 2 || r2.items()["a2"].Imported {
			t.Fatalf("idempotent: %+v %v", res, err)
		}
		if _, err := Import(bg, filepath.Join(t.TempDir(), "missing.db"), r2.cfg, r2.svc, dbtest.Discard); err == nil {
			t.Error("missing imported")
		}
		notDB := filepath.Join(t.TempDir(), "notes.txt")
		_ = os.WriteFile(notDB, []byte("not a db"), 0o644)
		if _, err := Import(bg, notDB, r2.cfg, r2.svc, dbtest.Discard); err == nil {
			t.Error("text file imported")
		}
	})
}

func TestJobsEndToEnd(t *testing.T) {
	t.Run("album, provenance, force missing", func(t *testing.T) {
		r := newJobRig(t)
		r.up()
		link := "https://www.qobuz.com/us-en/album/begin-again/" + qobuzdltest.AlbumHiRes96
		d := r.wait(r.queue(link).ID)
		folder := "qobuz/Norah Jones - Begin Again (2019) [24B-96kHz]"
		if d.Status != downloads.Done || d.Title != "Begin Again" || d.Artist != "Norah Jones" || d.TracksDone != 7 || d.Bytes == 0 || d.Folder != folder {
			t.Fatalf("%+v", d.Download)
		}
		if first := d.Tracks[0]; first.Status != "done" || first.Path != folder+"/01 - My Heart Is Full.flac" || first.Artist != "Norah Jones" || first.BitDepth != 24 || first.SampleRate != 96000 || first.Size == 0 {
			t.Fatalf("%+v", first)
		}
		txt := r.provenance(d)
		for _, want := range []string{
			"Source: Qobuz\n", "Kind: album\n", "Source ID: " + qobuzdltest.AlbumHiRes96 + "\n",
			"Source link: https://www.qobuz.com/fr-fr/album/begin-again-norah-jones/k43q1q3kx88fa\n",
			"Title: Begin Again\n", "Artist: Norah Jones\n", "Label: Blue Note Records\n", "Release date: 2019-04-12\n",
			"UPC: 0602577440397\n", "Requested format: Qobuz 27, FLAC up to 24-bit 192 kHz\n", "Delivered: FLAC 24-bit 96 kHz\n",
			", qobuz-dl-go v0.1.4 porting qobuz-dl 2.5.9\n",
			"  1  01 - My Heart Is Full.flac  track 58780541  ISRC USUM71807619  FLAC 24/96  done\n",
		} {
			if !strings.Contains(txt, want) {
				t.Errorf("no %q in\n%s", want, txt)
			}
		}
		if err := os.Remove(filepath.Join(r.cfg.MusicDir, d.Tracks[1].Path)); err != nil {
			t.Fatal(err)
		}
		q, err := r.svc.Queue(bg, downloads.QueueRequest{URL: link, Force: true, Origin: downloads.OriginWeb})
		if err != nil {
			t.Fatal(err)
		}
		again := r.wait(q.ID)
		if again.Status != downloads.Done || again.TracksDone != 7 || again.Tracks[0].Status != "skipped" || again.Tracks[1].Status != "done" || !r.exists(d.Tracks[1].Path) {
			t.Fatalf("force: %+v", again.Download)
		}
	})
	t.Run("two copies queued before login", func(t *testing.T) {
		r := newJobRig(t)
		link := "https://play.qobuz.com/album/" + qobuzdltest.AlbumHiRes96
		a, b := r.queue(link), r.queue(link)
		r.up()
		first, second := r.wait(a.ID), r.wait(b.ID)
		if first.Status != downloads.Done || second.Status != downloads.Done || second.Folder != first.Folder ||
			second.Tracks[0].Status != "skipped" || second.Tracks[0].BitDepth != 24 || strings.Count(r.provenance(second), "Music Shelf download ") != 2 {
			t.Fatalf("copies: %+v / %+v", first.Download, second.Download)
		}
	})
	t.Run("playlist and artist", func(t *testing.T) {
		r := newJobRig(t)
		r.up()
		d := r.wait(r.queue("https://play.qobuz.com/playlist/" + qobuzdltest.Playlist).ID)
		if d.Status != downloads.Done || d.Folder != "qobuz/Top 10 Operas" || d.TracksDone != 10 || !r.exists(d.Folder+"/Top 10 Operas.m3u8") ||
			!strings.Contains(r.provenance(d), "Source link: https://play.qobuz.com/playlist/2082798\n") {
			t.Fatalf("playlist: %+v", d.Download)
		}
		if tr := r.queue("https://play.qobuz.com/track/" + d.Tracks[0].ItemID); tr.Status != downloads.Skipped || tr.Folder != d.Folder {
			t.Fatalf("recorded track: %+v", tr)
		}
		art := r.wait(r.queue("https://www.qobuz.com/us-en/interpreter/norah-jones/" + qobuzdltest.ArtistAlbums).ID)
		if len(art.Children) != 3 {
			t.Fatalf("artist: %+v", art)
		}
		for _, c := range art.Children {
			if cd := r.wait(c.ID); cd.Status != downloads.Done || cd.Ref.Source != ID {
				t.Fatalf("child: %+v", cd.Download)
			}
		}
		r.h.WaitFor("artist done", func() bool { art, _ = r.svc.Get(bg, art.ID); return art.Status == downloads.Done })
		if empty := r.wait(r.queue("https://play.qobuz.com/artist/" + qobuzdltest.ArtistEmpty).ID); empty.Status != downloads.Done || empty.Error != "nothing to download" {
			t.Fatalf("empty artist: %+v", empty.Download)
		}
	})
	t.Run("partial, streaming access, expired token", func(t *testing.T) {
		r := newJobRig(t)
		r.up()
		a := r.item(source.KindAlbum, qobuzdltest.AlbumHiRes96)
		r.srv.Fail404(a.Tracks[1].ID)
		d := r.wait(r.queue("https://play.qobuz.com/album/" + qobuzdltest.AlbumHiRes96).ID)
		if d.Status != downloads.Partial || d.TracksDone != 6 || d.TracksFailed != 1 || !strings.HasPrefix(d.Folder, "qobuz/[INCOMPLETE] ") || d.Tracks[1].Status != "failed" || !strings.Contains(r.provenance(d), "failed") {
			t.Fatalf("partial: %+v", d.Download)
		}
		for _, restrictAll := range []bool{true, false} {
			r2 := newJobRig(t)
			r2.up()
			alb := r2.item(source.KindAlbum, qobuzdltest.AlbumHiRes96)
			for _, tr := range alb.Tracks {
				r2.srv.Uncredentialed(tr.ID)
				if !restrictAll {
					break
				}
			}
			d := r2.wait(r2.queue("https://play.qobuz.com/album/" + qobuzdltest.AlbumHiRes96).ID)
			if restrictAll && (d.Status != downloads.Failed || d.Error != "Download failed: "+errStreamingAccess.Error() || d.TracksFailed != len(alb.Tracks)) {
				t.Fatalf("all restricted: %+v", d.Download)
			}
			if !restrictAll && (d.Status != downloads.Partial || d.TracksFailed != 1) {
				t.Fatalf("one restricted: %+v", d.Download)
			}
			if d.Tracks[0].Error != errStreamingAccess.Error() || !r2.s.Health(bg).OK {
				t.Fatalf("track err=%q health=%+v", d.Tracks[0].Error, r2.s.Health(bg))
			}
		}
		r3 := newJobRig(t)
		r3.up()
		r3.srv.ExpireToken()
		if d := r3.wait(r3.queue("https://play.qobuz.com/album/" + qobuzdltest.AlbumCD).ID); d.Status != downloads.Failed || d.Error != "Lookup failed: token expired" {
			t.Fatalf("expired: %+v", d.Download)
		}
	})
	t.Run("resumed resolve and fetch wait past StartWait", func(t *testing.T) {
		hold, entered := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(hold) }) }
		var once atomic.Bool
		jr := newJobRig(t, func(r *rig) {
			r.m.StartWait = 10 * time.Millisecond
			r.m.Options = func(o *qobuzdl.Options) {
				r.srv.Configure(o)
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-hold
				}
			}
		})
		jr.run()
		t.Cleanup(release)
		<-entered
		ictx, icancel := context.WithTimeout(bg, testwait.For(time.Second))
		defer icancel()
		var un *source.Unavailable
		if _, err := jr.s.Item(ictx, ref(source.KindAlbum, qobuzdltest.AlbumCD)); !errors.As(err, &un) || un.Reason != "starting" {
			t.Fatalf("interactive: %v", err)
		}
		queued := jr.queue("https://play.qobuz.com/album/" + qobuzdltest.AlbumCD)
		jr.h.WaitFor("resolve", func() bool {
			cur, err := jr.svc.Get(bg, queued.ID)
			return err == nil && cur.Status == downloads.Running
		})
		time.Sleep(30 * time.Millisecond)
		release()
		if d := jr.wait(queued.ID); d.Status != downloads.Done || d.Error != "" {
			t.Fatalf("resumed resolve: %+v", d.Download)
		}

		// Resumed fetch after simulated restart.
		h := jobstest.New(t, downloads.New())
		srv, musicDir := qobuzdltest.New(t), t.TempDir()
		inFetch := make(chan struct{})
		var fetchOnce sync.Once
		baseClient := srv.ClientOptions().HTTPClient
		blockingCDN := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, "/cdn/") {
				fetchOnce.Do(func() { close(inFetch) })
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return baseClient.Do(req.Clone(req.Context()))
		})}
		wire := func(sys *jobstest.Harness, s any, opt func(*qobuzdl.Options), startWait time.Duration) (*rig, *downloads.Service, func()) {
			dl := downloads.New()
			dl.KeepAlive = 20 * time.Millisecond
			r := newRig(t, func(r *rig) {
				r.srv, r.cfg.MusicDir, r.m = srv, musicDir, New(dl.Service())
				if startWait > 0 {
					r.m.StartWait = startWait
				}
				r.m.Options = opt
			})
			reg := source.NewRegistry()
			_ = reg.Add(r.s)
			closing := make(chan struct{})
			js := h.Sys
			if s != nil {
				js = s.(*jobstest.Harness).Sys
			}
			_ = dl.Init(module.Deps{Cfg: r.cfg, Log: dbtest.Discard, DB: h.DB, Jobs: js, Hub: r.hub, Sources: reg, Closing: closing})
			dl.Service().Now = h.Clock.Now
			_ = js.Register(downloads.Name, dl.JobTypes()...)
			return r, dl.Service(), func() { close(closing) }
		}
		r1, svc1, close1 := wire(h, nil, func(o *qobuzdl.Options) { srv.Configure(o); o.HTTPClient = blockingCDN }, 0)
		stopSys1 := h.Start(h.Sys)
		r1.up()
		q1, err := svc1.Queue(bg, downloads.QueueRequest{URL: "https://play.qobuz.com/album/" + qobuzdltest.AlbumCD, Origin: downloads.OriginWeb})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-inFetch:
		case <-time.After(testwait.For(5 * time.Second)):
			t.Fatal("never reached fetch")
		}
		close1()
		stopSys1()
		r1.stop()
		<-r1.done

		hold2, entered2 := make(chan struct{}), make(chan struct{})
		var rel2Once sync.Once
		rel2 := func() { rel2Once.Do(func() { close(hold2) }) }
		var startOnce atomic.Bool
		sys2 := h.NewSystem()
		dl2 := downloads.New()
		dl2.KeepAlive = 20 * time.Millisecond
		r2 := newRig(t, func(r *rig) {
			r.srv, r.cfg.MusicDir, r.m = srv, musicDir, New(dl2.Service())
			r.m.StartWait = 10 * time.Millisecond
			r.m.Options = func(o *qobuzdl.Options) {
				srv.Configure(o)
				if startOnce.CompareAndSwap(false, true) {
					close(entered2)
					<-hold2
				}
			}
		})
		reg2 := source.NewRegistry()
		_ = reg2.Add(r2.s)
		closing2 := make(chan struct{})
		t.Cleanup(func() { close(closing2) })
		_ = dl2.Init(module.Deps{Cfg: r2.cfg, Log: dbtest.Discard, DB: h.DB, Jobs: sys2, Hub: r2.hub, Sources: reg2, Closing: closing2})
		dl2.Service().Now = h.Clock.Now
		_ = sys2.Register(downloads.Name, dl2.JobTypes()...)
		r2.run()
		t.Cleanup(rel2)
		<-entered2
		t.Cleanup(h.Start(sys2))
		h.WaitFor("resumed fetch", func() bool {
			var state string
			return h.DB.R.Get(&state, `SELECT state FROM job_steps WHERE job_id = ? AND name = 'fetch'`, q1.JobID) == nil && state == "running"
		})
		time.Sleep(30 * time.Millisecond)
		rel2()
		jr2 := &jobRig{rig: r2, h: h, svc: dl2.Service()}
		if d := jr2.wait(q1.ID); d.Status != downloads.Done || d.Error != "" {
			t.Fatalf("resumed fetch: %+v", d.Download)
		}
	})
}
