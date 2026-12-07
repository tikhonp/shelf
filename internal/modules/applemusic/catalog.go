package applemusic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tikhonp/shelf/internal/source"
)

const (
	apiBase             = "https://amp-api.music.apple.com"
	webBase             = "https://music.apple.com"
	userAgent           = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
	callTimeout         = 15 * time.Second
	maxAnswer           = 32 << 20
	maxPage             = 32 << 20
	maxPages            = 100
	maxRetryAfter       = time.Minute
	tokenMargin         = 10 * time.Minute
	tokenNoExp          = time.Hour
	storefrontTTL       = 10 * time.Minute
	storefrontRetry     = time.Minute
	regionWait          = 3 * time.Second
	coverSize           = "600"
	searchMax           = 25
	artistFallbackLimit = 100

	typeSongs     = "songs"
	typeAlbums    = "albums"
	typeArtists   = "artists"
	typePlaylists = "playlists"
)

var (
	scriptPattern  = regexp.MustCompile(`/assets/index~[^/"'\s]+\.js`)
	tokenPattern   = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
	backoff429     = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	ErrRateLimited = fmt.Errorf("apple music: try again in a minute: %w", source.ErrRateLimited)
	searchTypes    = map[source.Kind]string{
		source.KindAlbum: typeAlbums, source.KindTrack: typeSongs,
		source.KindArtist: typeArtists, source.KindPlaylist: typePlaylists,
	}
	views = []struct{ view, id, title string }{
		{"full-albums", "albums", "Albums"},
		{"singles", "eps", "EPs and singles"},
		{"compilation-albums", "compilations", "Compilations"},
		{"appears-on-albums", "appears_on", "Appears on"},
	}
)

type tokens struct {
	fetch func(ctx context.Context) (string, error)
	now   func() time.Time
	mu    sync.Mutex
	tok   string
	exp   time.Time
}

func (t *tokens) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tok != "" && t.now().Before(t.exp.Add(-tokenMargin)) {
		return t.tok, nil
	}
	tok, err := t.fetch(ctx)
	if err != nil {
		return "", err
	}
	t.tok, t.exp = tok, expiry(tok)
	if t.exp.IsZero() {
		t.exp = t.now().Add(tokenNoExp + tokenMargin)
	}
	return tok, nil
}

func (t *tokens) drop(tok string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tok == tok {
		t.tok = ""
	}
}

func expiry(tok string) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &claims) != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

type Catalog struct {
	api, web   string
	http       *http.Client
	tokens     *tokens
	storefront func(ctx context.Context) string
	language   func() string
	sleep      func(ctx context.Context, d time.Duration) error
}

func newCatalog(hc *http.Client, storefront func(context.Context) string, language func() string) *Catalog {
	c := &Catalog{api: apiBase, web: webBase, http: hc, storefront: storefront, language: language, sleep: sleepCtx}
	c.tokens = &tokens{fetch: c.scrape, now: time.Now}
	return c
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Catalog) scrape(ctx context.Context) (string, error) {
	page, err := c.fetchText(ctx, c.web+"/")
	if err != nil {
		return "", fmt.Errorf("apple music: the web player: %w", err)
	}
	script := scriptPattern.FindString(page)
	if script == "" {
		return "", errors.New("apple music: no index script on the web player's page")
	}
	js, err := c.fetchText(ctx, c.web+script)
	if err != nil {
		return "", fmt.Errorf("apple music: the web player's script: %w", err)
	}
	tok := tokenPattern.FindString(js)
	if tok == "" {
		return "", errors.New("apple music: no token in the web player's script")
	}
	return tok, nil
}

func (c *Catalog) fetchText(ctx context.Context, u string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxPage))
	return string(b), err
}

