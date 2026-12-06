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
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestConfigDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DataDir != "/data" || c.MusicDir != "/music" || c.HTTPAddr != ":8080" || c.IPHeader != IPHeaderXFF {
		t.Errorf("paths and address: %q %q %q %q", c.DataDir, c.MusicDir, c.HTTPAddr, c.IPHeader)
	}
	if c.DatabasePath() != "/data/shelf.db" {
		t.Errorf("DatabasePath = %s", c.DatabasePath())
	}
	if c.PublicURL != nil || c.Proxy != nil {
		t.Errorf("PublicURL %v, Proxy %v", c.PublicURL, c.Proxy)
	}
	if c.TZ.String() != "UTC" {
		t.Errorf("TZ = %s", c.TZ)
	}
	q := c.Qobuz
	if q.Enabled() || q.Dir != "qobuz" || q.Quality != 27 || !q.Fallback || q.Workers != 3 || q.Delay != 0 || q.UseProxy {
		t.Errorf("Qobuz = %+v", q)
	}
	a := c.Apple
	if a.Enabled() || a.AMDLConfig != "" || a.AMDLTimeout != 2*time.Hour || a.Dir != "apple-music" ||
		a.WrapperURL != nil || a.WrapperControlURL != nil || a.WrapperToken != "" {
		t.Errorf("Apple (downloads off) = %+v", a)
	}
	n := c.Navidrome
	if !n.Enabled() || n.URL.String() != "http://navidrome:4533" || n.User != "" || n.Password != "" || n.ScanDelay != 30*time.Second {
		t.Errorf("Navidrome = %+v", n)
	}
	tg := c.Telegram
	if tg.Enabled() || len(tg.Users) != 0 || tg.UseProxy {
		t.Errorf("Telegram = %+v", tg)
	}
	if c.AgentEnabled {
		t.Error("AgentEnabled is on by default")
	}
	if c.AgentLimits != DefaultAgentLimits() {
		t.Errorf("AgentLimits = %+v, want %+v", c.AgentLimits, DefaultAgentLimits())
	}
	if c.DownloadsEnabled {
		t.Error("DownloadsEnabled is on by default")
	}
	if c.DevFakeSource || c.LogLevel != slog.LevelInfo {
		t.Errorf("DevFakeSource %v, LogLevel %v", c.DevFakeSource, c.LogLevel)
	}

	on, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true"}))
	if err != nil {
		t.Fatalf("Load(downloads on): %v", err)
	}
	a = on.Apple
	if !a.Enabled() || a.AMDLConfig != "/config/amdl.yaml" || a.AMDLTimeout != 2*time.Hour || a.Dir != "apple-music" ||
		a.WrapperURL.String() != "http://shelf-wrapper:12340" ||
		a.WrapperControlURL.String() != "http://shelf-wrapper:12341" || a.WrapperToken != "" {
		t.Errorf("Apple (downloads on) = %+v", a)
	}
}

func TestConfigReportsEveryProblem(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SHELF_DOWNLOADS_ENABLED": "true",
		"SHELF_TIMEZONE":          "Mars/Olympus",
		"SHELF_LOG_LEVEL":         "loud",
		"SHELF_QOBUZ_WORKERS":     "0",
		"SHELF_TELEGRAM_USERS":    "1, bob",
		"SHELF_HTTP_ADDR":         "",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"SHELF_TIMEZONE", "SHELF_LOG_LEVEL", "SHELF_QOBUZ_WORKERS", `"bob"`, "SHELF_HTTP_ADDR is empty"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s:\n%v", want, err)
		}
	}
}

