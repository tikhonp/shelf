// Package config reads shelf's SHELF_* variables, listed in
// docs/architecture.md#configuration. Load reports every problem at once and
// never logs a value.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	IPHeaderXFF    = "x-forwarded-for"
	IPHeaderRealIP = "x-real-ip"
	IPHeaderNone   = "none"
	redacted       = "[redacted]"
)

// Secret is a token or password from the environment that never leaks to logs,
// fmt, JSON, or text marshaling; Reveal returns the raw value.
type Secret string

func (s Secret) Reveal() string               { return string(s) }
func (s Secret) String() string               { return redacted }
func (s Secret) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(redacted)) }
func (s Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Config is the parsed environment. It prints as a placeholder because Proxy
// may carry credentials.
type Config struct {
	AuthProvider     string
	AuthSetupUI      bool
	DataDir          string
	MusicDir         string
	UploadDir        string
	PlaylistDir      string
	HTTPAddr         string
	IPHeader         string
	PublicURL        *url.URL
	TZ               *time.Location
	Proxy            *url.URL
	Qobuz            Qobuz
	Apple            Apple
	Navidrome        Navidrome
	Telegram         Telegram
	AcoustIDKey      Secret
	AgentEnabled     bool
	AgentLimits      AgentLimits
	DownloadsEnabled bool
	DevFakeSource    bool
	LogLevel         slog.Level
}

type Qobuz struct {
	Token    Secret
	Dir      string
	Quality  int
	Fallback bool
	Workers  int
	Delay    time.Duration
	UseProxy bool
}

func (q Qobuz) Enabled() bool { return q.Token != "" }

type Apple struct {
	AMDLConfig        string
	AMDLTimeout       time.Duration
	Dir               string
	WrapperURL        *url.URL
	WrapperControlURL *url.URL
	WrapperToken      Secret
}

func (a Apple) Enabled() bool { return a.AMDLConfig != "" }

type Navidrome struct {
	URL       *url.URL
	User      string
	Password  Secret
	ScanDelay time.Duration
}

func (n Navidrome) Enabled() bool { return n.URL != nil }

type Telegram struct {
	Token    Secret
	Users    []int64
	UseProxy bool
}

func (t Telegram) Enabled() bool { return t.Token != "" }

type AgentLimits struct {
	DailyProposals int64
	DailyLookups   int64
	MaxPending     int64
	RateLimit      int
}

func DefaultAgentLimits() AgentLimits {
	return AgentLimits{DailyProposals: 200, DailyLookups: 300, MaxPending: 200, RateLimit: 10}
}

func (l AgentLimits) WithDefaults() AgentLimits {
	d := DefaultAgentLimits()
	return AgentLimits{
		DailyProposals: orPos(l.DailyProposals, d.DailyProposals),
		DailyLookups:   orPos(l.DailyLookups, d.DailyLookups),
		MaxPending:     orPos(l.MaxPending, d.MaxPending),
		RateLimit:      orPos(l.RateLimit, d.RateLimit),
	}
}

func orPos[T ~int | ~int64](v, def T) T {
	if v > 0 {
		return v
	}
	return def
}

func (c *Config) DatabasePath() string      { return filepath.Join(c.DataDir, "shelf.db") }
func (c Config) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("config.Config{redacted}")) }
func (c Config) LogValue() slog.Value       { return slog.StringValue("redacted") }

func LoadFromEnv() (*Config, error) { return Load(os.LookupEnv) }

