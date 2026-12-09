package library

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/source"
)

// factsVersion bumps whenever facts or checks change, forcing a re-read.
const (
	factsVersion       = 4
	genresFactsVersion = 4
)

// facts is what the index keeps of one audio file to group and check without re-reading disk.
type facts struct {
	AlbumID      string            `json:"album_id"`
	Album        string            `json:"album"`
	AlbumKey     string            `json:"album_key"`
	AlbumArtist  string            `json:"album_artist"`
	Artist       string            `json:"artist"`
	Title        string            `json:"title"`
	Track        int               `json:"track"`
	Disc         int               `json:"disc"`
	Year         int               `json:"year"`
	OriginalYear int               `json:"original_year"`
	Compilation  bool              `json:"compilation"`
	MBAlbumID    string            `json:"mb_album_id"`
	HasPicture   bool              `json:"has_picture"`
	Codec        string            `json:"codec"`
	BitDepth     int               `json:"bit_depth"`
	SampleRate   int               `json:"sample_rate"`
	LengthMS     int64             `json:"length_ms"`
	Genres       []string          `json:"genres,omitempty"`
	Shared       map[string]string `json:"shared"`
	Issues       []Issue           `json:"issues"`
}

// Issue is one thing a check found.
type Issue struct {
	Kind   Kind     `json:"kind"`
	Fields []string `json:"fields,omitempty"`
}

// Kind names a check.
type Kind string

const (
	MissingTag     Kind = "missing_tag"
	SplitAlbum     Kind = "split_album"
	ValuesDiffer   Kind = "values_differ"
	TagsDisagree   Kind = "tags_disagree"
	ReissueYear    Kind = "reissue_year"
	NoReleaseDate  Kind = "no_releasedate"
	VariousArtists Kind = "various_artists"
	ArtistSplit    Kind = "artist_split"
	TwoReleases    Kind = "two_releases"
	NoCover        Kind = "no_cover"

	GuideAlbumArtists Kind = "guide_albumartists"
	GuideReplayGain   Kind = "guide_replaygain"
)

// Kinds lists every check in filter menu order.
var Kinds = []Kind{
	MissingTag, SplitAlbum, ValuesDiffer, TagsDisagree, ReissueYear, NoReleaseDate,
	VariousArtists, ArtistSplit, TwoReleases, NoCover, GuideAlbumArtists, GuideReplayGain,
}

func (k Kind) Guide() bool { return strings.HasPrefix(string(k), "guide_") }

var (
	required = []string{"title", "artist", "album", "track"}
	shared   = []string{
		"albumartist", "albumartists", "albumversion", "compilation", "releasedate", "originaldate",
		"disctotal", "recordlabel", "catalognumber", "barcode", "releasetype", "releasecountry",
		"releasestatus", "musicbrainz_albumartistid",
	}
	releaseIDs = []string{"musicbrainz_albumid", "musicbrainz_releasegroupid"}
	discFolder = regexp.MustCompile(`(?i)^(cd|disc|disk)\s*\d+$`)
)

func read(r *tagio.Rules, f tagio.File, rel string) facts {
	v := r.View(f, rel)
	date, original, _ := v.Dates()
	fc := facts{
		AlbumID: v.AlbumID(), Album: v.Album(), AlbumKey: tagio.Fold(v.First("album")),
		AlbumArtist: v.AlbumArtist(), Artist: v.Artist(), Title: v.Title(),
		Track: v.Track(), Disc: v.Disc(), Year: tagio.Year(date), OriginalYear: tagio.Year(original), Compilation: v.Compilation(),
		MBAlbumID: v.First("musicbrainz_albumid"), HasPicture: len(f.Pictures) > 0,
		Codec: cmp.Or(f.Audio.Codec, f.Format.Name), BitDepth: int(f.Audio.BitDepth),
		SampleRate: int(f.Audio.SampleRate), LengthMS: f.Audio.Length.Milliseconds(),
		Genres: slices.Clone(v.Tags["genre"]),
		Shared: map[string]string{},
	}
	for _, list := range [][]string{shared, releaseIDs} {
		for _, s := range list {
			if vs := v.Tags[s]; len(vs) > 0 {
				fc.Shared[s] = strings.Join(vs, "\x1f")
			}
		}
	}
	var missing []string
	for _, field := range required {
		if len(v.Tags[field]) == 0 {
			missing = append(missing, field)
		}
	}
	if missing != nil {
		fc.Issues = append(fc.Issues, Issue{Kind: MissingTag, Fields: missing})
	}
	if d := r.Disagreements(f); d != nil {
		fc.Issues = append(fc.Issues, Issue{Kind: TagsDisagree, Fields: d})
	}
	if !hasKey(f, "RELEASEDATE") {
		fc.Issues = append(fc.Issues, Issue{Kind: NoReleaseDate, Fields: []string{"releasedate"}})
	}
	var split []string
	if ids := v.Tags["musicbrainz_artistid"]; len(ids) > 0 && len(ids) != len(v.Artists()) {
		split = append(split, "artist")
	}
	if ids := v.Tags["musicbrainz_albumartistid"]; len(ids) > 0 && (len(v.Tags["albumartist"]) > 0 || len(v.Tags["albumartists"]) > 0) &&
		len(ids) != len(v.AlbumArtists()) {
		split = append(split, "albumartist")
	}
	if split != nil {
		fc.Issues = append(fc.Issues, Issue{Kind: ArtistSplit, Fields: split})
	}
	if len(v.Tags["albumartists"]) == 0 {
		fc.Issues = append(fc.Issues, Issue{Kind: GuideAlbumArtists, Fields: []string{"albumartists"}})
	}
	if len(v.Tags["replaygain_track_gain"]) == 0 && len(v.Tags["r128_track_gain"]) == 0 {
		fc.Issues = append(fc.Issues, Issue{Kind: GuideReplayGain, Fields: []string{"replaygain_track_gain"}})
	}
	return fc
}

