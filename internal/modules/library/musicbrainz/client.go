// Package musicbrainz reads releases from MusicBrainz and their covers from
// the Cover Art Archive, for the editor's suggestions. Every MusicBrainz
// call waits for the shared limiter, and answers go through a cache, so an
// album opened again costs no request.
package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Where the services live.
const (
	DefaultBase      = "https://musicbrainz.org/ws/2"
	DefaultCoverBase = "https://coverartarchive.org"
	// VariousArtists is MusicBrainz's ID of Various Artists.
	VariousArtists = "89ad4ac3-39f7-470e-963a-56509c546377"
)

const (
	callTimeout   = 20 * time.Second
	maxAnswer     = 16 << 20
	maxRetryAfter = 6 * time.Second
	maxJitter     = 500 * time.Millisecond
)

// ErrNotFound is an ID or a search the service has nothing for.
var ErrNotFound = errors.New("musicbrainz: not found")

// ErrBusy is a 503, which MusicBrainz sends when it turns requests away.
var ErrBusy = errors.New("musicbrainz: busy")

// Cache keeps answers by request. Only 200 and 404 answers are kept.
type Cache interface {
	Get(ctx context.Context, key string) (status int, body []byte, ok bool)
	Put(ctx context.Context, key string, status int, body []byte)
}

// Client calls MusicBrainz and the Cover Art Archive.
type Client struct {
	Base      string
	CoverBase string
	// UserAgent names shelf, its version and a contact URL, as MusicBrainz
	// asks.
	UserAgent string
	HTTP      *http.Client
	Limit     *Limiter
	Cache     Cache
	// Retry are the base pauses before asking MusicBrainz again after a 503.
	// They avoid multiples of two seconds because MusicBrainz's global rate
	// limit resets every two seconds; jitter and Retry-After apply on top.
	Retry []time.Duration
	// CoverRetry are the base pauses before asking the Cover Art Archive again
	// after a 503, kept shorter so archive overload does not hold up tag
	// suggestions.
	CoverRetry []time.Duration
	// PingRetry are the base pauses before asking again after a 503 during
	// Ping, so one busy reply from MusicBrainz's global window does not mark
	// it down while sustained overload still returns ErrBusy.
	PingRetry []time.Duration

	// now, sleep, and jitter are the clock and randomness. Tests replace them.
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(spread time.Duration) time.Duration
}

// New returns a client of the public services.
func New(userAgent string, cache Cache) *Client {
	return &Client{
		Base: DefaultBase, CoverBase: DefaultCoverBase, UserAgent: userAgent, HTTP: &http.Client{},
		Limit:      NewLimiter(time.Second),
		Cache:      cache,
		Retry:      []time.Duration{time.Second, 1200 * time.Millisecond, 2700 * time.Millisecond, 4700 * time.Millisecond},
		CoverRetry: []time.Duration{time.Second, 2 * time.Second},
		PingRetry:  []time.Duration{time.Second, 1200 * time.Millisecond},
	}
}

type response struct {
	status     int
	body       []byte
	retryAfter time.Duration
}

