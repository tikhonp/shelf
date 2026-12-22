package navidrome

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/source"
)

const (
	apiVersion   = "1.16.1"
	clientName   = "shelf"
	maxAnswer    = 1 << 20
	missingBatch = 100
	maxMissing   = 32 << 20
)

type SubsonicBase struct {
	Status        string `json:"status"`
	Version       string `json:"version"`
	Type          string `json:"type"`
	ServerVersion string `json:"serverVersion"`
	OpenSubsonic  bool   `json:"openSubsonic"`
}

type SubsonicError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *SubsonicError) Error() string {
	return fmt.Sprintf("navidrome: error %d: %s", e.Code, e.Message)
}

type ScanStatus struct {
	Scanning    bool       `json:"scanning"`
	Count       int        `json:"count"`
	FolderCount int        `json:"folderCount"`
	LastScan    *time.Time `json:"lastScan"`
}

type envelope struct {
	Response struct {
		SubsonicBase
		Error      *SubsonicError `json:"error"`
		ScanStatus *ScanStatus    `json:"scanStatus"`
	} `json:"subsonic-response"`
}

type Config struct {
	Tags                  map[string]TagConfig
	ArtistSplitExceptions []string
	ArtistJoiner          string
	GenreSeparators       string
	AlbumPID              string
	CoverArtPriority      string
}

type TagConfig struct {
	Ignore    bool
	Aliases   []string
	Type      string
	MaxLength int
	Split     []string
	Album     bool
}

type configAnswer struct {
	Config struct {
		Tags    map[string]TagConfig
		Scanner struct {
			ArtistJoiner          string
			ArtistSplitExceptions []string
			GenreSeparators       string
			PurgeMissing          string
		}
		PID              struct{ Album string }
		CoverArtPriority string
	} `json:"config"`
}

type Missing struct {
	Removed int
	Purges  bool
}

type loginCall struct {
	done chan struct{}
	tok  string
	gen  uint64
	err  error
}

type Client struct {
	base     *url.URL
	user     string
	password config.Secret
	http     *http.Client
	salt     func() string

	mu          sync.Mutex
	token       string
	tokenGen    uint64
	failedGen   uint64
	failedErr   error
	inFlight    *loginCall
	onWaitLogin func()
}

var errUnauthorized = errors.New("unauthorized")

var _ source.Library = (*Client)(nil)

func NewClient(base *url.URL, user string, password config.Secret, hc *http.Client) *Client {
	return &Client{base: base, user: user, password: password, http: hc, salt: randomSalt}
}

