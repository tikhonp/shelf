package library

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/lrclib"
	"github.com/tikhonp/shelf/internal/modules/library/musicbrainz"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	suggestTimeout = 40 * time.Second
	maxPerField    = 3

	srcFileName = "File name"
	srcFolder   = "Folder"
	srcSiblings = "Other tracks"
	srcShelf    = "shelf.txt"
	srcSplit    = "Navidrome's split"
	srcMB       = "MusicBrainz"
	srcCAA      = "Cover Art Archive"
	srcLRCLIB   = "LRCLIB"

	pNameTrack     = 0.6
	pNameDisc      = 0.5
	pNameTitle     = 0.45
	pNameArtist    = 0.35
	pFolder        = 0.5
	pFolderArt     = 0.4
	pSibling       = 0.4
	pShelf         = 0.85
	pSplit         = 0.5
	pCatalogRef    = 0.85
	pCatalogSearch = 0.35
	minMatch       = 0.7
	catalogResults = 5
	pSynced        = 0.7
	pPlain         = 0.65

	lookupKeep    = 30 * 24 * time.Hour
	missKeep      = 24 * time.Hour
	remoteKeep    = 30 * 24 * time.Hour
	remoteLimit   = uploadLimit
	remoteTimeout = 30 * time.Second

	FingerprintJob   = "library.fingerprint"
	SuggestionsTopic = "suggestions"
	printTracks      = 4
	printScore       = 0.7
)

var (
	releaseFields = []string{
		"musicbrainz_albumid", "musicbrainz_releasegroupid", "musicbrainz_albumartistid",
		"musicbrainz_trackid", "musicbrainz_recordingid", "musicbrainz_artistid",
		"barcode", "catalognumber", "recordlabel", "releasecountry", "releasestatus", "releasetype",
		"releasedate", "asin", "script", "disctotal", "tracktotal",
	}
	siblingFields = append([]string{"album", "genre"}, shared...)
	trackName     = regexp.MustCompile(`^(?:(\d)[-.](\d{1,3})|(\d{1,2}))(?:\s*[-.]\s*|\s+)(.+)$`)
	folderMark    = regexp.MustCompile(`^\[(?:IN PROGRESS|INCOMPLETE)\]\s*`)
	folderTail    = regexp.MustCompile(`\s*(?:\[[^\]]*\]|\{[^}]*\})$`)
	folderYear    = regexp.MustCompile(`\s*\((\d{4})\)$`)
	folderYear2   = regexp.MustCompile(`^[\[(]?\d{4}[\])]?\s*[-.]?\s*`)
	columns       = regexp.MustCompile(`\s{2,}`)
)

func isReleaseField(f string) bool { return slices.Contains(releaseFields, f) }

type Suggestion struct {
	Field      string             `json:"field"`
	Values     []string           `json:"values,omitempty"`
	Tracks     map[int64][]string `json:"tracks,omitempty"`
	Source     string             `json:"source"`
	Sources    []string           `json:"sources"`
	Confidence int                `json:"confidence"`
	Anchor     string             `json:"anchor,omitempty"`
	Rival      bool               `json:"rival,omitempty"`
	p          float64
}

type trackSuggestions struct {
	ID          int64        `json:"id"`
	Suggestions []Suggestion `json:"suggestions"`
}

type coverSuggestion struct {
	Image      string `json:"image"`
	Source     string `json:"source"`
	Confidence int    `json:"confidence"`
	Anchor     string `json:"anchor,omitempty"`
}

