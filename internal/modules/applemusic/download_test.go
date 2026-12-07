package applemusic

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tikhonp/shelf/internal/modules/applemusic/amdl"
	"github.com/tikhonp/shelf/internal/source"
	"go.yaml.in/yaml/v3"
)

// reporter records what a download reports.
type reporter struct {
	mu       sync.Mutex
	planned  []source.Track
	started  []int
	progress map[int][]int64
	done     map[int]source.TrackResult
	lines    []string
	working  []string
}

func newReporter() *reporter {
	return &reporter{done: map[int]source.TrackResult{}, progress: map[int][]int64{}}
}

func (r *reporter) Plan(t []source.Track) { r.mu.Lock(); r.planned = t; r.mu.Unlock() }
func (r *reporter) Start(p int)           { r.mu.Lock(); r.started = append(r.started, p); r.mu.Unlock() }
func (r *reporter) Progress(p int, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress[p] = append(r.progress[p], n)
}
func (r *reporter) Done(p int, res source.TrackResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done[p] = res
}
func (r *reporter) Log() source.Logger { return logger{r} }
func (r *reporter) Working(f string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.working = append(r.working, f)
}

type logger struct{ r *reporter }

func (l logger) add(format string, a ...any) {
	l.r.mu.Lock()
	defer l.r.mu.Unlock()
	l.r.lines = append(l.r.lines, fmt.Sprintf(format, a...))
}
func (l logger) Debug(f string, a ...any) { l.add(f, a...) }
func (l logger) Info(f string, a ...any)  { l.add(f, a...) }
func (l logger) Warn(f string, a ...any)  { l.add(f, a...) }
func (l logger) Error(f string, a ...any) { l.add(f, a...) }

func (r *rig) download(mode string, ref source.Ref, format string, env ...string) (*reporter, source.DownloadResult, string, error) {
	r.t.Helper()
	args := filepath.Join(r.t.TempDir(), "args")
	r.s.runner.Env = append([]string{"SHELF_FAKE_AMDL=" + mode, "FAKE_ARGS=" + args}, env...)
	rep := newReporter()
	res, err := r.s.Download(bg, source.DownloadRequest{DownloadID: 1, Ref: ref, Format: format, MusicDir: r.music}, rep)
	b, _ := os.ReadFile(args)
	return rep, res, string(b), err
}

var album = source.Ref{Source: ID, Kind: source.KindAlbum, ID: "1440000000"}

const folder = "apple-music/Northern Static - Low Tide Hymns (2019)[24B-96kHz]"