func randomSalt() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (c *Client) call(ctx context.Context, method string) (*envelope, error) {
	salt := c.salt()
	sum := md5.Sum([]byte(c.password.Reveal() + salt))
	u := c.base.JoinPath("rest", method)
	u.RawQuery = url.Values{
		"u": {c.user}, "t": {hex.EncodeToString(sum[:])}, "s": {salt},
		"v": {apiVersion}, "c": {clientName}, "f": {"json"},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("navidrome: %s: %w", method, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("navidrome: %s: %w", method, unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("navidrome: %s answered %s", method, resp.Status)
	}
	var e envelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&e); err != nil {
		return nil, fmt.Errorf("navidrome: %s: the answer is not Subsonic JSON: %w", method, err)
	}
	if e.Response.Status != "ok" {
		if e.Response.Error != nil {
			return nil, e.Response.Error
		}
		return nil, fmt.Errorf("navidrome: %s answered status %q", method, e.Response.Status)
	}
	return &e, nil
}

func (c *Client) scanStatus(ctx context.Context, method string) (source.ScanStatus, error) {
	e, err := c.call(ctx, method)
	if err != nil {
		return source.ScanStatus{}, err
	}
	st := e.Response.ScanStatus
	if st == nil {
		return source.ScanStatus{}, fmt.Errorf("navidrome: %s answered without scanStatus", method)
	}
	out := source.ScanStatus{Scanning: st.Scanning, Count: st.Count}
	if st.LastScan != nil {
		out.LastScan = st.LastScan.UTC()
	}
	return out, nil
}

func (c *Client) ScanStatus(ctx context.Context) (source.ScanStatus, error) {
	return c.scanStatus(ctx, "getScanStatus")
}

func (c *Client) StartScan(ctx context.Context) error {
	_, err := c.scanStatus(ctx, "startScan")
	return err
}

func (c *Client) Config(ctx context.Context) (Config, error) {
	a, err := c.config(ctx)
	if err != nil {
		return Config{}, err
	}
	s := a.Config
	return Config{
		Tags: s.Tags, ArtistSplitExceptions: s.Scanner.ArtistSplitExceptions, ArtistJoiner: s.Scanner.ArtistJoiner,
		GenreSeparators: s.Scanner.GenreSeparators, AlbumPID: s.PID.Album, CoverArtPriority: s.CoverArtPriority,
	}, nil
}

func (c *Client) config(ctx context.Context) (configAnswer, error) {
	var a configAnswer
	err := c.doNativeAuth(ctx, http.MethodGet, c.base.JoinPath("api", "config").String()+"/", nil, maxAnswer, &a)
	if err != nil {
		return a, fmt.Errorf("navidrome: config: %w", err)
	}
	return a, nil
}

// nativeToken caches Navidrome's admin JWT and deduplicates concurrent logins
// (sharing successes, in-flight failures, and delayed 401s for the same token
// generation) so rapid walks and retries stay below Navidrome's /auth/login
// rate limit.
func (c *Client) nativeToken(ctx context.Context, staleGen uint64) (string, uint64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	c.mu.Lock()
	if c.token != "" && (staleGen == 0 || c.tokenGen > staleGen) {
		tok, gen := c.token, c.tokenGen
		c.mu.Unlock()
		return tok, gen, nil
	}
	if staleGen > 0 && c.token != "" && c.tokenGen <= staleGen {
		c.token = ""
	}
	call := c.inFlight
	joined := call != nil
	if call == nil {
		if staleGen > 0 && staleGen <= c.failedGen {
			err := c.failedErr
			c.mu.Unlock()
			return "", 0, err
		}
		loginGen := c.tokenGen
		call = &loginCall{done: make(chan struct{})}
		c.inFlight = call
		go func() {
			timeout := requestTimeout
			if c.http != nil && c.http.Timeout > 0 {
				timeout = c.http.Timeout
			}
			loginCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			defer cancel()
			tok, err := c.login(loginCtx)
			c.mu.Lock()
			if err == nil {
				c.tokenGen++
				c.token = tok
				c.failedGen = 0
				c.failedErr = nil
				call.tok, call.gen = tok, c.tokenGen
			} else {
				call.err = err
				if staleGen > 0 && loginGen >= c.failedGen {
					c.failedGen = loginGen
					c.failedErr = err
				}
			}
			c.inFlight = nil
			c.mu.Unlock()
			close(call.done)
		}()
	}
	onWait := c.onWaitLogin
	c.mu.Unlock()
	if joined && onWait != nil {
		onWait()
	}
	select {
	case <-call.done:
		return call.tok, call.gen, call.err
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
}

func (c *Client) doNativeAuth(ctx context.Context, method, rawURL string, body []byte, limit int64, into any) error {
	tok, gen, err := c.nativeToken(ctx, 0)
	if err != nil {
		return err
	}
	err = c.doNative(ctx, method, rawURL, tok, body, limit, into)
	if !errors.Is(err, errUnauthorized) {
		return err
	}
	tok, _, err = c.nativeToken(ctx, gen)
	if err != nil {
		return err
	}
	return c.doNative(ctx, method, rawURL, tok, body, limit, into)
}

func (c *Client) login(ctx context.Context) (string, error) {
	body, err := json.Marshal(map[string]string{"username": c.user, "password": c.password.Reveal()})
	if err != nil {
		return "", err
	}
	var a struct {
		Token   string `json:"token"`
		IsAdmin bool   `json:"isAdmin"`
	}
	if err := c.doNative(ctx, http.MethodPost, c.base.JoinPath("auth", "login").String(), "", body, maxAnswer, &a); err != nil {
		return "", fmt.Errorf("navidrome: login: %w", err)
	}
	if a.Token == "" {
		return "", errors.New("navidrome: login answered without a token")
	}
	if !a.IsAdmin {
		return "", errors.New("navidrome: the user is not an admin")
	}
	return a.Token, nil
}

func (c *Client) doNative(ctx context.Context, method, rawURL, token string, body []byte, limit int64, into any) error {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-ND-Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unwrapURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("answered %s: %w", resp.Status, errUnauthorized)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %s", resp.Status)
	}
	if token != "" {
		if next := strings.TrimSpace(strings.TrimPrefix(resp.Header.Get("X-Nd-Authorization"), "Bearer ")); next != "" && next != token {
			c.mu.Lock()
			if c.token == token {
				c.token = next
				c.tokenGen++
			}
			c.mu.Unlock()
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(into); err != nil {
		return fmt.Errorf("the answer is not JSON: %w", err)
	}
	return nil
}

func (c *Client) RemoveMissing(ctx context.Context, folder string) (Missing, error) {
	conf, err := c.config(ctx)
	if err != nil {
		return Missing{}, err
	}
	if conf.Config.Scanner.PurgeMissing == "always" {
		return Missing{Purges: true}, nil
	}
	prefix := strings.Trim(folder, "/") + "/"
	u := c.base.JoinPath("api", "missing")
	u.RawQuery = url.Values{"path": {prefix}}.Encode()
	var files []struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if err := c.doNativeAuth(ctx, http.MethodGet, u.String(), nil, maxMissing, &files); err != nil {
		return Missing{}, fmt.Errorf("navidrome: missing files: %w", err)
	}
	var ids []string
	for _, f := range files {
		if f.ID != "" && strings.HasPrefix(f.Path, prefix) {
			ids = append(ids, f.ID)
		}
	}
	out := Missing{}
	for len(ids) > 0 {
		batch := ids[:min(missingBatch, len(ids))]
		ids = ids[len(batch):]
		u := c.base.JoinPath("api", "missing")
		u.Path += "/"
		u.RawQuery = url.Values{"id": batch}.Encode()
		var ack map[string]any
		if err := c.doNativeAuth(ctx, http.MethodDelete, u.String(), nil, maxAnswer, &ack); err != nil {
			return out, fmt.Errorf("navidrome: remove missing files: %w", err)
		}
		out.Removed += len(batch)
	}
	return out, nil
}
