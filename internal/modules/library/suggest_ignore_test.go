package library

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/modules/library/acoustid"
	"github.com/tikhonp/shelf/internal/modules/library/lrclib"
	"github.com/tikhonp/shelf/internal/modules/library/musicbrainz"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	blueID  = "11111111-1111-4111-8111-111111111111"
	threeID = "55555555-5555-4555-8555-555555555555"
	bachID  = "66666666-6666-4666-8666-666666666666"
)

// services stands in for MusicBrainz, the Cover Art Archive, LRCLIB and
// the image hosts, with the recorded answers in musicbrainz/testdata.
type services struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	paths    []string
	queries  []string
	mbCalls  atomic.Int32
	down     bool
	busy     bool
	busyPath string
	lyricsOn bool
}

func (s *services) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.paths = append(s.paths, r.URL.Path+"?inc="+r.URL.Query().Get("inc"))
	if q := r.URL.Query().Get("query"); q != "" {
		s.queries = append(s.queries, q)
	}
	down, busy, busyPath := s.down, s.busy, s.busyPath
	s.mu.Unlock()
	if down {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if busy || busyPath != "" && strings.HasPrefix(r.URL.Path, busyPath) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	send := func(name string) {
		b, err := os.ReadFile(filepath.Join("musicbrainz", "testdata", name))
		if err != nil {
			s.t.Error(err)
		}
		_, _ = w.Write([]byte(strings.ReplaceAll(string(b), "http://coverartarchive.org", s.srv.URL+"/img")))
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/ws/2/") {
		s.mbCalls.Add(1)
	}
	switch {
	case p == "/ws/2/release/"+blueID:
		send("release-blue.json")
	case p == "/ws/2/release/"+threeID:
		send("release-three.json")
	case p == "/ws/2/release/"+bachID:
		send("release-classical.json")
	case p == "/ws/2/release":
		switch q := r.URL.Query().Get("query"); {
		case q == `barcode:"075992203823"` || strings.Contains(q, `"Blue`):
			send("search-blue.json")
		case strings.Contains(q, "Goldberg"):
			send("search-classical.json")
		default:
			_, _ = w.Write([]byte(`{"releases": []}`))
		}
	case p == "/ws/2/recording" && r.URL.Query().Get("query") == `isrc:"USRE10000001"`:
		send("isrc.json")
	case p == "/ws/2/recording":
		_, _ = w.Write([]byte(`{"recordings": []}`))
	case p == "/caa/release/"+blueID:
		send("caa.json")
	case strings.HasPrefix(p, "/img/"):
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpegOf(s.t, 40, 40))
	case p == "/lrclib/get" && s.lyricsOn && r.URL.Query().Get("track_name") == "All I Want":
		_, _ = w.Write([]byte(`{"plainLyrics": "I am on a lonely road", "syncedLyrics": "[00:01.00] I am on a lonely road", "instrumental": false}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *services) asked(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.paths, func(p string) bool { return strings.HasPrefix(p, prefix) })
}

func (s *services) lastQuery() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queries) == 0 {
		return ""
	}
	return s.queries[len(s.queries)-1]
}

// catalog is a source that searches and reads albums.
type catalog struct {
	album    source.Item
	err      error
	searches atomic.Int32
	reads    atomic.Int32
	read     string
}

func (*catalog) ID() string                           { return "cat" }
func (*catalog) Name() string                         { return "Catalog" }
func (*catalog) Health(context.Context) source.Health { return source.Health{OK: true} }
func (*catalog) SearchKinds() []source.Kind           { return []source.Kind{source.KindAlbum} }
func (c *catalog) Search(context.Context, source.Query) (source.Page, error) {
	c.searches.Add(1)
	if c.err != nil {
		return source.Page{}, c.err
	}
	hit := c.album
	hit.Tracks = nil
	return source.Page{Items: []source.Item{hit}, Total: 1}, nil
}

func (c *catalog) Item(_ context.Context, ref source.Ref) (source.Item, error) {
	c.reads.Add(1)
	c.read = ref.ID
	if ref.ID != c.album.Ref.ID {
		return source.Item{}, source.ErrNotFound
	}
	return c.album, nil
}

func blueItem() source.Item {
	return source.Item{Ref: source.Ref{Source: "cat", Kind: source.KindAlbum, ID: "alb-9"}, Title: "Blue", Artist: "Joni Mitchell",
		ReleaseDate: "1971-06-22", Label: "Reprise Records", UPC: "075992203823", Genre: "Pop", TrackCount: 2,
		CoverURL: "http://cover.test/blue.jpg", Tracks: []source.Track{
			{ID: "t1", Position: 1, Title: "All I Want", Artist: "Joni Mitchell", ISRC: "USRE10000001", Duration: 1},
			{ID: "t2", Position: 2, Title: "My Old Man", Version: "Remastered", Artist: "Joni Mitchell", ISRC: "USRE10000002", Duration: 1},
		}}
}

// suggestRig is a rig whose lookups reach the stand-ins.
func suggestRig(t *testing.T) (*rig, *services, *catalog) {
	r := newRig(t)
	sv := &services{t: t}
	sv.srv = httptest.NewServer(http.HandlerFunc(sv.handle))
	t.Cleanup(sv.srv.Close)
	cache := lookups{db: r.m.store.db, now: time.Now}
	r.m.MB = musicbrainz.New("test", cache)
	r.m.MB.Base, r.m.MB.CoverBase, r.m.MB.Limit, r.m.MB.Retry, r.m.MB.CoverRetry = sv.srv.URL+"/ws/2", sv.srv.URL+"/caa", musicbrainz.NewLimiter(0), nil, nil
	r.m.Lyrics = lrclib.New("test", cache)
	r.m.Lyrics.Base = sv.srv.URL + "/lrclib"
	cat := &catalog{album: blueItem()}
	cat.album.CoverURL = sv.srv.URL + "/img/catalog.jpg"
	reg := source.NewRegistry()
	if err := reg.Add(cat); err != nil {
		t.Fatal(err)
	}
	r.m.sources = reg
	return r, sv, cat
}

// printRig is a rig whose AcoustID answers with the release, and whose fpcalc
// is a script.
func printRig(t *testing.T, release string) (*rig, *services, *atomic.Int32) {
	t.Helper()
	r, sv, _ := suggestRig(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if release == "" {
			_, _ = w.Write([]byte(`{"status": "ok", "results": []}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"status": "ok", "results": [{"score": 0.95, "recordings": [{"id": "rec", "releases": [{"id": %q}]}]},
			{"score": 0.2, "recordings": [{"id": "weak", "releases": [{"id": "not-this-one"}]}]}]}`, release)
	}))
	t.Cleanup(srv.Close)
	fp := filepath.Join(t.TempDir(), "fpcalc")
	if err := os.WriteFile(fp, []byte("#!/bin/sh\necho '{\"duration\": 1, \"fingerprint\": \"AQAA\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.m.Prints = acoustid.New("key", "test")
	r.m.Prints.Base, r.m.Prints.FPCalc, r.m.Prints.Limit = srv.URL, fp, musicbrainz.NewLimiter(0)
	return r, sv, &calls
}

// blueAlbum adds the two tracks of Blue with the overrides, walks, and
// gives the album's row ID.
func (r *rig) blueAlbum(over1, over2 map[string][]string) int64 {
	r.t.Helper()
	t1 := blue("1", map[string][]string{"TITLE": {"All I Want"}})
	t2 := blue("2", map[string][]string{"TITLE": {"My Old Man"}})
	for k, v := range over1 {
		t1[k] = v
	}
	for k, v := range over2 {
		t2[k] = v
	}
	for _, t := range []map[string][]string{t1, t2} {
		for k, v := range t {
			if v == nil {
				delete(t, k)
			}
		}
	}
	r.add("folk/Blue/01.flac", "track.flac", t1)
	r.add("folk/Blue/02.flac", "track.flac", t2)
	r.walk()
	return r.albums("").Albums[0].ID
}

func (r *rig) suggest(id int64, query string) suggestionsJSON {
	r.t.Helper()
	var s suggestionsJSON
	r.getJSON("/api/library/albums/"+itoa(id)+"/suggestions"+query, &s)
	return s
}

// find gives a field's suggestions, of the album with track 0.
func find(s suggestionsJSON, track int64, field string) []Suggestion {
	list := s.Album
	if track != 0 {
		list = nil
		for _, t := range s.Tracks {
			if t.ID == track {
				list = t.Suggestions
			}
		}
	}
	var out []Suggestion
	for _, sg := range list {
		if sg.Field == field {
			out = append(out, sg)
		}
	}
	return out
}

func trackIDs(t *testing.T, r *rig, id int64) []int64 {
	t.Helper()
	var out []int64
	for _, tr := range r.open(id).Tracks {
		out = append(out, tr.ID)
	}
	return out
}

func TestSuggestionsFromTheFilesRelease(t *testing.T) {
	r, sv, _ := suggestRig(t)
	sv.lyricsOn = true
	id := r.blueAlbum(map[string][]string{"MUSICBRAINZ_ALBUMID": {blueID}}, map[string][]string{"MUSICBRAINZ_ALBUMID": {blueID}})
	r.write("folk/Blue/02.lrc", []byte("[00:01.00] la"))
	tr := trackIDs(t, r, id)
	s := r.suggest(id, "")

	if a := s.Anchor; a == nil || a.ID != blueID || a.By != byFiles || !a.Matched || a.Tracks != 2 || a.URL != "https://musicbrainz.org/release/"+blueID {
		t.Fatalf("anchor %+v", s.Anchor)
	}
	// MusicBrainz and the catalog agree on the label, so it is surer than
	// either, and shows once with the anchor.
	label := find(s, 0, "recordlabel")
	if len(label) != 1 || label[0].Values[0] != "Reprise Records" || label[0].Anchor != blueID ||
		!slices.Equal(label[0].Sources, []string{srcMB, "Catalog"}) || label[0].Source != srcMB || label[0].Confidence < 96 {
		t.Fatalf("label %+v", label)
	}
	if bc := find(s, 0, "barcode"); len(bc) != 1 || bc[0].Anchor != blueID || len(bc[0].Sources) != 2 {
		t.Fatalf("barcode %+v", bc)
	}
	for _, f := range []string{"album", "albumartist", "releasedate"} {
		if sg := find(s, 0, f); sg != nil {
			t.Errorf("%s suggested though the tracks hold it: %+v", f, sg)
		}
	}
	if g := find(s, 0, "genre"); len(g) != 2 || g[0].Values[0] != "folk" || g[0].Anchor != "" {
		t.Fatalf("genre %+v", g)
	}
	fill := find(s, 0, "musicbrainz_trackid")
	if len(fill) != 1 || fill[0].Anchor != blueID || fill[0].Values != nil ||
		fill[0].Tracks[tr[0]][0] != "33333333-0000-4000-8000-000000000001" || fill[0].Tracks[tr[1]][0] != "33333333-0000-4000-8000-000000000002" {
		t.Fatalf("release track IDs %+v", fill)
	}
	if a := find(s, tr[1], "artist"); len(a) != 1 || a[0].Values[0] != "Joni Mitchell & James Taylor" {
		t.Fatalf("artist %+v", a)
	}
	if ids := find(s, 0, "musicbrainz_artistid"); len(ids) != 1 || len(ids[0].Tracks[tr[1]]) != 2 {
		t.Fatalf("artist IDs %+v", ids)
	}
	if ti := find(s, tr[1], "title"); len(ti) != 1 || ti[0].Values[0] != "My Old Man (Remastered)" || ti[0].Source != "Catalog" {
		t.Fatalf("title %+v", ti)
	}
	if l := find(s, tr[0], "lyrics"); l != nil {
		t.Fatalf("lyrics come with the album: %+v", l)
	}
	if len(s.Covers) != 2 || s.Covers[0].Source != srcCAA || s.Covers[0].Anchor != blueID || s.Covers[1].Source != "Catalog" {
		t.Fatalf("covers %+v", s.Covers)
	}
	if len(s.Notes) != 1 || s.Notes[0].Track != tr[1] || s.Notes[0].Field != "lyrics" {
		t.Fatalf("notes %+v", s.Notes)
	}
	if len(s.Unavailable) != 0 {
		t.Fatalf("unavailable %+v", s.Unavailable)
	}

	// A second opening is answered from the stored lookups.
	before := sv.mbCalls.Load()
	r.suggest(id, "")
	if sv.mbCalls.Load() != before {
		t.Fatalf("MusicBrainz asked again: %d calls", sv.mbCalls.Load()-before)
	}
}

func TestLyrics(t *testing.T) {
	r, sv, _ := suggestRig(t)
	sv.lyricsOn = true
	id := r.blueAlbum(nil, map[string][]string{"LYRICS": {"[00:01.00] I am on a lonely road"}, "TITLE": {"All I Want"}})
	tr := trackIDs(t, r, id)
	var s trackSuggestionsJSON
	r.getJSON("/api/library/tracks/"+itoa(tr[0])+"/suggestions", &s)
	if len(s.Suggestions) != 1 || s.Suggestions[0].Values[0] != "[00:01.00] I am on a lonely road" || s.Suggestions[0].Source != srcLRCLIB ||
		s.Suggestions[0].Confidence != 70 || len(s.Unavailable) != 0 {
		t.Fatalf("lyrics %+v", s)
	}
	r.getJSON("/api/library/tracks/"+itoa(tr[1])+"/suggestions", &s)
	if len(s.Suggestions) != 0 {
		t.Fatalf("held lyrics suggested: %+v", s)
	}
	sv.down = true
	r.getJSON("/api/library/tracks/"+itoa(tr[0])+"/suggestions", &s)
	if len(s.Suggestions) != 1 {
		t.Fatalf("stored lyrics: %+v", s)
	}
	r.add("folk/Blue/03.flac", "track.flac", blue("3", map[string][]string{"TITLE": {"Little Green"}}))
	r.walk()
	d := r.open(r.albums("").Albums[0].ID)
	r.getJSON("/api/library/tracks/"+itoa(d.Tracks[2].ID)+"/suggestions", &s)
	if len(s.Suggestions) != 0 || len(s.Unavailable) != 1 || s.Unavailable[0].Source != srcLRCLIB {
		t.Fatalf("LRCLIB down: %+v", s)
	}
	if rec := r.do(http.MethodGet, "/api/library/tracks/999/suggestions"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown track: %d", rec.Code)
	}
}

func TestAnchorWays(t *testing.T) {
	for _, tc := range []struct {
		name      string
		over      map[string][]string
		query     string
		by        string
		id        string
		matched   bool
		reason    string
		search    []string
		notSearch string
		notAsked  string
	}{
		{name: "barcode", over: map[string][]string{"BARCODE": {"075992203823"}}, by: byBarcode, id: blueID, matched: true, notAsked: "/ws/2/release/" + threeID},
		{name: "isrc", over: map[string][]string{"ISRC": {"USRE10000001"}}, by: byISRC, id: blueID, matched: true},
		{name: "search", by: bySearch, id: blueID, matched: true, search: []string{`release:"Blue"`, `artist:"Joni Mitchell"`}},
		{name: "compilation", over: map[string][]string{"ALBUMARTIST": {"Various Artists"}, "ALBUMARTISTS": nil, "COMPILATION": {"1"}},
			by: bySearch, id: blueID, matched: true, notSearch: "artist:"},
		{name: "live", over: map[string][]string{"ALBUM": {"Blue Live"}}, by: bySearch, id: blueID, matched: true, search: []string{"secondarytype:live"}},
		{name: "staged", over: map[string][]string{"MUSICBRAINZ_ALBUMID": {threeID}}, query: "?anchor=" + url.QueryEscape("https://musicbrainz.org/release/"+blueID),
			by: byStaged, id: blueID, matched: true},
		{name: "files fail the threshold", over: map[string][]string{"MUSICBRAINZ_ALBUMID": {threeID}}, by: byFiles, id: threeID,
			reason: "The release has 3 tracks and the album 2."},
		{name: "files name no release", over: map[string][]string{"MUSICBRAINZ_ALBUMID": {"00000000-0000-4000-8000-000000000000"}}, by: byFiles,
			id: "00000000-0000-4000-8000-000000000000", reason: "MusicBrainz has no release with this ID."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sv, _ := suggestRig(t)
			id := r.blueAlbum(tc.over, tc.over)
			s := r.suggest(id, tc.query)
			if tc.by == "" {
				if s.Anchor != nil {
					t.Fatalf("anchor %+v", s.Anchor)
				}
			} else if a := s.Anchor; a == nil || a.By != tc.by || a.ID != tc.id || a.Matched != tc.matched || a.Reason != tc.reason {
				t.Fatalf("anchor %+v", s.Anchor)
			}
			q := sv.lastQuery()
			for _, w := range tc.search {
				if !strings.Contains(q, w) {
					t.Errorf("query %q lacks %q", q, w)
				}
			}
			if tc.notSearch != "" && strings.Contains(q, tc.notSearch) {
				t.Errorf("query %q has %q", q, tc.notSearch)
			}
			if tc.notAsked != "" && sv.asked(tc.notAsked) {
				t.Errorf("asked for %s", tc.notAsked)
			}
			ids := find(s, 0, "musicbrainz_albumid")
			if tc.matched != (len(ids) == 1) {
				t.Fatalf("album ID suggestions %+v", ids)
			}
			if !tc.matched {
				if bc := find(s, 0, "barcode"); tc.over["BARCODE"] == nil && (len(bc) != 1 || bc[0].Anchor != "" || bc[0].Source != "Catalog") {
					t.Fatalf("barcode %+v", bc)
				}
			}
		})
	}
	t.Run("bad anchor", func(t *testing.T) {
		r, _, _ := suggestRig(t)
		id := r.blueAlbum(nil, nil)
		if rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(id)+"/suggestions?anchor=nope"); rec.Code != http.StatusBadRequest {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if rec := r.do(http.MethodGet, "/api/library/albums/999/suggestions"); rec.Code != http.StatusNotFound {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	})
}

func TestClassicalSuggestsComposers(t *testing.T) {
	r, sv, _ := suggestRig(t)
	over := map[string][]string{"ALBUM": {"Goldberg Variations"}, "ALBUMARTIST": {"Glenn Gould"}, "ALBUMARTISTS": nil, "GENRE": {"Classical"}}
	id := r.blueAlbum(over, over)
	tr := trackIDs(t, r, id)
	s := r.suggest(id, "")
	if s.Anchor == nil || s.Anchor.ID != bachID || !s.Anchor.Matched {
		t.Fatalf("anchor %+v", s.Anchor)
	}
	if q := sv.lastQuery(); strings.Contains(q, "artist:") {
		t.Fatalf("query %q", q)
	}
	if !sv.asked("/ws/2/release/" + bachID + "?inc=artist-credits+labels+recordings+release-groups+isrcs+genres+recording-level-rels+work-rels+work-level-rels+artist-rels") {
		t.Fatal("the release was read without its works")
	}
	if c := find(s, tr[0], "composer"); len(c) != 1 || c[0].Values[0] != "Johann Sebastian Bach" {
		t.Fatalf("composer %+v", c)
	}
	if w := find(s, tr[1], "work"); len(w) != 1 || w[0].Values[0] != "Goldberg-Variationen, BWV 988: Variatio 1" {
		t.Fatalf("work %+v", w)
	}
	if c := find(s, 0, "catalognumber"); c != nil {
		t.Fatalf("[none] suggested: %+v", c)
	}
}

func TestLocalSuggestions(t *testing.T) {
	r, _, cat := suggestRig(t)
	r.m.MB, r.m.Lyrics = nil, nil
	dir := "folk/Northern Static - Low Tide Hymns (2019) [24B-96kHz]"
	strip := map[string][]string{"TITLE": nil, "TRACKNUMBER": nil, "ALBUM": nil, "ALBUMARTIST": nil, "ALBUMARTISTS": nil}
	with := func(over map[string][]string) map[string][]string {
		tags := tagged(strip)
		for k, v := range over {
			tags[k] = v
		}
		return tags
	}
	r.add(dir+"/01 - Shoreline.flac", "track.flac", with(map[string][]string{"GENRE": {"Folk"}}))
	r.add(dir+"/02 - Joni Mitchell - Undertow.flac", "track.flac", with(map[string][]string{"GENRE": {"Folk"}}))
	r.add(dir+"/1-03 Tide.flac", "track.flac", with(map[string][]string{"GENRE": {"Rock"}}))
	r.write(dir+"/shelf.txt", []byte(`Music Shelf download 7
Source: Catalog
Kind: track
Source ID: t1
Title: Shoreline

Music Shelf download 8
Source: Catalog
Kind: album
Source ID: alb-9
Title: Low Tide Hymns
Artist: Northern Static
UPC: 0000000000017
Tracks:
  1  01 - Shoreline.flac  track 111  ISRC XX0000000001  FLAC 24/96  done
  2  02 - Joni Mitchell - Undertow.flac  track 112  ISRC XX0000000002  FLAC 24/96  done
  3  Tide  track 113  failed
`))
	r.walk()
	id := r.albums("").Albums[0].ID
	byName := map[string]int64{}
	for _, tr := range r.open(id).Tracks {
		byName[filepath.Base(tr.Path)] = tr.ID
	}
	s := r.suggest(id, "")

	one, two, three := byName["01 - Shoreline.flac"], byName["02 - Joni Mitchell - Undertow.flac"], byName["1-03 Tide.flac"]
	want := map[int64]map[string]string{
		one:   {"title": "Shoreline", "track": "1", "isrc": "XX0000000001"},
		two:   {"title": "Undertow", "track": "2", "isrc": "XX0000000002"},
		three: {"title": "Tide", "track": "3", "disc": "1", "artist": ""},
	}
	for tr, fields := range want {
		for f, v := range fields {
			got := find(s, tr, f)
			if v == "" {
				if got != nil {
					t.Errorf("track %d %s: %+v", tr, f, got)
				}
				continue
			}
			if len(got) == 0 || got[0].Values[0] != v {
				t.Errorf("track %d %s: %+v, want %q", tr, f, got, v)
			}
		}
	}
	if a := find(s, one, "title"); a[0].Source != srcFileName || a[0].Confidence != 45 {
		t.Errorf("title %+v", a)
	}
	if a := find(s, 0, "album"); len(a) != 1 || a[0].Values[0] != "Low Tide Hymns" || !slices.Equal(a[0].Sources, []string{srcShelf, srcFolder}) || a[0].Confidence != 93 {
		t.Fatalf("album %+v", a)
	}
	if a := find(s, 0, "albumartist"); len(a) != 1 || a[0].Values[0] != "Northern Static" {
		t.Fatalf("album artist %+v", a)
	}
	g := find(s, 0, "genre")
	if len(g) != 2 || g[0].Values[0] != "Folk" || g[0].Confidence != 73 || g[1].Values[0] != "Rock" || g[1].Confidence != 57 {
		t.Fatalf("genre %+v", g)
	}
	if cat.searches.Load() != 0 || cat.read != "alb-9" {
		t.Fatalf("catalog: %d searches, read %q", cat.searches.Load(), cat.read)
	}
}

func TestSplitSuggestions(t *testing.T) {
	r := newRig(t)
	cfg := tagio.NavidromeConfig{ArtistSplitExceptions: []string{"Salt / Sea"}}
	r.m = r.module(func(context.Context) (tagio.NavidromeConfig, error) { return cfg, nil })
	r.m.MB = nil
	dir := "folk/Low Tide Hymns"
	for name, over := range map[string]map[string][]string{
		"01.flac": {"ARTIST": {"Northern Static feat. Joni Mitchell; Salt / Sea"}},
		"02.flac": {"ARTIST": {"Northern Static"}},
		"03.flac": {"ARTIST": {"Northern Static feat. Joni Mitchell"}, "ARTISTS": {"Northern Static", "Joni Mitchell"}},
		"04.flac": {"ARTIST": {"Salt / Sea"}},
	} {
		r.add(dir+"/"+name, "track.flac", tagged(over))
	}
	r.walk()
	id := r.albums("").Albums[0].ID
	byName := map[string]int64{}
	for _, tr := range r.open(id).Tracks {
		byName[filepath.Base(tr.Path)] = tr.ID
	}
	s := r.suggest(id, "")
	got := find(s, byName["01.flac"], "artists")
	if len(got) != 1 || !slices.Equal(got[0].Values, []string{"Northern Static", "Joni Mitchell", "Salt / Sea"}) ||
		got[0].Source != srcSplit || got[0].Confidence != 50 {
		t.Fatalf("split %+v", got)
	}
	for _, name := range []string{"02.flac", "03.flac", "04.flac"} {
		if got := find(s, byName[name], "artists"); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := find(s, 0, "artists"); got != nil {
		t.Errorf("album: %+v", got)
	}
}

func TestSuggestionsWhenServicesFail(t *testing.T) {
	r, sv, cat := suggestRig(t)
	sv.down = true
	cat.err = &source.Unavailable{Reason: "token expired"}
	id := r.blueAlbum(nil, nil)
	s := r.suggest(id, "")
	got := map[string]string{}
	for _, u := range s.Unavailable {
		got[u.Source] = u.Message
	}
	if got[srcMB] != "MusicBrainz doesn't answer, so its suggestions are missing." || got["Catalog"] != "Catalog: token expired" || len(got) != 2 {
		t.Fatalf("unavailable %+v", s.Unavailable)
	}
	if s.Anchor != nil || len(s.Covers) != 0 {
		t.Fatalf("anchor %+v, covers %+v", s.Anchor, s.Covers)
	}
	var n int
	if err := r.m.store.db.R.Get(&n, `SELECT count(*) FROM library_lookups`); err != nil || n != 0 {
		t.Fatalf("%d lookups stored, %v", n, err)
	}
	sv.mu.Lock()
	sv.down, sv.busy = false, true
	sv.mu.Unlock()
	s = r.suggest(id, "")
	got = map[string]string{}
	for _, u := range s.Unavailable {
		got[u.Source] = u.Message
	}
	if got[srcMB] != "MusicBrainz is busy, so its suggestions are missing." {
		t.Fatalf("busy unavailable %+v", s.Unavailable)
	}
	sv.mu.Lock()
	sv.busy, sv.busyPath = false, "/caa/"
	sv.mu.Unlock()
	s = r.suggest(id, "")
	if s.Anchor == nil || !s.Anchor.Matched || len(s.Album) == 0 || len(s.Covers) != 0 {
		t.Fatalf("anchor %+v, album %d, covers %+v", s.Anchor, len(s.Album), s.Covers)
	}
	got = map[string]string{}
	for _, u := range s.Unavailable {
		got[u.Source] = u.Message
	}
	if got[srcCAA] != "The Cover Art Archive is busy." || got[srcMB] != "" {
		t.Fatalf("caa busy unavailable %+v", s.Unavailable)
	}
}

func TestRemoteCovers(t *testing.T) {
	r, sv, cat := suggestRig(t)
	id := r.blueAlbum(map[string][]string{"MUSICBRAINZ_ALBUMID": {blueID}}, map[string][]string{"MUSICBRAINZ_ALBUMID": {blueID}})
	cat.album.CoverURL = sv.srv.URL + "/missing.jpg"
	s := r.suggest(id, "")
	if len(s.Covers) != 2 {
		t.Fatalf("covers %+v", s.Covers)
	}
	caa, broken := s.Covers[0].Image, s.Covers[1].Image
	rec := r.do(http.MethodGet, "/api/library/remote/"+caa)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || !sv.asked("/img/release/"+blueID+"/2-500.jpg") {
		t.Fatalf("preview: %d %s", rec.Code, rec.Header())
	}
	rec = r.post("/api/library/remote/"+caa+"/cover", nil)
	info := decode[imageInfo](t, rec)
	if rec.Code != http.StatusCreated || info.Width != 40 || !sv.asked("/img/release/"+blueID+"/2.jpg") {
		t.Fatalf("cover: %d %s", rec.Code, rec.Body)
	}
	if _, err := r.m.covers.get(info.ID); err != nil {
		t.Fatal(err)
	}
	if rec := r.do(http.MethodGet, "/api/library/remote/"+broken); rec.Code != http.StatusBadGateway {
		t.Fatalf("broken: %d", rec.Code)
	}
	if rec := r.post("/api/library/remote/"+strings.Repeat("0", 32)+"/cover", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown: %d", rec.Code)
	}

	if _, err := r.m.store.db.W.Exec(`UPDATE library_lookups SET fetched_at = '2000-01-01T00:00:00.000Z'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.store.db.W.Exec(`UPDATE library_remote SET created_at = '2000-01-01T00:00:00.000Z'`); err != nil {
		t.Fatal(err)
	}
	if n, err := r.m.store.trimLookups(bg, time.Now()); err != nil || n == 0 {
		t.Fatalf("trimmed %d, %v", n, err)
	}
	if rec := r.do(http.MethodGet, "/api/library/remote/"+caa); rec.Code != http.StatusNotFound {
		t.Fatalf("after retention: %d", rec.Code)
	}
}

func TestSaveRefusesTwoReleases(t *testing.T) {
	r := newRig(t)
	id := r.blueAlbum(map[string][]string{"MUSICBRAINZ_ALBUMID": {blueID}}, map[string][]string{"MUSICBRAINZ_ALBUMID": {blueID}})
	d := r.open(id)
	save := func(tracks []trackEdits) (int, refusal) {
		rec := r.post("/api/library/albums/"+itoa(id)+"/save", saveBody{Tracks: tracks})
		return rec.Code, decode[refusal](t, rec)
	}
	code, ref := save(everyTrack(d,
		editJSON{Field: "barcode", Values: []string{"1"}, Anchor: blueID},
		editJSON{Field: "catalognumber", Values: []string{"2"}, Anchor: threeID}))
	if code != http.StatusUnprocessableEntity || !strings.Contains(ref.Error, "two MusicBrainz releases") {
		t.Fatalf("two anchors: %d %+v", code, ref)
	}
	code, ref = save(everyTrack(d, editJSON{Field: "barcode", Values: []string{"1"}, Anchor: "nope"}))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("bad anchor: %d %+v", code, ref)
	}
	code, ref = save(everyTrack(d, editJSON{Field: "barcode", Values: []string{"1"}, Anchor: threeID}))
	if code != http.StatusUnprocessableEntity || ref.Track == 0 || !strings.Contains(ref.Error, "album ID") {
		t.Fatalf("other release: %d %+v", code, ref)
	}
	code, ref = save([]trackEdits{{ID: d.Tracks[0].ID, Revision: d.Tracks[0].Revision, Edits: []editJSON{
		{Field: "barcode", Values: []string{"1"}, Anchor: threeID},
		{Field: "musicbrainz_albumid", Values: []string{threeID}, Anchor: threeID}}}})
	if code != http.StatusUnprocessableEntity || ref.Track != d.Tracks[1].ID {
		t.Fatalf("half the album: %d %+v", code, ref)
	}
	rec := r.post("/api/library/albums/"+itoa(id)+"/save", saveBody{Tracks: everyTrack(d,
		editJSON{Field: "barcode", Values: []string{"1"}, Anchor: threeID},
		editJSON{Field: "musicbrainz_albumid", Values: []string{threeID}, Anchor: threeID},
		editJSON{Field: "comment", Values: []string{"typed"}}), Confirm: []string{ConfirmSplit, ConfirmMerge, ConfirmArtist}})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("one release: %d %s", rec.Code, rec.Body)
	}
}