func TestDownloadAlbum(t *testing.T) {
	r := newRig(t)
	rep, res, args, err := r.download("album", album, FormatALAC)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(r.data, "amdl", "config.yaml")
	if args != "--config "+cfgPath+" --json https://music.apple.com/ru/album/1440000000" {
		t.Fatalf("args %q", args)
	}
	if fi, err := os.Stat(cfgPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if b, _ := os.ReadFile(cfgPath); !strings.Contains(string(b), `alac: "`+filepath.Join(r.music, "apple-music")+`"`) {
		t.Fatalf("config:\n%s", b)
	}
	if !slices.Equal(rep.working, []string{"apple-music"}) {
		t.Fatalf("working %q", rep.working)
	}
	if len(rep.planned) != 3 || !slices.Equal(rep.started, []int{1, 2, 3}) {
		t.Fatalf("planned %d, started %v", len(rep.planned), rep.started)
	}
	d1 := rep.done[1]
	if d1.Err != nil || d1.Path != folder+"/01. Shoreline.flac" || d1.Skipped || d1.Size != 42 ||
		d1.Quality != (source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 96000, HiRes: true}) {
		t.Fatalf("1: %+v", d1)
	}
	if d2 := rep.done[2]; d2.Err == nil || d2.Err.Error() != "Unavailable" {
		t.Fatalf("2: %+v", d2)
	}
	if d3 := rep.done[3]; d3.Err != nil || !d3.Skipped || d3.Path != folder+"/03. Breakwater.flac" {
		t.Fatalf("3: %+v", d3)
	}
	if !slices.Equal(res.Folders, []string{folder}) || len(res.Files) != 2 || res.TrackNoun != "song" ||
		res.Tool != "amdl "+amdl.Version+", wrapper-lite storefront ru" {
		t.Fatalf("%+v", res)
	}
	log := strings.Join(rep.lines, "\n")
	for _, want := range []string{"Running amdl --json for https://music.apple.com/ru/album/1440000000", "Track 1 of 3: songs", "Decrypting... 100%"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
}

func TestDownloadSong(t *testing.T) {
	r := newRig(t)
	rep, res, args, err := r.download("song", source.Ref{Source: ID, Kind: source.KindTrack, ID: "1440000002"}, FormatAtmos)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(args, "--json --atmos https://music.apple.com/ru/song/1440000002") {
		t.Fatalf("args %q", args)
	}
	// amdl numbers the song by its album; it is still the one track.
	if !slices.Equal(rep.started, []int{1}) || rep.done[1].Path != folder+"/02. Undertow.flac" || !slices.Equal(res.Folders, []string{folder}) {
		t.Fatalf("%v %+v %+v", rep.started, rep.done, res)
	}
}

// TestDownloadRecorded replays amdl's recorded runs for In Rainbows against
// Apple's recorded answer for the album.
func TestDownloadRecorded(t *testing.T) {
	r := newRig(t)
	rainbows := source.Ref{Source: ID, Kind: source.KindAlbum, ID: "1109714933"}
	replay := func(name, format string) (*reporter, source.DownloadResult, string, error) {
		t.Helper()
		fixture, err := filepath.Abs(filepath.Join("amdl", "testdata", "live", name))
		if err != nil {
			t.Fatal(err)
		}
		return r.download("replay", rainbows, format, "FAKE_REPLAY="+fixture)
	}
	const dir = "apple-music/Radiohead - In Rainbows (2007)[16B-44.1kHz]"
	ten := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}

	rep, res, _, err := replay("in-rainbows-fresh.txt", FormatALAC)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.planned) != 10 || !slices.Equal(rep.started, ten) || !slices.Equal(res.Folders, []string{dir}) || len(res.Files) != 10 {
		t.Fatalf("planned %d, started %v, %+v", len(rep.planned), rep.started, res)
	}
	for _, n := range ten {
		d := rep.done[n]
		if d.Err != nil || d.Skipped || d.Quality.Codec != "flac" || d.Quality.BitDepth != 16 || d.Quality.SampleRate != 44100 ||
			!strings.HasPrefix(d.Path, dir+"/") || filepath.Base(d.Path)[:3] != fmt.Sprintf("%02d.", n) {
			t.Fatalf("song %d: %+v", n, d)
		}
		// A song's progress ends at its bar's 100%.
		if p := rep.progress[n]; len(p) == 0 || p[len(p)-1] < 10_000_000 {
			t.Fatalf("song %d progress %v", n, p)
		}
	}
	if p := rep.progress[1]; p[len(p)-1] != 27_000_000 {
		t.Fatalf("song 1 progress %v", p)
	}
	if rep.done[4].Path != dir+"/04. Weird Fishes _ Arpeggi.flac" {
		t.Fatalf("%+v", rep.done[4])
	}
	// The replay prints everything at once, so the log keeps only the first
	// redraw and every 100%. It has none of the list.
	bars := 0
	for _, l := range rep.lines {
		if amdl.IsBar(l) {
			bars++
		}
		if strings.HasPrefix(l, "[{") {
			t.Fatalf("log has the list: %.60s", l)
		}
	}
	if bars != 11 {
		t.Fatalf("%d bars in the log", bars)
	}

	// A second run finds every file complete.
	rep, _, _, err = replay("in-rainbows-exists.txt", FormatALAC)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range ten {
		if d := rep.done[n]; d.Err != nil || !d.Skipped || d.Size == 0 || !strings.HasPrefix(d.Path, dir+"/") {
			t.Fatalf("song %d: %+v", n, d)
		}
	}

	// The album has no Dolby Atmos version, which the catalog tells before
	// amdl runs.
	_, _, args, err := replay("in-rainbows-atmos.txt", FormatAtmos)
	if err == nil || err.Error() != "In Rainbows has no Dolby Atmos version" || args != "" {
		t.Fatalf("%v, args %q", err, args)
	}
	// Had amdl run for it, it would have exited 0, listed nothing, and
	// named the failure on every song.
	rep, _, _, err = replay("in-rainbows-atmos.txt", FormatALAC)
	const noCodec = "⚠ Failed to extract info from manifest: no codec found"
	if err == nil || err.Error() != "amdl wrote no songs: "+noCodec {
		t.Fatal(err)
	}
	for _, n := range ten {
		if d := rep.done[n]; d.Err == nil || d.Err.Error() != noCodec {
			t.Fatalf("song %d: %+v", n, d)
		}
	}
}

