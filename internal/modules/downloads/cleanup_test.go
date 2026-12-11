package downloads

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/source"
)

type movingPlan struct {
	folder     string
	trackCount int // 0 means default 4
	avail      map[int]bool
	fail       map[int]string
	skipNoPath map[int]bool
	names      map[int]string
	subDirs    map[int]string
	quality    source.Quality
	err        error
	extras     []string
	emptyFile  map[int]bool
	symlinkTo  map[int]string // pos -> target relative to musicDir
	hardlinkTo map[int]string // pos -> target relative to musicDir
	trackNoun  string
}

type movingSource struct {
	id         string
	name       string
	rootFolder string

	mu   sync.Mutex
	plan movingPlan
}

func newMovingSource(id, name string) *movingSource {
	return &movingSource{id: id, name: name, rootFolder: id}
}

func (m *movingSource) set(p movingPlan) {
	m.mu.Lock()
	m.plan = p
	m.mu.Unlock()
}

func (m *movingSource) get() movingPlan {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.plan
}

func (m *movingSource) ID() string                           { return m.id }
func (m *movingSource) Name() string                         { return m.name }
func (m *movingSource) Folder() string                       { return m.rootFolder }
func (m *movingSource) Health(context.Context) source.Health { return source.Health{OK: true} }
func (m *movingSource) Formats() []source.Format {
	return []source.Format{
		{ID: m.id + ":alac", Label: "ALAC", Description: "ALAC", Default: true},
		{ID: m.id + ":atmos", Label: "Dolby Atmos", Description: "Dolby Atmos"},
	}
}

func (m *movingSource) Item(_ context.Context, ref source.Ref) (source.Item, error) {
	p := m.get()
	all := []source.Track{
		{ID: "s1", Position: 1, Disc: 1, Title: "Opening", ISRC: "XX0000000001"},
		{ID: "s2", Position: 2, Disc: 1, Title: "Second", ISRC: "XX0000000002"},
		{ID: "s3", Position: 3, Disc: 1, Title: "Third", ISRC: "XX0000000003"},
		{ID: "s4", Position: 4, Disc: 2, Title: "Finale", ISRC: "XX0000000004"},
		{ID: "s5", Position: 5, Disc: 2, Title: "Bonus", ISRC: "XX0000000005"},
	}
	n := p.trackCount
	if n <= 0 {
		n = 4
	}
	tracks := make([]source.Track, n)
	copy(tracks, all[:n])
	for i := range tracks {
		if p.avail != nil && !p.avail[tracks[i].Position] {
			tracks[i].Unavailable = true
		}
	}
	return source.Item{
		Ref: ref, Title: "Original Score", Artist: "Justice", TrackCount: len(tracks), Tracks: tracks,
	}, nil
}

func (m *movingSource) Download(_ context.Context, req source.DownloadRequest, rep source.Reporter) (source.DownloadResult, error) {
	p := m.get()
	if p.err != nil {
		return source.DownloadResult{Tool: "test"}, p.err
	}
	q := p.quality
	if q.IsZero() {
		q = source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 44100, HiRes: true}
	}
	noun := p.trackNoun
	if noun == "" {
		noun = "song"
	}
	absFolder := filepath.Join(req.MusicDir, filepath.FromSlash(p.folder))
	if err := os.MkdirAll(absFolder, 0o755); err != nil {
		return source.DownloadResult{}, err
	}
	for _, extra := range p.extras {
		ep := filepath.Join(absFolder, filepath.FromSlash(extra))
		_ = os.MkdirAll(filepath.Dir(ep), 0o755)
		_ = os.WriteFile(ep, []byte("extra"), 0o644)
	}
	n := p.trackCount
	if n <= 0 {
		n = 4
	}
	res := source.DownloadResult{Folders: []string{p.folder}, Tool: "test", TrackNoun: noun}
	for pos := 1; pos <= n; pos++ {
		if p.avail != nil && !p.avail[pos] {
			rep.Done(pos, source.TrackResult{Unavailable: true})
			continue
		}
		if msg := p.fail[pos]; msg != "" {
			rep.Done(pos, source.TrackResult{Err: errors.New(msg)})
			continue
		}
		if p.skipNoPath[pos] {
			rep.Done(pos, source.TrackResult{Skipped: true})
			continue
		}
		name := p.names[pos]
		if name == "" {
			name = "0" + string(rune('0'+pos)) + ". Track.flac"
		}
		rel := p.folder + "/" + name
		if sub := p.subDirs[pos]; sub != "" {
			rel = p.folder + "/" + sub + "/" + name
		}
		full := filepath.Join(req.MusicDir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_, statErr := os.Lstat(full)
		skipped := statErr == nil
		size := int64(5)
		if !skipped {
			switch {
			case p.symlinkTo[pos] != "":
				_ = os.Symlink(filepath.Join(req.MusicDir, filepath.FromSlash(p.symlinkTo[pos])), full)
			case p.hardlinkTo[pos] != "":
				_ = os.Link(filepath.Join(req.MusicDir, filepath.FromSlash(p.hardlinkTo[pos])), full)
			case p.emptyFile[pos]:
				_ = os.WriteFile(full, nil, 0o644)
				size = 0
			default:
				_ = os.WriteFile(full, []byte("audio"), 0o644)
			}
		}
		res.Files = append(res.Files, rel)
		rep.Done(pos, source.TrackResult{Path: rel, Quality: q, Size: size, Skipped: skipped})
	}
	return res, nil
}