func TestMergeAndNames(t *testing.T) {
	t.Run("merge", func(t *testing.T) {
		s := &subject{tracks: []*subjectTrack{{ID: 1}, {ID: 2}}}
		a := &anchor{ID: blueID, Matched: true}
		cands := []cand{
			{field: "recordlabel", values: []string{"Reprise"}, source: srcMB, p: 0.9, anchor: blueID},
			{field: "recordlabel", values: []string{"Reprise"}, source: "Catalog", p: 0.8},
			{field: "recordlabel", values: []string{"Reprise"}, source: "Catalog", p: 0.5},
			{field: "recordlabel", values: []string{"Asylum"}, source: srcShelf, p: 0.95},
			{field: "barcode", values: []string{"1"}, source: "Catalog", p: 0.8},
			{field: "genre", values: []string{"a"}, source: "x", p: 0.5},
			{field: "genre", values: []string{"b"}, source: "x", p: 0.6},
			{field: "genre", values: []string{"c"}, source: "x", p: 0.7},
			{field: "genre", values: []string{"d"}, source: "x", p: 0.8},
			{track: 2, field: "title", values: []string{"T"}, source: "x", p: 0.5},
		}
		got := map[string][]Suggestion{}
		for _, m := range merge(s, cands, a) {
			got[m.Field+itoa(m.track)] = append(got[m.Field+itoa(m.track)], m.Suggestion)
		}
		if l := got["recordlabel0"]; len(l) != 1 || l[0].Confidence != 98 || l[0].Anchor != blueID {
			t.Fatalf("label %+v", l)
		}
		if got["barcode0"] != nil {
			t.Fatalf("a release field without the anchor's value: %+v", got["barcode0"])
		}
		if g := got["genre0"]; len(g) != 3 || g[0].Values[0] != "d" || g[2].Values[0] != "b" {
			t.Fatalf("genre %+v", g)
		}
		if got["title2"] == nil {
			t.Fatal("track suggestion lost")
		}
		n := 0
		for _, m := range merge(s, cands, &anchor{ID: blueID}) {
			switch m.Field {
			case "recordlabel":
				n++
			case "barcode":
				n += 10
			}
		}
		if n != 11 {
			t.Fatalf("unanchored: %d", n)
		}
		if percent(0.999) != 99 || percent(0) != 1 {
			t.Fatal("percent bounds")
		}
	})

	t.Run("rivals", func(t *testing.T) {
		track := func(id int64, tags map[string][]string) *subjectTrack {
			return &subjectTrack{ID: id, View: tagio.View{Tags: tags}}
		}
		s := &subject{tracks: []*subjectTrack{
			track(1, map[string][]string{"album": {"Blue"}, "albumartist": {"Joni"}, "genre": {"Folk"}, "title": {"A"}}),
			track(2, map[string][]string{"album": {"Blue"}, "albumartist": {"Joni"}, "genre": {"Folk"}, "title": {"B"}}),
		}}
		cands := []cand{
			{field: "album", values: []string{"Blue"}, source: srcFolder, p: 0.5},
			{field: "album", values: []string{"Blue (Remastered)"}, source: srcMB, p: 0.9},
			{field: "albumartist", values: []string{"Joni Mitchell"}, source: srcMB, p: 0.9},
			{field: "albumartist", values: []string{"J. Mitchell"}, source: srcShelf, p: 0.8},
			{field: "genre", values: []string{"Folk"}, source: srcMB, p: 0.9},
			{field: "genre", values: []string{"Rock"}, source: "Catalog", p: 0.5},
			{track: 2, field: "title", values: []string{"B"}, source: srcFileName, p: 0.5},
			{track: 2, field: "title", values: []string{"Bee"}, source: "Catalog", p: 0.5},
			{track: 1, field: "title", values: []string{"Aye"}, source: "Catalog", p: 0.5},
		}
		rival := map[string]bool{}
		for _, m := range merge(s, cands, nil) {
			rival[m.Field+itoa(m.track)+":"+strings.Join(m.Values, ",")] = m.Rival
		}
		want := map[string]bool{
			"album0:Blue (Remastered)":   true,
			"albumartist0:Joni Mitchell": false,
			"albumartist0:J. Mitchell":   false,
			"genre0:Rock":                false,
			"title2:Bee":                 true,
			"title1:Aye":                 false,
		}
		if len(rival) != len(want) {
			t.Fatalf("suggestions %v", rival)
		}
		for k, w := range want {
			if got, ok := rival[k]; !ok || got != w {
				t.Errorf("%s: rival %v (shown %v), want %v", k, got, ok, w)
			}
		}
	})

	t.Run("parse names", func(t *testing.T) {
		for name, want := range map[string][3]string{
			"01 - So What.flac":         {"", "1", "So What"},
			"01. So What.m4a":           {"", "1", "So What"},
			"1-02 Freddie.flac":         {"1", "2", "Freddie"},
			"2-10 - Blue in Green.flac": {"2", "10", "Blue in Green"},
			"03-Flamenco.flac":          {"", "3", "Flamenco"},
			"Untitled.flac":             {"", "", "Untitled"},
		} {
			got := [3]string{}
			for _, c := range nameSuggestions(&subjectTrack{ID: 1, Path: "a/" + name}) {
				switch c.field {
				case "disc":
					got[0] = c.values[0]
				case "track":
					got[1] = c.values[0]
				case "title":
					got[2] = c.values[0]
				}
			}
			if got != want {
				t.Errorf("%s: %q", name, got)
			}
		}
		for folder, want := range map[string][2]string{
			"qobuz/Miles Davis - Kind of Blue (1959) [24B-192kHz]": {"Miles Davis", "Kind of Blue"},
			"qobuz/[INCOMPLETE] Miles Davis - Kind of Blue (1959)": {"Miles Davis", "Kind of Blue"},
			"apple-music/Miles Davis/Kind of Blue":                 {"Miles Davis", "Kind of Blue"},
			"jazz/[1959] Kind of Blue":                             {"", "Kind of Blue"},
		} {
			got := [2]string{}
			for _, c := range folderSuggestions(&subject{row: albumRow{Folder: folder}, tracks: []*subjectTrack{{}}}) {
				if c.field == "albumartist" {
					got[0] = c.values[0]
				} else {
					got[1] = c.values[0]
				}
			}
			if got != want {
				t.Errorf("%s: %q", folder, got)
			}
		}
	})
}