type note struct {
	Track   int64  `json:"track,omitempty"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

type unavailable struct {
	Source  string `json:"source"`
	Message string `json:"message"`
}

type suggestionsJSON struct {
	Anchor         *anchorJSON        `json:"anchor"`
	Album          []Suggestion       `json:"album"`
	Tracks         []trackSuggestions `json:"tracks"`
	Covers         []coverSuggestion  `json:"covers"`
	Notes          []note             `json:"notes"`
	Unavailable    []unavailable      `json:"unavailable"`
	Fingerprinting bool               `json:"fingerprinting"`
}

type trackSuggestionsJSON struct {
	Suggestions []Suggestion  `json:"suggestions"`
	Unavailable []unavailable `json:"unavailable"`
}

type subject struct {
	row                          albumRow
	tracks                       []*subjectTrack
	compilation, live, classical bool
	fingerprinting, noPrints     bool
}

type subjectTrack struct {
	ID       int64
	Path     string
	Disc     int
	Track    int
	LengthMS int64
	View     tagio.View
}

func (t *subjectTrack) values(field string) []string { return t.View.Tags[field] }
func (t *subjectTrack) first(field string) string    { return t.View.First(field) }

func (s *subject) common(field string) string {
	count, best := map[string]int{}, ""
	for _, t := range s.tracks {
		v := t.first(field)
		count[v]++
		if v != "" && count[v] > count[best] {
			best = v
		}
	}
	return best
}

func (s *subject) albumArtist() string {
	if len(s.tracks) == 0 {
		return ""
	}
	return s.tracks[0].View.AlbumArtist()
}

func (s *subject) album() string { return s.common("album") }

func (m *Module) readSubject(ctx context.Context, id int64) (*subject, error) {
	row, err := m.store.album(ctx, id)
	if err != nil {
		return nil, err
	}
	files, err := m.store.albumFiles(ctx, id)
	if err != nil {
		return nil, err
	}
	rules := m.currentRules()
	reads := tagio.NewReadCache()
	absPaths := make([]string, len(files))
	for i, f := range files {
		absPaths[i] = m.abs(f.Path)
	}
	reads.Prefetch(absPaths)
	s := &subject{row: row}
	for i, f := range files {
		tf, err := reads.Read(absPaths[i])
		if err != nil {
			continue
		}
		v := rules.View(tf, f.Path)
		s.tracks = append(s.tracks, &subjectTrack{ID: f.ID, Path: f.Path, Disc: max(v.Disc(), 1), Track: v.Track(),
			LengthMS: tf.Audio.Length.Milliseconds(), View: v})
	}
	slices.SortFunc(s.tracks, func(a, b *subjectTrack) int {
		return cmp.Or(cmp.Compare(a.Disc, b.Disc), cmp.Compare(a.Track, b.Track), strings.Compare(a.Path, b.Path))
	})
	s.strategies()
	return s, nil
}

func (s *subject) strategies() {
	if len(s.tracks) == 0 {
		return
	}
	s.compilation = tagio.Fold(s.albumArtist()) == tagio.Fold(tagio.VariousArtists) || s.tracks[0].View.Compilation()
	words := tagio.Fold(s.album() + " " + path.Base(s.row.Folder))
	s.live = liveWord.MatchString(words) || slices.Contains(s.tracks[0].values("releasetype"), "live")
	genre := tagio.Fold(strings.Join(s.tracks[0].values("genre"), " ") + " " + strings.SplitN(s.row.Folder, "/", 2)[0])
	s.classical = strings.Contains(genre, "classical")
}

type collector struct {
	mu          sync.Mutex
	cands       []cand
	covers      []coverSuggestion
	unavailable []unavailable
	anchor      *anchor
}

type cand struct {
	track  int64
	field  string
	values []string
	tracks map[int64][]string
	source string
	p      float64
	anchor string
}

func (c *collector) add(cs ...cand) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range cs {
		if x.p <= 0 || (len(x.values) == 0 && len(x.tracks) == 0) {
			continue
		}
		if x.values != nil {
			if x.values = cleanValues(x.values); len(x.values) == 0 {
				continue
			}
		}
		c.cands = append(c.cands, x)
	}
}

func (c *collector) cover(cs coverSuggestion) {
	c.mu.Lock()
	c.covers = append(c.covers, cs)
	c.mu.Unlock()
}

func (c *collector) fail(source, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.ContainsFunc(c.unavailable, func(u unavailable) bool { return u.Source == source }) {
		c.unavailable = append(c.unavailable, unavailable{Source: source, Message: message})
	}
}

func cleanValues(vs []string) []string {
	var out []string
	for _, v := range vs {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func (m *Module) suggestions(c *echo.Context) error {
	id, err := idParam(c, "album")
	if err != nil {
		return err
	}
	staged := ""
	if a := c.QueryParam("anchor"); a != "" {
		var ok bool
		if staged, ok = musicbrainz.ParseRelease(a); !ok {
			return echo.NewHTTPError(http.StatusBadRequest, "anchor is not a MusicBrainz release ID or link")
		}
	}
	ctx := c.Request().Context()
	s, err := m.readSubject(ctx, id)
	if err != nil {
		return httpNotFound(err, "album")
	}
	out, err := m.suggest(ctx, s, staged)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}

func (m *Module) suggest(ctx context.Context, s *subject, staged string) (suggestionsJSON, error) {
	return m.suggestFrom(ctx, s, staged, true)
}

func (m *Module) suggestFrom(ctx context.Context, s *subject, staged string, external bool) (suggestionsJSON, error) {
	col := &collector{}
	local := m.localSuggestions(s, col)
	if external {
		ctx, cancel := context.WithTimeout(ctx, suggestTimeout)
		defer cancel()
		var wg sync.WaitGroup
		for _, fn := range []func(){
			func() { m.mbSuggestions(ctx, s, staged, col) },
			func() { m.catalogSuggestions(ctx, s, local.ref, col) },
		} {
			wg.Add(1)
			go func() { defer wg.Done(); fn() }()
		}
		wg.Wait()
	}

	out := suggestionsJSON{Album: []Suggestion{}, Tracks: []trackSuggestions{}, Covers: []coverSuggestion{},
		Notes: m.notes(s), Unavailable: []unavailable{}, Fingerprinting: s.fingerprinting}
	out.Unavailable = append(out.Unavailable, col.unavailable...)
	if col.anchor != nil {
		out.Anchor = col.anchor.json()
	}
	byTrack := map[int64][]Suggestion{}
	for _, sg := range merge(s, col.cands, col.anchor) {
		if sg.track == 0 {
			out.Album = append(out.Album, sg.Suggestion)
		} else {
			byTrack[sg.track] = append(byTrack[sg.track], sg.Suggestion)
		}
	}
	for _, t := range s.tracks {
		if sgs := byTrack[t.ID]; sgs != nil {
			out.Tracks = append(out.Tracks, trackSuggestions{ID: t.ID, Suggestions: sgs})
		}
	}
	covers := col.covers
	slices.SortStableFunc(covers, func(a, b coverSuggestion) int { return b.Confidence - a.Confidence })
	out.Covers = append(out.Covers, covers[:min(len(covers), maxPerField)]...)
	return out, nil
}

func (m *Module) offerCover(ctx context.Context, col *collector, full, preview, source string, p float64, anchor string) {
	if full == "" {
		return
	}
	id, err := m.store.offer(context.WithoutCancel(ctx), full, cmp.Or(preview, full))
	if err != nil {
		m.log.Warn("library: offer a cover", "error", err)
		return
	}
	col.cover(coverSuggestion{Image: id, Source: source, Confidence: percent(p), Anchor: anchor})
}

func (m *Module) notes(s *subject) []note {
	out := []note{}
	for _, t := range s.tracks {
		lrc := strings.TrimSuffix(t.Path, path.Ext(t.Path)) + ".lrc"
		if st, err := os.Stat(filepath.Join(m.root, filepath.FromSlash(lrc))); err == nil && st.Mode().IsRegular() {
			out = append(out, note{Track: t.ID, Field: "lyrics", Message: "Navidrome shows the .lrc file, not these lyrics."})
		}
	}
	return out
}

type merged struct {
	Suggestion
	track int64
}

func merge(s *subject, cands []cand, a *anchor) []merged {
	type group struct {
		cand
		best map[string]float64
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, c := range cands {
		k := candKey(c)
		g := byKey[k]
		if g == nil {
			g = &group{cand: c, best: map[string]float64{}}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.best[c.source] = math.Max(g.best[c.source], c.p)
		if c.anchor != "" {
			g.anchor = c.anchor
		}
	}
	type spot struct {
		track int64
		field string
	}
	var out []merged
	held := map[spot]bool{}
	for _, g := range groups {
		if holds(s, g.cand) {
			if g.tracks == nil {
				held[spot{g.track, g.field}] = true
			}
			continue
		}
		miss := 1.0
		var sources []string
		for src, p := range g.best {
			miss *= 1 - p
			sources = append(sources, src)
		}
		slices.SortFunc(sources, func(x, y string) int {
			return cmp.Or(cmp.Compare(g.best[y], g.best[x]), strings.Compare(x, y))
		})
		p := 1 - miss
		out = append(out, merged{track: g.track, Suggestion: Suggestion{Field: g.field, Values: g.values, Tracks: g.tracks,
			Source: sources[0], Sources: sources, Confidence: percent(p), Anchor: g.anchor, p: p}})
	}
	for i := range out {
		sg := &out[i]
		sg.Rival = sg.Tracks == nil && held[spot{sg.track, sg.Field}] && !multiField(sg.Field)
	}
	matched := a != nil && a.Matched
	slices.SortStableFunc(out, func(x, y merged) int {
		return cmp.Or(cmp.Compare(x.track, y.track), cmp.Compare(fieldOrder(x.Field), fieldOrder(y.Field)), cmp.Compare(y.p, x.p))
	})
	var kept []merged
	counts := map[spot]int{}
	for _, sg := range out {
		sp := spot{sg.track, sg.Field}
		n := counts[sp]
		if isReleaseField(sg.Field) && (matched && sg.Anchor != a.ID || n > 0) {
			continue
		}
		if n < maxPerField {
			kept = append(kept, sg)
			counts[sp] = n + 1
		}
	}
	return kept
}

func candKey(c cand) string {
	var b strings.Builder
	b.WriteString(c.field)
	b.WriteByte(0)
	b.WriteString(strconv.FormatInt(c.track, 10))
	for _, v := range c.values {
		b.WriteByte(0)
		b.WriteString(v)
	}
	if c.tracks != nil {
		ids := make([]int64, 0, len(c.tracks))
		for id := range c.tracks {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			b.WriteByte(1)
			b.WriteString(strconv.FormatInt(id, 10))
			for _, v := range c.tracks[id] {
				b.WriteByte(0)
				b.WriteString(v)
			}
		}
	}
	return b.String()
}

func holds(s *subject, c cand) bool {
	for _, t := range s.tracks {
		switch {
		case c.tracks != nil:
			if vs, ok := c.tracks[t.ID]; ok && !slices.Equal(t.values(c.field), vs) {
				return false
			}
		case c.track == 0 || c.track == t.ID:
			if !slices.Equal(t.values(c.field), c.values) {
				return false
			}
		}
	}
	return true
}

func multiField(name string) bool {
	f, ok := tagio.FieldByName(name)
	return ok && f.Multi()
}

func fieldOrder(name string) int {
	if i, ok := fieldIndex()[name]; ok {
		return i
	}
	return math.MaxInt
}

var fieldIndex = sync.OnceValue(func() map[string]int {
	out := map[string]int{}
	for i, f := range tagio.Fields() {
		out[f.Name] = i
	}
	return out
})

func percent(p float64) int { return int(math.Min(99, math.Max(1, math.Round(p*100)))) }

type localResult struct{ ref *provenance }

func (m *Module) localSuggestions(s *subject, col *collector) localResult {
	for _, t := range s.tracks {
		col.add(nameSuggestions(t)...)
		col.add(splitSuggestions(t)...)
	}
	col.add(folderSuggestions(s)...)
	col.add(siblingSuggestions(s)...)
	var out localResult
	if b, err := os.ReadFile(m.abs(path.Join(s.row.Folder, "shelf.txt"))); err == nil {
		if p := pickProvenance(parseProvenance(b)); p != nil {
			out.ref = p
			col.add(p.suggestions(s)...)
		}
	}
	return out
}

func nameSuggestions(t *subjectTrack) []cand {
	base := strings.TrimSuffix(path.Base(t.Path), path.Ext(t.Path))
	m := trackName.FindStringSubmatch(base)
	var out []cand
	add := func(field, v string, p float64) {
		if v != "" && len(t.values(field)) == 0 {
			out = append(out, cand{track: t.ID, field: field, values: []string{v}, source: srcFileName, p: p})
		}
	}
	if d := discFolder.FindString(path.Base(path.Dir(t.Path))); d != "" {
		add("disc", strconv.Itoa(trailingNumber(d)), pNameDisc)
	}
	if m == nil {
		add("title", base, pNameTitle-0.1)
		return out
	}
	if m[1] != "" {
		add("disc", strconv.Itoa(atoi(m[1])), pNameDisc)
		add("track", strconv.Itoa(atoi(m[2])), pNameTrack)
	} else {
		add("track", strconv.Itoa(atoi(m[3])), pNameTrack)
	}
	title := m[4]
	if left, right, ok := strings.Cut(title, " - "); ok {
		switch artist := t.View.Artist(); {
		case len(t.values("artist")) == 0 && len(t.values("artists")) == 0:
			add("artist", left, pNameArtist)
			title = right
		case foldEq(left, artist):
			title = right
		}
	}
	add("title", title, pNameTitle)
	return out
}

func splitSuggestions(t *subjectTrack) []cand {
	if len(t.values("artist")) == 0 || len(t.values("artists")) > 0 {
		return nil
	}
	if a := t.View.Artists(); len(a) >= 2 {
		return []cand{{track: t.ID, field: "artists", values: a, source: srcSplit, p: pSplit}}
	}
	return nil
}

func trailingNumber(s string) int {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	return atoi(s[i:])
}

func atoi(s string) int       { n, _ := strconv.Atoi(s); return n }
func foldEq(a, b string) bool { return foldText(a) == foldText(b) }

func folderSuggestions(s *subject) []cand {
	name := folderMark.ReplaceAllString(path.Base(s.row.Folder), "")
	for {
		trimmed := folderTail.ReplaceAllString(name, "")
		if trimmed == name {
			break
		}
		name = trimmed
	}
	name = strings.TrimSpace(folderYear2.ReplaceAllString(folderYear.ReplaceAllString(name, ""), ""))
	artist, album, ok := strings.Cut(name, " - ")
	if !ok {
		album, artist = name, ""
		if parent := path.Dir(s.row.Folder); strings.Contains(parent, "/") {
			artist = path.Base(parent)
		}
	}
	missing := func(fields ...string) bool {
		return !slices.ContainsFunc(s.tracks, func(t *subjectTrack) bool {
			return slices.ContainsFunc(fields, func(f string) bool { return len(t.values(f)) > 0 })
		})
	}
	var out []cand
	if album = strings.TrimSpace(album); album != "" && missing("album") {
		out = append(out, cand{field: "album", values: []string{album}, source: srcFolder, p: pFolder})
	}
	if artist = strings.TrimSpace(artist); artist != "" && missing("albumartist", "albumartists") {
		out = append(out, cand{field: "albumartist", values: []string{artist}, source: srcFolder, p: pFolderArt})
	}
	return out
}

func siblingSuggestions(s *subject) []cand {
	n := len(s.tracks)
	if n < 2 {
		return nil
	}
	var out []cand
	for _, f := range siblingFields {
		count, vals := map[string]int{}, map[string][]string{}
		for _, t := range s.tracks {
			k := strings.Join(t.values(f), "\x1f")
			count[k]++
			vals[k] = t.values(f)
		}
		if len(count) < 2 {
			continue
		}
		keys := make([]string, 0, len(count))
		for k := range count {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if k != "" {
				out = append(out, cand{field: f, values: vals[k], source: srcSiblings, p: pSibling + 0.5*float64(count[k])/float64(n)})
			}
		}
	}
	return out
}

type provenance struct {
	DownloadID                     int64
	Source, Kind, SourceID         string
	Title, Artist, Label, Released string
	UPC                            string
	Link, Delivered, Finished      string
	ISRCs                          map[string]string
}

func parseProvenance(b []byte) []provenance {
	var out []provenance
	var cur *provenance
	inTracks := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "Music Shelf download "):
			id, _ := strconv.ParseInt(strings.TrimPrefix(line, "Music Shelf download "), 10, 64)
			out = append(out, provenance{DownloadID: id, ISRCs: map[string]string{}})
			cur, inTracks = &out[len(out)-1], false
			continue
		case cur == nil || strings.TrimSpace(line) == "":
			inTracks = false
			continue
		}
		if inTracks && strings.HasPrefix(line, "  ") {
			if cols := columns.Split(strings.TrimSpace(line), -1); len(cols) >= 2 {
				for _, c := range cols[2:] {
					if isrc, ok := strings.CutPrefix(c, "ISRC "); ok {
						cur.ISRCs[cols[1]] = isrc
					}
				}
			}
			continue
		}
		key, val, ok := strings.Cut(line, ": ")
		if !ok {
			inTracks = line == "Tracks:"
			continue
		}
		switch key {
		case "Source":
			cur.Source = val
		case "Kind":
			cur.Kind = val
		case "Source ID":
			cur.SourceID = val
		case "Title":
			cur.Title = val
		case "Artist":
			cur.Artist = val
		case "Label":
			cur.Label = val
		case "Release date":
			cur.Released = val
		case "UPC":
			cur.UPC = val
		case "Source link":
			cur.Link = val
		case "Delivered":
			cur.Delivered = val
		case "Finished":
			cur.Finished = val
		}
	}
	return out
}

func pickProvenance(ps []provenance) *provenance {
	for i := len(ps) - 1; i >= 0; i-- {
		if ps[i].Kind == "album" {
			return &ps[i]
		}
	}
	if len(ps) > 0 {
		return &ps[len(ps)-1]
	}
	return nil
}

func (p *provenance) suggestions(s *subject) []cand {
	var out []cand
	if p.Kind == "album" {
		for _, kv := range [][2]string{
			{"album", p.Title}, {"albumartist", p.Artist}, {"recordlabel", p.Label},
			{"releasedate", p.Released}, {"barcode", p.UPC},
		} {
			if kv[1] != "" {
				out = append(out, cand{field: kv[0], values: []string{kv[1]}, source: srcShelf, p: pShelf})
			}
		}
	}
	for _, t := range s.tracks {
		for name, isrc := range p.ISRCs {
			if t.Path == name || strings.HasSuffix(t.Path, "/"+name) {
				out = append(out, cand{track: t.ID, field: "isrc", values: []string{isrc}, source: srcShelf, p: pShelf})
			}
		}
	}
	return out
}

func (m *Module) catalogSuggestions(ctx context.Context, s *subject, ref *provenance, col *collector) {
	if m.sources == nil || len(s.tracks) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, src := range m.sources.All() {
		res, ok := src.(source.Resolver)
		if !ok || !source.IsEnabled(src) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			it, p, err := m.catalogAlbum(ctx, src, res, s, ref)
			if err != nil {
				msg := src.Name() + " doesn't answer, so its suggestions are missing."
				var un *source.Unavailable
				if errors.As(err, &un) {
					msg = src.Name() + ": " + un.Reason
				} else {
					m.log.Warn("library: catalog", "source", src.ID(), "album", s.row.ID, "error", err)
				}
				col.fail(src.Name(), msg)
				return
			}
			if it == nil {
				return
			}
			pairs, fit, ok := matchItem(s, it)
			if !ok {
				return
			}
			p *= fit
			col.add(itemSuggestions(s, it, pairs, src.Name(), p)...)
			m.offerCover(ctx, col, it.CoverURL, "", src.Name(), p, "")
		}()
	}
	wg.Wait()
}

func (m *Module) catalogAlbum(ctx context.Context, src source.Source, res source.Resolver, s *subject, ref *provenance) (*source.Item, float64, error) {
	if ref != nil && ref.Kind == string(source.KindAlbum) && ref.Source == src.Name() && ref.SourceID != "" {
		it, err := res.Item(ctx, source.Ref{Source: src.ID(), Kind: source.KindAlbum, ID: ref.SourceID})
		if err == nil {
			return &it, pCatalogRef, nil
		}
		if !errors.Is(err, source.ErrNotFound) {
			return nil, 0, err
		}
	}
	se, ok := src.(source.Searcher)
	if !ok || !slices.Contains(se.SearchKinds(), source.KindAlbum) {
		return nil, 0, nil
	}
	album, artist := s.album(), s.albumArtist()
	if album == "" {
		return nil, 0, nil
	}
	q := album
	if artist != "" && !s.compilation {
		q = artist + " " + album
	}
	page, err := se.Search(ctx, source.Query{Kind: source.KindAlbum, Text: q, Limit: catalogResults})
	if err != nil {
		return nil, 0, err
	}
	best, bestScore := source.Item{}, 0.0
	for _, h := range page.Items {
		if h.TrackCount != 0 && h.TrackCount != len(s.tracks) {
			continue
		}
		score := similarity(h.Title, album)
		if h.Version != "" {
			score = math.Max(score, similarity(h.Title+" "+h.Version, album))
		}
		if !s.compilation {
			score = 0.6*score + 0.4*similarity(h.Artist, artist)
		}
		if score > bestScore {
			best, bestScore = h, score
		}
	}
	if bestScore < minMatch {
		return nil, 0, nil
	}
	it, err := res.Item(ctx, best.Ref)
	if errors.Is(err, source.ErrNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return &it, pCatalogSearch + 0.45*bestScore, nil
}

func matchItem(s *subject, it *source.Item) (map[int64]source.Track, float64, bool) {
	if len(it.Tracks) != len(s.tracks) {
		return nil, 0, false
	}
	tracks := slices.Clone(it.Tracks)
	slices.SortStableFunc(tracks, func(a, b source.Track) int {
		return cmp.Or(cmp.Compare(max(a.Disc, 1), max(b.Disc, 1)), cmp.Compare(a.Position, b.Position))
	})
	pairs := make(map[int64]source.Track, len(s.tracks))
	for i, t := range s.tracks {
		pairs[t.ID] = tracks[i]
	}
	fit, reason := lengthFit(s.tracks, func(t *subjectTrack) (float64, bool) {
		d := pairs[t.ID].Duration
		if d == 0 || t.LengthMS == 0 {
			return 0, false
		}
		return math.Max(0, math.Abs(float64(d)-float64(t.LengthMS)/1000)-1), true
	})
	return pairs, fit, reason == ""
}

func itemSuggestions(s *subject, it *source.Item, pairs map[int64]source.Track, name string, p float64) []cand {
	var out []cand
	for _, kv := range [][2]string{
		{"album", it.Title}, {"albumversion", it.Version}, {"albumartist", it.Artist},
		{"releasedate", it.ReleaseDate}, {"recordlabel", it.Label}, {"barcode", it.UPC}, {"genre", it.Genre},
	} {
		out = append(out, cand{field: kv[0], values: []string{kv[1]}, source: name, p: p})
	}
	for _, t := range s.tracks {
		ct := pairs[t.ID]
		title := ct.Title
		if ct.Version != "" && !strings.Contains(foldText(title), foldText(ct.Version)) {
			title += " (" + ct.Version + ")"
		}
		out = append(out,
			cand{track: t.ID, field: "title", values: []string{title}, source: name, p: p},
			cand{track: t.ID, field: "artist", values: []string{ct.Artist}, source: name, p: p},
			cand{track: t.ID, field: "isrc", values: []string{ct.ISRC}, source: name, p: p})
	}
	return out
}

type lookups struct {
	db  *db.DB
	now func() time.Time
}

func (l lookups) Get(ctx context.Context, key string) (int, []byte, bool) {
	var row struct {
		Status    int     `db:"status"`
		Body      string  `db:"body"`
		FetchedAt db.Time `db:"fetched_at"`
	}
	if err := l.db.R.GetContext(ctx, &row, `SELECT status, body, fetched_at FROM library_lookups WHERE url = ?`, key); err != nil {
		return 0, nil, false
	}
	keep := lookupKeep
	if row.Status == http.StatusNotFound {
		keep = missKeep
	}
	if l.now().Sub(row.FetchedAt.Time) > keep {
		return 0, nil, false
	}
	return row.Status, []byte(row.Body), true
}

func (l lookups) Put(ctx context.Context, key string, status int, body []byte) {
	ctx = context.WithoutCancel(ctx)
	_ = l.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO library_lookups (url, status, body, fetched_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (url) DO UPDATE SET status = excluded.status, body = excluded.body, fetched_at = excluded.fetched_at`,
			key, status, string(body), db.At(l.now()))
		return err
	})
}