type scannerFunc func(context.Context) error

func (f scannerFunc) RequestScan(ctx context.Context) error { return f(ctx) }

type fakeMissing struct {
	mu      sync.Mutex
	calls   []string
	handler func(folder string, call int) (int, bool, error)
}

func (f *fakeMissing) RemoveMissing(_ context.Context, folder string) (int, bool, error) {
	f.mu.Lock()
	f.calls = append(f.calls, folder)
	n := len(f.calls)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(folder, n)
	}
	return 1, false, nil
}

func (f *fakeMissing) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func newMovingRig(t *testing.T) (*rig, *movingSource, *fakeMissing) {
	t.Helper()
	r := newRig(t)
	r.svc.PurgeWait = 5 * time.Millisecond
	ms := newMovingSource("moving", "Moving")
	if err := r.reg.Add(ms); err != nil {
		t.Fatal(err)
	}
	fm := &fakeMissing{}
	r.svc.SetMissingRemover(fm)
	r.start()
	return r, ms, fm
}

func dirExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	return err == nil
}

func TestSupersededFolderCleanup(t *testing.T) {
	ref := source.Ref{Source: "moving", Kind: source.KindAlbum, ID: "6827656134"}

	t.Run("retry partial to done in new folder removes old folder and purges Navidrome", func(t *testing.T) {
		r, ms, fm := newMovingRig(t)
		var tries atomic.Int32
		fm.handler = func(_ string, _ int) (int, bool, error) {
			if tries.Add(1) == 1 {
				return 0, false, nil
			}
			return 2, false, nil
		}
		oldFolder := "moving/Justice - Original Score (2026)[16B-44.1kHz]"
		newFolder := "moving/Justice - Original Score (2026)[24B-44.1kHz]"
		ms.set(movingPlan{
			folder:  oldFolder,
			avail:   map[int]bool{1: true, 3: true},
			names:   map[int]string{1: "01. Opening [From Score].flac", 3: "03. Third [From Score].flac"},
			quality: source.Quality{Codec: "flac", BitDepth: 16, SampleRate: 44100},
			extras:  []string{"01. Opening [From Score].lrc", "cover.jpg", "animated.mp4"},
		})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		det := r.get(d.ID)
		if det.Status != Partial || det.TracksDone != 2 || det.TracksUnavailable != 2 || det.Folder != oldFolder {
			t.Fatalf("first run: %+v", det.Download)
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder missing after first run")
		}

		// Retry after full album releases in 24-bit with updated track titles.
		ms.set(movingPlan{
			folder:  newFolder,
			avail:   map[int]bool{1: true, 2: true, 3: true, 4: true},
			names:   map[int]string{1: "01. Opening.flac", 2: "02. Second.flac", 3: "03. Third.flac", 4: "04. Finale.flac"},
			quality: source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 44100, HiRes: true},
		})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		det = r.get(d.ID)
		if det.Status != Done || det.TracksDone != 4 || det.Folder != newFolder {
			t.Fatalf("after retry: %+v", det.Download)
		}
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old superseded folder still exists")
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, newFolder)) {
			t.Fatal("new folder missing")
		}
		if got := r.count(`SELECT count(*) FROM download_folders WHERE folder = '` + oldFolder + `'`); got != 0 {
			t.Fatalf("download_folders still has old folder: %d", got)
		}
		if got := r.count(`SELECT count(*) FROM download_folders WHERE folder = '` + newFolder + `'`); got != 1 {
			t.Fatalf("download_folders missing new folder: %d", got)
		}
		var itemPath string
		if err := r.h.DB.R.Get(&itemPath, `SELECT path FROM downloaded_items WHERE item_id = ?`, ref.ID); err != nil || itemPath != newFolder {
			t.Fatalf("downloaded_items path = %q err = %v", itemPath, err)
		}
		lines, _ := r.h.Sys.LogAfter(bg, det.JobID, 0, 500)
		foundLog := false
		for _, l := range lines {
			if strings.Contains(l.Text, "Removed superseded folder "+oldFolder) {
				foundLog = true
			}
		}
		if !foundLog {
			t.Fatalf("job log missing removal notice: %+v", lines)
		}
		// Advance the fake clock past the initial delay and the deferred retry.
		r.h.Clock.Advance(r.svc.PurgeWait)
		r.h.Sys.Kick()
		r.h.Drain()
		r.h.Clock.Advance(r.svc.PurgeWait)
		r.h.Sys.Kick()
		r.h.Drain()
		if calls := fm.list(); len(calls) != 2 || calls[0] != oldFolder || calls[1] != oldFolder {
			t.Fatalf("purge calls = %v", calls)
		}
	})

	t.Run("retry partial to partial with added track removes old folder when all prior tracks covered", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true, 3: true}})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()

		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if det := r.get(d.ID); det.Status != Partial || det.TracksDone != 3 || det.TracksUnavailable != 1 || det.Folder != newFolder {
			t.Fatalf("partial retry: %+v", det.Download)
		}
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder should be removed when new partial covers all prior tracks")
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, newFolder)) {
			t.Fatal("new folder missing")
		}
	})

	t.Run("partial replacing prior done folder clears stale downloaded_items row", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, trackCount: 4, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
		r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		if got := r.count(`SELECT count(*) FROM downloaded_items WHERE item_id = '6827656134'`); got != 1 {
			t.Fatalf("expected downloaded_items row, got %d", got)
		}
		// Album gained a 5th unreleased track; force download covers all 4 original tracks.
		ms.set(movingPlan{folder: newFolder, trackCount: 5, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
		d2 := r.queue(QueueRequest{Ref: ref, Force: true})
		r.h.Drain()
		if det := r.get(d2.ID); det.Status != Partial || det.TracksDone != 4 || det.TracksUnavailable != 1 {
			t.Fatalf("force partial: %+v", det.Download)
		}
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder should be removed")
		}
		if got := r.count(`SELECT count(*) FROM downloaded_items WHERE item_id = '6827656134'`); got != 0 {
			t.Fatalf("stale downloaded_items row not removed, got %d", got)
		}
	})

	t.Run("done retry missing a previously downloaded track keeps old folder", func(t *testing.T) {
		r, ms, fm := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, trackCount: 4, avail: map[int]bool{1: true, 4: true}})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()

		// Catalog dropped track 4 (s4); retry finishes Done with tracks 1..3.
		ms.set(movingPlan{folder: newFolder, trackCount: 3, avail: map[int]bool{1: true, 2: true, 3: true}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if det := r.get(d.ID); det.Status != Done || det.TracksDone != 3 {
			t.Fatalf("done retry: %+v", det.Download)
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder containing dropped track s4 should have been kept")
		}
		if calls := fm.list(); len(calls) != 0 {
			t.Fatalf("unexpected purge calls %v", calls)
		}
	})

	t.Run("partial retry with failure or missing prior track keeps old folder until later retry completes", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true, 3: true}})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()

		// Retry 1: track 3 fails with a transient error -> must keep oldFolder.
		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true}, fail: map[int]string{3: "cdn timeout"}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder was deleted despite track 3 failing")
		}
		if got := r.count(`SELECT count(*) FROM download_folders WHERE download_id = 1`); got != 2 {
			t.Fatalf("expected both folders tracked, got %d", got)
		}

		// Retry 2: track 3 is now unavailable (no error, still missing prior track 3) -> must keep oldFolder.
		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder was deleted despite missing prior track 3")
		}

		// Retry 3: all tracks succeed -> oldFolder is finally removed.
		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder should have been removed after retry 3 completed")
		}
		if got := r.count(`SELECT count(*) FROM download_folders WHERE folder = '` + oldFolder + `'`); got != 0 {
			t.Fatalf("old folder still in download_folders: %d", got)
		}
	})

	t.Run("failed retry writing no files preserves folder and old files", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true, 3: true}})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()

		ms.set(movingPlan{err: errors.New("wrapper signed out")})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		det := r.get(d.ID)
		if det.Status != Failed || det.Folder != oldFolder || det.ProvenancePath != "" {
			t.Fatalf("failed retry: %+v", det.Download)
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder removed on failed retry")
		}

		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old folder not removed after subsequent retry succeeded")
		}
	})

	t.Run("new download for partial album supersedes old partial folder", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true}})
		r.queue(QueueRequest{Ref: ref})
		r.h.Drain()

		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
		d2 := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		if det := r.get(d2.ID); det.Status != Done || det.Folder != newFolder {
			t.Fatalf("second download: %+v", det.Download)
		}
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("old partial folder was not removed by new download")
		}
	})

	t.Run("force redownload replaces same format but preserves different format", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		alac16 := "moving/Score [16B-44.1kHz]"
		atmos := "moving/Score [Dolby Atmos]"
		alac24 := "moving/Score [24B-44.1kHz]"
		all := map[int]bool{1: true, 2: true, 3: true, 4: true}

		ms.set(movingPlan{folder: alac16, avail: all})
		r.queue(QueueRequest{Ref: ref, Format: "moving:alac"})
		r.h.Drain()

		// Different format: keep completed ALAC folder.
		ms.set(movingPlan{folder: atmos, avail: all})
		r.queue(QueueRequest{Ref: ref, Format: "moving:atmos", Force: true})
		r.h.Drain()
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, alac16)) {
			t.Fatal("completed ALAC folder should be preserved when downloading Dolby Atmos")
		}

		// Same format (ALAC): replace old ALAC folder, still keep Atmos folder.
		ms.set(movingPlan{folder: alac24, avail: all})
		r.queue(QueueRequest{Ref: ref, Format: "moving:alac", Force: true})
		r.h.Drain()
		if dirExists(t, filepath.Join(r.cfg.MusicDir, alac16)) {
			t.Fatal("old ALAC folder should be removed by same-format force download")
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, atmos)) {
			t.Fatal("Dolby Atmos folder should still be preserved")
		}
		if !dirExists(t, filepath.Join(r.cfg.MusicDir, alac24)) {
			t.Fatal("new ALAC folder missing")
		}
	})

	t.Run("multi-disc subfolder layout cleans up superseded folder", func(t *testing.T) {
		r, ms, _ := newMovingRig(t)
		oldFolder := "moving/[INCOMPLETE] Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-96kHz]"
		subs := map[int]string{1: "CD 01", 2: "CD 01", 3: "CD 01", 4: "CD 02"}
		ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true, 4: true}, subDirs: subs})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()

		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}, subDirs: subs})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if dirExists(t, filepath.Join(r.cfg.MusicDir, oldFolder)) {
			t.Fatal("multi-disc superseded folder was not removed")
		}
	})

	t.Run("prior folder already gone on disk prunes download_folders without purge", func(t *testing.T) {
		r, ms, fm := newMovingRig(t)
		oldFolder := "moving/Score [16B-44.1kHz]"
		newFolder := "moving/Score [24B-44.1kHz]"
		ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true}})
		d := r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		if err := os.RemoveAll(filepath.Join(r.cfg.MusicDir, oldFolder)); err != nil {
			t.Fatal(err)
		}
		ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
		if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		r.h.Clock.Advance(r.svc.PurgeWait)
		r.h.Sys.Kick()
		r.h.Drain()
		if got := r.count(`SELECT count(*) FROM download_folders WHERE folder = '` + oldFolder + `'`); got != 0 {
			t.Fatalf("download_folders still has missing folder: %d", got)
		}
		if calls := fm.list(); len(calls) != 0 {
			t.Fatalf("unexpected purge calls for pre-missing folder: %v", calls)
		}
	})

	t.Run("crash recovery after removal intent finishes cleanup and queues purge", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			partialRemove bool
			injectUnsafe  bool
			cancelCtx     bool
		}{
			{name: "already deleted"},
			{name: "partially deleted without shelf.txt", partialRemove: true},
			{name: "partially deleted with unexpected audio file refused", partialRemove: true, injectUnsafe: true},
			{name: "canceled finish after removal still requests scan", cancelCtx: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRig(t)
				r.svc.PurgeWait = 5 * time.Millisecond
				ms := newMovingSource("moving", "Moving")
				if err := r.reg.Add(ms); err != nil {
					t.Fatal(err)
				}
				fm := &fakeMissing{}
				r.svc.SetMissingRemover(fm)
				var scanCalls atomic.Int32
				var scanCtxErr atomic.Bool
				r.svc.SetScanner(scannerFunc(func(ctx context.Context) error {
					scanCalls.Add(1)
					if ctx.Err() != nil {
						scanCtxErr.Store(true)
					}
					return ctx.Err()
				}))

				oldFolder := "moving/Score [16B-44.1kHz]"
				newFolder := "moving/Score [24B-44.1kHz]"
				absOld := filepath.Join(r.cfg.MusicDir, filepath.FromSlash(oldFolder))
				absNew := filepath.Join(r.cfg.MusicDir, filepath.FromSlash(newFolder))
				_ = os.MkdirAll(absNew, 0o755)
				_ = os.WriteFile(filepath.Join(absNew, "01. Track.flac"), []byte("audio"), 0o644)
				if tc.partialRemove {
					_ = os.MkdirAll(absOld, 0o755)
					_ = os.WriteFile(filepath.Join(absOld, "01. Track.flac"), []byte("leftover"), 0o644)
					if tc.injectUnsafe {
						_ = os.WriteFile(filepath.Join(absOld, "99. AddedWhileStopped.flac"), []byte("user"), 0o644)
					}
				}

				res, err := r.h.DB.W.Exec(`
					INSERT INTO downloads (source, kind, item_id, format, status, folder, origin, created_at)
					VALUES ('moving', 'album', '6827656134', 'moving:alac', 'running', ?, 'web', '2026-12-02T00:00:00.000Z')`, newFolder)
				if err != nil {
					t.Fatal(err)
				}
				did, _ := res.LastInsertId()
				if _, err := r.h.DB.W.Exec(`INSERT INTO download_folders (download_id, folder) VALUES (?, ?), (?, ?)`, did, oldFolder, did, newFolder); err != nil {
					t.Fatal(err)
				}
				if _, err := r.h.DB.W.Exec(`
					INSERT INTO download_tracks (download_id, position, disc, item_id, title, status, path, codec, bit_depth, sample_rate, size)
					VALUES (?, 1, 1, 's1', 'Opening', 'done', ?, 'flac', 24, 44100, 5)`, did, newFolder+"/01. Track.flac"); err != nil {
					t.Fatal(err)
				}
				if _, err := r.h.DB.W.Exec(`
					INSERT INTO downloaded_items (source, kind, item_id, download_id, quality, path, imported, at)
					VALUES ('moving', 'album', '6827656134', ?, 'FLAC 16/44.1', ?, 0, '2026-12-02T00:00:00.000Z')`, did, oldFolder); err != nil {
					t.Fatal(err)
				}

				e, err := r.h.Sys.EnqueueNow(bg, jobs.Request{
					Type: JobType,
					Payload: payload{
						DownloadID: did,
						Result:     &resultInfo{Folders: []string{newFolder}, Tool: "test", TrackNoun: "song"},
						Removing:   []removingFolder{{Folder: oldFolder, ExpectedAudio: map[string]int{"01. Track.flac": 1}}},
					},
					CreatedBy: "web",
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.h.DB.W.Exec(`
					UPDATE job_steps SET state = 'succeeded' WHERE job_id = ? AND name IN ('resolve', 'fetch')`, e.ID); err != nil {
					t.Fatal(err)
				}
				if tc.cancelCtx {
					// Simulate SIGTERM arriving mid-cleanup (right as surveyRemovable
					// runs before SavePayload and deletion) and verify finish still
					// commits the DB transaction, queues downloads.purge, and calls
					// RequestScan with an uncanceled context.
					_ = os.MkdirAll(absOld, 0o755)
					_ = os.WriteFile(filepath.Join(absOld, "01. Track.flac"), []byte("audio"), 0o644)
					_ = os.WriteFile(filepath.Join(absOld, ProvenanceFile), []byte(
						"Music Shelf download 1\nSource: Moving\nKind: album\nSource ID: 6827656134\nTracks:\n  1  01. Track.flac  song s1  FLAC 16/44.1  done\n"), 0o644)
					var finishErr error
					if err := r.h.Sys.Register("test", jobs.Type{
						Name: "test.cancel_finish", Queue: jobs.QueueSystem, MaxAttempts: 1,
						Steps: []jobs.Step{{Name: "run", Run: func(ctx context.Context, run *jobs.Run) error {
							cctx, cancel := context.WithCancel(ctx)
							defer cancel()
							prevUID := currentUID
							currentUID = func() int {
								cancel()
								return prevUID()
							}
							defer func() { currentUID = prevUID }()
							finishErr = r.svc.finish(cctx, run)
							return finishErr
						}}},
					}); err != nil {
						t.Fatal(err)
					}
					if _, err := r.h.Sys.EnqueueNow(bg, jobs.Request{
						Type: "test.cancel_finish",
						Payload: payload{
							DownloadID: did,
							Result:     &resultInfo{Folders: []string{newFolder}, Tool: "test", TrackNoun: "song"},
						},
						CreatedBy: "web",
					}); err != nil {
						t.Fatal(err)
					}
					_ = r.h.Sys.Cancel(bg, e.ID, "test")
					r.start()
					r.h.Drain()
					if finishErr != nil {
						t.Fatalf("finish with mid-cleanup cancel: %v", finishErr)
					}
					if dirExists(t, absOld) {
						t.Fatal("old folder should have been removed")
					}
					if scanCalls.Load() != 1 || scanCtxErr.Load() {
						t.Fatalf("scanCalls=%d scanCtxErr=%v", scanCalls.Load(), scanCtxErr.Load())
					}
					if got := r.count(`SELECT count(*) FROM jobs WHERE type = '` + PurgeJobType + `'`); got != 1 {
						t.Fatalf("expected 1 purge job, got %d", got)
					}
					return
				}

				r.start()
				r.h.Drain()
				r.h.Clock.Advance(r.svc.PurgeWait)
				r.h.Sys.Kick()
				r.h.Drain()

				if tc.injectUnsafe {
					if !dirExists(t, absOld) {
						t.Fatal("resumed removal should refuse folder with unexpected audio file")
					}
					if calls := fm.list(); len(calls) != 0 {
						t.Fatalf("unexpected purge calls %v", calls)
					}
					return
				}
				if dirExists(t, absOld) {
					t.Fatal("partial leftover folder should have been removed on resume")
				}
				if got := r.count(`SELECT count(*) FROM download_folders WHERE folder = '` + oldFolder + `'`); got != 0 {
					t.Fatalf("download_folders still has %s: %d", oldFolder, got)
				}
				if calls := fm.list(); len(calls) != 1 || calls[0] != oldFolder {
					t.Fatalf("expected Navidrome purge call on resume, got %v", calls)
				}
			})
		}
	})

	t.Run("safety checks keep old folder when unsafe", func(t *testing.T) {
		cases := []struct {
			name       string
			rootFolder string
			oldFolder  string
			newFolder  string
			setup      func(t *testing.T, r *rig, oldFolder string)
			plan2      func(newFolder string) movingPlan
		}{
			{
				name: "missing shelf.txt",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					_ = os.Remove(filepath.Join(r.cfg.MusicDir, oldFolder, ProvenanceFile))
				},
			},
			{
				name: "extra unlisted audio file",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					_ = os.WriteFile(filepath.Join(r.cfg.MusicDir, oldFolder, "99. Bonus.flac"), []byte("user"), 0o644)
				},
			},
			{
				name: "same basename audio file in unexpected subfolder",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					other := filepath.Join(r.cfg.MusicDir, oldFolder, "Other album")
					_ = os.MkdirAll(other, 0o755)
					_ = os.WriteFile(filepath.Join(other, "01. Track.flac"), []byte("unrelated"), 0o644)
				},
			},
			{
				name: "duplicate basename exceeding shelf.txt count in disc folder",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					cd := filepath.Join(r.cfg.MusicDir, oldFolder, "CD 01")
					_ = os.MkdirAll(cd, 0o755)
					_ = os.WriteFile(filepath.Join(cd, "01. Track.flac"), []byte("extra copy"), 0o644)
				},
			},
			{
				name: "nested shelf.txt inside subfolder",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					sub := filepath.Join(r.cfg.MusicDir, oldFolder, "CD 01")
					_ = os.MkdirAll(sub, 0o755)
					_ = os.WriteFile(filepath.Join(sub, ProvenanceFile), []byte("Music Shelf download 9\n"), 0o644)
				},
			},
			{
				name: "shelf.txt lists another release",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					other := "Music Shelf download 999\nSource: Moving\nKind: album\nSource ID: other-album\nTracks:\n  1  01. Other.flac  done\n"
					_ = AppendProvenance(filepath.Join(r.cfg.MusicDir, oldFolder), 999, other)
				},
			},
			{
				name: "shared folder in downloaded_items",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					_ = r.svc.RecordDownloaded(bg, Downloaded{
						Ref:  source.Ref{Source: "moving", Kind: source.KindTrack, ID: "other-track"},
						Path: oldFolder,
					})
				},
			},
			{
				name:      "non-ASCII nested shared folder in downloaded_items",
				oldFolder: "moving/Бах - Сюиты [16B-44.1kHz]",
				newFolder: "moving/Бах - Сюиты [24B-96kHz]",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					_ = r.svc.RecordDownloaded(bg, Downloaded{
						Ref:  source.Ref{Source: "moving", Kind: source.KindAlbum, ID: "other-bach"},
						Path: oldFolder + "/CD 01",
					})
				},
			},
			{
				name: "symlink inside old folder",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					_ = os.Symlink("/tmp", filepath.Join(r.cfg.MusicDir, oldFolder, "link"))
				},
			},
			{
				name: "old folder itself is a symlink",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					absOld := filepath.Join(r.cfg.MusicDir, filepath.FromSlash(oldFolder))
					realTarget := filepath.Join(r.cfg.MusicDir, "moving", "RealTarget")
					if err := os.Rename(absOld, realTarget); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(realTarget, absOld); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:      "symlink ancestor between MusicDir and old folder",
				oldFolder: "moving/ArtistLink/Score [16B-44.1kHz]",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					artistDir := filepath.Join(r.cfg.MusicDir, "moving", "ArtistLink")
					realArtist := filepath.Join(r.cfg.MusicDir, "moving", "RealArtist")
					if err := os.Rename(artistDir, realArtist); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(realArtist, artistDir); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "new track is a symlink into old folder",
				plan2: func(newFolder string) movingPlan {
					return movingPlan{
						folder:    newFolder,
						avail:     map[int]bool{1: true, 2: true, 3: true, 4: true},
						symlinkTo: map[int]string{1: "moving/Score [16B-44.1kHz]/01. Track.flac"},
					}
				},
			},
			{
				name: "new track is a hard link to old folder file",
				plan2: func(newFolder string) movingPlan {
					return movingPlan{
						folder:     newFolder,
						avail:      map[int]bool{1: true, 2: true, 3: true, 4: true},
						hardlinkTo: map[int]string{1: "moving/Score [16B-44.1kHz]/01. Track.flac"},
					}
				},
			},
			{
				name: "new track is an empty zero-byte file",
				plan2: func(newFolder string) movingPlan {
					return movingPlan{
						folder:    newFolder,
						avail:     map[int]bool{1: true, 2: true, 3: true, 4: true},
						emptyFile: map[int]bool{1: true},
					}
				},
			},
			{
				name: "new run has skipped track without file path",
				plan2: func(newFolder string) movingPlan {
					return movingPlan{
						folder:     newFolder,
						avail:      map[int]bool{1: true, 2: true, 3: true, 4: true},
						skipNoPath: map[int]bool{1: true},
					}
				},
			},
			{
				name: "another download busy on old folder",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					r.svc.work(99999, oldFolder)
				},
			},
			{
				name:      "top-level folder refused",
				oldFolder: "moving",
				newFolder: "other/Score [24B-44.1kHz]",
			},
			{
				name:       "nested configured source root refused",
				rootFolder: "library/moving",
				oldFolder:  "library/moving",
				newFolder:  "other/Score [24B-44.1kHz]",
			},
			{
				name:       "ancestor of nested configured source root refused",
				rootFolder: "a/b/moving",
				oldFolder:  "a/b",
				newFolder:  "other/Score [24B-44.1kHz]",
			},
			{
				name:      "old folder is parent of new folder",
				oldFolder: "moving/Score",
				newFolder: "moving/Score/CD 01",
			},
			{
				name:      "old folder is child of new folder",
				oldFolder: "moving/Score/CD 01",
				newFolder: "moving/Score",
			},
			{
				name: "foreign UID owns old folder",
				setup: func(t *testing.T, _ *rig, _ string) {
					prev := currentUID
					currentUID = func() int { return prev() + 1 }
					t.Cleanup(func() { currentUID = prev })
				},
			},
			{
				name: "unwritable old folder refused",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					if os.Geteuid() == 0 {
						t.Skip("root ignores directory mode permissions")
					}
					absOld := filepath.Join(r.cfg.MusicDir, filepath.FromSlash(oldFolder))
					if err := os.Chmod(absOld, 0o555); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(absOld, 0o755) })
				},
			},
			{
				name:      "unwritable parent folder refused",
				oldFolder: "moving/LockedParent/Score [16B-44.1kHz]",
				setup: func(t *testing.T, r *rig, oldFolder string) {
					if os.Geteuid() == 0 {
						t.Skip("root ignores directory mode permissions")
					}
					parent := filepath.Dir(filepath.Join(r.cfg.MusicDir, filepath.FromSlash(oldFolder)))
					if err := os.Chmod(parent, 0o555); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r, ms, fm := newMovingRig(t)
				if tc.rootFolder != "" {
					ms.rootFolder = tc.rootFolder
				}
				oldFolder := tc.oldFolder
				if oldFolder == "" {
					oldFolder = "moving/Score [16B-44.1kHz]"
				}
				newFolder := tc.newFolder
				if newFolder == "" {
					newFolder = "moving/Score [24B-44.1kHz]"
				}
				ms.set(movingPlan{folder: oldFolder, avail: map[int]bool{1: true}})
				d := r.queue(QueueRequest{Ref: ref})
				r.h.Drain()
				if tc.setup != nil {
					tc.setup(t, r, oldFolder)
				}
				if tc.plan2 != nil {
					ms.set(tc.plan2(newFolder))
				} else {
					ms.set(movingPlan{folder: newFolder, avail: map[int]bool{1: true, 2: true, 3: true, 4: true}})
				}
				if _, err := r.svc.Retry(bg, d.ID, "web"); err != nil {
					t.Fatal(err)
				}
				r.h.Drain()
				if !dirExists(t, filepath.Join(r.cfg.MusicDir, filepath.FromSlash(oldFolder))) {
					t.Fatalf("%s: old folder should have been kept", tc.name)
				}
				if calls := fm.list(); len(calls) != 0 {
					t.Fatalf("%s: unexpected purge calls %v", tc.name, calls)
				}
			})
		}
	})

	t.Run("forget clears nested non-ASCII download_folders and purge handles purges-always and max tries", func(t *testing.T) {
		r, ms, fm := newMovingRig(t)
		parentFolder := "moving/Бах - Сюиты"
		childFolder := parentFolder + "/CD 01"
		ms.set(movingPlan{folder: childFolder, avail: map[int]bool{1: true}})
		r.queue(QueueRequest{Ref: ref})
		r.h.Drain()
		_ = r.svc.RecordDownloaded(bg, Downloaded{
			Ref:  source.Ref{Source: "moving", Kind: source.KindAlbum, ID: "bach-child"},
			Path: childFolder,
		})
		if got := r.count(`SELECT count(*) FROM download_folders`); got != 1 {
			t.Fatalf("download_folders = %d", got)
		}
		forgot, err := r.svc.Forget(bg, parentFolder)
		if err != nil || forgot != 1 {
			t.Fatalf("forget = %d err = %v", forgot, err)
		}
		if got := r.count(`SELECT count(*) FROM download_folders`); got != 0 {
			t.Fatalf("download_folders after forget = %d", got)
		}

		// Purge job stops immediately when Navidrome purges missing by itself.
		fm.handler = func(string, int) (int, bool, error) { return 0, true, nil }
		j1, err := r.h.Sys.EnqueueNow(bg, jobs.Request{
			Type: PurgeJobType, Payload: purgePayload{Folder: childFolder}, CreatedBy: "test",
		})
		if err != nil {
			t.Fatal(err)
		}
		r.h.Drain()
		if st := r.job(j1.ID).State; st != jobs.Succeeded || len(fm.list()) != 1 {
			t.Fatalf("purges=true: state=%s calls=%d", st, len(fm.list()))
		}

		// Purge job retries up to purgeTries on errors and ends cleanly.
		var errCalls atomic.Int32
		fm.handler = func(string, int) (int, bool, error) {
			errCalls.Add(1)
			return 0, false, errors.New("navidrome down")
		}
		j2, err := r.h.Sys.EnqueueNow(bg, jobs.Request{
			Type: PurgeJobType, Payload: purgePayload{Folder: "moving/Other"}, CreatedBy: "test",
		})
		if err != nil {
			t.Fatal(err)
		}
		for range purgeTries {
			r.h.Drain()
			r.h.Clock.Advance(r.svc.PurgeWait)
			r.h.Sys.Kick()
		}
		r.h.Drain()
		if st := r.job(j2.ID).State; st != jobs.Succeeded || int(errCalls.Load()) != purgeTries {
			t.Fatalf("max tries: state=%s calls=%d", st, errCalls.Load())
		}
	})
}