func TestAudioFingerprinting(t *testing.T) {
	unknown := map[string][]string{"ALBUM": {"Nothing Like It"}}

	t.Run("finds anchor when text finds nothing", func(t *testing.T) {
		r, _, calls := printRig(t, blueID)
		id := r.blueAlbum(unknown, unknown)
		events, stop := r.hub.Subscribe(SuggestionsTopic)
		defer stop()

		if first := r.suggest(id, ""); first.Anchor != nil || !first.Fingerprinting {
			t.Fatalf("%+v", first)
		}
		r.startJobs()
		r.drain()
		if n := calls.Load(); n != 2 {
			t.Fatalf("%d lookups", n)
		}
		select {
		case e := <-events:
			if e.Data.(printPayload).Album != id {
				t.Fatalf("%+v", e)
			}
		default:
			t.Fatal("no event")
		}
		second := r.suggest(id, "")
		if second.Fingerprinting || second.Anchor == nil || second.Anchor.By != byPrint || second.Anchor.ID != blueID || !second.Anchor.Matched {
			t.Fatalf("%+v", second)
		}
		r.suggest(id, "")
		r.drain()
		if n := calls.Load(); n != 2 {
			t.Fatalf("%d lookups", n)
		}
	})

	t.Run("miss is cached", func(t *testing.T) {
		r, _, calls := printRig(t, "")
		id := r.blueAlbum(unknown, unknown)
		r.suggest(id, "")
		r.startJobs()
		r.drain()
		if got := r.suggest(id, ""); got.Anchor != nil || got.Fingerprinting {
			t.Fatalf("%+v", got)
		}
		r.drain()
		if n := calls.Load(); n != 2 {
			t.Fatalf("%d lookups", n)
		}
	})

	t.Run("waits for text and guards", func(t *testing.T) {
		r, _, calls := printRig(t, blueID)
		id := r.blueAlbum(nil, nil)
		if got := r.suggest(id, ""); got.Anchor == nil || got.Anchor.By != bySearch || got.Fingerprinting || calls.Load() != 0 {
			t.Fatalf("%+v calls=%d", got, calls.Load())
		}

		r2, sv2, _ := printRig(t, blueID)
		id2 := r2.blueAlbum(unknown, unknown)
		sv2.mu.Lock()
		sv2.down = true
		sv2.mu.Unlock()
		if got := r2.suggest(id2, ""); got.Fingerprinting {
			t.Fatalf("down: %+v", got)
		}

		r3, _, _ := suggestRig(t)
		id3 := r3.blueAlbum(unknown, unknown)
		if got := r3.suggest(id3, ""); got.Fingerprinting {
			t.Fatalf("no key: %+v", got)
		}
	})

	t.Run("failed fpcalc stores nothing", func(t *testing.T) {
		r, _, calls := printRig(t, blueID)
		r.m.Prints.FPCalc = filepath.Join(t.TempDir(), "gone")
		id := r.blueAlbum(unknown, unknown)
		r.suggest(id, "")
		r.startJobs()
		r.drain()
		if calls.Load() != 0 {
			t.Fatal("asked AcoustID")
		}
		if got := r.suggest(id, ""); !got.Fingerprinting {
			t.Fatalf("%+v", got)
		}
	})

	t.Run("reports MusicBrainz error on candidate lookup", func(t *testing.T) {
		r, sv, _ := printRig(t, blueID)
		id := r.blueAlbum(unknown, unknown)
		r.suggest(id, "")
		r.startJobs()
		r.drain()
		sv.mu.Lock()
		sv.busyPath = "/ws/2/release/" + blueID
		sv.mu.Unlock()
		got := r.suggest(id, "")
		if got.Anchor != nil || len(got.Unavailable) != 1 || got.Unavailable[0].Source != srcMB ||
			got.Unavailable[0].Message != "MusicBrainz is busy, so its suggestions are missing." {
			t.Fatalf("unavailable %+v, anchor %+v", got.Unavailable, got.Anchor)
		}
	})
}