func (s store) trimLookups(ctx context.Context, now time.Time) (int64, error) {
	var n int64
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := tx.ExecContext(ctx, `DELETE FROM library_lookups WHERE fetched_at < ?`, db.At(now.Add(-lookupKeep)))
		if err != nil {
			return err
		}
		n, _ = r.RowsAffected()
		_, err = tx.ExecContext(ctx, `DELETE FROM library_remote WHERE created_at < ?`, db.At(now.Add(-remoteKeep)))
		return err
	})
	return n, err
}

type remote struct {
	ID      string `db:"id"`
	URL     string `db:"url"`
	Preview string `db:"preview"`
}

func (s store) offer(ctx context.Context, full, preview string) (string, error) {
	h := sha256.Sum256([]byte(full))
	id := hex.EncodeToString(h[:16])
	err := s.execWrite(ctx, `INSERT INTO library_remote (id, url, preview, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET preview = excluded.preview, created_at = excluded.created_at`, id, full, preview, db.Now())
	return id, err
}

func (s store) remote(ctx context.Context, id string) (remote, error) {
	var r remote
	err := s.db.R.GetContext(ctx, &r, `SELECT id, url, preview FROM library_remote WHERE id = ?`, id)
	return r, mapNoRows(err)
}

func (m *Module) fetchImage(ctx context.Context, u string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", m.userAgent)
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("library: fetch an image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("library: the image answered %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, remoteLimit+1))
	if err != nil {
		return nil, fmt.Errorf("library: fetch an image: %w", err)
	}
	if len(b) > remoteLimit {
		return nil, fmt.Errorf("%w: the image is over 32 MiB", tagio.ErrRefused)
	}
	return b, nil
}