func TestConfigRejectsBadValues(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"SHELF_QOBUZ_DELAY", "soon"},
		{"SHELF_QOBUZ_DELAY", "-1s"},
		{"SHELF_AMDL_TIMEOUT", "0s"},
		{"SHELF_NAVIDROME_SCAN_DELAY", "30"},
		{"SHELF_QOBUZ_FALLBACK", "maybe"},
		{"SHELF_DEV_FAKE_SOURCE", "yes"},
		{"SHELF_AGENT_ENABLED", "1"},
		{"SHELF_AGENT_ENABLED", "TRUE"},
		{"SHELF_AGENT_ENABLED", ""},
		{"SHELF_DOWNLOADS_ENABLED", "1"},
		{"SHELF_DOWNLOADS_ENABLED", "TRUE"},
		{"SHELF_DOWNLOADS_ENABLED", ""},
		{"SHELF_QOBUZ_WORKERS", "three"},
		{"SHELF_QOBUZ_QUALITY", "28"},
		{"SHELF_QOBUZ_QUALITY", "27.0"},
		{"SHELF_TELEGRAM_USERS", "-5"},
		{"SHELF_PUBLIC_URL", "shelf.example.com"},
		{"SHELF_PUBLIC_URL", "ftp://shelf.example.com"},
		{"SHELF_WRAPPER_URL", "http://"},
		{"SHELF_WRAPPER_CONTROL_URL", ""},
		{"SHELF_NAVIDROME_URL", "navidrome:4533"},
		{"SHELF_PROXY_URL", "ftp://proxy:21"},
		{"SHELF_TIMEZONE", "Europe/Atlantis"},
		{"SHELF_TIMEZONE", ""},
		{"SHELF_QOBUZ_DIR", "../elsewhere"},
		{"SHELF_APPLE_DIR", "/music/apple"},
		{"SHELF_DATA_DIR", " "},
		{"SHELF_IP_HEADER", "forwarded"},
		{"SHELF_IP_HEADER", ""},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			vars := map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", tc.name: tc.value}
			_, err := Load(env(vars))
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestConfigIgnoresDownloadSettingsWhenDisabled(t *testing.T) {
	c, err := Load(env(map[string]string{
		"SHELF_PROXY_URL":           "ftp://proxy:21",
		"SHELF_QOBUZ_TOKEN":         "tok",
		"SHELF_QOBUZ_WORKERS":       "0",
		"SHELF_QOBUZ_USE_PROXY":     "true",
		"SHELF_QOBUZ_DIR":           "../elsewhere",
		"SHELF_AMDL_TIMEOUT":        "0s",
		"SHELF_APPLE_DIR":           "/music/apple",
		"SHELF_WRAPPER_URL":         "http://",
		"SHELF_WRAPPER_CONTROL_URL": "",
		"SHELF_TELEGRAM_TOKEN":      "123:abc",
		"SHELF_TELEGRAM_USERS":      "not-an-id",
		"SHELF_TELEGRAM_USE_PROXY":  "true",
		"SHELF_DEV_FAKE_SOURCE":     "yes",
	}))
	if err != nil {
		t.Fatalf("Load failed with downloads off: %v", err)
	}
	if c.DownloadsEnabled || c.Proxy != nil || c.Qobuz.Enabled() || c.Apple.Enabled() || c.Telegram.Enabled() || c.DevFakeSource {
		t.Fatalf("download parts enabled while off: proxy=%v qobuz=%v apple=%v tg=%v fake=%v",
			c.Proxy, c.Qobuz.Enabled(), c.Apple.Enabled(), c.Telegram.Enabled(), c.DevFakeSource)
	}
	if c.Qobuz.Dir != "qobuz" || c.Apple.Dir != "apple-music" {
		t.Fatalf("invalid dirs did not fall back to defaults: qobuz=%q apple=%q", c.Qobuz.Dir, c.Apple.Dir)
	}

	custom, err := Load(env(map[string]string{
		"SHELF_QOBUZ_DIR": "imports/qobuz/",
		"SHELF_APPLE_DIR": "imports/apple/",
	}))
	if err != nil {
		t.Fatalf("Load with custom dirs and downloads off: %v", err)
	}
	if custom.Qobuz.Dir != "imports/qobuz" || custom.Apple.Dir != "imports/apple" {
		t.Fatalf("custom dirs not preserved when downloads off: qobuz=%q apple=%q", custom.Qobuz.Dir, custom.Apple.Dir)
	}
}

func TestConfigEmptyTurnsPartsOff(t *testing.T) {
	c, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_AMDL_CONFIG": "", "SHELF_NAVIDROME_URL": " "}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Apple.Enabled() || c.Navidrome.Enabled() {
		t.Errorf("Apple %v, Navidrome %v", c.Apple.Enabled(), c.Navidrome.Enabled())
	}
}