type warnRecorder struct{ messages []string }

func (w *warnRecorder) Warn(msg string, _ ...any) { w.messages = append(w.messages, msg) }

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestPatternedNdignoreWalk(t *testing.T) {
	r := newRig(t)
	r.write(".ndignore", []byte(
		"# root rules\r\n"+
			"   \r\n"+
			"  *.mp3  \r\n"+
			"/unsorted/\r\n"+
			"!/unsorted/keep.flac\r\n"+
			"/blocked\r\n"+
			"!/blocked/cannot-keep.flac\r\n"+
			"bonus/\r\n"+
			"track#1.flac\r\n"+
			`\#leading.flac`+"\r\n"+
			`\!bang.flac`+"\r\n"+
			"[unclosed\r\n",
	))
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/02.mp3", "track.mp3", blue("2", nil))
	r.add("folk/Blue/track#1.flac", "track.flac", blue("3", nil))
	r.add("folk/Blue/#leading.flac", "track.flac", blue("4", nil))
	r.add("folk/Blue/!bang.flac", "track.flac", blue("5", nil))
	r.add("unsorted/drop.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Unsorted"}}))
	r.add("unsorted/keep.flac", "track.flac", blue("2", map[string][]string{"ALBUM": {"Unsorted"}}))
	r.add("blocked/cannot-keep.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Blocked"}}))
	r.add("folk/Blue/bonus/03.flac", "track.flac", blue("6", nil))
	r.add("folk/bonus-tracks/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Bonus Tracks"}}))

	r.write("artist1/.ndignore", []byte("*.ogg\n"))
	r.add("artist1/album/01.ogg", "track.ogg", blue("1", map[string][]string{"ALBUM": {"Artist1"}}))
	r.add("artist1/album/02.flac", "track.flac", blue("2", map[string][]string{"ALBUM": {"Artist1"}}))
	r.add("artist2/album/01.ogg", "track.ogg", blue("1", map[string][]string{"ALBUM": {"Artist2"}}))

	r.write("jazz/Album/.ndignore", []byte("!01.mp3\n"))
	r.add("jazz/Album/01.mp3", "track.mp3", blue("1", map[string][]string{"ALBUM": {"Jazz"}}))
	r.add("jazz/Album/02.mp3", "track.mp3", blue("2", map[string][]string{"ALBUM": {"Jazz"}}))

	r.write("nested/.ndignore", []byte("!empty/01.flac\n"))
	r.write("nested/empty/.ndignore", []byte(""))
	r.add("nested/empty/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Empty"}}))
	r.add("nested/empty/sub/02.flac", "track.flac", blue("2", map[string][]string{"ALBUM": {"Empty Sub"}}))

	if st := r.walk(); st.Albums != 6 || st.Tracks != 6 {
		t.Fatalf("status %+v, want 6 albums and 6 tracks", st)
	}
	var titles []string
	for _, a := range r.albums("?sort=album").Albums {
		titles = append(titles, a.Title)
	}
	if want := []string{"Artist1", "Artist2", "Blue", "Bonus Tracks", "Jazz", "Unsorted"}; !slices.Equal(titles, want) {
		t.Fatalf("albums %q, want %q", titles, want)
	}

	r.write("artist2/.ndignore", []byte("*.ogg\n"))
	if st := r.walk(); st.Albums != 5 || st.Tracks != 5 {
		t.Fatalf("after adding artist2/.ndignore: %+v", st)
	}
	if err := os.Remove(filepath.Join(r.root, "artist2", ".ndignore")); err != nil {
		t.Fatal(err)
	}
	if st := r.walk(); st.Albums != 6 || st.Tracks != 6 || st.Read != 1 {
		t.Fatalf("after removing artist2/.ndignore: %+v", st)
	}

	// Empty (comment-only) .ndignore at root ignores everything.
	r2 := newRig(t)
	r2.write(".ndignore", []byte("# ignore everything\n"))
	r2.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	if st := r2.walk(); st.Albums != 0 || st.Tracks != 0 {
		t.Fatalf("empty root status %+v", st)
	}
}