// TestDownloadRunsAgain checks that a run in which a song failed runs once
// more.
func TestDownloadRunsAgain(t *testing.T) {
	const keyRefused = "Failed to run v4: lite-server /key returned code=500 msg=internal error"
	r := newRig(t)
	dir := filepath.Join(r.music, folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "03. Breakwater.flac"), flacHeader(24, 96000), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "runs")
	rep, _, _, err := r.download("flaky", album, FormatALAC, "FAKE_STATE="+state, "FAKE_FAILS=1")
	if err != nil {
		t.Fatal(err)
	}
	// Song 1 came in the first run, song 2 in the second; song 3 was there
	// before.
	if d := rep.done[1]; d.Err != nil || d.Skipped {
		t.Fatalf("song 1: %+v", d)
	}
	if d := rep.done[2]; d.Err != nil || d.Skipped || d.Path != folder+"/02. Undertow.flac" {
		t.Fatalf("song 2: %+v", d)
	}
	if d := rep.done[3]; d.Err != nil || !d.Skipped {
		t.Fatalf("song 3: %+v", d)
	}
	if !slices.Equal(rep.started, []int{1, 2, 3, 1, 2, 3}) {
		t.Fatalf("started %v", rep.started)
	}
	log := strings.Join(rep.lines, "\n")
	// The failure printed after a bar reaches the log, though that bar came
	// right after the one before. The redraw before it stays out.
	for _, want := range []string{
		"Decrypting...  20%  (2.0/9.9 MB, 5.0 MB/s) " + keyRefused,
		"A song failed, so amdl runs once more: " + keyRefused,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "Decrypting...  10%") {
		t.Fatalf("log kept a redraw:\n%s", log)
	}

	// A song that fails twice still reconciles the songs on disk as partial,
	// after two runs, with the failed song's exact error.
	_ = os.Remove(filepath.Join(dir, "02. Undertow.flac"))
	_ = os.Remove(state)
	rep, res, _, err := r.download("flaky", album, FormatALAC, "FAKE_STATE="+state, "FAKE_FAILS=2")
	if err != nil {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(state); string(b) != "2" {
		t.Fatalf("%s runs", b)
	}
	if d := rep.done[1]; d.Err != nil || !d.Skipped || d.Path != folder+"/01. Shoreline.flac" {
		t.Fatalf("song 1: %+v", d)
	}
	if d := rep.done[2]; d.Err == nil || d.Err.Error() != keyRefused {
		t.Fatalf("song 2: %+v", d)
	}
	if d := rep.done[3]; d.Err != nil || !d.Skipped || d.Path != folder+"/03. Breakwater.flac" {
		t.Fatalf("song 3: %+v", d)
	}
	if !slices.Equal(res.Folders, []string{folder}) || len(res.Files) != 2 {
		t.Fatalf("%+v", res)
	}
}