func TestConfigParsesValues(t *testing.T) {
	c, err := Load(env(map[string]string{
		"SHELF_DOWNLOADS_ENABLED":  "true",
		"SHELF_PUBLIC_URL":         "https://shelf.example.com",
		"SHELF_PROXY_URL":          "socks5h://proxy:1080",
		"SHELF_QOBUZ_TOKEN":        "tok",
		"SHELF_QOBUZ_DIR":          "music/qobuz/",
		"SHELF_QOBUZ_QUALITY":      "6",
		"SHELF_QOBUZ_FALLBACK":     "false",
		"SHELF_QOBUZ_DELAY":        "1s",
		"SHELF_QOBUZ_USE_PROXY":    "true",
		"SHELF_TELEGRAM_USERS":     " 101, 202,,303 ",
		"SHELF_TELEGRAM_USE_PROXY": "1",
		"SHELF_TIMEZONE":           "UTC",
		"SHELF_LOG_LEVEL":          "DEBUG",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicURL.Host != "shelf.example.com" || c.Proxy.Scheme != "socks5h" {
		t.Errorf("PublicURL %v, Proxy %v", c.PublicURL, c.Proxy)
	}
	if !c.Qobuz.Enabled() || c.Qobuz.Token.Reveal() != "tok" || c.Qobuz.Dir != "music/qobuz" || c.Qobuz.Quality != 6 ||
		c.Qobuz.Fallback || c.Qobuz.Delay != time.Second || !c.Qobuz.UseProxy {
		t.Errorf("Qobuz = %+v", c.Qobuz)
	}
	if !slices.Equal(c.Telegram.Users, []int64{101, 202, 303}) || !c.Telegram.UseProxy {
		t.Errorf("Telegram = %+v", c.Telegram)
	}
	if c.TZ != time.UTC || c.LogLevel != slog.LevelDebug {
		t.Errorf("TZ %v, LogLevel %v", c.TZ, c.LogLevel)
	}
}

func TestConfigUseProxyNeedsAProxy(t *testing.T) {
	_, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_QOBUZ_USE_PROXY": "true", "SHELF_TELEGRAM_USE_PROXY": "true"}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"SHELF_QOBUZ_USE_PROXY", "SHELF_TELEGRAM_USE_PROXY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s:\n%v", want, err)
		}
	}
}

func TestConfigWarnsTelegramWithoutUsers(t *testing.T) {
	c, err := Load(env(map[string]string{"SHELF_TELEGRAM_TOKEN": "123:abc"}))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(c.Warnings(), func(w string) bool { return strings.Contains(w, "SHELF_TELEGRAM_USERS") }) {
		t.Errorf("warns with downloads off: %q", c.Warnings())
	}

	c, err = Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_TELEGRAM_TOKEN": "123:abc"}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(c.Warnings(), func(w string) bool { return strings.Contains(w, "SHELF_TELEGRAM_USERS") }) {
		t.Errorf("warnings = %q", c.Warnings())
	}

	c, err = Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_TELEGRAM_TOKEN": "123:abc", "SHELF_TELEGRAM_USERS": "42"}))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(c.Warnings(), func(w string) bool { return strings.Contains(w, "SHELF_TELEGRAM_USERS") }) {
		t.Errorf("warns with a user: %q", c.Warnings())
	}
}

func TestConfigWarnsMissingCredentials(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(c.Warnings(), "\n")
	if !strings.Contains(w, "SHELF_NAVIDROME_PASSWORD") {
		t.Errorf("warnings miss SHELF_NAVIDROME_PASSWORD:\n%s", w)
	}
	if strings.Contains(w, "SHELF_WRAPPER_TOKEN") {
		t.Errorf("warns about wrapper with downloads off:\n%s", w)
	}

	c, err = Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true"}))
	if err != nil {
		t.Fatal(err)
	}
	w = strings.Join(c.Warnings(), "\n")
	for _, want := range []string{"SHELF_NAVIDROME_PASSWORD", "SHELF_WRAPPER_TOKEN"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings miss %s:\n%s", want, w)
		}
	}

	c, err = Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_AMDL_CONFIG": "", "SHELF_NAVIDROME_URL": ""}))
	if err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 0 {
		t.Errorf("warnings for parts that are off: %q", w)
	}
}