// Load parses SHELF_* variables. Unset uses the default; explicit empty clears
// optional settings or fails required ones. Disabled feature flags ignore their
// own settings, except valid SHELF_QOBUZ_DIR and SHELF_APPLE_DIR for library
// folder attribution.
func Load(lookup func(string) (string, bool)) (*Config, error) {
	p := &parser{lookup: lookup}
	downloadsOn := p.strictBool("SHELF_DOWNLOADS_ENABLED", false)
	agentOn := p.strictBool("SHELF_AGENT_ENABLED", false)
	limits := DefaultAgentLimits()
	if agentOn {
		limits = AgentLimits{
			DailyProposals: positive(p, "SHELF_AGENT_DAILY_PROPOSALS", limits.DailyProposals),
			DailyLookups:   positive(p, "SHELF_AGENT_DAILY_LOOKUPS", limits.DailyLookups),
			MaxPending:     positive(p, "SHELF_AGENT_MAX_PENDING", limits.MaxPending),
			RateLimit:      positive(p, "SHELF_AGENT_RATE_LIMIT", limits.RateLimit),
		}
	}
	c := &Config{
		AuthProvider: p.required("SHELF_AUTH_PROVIDER", "none"),
		AuthSetupUI:  p.strictBool("SHELF_AUTH_SETUP_UI", true),
		DataDir:      p.required("SHELF_DATA_DIR", "/data"),
		MusicDir:     p.required("SHELF_MUSIC_DIR", "/music"),
		PlaylistDir:  p.singleFolder("SHELF_PLAYLIST_DIR", "playlists"),
		UploadDir:    p.singleFolder("SHELF_UPLOAD_DIR", "uploads"),
		HTTPAddr:     p.required("SHELF_HTTP_ADDR", ":8080"),
		IPHeader:     p.ipHeader("SHELF_IP_HEADER", IPHeaderXFF),
		PublicURL:    p.url("SHELF_PUBLIC_URL", "", false, "http", "https"),
		TZ:           p.timeZone("SHELF_TIMEZONE", "UTC"),
		Qobuz:        Qobuz{Dir: p.optFolder("SHELF_QOBUZ_DIR", "qobuz"), Quality: 27, Fallback: true, Workers: 3},
		Apple:        Apple{AMDLTimeout: 2 * time.Hour, Dir: p.optFolder("SHELF_APPLE_DIR", "apple-music")},
		Navidrome: Navidrome{
			URL:       p.url("SHELF_NAVIDROME_URL", "http://navidrome:4533", false, "http", "https"),
			User:      p.str("SHELF_NAVIDROME_USER", ""),
			Password:  Secret(p.str("SHELF_NAVIDROME_PASSWORD", "")),
			ScanDelay: p.duration("SHELF_NAVIDROME_SCAN_DELAY", 30*time.Second, false),
		},
		AcoustIDKey:      Secret(p.str("SHELF_ACOUSTID_KEY", "")),
		AgentEnabled:     agentOn,
		AgentLimits:      limits,
		DownloadsEnabled: downloadsOn,
		LogLevel:         p.level("SHELF_LOG_LEVEL", "info"),
	}
	if downloadsOn {
		c.Proxy = p.url("SHELF_PROXY_URL", "", true, "http", "https", "socks5", "socks5h")
		c.Qobuz = Qobuz{
			Token:    Secret(p.str("SHELF_QOBUZ_TOKEN", "")),
			Dir:      p.folder("SHELF_QOBUZ_DIR", "qobuz"),
			Quality:  p.oneOf("SHELF_QOBUZ_QUALITY", 27, 5, 6, 7, 27),
			Fallback: p.boolean("SHELF_QOBUZ_FALLBACK", true),
			Workers:  positive(p, "SHELF_QOBUZ_WORKERS", 3),
			Delay:    p.duration("SHELF_QOBUZ_DELAY", 0, false),
			UseProxy: p.boolean("SHELF_QOBUZ_USE_PROXY", false),
		}
		c.Apple = Apple{
			AMDLConfig:        p.str("SHELF_AMDL_CONFIG", "/config/amdl.yaml"),
			AMDLTimeout:       p.duration("SHELF_AMDL_TIMEOUT", 2*time.Hour, true),
			Dir:               p.folder("SHELF_APPLE_DIR", "apple-music"),
			WrapperURL:        p.reqURL("SHELF_WRAPPER_URL", "http://shelf-wrapper:12340"),
			WrapperControlURL: p.reqURL("SHELF_WRAPPER_CONTROL_URL", "http://shelf-wrapper:12341"),
			WrapperToken:      Secret(p.str("SHELF_WRAPPER_TOKEN", "")),
		}
		c.Telegram = Telegram{
			Token:    Secret(p.str("SHELF_TELEGRAM_TOKEN", "")),
			Users:    p.userIDs("SHELF_TELEGRAM_USERS"),
			UseProxy: p.boolean("SHELF_TELEGRAM_USE_PROXY", false),
		}
		c.DevFakeSource = p.boolean("SHELF_DEV_FAKE_SOURCE", false)
	}
	if c.AuthProvider != "none" && c.AuthProvider != "simple" {
		p.fail("SHELF_AUTH_PROVIDER must be none or simple")
	}
	if c.AuthProvider == "simple" && (c.PublicURL == nil || c.PublicURL.Scheme != "https" || c.PublicURL.User != nil || c.PublicURL.RawQuery != "" || c.PublicURL.Fragment != "" || c.PublicURL.Path != "" && c.PublicURL.Path != "/") {
		p.fail("SHELF_PUBLIC_URL must be an HTTPS origin when authentication is simple")
	}
	if downloadsOn && c.Proxy == nil {
		if c.Qobuz.UseProxy {
			p.fail("SHELF_QOBUZ_USE_PROXY is true but SHELF_PROXY_URL is empty")
		}
		if c.Telegram.UseProxy {
			p.fail("SHELF_TELEGRAM_USE_PROXY is true but SHELF_PROXY_URL is empty")
		}
	}
	if c.PlaylistDir != "" {
		reserved := []string{c.UploadDir, topSegment(c.Qobuz.Dir), topSegment(c.Apple.Dir)}
		if c.DownloadsEnabled && c.DevFakeSource {
			reserved = append(reserved, "fake")
		}
		fold := func(s string) string { return cases.Fold().String(norm.NFC.String(s)) }
		if pl := fold(c.PlaylistDir); slices.ContainsFunc(reserved, func(f string) bool { return pl == fold(f) }) {
			if _, set := lookup("SHELF_PLAYLIST_DIR"); set {
				p.fail("SHELF_PLAYLIST_DIR must differ from upload and source folders")
			}
			c.PlaylistDir = ""
		}
	}
	if c.UploadDir != "" {
		if top := topSegment(c.Qobuz.Dir); top != "" && strings.EqualFold(c.UploadDir, top) {
			p.fail("SHELF_UPLOAD_DIR: %q must not match SHELF_QOBUZ_DIR", c.UploadDir)
		}
		if top := topSegment(c.Apple.Dir); top != "" && strings.EqualFold(c.UploadDir, top) {
			p.fail("SHELF_UPLOAD_DIR: %q must not match SHELF_APPLE_DIR", c.UploadDir)
		}
	}
	if len(p.errs) > 0 {
		return nil, errors.Join(p.errs...)
	}
	return c, nil
}