func (c *Catalog) get(ctx context.Context, path string, q url.Values, out any) error {
	u, err := c.url(ctx, path, q)
	if err != nil {
		return err
	}
	refreshed, waits := false, 0
	for {
		tok, err := c.tokens.get(ctx)
		if err != nil {
			return err
		}
		status, ra, err := c.do(ctx, u.String(), tok, out)
		if err != nil {
			return err
		}
		switch {
		case status == http.StatusOK:
			return nil
		case status == http.StatusUnauthorized && !refreshed:
			c.tokens.drop(tok)
			refreshed = true
		case status == http.StatusTooManyRequests && waits < len(backoff429):
			d := backoff429[waits]
			if ra > 0 {
				d = min(ra, maxRetryAfter)
			}
			waits++
			if err := c.sleep(ctx, d); err != nil {
				return err
			}
		case status == http.StatusTooManyRequests:
			return ErrRateLimited
		case status == http.StatusNotFound:
			return source.ErrNotFound
		default:
			return &statusError{path: u.Path, status: status}
		}
	}
}

type statusError struct {
	path   string
	status int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("apple music: %s answered %d %s", e.path, e.status, http.StatusText(e.status))
}

func (c *Catalog) url(ctx context.Context, path string, q url.Values) (*url.URL, error) {
	if !strings.HasPrefix(path, "/v1/") {
		path = "/v1/catalog/" + url.PathEscape(c.storefront(ctx)) + "/" + path
	}
	u, err := url.Parse(c.api + path)
	if err != nil {
		return nil, err
	}
	v := u.Query()
	for k, vals := range q {
		v[k] = vals
	}
	if l := c.language(); l != "" && v.Get("l") == "" {
		v.Set("l", l)
	}
	u.RawQuery = v.Encode()
	return u, nil
}

func (c *Catalog) do(ctx context.Context, u, tok string, out any) (int, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Origin", c.web)
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, 0, fmt.Errorf("apple music: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return resp.StatusCode, retryAfter(resp.Header.Get("Retry-After")), nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(out); err != nil {
		return 0, 0, fmt.Errorf("apple music: the answer to %s: %w", req.URL.Path, err)
	}
	return resp.StatusCode, 0, nil
}

func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), time.Second)
	}
	return 0
}

type document struct {
	Data    []resource          `json:"data"`
	Next    string              `json:"next"`
	Results map[string]relation `json:"results"`
}

type resource struct {
	ID            string              `json:"id"`
	Type          string              `json:"type"`
	Attributes    attributes          `json:"attributes"`
	Relationships map[string]relation `json:"relationships"`
	Views         map[string]relation `json:"views"`
}

type relation struct {
	Next string     `json:"next"`
	Data []resource `json:"data"`
}

type attributes struct {
	Name             string      `json:"name"`
	ArtistName       string      `json:"artistName"`
	AlbumName        string      `json:"albumName"`
	CuratorName      string      `json:"curatorName"`
	URL              string      `json:"url"`
	ReleaseDate      string      `json:"releaseDate"`
	RecordLabel      string      `json:"recordLabel"`
	UPC              string      `json:"upc"`
	ISRC             string      `json:"isrc"`
	ContentRating    string      `json:"contentRating"`
	GenreNames       []string    `json:"genreNames"`
	TrackNumber      int         `json:"trackNumber"`
	DiscNumber       int         `json:"discNumber"`
	TrackCount       int         `json:"trackCount"`
	DurationInMillis int64       `json:"durationInMillis"`
	AudioTraits      []string    `json:"audioTraits"`
	Artwork          *artwork    `json:"artwork"`
	PlayParams       *playParams `json:"playParams"`
	IsSingle         bool        `json:"isSingle"`
	IsCompilation    bool        `json:"isCompilation"`
}

type playParams struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

type artwork struct {
	URL string `json:"url"`
}

func (a *artwork) cover() string {
	if a == nil || a.URL == "" {
		return ""
	}
	return strings.NewReplacer("{w}", coverSize, "{h}", coverSize, "{c}", "bb", "{f}", "jpg").Replace(a.URL)
}

