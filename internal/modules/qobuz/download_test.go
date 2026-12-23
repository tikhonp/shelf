package qobuz

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	qobuzdl "github.com/tikhonp/qobuz-dl-go"
	"github.com/tikhonp/qobuz-dl-go/qobuzdltest"
	"github.com/tikhonp/shelf/internal/modules/downloads"
	"github.com/tikhonp/shelf/internal/source"
)

const formatMax = "qobuz:27"

func recorded() downloads.Downloaded { return downloads.Downloaded{Path: "qobuz/elsewhere"} }

func TestFormats(t *testing.T) {
	got := newRig(t).s.Formats()
	want := []source.Format{
		{ID: "qobuz:27", Label: "Max", Description: "Qobuz 27, FLAC up to 24-bit 192 kHz", Default: true, BitDepth: 24, SampleRate: 192000},
		{ID: "qobuz:7", Label: "24/96", Description: "Qobuz 7, FLAC up to 24-bit 96 kHz", BitDepth: 24, SampleRate: 96000},
		{ID: "qobuz:6", Label: "CD", Description: "Qobuz 6, FLAC 16-bit 44.1 kHz", BitDepth: 16, SampleRate: 44100},
		{ID: "qobuz:5", Label: "MP3 320", Description: "Qobuz 5, MP3 320 kbps"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
	r := newRig(t, func(r *rig) { r.cfg.Qobuz.Quality = 6 })
	if f, ok := source.DefaultFormat(r.s.Formats()); !ok || f.ID != "qobuz:6" || r.s.Formats()[0].ID != "qobuz:27" {
		t.Fatalf("%+v", r.s.Formats())
	}
}

func TestDownloadReportsResultsAndFormats(t *testing.T) {
	t.Run("multidisc reports", func(t *testing.T) {
		r := newRig(t).up()
		rec, res, err := r.download(source.KindAlbum, qobuzdltest.AlbumMultiDisc, formatMax, false)
		if err != nil || len(rec.plan) != 16 {
			t.Fatalf("err=%v plan=%d", err, len(rec.plan))
		}
		if p := rec.plan[15]; p.Position != 16 || p.Disc != 2 || p.ID != "47683525" || p.ISRC != "GBN9Y1100043" || p.Artist != "Pink Floyd" || p.Title == "" {
			t.Errorf("plan %+v", p)
		}
		for pos := 1; pos <= 16; pos++ {
			d := rec.last(pos)
			if rec.starts[pos] == 0 || rec.written[pos] == 0 || d.Err != nil || d.Skipped || d.Size == 0 ||
				d.Quality != (source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 192000, HiRes: true}) ||
				strings.Contains(d.Path, "[IN PROGRESS]") || !strings.HasPrefix(d.Path, res.Folders[0]+"/CD 0") || !r.exists(d.Path) {
				t.Errorf("track %d: %+v", pos, d)
			}
		}
		if !slices.ContainsFunc(rec.lines, func(l string) bool { return strings.HasPrefix(l, "info Downloading: Ummagumma") }) ||
			slices.ContainsFunc(rec.lines, func(l string) bool { return strings.HasSuffix(l, "\n") }) {
			t.Errorf("log %q", rec.lines)
		}
	})
	t.Run("album track and formats", func(t *testing.T) {
		r := newRig(t).up()
		rec, res, err := r.download(source.KindAlbum, qobuzdltest.AlbumHiRes96, formatMax, false)
		if err != nil {
			t.Fatal(err)
		}
		folder := "qobuz/Norah Jones - Begin Again (2019) [24B-96kHz]"
		wantWork := []string{"qobuz/[IN PROGRESS] " + folder[6:], folder, "qobuz/[INCOMPLETE] " + folder[6:]}
		if !slices.Equal(res.Folders, []string{folder}) || !slices.Equal(rec.working, wantWork) ||
			len(res.Files) != 7 || res.Files[0] != folder+"/01 - My Heart Is Full.flac" ||
			res.Tool != "qobuz-dl-go v0.1.6 porting qobuz-dl 2.7.4" || res.TrackNoun != "" {
			t.Fatalf("res=%+v working=%q", res, rec.working)
		}
		for _, f := range res.Files {
			if !r.exists(f) {
				t.Errorf("missing %s", f)
			}
		}
		if _, res, err = r.download(source.KindTrack, qobuzdltest.TrackSingle, formatMax, false); err != nil || len(res.Folders) != 1 || len(res.Files) != 1 || filepath.Dir(res.Files[0]) != res.Folders[0] {
			t.Fatalf("track: %+v, %v", res, err)
		}
		// Format selection + reuse login.
		r2 := newRig(t).up()
		lastFmt := func() string { c := r2.calls("track/getFileUrl"); return c[len(c)-1].Query.Get("format_id") }
		if rec, _, err := r2.download(source.KindAlbum, qobuzdltest.AlbumHiRes96, "qobuz:6", false); err != nil || lastFmt() != "6" || rec.last(1).Quality != (source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100}) {
			t.Fatalf("CD: %v %+v", err, rec.last(1))
		}
		if rec, _, err := r2.download(source.KindTrack, qobuzdltest.TrackSingle, "qobuz:5", false); err != nil || lastFmt() != "5" || rec.last(1).Quality != (source.Quality{Codec: "mp3"}) {
			t.Fatalf("MP3: %v %+v", err, rec.last(1))
		}
		if _, _, err := r2.download(source.KindAlbum, qobuzdltest.AlbumCD, "qobuz:6", false); err != nil || len(r2.calls("user/get")) != 1 {
			t.Fatalf("login count=%d err=%v", len(r2.calls("user/get")), err)
		}
		// Refusals.
		if _, _, err := r2.download(source.KindAlbum, qobuzdltest.AlbumCD, "qobuz:28", false); err == nil {
			t.Error("unknown format")
		}
		if _, _, err := r2.download(source.KindArtist, qobuzdltest.ArtistAlbums, formatMax, false); err == nil {
			t.Error("artist download")
		}
		if _, _, err := r2.download(source.KindPlaylist, qobuzdltest.PlaylistEmpty, formatMax, false); err == nil {
			t.Error("empty playlist")
		}
		if _, _, err := r2.download(source.KindAlbum, "nothing-here", formatMax, false); !errors.Is(err, source.ErrNotFound) {
			t.Errorf("unknown album: %v", err)
		}
	})
}