func TestConfigHidesSecrets(t *testing.T) {
	secrets := map[string]string{
		"SHELF_DOWNLOADS_ENABLED":  "true",
		"SHELF_QOBUZ_TOKEN":        "qobuz-s3cret",
		"SHELF_TELEGRAM_TOKEN":     "telegram-s3cret",
		"SHELF_NAVIDROME_PASSWORD": "navidrome-s3cret",
		"SHELF_WRAPPER_TOKEN":      "wrapper-s3cret",
		"SHELF_PROXY_URL":          "http://user:proxy-s3cret@proxy:3128",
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
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(b)

	for name, v := range secrets {
		if name == "SHELF_DOWNLOADS_ENABLED" {
			continue
		}
		secret := v
		if name == "SHELF_PROXY_URL" {
			secret = "proxy-s3cret"
		}
		if strings.Contains(out.String(), secret) {
			t.Errorf("%s leaked:\n%s", name, out.String())
		}
	}
	if c.Qobuz.Token.Reveal() != "qobuz-s3cret" {
		t.Error("Reveal lost the value")
	}
}

func TestConfigErrorsHideTheProxyURL(t *testing.T) {
	_, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_PROXY_URL": "ftp://user:proxy-s3cret@proxy:21"}))
	if err == nil || strings.Contains(err.Error(), "proxy-s3cret") {
		t.Fatalf("err = %v", err)
	}
}

func TestAuthConfiguration(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.AuthProvider != "none" {
		t.Fatal(c, err)
	}
	for _, vars := range []map[string]string{
		{"SHELF_AUTH_PROVIDER": ""}, {"SHELF_AUTH_PROVIDER": "other"},
		{"SHELF_AUTH_PROVIDER": "simple"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "http://localhost:8080"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://user:pass@shelf.example.com"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://shelf.example.com/path"},
		{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://shelf.example.com?extra=1"},
	} {
		if _, err := Load(env(vars)); err == nil {
			t.Fatalf("accepted invalid auth config %v", vars)
		}
	}
	c, err = Load(env(map[string]string{"SHELF_AUTH_PROVIDER": "simple", "SHELF_PUBLIC_URL": "https://shelf.example.com"}))
	if err != nil || c.AuthProvider != "simple" {
		t.Fatal(c, err)
	}
}

func TestAgentEnabled(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "false": false} {
		c, err := Load(env(map[string]string{"SHELF_AGENT_ENABLED": v}))
		if err != nil || c.AgentEnabled != want {
			t.Fatalf("%s: %v %v", v, c, err)
		}
	}
}

func TestDownloadsEnabled(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "false": false} {
		c, err := Load(env(map[string]string{"SHELF_DOWNLOADS_ENABLED": v}))
		if err != nil || c.DownloadsEnabled != want {
			t.Fatalf("%s: %v %v", v, c, err)
		}
	}
}

func TestAuthSetupUI(t *testing.T) {
	for _, tc := range []struct {
		value         string
		want, invalid bool
	}{
		{"", true, false}, {"false", false, false}, {"maybe", false, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			values := map[string]string{}
			if tc.value != "" {
				values["SHELF_AUTH_SETUP_UI"] = tc.value
			}
			c, err := Load(env(values))
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "SHELF_AUTH_SETUP_UI") {
					t.Fatalf("expected config error, got %v", err)
				}
			} else if err != nil || c.AuthSetupUI != tc.want {
				t.Fatalf("AuthSetupUI=%v, error=%v", c.AuthSetupUI, err)
			}
		})
	}
}

func TestIPHeader(t *testing.T) {
	for _, v := range []string{"x-real-ip", "X-Real-IP", " none ", "x-forwarded-for"} {
		c, err := Load(env(map[string]string{"SHELF_IP_HEADER": v}))
		if err != nil || c.IPHeader != strings.ToLower(strings.TrimSpace(v)) {
			t.Fatalf("%q: IPHeader=%q err=%v", v, c.IPHeader, err)
		}
	}
}