func (c *Catalog) pages(ctx context.Context, first relation) ([]resource, error) {
	all, next := first.Data, first.Next
	for i := 0; next != "" && i < maxPages; i++ {
		var doc document
		if err := c.get(ctx, next, nil, &doc); err != nil {
			return nil, err
		}
		all = append(all, doc.Data...)
		next = doc.Next
	}
	return all, nil
}

type storefront struct {
	regions  func(ctx context.Context) ([]string, error)
	fallback func() string
	now      func() time.Time
	ttl      time.Duration

	mu           sync.Mutex
	value        string
	at, failedAt time.Time
}

func (s *storefront) get(ctx context.Context) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.value != "" && now.Sub(s.at) < s.ttl {
		return s.value
	}
	if s.failedAt.IsZero() || now.Sub(s.failedAt) >= storefrontRetry {
		ctx, cancel := context.WithTimeout(ctx, regionWait)
		regions, err := s.regions(ctx)
		cancel()
		if err == nil && len(regions) > 0 && regions[0] != "" {
			s.value, s.at, s.failedAt = strings.ToLower(regions[0]), now, time.Time{}
			return s.value
		}
		s.failedAt = now
	}
	if s.value != "" {
		return s.value
	}
	return strings.ToLower(s.fallback())
}

func (s *Source) SearchKinds() []source.Kind {
	return []source.Kind{source.KindAlbum, source.KindTrack, source.KindArtist, source.KindPlaylist}
}

func (s *Source) Search(ctx context.Context, q source.Query) (source.Page, error) {
	typ, ok := searchTypes[q.Kind]
	if !ok {
		return source.Page{}, fmt.Errorf("apple music: can't search for %q", q.Kind)
	}
	page := source.Page{Items: []source.Item{}, Limit: q.Limit, Offset: q.Offset, Total: q.Offset}
	text := strings.TrimSpace(q.Text)
	if text == "" {
		return page, nil
	}
	limit := q.Limit
	if limit <= 0 || limit > searchMax {
		limit = searchMax
	}
	var doc document
	if err := s.catalog.get(ctx, "search", url.Values{
		"term": {text}, "types": {typ}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(q.Offset)},
	}, &doc); err != nil {
		return source.Page{}, err
	}
	res := doc.Results[typ]
	for _, r := range res.Data {
		switch r.Type {
		case typeAlbums:
			page.Items = append(page.Items, s.albumItem(r))
		case typeSongs:
			page.Items = append(page.Items, s.songItem(r))
		case typeArtists:
			page.Items = append(page.Items, s.artistItem(r))
		case typePlaylists:
			page.Items = append(page.Items, s.playlistItem(r))
		}
	}
	page.Total = q.Offset + len(page.Items)
	if res.Next != "" {
		page.Total++
	}
	return page, nil
}

func qualityFromTraits(traits []string) source.Quality {
	if len(traits) == 0 {
		return source.Quality{}
	}
	q := source.Quality{Atmos: slices.Contains(traits, "atmos")}
	switch {
	case slices.Contains(traits, "hi-res-lossless"):
		q.Codec, q.HiRes, q.Badge = "alac", true, "Hi-Res Lossless"
	case slices.Contains(traits, "lossless"):
		q.Codec, q.Badge = "alac", "Lossless"
	default:
		q.Codec, q.Badge = "aac", "AAC"
	}
	return q
}

func year(date string) int {
	if len(date) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(date[:4])
	return y
}

func seconds(ms int64) int { return int((ms + 500) / 1000) }

func genre(names []string) string {
	for _, n := range names {
		if n != "Music" {
			return n
		}
	}
	return ""
}

func (s *Source) ref(kind source.Kind, id string) source.Ref {
	return source.Ref{Source: ID, Kind: kind, ID: id}
}