func TestDownloadReconcileNonZeroExit(t *testing.T) {
	// Every song fails with webplayback rejected: 0 done, exit error kept,
	// and every song carries its own error instead of "not downloaded".
	r := newRig(t)
	rep, res, _, err := r.download("fail_all", album, FormatALAC)
	var ee *amdl.ExitError
	if !errors.As(err, &ee) || !strings.Contains(err.Error(), "webplayback rejected failureType=3076") {
		t.Fatalf("%v", err)
	}
	if len(res.Folders) != 0 || len(res.Files) != 0 {
		t.Fatalf("%+v", res)
	}
	for _, pos := range []int{1, 2, 3} {
		if d := rep.done[pos]; d.Err == nil || d.Err.Error() != "webplayback rejected failureType=3076" {
			t.Fatalf("song %d: %+v", pos, d)
		}
	}

	// Sanitized folder and converted filename match on disk across two passes:
	// song 1 counts as done (not skipped), songs 2 and 3 carry their 404 error.
	rep, res, _, err = r.download("fail_sanitized", album, FormatALAC)
	if err != nil {
		t.Fatalf("%v", err)
	}
	const wantFolder = "apple-music/Northern Static - Low Tide_ Hymns (2019)[24B-96kHz]"
	if !slices.Equal(res.Folders, []string{wantFolder}) || len(res.Files) != 1 {
		t.Fatalf("%+v", res)
	}
	if d := rep.done[1]; d.Err != nil || d.Skipped || d.Path != wantFolder+"/01. Shoreline_ Live.flac" || d.Quality.BitDepth != 24 {
		t.Fatalf("song 1: %+v", d)
	}
	const notAvail = "Failed to dl aac-lc via lite-server: lite-server /webplayback returned code=404 msg=webplayback not available"
	for _, pos := range []int{2, 3} {
		if d := rep.done[pos]; d.Err == nil || d.Err.Error() != notAvail {
			t.Fatalf("song %d: %+v", pos, d)
		}
	}

	// Files claimed in output that do not exist on disk are never credited.
	r = newRig(t)
	rep, res, _, err = r.download("fail_ghost", album, FormatALAC)
	if !errors.As(err, &ee) {
		t.Fatalf("%v", err)
	}
	if len(res.Files) != 0 || rep.done[1].Err == nil || rep.done[2].Err == nil || rep.done[3].Err == nil {
		t.Fatalf("res=%+v done=%+v", res, rep.done)
	}

	// Non-zero exit without FailedPass that printed a JSON list credits only
	// verified files, reports failures, leaves unstarted tracks unreported,
	// and keeps the exit error.
	r = newRig(t)
	rep, res, _, err = r.download("fail_listed", album, FormatALAC)
	if !errors.As(err, &ee) {
		t.Fatalf("%v", err)
	}
	if d := rep.done[1]; d.Err != nil || d.Path != folder+"/01. Shoreline.flac" {
		t.Fatalf("song 1: %+v", d)
	}
	if d := rep.done[2]; d.Err == nil || d.Err.Error() != "Failed to run v4: key retrieval failed" {
		t.Fatalf("song 2: %+v", d)
	}
	if _, ok := rep.done[3]; ok {
		t.Fatalf("unstarted song 3 reported: %+v", rep.done[3])
	}
	if !slices.Equal(res.Folders, []string{folder}) || len(res.Files) != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestDownloadUpcomingAlbumUnavailableTracks(t *testing.T) {
	upcoming := source.Ref{Source: ID, Kind: source.KindAlbum, ID: "1440000090"}
	unreleased := source.Ref{Source: ID, Kind: source.KindAlbum, ID: "1440000099"}
	unavailSong := source.Ref{Source: ID, Kind: source.KindTrack, ID: "1440000092"}

	// Catalog marks tracks without playParams unavailable.
	r := newRig(t)
	it, err := r.s.Item(bg, upcoming)
	if err != nil {
		t.Fatal(err)
	}
	if len(it.Tracks) != 3 || it.Tracks[0].Unavailable || !it.Tracks[1].Unavailable || !it.Tracks[2].Unavailable {
		t.Fatalf("catalog tracks: %+v", it.Tracks)
	}

	// When every available track completes on pass 1, amdl is NOT run a second
	// time, unavailable tracks are never marked started, and collect reports
	// them as Unavailable rather than failed.
	state := filepath.Join(t.TempDir(), "runs")
	rep, res, _, err := r.download("upcoming", upcoming, FormatALAC, "FAKE_STATE="+state)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(state); len(b) != 1 {
		t.Fatalf("amdl ran %d times, want 1", len(b))
	}
	if !slices.Equal(rep.started, []int{1}) {
		t.Fatalf("started %v, want [1]", rep.started)
	}
	if d := rep.done[1]; d.Err != nil || d.Unavailable || d.Skipped || d.Path != folder+"/01. Shoreline.flac" {
		t.Fatalf("track 1: %+v", d)
	}
	for _, pos := range []int{2, 3} {
		if d := rep.done[pos]; d.Err != nil || !d.Unavailable {
			t.Fatalf("track %d: %+v", pos, d)
		}
	}
	if !slices.Equal(res.Folders, []string{folder}) || len(res.Files) != 1 {
		t.Fatalf("%+v", res)
	}

	// When an available track fails on pass 1 alongside unavailable tracks,
	// amdl DOES run a second pass to recover the available track.
	r = newRig(t)
	state = filepath.Join(t.TempDir(), "runs-retry")
	rep, res, _, err = r.download("upcoming", upcoming, FormatALAC, "FAKE_STATE="+state, "FAKE_FAIL_AVAIL=1")
	if err != nil {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(state); len(b) != 2 {
		t.Fatalf("amdl ran %d times, want 2", len(b))
	}
	if d := rep.done[1]; d.Err != nil || d.Unavailable || d.Path != folder+"/01. Shoreline.flac" {
		t.Fatalf("track 1 after pass 2: %+v", d)
	}
	for _, pos := range []int{2, 3} {
		if d := rep.done[pos]; d.Err != nil || !d.Unavailable {
			t.Fatalf("track %d: %+v", pos, d)
		}
	}

	// When pass 1 claims completion in stdout but the file is missing on disk,
	// Shelf does NOT skip pass 2; pass 2 runs and writes the file.
	r = newRig(t)
	state = filepath.Join(t.TempDir(), "runs-ghost")
	rep, res, _, err = r.download("upcoming", upcoming, FormatALAC, "FAKE_STATE="+state, "FAKE_GHOST_FIRST=1")
	if err != nil {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(state); len(b) != 2 {
		t.Fatalf("ghost pass 1: amdl ran %d times, want 2", len(b))
	}
	if d := rep.done[1]; d.Err != nil || d.Unavailable || d.Path != folder+"/01. Shoreline.flac" {
		t.Fatalf("track 1 after ghost recovery: %+v", d)
	}

	// Album-level Atmos trait from an unreleased track must not let an Atmos
	// download run when no currently available song has Atmos.
	_, _, args, err := r.download("upcoming", upcoming, FormatAtmos)
	if err == nil || err.Error() != "Upcoming Score has no Dolby Atmos version" || args != "" {
		t.Fatalf("atmos on upcoming: err=%v args=%q", err, args)
	}

	// Availability growing across attempts: stage 1 -> stage 2 (partial->partial)
	// -> stage 3 (done), skipping existing files and skipping pass 2 on partial runs.
	r = newRig(t)
	state = filepath.Join(t.TempDir(), "stage1")
	rep, res, _, err = r.download("upcoming", upcoming, FormatALAC, "FAKE_STATE="+state, "FAKE_STAGE=1")
	if err != nil || len(res.Files) != 1 || rep.done[1].Skipped || !rep.done[2].Unavailable || !rep.done[3].Unavailable {
		t.Fatalf("stage 1: err=%v res=%+v done=%+v", err, res, rep.done)
	}
	r.apple.mu.Lock()
	r.apple.upcomingStage = 2
	r.apple.mu.Unlock()
	state = filepath.Join(t.TempDir(), "stage2")
	rep, res, _, err = r.download("upcoming", upcoming, FormatALAC, "FAKE_STATE="+state, "FAKE_STAGE=2")
	if err != nil || len(res.Files) != 2 || !rep.done[1].Skipped || rep.done[2].Skipped || rep.done[2].Err != nil || !rep.done[3].Unavailable {
		t.Fatalf("stage 2: err=%v res=%+v done=%+v", err, res, rep.done)
	}
	if b, _ := os.ReadFile(state); len(b) != 1 {
		t.Fatalf("stage 2 ran amdl %d times, want 1", len(b))
	}
	r.apple.mu.Lock()
	r.apple.upcomingStage = 3
	r.apple.mu.Unlock()
	state = filepath.Join(t.TempDir(), "stage3")
	rep, res, _, err = r.download("upcoming", upcoming, FormatALAC, "FAKE_STATE="+state, "FAKE_STAGE=3")
	if err != nil || len(res.Files) != 3 || !rep.done[1].Skipped || !rep.done[2].Skipped || rep.done[3].Skipped || rep.done[3].Err != nil {
		t.Fatalf("stage 3: err=%v res=%+v done=%+v", err, res, rep.done)
	}

	// An album or single song with zero available tracks fails before running amdl.
	r = newRig(t)
	rep, _, args, err = r.download("upcoming", unreleased, FormatALAC)
	if err == nil || err.Error() != "Unreleased Album has no available songs on Apple Music" || args != "" {
		t.Fatalf("err=%v args=%q", err, args)
	}
	if !rep.done[1].Unavailable || !rep.done[2].Unavailable {
		t.Fatalf("unreleased tracks: %+v", rep.done)
	}
	rep, _, args, err = r.download("upcoming", unavailSong, FormatALAC)
	if err == nil || err.Error() != "Track 2 is not available on Apple Music" || args != "" {
		t.Fatalf("err=%v args=%q", err, args)
	}
	if !rep.done[1].Unavailable {
		t.Fatalf("unavail song: %+v", rep.done)
	}
}

func TestRecoverEdgeCases(t *testing.T) {
	// Duplicate titles: when only the second "Intro" completes, recovery
	// keeps its position instead of shifting it onto the first "Intro".
	music := t.TempDir()
	albumDir := filepath.Join(music, "apple-music", "Artist - Twin (2026)[16B-44.1kHz]")
	if err := os.MkdirAll(albumDir, 0o755); err != nil {
		t.Fatal(err)
	}
	intro2 := filepath.Join(albumDir, "02. Intro.flac")
	if err := os.WriteFile(intro2, flacHeader(16, 44100), 0o644); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink for track 1 must never be credited as a completed file.
	if err := os.Symlink(filepath.Join(albumDir, "missing.flac"), filepath.Join(albumDir, "01. Intro.flac")); err != nil {
		t.Fatal(err)
	}
	if files := listAudioFiles(albumDir); !slices.Equal(files, []string{intro2}) {
		t.Fatalf("listAudioFiles kept dangling symlink: %v", files)
	}
	tr := amdl.NewTracker()
	for _, l := range []string{
		"Queue 1 of 1: Album",
		"Artist - Twin (2026)[16B-44.1kHz]",
		"Track 1 of 3: songs", "01. Intro", "Converted track already exists locally.",
		"Track 2 of 3: songs", "02. Intro", "Conversion completed in 1s: 02. Intro.flac",
		"Track 3 of 3: songs", "03. Outro", "webplayback rejected failureType=3076",
	} {
		tr.Line(l)
	}
	// Pass 2 crashes before revisiting track 3: track 3 keeps pass 1's error.
	tr.Again()
	for _, l := range []string{
		"Queue 1 of 1: Album",
		"Artist - Twin (2026)[16B-44.1kHz]",
		"Track 1 of 3: songs", "01. Intro", "Failed to run v4: key retrieval failed",
		"Track 2 of 3: songs", "02. Intro", "Converted track already exists locally.",
	} {
		tr.Line(l)
	}

	s := &Source{dir: "apple-music"}
	rel := release{
		item: source.Item{
			Artist: "Artist",
			Tracks: []source.Track{
				{Position: 1, Title: "Intro"},
				{Position: 2, Title: "Intro"},
				{Position: 3, Title: "Outro"},
			},
		},
		positions: map[int]int{1: 1, 2: 2, 3: 3},
	}
	written := s.recoverWritten(music, rel, tr)
	rep := newReporter()
	var res source.DownloadResult
	done := s.collect(source.DownloadRequest{MusicDir: music}, FormatALAC, rel, written, tr, rep, &res, true)
	if done != 1 {
		t.Fatalf("done=%d written=%+v", done, written)
	}
	if d := rep.done[1]; d.Err == nil || d.Err.Error() != "Failed to run v4: key retrieval failed" {
		t.Fatalf("track 1: %+v", d)
	}
	if d := rep.done[2]; d.Err != nil || d.Path != "apple-music/Artist - Twin (2026)[16B-44.1kHz]/02. Intro.flac" {
		t.Fatalf("track 2: %+v", d)
	}
	if d := rep.done[3]; d.Err == nil || d.Err.Error() != "webplayback rejected failureType=3076" {
		t.Fatalf("track 3: %+v", d)
	}

	// Artist-folder layout never picks another artist's identically named folder.
	root := t.TempDir()
	other := filepath.Join(root, "Other Artist", "Greatest Hits")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findReleaseDir(root, "Greatest Hits", "Target Artist"); got != "" {
		t.Fatalf("matched wrong artist folder: %q", got)
	}
	right := filepath.Join(root, "Target Artist", "Greatest Hits")
	if err := os.MkdirAll(right, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findReleaseDir(root, "Greatest Hits", "Target Artist"); got != right {
		t.Fatalf("got %q, want %q", got, right)
	}
}

func TestDownloadFailure(t *testing.T) {
	r := newRig(t)
	rep, _, _, err := r.download("fail", album, FormatALAC)
	var ee *amdl.ExitError
	if !errors.As(err, &ee) || err.Error() != "amdl exited with code 1: Failed to run v4: key retrieval failed" {
		t.Fatalf("%v", err)
	}
	if len(rep.done) != 1 || rep.done[1].Err == nil || rep.done[1].Err.Error() != "Failed to run v4: key retrieval failed" {
		t.Fatalf("%+v", rep.done)
	}

	// A run that writes nothing fails, with each song's reason.
	rep, _, _, err = r.download("none", album, FormatAAC)
	if err == nil || err.Error() != "amdl wrote no songs: Unavailable" {
		t.Fatalf("%v", err)
	}
	if len(rep.done) != 3 || rep.done[3].Err == nil {
		t.Fatalf("%+v", rep.done)
	}

	// amdl that stops before its list fails the download.
	_, _, _, err = r.download("early", album, FormatALAC)
	if err == nil || !strings.Contains(err.Error(), "amdl stopped before it listed its songs") {
		t.Fatalf("%v", err)
	}

	if _, _, _, err := r.download("album", album, "applemusic:flac"); err == nil || !strings.Contains(err.Error(), "unknown format") {
		t.Fatalf("%v", err)
	}
	// A playlist of music videos alone is refused before amdl runs.
	_, _, args, err := r.download("album", source.Ref{Source: ID, Kind: source.KindPlaylist, ID: "pl.videos"}, FormatALAC)
	if err == nil || err.Error() != "Videos has no songs; music videos are not supported yet" || args != "" {
		t.Fatalf("%v, ran %q", err, args)
	}
	if _, _, _, err := r.download("album", source.Ref{Source: ID, Kind: source.KindArtist, ID: "111"}, FormatALAC); err == nil {
		t.Fatal("an artist was downloaded")
	}
}

func TestMatchSongs(t *testing.T) {
	tracks := []source.Track{{Position: 1, Title: "Intro"}, {Position: 2, Title: "Song"}, {Position: 3, Title: "Intro"}, {Position: 4, Title: "Outro"}}
	assigned := map[int]bool{}
	cursor := 0
	var got []int
	for _, song := range []string{"Intro", "intro ", "Outro", "Unknown"} {
		p := match(tracks, assigned, &cursor, song)
		if p > 0 {
			assigned[p] = true
		}
		got = append(got, p)
	}
	if !slices.Equal(got, []int{1, 3, 4, 0}) {
		t.Fatalf("%v", got)
	}

	// Duplicate title where the first occurrence is unavailable: matching must
	// pick the available track instead of overwriting the unavailable slot.
	dup := []source.Track{
		{Position: 1, Title: "Intro", Unavailable: true},
		{Position: 2, Title: "Intro"},
	}
	assigned = map[int]bool{}
	cursor = 0
	if p := match(dup, assigned, &cursor, "Intro"); p != 2 {
		t.Fatalf("duplicate unavailable/available matched %d, want 2", p)
	}
}

func TestFlacInfo(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.flac")
	if err := os.WriteFile(p, flacHeader(16, 44100), 0o644); err != nil {
		t.Fatal(err)
	}
	if bits, rate, ok := flacInfo(p); !ok || bits != 16 || rate != 44100 {
		t.Fatalf("%d %d %v", bits, rate, ok)
	}
	if q, size := fileQuality(p, FormatALAC); q.Short() != "FLAC 16/44.1" || q.HiRes || size != 42 {
		t.Fatalf("%+v %d", q, size)
	}
	m4a := filepath.Join(dir, "a.m4a")
	_ = os.WriteFile(m4a, []byte("not flac"), 0o644)
	if q, _ := fileQuality(m4a, FormatAtmos); q.Codec != "ec-3" || !q.Atmos {
		t.Fatalf("%+v", q)
	}
	if q, _ := fileQuality(filepath.Join(dir, "bad.flac"), FormatALAC); q != (source.Quality{Codec: "flac"}) {
		t.Fatalf("%+v", q)
	}
}

func fakeAMDL(mode string, args []string) int {
	if f := os.Getenv("FAKE_ARGS"); f != "" {
		_ = os.WriteFile(f, []byte(strings.Join(args, " ")), 0o644)
	}
	var cfg struct {
		General struct {
			LiteServer  string `yaml:"lite-server"`
			ExitOnError bool   `yaml:"exit-on-error"`
		} `yaml:"general"`
		Paths struct {
			ALAC string `yaml:"alac"`
		} `yaml:"paths"`
	}
	b, err := os.ReadFile(args[1])
	if err != nil || yaml.Unmarshal(b, &cfg) != nil || !cfg.General.ExitOnError {
		fmt.Println("load Config failed")
		return 0
	}
	if mode == "replay" {
		return replayAMDL(cfg.Paths.ALAC)
	}
	dir := filepath.Join(cfg.Paths.ALAC, "Northern Static - Low Tide Hymns (2019)[24B-96kHz]")
	type added struct {
		Path     string `json:"path"`
		Artist   string `json:"artist"`
		ArtistID string `json:"artist_id"`
		Album    string `json:"album"`
		Song     string `json:"song"`
	}
	var list []added
	write := func(n int, song string) {
		p := filepath.Join(dir, fmt.Sprintf("%02d. %s.flac", n, song))
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(p, flacHeader(24, 96000), 0o644)
		list = append(list, added{Path: p, Artist: "Northern Static", ArtistID: "111", Album: "Low Tide Hymns", Song: song})
	}
	fmt.Println("lite-server regions: [ru]")
	switch mode {
	case "early":
		fmt.Println("Failed to get token.")
		return 0
	case "album":
		fmt.Printf("Queue 1 of 1: Album\n%s\nTrack 1 of 3: songs\n01. Shoreline\n", filepath.Base(dir))
		fmt.Print("Decrypting...  50%  (1.0/2.0 MB, 4.0 MB/s) \rDecrypting... 100%  (2.0/2.0 MB, 4.0 MB/s) [0s] Decrypted\n")
		write(1, "Shoreline")
		fmt.Println("Track 2 of 3: songs\nUnavailable\nTrack 3 of 3: songs\nConverted track already exists locally.")
		write(3, "Breakwater")
	case "song":
		fmt.Println("Song->Album\nTrack 2 of 3: songs")
		write(2, "Undertow")
	case "none":
		fmt.Println("Track 1 of 3: songs\nUnavailable\nTrack 2 of 3: songs\nUnavailable\nTrack 3 of 3: songs\nUnavailable")
	case "flaky":
		runs := 1
		if b, err := os.ReadFile(os.Getenv("FAKE_STATE")); err == nil {
			_, _ = fmt.Sscan(string(b), &runs)
			runs++
		}
		_ = os.WriteFile(os.Getenv("FAKE_STATE"), []byte(fmt.Sprint(runs)), 0o644)
		fails := 0
		_, _ = fmt.Sscan(os.Getenv("FAKE_FAILS"), &fails)
		fmt.Printf("Queue 1 of 1: Album\n%s\n", filepath.Base(dir))
		for i, song := range []string{"Shoreline", "Undertow", "Breakwater"} {
			n := i + 1
			fmt.Printf("Track %d of 3: songs\n%02d. %s\n", n, n, song)
			p := filepath.Join(dir, fmt.Sprintf("%02d. %s.flac", n, song))
			if _, err := os.Stat(p); err == nil {
				fmt.Println("Converted track already exists locally.")
				list = append(list, added{Path: p, Artist: "Northern Static", ArtistID: "111", Album: "Low Tide Hymns", Song: song})
				continue
			}
			if n == 2 && runs <= fails {
				fmt.Print("Decrypting...  10%  (1.0/9.9 MB, 5.0 MB/s) \rDecrypting...  20%  (2.0/9.9 MB, 5.0 MB/s) Failed to run v4: lite-server /key returned code=500 msg=internal error\n")
				continue
			}
			fmt.Print("Decrypting... 100%  (9.9/9.9 MB, 5.0 MB/s) [1s] Decrypted\n")
			write(n, song)
		}
		if runs <= fails {
			fmt.Println("=======  [✔ ] Completed: 2/3  |  [⚠ ] Warnings: 0  |  [✖ ] Errors: 1  =======\nError detected, exiting...")
			return 1
		}
	case "fail":
		fmt.Println("Track 1 of 3: songs\nFailed to run v4: key retrieval failed\nError detected, exiting...")
		return 1
	case "fail_all":
		fmt.Printf("Queue 1 of 1: Album\n%s\n", filepath.Base(dir))
		for i, song := range []string{"Shoreline", "Undertow", "Breakwater"} {
			fmt.Printf("Track %d of 3: songs\n%02d. %s\nwebplayback rejected failureType=3076\n", i+1, i+1, song)
		}
		fmt.Println("=======  [✔ ] Completed: 0/3  |  [⚠ ] Warnings: 0  |  [✖ ] Errors: 3  =======\nError detected, exiting...")
		return 1
	case "fail_sanitized":
		sdir := filepath.Join(cfg.Paths.ALAC, "Northern Static - Low Tide_ Hymns (2019)[24B-96kHz]")
		fmt.Println("Queue 1 of 1: Album\nNorthern Static - Low Tide: Hymns (2019)[24B-96kHz]\nTrack 1 of 3: songs\n01. Shoreline: Live")
		p := filepath.Join(sdir, "01. Shoreline_ Live.flac")
		if _, err := os.Stat(p); err == nil {
			fmt.Println("Converted track already exists locally.")
		} else {
			_ = os.MkdirAll(sdir, 0o755)
			_ = os.WriteFile(p, flacHeader(24, 96000), 0o644)
			fmt.Println("Conversion completed in 446ms: 01. Shoreline_ Live.flac")
		}
		for i, song := range []string{"Undertow", "Breakwater"} {
			fmt.Printf("Track %d of 3: songs\nUnavailable, trying to dl aac-lc\n%02d. %s\nFailed to dl aac-lc via lite-server: lite-server /webplayback returned code=404 msg=webplayback not available\n", i+2, i+2, song)
		}
		fmt.Println("=======  [✔ ] Completed: 1/3  |  [⚠ ] Warnings: 0  |  [✖ ] Errors: 2  =======\nError detected, exiting...")
		return 1
	case "fail_ghost":
		fmt.Printf("Queue 1 of 1: Album\n%s\nTrack 1 of 3: songs\n01. Shoreline\nConverted track already exists locally.\nTrack 2 of 3: songs\n02. Undertow\nConversion completed in 1s: 02. Undertow.flac\nTrack 3 of 3: songs\n03. Breakwater\nFailed to run v4: key retrieval failed\n=======  [✔ ] Completed: 2/3  |  [⚠ ] Warnings: 0  |  [✖ ] Errors: 1  =======\nError detected, exiting...\n", filepath.Base(dir))
		return 1
	case "upcoming":
		state := os.Getenv("FAKE_STATE")
		b, _ := os.ReadFile(state)
		run := len(b) + 1
		if state != "" {
			_ = os.WriteFile(state, append(b, 'x'), 0o644)
		}
		stage := 1
		if v := os.Getenv("FAKE_STAGE"); v == "2" {
			stage = 2
		} else if v == "3" {
			stage = 3
		}
		fmt.Printf("Queue 1 of 1: Album\n%s\n", filepath.Base(dir))
		var addedList []added
		failed := 0
		for i, song := range []string{"Shoreline", "Undertow", "Breakwater"} {
			num := i + 1
			fmt.Printf("Track %d of 3: songs\n", num)
			if num > stage {
				fmt.Printf("Unavailable, trying to dl aac-lc\n%02d. %s\nFailed to dl aac-lc via lite-server: lite-server /webplayback returned code=404 msg=webplayback not available\n", num, song)
				failed++
				continue
			}
			fmt.Printf("%02d. %s\n", num, song)
			p := filepath.Join(dir, fmt.Sprintf("%02d. %s.flac", num, song))
			if num == 1 && os.Getenv("FAKE_FAIL_AVAIL") == "1" && run == 1 {
				fmt.Println("Failed to run v4: lite-server /key returned code=500 msg=internal error")
				failed++
				continue
			}
			if num == 1 && os.Getenv("FAKE_GHOST_FIRST") == "1" && run == 1 {
				fmt.Printf("Conversion completed in 200ms: %02d. %s.flac\n", num, song)
				continue
			}
			if _, err := os.Stat(p); err == nil {
				fmt.Println("Converted track already exists locally.")
			} else {
				_ = os.MkdirAll(dir, 0o755)
				_ = os.WriteFile(p, flacHeader(24, 96000), 0o644)
				fmt.Printf("Conversion completed in 200ms: %02d. %s.flac\n", num, song)
			}
			addedList = append(addedList, added{Path: p, Artist: "Northern Static", ArtistID: "111", Album: "Upcoming Score", Song: song})
		}
		if failed > 0 {
			fmt.Printf("=======  [✔ ] Completed: %d/3  |  [⚠ ] Warnings: 0  |  [✖ ] Errors: %d  =======\nError detected, exiting...\n", 3-failed, failed)
			return 1
		}
		fmt.Println("=======  [✔ ] Completed")
		out, _ := json.Marshal(addedList)
		fmt.Println(string(out))
		return 0
	case "fail_listed":
		fmt.Printf("Queue 1 of 1: Album\n%s\nTrack 1 of 3: songs\n", filepath.Base(dir))
		write(1, "Shoreline")
		fmt.Println("Track 2 of 3: songs\nFailed to run v4: key retrieval failed")
		list = append(list, added{Path: filepath.Join(dir, "02. Undertow.flac"), Artist: "Northern Static", ArtistID: "111", Album: "Low Tide Hymns", Song: "Undertow"})
		out, _ := json.Marshal(list)
		fmt.Println(string(out))
		return 1
	}
	fmt.Println("=======  [✔ ] Completed")
	out, _ := json.Marshal(list)
	fmt.Println(string(out))
	return 0
}

func replayAMDL(alac string) int {
	b, err := os.ReadFile(os.Getenv("FAKE_REPLAY"))
	if err != nil {
		fmt.Println(err)
		return 1
	}
	out := strings.ReplaceAll(string(b), "/music/apple-music", alac)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var list []struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal([]byte(lines[len(lines)-1]), &list)
	for _, a := range list {
		if _, err := os.Stat(a.Path); err == nil {
			continue
		}
		_ = os.MkdirAll(filepath.Dir(a.Path), 0o755)
		_ = os.WriteFile(a.Path, flacHeader(16, 44100), 0o644)
	}
	_, _ = os.Stdout.WriteString(out)
	return 0
}