func TestForcePreservesUnrecognizedAudio(t *testing.T) {
	for _, tc := range []struct {
		name, ext, original string
	}{
		{"unrecognized header", ".flac", "unrecognized audio"},
		{"empty file", ".flac", ""},
		{"fallback to MP3", ".mp3", "unrecognized MP3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t).up()
			if tc.ext == ".mp3" {
				r.srv.Deliver(qobuzdltest.TrackSingle, 5)
			}
			_, res, err := r.download(source.KindTrack, qobuzdltest.TrackSingle, formatMax, false)
			if err != nil || len(res.Files) != 1 || filepath.Ext(res.Files[0]) != tc.ext {
				t.Fatalf("first download: %+v, %v", res, err)
			}
			path := filepath.Join(r.cfg.MusicDir, res.Files[0])
			if err := os.WriteFile(path, []byte(tc.original), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, force := range []bool{false, true} {
				rec, _, err := r.download(source.KindTrack, qobuzdltest.TrackSingle, formatMax, force)
				if got := rec.last(1); err != nil || !got.Skipped || got.Path != res.Files[0] || got.Size != int64(len(tc.original)) {
					t.Fatalf("force=%t: track=%+v, err=%v", force, got, err)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != tc.original {
					t.Fatalf("force=%t: existing file changed: size=%d, err=%v", force, len(got), err)
				}
			}
		})
	}
}

func TestPlaylistHistoryAndForce(t *testing.T) {
	t.Run("playlist m3u8 and skip recorded", func(t *testing.T) {
		r := newRig(t).up()
		rec, res, err := r.download(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false)
		folder := "qobuz/Top 10 Operas"
		m3u := folder + "/Top 10 Operas.m3u8"
		if err != nil || !slices.Equal(res.Folders, []string{folder}) || !slices.Contains(res.Files, m3u) || len(res.Files) != 11 {
			t.Fatalf("err=%v res=%+v", err, res)
		}
		if body, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, m3u)); err != nil || !strings.HasPrefix(string(body), "#EXTM3U") {
			t.Fatalf("m3u: %q %v", body, err)
		}
		if len(rec.plan) != 10 || rec.plan[9].Position != 10 || rec.plan[0].Disc != 0 || rec.plan[0].Artist != "Véronique Gens" {
			t.Fatalf("plan %+v", rec.plan)
		}
		r2 := newRig(t).up()
		p := r2.item(source.KindPlaylist, qobuzdltest.Playlist)
		r2.history.rows[ref(source.KindTrack, p.Tracks[1].ID)] = recorded()
		rec, res, err = r2.download(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false)
		if err != nil || !rec.last(2).Skipped || rec.last(2).Path != "" || rec.last(1).Skipped || rec.last(1).Path == "" || len(res.Files) != 10 {
			t.Fatalf("skip recorded: err=%v files=%d", err, len(res.Files))
		}
	})
	t.Run("resumed playlist", func(t *testing.T) {
		r := newRig(t, func(r *rig) { r.cfg.Qobuz.Workers = 1 }).up()
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		rec := newRecorder()
		var started atomic.Int32
		rec.onStart = func() {
			if started.Add(1) == 4 {
				cancel()
			}
		}
		if _, err := r.s.Download(ctx, r.request(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false), rec); !errors.Is(err, context.Canceled) {
			t.Fatalf("first run: %v", err)
		}
		rec, res, err := r.download(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false)
		if err != nil || !rec.last(1).Skipped || rec.last(1).Path != "" || rec.last(10).Skipped || rec.last(10).Path == "" {
			t.Fatalf("resumed: %v", err)
		}
		if body, err := os.ReadFile(filepath.Join(r.cfg.MusicDir, res.Folders[0], "Top 10 Operas.m3u8")); err != nil || strings.Count(string(body), "#EXTINF") != 10 {
			t.Fatalf("m3u8: %v", err)
		}
	})
	t.Run("ignore history for album, force playlist, failing history", func(t *testing.T) {
		r := newRig(t).up()
		album := ref(source.KindAlbum, qobuzdltest.AlbumHiRes96)
		if _, _, err := r.download(album.Kind, album.ID, formatMax, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.history.row(album); !ok {
			t.Fatal("album not recorded")
		}
		rec, res, err := r.download(album.Kind, album.ID, formatMax, false)
		if err != nil || slices.Contains(r.history.asked(), album) || len(res.Files) != 7 {
			t.Fatalf("second run: %v %+v", err, res)
		}
		for pos := 1; pos <= 7; pos++ {
			if d := rec.last(pos); !d.Skipped || d.Path == "" || d.Size == 0 || d.Quality.BitDepth != 24 {
				t.Errorf("track %d: %+v", pos, d)
			}
		}
		r2 := newRig(t).up()
		p := r2.item(source.KindPlaylist, qobuzdltest.Playlist)
		r2.history.rows[ref(source.KindTrack, p.Tracks[1].ID)] = recorded()
		rec, res, err = r2.download(source.KindPlaylist, qobuzdltest.Playlist, formatMax, true)
		if err != nil || len(r2.history.asked()) != 0 || rec.last(2).Skipped || rec.last(2).Path == "" || len(res.Files) != 11 || len(r2.history.rows) != 1 {
			t.Fatalf("force: %v files=%d", err, len(res.Files))
		}
		r2.history.err = errors.New("disk full")
		if _, _, err := r2.download(source.KindPlaylist, qobuzdltest.Playlist, formatMax, false); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("failing history: %v", err)
		}
	})
}