func (s *Source) albumItem(r resource) source.Item {
	a := r.Attributes
	return source.Item{
		Ref: s.ref(source.KindAlbum, r.ID), Title: a.Name, Artist: a.ArtistName,
		Year: year(a.ReleaseDate), ReleaseDate: a.ReleaseDate, Label: a.RecordLabel, UPC: a.UPC,
		Genre: genre(a.GenreNames), Explicit: a.ContentRating == "explicit", TrackCount: a.TrackCount,
		CoverURL: a.Artwork.cover(), URL: a.URL, Quality: qualityFromTraits(a.AudioTraits),
	}
}

func (s *Source) songItem(r resource) source.Item {
	a := r.Attributes
	return source.Item{
		Ref: s.ref(source.KindTrack, r.ID), Title: a.Name, Artist: a.ArtistName, Album: a.AlbumName,
		Year: year(a.ReleaseDate), ReleaseDate: a.ReleaseDate, ISRC: a.ISRC, Genre: genre(a.GenreNames),
		Explicit: a.ContentRating == "explicit", TrackCount: 1, Duration: seconds(a.DurationInMillis),
		CoverURL: a.Artwork.cover(), URL: a.URL, Quality: qualityFromTraits(a.AudioTraits),
	}
}

func (s *Source) artistItem(r resource) source.Item {
	a := r.Attributes
	return source.Item{
		Ref: s.ref(source.KindArtist, r.ID), Title: a.Name, Artist: a.Name,
		Genre: genre(a.GenreNames), CoverURL: a.Artwork.cover(), URL: a.URL,
	}
}

func (s *Source) playlistItem(r resource) source.Item {
	a := r.Attributes
	return source.Item{
		Ref: s.ref(source.KindPlaylist, r.ID), Title: a.Name, Artist: a.CuratorName,
		CoverURL: a.Artwork.cover(), URL: a.URL,
	}
}

func songTrack(r resource, position int) source.Track {
	a := r.Attributes
	return source.Track{
		ID: r.ID, Position: position, Disc: a.DiscNumber, Title: a.Name, Artist: a.ArtistName, ISRC: a.ISRC,
		Explicit: a.ContentRating == "explicit", Duration: seconds(a.DurationInMillis),
		Quality: qualityFromTraits(a.AudioTraits), Unavailable: a.PlayParams == nil,
	}
}

type release struct {
	item      source.Item
	positions map[int]int
}

func withTracks(it source.Item, items []resource) release {
	rel := release{item: it, positions: map[int]int{}}
	dur := 0
	for i, r := range items {
		if r.Type != typeSongs {
			continue
		}
		t := songTrack(r, len(rel.item.Tracks)+1)
		rel.item.Tracks = append(rel.item.Tracks, t)
		rel.positions[i+1] = t.Position
		dur += t.Duration
	}
	rel.item.Duration, rel.item.TrackCount = dur, len(rel.item.Tracks)
	return rel
}

func (s *Source) Item(ctx context.Context, ref source.Ref) (source.Item, error) {
	if ref.Kind == source.KindArtist {
		return s.artist(ctx, ref.ID)
	}
	rel, err := s.release(ctx, ref)
	return rel.item, err
}

func (s *Source) release(ctx context.Context, ref source.Ref) (release, error) {
	switch ref.Kind {
	case source.KindAlbum:
		return s.trackList(ctx, "albums/"+url.PathEscape(ref.ID), "tracks,artists", s.albumItem)
	case source.KindPlaylist:
		return s.trackList(ctx, "playlists/"+url.PathEscape(ref.ID), "tracks", s.playlistItem)
	case source.KindTrack:
		return s.song(ctx, ref.ID)
	}
	return release{}, source.ErrNotFound
}

func first(doc document) (resource, error) {
	if len(doc.Data) == 0 {
		return resource{}, source.ErrNotFound
	}
	return doc.Data[0], nil
}