func (m *Module) fetchRemote(c *echo.Context, preview bool) ([]byte, imageInfo, error) {
	ctx := c.Request().Context()
	r, err := m.store.remote(ctx, c.Param("id"))
	if err != nil {
		return nil, imageInfo{}, httpNotFound(err, "image")
	}
	u := r.URL
	if preview {
		u = r.Preview
	}
	b, err := m.fetchImage(ctx, u)
	if !preview && errors.Is(err, tagio.ErrRefused) {
		return nil, imageInfo{}, echo.NewHTTPError(http.StatusUnprocessableEntity, "the image is over 32 MiB")
	}
	if err != nil {
		m.log.Warn("library: fetch a suggested cover", "error", err)
		return nil, imageInfo{}, echo.NewHTTPError(http.StatusBadGateway, "the image can't be fetched")
	}
	info, err := inspect(b)
	if err != nil {
		status := http.StatusUnprocessableEntity
		if preview {
			status = http.StatusBadGateway
		}
		return nil, imageInfo{}, echo.NewHTTPError(status, "the image is not a JPEG or PNG")
	}
	return b, info, nil
}

func (m *Module) remoteImage(c *echo.Context) error {
	b, info, err := m.fetchRemote(c, true)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "private, max-age=86400")
	return c.Blob(http.StatusOK, info.MIME, b)
}