func TestNdignoreCoversAndProvenance(t *testing.T) {
	r := newRig(t)
	reg := source.NewRegistry()
	if err := reg.Add(folderSource{id: "applemusic", name: "Apple Music", folder: "apple"}); err != nil {
		t.Fatal(err)
	}
	r.m.sources, r.m.ix.sources = reg, reg

	r.write(".ndignore", []byte("*.jpg\n*.txt\n"))
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	good := jpegOf(t, 40, 40)
	r.write("folk/Blue/cover.jpg", good[:len(good)/2])
	r.write("folk/Blue/shelf.txt", []byte(blockText))

	r.walk()
	l := r.albums("")
	if l.Total != 1 {
		t.Fatalf("albums %+v", l)
	}
	a := l.Albums[0]
	if !slices.ContainsFunc(a.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("walk issues %+v, want no_cover", a.Issues)
	}
	if a.Source.ID != "applemusic" || a.Source.By != byFile {
		t.Errorf("source %+v", a.Source)
	}
	if from, _ := r.m.albumCovers("folk/Blue", []string{"folk/Blue/01.flac"}); len(from) != 0 {
		t.Errorf("albumCovers %q, want empty", from)
	}

	var detail detailJSON
	r.getJSON("/api/library/albums/"+itoa(a.ID), &detail)
	if !slices.ContainsFunc(detail.Issues, func(i Issue) bool { return i.Kind == NoCover }) ||
		slices.ContainsFunc(detail.Issues, func(i Issue) bool { return i.Kind == BadCover }) {
		t.Errorf("opened album issues %+v", detail.Issues)
	}
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		if rec := r.do(http.MethodPost, "/api/library/albums/"+itoa(a.ID)+"/cover/repair"); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("POST repair: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(a.ID)+"/cover"); rec.Code != http.StatusNotFound {
		t.Errorf("GET cover: %d", rec.Code)
	}

	r.write("folk/Blue/cover.jpg", good)
	r.write("folk/Blue/.ndignore", []byte("!cover.jpg\n"))
	r.walk()
	a = r.albums("").Albums[0]
	if slices.ContainsFunc(a.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("walk issues after negation %+v", a.Issues)
	}
	r.getJSON("/api/library/albums/"+itoa(a.ID), &detail)
	if slices.ContainsFunc(detail.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("opened album issues after negation %+v", detail.Issues)
	}
	if rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(a.ID)+"/cover"); rec.Code != http.StatusOK {
		t.Errorf("GET cover after negation: %d", rec.Code)
	}

	r.write("folk/Discs/CD1/.ndignore", []byte("cover.jpg\n"))
	r.write("folk/Discs/CD2/.ndignore", []byte("!cover.jpg\n"))
	r.add("folk/Discs/CD1/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Discs"}, "DISCNUMBER": {"1"}}))
	r.add("folk/Discs/CD2/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Discs"}, "DISCNUMBER": {"2"}}))
	cd2Cover := jpegOf(t, 30, 30)
	r.write("folk/Discs/CD1/cover.jpg", jpegOf(t, 20, 20))
	r.write("folk/Discs/CD2/cover.jpg", cd2Cover)
	r.walk()
	var discs albumJSON
	for _, al := range r.albums("").Albums {
		if al.Title == "Discs" {
			discs = al
		}
	}
	if discs.ID == 0 {
		t.Fatal("Discs album missing")
	}
	rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(discs.ID)+"/cover")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), cd2Cover) {
		t.Errorf("Discs cover: %d len=%d", rec.Code, rec.Body.Len())
	}
}

