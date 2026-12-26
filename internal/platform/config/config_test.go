package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestConfigDefaultsAndParsing(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DataDir != "/data" || c.MusicDir != "/music" || c.UploadDir != "uploads" || c.HTTPAddr != ":8080" || c.IPHeader != IPHeaderXFF ||
		c.DatabasePath() != "/data/shelf.db" || c.PublicURL != nil || c.Proxy != nil || c.TZ.String() != "UTC" ||
		c.AuthProvider != "none" || !c.AuthSetupUI || c.AgentEnabled || c.DownloadsEnabled || c.DevFakeSource ||
		c.LogLevel != slog.LevelInfo || c.AgentLimits != DefaultAgentLimits() {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.Qobuz.Enabled() || c.Qobuz.Dir != "qobuz" || c.Qobuz.Quality != 27 || !c.Qobuz.Fallback || c.Qobuz.Workers != 3 ||
		c.Apple.Enabled() || c.Apple.AMDLConfig != "" || c.Apple.Dir != "apple-music" || c.Apple.WrapperURL != nil ||
		!c.Navidrome.Enabled() || c.Navidrome.URL.String() != "http://navidrome:4533" || c.Navidrome.ScanDelay != 30*time.Second ||
		c.Telegram.Enabled() || len(c.Telegram.Users) != 0 {
		t.Fatalf("unexpected subsystem defaults")
	}

	on, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true"}))
	if err != nil || !on.Apple.Enabled() || on.Apple.AMDLConfig != "/config/amdl.yaml" ||
		on.Apple.WrapperURL.String() != "http://shelf-wrapper:12340" || on.Apple.WrapperControlURL.String() != "http://shelf-wrapper:12341" {
		t.Fatalf("downloads-on defaults: %+v %v", on, err)
	}

	off, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_AMDL_CONFIG": "", "SHELF_NAVIDROME_URL": " "}))
	if err != nil || off.Apple.Enabled() || off.Navidrome.Enabled() {
		t.Fatalf("empty disable failed: %v", err)
	}

	parsed, err := Load(env(map[string]string{
		"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_PUBLIC_URL": "https://shelf.example.com", "SHELF_UPLOAD_DIR": "incoming/",
		"SHELF_PROXY_URL": "socks5h://proxy:1080", "SHELF_QOBUZ_TOKEN": "tok", "SHELF_QOBUZ_DIR": "music/qobuz/",
		"SHELF_QOBUZ_QUALITY": "6", "SHELF_QOBUZ_FALLBACK": "false", "SHELF_QOBUZ_DELAY": "1s", "SHELF_QOBUZ_USE_PROXY": "true",
		"SHELF_TELEGRAM_USERS": " 101, 202,,303 ", "SHELF_TELEGRAM_USE_PROXY": "1", "SHELF_TIMEZONE": "UTC",
		"SHELF_LOG_LEVEL": "DEBUG", "SHELF_AGENT_ENABLED": "true", "SHELF_AUTH_SETUP_UI": "false",
	}))
	if err != nil || parsed.PublicURL.Host != "shelf.example.com" || parsed.Proxy.Scheme != "socks5h" ||
		!parsed.Qobuz.Enabled() || parsed.Qobuz.Token.Reveal() != "tok" || parsed.Qobuz.Dir != "music/qobuz" || parsed.UploadDir != "incoming" ||
		parsed.Qobuz.Quality != 6 || parsed.Qobuz.Fallback || parsed.Qobuz.Delay != time.Second || !parsed.Qobuz.UseProxy ||
		!slices.Equal(parsed.Telegram.Users, []int64{101, 202, 303}) || !parsed.Telegram.UseProxy ||
		parsed.LogLevel != slog.LevelDebug || !parsed.AgentEnabled || parsed.AuthSetupUI {
		t.Fatalf("parsed mismatch: %v", err)
	}

	for _, v := range []string{"x-real-ip", "X-Real-IP", " none ", "x-forwarded-for"} {
		if c, err := Load(env(map[string]string{"SHELF_IP_HEADER": v})); err != nil || c.IPHeader != strings.ToLower(strings.TrimSpace(v)) {
			t.Fatalf("IPHeader %q: %v %v", v, c, err)
		}
	}
}

func TestConfigValidationAndIgnoredFlags(t *testing.T) {
	// Reports all errors at once.
	_, err := Load(env(map[string]string{
		"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_TIMEZONE": "Mars/Olympus", "SHELF_LOG_LEVEL": "loud",
		"SHELF_QOBUZ_WORKERS": "0", "SHELF_TELEGRAM_USERS": "1, bob", "SHELF_HTTP_ADDR": "",
		"SHELF_QOBUZ_USE_PROXY": "true", "SHELF_TELEGRAM_USE_PROXY": "true",
	}))
	for _, want := range []string{"SHELF_TIMEZONE", "SHELF_LOG_LEVEL", "SHELF_QOBUZ_WORKERS", `"bob"`, "SHELF_HTTP_ADDR is empty", "SHELF_QOBUZ_USE_PROXY", "SHELF_TELEGRAM_USE_PROXY"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s in %v", want, err)
		}
	}

	for _, tc := range []struct{ name, value string }{
		{"SHELF_QOBUZ_DELAY", "soon"}, {"SHELF_QOBUZ_DELAY", "-1s"}, {"SHELF_AMDL_TIMEOUT", "0s"},
		{"SHELF_NAVIDROME_SCAN_DELAY", "30"}, {"SHELF_QOBUZ_FALLBACK", "maybe"}, {"SHELF_DEV_FAKE_SOURCE", "yes"},
		{"SHELF_AGENT_ENABLED", "1"}, {"SHELF_AGENT_ENABLED", "TRUE"}, {"SHELF_AGENT_ENABLED", ""},
		{"SHELF_DOWNLOADS_ENABLED", "1"}, {"SHELF_DOWNLOADS_ENABLED", "TRUE"}, {"SHELF_DOWNLOADS_ENABLED", ""},
		{"SHELF_AUTH_SETUP_UI", "maybe"}, {"SHELF_QOBUZ_WORKERS", "three"}, {"SHELF_QOBUZ_QUALITY", "28"},
		{"SHELF_QOBUZ_QUALITY", "27.0"}, {"SHELF_TELEGRAM_USERS", "-5"}, {"SHELF_PUBLIC_URL", "shelf.example.com"},
		{"SHELF_PUBLIC_URL", "ftp://shelf.example.com"}, {"SHELF_WRAPPER_URL", "http://"},
		{"SHELF_WRAPPER_CONTROL_URL", ""}, {"SHELF_NAVIDROME_URL", "navidrome:4533"}, {"SHELF_PROXY_URL", "ftp://proxy:21"},
		{"SHELF_TIMEZONE", "Europe/Atlantis"}, {"SHELF_TIMEZONE", ""}, {"SHELF_QOBUZ_DIR", "../elsewhere"},
		{"SHELF_APPLE_DIR", "/music/apple"}, {"SHELF_DATA_DIR", " "}, {"SHELF_IP_HEADER", "forwarded"}, {"SHELF_IP_HEADER", ""},
		{"SHELF_UPLOAD_DIR", ""}, {"SHELF_UPLOAD_DIR", "."}, {"SHELF_UPLOAD_DIR", ".."}, {"SHELF_UPLOAD_DIR", ".hidden"},
		{"SHELF_UPLOAD_DIR", "a/b"}, {"SHELF_UPLOAD_DIR", `a\b`}, {"SHELF_UPLOAD_DIR", "/abs"}, {"SHELF_UPLOAD_DIR", "qobuz"},
		{"SHELF_UPLOAD_DIR", "Apple-Music"}, {"SHELF_UPLOAD_DIR", "@eaDir"}, {"SHELF_UPLOAD_DIR", "@Recently-Snapshot"}, {"SHELF_UPLOAD_DIR", "bad\x00name"},
	} {
		if _, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", tc.name: tc.value})); err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%s=%q: err=%v", tc.name, tc.value, err)
		}
	}

	// Download-only vars ignored when disabled; valid dirs kept, invalid fall back.
	c, err := Load(env(map[string]string{
		"SHELF_PROXY_URL": "ftp://proxy:21", "SHELF_QOBUZ_TOKEN": "tok", "SHELF_QOBUZ_WORKERS": "0",
		"SHELF_QOBUZ_USE_PROXY": "true", "SHELF_QOBUZ_DIR": "../elsewhere", "SHELF_AMDL_TIMEOUT": "0s",
		"SHELF_APPLE_DIR": "/music/apple", "SHELF_WRAPPER_URL": "http://", "SHELF_WRAPPER_CONTROL_URL": "",
		"SHELF_TELEGRAM_TOKEN": "123:abc", "SHELF_TELEGRAM_USERS": "not-an-id", "SHELF_TELEGRAM_USE_PROXY": "true",
		"SHELF_DEV_FAKE_SOURCE": "yes",
	}))
	if err != nil || c.DownloadsEnabled || c.Proxy != nil || c.Qobuz.Enabled() || c.Apple.Enabled() || c.Telegram.Enabled() ||
		c.DevFakeSource || c.Qobuz.Dir != "qobuz" || c.Apple.Dir != "apple-music" {
		t.Fatalf("disabled downloads failed: %v", err)
	}
	if custom, err := Load(env(map[string]string{"SHELF_QOBUZ_DIR": "imports/qobuz/", "SHELF_APPLE_DIR": "imports/apple/"})); err != nil || custom.Qobuz.Dir != "imports/qobuz" || custom.Apple.Dir != "imports/apple" {
		t.Fatalf("custom dirs while off: %v", err)
	}

	// Auth config rules.
	for _, vars := range []map[string]string{
		{"SHELF_AUTH_PROVIDER": ""}, {"SHELF_AUTH_PROVIDER": "other"}, {"SHELF_AUTH_PROVIDER": "simple"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "http://localhost:8080"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://user:pass@shelf.example.com"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://shelf.example.com/path"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://shelf.example.com?extra=1"},
	} {
		if _, err := Load(env(vars)); err == nil {
			t.Errorf("accepted invalid auth %v", vars)
		}
	}
	if c, err := Load(env(map[string]string{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://shelf.example.com"})); err != nil || c.AuthProvider != "simple" {
		t.Fatalf("valid simple auth: %v", err)
	}
}

func TestConfigWarningsAndSecrets(t *testing.T) {
	hasWarn := func(m map[string]string, sub string) bool {
		c, err := Load(env(m))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(strings.Join(c.Warnings(), "\n"), sub)
	}
	if hasWarn(map[string]string{"SHELF_TELEGRAM_TOKEN": "123:abc"}, "SHELF_TELEGRAM_USERS") ||
		!hasWarn(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_TELEGRAM_TOKEN": "123:abc"}, "SHELF_TELEGRAM_USERS") ||
		hasWarn(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_TELEGRAM_TOKEN": "123:abc", "SHELF_TELEGRAM_USERS": "42"}, "SHELF_TELEGRAM_USERS") ||
		!hasWarn(nil, "SHELF_NAVIDROME_PASSWORD") || hasWarn(nil, "SHELF_WRAPPER_TOKEN") ||
		!hasWarn(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true"}, "SHELF_WRAPPER_TOKEN") ||
		hasWarn(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_AMDL_CONFIG": "", "SHELF_NAVIDROME_URL": ""}, "SHELF_") {
		t.Fatal("unexpected warning state")
	}

	secrets := map[string]string{
		"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_QOBUZ_TOKEN": "qobuz-s3cret", "SHELF_TELEGRAM_TOKEN": "telegram-s3cret",
		"SHELF_NAVIDROME_PASSWORD": "navidrome-s3cret", "SHELF_WRAPPER_TOKEN": "wrapper-s3cret",
		"SHELF_PROXY_URL": "http://user:proxy-s3cret@proxy:3128",
	}
	c, err := Load(env(secrets))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		fmt.Fprintf(&out, verb+"\n", c)
		fmt.Fprintf(&out, verb+"\n", *c)
		fmt.Fprintf(&out, verb+"\n", struct{ Cfg *Config }{c})
		fmt.Fprintf(&out, verb+"\n", c.Qobuz)
		fmt.Fprintf(&out, verb+"\n", c.Telegram.Token)
	}
	fmt.Fprintln(&out, c.Qobuz.Token, c.Apple, c.Navidrome)
	slog.New(slog.NewJSONHandler(&out, nil)).Info("start", "cfg", c, "qobuz", c.Qobuz, "token", c.Qobuz.Token)
	slog.New(slog.NewTextHandler(&out, nil)).Info("start", "cfg", *c, "telegram", c.Telegram)
	b, _ := json.Marshal(c)
	out.Write(b)
	for _, s := range []string{"qobuz-s3cret", "telegram-s3cret", "navidrome-s3cret", "wrapper-s3cret", "proxy-s3cret"} {
		if strings.Contains(out.String(), s) {
			t.Errorf("secret %s leaked", s)
		}
	}
	if _, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_PROXY_URL": "ftp://user:proxy-s3cret@proxy:21"})); err == nil || strings.Contains(err.Error(), "proxy-s3cret") {
		t.Fatalf("proxy error leaked or passed: %v", err)
	}
}

func TestAgentLimits(t *testing.T) {
	vars := map[string]string{
		"SHELF_AGENT_ENABLED": "true", "SHELF_AGENT_DAILY_PROPOSALS": "17",
		"SHELF_AGENT_DAILY_LOOKUPS": "11", "SHELF_AGENT_MAX_PENDING": "20", "SHELF_AGENT_RATE_LIMIT": "36",
	}
	c, err := Load(env(vars))
	if err != nil || c.AgentLimits != (AgentLimits{17, 11, 20, 36}) {
		t.Fatalf("AgentLimits = %+v, %v", c, err)
	}
	off, err := Load(env(map[string]string{"SHELF_AGENT_DAILY_PROPOSALS": "0", "SHELF_AGENT_RATE_LIMIT": "0"}))
	if err != nil || off.AgentLimits != DefaultAgentLimits() {
		t.Fatalf("off limits = %+v, %v", off, err)
	}
	for _, k := range []string{"SHELF_AGENT_DAILY_PROPOSALS", "SHELF_AGENT_DAILY_LOOKUPS", "SHELF_AGENT_MAX_PENDING", "SHELF_AGENT_RATE_LIMIT"} {
		for _, bad := range []string{"0", "-1", "", "abc", "9223372036854775808"} {
			if _, err := Load(env(map[string]string{"SHELF_AGENT_ENABLED": "true", k: bad})); err == nil || !strings.Contains(err.Error(), k) {
				t.Errorf("%s=%q: err=%v", k, bad, err)
			}
		}
	}
	def := DefaultAgentLimits()
	def.DailyProposals = 5
	if got := (AgentLimits{DailyProposals: 5, RateLimit: -2}).WithDefaults(); got != def {
		t.Fatalf("WithDefaults = %+v, want %+v", got, def)
	}
}

func TestPlaylistFolder(t *testing.T) {
	if _, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_DEV_FAKE_SOURCE": "true", "SHELF_PLAYLIST_DIR": "Fake"})); err == nil {
		t.Fatal("fake source collision")
	}
	if c, err := Load(env(nil)); err != nil || c.PlaylistDir != "playlists" {
		t.Fatal(c, err)
	}
	for _, key := range []string{"SHELF_UPLOAD_DIR", "SHELF_APPLE_DIR", "SHELF_QOBUZ_DIR"} {
		m := map[string]string{key: "PlayLists"}
		if key != "SHELF_UPLOAD_DIR" {
			m[key] += "/child"
		}
		if c, err := Load(env(m)); err != nil || c.PlaylistDir != "" || !strings.Contains(strings.Join(c.Warnings(), " "), "SHELF_PLAYLIST_DIR") {
			t.Fatal(key, c, err)
		}
		m["SHELF_PLAYLIST_DIR"] = "playlists"
		if _, err := Load(env(m)); err == nil {
			t.Fatal(key)
		}
	}
	for _, name := range []string{"", "..", ".secret", "a/b", "uploads", "qobuz", "apple-music"} {
		if _, err := Load(env(map[string]string{"SHELF_PLAYLIST_DIR": name})); err == nil {
			t.Fatal(name)
		}
	}
}