func (m *Module) remoteCover(c *echo.Context) error {
	b, info, err := m.fetchRemote(c, false)
	if err != nil {
		return err
	}
	if _, err := m.covers.put(b); err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, info)
}

func (m *Module) trackSuggestions(c *echo.Context) error {
	id, err := idParam(c, "track")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	f, err := m.store.fileByID(ctx, id)
	if err != nil {
		return httpNotFound(err, "track")
	}
	tf, err := tagio.Read(m.abs(f.Path))
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "the track's file can't be read")
	}
	t := &subjectTrack{ID: f.ID, Path: f.Path, LengthMS: tf.Audio.Length.Milliseconds(), View: m.currentRules().View(tf, f.Path)}
	col := &collector{}
	m.lyricsOf(ctx, t, col)
	out := trackSuggestionsJSON{Suggestions: []Suggestion{}, Unavailable: append([]unavailable{}, col.unavailable...)}
	for _, sg := range merge(&subject{tracks: []*subjectTrack{t}}, col.cands, nil) {
		out.Suggestions = append(out.Suggestions, sg.Suggestion)
	}
	return c.JSON(http.StatusOK, out)
}

func (m *Module) lyricsOf(ctx context.Context, t *subjectTrack, col *collector) {
	title, artist := t.first("title"), t.View.Artist()
	if m.Lyrics == nil || title == "" || artist == "" || t.LengthMS == 0 {
		return
	}
	l, err := m.Lyrics.Get(ctx, artist, title, t.first("album"), int(math.Round(float64(t.LengthMS)/1000)))
	switch {
	case errors.Is(err, lrclib.ErrNotFound):
	case err != nil:
		m.log.Warn("library: LRCLIB", "track", t.ID, "error", err)
		col.fail(srcLRCLIB, "LRCLIB doesn't answer, so lyrics are missing.")
	case l.Instrumental:
	case l.Synced != "":
		col.add(cand{track: t.ID, field: "lyrics", values: []string{l.Synced}, source: srcLRCLIB, p: pSynced})
	case l.Plain != "":
		col.add(cand{track: t.ID, field: "lyrics", values: []string{l.Plain}, source: srcLRCLIB, p: pPlain})
	}
}