func TestAgentLimits(t *testing.T) {
	allVars := map[string]string{
		"SHELF_AGENT_ENABLED":                "true",
		"SHELF_AGENT_DAILY_LOOKUPS":          "11",
		"SHELF_AGENT_DAILY_RUNS":             "12",
		"SHELF_AGENT_DAILY_COMMENTS":         "13",
		"SHELF_AGENT_DAILY_OFFERS":           "14",
		"SHELF_AGENT_DAILY_UPLOADS":          "15",
		"SHELF_AGENT_DAILY_UPLOAD_BYTES":     "16",
		"SHELF_AGENT_DAILY_PROPOSALS":        "17",
		"SHELF_AGENT_DAILY_REVISIONS":        "18",
		"SHELF_AGENT_DAILY_MEMORY":           "19",
		"SHELF_AGENT_PENDING_PER_CONNECTION": "20",
		"SHELF_AGENT_PENDING_TOTAL":          "21",
		"SHELF_AGENT_MAX_OPS":                "22",
		"SHELF_AGENT_MAX_EDITS":              "23",
		"SHELF_AGENT_MAX_VALUES":             "24",
		"SHELF_AGENT_MAX_VALUE_LEN":          "25",
		"SHELF_AGENT_MAX_LYRICS_LEN":         "26",
		"SHELF_AGENT_MAX_EVIDENCE":           "27",
		"SHELF_AGENT_MAX_REQUIRES":           "28",
		"SHELF_AGENT_MAX_TITLE":              "29",
		"SHELF_AGENT_MAX_REASON":             "30",
		"SHELF_AGENT_MAX_UNCERTAINTIES":      "31",
		"SHELF_AGENT_MAX_BODY":               "32",
		"SHELF_AGENT_MAX_GROUP":              "33",
		"SHELF_AGENT_MAX_CLIENT":             "34",
		"SHELF_AGENT_MAX_ALBUMS_PAGE":        "35",
		"SHELF_AGENT_RATE_LIMIT":             "36",
		"SHELF_AGENT_RATE_BURST":             "37",
		"SHELF_AGENT_PROPOSAL_BODY_LIMIT":    "38",
	}
	c, err := Load(env(allVars))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := AgentLimits{
		DailyLookups:         11,
		DailyRuns:            12,
		DailyComments:        13,
		DailyOffers:          14,
		DailyUploads:         15,
		DailyUploadBytes:     16,
		DailyProposals:       17,
		DailyRevisions:       18,
		DailyMemory:          19,
		PendingPerConnection: 20,
		PendingTotal:         21,
		MaxOps:               22,
		MaxEdits:             23,
		MaxValues:            24,
		MaxValueLen:          25,
		MaxLyricsLen:         26,
		MaxEvidence:          27,
		MaxRequires:          28,
		MaxTitle:             29,
		MaxReason:            30,
		MaxUncertainties:     31,
		MaxBody:              32,
		MaxGroup:             33,
		MaxClient:            34,
		MaxAlbumsPage:        35,
		RateLimit:            36,
		RateBurst:            37,
		ProposalBodyLimit:    38,
	}
	if c.AgentLimits != want {
		t.Fatalf("AgentLimits = %+v, want %+v", c.AgentLimits, want)
	}

	// Invalid values are ignored while SHELF_AGENT_ENABLED is false.
	badWhileOff := map[string]string{}
	for k := range allVars {
		if k != "SHELF_AGENT_ENABLED" {
			badWhileOff[k] = "0"
		}
	}
	off, err := Load(env(badWhileOff))
	if err != nil {
		t.Fatalf("Load with agents off failed: %v", err)
	}
	if off.AgentLimits != DefaultAgentLimits() {
		t.Fatalf("AgentLimits with agents off = %+v, want defaults", off.AgentLimits)
	}

	// Every limit variable fails validation on 0, negative, empty, non-integer,
	// or int64-overflow values when SHELF_AGENT_ENABLED is true.
	for k := range allVars {
		if k == "SHELF_AGENT_ENABLED" {
			continue
		}
		for _, bad := range []string{"0", "-1", "", "abc", "9223372036854775808"} {
			_, err := Load(env(map[string]string{"SHELF_AGENT_ENABLED": "true", k: bad}))
			if err == nil || !strings.Contains(err.Error(), k) {
				t.Fatalf("%s=%q: err = %v", k, bad, err)
			}
		}
	}

	// WithDefaults preserves positive overrides and fills zero/negative fields.
	partial := AgentLimits{DailyProposals: 5, RateBurst: -2}.WithDefaults()
	def := DefaultAgentLimits()
	def.DailyProposals = 5
	if partial != def {
		t.Fatalf("WithDefaults = %+v, want %+v", partial, def)
	}
}
