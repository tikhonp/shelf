// Package fakesource is a source with canned catalog data and fake
// downloads that write small files for tests and dev mode.
package fakesource

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tikhonp/shelf/internal/source"
)

const (
	ID        = "fake"
	TrackSize = 1024
)

type Module struct{ src *Source }

func New() *Module                         { return &Module{src: NewSource(ID, "Fake")} }
func (*Module) Name() string               { return "fakesource" }
func (*Module) Migrations() fs.FS          { return nil }
func (m *Module) Sources() []source.Source { return []source.Source{m.src} }
func (m *Module) Source() *Source          { return m.src }

// Source is a fake source. Its links are https://<id>.test/<kind>/<item id>.
type Source struct {
	id, name   string
	Off        bool
	Hook       func(ctx context.Context, ref source.Ref, position int) error
	AfterStart func(ctx context.Context, ref source.Ref, position int) error
	Fail       error
	items      atomic.Int32
}

func NewSource(id, name string) *Source { return &Source{id: id, name: name} }
func (s *Source) ID() string            { return s.id }
func (s *Source) Name() string          { return s.name }
func (s *Source) Enabled() bool         { return !s.Off }
func (s *Source) Health(context.Context) source.Health {
	return source.Health{OK: true, Message: "Canned data"}
}
func (s *Source) ItemCalls() int { return int(s.items.Load()) }
func (s *Source) Link(kind source.Kind, id string) string {
	return "https://" + s.id + ".test/" + string(kind) + "/" + url.PathEscape(id)
}

func (s *Source) splitLink(raw string) (kind, id string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host != s.id+".test" {
		return "", "", false
	}
	kind, id, ok = strings.Cut(strings.Trim(u.Path, "/"), "/")
	return kind, id, ok && id != ""
}

func (s *Source) RefuseLink(raw string) bool {
	kind, _, ok := s.splitLink(raw)
	return ok && (kind == "video" || kind == "station")
}

func (s *Source) ParseLink(raw string) (source.Ref, bool) {
	kind, id, ok := s.splitLink(raw)
	if !ok || strings.Contains(id, "/") || !source.Kind(kind).Valid() {
		return source.Ref{}, false
	}
	return source.Ref{Source: s.id, Kind: source.Kind(kind), ID: id}, true
}

type album struct {
	id, title, artist, label string
	year                     int
}

var (
	albums = []album{
		{"album-1", "Low Tide Hymns", "Northern Static", "Example Label", 2019},
		{"album-2", "Glass Weather", "Northern Static", "Example Label", 2021},
		{"album-3", "Paper Lanterns", "Harbor Lights", "Quiet Records", 2016},
		{"album-4-slow", "Slow Current", "Harbor Lights", "Quiet Records", 2018},
		{"album-5-big", "Long Distance", "Field Recordings", "Quiet Records", 2020},
		{"album-6-fail", "Broken Signal", "Field Recordings", "Example Label", 2022},
	}
	artists = []struct{ id, name string }{
		{"artist-1", "Northern Static"},
		{"artist-2", "Harbor Lights"},
		{"artist-3-empty", "Nobody Yet"},
	}
	trackTitles = []string{"Shoreline", "Undertow", "Breakwater", "Salt", "Low Sun", "Driftwood"}
	hiRes       = source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 96000, HiRes: true, Badge: "Hi-Res 24/96"}
)