func hasKey(f tagio.File, key string) bool {
	for k := range f.Tags {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func (fc facts) quality() source.Quality {
	return source.Quality{Codec: fc.Codec, BitDepth: fc.BitDepth, SampleRate: fc.SampleRate}
}

func releaseFolder(rel string) string {
	dir := path.Dir(rel)
	if discFolder.MatchString(path.Base(dir)) {
		return path.Dir(dir)
	}
	return dir
}

type file struct {
	ID        int64
	Path      string
	Size      int64
	ModNS     int64
	Revision  string
	Rules     string
	Version   int
	Error     string
	FirstSeen time.Time
	Facts     facts
}

type album struct {
	Folder   string
	AlbumID  string
	Files    []*file
	Title    string
	Artist   string
	Year     int
	Quality  string
	LengthMS int64
	Size     int64
	Added    time.Time
	HasMBID  bool
	Issues   []Issue
	Types    []string
	Genres   []string
	Source   AlbumSource
	CoverV   string
}

type albumKey struct{ folder, id string }

func group(files []*file, images map[string][]string, r *tagio.Rules) []*album {
	by := map[albumKey]*album{}
	var out []*album
	for _, f := range files {
		if f.Error != "" {
			continue
		}
		k := albumKey{releaseFolder(f.Path), f.Facts.AlbumID}
		a := by[k]
		if a == nil {
			a = &album{Folder: k.folder, AlbumID: k.id}
			by[k] = a
			out = append(out, a)
		}
		a.Files = append(a.Files, f)
	}
	for _, a := range out {
		a.summarize()
		a.check(images, r)
	}
	splits(out)
	for _, a := range out {
		sortIssues(a.Issues)
	}
	slices.SortFunc(out, func(a, b *album) int {
		return cmp.Or(strings.Compare(a.Folder, b.Folder), strings.Compare(a.AlbumID, b.AlbumID))
	})
	return out
}

func (a *album) summarize() {
	slices.SortFunc(a.Files, func(x, y *file) int {
		return cmp.Or(cmp.Compare(x.Facts.Disc, y.Facts.Disc), cmp.Compare(x.Facts.Track, y.Facts.Track), strings.Compare(x.Path, y.Path))
	})
	first := a.Files[0].Facts
	a.Title, a.Artist = first.Album, first.AlbumArtist
	qualities := map[string]int{}
	best := ""
	for _, f := range a.Files {
		fc := f.Facts
		a.Year = max(a.Year, fc.Year)
		a.LengthMS += fc.LengthMS
		a.Size += f.Size
		a.HasMBID = a.HasMBID || fc.MBAlbumID != ""
		if a.Added.IsZero() || f.FirstSeen.Before(a.Added) {
			a.Added = f.FirstSeen
		}
		for t := range strings.SplitSeq(fc.Shared["releasetype"], "\x1f") {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" && !slices.Contains(a.Types, t) {
				a.Types = append(a.Types, t)
			}
		}
		for _, g := range fc.Genres {
			if g = strings.TrimSpace(g); g != "" && !slices.Contains(a.Genres, g) {
				a.Genres = append(a.Genres, g)
			}
		}
		q := fc.quality().Short()
		qualities[q]++
		if best == "" || qualities[q] > qualities[best] {
			best = q
		}
	}
	a.Quality = best
	slices.Sort(a.Types)
	slices.Sort(a.Genres)
}

func (a *album) check(images map[string][]string, r *tagio.Rules) {
	fields, has := map[Kind][]string{}, map[Kind]bool{}
	add := func(k Kind, fs ...string) {
		has[k] = true
		for _, f := range fs {
			if !slices.Contains(fields[k], f) {
				fields[k] = append(fields[k], f)
			}
		}
	}
	for _, f := range a.Files {
		for _, is := range f.Facts.Issues {
			add(is.Kind, is.Fields...)
		}
	}
	for _, s := range shared {
		if differ(a.Files, s) {
			add(ValuesDiffer, s)
		}
	}
	for _, s := range releaseIDs {
		if differ(a.Files, s) {
			add(TwoReleases, s)
		}
	}
	if a.reissueYear() {
		add(ReissueYear, "originaldate", "recordingdate", "releasedate")
	}
	if strings.EqualFold(a.Artist, tagio.VariousArtists) &&
		slices.ContainsFunc(a.Files, func(f *file) bool { return !f.Facts.Compilation }) {
		add(VariousArtists, "compilation")
	}
	if !a.hasCover(images, r) {
		add(NoCover)
	}
	for _, k := range Kinds {
		if has[k] {
			a.Issues = append(a.Issues, Issue{Kind: k, Fields: fields[k]})
		}
	}
}

// reissueYear reports whether every track with an original date shows a later
// year. Checking at album level avoids flagging reissues whose main tracks keep
// the original year while later bonus or live tracks carry theirs.
func (a *album) reissueYear() bool {
	hasOrig := false
	for _, f := range a.Files {
		fc := f.Facts
		if fc.OriginalYear == 0 {
			continue
		}
		hasOrig = true
		if fc.Year <= fc.OriginalYear {
			return false
		}
	}
	return hasOrig
}

func differ(files []*file, field string) bool {
	v := files[0].Facts.Shared[field]
	return slices.ContainsFunc(files[1:], func(f *file) bool { return f.Facts.Shared[field] != v })
}

func (a *album) hasCover(images map[string][]string, r *tagio.Rules) bool {
	if r.EmbeddedCovers() && slices.ContainsFunc(a.Files, func(f *file) bool { return f.Facts.HasPicture }) {
		return true
	}
	for _, dir := range a.folders() {
		for _, name := range images[dir] {
			for _, p := range r.CoverNames() {
				if ok, _ := path.Match(p, name); ok {
					return true
				}
			}
		}
	}
	return false
}

func (a *album) folders() []string { return albumFolders(a.Folder, pathsOf(a.Files)) }

func albumFolders(release string, paths []string) []string {
	var discs []string
	for _, p := range paths {
		if d := path.Dir(p); d != release && !slices.Contains(discs, d) {
			discs = append(discs, d)
		}
	}
	slices.Sort(discs)
	return append([]string{release}, discs...)
}

func pathsOf(files []*file) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

func splits(albums []*album) {
	type nameKey struct{ folder, name string }
	by := map[nameKey][]*album{}
	for _, a := range albums {
		if n := a.Files[0].Facts.AlbumKey; n != "" {
			k := nameKey{a.Folder, n}
			by[k] = append(by[k], a)
		}
	}
	for _, group := range by {
		if len(group) < 2 {
			continue
		}
		ids := map[string]bool{}
		for _, a := range group {
			for _, f := range a.Files {
				if f.Facts.MBAlbumID != "" {
					ids[f.Facts.MBAlbumID] = true
				}
			}
		}
		for _, a := range group {
			a.addIssue(Issue{Kind: SplitAlbum})
			if len(ids) > 1 {
				a.addIssue(Issue{Kind: TwoReleases, Fields: []string{"musicbrainz_albumid"}})
			}
		}
	}
}

func (a *album) addIssue(is Issue) {
	for i := range a.Issues {
		if a.Issues[i].Kind == is.Kind {
			for _, f := range is.Fields {
				if !slices.Contains(a.Issues[i].Fields, f) {
					a.Issues[i].Fields = append(a.Issues[i].Fields, f)
				}
			}
			return
		}
	}
	a.Issues = append(a.Issues, is)
}

func sortIssues(is []Issue) {
	slices.SortStableFunc(is, func(x, y Issue) int {
		return cmp.Compare(slices.Index(Kinds, x.Kind), slices.Index(Kinds, y.Kind))
	})
}

func (a *album) lamp() bool {
	return slices.ContainsFunc(a.Issues, func(is Issue) bool { return !is.Kind.Guide() })
}
