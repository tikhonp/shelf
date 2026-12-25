package tagio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.senan.xyz/taglib"
)

var fixtures = map[string]string{
	"flac": "track.flac", "mp3": "track.mp3", "m4a": "track.m4a", "alac": "alac.m4a",
	"ogg": "track.ogg", "opus": "track.opus", "wav": "track.wav", "aiff": "track.aiff", "wma": "track.wma",
}

func fixture(t *testing.T, dir, fx, name string) string {
	t.Helper()
	in, err := os.Open(filepath.Join("testdata", fx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	path := filepath.Join(dir, name)
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func seed(t *testing.T, path string, tags map[string][]string, pics ...[]byte) {
	t.Helper()
	if len(tags) > 0 {
		if err := taglib.WriteTags(path, tags, 0); err != nil {
			t.Fatal(err)
		}
	}
	types := []string{"Front Cover", "Back Cover"}
	for i, p := range pics {
		if err := taglib.WriteImageOptions(path, p, i, types[i%2], "seeded", mimeOf(p)); err != nil {
			t.Fatal(err)
		}
	}
}

func mimeOf(b []byte) string {
	if bytes.HasPrefix(b, []byte("\x89PNG")) {
		return "image/png"
	}
	return "image/jpeg"
}

func encodeSolid(t *testing.T, size int, c color.Color, encode func(io.Writer, image.Image) error) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for x := range size {
		for y := range size {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func pngOf(t *testing.T, c color.Color) []byte { return encodeSolid(t, 4, c, png.Encode) }
func jpegOf(t *testing.T, c color.Color) []byte {
	return encodeSolid(t, 8, c, func(w io.Writer, i image.Image) error { return jpeg.Encode(w, i, nil) })
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
}

func mustRead(t *testing.T, path string) File {
	t.Helper()
	f, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func mustBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, path string, b []byte) string {
	t.Helper()
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func noTemps(t *testing.T, dir string) {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if IsTemp(e.Name()) {
			t.Errorf("temp file %s left behind", e.Name())
		}
	}
}

type recorder struct {
	begun, ended []Result
	errs         []error
	failAt       string
}

func (r *recorder) Begin(_ context.Context, res Result) (int64, error) {
	r.begun = append(r.begun, res)
	if r.failAt == "begin" {
		return 0, errTest
	}
	return int64(len(r.begun)), nil
}

func (r *recorder) End(_ context.Context, _ int64, res Result, err error) error {
	r.ended = append(r.ended, res)
	r.errs = append(r.errs, err)
	return nil
}

var errTest = errors.New("injected")

func TestAudioHashing(t *testing.T) {
	id3v2 := func(size int) []byte {
		return append([]byte{'I', 'D', '3', 4, 0, 0, byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}, make([]byte, size)...)
	}

	t.Run("flac hash skips tags", func(t *testing.T) {
		dir := t.TempDir()
		plain := mustBytes(t, filepath.Join("testdata", "track.flac"))
		base, err := flacHash(writeFile(t, filepath.Join(dir, "plain.flac"), plain))
		if err != nil {
			t.Fatal(err)
		}
		tagged := fixture(t, dir, "track.flac", "tagged.flac")
		seed(t, tagged, map[string][]string{"TITLE": {"a long title to move the frames"}}, pngOf(t, color.Black))
		id3 := append(id3v2(300), plain...)
		v1 := append(append([]byte{}, plain...), append([]byte("TAG"), make([]byte, 125)...)...)
		for name, path := range map[string]string{
			"retagged": tagged, "id3v2": writeFile(t, filepath.Join(dir, "id3.flac"), id3), "id3v1": writeFile(t, filepath.Join(dir, "v1.flac"), v1),
		} {
			if got, err := flacHash(path); err != nil || got != base {
				t.Errorf("%s: got=%q err=%v", name, got, err)
			}
		}
		damaged := append([]byte{}, plain...)
		damaged[len(damaged)-200] ^= 0xff
		if got, _ := flacHash(writeFile(t, filepath.Join(dir, "damaged.flac"), damaged)); got == base {
			t.Error("damaged frame kept hash")
		}
		for name, b := range map[string][]byte{
			"no marker": []byte("RIFF0000WAVEfmt "), "short": plain[:20],
			"past end": append([]byte("fLaC"), 0x80, 0xff, 0xff, 0xff), "bare id3v2": id3v2(4),
		} {
			if _, err := flacHash(writeFile(t, filepath.Join(dir, "bad.flac"), b)); err == nil {
				t.Errorf("%s: hashed without error", name)
			}
		}
	})

	t.Run("range hash", func(t *testing.T) {
		data := bytes.Repeat([]byte("0123456789"), 100)
		want := sha256.Sum256(data[123:877])
		for _, chunk := range []int{1, 7, 100, 1000} {
			rh := &rangeHash{h: sha256.New(), start: 123, end: 877}
			for i := 0; i < len(data); i += chunk {
				_, _ = rh.Write(data[i:min(i+chunk, len(data))])
			}
			if rh.sum() != hex.EncodeToString(want[:]) {
				t.Errorf("chunk %d: wrong hash", chunk)
			}
		}
	})

	t.Run("ffmpeg hash", func(t *testing.T) {
		needFFmpeg(t)
		ctx := context.Background()
		for name, fx := range fixtures {
			if name == "flac" {
				continue
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				plain := fixture(t, dir, fx, name+"-plain")
				tagged := fixture(t, dir, fx, name+"-tagged")
				seed(t, tagged, map[string][]string{"TITLE": {"a title long enough to move things"}, "ALBUM": {"b"}}, pngOf(t, color.Black))
				a, err := ffmpegHash(ctx, "ffmpeg", plain)
				if err != nil {
					t.Fatal(err)
				}
				b, err := ffmpegHash(ctx, "ffmpeg", tagged)
				if err != nil {
					t.Fatal(err)
				}
				if a != b {
					t.Error("tags moved audio hash")
				}
			})
		}
		dir := t.TempDir()
		wav := mustBytes(t, filepath.Join("testdata", "track.wav"))
		a, _ := ffmpegHash(ctx, "ffmpeg", writeFile(t, filepath.Join(dir, "a.wav"), wav))
		wav[len(wav)-10] ^= 0xff
		b, _ := ffmpegHash(ctx, "ffmpeg", writeFile(t, filepath.Join(dir, "-b.wav"), wav))
		if a == "" || a == b {
			t.Error("changed samples kept hash")
		}
		if _, err := ffmpegHash(ctx, "ffmpeg", filepath.Join(dir, "missing.wav")); err == nil {
			t.Error("missing file hashed")
		}
	})
}

func TestFileCacheRacilyCleanAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, filepath.Join(dir, "01.flac"), []byte("initial"))
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok := fileStampOf(st)
	if !ok {
		t.Skip("platform does not expose ctime stat")
	}
	ctime := time.Unix(0, stamp.ctimeNS)
	now := ctime.Add(500 * time.Millisecond)
	fc := newFileCache(8)
	fc.now = func() time.Time { return now }

	fc.put(p, st, st, now, File{Path: p, Tags: map[string][]string{"TITLE": {"Old"}}})
	now = ctime.Add(racilyCleanWindow + time.Second)
	if _, hit := fc.get(p, st); hit {
		t.Fatal("cached entry from racily-clean read returned")
	}

	fresh := File{Path: p, Tags: map[string][]string{"TITLE": {"New"}}}
	fc.put(p, st, st, now, fresh)
	got, hit := fc.get(p, st)
	if !hit || !slices.Equal(got.Tags["TITLE"], []string{"New"}) {
		t.Fatalf("hit=%v tags=%v", hit, got.Tags)
	}
	got.Tags["TITLE"][0] = "Mutated"
	if again, hit := fc.get(p, st); !hit || again.Tags["TITLE"][0] != "New" {
		t.Fatalf("cache mutated: %v", again.Tags)
	}

	fc.invalidate(p)
	if _, hit := fc.get(p, st); hit {
		t.Fatal("entry remained after invalidate")
	}
	p2 := writeFile(t, filepath.Join(dir, "02.flac"), []byte("different-size"))
	stAfter, _ := os.Stat(p2)
	fc.put(p, st, stAfter, now, fresh)
	if _, hit := fc.get(p, st); hit {
		t.Fatal("cached despite stat change")
	}
}

func TestFieldsAndFormats(t *testing.T) {
	names := func(fs []Field) []string {
		out := make([]string, len(fs))
		for i, f := range fs {
			out[i] = f.Name
		}
		return out
	}
	fs := Fields()
	if len(fs) < 80 || fs[0].Name != "title" || !fs[0].Main || fs[len(fs)-1].Main {
		t.Fatalf("fields: len=%d first=%+v last=%+v", len(fs), fs[0], fs[len(fs)-1])
	}
	if g, ok := FieldByName("genre"); !ok || !g.Album || !slices.Equal(g.Split, []string{";", "/", ","}) {
		t.Errorf("genre = %+v", g)
	}
	if d, _ := FieldByName("releasedate"); d.Type != "date" {
		t.Errorf("releasedate type %q", d.Type)
	}
	flac, m4a := FormatOf("x.flac"), FormatOf("x.m4a")
	for _, f := range fs {
		if !f.feeds(flac, f.Key) {
			t.Errorf("%s: key %s not in aliases %v", f.Name, f.Key, f.Aliases)
		}
	}
	for _, c := range []struct {
		ft   *Format
		key  string
		want []string
	}{
		{flac, "MUSICBRAINZ_RELEASETRACKID", []string{"musicbrainz_trackid"}},
		{flac, "MUSICBRAINZ_TRACKID", []string{"musicbrainz_recordingid"}},
		{flac, "ALBUM ARTIST", []string{"albumartist"}}, {flac, "DISC", []string{"disc"}},
		{flac, "TRACKNUMBER", []string{"track"}}, {flac, "YEAR", []string{"releasedate"}},
		{flac, "DATE", []string{"recordingdate"}}, {m4a, "DATE", []string{"recordingdate", "releasedate"}},
		{m4a, "INITIALKEY", []string{"key"}}, {flac, "INITIALKEY", nil},
		{flac, "lyrics:eng", []string{"lyrics"}}, {flac, "PERFORMER:PIANO", []string{"performer"}},
		{flac, "LABEL", []string{"recordlabel"}}, {flac, "ORIGINALYEAR", []string{"originaldate"}},
		{flac, "ENSEMBLE", nil}, {flac, "UPC", nil}, {flac, "TITLE:X", nil},
	} {
		if got := names(FieldsOf(c.ft, c.key)); !slices.Equal(got, c.want) {
			t.Errorf("%s %s -> %v, want %v", c.ft.Name, c.key, got, c.want)
		}
	}
	if k, _ := FieldByName("musicbrainz_trackid"); k.Key != "MUSICBRAINZ_RELEASETRACKID" {
		t.Errorf("musicbrainz_trackid key %s", k.Key)
	}
	for path, want := range map[string]string{
		"a.flac": "flac", "A.FLAC": "flac", "b.m4a": "m4a", "c.mp3": "mp3", "d.oga": "ogg",
		"e.opus": "opus", "f.wav": "wav", "g.aif": "aiff", "h.wma": "wma",
		"cover.mp4": "", "notes.txt": "", "flac": "",
	} {
		got := ""
		if f := FormatOf(path); f != nil {
			got = f.Name
		}
		if got != want {
			t.Errorf("FormatOf(%q) = %q, want %q", path, got, want)
		}
	}
	if !m4a.ReadOnly("----:com.apple.iTunes:originaldate") || !m4a.ReadOnly("----:com.apple.iTunes:originalyear") ||
		m4a.ReadOnly("ORIGINALDATE") || flac.ReadOnly("----:com.apple.iTunes:originaldate") {
		t.Error("M4A read-only atoms check failed")
	}
	for _, name := range []string{"artists", "albumartists", "genre", "mood", "releasetype", "arranger", "composer", "conductor", "director", "djmixer", "engineer", "lyricist", "mixer", "performer", "producer", "remixer"} {
		if f, ok := FieldByName(name); !ok || !f.Multi() {
			t.Errorf("%s: Multi() = false", name)
		}
	}
	for _, name := range []string{"artist", "albumartist", "title", "recordingdate"} {
		if f, ok := FieldByName(name); !ok || f.Multi() {
			t.Errorf("%s: Multi() = true", name)
		}
	}
}

var goldenCases = []struct {
	name, fixture, rel, album, artist, albumID, date, release string
	tags                                                      map[string][]string
}{
	{"plain", "flac", "jazz/Kind of Blue/01.flac", "Kind of Blue", "Miles Davis", "51CVFEWY8IZLiutQXsAOBF", "1959-08-17", "",
		map[string][]string{"TITLE": {"So What"}, "ARTIST": {"Miles Davis"}, "ALBUMARTIST": {"Miles Davis"}, "ALBUM": {"Kind of Blue"}, "DATE": {"1959-08-17"}, "TRACKNUMBER": {"1"}}},
	{"musicbrainz", "flac", "jazz/Kind of Blue MB/01.flac", "Kind of Blue", "Miles Davis", "0HjJLHrRjDrx7IoNWfHfv9", "", "",
		map[string][]string{"TITLE": {"So What"}, "ARTIST": {"Miles Davis"}, "ALBUM": {"Kind of Blue"}, "MUSICBRAINZ_ALBUMID": {"{8D2338A8-5E0E-4E3B-9F3E-6B1E4B8F6C11}"}, "TRACKNUMBER": {"1"}}},
	{"feat", "flac", "pop/Feat/01.flac", "Feat", "Alpha", "3DMN80lvN3zpWhy7NUrRcn", "", "",
		map[string][]string{"TITLE": {"Song"}, "ARTIST": {"Alpha feat. Beta"}, "ALBUM": {"Feat"}, "TRACKNUMBER": {"1"}}},
	{"compilation", "flac", "pop/Hits/01.flac", "Hits", VariousArtists, "469fhiRWGwBzX4YSMY5C5t", "", "",
		map[string][]string{"TITLE": {"Hit"}, "ARTIST": {"Gamma"}, "ALBUM": {"Hits"}, "COMPILATION": {"1"}, "TRACKNUMBER": {"1"}}},
	{"typographic", "flac", "rock/Appetite/01.flac", "Appetite — Deluxe", "Guns N’ Roses", "4aOnfshWfbMoBfgxqrIOx6", "1987-07-21", "1987-07-21",
		map[string][]string{"TITLE": {"Welcome"}, "ARTIST": {"Guns N’ Roses"}, "ALBUMARTIST": {"Guns N’ Roses"}, "ALBUM": {"Appetite — Deluxe"}, "RELEASEDATE": {"1987-07-21"}, "ALBUMVERSION": {"Remaster"}, "TRACKNUMBER": {"1"}}},
	{"legacy dates", "flac", "jazz/Moanin/01.flac", "Moanin'", "Art Blakey", "3hxOAQ7sVIvSfrLBZV3cv5", "1958", "2006",
		map[string][]string{"TITLE": {"Moanin'"}, "ARTIST": {"Art Blakey"}, "ALBUMARTIST": {"Art Blakey"}, "ALBUM": {"Moanin'"}, "DATE": {"2006"}, "ORIGINALDATE": {"1958"}, "TRACKNUMBER": {"1"}}},
	{"year turns the legacy rule off", "flac", "jazz/Moanin 1984/01.flac", "Moanin'", "Art Blakey", "7uJ5iC6QVYhjdHhRlOkoC4", "1984", "1984",
		map[string][]string{"TITLE": {"Moanin'"}, "ARTIST": {"Art Blakey"}, "ALBUMARTIST": {"Art Blakey"}, "ALBUM": {"Moanin'"}, "DATE": {"1984"}, "YEAR": {"1984"}, "ORIGINALDATE": {"1958"}, "TRACKNUMBER": {"1"}}},
	{"m4a day", "alac", "apple-music/Album/01.m4a", "Album", "Delta", "3p69LVPQe6mqpInr1qgfT3", "2020-05-01", "2020-05-01",
		map[string][]string{"TITLE": {"Track"}, "ARTIST": {"Delta"}, "ALBUMARTIST": {"Delta"}, "ALBUM": {"Album"}, "DATE": {"2020-05-01"}, "TRACKNUMBER": {"1"}}},
	{"no tags", "flac", "misc/Untagged/01 Something.flac", UnknownAlbum, UnknownArtist, "69IwB2p7tQDejD3lowUIFo", "", "", nil},
}

func TestGoldenNavidrome(t *testing.T) {
	out := os.Getenv("SHELF_GOLDEN_DIR")
	r := DefaultRules()
	for _, c := range goldenCases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if out != "" {
				dir = filepath.Join(out, filepath.Dir(c.rel))
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			p := fixture(t, dir, fixtures[c.fixture], filepath.Base(c.rel))
			seed(t, p, c.tags)
			v := r.View(mustRead(t, p), c.rel)
			date, _, release := v.Dates()
			if v.Album() != c.album || v.AlbumArtist() != c.artist || date != c.date || release != c.release || v.AlbumID() != c.albumID {
				t.Errorf("got (%q,%q,%q,%q,%s) want (%q,%q,%q,%q,%s)", v.Album(), v.AlbumArtist(), date, release, v.AlbumID(), c.album, c.artist, c.date, c.release, c.albumID)
			}
		})
	}
}