func (c *Client) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) pause(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

func (c *Client) retryWait(base, retryAfter time.Duration) time.Duration {
	wait := max(base, min(retryAfter, maxRetryAfter))
	if wait <= 0 {
		return 0
	}
	spread := min(wait/3, maxJitter)
	if spread <= 0 {
		return wait
	}
	if c.jitter != nil {
		return wait + c.jitter(spread)
	}
	return wait + rand.N(spread)
}

func parseRetryAfter(h string, now time.Time) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(h, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs >= int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(h, "-") {
		return maxRetryAfter
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := t.Sub(now); d > 0 {
			return min(d, maxRetryAfter)
		}
	}
	return 0
}

// get reads base+path into out, through the cache. limited calls wait for
// the limiter.
func (c *Client) get(ctx context.Context, base, path string, q url.Values, limited bool, retries []time.Duration, out any) error {
	u := base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	if c.Cache != nil {
		if status, body, ok := c.Cache.Get(ctx, u); ok {
			if status == http.StatusNotFound {
				return ErrNotFound
			}
			if err := json.Unmarshal(body, out); err == nil {
				return nil
			}
		}
	}
	for attempt := 0; ; attempt++ {
		if limited && c.Limit != nil {
			if err := c.Limit.Wait(ctx); err != nil {
				if attempt > 0 {
					return fmt.Errorf("musicbrainz: %s: %w: %w", path, ErrBusy, err)
				}
				return err
			}
		}
		resp, err := c.do(ctx, u)
		if err != nil {
			if attempt > 0 && ctx.Err() != nil {
				return fmt.Errorf("musicbrainz: %s: %w: %w", path, ErrBusy, err)
			}
			return err
		}
		switch {
		case resp.status == http.StatusOK:
			if err := json.Unmarshal(resp.body, out); err != nil {
				return fmt.Errorf("musicbrainz: the answer to %s: %w", path, err)
			}
			if c.Cache != nil {
				c.Cache.Put(ctx, u, resp.status, resp.body)
			}
			return nil
		case resp.status == http.StatusNotFound || resp.status == http.StatusBadRequest && strings.Contains(string(resp.body), "Invalid mbid"):
			if c.Cache != nil {
				c.Cache.Put(ctx, u, http.StatusNotFound, nil)
			}
			return ErrNotFound
		case resp.status == http.StatusServiceUnavailable && attempt < len(retries):
			if err := c.pause(ctx, c.retryWait(retries[attempt], resp.retryAfter)); err != nil {
				return fmt.Errorf("musicbrainz: %s: %w: %w", path, ErrBusy, err)
			}
		case resp.status == http.StatusServiceUnavailable:
			return fmt.Errorf("musicbrainz: %s: %w", path, ErrBusy)
		default:
			return fmt.Errorf("musicbrainz: %s answered %d", path, resp.status)
		}
	}
}

func (c *Client) do(ctx context.Context, u string) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return response{}, fmt.Errorf("musicbrainz: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return response{}, fmt.Errorf("musicbrainz: %w", err)
	}
	return response{
		status:     resp.StatusCode,
		body:       body,
		retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.nowTime()),
	}, nil
}

// Ping looks up Various Artists, an artist that always exists and has a
// small answer, and says how long MusicBrainz took. It skips the cache,
// which would answer even while the service is down, and retries a 503
// according to PingRetry. The time leaves out the wait for the limiter
// and any retry pauses.
func (c *Client) Ping(ctx context.Context) (time.Duration, error) {
	u := c.Base + "/artist/" + VariousArtists + "?fmt=json"
	var took time.Duration
	for attempt := 0; ; attempt++ {
		if c.Limit != nil {
			if err := c.Limit.Wait(ctx); err != nil {
				if attempt > 0 {
					return took, fmt.Errorf("%w: %w", ErrBusy, err)
				}
				return 0, err
			}
		}
		start := time.Now()
		resp, err := c.do(ctx, u)
		took = time.Since(start)
		switch {
		case err != nil:
			if attempt > 0 && ctx.Err() != nil {
				return took, fmt.Errorf("%w: %w", ErrBusy, err)
			}
			return took, err
		case resp.status == http.StatusOK:
			return took, nil
		case resp.status == http.StatusServiceUnavailable && attempt < len(c.PingRetry):
			if err := c.pause(ctx, c.retryWait(c.PingRetry[attempt], resp.retryAfter)); err != nil {
				return took, fmt.Errorf("%w: %w", ErrBusy, err)
			}
		case resp.status == http.StatusServiceUnavailable:
			return took, ErrBusy
		default:
			return took, &StatusError{Code: resp.status}
		}
	}
}

// StatusError is an answer Ping doesn't expect.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("musicbrainz: answered %d", e.Code) }

// releaseInc is what a release lookup includes. Classical releases also
// ask for the works and their composers.
const (
	releaseInc   = "artist-credits+labels+recordings+release-groups+isrcs+genres"
	classicalInc = releaseInc + "+recording-level-rels+work-rels+work-level-rels+artist-rels"
)