type printHit struct {
	ID    string  `json:"id"`
	Share float64 `json:"share"`
}

type printPayload struct {
	Album int64 `json:"album"`
}

func printKey(row albumRow) string { return "acoustid:" + row.Folder + ":" + row.NDID }

func (m *Module) printed(ctx context.Context, s *subject) []scored {
	if m.Prints == nil {
		return nil
	}
	status, body, ok := m.lookups.Get(ctx, printKey(s.row))
	if !ok {
		if s.noPrints {
			return nil
		}
		if _, err := m.jobs.EnqueueNow(ctx, jobs.Request{Type: FingerprintJob, Payload: printPayload{Album: s.row.ID},
			CoalescingKey: strconv.FormatInt(s.row.ID, 10), CreatedBy: "web"}); err != nil {
			m.log.Warn("library: ask for a fingerprint", "album", s.row.ID, "error", err)
			return nil
		}
		s.fingerprinting = true
		return nil
	}
	var hits []printHit
	if status != http.StatusOK || json.Unmarshal(body, &hits) != nil {
		return nil
	}
	out := make([]scored, len(hits))
	for i, h := range hits {
		out[i] = scored{id: h.ID, p: pPrint + 0.35*h.Share}
	}
	return out
}

func spread[T any](ts []T, n int) []T {
	if len(ts) <= n {
		return ts
	}
	out := make([]T, n)
	for i := range n {
		out[i] = ts[i*len(ts)/n]
	}
	return out
}