func TestMusicBrainzUUIDs(t *testing.T) {
	const id = "8d2338a8-5e0e-4e3b-9f3e-6b1e4b8f6c11"
	for _, c := range []struct{ value, want string }{
		{id, id},
		{"8D2338A85E0E4E3B9F3E6B1E4B8F6C11", id},
		{"{" + id + "}", id},
		{"[" + id + "]", id},
		{"URN:UUID:" + id, id},
		{"urn:uuid:" + id, id},
		{"urn:mbid:" + id, ""},
		{"[" + id[:35] + "z]", ""},
	} {
		f := File{Tags: map[string][]string{"MUSICBRAINZ_ALBUMID": {c.value}}}
		if got := DefaultRules().View(f, "a.flac").First("musicbrainz_albumid"); got != c.want {
			t.Errorf("MusicBrainz album ID %q: got %q, want %q", c.value, got, c.want)
		}
	}
}

func TestNavidromeRulesAndDisagreements(t *testing.T) {
	f := File{Format: FormatOf("a.flac"), Tags: map[string][]string{
		"ALBUMARTIST": {"One"}, "ALBUM ARTIST": {"Two"}, "GENRE": {"Jazz; Bop", "Jazz"},
		"ARTIST": {"Simon & Garfunkel feat. Art"}, "MUSICBRAINZ_ALBUMID": {"not a uuid"},
		"TRACKNUMBER": {"3/9"}, "DATE": {"1999-13-40"},
	}}
	v := DefaultRules().View(f, "a/b.flac")
	if !slices.Equal(v.Tags["albumartist"], []string{"One", "Two"}) || !slices.Equal(v.Tags["genre"], []string{"Jazz", "Bop"}) ||
		!slices.Equal(v.Artists(), []string{"Simon & Garfunkel", "Art"}) || v.First("musicbrainz_albumid") != "" ||
		v.Track() != 3 || v.AlbumArtist() != "One • Two" {
		t.Fatalf("view %+v", v)
	}
	if d, _, _ := v.Dates(); d != "1999" {
		t.Errorf("date %q", d)
	}

	r := NewRules(NavidromeConfig{
		ArtistSplitExceptions: []string{"Earth, Wind & Fire"},
		Tags:                  map[string]TagConfig{"artist": {Split: []string{",", " feat. "}}, "Mood": {Ignore: true}},
		GenreSeparators:       "|", AlbumPID: "folder",
	})
	v2 := r.View(File{Format: FormatOf("a.flac"), Tags: map[string][]string{
		"ARTIST": {"Earth, Wind & Fire feat. Someone"}, "GENRE": {"Rock|Pop"}, "MOOD": {"Calm"},
	}}, "x/y/z.flac")
	if !slices.Equal(v2.Artists(), []string{"Earth, Wind & Fire", "Someone"}) || !slices.Equal(v2.Tags["genre"], []string{"Rock", "Pop"}) || v2.Tags["mood"] != nil ||
		v2.AlbumID() != r.View(File{Format: FormatOf("a.flac")}, "x/y/other.flac").AlbumID() || r.ID() == DefaultRules().ID() ||
		!DefaultRules().EmbeddedCovers() || !slices.Equal(DefaultRules().CoverNames(), []string{"cover.*", "folder.*", "front.*"}) ||
		!slices.Equal(DefaultRules().GenreSplit(), []string{";", "/", ","}) || !slices.Equal(r.GenreSplit(), []string{"|"}) {
		t.Fatalf("custom rules failed: %+v", v2)
	}

	dr := DefaultRules()
	if got := dr.Disagreements(File{Format: FormatOf("a.flac"), Tags: map[string][]string{
		"ALBUMARTIST": {"One"}, "ALBUM ARTIST": {"Two"}, "DISC": {"1"}, "DISCNUMBER": {"1"}, "LYRICS": {"a"}, "LYRICS:ENG": {"b"},
	}}); !slices.Equal(got, []string{"albumartist"}) {
		t.Errorf("FLAC disagreements: %q", got)
	}
	if got := dr.Disagreements(File{Format: FormatOf("a.m4a"), Tags: map[string][]string{"DATE": {"1984"}, "RELEASEDATE": {"2001"}}}); !slices.Equal(got, []string{"releasedate"}) {
		t.Errorf("M4A disagreements: %q", got)
	}
	for _, c := range []struct {
		name  string
		tags  map[string][]string
		field bool
	}{
		{"year beside full date", map[string][]string{"ORIGINALDATE": {"1997-07-01"}, "ORIGINALYEAR": {"1997"}}, false},
		{"year beside other year", map[string][]string{"ORIGINALYEAR": {"1997"}, "ORIGINALDATE": {"2004-05-01"}}, true},
		{"two dates one year", map[string][]string{"ORIGINALDATE": {"1997-07-01"}, "TDOR": {"1997-09-01"}}, true},
		{"month beside date", map[string][]string{"ORIGINALDATE": {"1997-07-01"}, "TDOR": {"1997-07"}}, false},
		{"month beside other month", map[string][]string{"ORIGINALDATE": {"1997-09-01"}, "TDOR": {"1997-07"}}, true},
		{"year month date agree", map[string][]string{"ORIGINALDATE": {"1997-07-01"}, "TDOR": {"1997-07"}, "ORIGINALYEAR": {"1997"}}, false},
		{"year agrees with two conflicting dates", map[string][]string{"ORIGINALDATE": {"1997-07-01"}, "ORIGINALYEAR": {"1997"}, "TDOR": {"1997-09-01"}}, true},
		{"not a date", map[string][]string{"ORIGINALDATE": {"1997-07-01"}, "ORIGINALYEAR": {"199"}}, true},
	} {
		for range 20 {
			if got := dr.Disagreements(File{Format: FormatOf("a.flac"), Tags: c.tags}); slices.Contains(got, "originaldate") != c.field {
				t.Fatalf("%s: %q", c.name, got)
			}
		}
	}
}