func (c *Config) Warnings() []string {
	var w []string
	if c.PlaylistDir == "" {
		w = append(w, "Playlist folder access disabled because playlists is already in use. Set SHELF_PLAYLIST_DIR to another folder.")
	}
	if c.DownloadsEnabled && c.Telegram.Enabled() && len(c.Telegram.Users) == 0 {
		w = append(w, "SHELF_TELEGRAM_TOKEN is set but SHELF_TELEGRAM_USERS is empty: the bot answers nobody")
	}
	if c.Navidrome.Enabled() && (c.Navidrome.User == "" || c.Navidrome.Password == "") {
		w = append(w, "SHELF_NAVIDROME_USER or SHELF_NAVIDROME_PASSWORD is empty: Navidrome will refuse scans")
	}
	if c.DownloadsEnabled && c.Apple.Enabled() && c.Apple.WrapperToken == "" {
		w = append(w, "SHELF_WRAPPER_TOKEN is empty: the wrapper's control API will refuse sign-in and restart")
	}
	return w
}

type parser struct {
	lookup func(string) (string, bool)
	errs   []error
}

func (p *parser) fail(format string, a ...any) { p.errs = append(p.errs, fmt.Errorf(format, a...)) }

func (p *parser) str(name, def string) string {
	if v, ok := p.lookup(name); ok {
		return strings.TrimSpace(v)
	}
	return def
}

func (p *parser) required(name, def string) string {
	v := p.str(name, def)
	if v == "" {
		p.fail("%s is empty", name)
	}
	return v
}

func (p *parser) boolean(name string, def bool) bool {
	v := p.str(name, strconv.FormatBool(def))
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail("%s: %q is not true or false", name, v)
	}
	return b
}

// strictBool accepts only "true" or "false" so feature-switch typos fail fast.
func (p *parser) strictBool(name string, def bool) bool {
	switch v := p.str(name, strconv.FormatBool(def)); v {
	case "true":
		return true
	case "false":
		return false
	default:
		p.fail("%s: %q is not true or false", name, v)
		return def
	}
}