func (s *Source) cover(id string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s.id + id))
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><title>%s</title><rect width="1" height="1" fill="hsl(%d 45%% 45%%)"/></svg>`, id, h.Sum32()%360)
	return "data:image/svg+xml," + url.PathEscape(svg)
}

func cannedAlbum(id string) album {
	for _, a := range albums {
		if a.id == id {
			return a
		}
	}
	return album{id: id, title: "Album " + id, artist: "Various Artists", label: "Example Label", year: 2024}
}

func (s *Source) albumItem(id string) source.Item {
	a := cannedAlbum(id)
	n := 3
	if strings.HasSuffix(id, "-big") {
		n = 40
	}
	it := source.Item{
		Ref: source.Ref{Source: s.id, Kind: source.KindAlbum, ID: id}, Title: a.title, Artist: a.artist,
		Year: a.year, ReleaseDate: fmt.Sprintf("%d-03-01", a.year), Label: a.label, UPC: "0000000" + fmt.Sprintf("%06d", len(id)),
		Genre: "Ambient", TrackCount: n, Duration: n * 180, CoverURL: s.cover(id), URL: s.Link(source.KindAlbum, id), Quality: hiRes,
	}
	for i := 1; i <= n; i++ {
		it.Tracks = append(it.Tracks, source.Track{
			ID: fmt.Sprintf("%s-t%d", id, i), Position: i, Disc: 1, Title: trackTitles[(i-1)%len(trackTitles)],
			Artist: a.artist, ISRC: fmt.Sprintf("XX00000%05d", i), Duration: 180, Quality: hiRes,
		})
	}
	return it
}

func (s *Source) trackItem(id string) source.Item {
	return source.Item{
		Ref: source.Ref{Source: s.id, Kind: source.KindTrack, ID: id}, Title: "Single " + id, Artist: "Northern Static",
		Album: "Singles", Year: 2023, ISRC: "XX0000099999", Duration: 200, CoverURL: s.cover(id),
		URL: s.Link(source.KindTrack, id), Quality: hiRes, TrackCount: 1,
	}
}

func (s *Source) playlistItem(id string) source.Item {
	it := source.Item{
		Ref: source.Ref{Source: s.id, Kind: source.KindPlaylist, ID: id}, Title: "Playlist " + id, Artist: "Shelf",
		CoverURL: s.cover(id), URL: s.Link(source.KindPlaylist, id), Quality: hiRes,
	}
	for i, a := range albums[:3] {
		it.Tracks = append(it.Tracks, source.Track{
			ID: a.id + "-t1", Position: i + 1, Disc: 1, Title: trackTitles[i], Artist: a.artist, Duration: 180, Quality: hiRes,
		})
	}
	it.TrackCount = len(it.Tracks)
	return it
}

func (s *Source) collection(kind source.Kind, id string) source.Item {
	name := "Collection " + id
	for _, a := range artists {
		if a.id == id {
			name = a.name
		}
	}
	it := source.Item{Ref: source.Ref{Source: s.id, Kind: kind, ID: id}, Title: name, URL: s.Link(kind, id)}
	if kind == source.KindArtist {
		it.Artist = name
	}
	sec := source.Section{ID: "albums", Title: "Albums", Items: []source.Item{}}
	if !strings.HasSuffix(id, "-empty") {
		var ids []string
		for _, a := range albums {
			if a.artist == name {
				ids = append(ids, a.id)
			}
		}
		if len(ids) == 0 {
			ids = []string{id + "-a1", id + "-a2"}
		}
		for _, aid := range ids {
			a := s.albumItem(aid)
			a.Tracks = nil
			sec.Items = append(sec.Items, a)
		}
	}
	it.Sections = []source.Section{sec}
	it.TrackCount = len(sec.Items)
	return it
}

func (s *Source) Item(_ context.Context, ref source.Ref) (source.Item, error) {
	s.items.Add(1)
	if s.Fail != nil {
		return source.Item{}, s.Fail
	}
	return s.item(ref)
}

func (s *Source) item(ref source.Ref) (source.Item, error) {
	if strings.HasPrefix(ref.ID, "missing") {
		return source.Item{}, source.ErrNotFound
	}
	switch ref.Kind {
	case source.KindAlbum:
		return s.albumItem(ref.ID), nil
	case source.KindTrack:
		return s.trackItem(ref.ID), nil
	case source.KindPlaylist:
		return s.playlistItem(ref.ID), nil
	case source.KindArtist, source.KindLabel:
		return s.collection(ref.Kind, ref.ID), nil
	}
	return source.Item{}, source.ErrNotFound
}

func (s *Source) SearchKinds() []source.Kind {
	return []source.Kind{source.KindAlbum, source.KindTrack, source.KindArtist, source.KindPlaylist}
}

func (s *Source) Search(_ context.Context, q source.Query) (source.Page, error) {
	if s.Fail != nil {
		return source.Page{}, s.Fail
	}
	var all []source.Item
	switch q.Kind {
	case source.KindAlbum:
		for _, a := range albums {
			it := s.albumItem(a.id)
			it.Tracks = nil
			all = append(all, it)
		}
	case source.KindTrack:
		for _, a := range albums {
			al := s.albumItem(a.id)
			for _, t := range al.Tracks[:min(2, len(al.Tracks))] {
				all = append(all, source.Item{
					Ref: source.Ref{Source: s.id, Kind: source.KindTrack, ID: t.ID}, Title: t.Title, Artist: t.Artist,
					Album: al.Title, Year: al.Year, ISRC: t.ISRC, Duration: t.Duration, CoverURL: al.CoverURL,
					URL: s.Link(source.KindTrack, t.ID), Quality: t.Quality, TrackCount: 1,
				})
			}
		}
	case source.KindArtist:
		for _, a := range artists {
			it := s.collection(source.KindArtist, a.id)
			it.Sections = nil
			all = append(all, it)
		}
	case source.KindPlaylist:
		it := s.playlistItem("playlist-1")
		it.Tracks = nil
		all = append(all, it)
	default:
		return source.Page{}, fmt.Errorf("fake: can't search for %q", q.Kind)
	}
	text := strings.ToLower(strings.TrimSpace(q.Text))
	var hits []source.Item
	for _, it := range all {
		if strings.Contains(strings.ToLower(it.Title), text) || strings.Contains(strings.ToLower(it.Artist), text) {
			hits = append(hits, it)
		}
	}
	page := source.Page{Items: []source.Item{}, Total: len(hits), Limit: q.Limit, Offset: q.Offset}
	if q.Offset < len(hits) {
		end := len(hits)
		if q.Limit > 0 {
			end = min(end, q.Offset+q.Limit)
		}
		page.Items = hits[q.Offset:end]
	}
	return page, nil
}

func (s *Source) Formats() []source.Format {
	return []source.Format{
		{ID: s.id + ":flac", Label: "FLAC", Description: s.name + " FLAC, 24-bit 96 kHz", Default: true},
		{ID: s.id + ":mp3", Label: "MP3", Description: s.name + " MP3"},
	}
}

func (s *Source) Download(ctx context.Context, req source.DownloadRequest, rep source.Reporter) (source.DownloadResult, error) {
	res := source.DownloadResult{Tool: "fakesource", TrackNoun: "track"}
	if _, ok := source.FindFormat(s.Formats(), req.Format); !ok {
		return res, fmt.Errorf("fake: unknown format %q", req.Format)
	}
	it, err := s.item(req.Ref)
	if err != nil {
		return res, err
	}
	var folder string
	tracks := it.Tracks
	switch req.Ref.Kind {
	case source.KindAlbum:
		folder = it.Artist + " - " + it.Title
	case source.KindPlaylist:
		folder = it.Title
	case source.KindTrack:
		folder = "Singles"
		tracks = []source.Track{{ID: it.Ref.ID, Position: 1, Disc: 1, Title: it.Title, Artist: it.Artist, ISRC: it.ISRC, Quality: it.Quality}}
	default:
		return res, fmt.Errorf("fake: can't download a %s", req.Ref.Kind)
	}
	rel := filepath.Join(s.id, folder)
	if err := os.MkdirAll(filepath.Join(req.MusicDir, rel), 0o755); err != nil {
		return res, err
	}
	res.Folders = []string{rel}
	ext, q := ".flac", source.Quality{Codec: "flac", BitDepth: 24, SampleRate: 96000}
	if strings.HasSuffix(req.Format, ":mp3") {
		ext, q = ".mp3", source.Quality{Codec: "mp3"}
	}
	rep.Plan(tracks)
	rep.Working(rel)
	rep.Log().Info("Downloading %d tracks of %s into %s", len(tracks), it.Title, rel)
	for i, t := range tracks {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if s.Hook != nil {
			if err := s.Hook(ctx, req.Ref, t.Position); err != nil {
				if ctx.Err() != nil {
					for _, left := range tracks[i:] {
						rep.Done(left.Position, source.TrackResult{Err: err})
					}
				}
				return res, err
			}
		}
		rep.Start(t.Position)
		if s.AfterStart != nil {
			if err := s.AfterStart(ctx, req.Ref, t.Position); err != nil {
				return res, err
			}
		}
		if strings.HasSuffix(req.Ref.ID, "-slow") {
			select {
			case <-ctx.Done():
				return res, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		if strings.HasSuffix(req.Ref.ID, "-fail") && t.Position == 2 {
			rep.Log().Error("Track %d failed: the fake source fails it on purpose", t.Position)
			rep.Done(t.Position, source.TrackResult{Err: errors.New("fake failure")})
			continue
		}
		p := filepath.Join(rel, fmt.Sprintf("%02d - %s%s", t.Position, t.Title, ext))
		skipped, err := writeTrack(filepath.Join(req.MusicDir, p), t.ID)
		if err != nil {
			rep.Done(t.Position, source.TrackResult{Err: err})
			continue
		}
		rep.Progress(t.Position, TrackSize)
		rep.Done(t.Position, source.TrackResult{Path: p, Quality: q, Size: TrackSize, Skipped: skipped})
		res.Files = append(res.Files, p)
	}
	return res, nil
}

func writeTrack(path, id string) (bool, error) {
	if fi, err := os.Stat(path); err == nil && fi.Size() == TrackSize {
		return true, nil
	}
	data := []byte(strings.Repeat(fmt.Sprintf("fake audio %s\n", id), TrackSize)[:TrackSize])
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return false, nil
}