func TestReadAndGroups(t *testing.T) {
	t.Run("every format", func(t *testing.T) {
		want := map[string]struct {
			format, codec string
			rate          uint
		}{
			"flac": {"flac", "", 44100}, "mp3": {"mp3", "", 44100}, "m4a": {"m4a", "aac", 44100},
			"alac": {"m4a", "alac", 44100}, "ogg": {"ogg", "vorbis", 44100}, "opus": {"opus", "opus", 48000},
			"wav": {"wav", "pcm", 44100}, "aiff": {"aiff", "pcm", 44100}, "wma": {"wma", "wma2", 44100},
		}
		for name, fx := range fixtures {
			f := mustRead(t, filepath.Join("testdata", fx))
			w := want[name]
			if f.Format.Name != w.format || f.Audio.Codec != w.codec || f.Audio.SampleRate != w.rate || f.Audio.Channels != 2 ||
				f.Audio.Length < 150*time.Millisecond || f.Audio.Length > 600*time.Millisecond || f.Revision() != mustRead(t, f.Path).Revision() {
				t.Errorf("%s: read %+v want %+v", name, f.Audio, w)
			}
		}
	})
	t.Run("revision moves and groups", func(t *testing.T) {
		dir := t.TempDir()
		p := fixture(t, dir, "track.flac", "a.flac")
		r0 := mustRead(t, p).Revision()
		seed(t, p, map[string][]string{"TITLE": {"x"}})
		r1 := mustRead(t, p).Revision()
		if r1 == r0 {
			t.Error("tag write kept revision")
		}
		st, _ := os.Stat(p)
		seed(t, p, map[string][]string{"TITLE": {"y"}})
		_ = os.Chtimes(p, st.ModTime(), st.ModTime())
		if r2 := mustRead(t, p); r2.Size == st.Size() && r2.Revision() == r1 {
			t.Error("retag with old mtime/size kept revision")
		}
		r3 := mustRead(t, p).Revision()
		seed(t, p, nil, pngOf(t, color.White))
		if mustRead(t, p).Revision() == r3 {
			t.Error("adding picture kept revision")
		}
		p2 := fixture(t, dir, "track.flac", "b.flac")
		seed(t, p2, map[string][]string{"UPC": {"1"}, "ENSEMBLE": {"e"}, "ARTIST": {"a"}, "TITLE": {"t"}, "ALBUM ARTIST": {"x"}, "ALBUMARTIST": {"y"}})
		std, ext := mustRead(t, p2).Groups()
		if !slices.Equal(std, []string{"TITLE", "ARTIST", "ALBUM ARTIST", "ALBUMARTIST"}) || !slices.Equal(ext, []string{"ENSEMBLE", "UPC"}) {
			t.Errorf("groups std=%v ext=%v", std, ext)
		}
	})
	t.Run("bad files", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := Read(filepath.Join(dir, "notes.txt")); !errors.Is(err, ErrNotAudio) {
			t.Errorf("txt: %v", err)
		}
		if _, err := Read(filepath.Join(dir, "missing.flac")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing: %v", err)
		}
		_ = os.Mkdir(filepath.Join(dir, "folder.flac"), 0o755)
		if _, err := Read(filepath.Join(dir, "folder.flac")); err == nil {
			t.Error("folder read as file")
		}
		for _, p := range []string{
			writeFile(t, filepath.Join(dir, "empty.flac"), nil),
			writeFile(t, filepath.Join(dir, "garbage.flac"), []byte("this is not a flac file at all, just text")),
			writeFile(t, filepath.Join(dir, "header.m4a"), []byte("\x00\x00\x00\x20ftypM4A \x00\x00\x00\x00")),
		} {
			if _, err := Read(p); err == nil {
				t.Errorf("%s read without error", filepath.Base(p))
			}
		}
		full := mustBytes(t, filepath.Join("testdata", "track.flac"))
		_, _ = Read(writeFile(t, filepath.Join(dir, "half.flac"), full[:len(full)/2]))
	})
}