// Release reads one release with its tracks. works adds each recording's
// works and their composers.
func (c *Client) Release(ctx context.Context, id string, works bool) (Release, error) {
	if !uuidRx.MatchString(id) {
		return Release{}, ErrNotFound
	}
	inc := releaseInc
	if works {
		inc = classicalInc
	}
	var r Release
	err := c.get(ctx, c.Base, "/release/"+id, url.Values{"inc": {inc}, "fmt": {"json"}}, true, c.Retry, &r)
	return r, err
}

// SearchReleases runs a release search in MusicBrainz's query syntax.
func (c *Client) SearchReleases(ctx context.Context, query string, limit int) ([]Hit, error) {
	var out struct {
		Releases []Hit `json:"releases"`
	}
	err := c.get(ctx, c.Base, "/release", url.Values{"query": {query}, "limit": {fmt.Sprint(limit)}, "fmt": {"json"}}, true, c.Retry, &out)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return out.Releases, err
}

// ISRC lists the releases of every recording with the code. The ISRC
// lookup leaves releases out of its JSON, so this is a recording search,
// whose answer lists each recording's releases with their track counts.
func (c *Client) ISRC(ctx context.Context, isrc string) ([]Hit, error) {
	var out struct {
		Recordings []struct {
			Releases []Hit `json:"releases"`
		} `json:"recordings"`
	}
	q := url.Values{"query": {"isrc:" + Phrase(isrc)}, "limit": {"10"}, "fmt": {"json"}}
	err := c.get(ctx, c.Base, "/recording", q, true, c.Retry, &out)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	var hits []Hit
	for _, r := range out.Recordings {
		hits = append(hits, r.Releases...)
	}
	return hits, err
}

// Cover is a release's front cover in the Cover Art Archive.
type Cover struct {
	// Image is the full image, Preview a 500 pixel thumbnail.
	Image   string
	Preview string
}

// FrontCover finds a release's front cover.
func (c *Client) FrontCover(ctx context.Context, release string) (Cover, error) {
	if !uuidRx.MatchString(release) {
		return Cover{}, ErrNotFound
	}
	var out struct {
		Images []struct {
			Front      bool              `json:"front"`
			Image      string            `json:"image"`
			Thumbnails map[string]string `json:"thumbnails"`
		} `json:"images"`
	}
	if err := c.get(ctx, c.CoverBase, "/release/"+release, nil, false, c.CoverRetry, &out); err != nil {
		return Cover{}, err
	}
	for _, im := range out.Images {
		if im.Front && im.Image != "" {
			p := im.Thumbnails["500"]
			if p == "" {
				p = im.Thumbnails["large"]
			}
			if p == "" {
				p = im.Image
			}
			return Cover{Image: https(im.Image), Preview: https(p)}, nil
		}
	}
	return Cover{}, ErrNotFound
}

// https upgrades the archive's plain links, which redirect anyway.
func https(u string) string {
	if rest, ok := strings.CutPrefix(u, "http://coverartarchive.org/"); ok {
		return "https://coverartarchive.org/" + rest
	}
	return u
}

var uuidRx = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var releaseLink = regexp.MustCompile(`(?i)^(?:https?://)?(?:[a-z]+\.)?musicbrainz\.org/release/([0-9a-f-]{36})(?:[/?#].*)?$`)

// ParseRelease reads a release ID, bare or in a MusicBrainz link.
func ParseRelease(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if uuidRx.MatchString(s) {
		return s, true
	}
	if m := releaseLink.FindStringSubmatch(s); m != nil && uuidRx.MatchString(m[1]) {
		return m[1], true
	}
	return "", false
}

// IsID reports whether s is a MusicBrainz ID.
func IsID(s string) bool { return uuidRx.MatchString(s) }

// Phrase quotes s for a search, escaping what the query syntax reads
// inside quotes.
func Phrase(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}