func (m *Module) fingerprint(ctx context.Context, r *jobs.Run) error {
	var p printPayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	if m.Prints == nil {
		return nil
	}
	s, err := m.readSubject(ctx, p.Album)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	picks := spread(s.tracks, printTracks)
	count := map[string]int{}
	for _, t := range picks {
		pr, err := m.Prints.Fingerprint(ctx, m.abs(t.Path))
		if err != nil {
			return err
		}
		matches, err := m.Prints.Lookup(ctx, pr)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, match := range matches {
			if match.Score < printScore {
				continue
			}
			for _, id := range match.Releases {
				if !seen[id] {
					seen[id] = true
					count[id]++
				}
			}
		}
	}
	hits := make([]printHit, 0, len(count))
	for id, n := range count {
		hits = append(hits, printHit{ID: id, Share: float64(n) / float64(len(picks))})
	}
	slices.SortFunc(hits, func(a, b printHit) int { return cmp.Or(cmp.Compare(b.Share, a.Share), strings.Compare(a.ID, b.ID)) })
	body, err := json.Marshal(hits)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if len(hits) == 0 {
		status = http.StatusNotFound
	}
	m.lookups.Put(ctx, printKey(s.row), status, body)
	r.Log().Info("AcoustID found %d releases for %s", len(hits), s.row.Folder)
	if m.hub != nil {
		m.hub.Publish(SuggestionsTopic, printPayload{Album: p.Album})
	}
	return nil
}
