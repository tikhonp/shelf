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

type Client struct {
	base     *url.URL
	user     string
	password config.Secret
	http     *http.Client
	salt     func() string
}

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
	token, err := c.login(ctx)
	if err != nil {
		return Config{}, err
	}
	a, err := c.config(ctx, token)
	if err != nil {
		return Config{}, err
	}
	s := a.Config
	return Config{
		Tags: s.Tags, ArtistSplitExceptions: s.Scanner.ArtistSplitExceptions, ArtistJoiner: s.Scanner.ArtistJoiner,
		GenreSeparators: s.Scanner.GenreSeparators, AlbumPID: s.PID.Album, CoverArtPriority: s.CoverArtPriority,
	}, nil
}

func (c *Client) config(ctx context.Context, token string) (configAnswer, error) {
	var a configAnswer
	err := c.doNative(ctx, http.MethodGet, c.base.JoinPath("api", "config").String()+"/", token, nil, maxAnswer, &a)
	if err != nil {
		return a, fmt.Errorf("navidrome: config: %w", err)
	}
	return a, nil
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
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(into); err != nil {
		return fmt.Errorf("the answer is not JSON: %w", err)
	}
	return nil
}

func (c *Client) RemoveMissing(ctx context.Context, folder string) (Missing, error) {
	token, err := c.login(ctx)
	if err != nil {
		return Missing{}, err
	}
	conf, err := c.config(ctx, token)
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
	if err := c.doNative(ctx, http.MethodGet, u.String(), token, nil, maxMissing, &files); err != nil {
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
		if err := c.doNative(ctx, http.MethodDelete, u.String(), token, nil, maxAnswer, &ack); err != nil {
			return out, fmt.Errorf("navidrome: remove missing files: %w", err)
		}
		out.Removed += len(batch)
	}
	return out, nil
}