func (s *Source) trackList(ctx context.Context, endpoint, include string, toItem func(resource) source.Item) (release, error) {
	var doc document
	if err := s.catalog.get(ctx, endpoint, url.Values{"include": {include}}, &doc); err != nil {
		return release{}, err
	}
	r, err := first(doc)
	if err != nil {
		return release{}, err
	}
	tracks, err := s.catalog.pages(ctx, r.Relationships["tracks"])
	if err != nil {
		return release{}, err
	}
	return withTracks(toItem(r), tracks), nil
}

func (s *Source) song(ctx context.Context, id string) (release, error) {
	var doc document
	if err := s.catalog.get(ctx, "songs/"+url.PathEscape(id), url.Values{"include": {"albums,artists"}}, &doc); err != nil {
		return release{}, err
	}
	r, err := first(doc)
	if err != nil {
		return release{}, err
	}
	it := s.songItem(r)
	if albums := r.Relationships["albums"].Data; len(albums) > 0 {
		it.Label = albums[0].Attributes.RecordLabel
	}
	it.Tracks = []source.Track{songTrack(r, 1)}
	return release{item: it}, nil
}

func (s *Source) artist(ctx context.Context, id string) (source.Item, error) {
	names := make([]string, len(views))
	for i, v := range views {
		names[i] = v.view
	}
	var doc document
	err := s.catalog.get(ctx, "artists/"+url.PathEscape(id), url.Values{"views": {strings.Join(names, ",")}}, &doc)
	var se *statusError
	if errors.As(err, &se) && (se.status == http.StatusBadRequest || se.status == http.StatusForbidden) {
		return s.artistFallback(ctx, id)
	}
	if err != nil {
		return source.Item{}, err
	}
	r, err := first(doc)
	if err != nil {
		return source.Item{}, err
	}
	if len(r.Views) == 0 {
		return s.artistFallback(ctx, id)
	}
	it := s.artistItem(r)
	for _, v := range views {
		data, err := s.catalog.pages(ctx, r.Views[v.view])
		if err != nil {
			return source.Item{}, err
		}
		sec := source.Section{ID: v.id, Title: v.title, Items: []source.Item{}}
		for _, a := range data {
			if a.Type == typeAlbums {
				sec.Items = append(sec.Items, s.albumItem(a))
			}
		}
		it.TrackCount += len(sec.Items)
		it.Sections = append(it.Sections, sec)
	}
	return it, nil
}

func (s *Source) artistFallback(ctx context.Context, id string) (source.Item, error) {
	var doc document
	if err := s.catalog.get(ctx, "artists/"+url.PathEscape(id), nil, &doc); err != nil {
		return source.Item{}, err
	}
	r, err := first(doc)
	if err != nil {
		return source.Item{}, err
	}
	it := s.artistItem(r)
	secs := make(map[string]*source.Section, 3)
	for _, v := range views[:3] {
		secs[v.id] = &source.Section{ID: v.id, Title: v.title, Items: []source.Item{}}
	}
	for offset := 0; ; offset += artistFallbackLimit {
		var page document
		q := url.Values{"limit": {strconv.Itoa(artistFallbackLimit)}, "offset": {strconv.Itoa(offset)}}
		if err := s.catalog.get(ctx, "artists/"+url.PathEscape(id)+"/albums", q, &page); err != nil {
			return source.Item{}, err
		}
		for _, a := range page.Data {
			sec := secs["albums"]
			switch {
			case a.Attributes.IsCompilation:
				sec = secs["compilations"]
			case a.Attributes.IsSingle:
				sec = secs["eps"]
			}
			sec.Items = append(sec.Items, s.albumItem(a))
			it.TrackCount++
		}
		if page.Next == "" || len(page.Data) == 0 || offset/artistFallbackLimit >= maxPages {
			break
		}
	}
	for _, v := range views[:3] {
		it.Sections = append(it.Sections, *secs[v.id])
	}
	return it, nil
}