func positive[T ~int | ~int64](p *parser, name string, def T) T {
	v := p.str(name, strconv.FormatInt(int64(def), 10))
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 || int64(T(n)) != n {
		p.fail("%s: %q is not a whole number of 1 or more", name, v)
		return 0
	}
	return T(n)
}

func (p *parser) oneOf(name string, def int, allowed ...int) int {
	v := p.str(name, strconv.Itoa(def))
	n, err := strconv.Atoi(v)
	if err != nil || !slices.Contains(allowed, n) {
		p.fail("%s: %q is not one of %s", name, v, strings.Trim(fmt.Sprint(allowed), "[]"))
	}
	return n
}

func (p *parser) duration(name string, def time.Duration, pos bool) time.Duration {
	v := p.str(name, def.String())
	d, err := time.ParseDuration(v)
	switch {
	case err != nil:
		p.fail("%s: %q is not a duration such as 30s or 2h", name, v)
	case pos && d <= 0:
		p.fail("%s: %q must be above zero", name, v)
	case d < 0:
		p.fail("%s: %q must not be negative", name, v)
	}
	return d
}

// url returns nil for empty and never echoes a secret value (such as Proxy).
func (p *parser) url(name, def string, secret bool, schemes ...string) *url.URL {
	v := p.str(name, def)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || !slices.Contains(schemes, u.Scheme) || u.Host == "" {
		shown := strconv.Quote(v)
		if secret {
			shown = "the value"
		}
		p.fail("%s: %s is not a URL starting with %s://", name, shown, strings.Join(schemes, ":// or "))
		return nil
	}
	return u
}

func (p *parser) reqURL(name, def string) *url.URL {
	if p.str(name, def) == "" {
		p.fail("%s is empty", name)
		return nil
	}
	return p.url(name, def, false, "http", "https")
}

func (p *parser) folder(name, def string) string {
	v := p.required(name, def)
	if v != "" && !filepath.IsLocal(v) {
		p.fail("%s: %q must be a relative path inside the music folder", name, v)
	}
	return filepath.Clean(v)
}

func (p *parser) optFolder(name, def string) string {
	if v := p.str(name, def); v != "" && filepath.IsLocal(v) {
		return filepath.Clean(v)
	}
	return def
}

func (p *parser) singleFolder(name, def string) string {
	v := p.required(name, def)
	if v == "" {
		return ""
	}
	v = strings.TrimRight(v, "/")
	if v == "" || v == "." || v == ".." || strings.HasPrefix(v, ".") ||
		strings.ContainsAny(v, `/\`) || !filepath.IsLocal(v) || hasControl(v) || isSystemDir(v) {
		p.fail("%s: %q must be a single folder name inside the music folder", name, v)
		return ""
	}
	return v
}

func topSegment(rel string) string {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "" || rel == "." {
		return ""
	}
	seg, _, _ := strings.Cut(rel, "/")
	return seg
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isSystemDir(name string) bool {
	switch strings.ToLower(name) {
	case "$recycle.bin", "#snapshot", "@recycle", "@eadir", "@recently-snapshot", "lost+found":
		return true
	}
	return false
}

func (p *parser) timeZone(name, def string) *time.Location {
	v := p.required(name, def)
	if v == "" {
		return nil
	}
	loc, err := time.LoadLocation(v)
	if err != nil {
		p.fail("%s: unknown time zone %q", name, v)
	}
	return loc
}

func (p *parser) userIDs(name string) []int64 {
	var ids []int64
	for item := range strings.SplitSeq(p.str(name, ""), ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		if id, err := strconv.ParseInt(item, 10, 64); err != nil || id <= 0 {
			p.fail("%s: %q is not a Telegram user ID", name, item)
		} else {
			ids = append(ids, id)
		}
	}
	return ids
}

func (p *parser) ipHeader(name, def string) string {
	switch v := strings.ToLower(p.str(name, def)); v {
	case IPHeaderXFF, IPHeaderRealIP, IPHeaderNone:
		return v
	default:
		p.fail("%s: %q is not one of %s, %s, %s", name, v, IPHeaderXFF, IPHeaderRealIP, IPHeaderNone)
		return def
	}
}

func (p *parser) level(name, def string) slog.Level {
	v := p.str(name, def)
	switch strings.ToLower(v) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		p.fail("%s: %q is not one of debug, info, warn, error", name, v)
		return slog.LevelInfo
	}
}