func TestDownloadFoldersMigration(t *testing.T) {
	d := dbtest.Open(t)
	m := New()
	if err := db.MigrateUp(bg, d, dbtest.Discard, m); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateDown(bg, d, dbtest.Discard, m); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.Exec(`
		INSERT INTO downloads (source, kind, item_id, format, status, folder, origin, created_at)
		VALUES ('applemusic', 'album', '1', 'applemusic:alac', 'partial', 'apple-music/Album [16B-44.1kHz]', 'web', '2026-12-02T00:00:00.000Z'),
		       ('applemusic', 'album', '2', 'applemusic:alac', 'failed', '', 'web', '2026-12-02T00:00:00.000Z'),
		       ('applemusic', 'album', '3', 'applemusic:alac', 'skipped', 'apple-music/Skipped [24B-44.1kHz]', 'web', '2026-12-02T00:00:00.000Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateUp(bg, d, dbtest.Discard, m); err != nil {
		t.Fatal(err)
	}
	var folders []string
	if err := d.R.Select(&folders, `SELECT folder FROM download_folders ORDER BY download_id`); err != nil {
		t.Fatal(err)
	}
	if len(folders) != 1 || folders[0] != "apple-music/Album [16B-44.1kHz]" {
		t.Fatalf("backfilled folders = %v", folders)
	}
}

func TestParseProvenanceBlocks(t *testing.T) {
	sample := strings.Join([]string{
		"Music Shelf download 36",
		"Source: Apple Music",
		"Kind: album",
		"Source ID: 6827656134",
		"Tracks:",
		"  1  01. Starting  From Zero.flac  song 6827656146  ISRC FR6P12602500  FLAC 16/44.1  done",
		"  2  Track 2  song 6827656657  ISRC FR6P12602800  unavailable",
		"  3  03. Minimal.flac  done",
		"  4  04. Track Only.mp3  track 99  MP3  skipped",
		"  5  05. Custom.flac  piece 42  done",
		"",
		"Music Shelf download 37",
		"Source: Apple Music",
		"Kind: album",
		"Source ID: 6827656134",
		"Tracks:",
		"  1  01. Starting  From Zero.flac  song 6827656146  FLAC 24/44.1  skipped",
	}, "\n") + "\n"

	blocks, err := parseProvenanceBlocks([]byte(sample), "piece")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	ref := source.Ref{Source: "applemusic", Kind: source.KindAlbum, ID: "6827656134"}
	if !blocks[0].matches(ref, "Apple Music") || !blocks[1].matches(ref, "Apple Music") {
		t.Fatalf("blocks did not match ref: %+v", blocks)
	}
	if got := blocks[0].Tracks[0]; got.Position != 1 || got.Name != "01. Starting  From Zero.flac" || got.ItemID != "6827656146" || got.Status != "done" {
		t.Fatalf("track 1 = %+v", got)
	}
	if got := blocks[0].Tracks[1]; got.Position != 2 || got.Name != "Track 2" || got.ItemID != "6827656657" || got.Status != "unavailable" {
		t.Fatalf("track 2 = %+v", got)
	}
	if got := blocks[0].Tracks[2]; got.Position != 3 || got.Name != "03. Minimal.flac" || got.ItemID != "" || got.Status != "done" {
		t.Fatalf("track 3 = %+v", got)
	}
	if got := blocks[0].Tracks[3]; got.Position != 4 || got.Name != "04. Track Only.mp3" || got.ItemID != "99" || got.Status != "skipped" {
		t.Fatalf("track 4 = %+v", got)
	}
	if got := blocks[0].Tracks[4]; got.Position != 5 || got.Name != "05. Custom.flac" || got.ItemID != "42" || got.Status != "done" {
		t.Fatalf("track 5 = %+v", got)
	}
	if _, err := parseProvenanceBlocks([]byte("Not a shelf header\n"), ""); err == nil {
		t.Fatal("expected error for invalid header")
	}
	if _, err := parseProvenanceBlocks([]byte("Music Shelf download 1\nTracks:\n  1  bad line without status\n"), ""); err == nil {
		t.Fatal("expected error for invalid track line")
	}
}

func TestRemoveFolderSafeKeepsProvenanceOnPartialFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory mode permissions")
	}
	dir := filepath.Join(t.TempDir(), "Album")
	sub := filepath.Join(dir, "CD 01")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "01. Track.flac"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "02. Locked.flac"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ProvenanceFile), []byte("Music Shelf download 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

	removedAny, err := removeFolderSafe(dir)
	if err == nil {
		t.Fatal("expected removal error on read-only subdirectory")
	}
	if !removedAny {
		t.Fatal("expected removedAny=true after deleting sibling audio file or entering subdir")
	}
	if _, serr := os.Stat(filepath.Join(dir, ProvenanceFile)); serr != nil {
		t.Fatalf("shelf.txt should survive a partial removal error: %v", serr)
	}
}