func TestNdignoreEdgeCases(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.flac"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("symlinks and case", func(t *testing.T) {
		var log warnRecorder
		realRoot := t.TempDir()
		mustWriteFile(t, filepath.Join(realRoot, "album", "01.flac"), src)
		linkRoot := filepath.Join(t.TempDir(), "music-link")
		mustSymlink(t, realRoot, linkRoot)
		if entries, images, notes, err := scan(linkRoot, &log); err != nil || len(entries) != 0 || len(images) != 0 || len(notes) != 0 {
			t.Fatalf("scan symlink root: %d/%d/%d %v", len(entries), len(images), len(notes), err)
		}

		// Dangling symlink at root errors and preserves index.
		r := newRig(t)
		r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		if st := r.walk(); st.Albums != 1 || st.Tracks != 1 {
			t.Fatalf("populated walk %+v", st)
		}
		danglingRoot := filepath.Join(t.TempDir(), "dangling-music")
		mustSymlink(t, filepath.Join(t.TempDir(), "gone"), danglingRoot)
		r.m.ix.root = danglingRoot
		if err := r.m.ix.walk(bg); err == nil {
			t.Fatal("walk on dangling symlink root succeeded")
		}
		if st := r.m.ix.status(); st.Albums != 1 || st.Tracks != 1 || st.Error == "" || r.albums("").Total != 1 {
			t.Errorf("after dangling root walk: %+v", st)
		}

		// Symlinked dirs/files/covers/shelf.txt inside root are skipped.
		root, outside := t.TempDir(), t.TempDir()
		mustWriteFile(t, filepath.Join(outside, "ext.flac"), src)
		mustWriteFile(t, filepath.Join(outside, "cover.jpg"), jpegOf(t, 10, 10))
		mustWriteFile(t, filepath.Join(outside, "shelf.txt"), []byte(blockText))
		albumDir := filepath.Join(root, "album")
		mustWriteFile(t, filepath.Join(albumDir, "01.flac"), src)
		mustSymlink(t, outside, filepath.Join(root, "linked-dir"))
		mustSymlink(t, filepath.Join(outside, "ext.flac"), filepath.Join(albumDir, "02.flac"))
		mustSymlink(t, filepath.Join(outside, "cover.jpg"), filepath.Join(albumDir, "cover.jpg"))
		mustSymlink(t, filepath.Join(outside, "shelf.txt"), filepath.Join(albumDir, "shelf.txt"))
		entries, images, notes, err := scan(root, &log)
		if err != nil || len(entries) != 1 || entries[0].rel != "album/01.flac" || len(images) != 0 || len(notes) != 0 {
			t.Errorf("scan with symlinks: %+v %v %v %v", entries, images, notes, err)
		}

		// Case-insensitive volume consistency for uppercase .NDIGNORE.
		caseRoot := t.TempDir()
		skipDir := filepath.Join(caseRoot, "skip")
		mustWriteFile(t, filepath.Join(skipDir, ".NDIGNORE"), nil)
		mustWriteFile(t, filepath.Join(skipDir, "01.flac"), src)
		_, statErr := os.Stat(filepath.Join(skipDir, ".ndignore"))
		caseInsensitive := statErr == nil
		entries, _, _, err = scan(caseRoot, &log)
		if err != nil {
			t.Fatalf("scan caseRoot: %v", err)
		}
		_, dirSkipped := ignoreForDir(caseRoot, "skip")
		if (len(entries) == 0) != caseInsensitive || dirSkipped != caseInsensitive {
			t.Errorf("caseInsensitive=%v: scanSkipped=%v dirSkipped=%v", caseInsensitive, len(entries) == 0, dirSkipped)
		}
	})

	t.Run("long lines", func(t *testing.T) {
		longLine := "#" + strings.Repeat("a", 70*1024) + "\n"
		root1 := t.TempDir()
		mustWriteFile(t, filepath.Join(root1, ".ndignore"), []byte(longLine+"*.flac\n"))
		mustWriteFile(t, filepath.Join(root1, "01.flac"), src)
		var log1 warnRecorder
		entries, _, _, err := scan(root1, &log1)
		if err != nil || len(entries) != 1 || entries[0].rel != "01.flac" || !slices.Contains(log1.messages, "library: skip an unreadable .ndignore") {
			t.Errorf("oversized comment: %+v %q %v", entries, log1.messages, err)
		}

		mp3Src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.mp3"))
		if err != nil {
			t.Fatal(err)
		}
		root2 := t.TempDir()
		mustWriteFile(t, filepath.Join(root2, ".ndignore"), []byte("*.mp3\n"+longLine+"*.flac\n"))
		mustWriteFile(t, filepath.Join(root2, "01.mp3"), mp3Src)
		mustWriteFile(t, filepath.Join(root2, "02.flac"), src)
		var log2 warnRecorder
		entries, _, _, err = scan(root2, &log2)
		if err != nil || len(entries) != 1 || entries[0].rel != "02.flac" {
			t.Errorf("rule before oversized line: %+v %v", entries, err)
		}
	})

	t.Run("errors and unreadable", func(t *testing.T) {
		var log warnRecorder
		if _, _, _, err := scan(filepath.Join(t.TempDir(), "missing"), &log); err == nil {
			t.Fatal("scan on missing root succeeded")
		}
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "album", ".ndignore"), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(root, "album", "01.flac"), src)
		entries, _, _, err := scan(root, &log)
		if err != nil || len(entries) != 1 || entries[0].rel != "album/01.flac" || !slices.Contains(log.messages, "library: skip an unreadable .ndignore") {
			t.Fatalf("dir .ndignore: %+v %q %v", entries, log.messages, err)
		}
		if os.Geteuid() == 0 {
			return
		}
		log.messages = nil
		permRoot := t.TempDir()
		mustWriteFile(t, filepath.Join(permRoot, "ok", "01.flac"), src)
		unreadableIgnore := filepath.Join(permRoot, "ok", ".ndignore")
		if err := os.WriteFile(unreadableIgnore, []byte("*.flac\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableIgnore, 0o644) })
		unreadableDir := filepath.Join(permRoot, "locked")
		mustWriteFile(t, filepath.Join(unreadableDir, "01.flac"), src)
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o755) })
		entries, _, _, err = scan(permRoot, &log)
		if err != nil || len(entries) != 1 || entries[0].rel != "ok/01.flac" ||
			!slices.Contains(log.messages, "library: skip an unreadable .ndignore") ||
			!slices.Contains(log.messages, "library: skip an unreadable folder") {
			t.Fatalf("unreadable: %+v %q %v", entries, log.messages, err)
		}
	})

	t.Run("ignoreForDir", func(t *testing.T) {
		root := t.TempDir()
		mustWriteFile(t, filepath.Join(root, ".ndignore"), []byte("*.jpg\n/skipped/\n!/skipped/cover.jpg\n/blocked\n!/blocked/cover.jpg\n"))
		mustWriteFile(t, filepath.Join(root, "a", "b", ".ndignore"), []byte("!cover.jpg\n"))
		mustWriteFile(t, filepath.Join(root, "empty", ".ndignore"), nil)

		if c, skip := ignoreForDir(root, "."); skip || !c.ignored("cover.jpg") || c.ignored("cover.png") {
			t.Errorf("root: skip=%v", skip)
		}
		if c, skip := ignoreForDir(root, "a/b"); skip || c.ignored("a/b/cover.jpg") || !c.ignored("a/b/back.jpg") {
			t.Errorf("a/b: skip=%v", skip)
		}
		if c, skip := ignoreForDir(root, "skipped"); skip || c.ignored("skipped/cover.jpg") || !c.ignored("skipped/other.jpg") {
			t.Errorf("skipped: skip=%v", skip)
		}
		for _, dir := range []string{"skipped/album", "blocked", "empty", "empty/sub", "..", "../outside", "/abs"} {
			if _, skip := ignoreForDir(root, dir); !skip {
				t.Errorf("%q: got skip=false, want true", dir)
			}
		}
	})
}