func TestDownloadFailuresCancelAndUnavailable(t *testing.T) {
	t.Run("partial and full failure", func(t *testing.T) {
		r := newRig(t).up()
		a := r.item(source.KindAlbum, qobuzdltest.AlbumHiRes96)
		r.srv.Fail404(a.Tracks[2].ID)
		rec, res, err := r.download(source.KindAlbum, qobuzdltest.AlbumHiRes96, formatMax, false)
		if err != nil || rec.last(3).Err == nil || rec.last(3).Path != "" || len(rec.dones[3]) != 1 ||
			rec.last(1).Err != nil || !strings.Contains(rec.last(1).Path, "[INCOMPLETE] ") || !r.exists(rec.last(1).Path) ||
			!strings.HasPrefix(res.Folders[0], "qobuz/[INCOMPLETE] ") || len(res.Files) != 6 {
			t.Fatalf("partial: err=%v res=%+v", err, res)
		}
		if _, ok := r.history.row(ref(source.KindAlbum, qobuzdltest.AlbumHiRes96)); ok {
			t.Error("partial recorded")
		}
		r2 := newRig(t).up()
		for _, tr := range r2.item(source.KindAlbum, qobuzdltest.AlbumHiRes96).Tracks {
			r2.srv.Fail404(tr.ID)
		}
		if rec, _, err := r2.download(source.KindAlbum, qobuzdltest.AlbumHiRes96, formatMax, false); err == nil || rec.last(7).Err == nil {
			t.Fatalf("all failed: %v", err)
		}
	})
	t.Run("preview, skipped reasons, cancel", func(t *testing.T) {
		r := newRig(t).up()
		for _, f := range formats {
			r.srv.Sample(qobuzdltest.TrackSingle, f.id)
		}
		if rec, _, err := r.download(source.KindTrack, qobuzdltest.TrackSingle, formatMax, false); !errors.Is(err, qobuzdl.ErrPreviewOnly) || !errors.Is(rec.last(1).Err, qobuzdl.ErrPreviewOnly) {
			t.Fatalf("preview: %v / %v", err, rec.last(1).Err)
		}
		r2 := newRig(t, func(r *rig) { r.cfg.Qobuz.Fallback = false }).up()
		if _, _, err := r2.download(source.KindAlbum, qobuzdltest.AlbumCD, formatMax, false); !errors.Is(err, errNoFormat) {
			t.Errorf("quality: %v", err)
		}
		r2.srv.EmptyAnswer(qobuzdltest.TrackSingle)
		if _, _, err := r2.download(source.KindTrack, qobuzdltest.TrackSingle, formatMax, false); !errors.Is(err, errDemo) {
			t.Errorf("demo: %v", err)
		}
		r3 := newRig(t).up()
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		rec := newRecorder()
		rec.onStart = cancel
		res, err := r3.s.Download(ctx, r3.request(source.KindAlbum, qobuzdltest.AlbumHiRes96, formatMax, false), rec)
		if !errors.Is(err, context.Canceled) || len(res.Folders) != 1 || !strings.HasPrefix(res.Folders[0], "qobuz/[INCOMPLETE] ") || !r3.s.Health(bg).OK {
			t.Fatalf("cancel: err=%v res=%+v health=%+v", err, res, r3.s.Health(bg))
		}
	})
	t.Run("non-streamable unavailable and playlist demo", func(t *testing.T) {
		r := newRig(t).up()
		rec := newRecorder()
		p := &progress{s: r.s, rep: rec, root: t.TempDir()}
		p.ReleaseStart(qobuzdl.ReleaseInfo{
			Album:  &qobuzdl.Album{Artist: qobuzdl.ArtistRef{Name: "Chris Potter"}, Tracks: []qobuzdl.Track{{ID: "1", Title: "A", Streamable: true}, {ID: "2", Title: "B"}}},
			Tracks: []qobuzdl.PlannedTrack{{ID: "1", Position: 1, Title: "A"}, {ID: "2", Position: 2, Title: "B"}},
		})
		if len(rec.plan) != 2 || rec.plan[0].Unavailable || !rec.plan[1].Unavailable {
			t.Fatalf("plan %+v", rec.plan)
		}
		p.TrackEnd(qobuzdl.TrackResult{Position: 2, Outcome: qobuzdl.OutcomeFailed, Err: errors.New("qobuzdl: demo track: getFileUrl answered nothing")})
		if got := rec.last(2); !got.Unavailable || got.Err != nil {
			t.Fatalf("demo unavailable: %+v", got)
		}
		p.TrackEnd(qobuzdl.TrackResult{Position: 2, Outcome: qobuzdl.OutcomeFailed, Err: qobuzdl.ErrUserUncredentialed})
		if got := rec.last(2); got.Unavailable || !errors.Is(got.Err, errStreamingAccess) {
			t.Fatalf("uncredentialed: %+v", got)
		}
		p.TrackEnd(qobuzdl.TrackResult{Position: 2, Outcome: qobuzdl.OutcomeFailed, Err: errors.New("connection reset")})
		if got := rec.last(2); got.Unavailable || got.Err == nil || got.Err.Error() != "connection reset" {
			t.Fatalf("network err: %+v", got)
		}
		p.TrackEnd(qobuzdl.TrackResult{Position: 2, Outcome: qobuzdl.OutcomeFailed, Err: errors.Join(qobuzdl.ErrPreviewOnly, qobuzdl.ErrTransfer)})
		if got := rec.last(2); got.Unavailable || !errors.Is(got.Err, qobuzdl.ErrTransfer) {
			t.Fatalf("joined transfer: %+v", got)
		}
		p.TrackEnd(qobuzdl.TrackResult{Position: 2, Outcome: qobuzdl.OutcomeFailed, Err: qobuzdl.ErrAuthentication})
		if got := rec.last(2); got.Unavailable || got.Err == nil || r.s.Health(bg).OK {
			t.Fatalf("expired auth: %+v", got)
		}
		prec := newRecorder()
		pp := &progress{s: r.s, rep: prec, root: t.TempDir(), unavailable: map[int]bool{2: true}}
		prec.Done(2, source.TrackResult{Skipped: true})
		prec.Done(3, source.TrackResult{Skipped: true})
		var res source.DownloadResult
		pp.collect(&qobuzdl.Result{
			Kind:     string(source.KindPlaylist),
			Releases: []qobuzdl.Release{{Status: qobuzdl.StatusDone}, {Status: qobuzdl.StatusSkipped, Skip: qobuzdl.SkipDemo}, {Status: qobuzdl.StatusSkipped, Skip: qobuzdl.SkipDemo}},
		}, &res)
		if got := prec.last(2); !got.Unavailable || got.Skipped || got.Err != nil {
			t.Fatalf("playlist unavailable: %+v", got)
		}
		if got := prec.last(3); got.Unavailable || got.Skipped || !errors.Is(got.Err, errDemo) {
			t.Fatalf("playlist demo: %+v", got)
		}
	})
}
