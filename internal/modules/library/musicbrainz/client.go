// Package musicbrainz reads releases from MusicBrainz and covers from the Cover
// Art Archive through a shared rate limiter and cache.
package musicbrainz

import (
	"cmp"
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
	"sync"
	"time"
)

const (
	DefaultBase      = "https://musicbrainz.org/ws/2"
	DefaultCoverBase = "https://coverartarchive.org"
	VariousArtists   = "89ad4ac3-39f7-470e-963a-56509c546377"

	callTimeout   = 20 * time.Second
	maxAnswer     = 16 << 20
	maxRetryAfter = 6 * time.Second
	maxJitter     = 500 * time.Millisecond

	releaseInc   = "artist-credits+labels+recordings+release-groups+isrcs+genres"
	classicalInc = releaseInc + "+recording-level-rels+work-rels+work-level-rels+artist-rels"
)

var (
	ErrNotFound = errors.New("musicbrainz: not found")
	ErrBusy     = errors.New("musicbrainz: busy")

	uuidRx      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	releaseLink = regexp.MustCompile(`(?i)^(?:https?://)?(?:[a-z]+\.)?musicbrainz\.org/release/([0-9a-f-]{36})(?:[/?#].*)?$`)
	phraseEsc   = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
)

type Priority int

const (
	Interactive Priority = iota
	Bulk
)

type priorityKey struct{}

func WithPriority(ctx context.Context, p Priority) context.Context {
	return context.WithValue(ctx, priorityKey{}, p)
}

func priorityOf(ctx context.Context) Priority {
	p, _ := ctx.Value(priorityKey{}).(Priority)
	return p
}

// Limiter hands out one slot per Every and yields Bulk callers to waiting Interactive ones.
type Limiter struct {
	Every       time.Duration
	now         func() time.Time
	sleep       func(ctx context.Context, d time.Duration) error
	mu          sync.Mutex
	next        time.Time
	interactive int
}

func NewLimiter(every time.Duration) *Limiter {
	return &Limiter{Every: every, now: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (l *Limiter) Wait(ctx context.Context) error {
	p := priorityOf(ctx)
	l.mu.Lock()
	if p == Interactive {
		l.interactive++
		defer func() {
			l.mu.Lock()
			l.interactive--
			l.mu.Unlock()
		}()
	}
	for p == Bulk && l.interactive > 0 {
		l.mu.Unlock()
		if err := l.sleep(ctx, l.Every); err != nil {
			return err
		}
		l.mu.Lock()
	}
	now := l.now()
	slot := l.next
	if slot.Before(now) {
		slot = now
	}
	l.next = slot.Add(l.Every)
	l.mu.Unlock()
	return l.sleep(ctx, slot.Sub(now))
}

type Cache interface {
	Get(ctx context.Context, key string) (status int, body []byte, ok bool)
	Put(ctx context.Context, key string, status int, body []byte)
}

type Client struct {
	Base       string
	CoverBase  string
	UserAgent  string
	HTTP       *http.Client
	Limit      *Limiter
	Cache      Cache
	Retry      []time.Duration
	CoverRetry []time.Duration
	PingRetry  []time.Duration

	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(spread time.Duration) time.Duration
}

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

func (c *Client) doRetry(ctx context.Context, u string, limited bool, retries []time.Duration) (response, time.Duration, error) {
	var took time.Duration
	for attempt := 0; ; attempt++ {
		if limited && c.Limit != nil {
			if err := c.Limit.Wait(ctx); err != nil {
				if attempt > 0 {
					return response{}, took, fmt.Errorf("%w: %w", ErrBusy, err)
				}
				return response{}, 0, err
			}
		}
		start := time.Now()
		resp, err := c.do(ctx, u)
		took = time.Since(start)
		if err != nil {
			if attempt > 0 && ctx.Err() != nil {
				return response{}, took, fmt.Errorf("%w: %w", ErrBusy, err)
			}
			return response{}, took, err
		}
		if resp.status != http.StatusServiceUnavailable {
			return resp, took, nil
		}
		if attempt >= len(retries) {
			return response{}, took, ErrBusy
		}
		if err := c.pause(ctx, c.retryWait(retries[attempt], resp.retryAfter)); err != nil {
			return response{}, took, fmt.Errorf("%w: %w", ErrBusy, err)
		}
	}
}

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
			if json.Unmarshal(body, out) == nil {
				return nil
			}
		}
	}
	resp, _, err := c.doRetry(ctx, u, limited, retries)
	if err != nil {
		if errors.Is(err, ErrBusy) {
			return fmt.Errorf("musicbrainz: %s: %w", path, err)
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
	default:
		return fmt.Errorf("musicbrainz: %s answered %d", path, resp.status)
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
	resp, err := cmp.Or(c.HTTP, http.DefaultClient).Do(req)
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
	return response{status: resp.StatusCode, body: body, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.nowTime())}, nil
}

func (c *Client) Ping(ctx context.Context) (time.Duration, error) {
	resp, took, err := c.doRetry(ctx, c.Base+"/artist/"+VariousArtists+"?fmt=json", true, c.PingRetry)
	if err != nil {
		return took, err
	}
	if resp.status == http.StatusOK {
		return took, nil
	}
	return took, &StatusError{Code: resp.status}
}

type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("musicbrainz: answered %d", e.Code) }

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

func (c *Client) SearchReleases(ctx context.Context, query string, limit int) ([]Hit, error) {
	var out struct {
		Releases []Hit `json:"releases"`
	}
	err := c.get(ctx, c.Base, "/release", url.Values{"query": {query}, "limit": {strconv.Itoa(limit)}, "fmt": {"json"}}, true, c.Retry, &out)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return out.Releases, err
}

func (c *Client) ISRC(ctx context.Context, isrc string) ([]Hit, error) {
	var out struct {
		Recordings []struct {
			Releases []Hit `json:"releases"`
		} `json:"recordings"`
	}
	err := c.get(ctx, c.Base, "/recording", url.Values{"query": {"isrc:" + Phrase(isrc)}, "limit": {"10"}, "fmt": {"json"}}, true, c.Retry, &out)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	var hits []Hit
	for _, r := range out.Recordings {
		hits = append(hits, r.Releases...)
	}
	return hits, err
}

type Cover struct {
	Image   string
	Preview string
}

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
			p := cmp.Or(im.Thumbnails["500"], im.Thumbnails["large"], im.Image)
			return Cover{Image: https(im.Image), Preview: https(p)}, nil
		}
	}
	return Cover{}, ErrNotFound
}

func https(u string) string {
	if rest, ok := strings.CutPrefix(u, "http://coverartarchive.org/"); ok {
		return "https://coverartarchive.org/" + rest
	}
	return u
}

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

func IsID(s string) bool     { return uuidRx.MatchString(s) }
func Phrase(s string) string { return `"` + phraseEsc.Replace(s) + `"` }