func TestTempAndSweep(t *testing.T) {
	f, err := createTemp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if !IsTemp(filepath.Base(f.Name())) {
		t.Errorf("%s not temp", f.Name())
	}
	for _, name := range []string{".shelf-tmp-", ".shelf-tmp-0123456789abcde", ".shelf-tmp-0123456789abcdef0", ".shelf-tmp-0123456789abcdeg",
		"shelf-tmp-0123456789abcdef", "01 Track.flac", ".shelf-tmp-0123456789abcdef.flac"} {
		if IsTemp(name) {
			t.Errorf("%q passed as temp", name)
		}
	}

	root := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		return writeFile(t, p, []byte("x"))
	}
	tmp1 := mk("qobuz/Album/.shelf-tmp-0123456789abcdef")
	tmp2 := mk("Rock/Artist/Album/CD 01/.shelf-tmp-fedcba9876543210")
	keep := []string{
		mk("qobuz/Album/01 Track.flac"), mk("qobuz/Album/.shelf-tmp-short"),
		mk(".stfolder/.shelf-tmp-0123456789abcdef"), mk("qobuz/.hidden/.shelf-tmp-0123456789abcdef"),
	}
	dirTmp := filepath.Join(root, "qobuz", ".shelf-tmp-aaaaaaaaaaaaaaaa")
	_ = os.MkdirAll(dirTmp, 0o755)
	symTmp := filepath.Join(root, "qobuz", ".shelf-tmp-bbbbbbbbbbbbbbbb")
	_ = os.Symlink(tmp1, symTmp)

	if removed, err := Sweep(root, os.Getuid()+1); err != nil || len(removed) != 0 {
		t.Fatalf("other uid: %v %v", removed, err)
	}
	removed, err := Sweep(root, os.Getuid())
	slices.Sort(removed)
	if err != nil || !slices.Equal(removed, []string{tmp2, tmp1}) {
		t.Fatalf("removed %v err=%v", removed, err)
	}
	for _, p := range append(keep, dirTmp) {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if _, err := os.Lstat(symTmp); err != nil {
		t.Errorf("symlink gone: %v", err)
	}

	if os.Getuid() != 0 {
		r2 := t.TempDir()
		locked, open := filepath.Join(r2, "Rock"), filepath.Join(r2, "qobuz")
		_ = os.Mkdir(locked, 0o755)
		_ = os.Mkdir(open, 0o755)
		tmp := writeFile(t, filepath.Join(open, ".shelf-tmp-0123456789abcdef"), nil)
		_ = os.Chmod(locked, 0o000)
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if removed, err := Sweep(r2, os.Getuid()); err == nil || !slices.Equal(removed, []string{tmp}) {
			t.Errorf("unreadable sweep: removed=%v err=%v", removed, err)
		}
		if _, err := Sweep(filepath.Join(r2, "missing"), os.Getuid()); err == nil {
			t.Error("missing root gave no error")
		}
	}
}
