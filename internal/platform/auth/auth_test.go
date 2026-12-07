package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/httpx"
	"github.com/tikhonp/shelf/internal/platform/identity"
)

const (
	testPassword = "a sufficiently long password"
	testOrigin   = "https://shelf.example.com"
)

var (
	bg        = context.Background()
	testArgon = argonConfig{time: 1, mem: 64, params: "m=64,t=1,p=1"}
)

type rig struct {
	s *Service
	e *echo.Echo
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	s, err := New(dbtest.Open(t), true, testOrigin)
	must(t, err)
	s.argon = testArgon
	e := httpx.New(httpx.Options{Log: dbtest.Discard})
	e.Use(s.Middleware)
	api := e.Group("/api")
	s.Routes(api)
	api.GET("/secret", func(c *echo.Context) error { return c.JSON(200, identity.From(c.Request().Context())) })
	api.POST("/secret", func(c *echo.Context) error { return c.JSON(200, true) })
	api.GET("/cover", func(c *echo.Context) error {
		c.Response().Header().Set("Cache-Control", "private, max-age=86400")
		return c.String(200, "image")
	})
	return &rig{s, e}
}

func (r *rig) request(t *testing.T, method, path string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var b bytes.Buffer
	if body != nil {
		must(t, json.NewEncoder(&b).Encode(body))
	}
	req := httptest.NewRequest(method, path, &b)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	r.e.ServeHTTP(rec, req)
	return rec
}

func cookie(t *testing.T, r *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range r.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("cookie %s missing: %d %s", name, r.Code, r.Body)
	return nil
}

func requireStatus(t *testing.T, r *httptest.ResponseRecorder, status int) {
	t.Helper()
	if r.Code != status {
		t.Fatalf("status %d, want %d: %s", r.Code, status, r.Body)
	}
}

func (r *rig) add(t *testing.T, name string) { t.Helper(); must(t, r.s.Add(bg, name, testPassword)) }

func (r *rig) login(t *testing.T, name string) *http.Cookie {
	t.Helper()
	res := r.request(t, "POST", "/api/auth/login", map[string]string{"username": name, "password": testPassword})
	requireStatus(t, res, 200)
	return cookie(t, res, cookieName)
}

func TestAccountsAreCaseSensitiveAndDoNotOverwrite(t *testing.T) {
	r := newRig(t)
	r.add(t, "Alice")
	r.add(t, "alice")
	if err := r.s.Add(bg, "Alice", testPassword); err == nil {
		t.Fatal("duplicate accepted")
	}
	for _, name := range []string{"Alice", "alice"} {
		res := r.request(t, "GET", "/api/secret", nil, r.login(t, name))
		requireStatus(t, res, 200)
		if !strings.Contains(res.Body.String(), name) {
			t.Fatal(res.Body)
		}
	}
	requireStatus(t, r.request(t, "POST", "/api/auth/login", map[string]string{"username": "ALICE", "password": testPassword}), 401)
	for _, name := range []string{"", "bad name", "é", strings.Repeat("a", 33)} {
		if err := r.s.Add(bg, name, testPassword); err == nil {
			t.Fatalf("invalid name %q", name)
		}
	}
}

func TestPasswordBoundsAndProductionArgon2(t *testing.T) {
	for _, p := range []string{"", strings.Repeat("a", 7), strings.Repeat("é", 7), strings.Repeat("a", 129), strings.Repeat("é", 129), string([]byte{0xff})} {
		if _, err := testArgon.hash(p); err == nil {
			t.Fatal("invalid password accepted")
		}
	}
	// Verify production Argon2id parameters once, then test exact bytes with fast params.
	ph, err := prodArgon.hash("12345678")
	must(t, err)
	if !strings.HasPrefix(ph, "$argon2id$v=19$m=65536,t=3,p=1$") || !prodArgon.matches(ph, "12345678") || prodArgon.matches(ph, "wrongpass") {
		t.Fatalf("prod argon2 hash failed: %q", ph)
	}
	for _, p := range []string{strings.Repeat("é", 8), strings.Repeat("é", 128)} {
		h, err := testArgon.hash(p)
		must(t, err)
		if !testArgon.matches(h, p) {
			t.Fatal("valid password did not match")
		}
	}
	p := "  exact spaces and Unicode é  "
	h, err := testArgon.hash(p)
	must(t, err)
	if !testArgon.matches(h, p) || testArgon.matches(h, strings.TrimSpace(p)) || testArgon.matches(h, "  exact spaces and Unicode e\u0301  ") {
		t.Fatal("password normalized")
	}
}

func TestSessionsRestartResetExpiryAndNone(t *testing.T) {
	r := newRig(t)
	r.add(t, "Alice")
	c := r.login(t, "Alice")
	if !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 2592000 {
		t.Fatalf("cookie %+v", c)
	}
	var stored string
	must(t, r.s.DB.R.GetContext(bg, &stored, `SELECT token_hash FROM account_sessions`))
	if stored == c.Value {
		t.Fatal("raw token stored")
	}
	s2, err := New(r.s.DB, true, testOrigin)
	must(t, err)
	if _, err := s2.lookupSession(bg, tokenHash(c.Value)); err != nil {
		t.Fatal("restart lost session", err)
	}
	none, _ := New(r.s.DB, false, "")
	if _, err := none.List(bg); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.lookupSession(bg, stored); err != nil {
		t.Fatal("manage-like open revoked session")
	}
	must(t, r.s.Reset(bg, "Alice", "another sufficiently long password", false))
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, c), 401)
	res := r.request(t, "POST", "/api/auth/login", map[string]string{"username": "Alice", "password": "another sufficiently long password"})
	requireStatus(t, res, 200)
	c = cookie(t, res, cookieName)
	r.s.now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, c), 401)
	if n, err := none.StartServe(bg); err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	if rows, err := none.List(bg); err != nil || len(rows) != 1 {
		t.Fatal("purge deleted accounts", err)
	}
}

func TestGenerationRejectsCheckedPasswordAfterResetOrDeletion(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(map[bool]string{false: "reset", true: "delete"}[remove], func(t *testing.T) {
			r := newRig(t)
			r.add(t, "Alice")
			a, err := r.s.checkPassword(bg, "Alice", testPassword)
			must(t, err)
			if remove {
				must(t, r.s.Delete(bg, "Alice"))
			} else {
				must(t, r.s.Reset(bg, "Alice", "new sufficiently long password", false))
			}
			err = r.s.DB.Write(bg, func(tx *sqlx.Tx) error { return r.s.createSession(bg, tx, a, randomToken()) })
			if !errors.Is(err, ErrCredentials) {
				t.Fatalf("stale sign-in accepted: %v", err)
			}
		})
	}
}

func TestAuthProtectionCacheAndAgentBearer(t *testing.T) {
	r := newRig(t)
	for _, path := range []string{"/api/secret", "/api/version", "/api/events", "/api/library/tracks/1/audio", "/api/downloads/1/log"} {
		res := r.request(t, "GET", path, nil)
		requireStatus(t, res, 401)
		if res.Header().Get("WWW-Authenticate") != "" {
			t.Fatal("basic auth challenge")
		}
	}
	res := r.request(t, "GET", "/api/auth", nil)
	requireStatus(t, res, 200)
	if !strings.Contains(res.Body.String(), `"setup_needed":true`) {
		t.Fatal(res.Body)
	}
	r.add(t, "Alice")
	c := r.login(t, "Alice")
	if got := r.request(t, "GET", "/api/cover", nil, c).Header().Get("Cache-Control"); got != "private, max-age=86400" {
		t.Fatal(got)
	}
	req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	r.e.ServeHTTP(rec, req)
	requireStatus(t, rec, 403)
	r.s.Enabled = false
	res = r.request(t, "GET", "/api/secret", nil, c)
	requireStatus(t, res, 200)
	if !strings.Contains(res.Body.String(), "Anonymous") {
		t.Fatal(res.Body)
	}
	requireStatus(t, r.request(t, "POST", "/api/auth/login", map[string]string{}), 404)

	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "bearer-simple", false: "bearer-none"}[enabled], func(t *testing.T) {
			r := newRig(t)
			r.s.Enabled = enabled
			ok := func(c *echo.Context) error {
				return c.JSON(200, map[string]any{"author": identity.From(c.Request().Context()), "session": current(c).ID})
			}
			r.e.POST("/api/library/albums/:id/save", ok)
			r.e.GET("/api/inbox", ok)
			r.e.POST("/api/agent/v1/runs", ok)
			var cookies []*http.Cookie
			if enabled {
				r.add(t, "Alice")
				cookies = append(cookies, r.login(t, "Alice"))
			}
			send := func(method, path, authz string, cs ...*http.Cookie) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
				req.Header.Set("Content-Type", "application/json")
				if authz != "" {
					req.Header.Set("Authorization", authz)
				}
				for _, ck := range cs {
					req.AddCookie(ck)
				}
				rec := httptest.NewRecorder()
				r.e.ServeHTTP(rec, req)
				return rec
			}
			for _, authz := range []string{"Bearer shelf_agent_x", "bearer shelf_agent_x", "BEARER x"} {
				for _, p := range [][2]string{{"GET", "/api/secret"}, {"POST", "/api/library/albums/1/save"}, {"GET", "/api/inbox"}, {"GET", "/api/auth"}, {"POST", "/api/auth/login"}, {"GET", "/api/downloads"}} {
					res := send(p[0], p[1], authz)
					if res.Code != 401 || !strings.Contains(res.Body.String(), "agent credentials only work under /api/agent") {
						t.Fatalf("%s %s with %q: %d %s", p[0], p[1], authz, res.Code, res.Body)
					}
				}
			}
			if !enabled {
				requireStatus(t, send("GET", "/api/secret", "Basic dXNlcjpwYXNz"), 200)
			}
			for _, authz := range []string{"Bearer shelf_agent_x", ""} {
				res := send("POST", "/api/agent/v1/runs", authz, cookies...)
				requireStatus(t, res, 200)
				if !strings.Contains(res.Body.String(), `"author":{"id":"","name":""}`) || !strings.Contains(res.Body.String(), `"session":0`) {
					t.Fatalf("agent path saw a person: %s", res.Body)
				}
			}
		})
	}
}

func TestLimitsCapacityAndRevocation(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	r.s.now = func() time.Time { return now }
	for range 5 {
		if !r.s.allow("user:passkey") {
			t.Fatal("early limit")
		}
	}
	if r.s.allow("user:passkey") || !r.s.allow("user:Passkey") {
		t.Fatal("case or limit check failed")
	}
	for range 10 {
		requireStatus(t, r.request(t, "POST", "/api/auth/passkey/begin", nil), 200)
	}
	requireStatus(t, r.request(t, "POST", "/api/auth/passkey/begin", nil), 429)
	now = now.Add(time.Second)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkey/begin", nil), 200)
	if _, err := r.s.checkPassword(bg, "passkey", testPassword); !errors.Is(err, ErrLimited) {
		t.Fatalf("password limiter namespace: %v", err)
	}
	for i := range 1200 {
		r.s.allow(strings.Repeat("x", i+1))
	}
	if len(r.s.limits) > 1024 {
		t.Fatal("unbounded limiters")
	}

	// Password checks wait for slot capacity and honor cancellation.
	r = newRig(t)
	r.add(t, "Alice")
	for range cap(r.s.slots) {
		r.s.slots <- struct{}{}
	}
	done := make(chan error, 1)
	go func() { _, err := r.s.checkPassword(bg, "Alice", testPassword); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("rejected instead of waiting: %v", err)
	case <-time.After(15 * time.Millisecond):
	}
	<-r.s.slots
	must(t, <-done)
	r.s.slots <- struct{}{}
	cctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := r.s.checkPassword(cctx, "Alice", testPassword); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	for range cap(r.s.slots) {
		<-r.s.slots
	}

	// Revocation from another process cancels open streams and blocks writes/flushes.
	c := r.login(t, "Alice")
	started := make(chan struct{}, 1)
	streamDone := make(chan struct{})
	r.e.GET("/api/stream", func(c *echo.Context) error {
		if err := http.NewResponseController(c.Response()).Flush(); err != nil {
			t.Errorf("flush before cancel: %v", err)
		}
		started <- struct{}{}
		<-c.Request().Context().Done()
		if _, err := c.Response().Write([]byte("private")); !errors.Is(err, context.Canceled) {
			t.Errorf("write after cancel: %v", err)
		}
		if err := http.NewResponseController(c.Response()).Flush(); !errors.Is(err, context.Canceled) {
			t.Errorf("flush after cancel: %v", err)
		}
		return nil
	})
	go func() { defer close(streamDone); r.request(t, "GET", "/api/stream", nil, c) }()
	<-started
	other, _ := New(r.s.DB, false, "")
	other.argon = testArgon
	must(t, other.Reset(bg, "Alice", "new sufficiently long password", false))
	r.s.revalidate(bg)
	select {
	case <-streamDone:
	case <-time.After(time.Second):
		t.Fatal("stream not canceled")
	}
}

func TestAccountsPortAndReady(t *testing.T) {
	empty, _ := New(dbtest.OpenEmpty(t), false, "")
	if err := empty.Ready(bg); err == nil || !strings.Contains(err.Error(), "migrate up") {
		t.Fatal(err)
	}
	r := newRig(t)
	none, _ := New(r.s.DB, false, "")
	if !r.s.AuthenticationEnabled() || none.AuthenticationEnabled() {
		t.Fatal("AuthenticationEnabled mismatch")
	}
	r.add(t, "Alice")
	rows, err := r.s.List(bg)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	id := rows[0].ID
	if ok, err := r.s.Exists(bg, id); !ok || err != nil {
		t.Fatal(ok, err)
	}
	must(t, r.s.Delete(bg, "Alice"))
	r.add(t, "Alice")
	if ok, err := r.s.Exists(bg, id); ok || err != nil {
		t.Fatal("deleted ID returned", ok, err)
	}
}

// virtualKey exercises protocol verification with a real P-256 signature.
type virtualKey struct {
	key        *ecdsa.PrivateKey
	id, handle []byte
}

func newVirtualKey(t *testing.T) *virtualKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	return &virtualKey{key: k, id: randomBytes(16)}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
func clientData(challenge, kind, origin string) []byte {
	v, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return v
}
func (v *virtualKey) authData(flags byte, counter uint32) []byte {
	h := sha256.Sum256([]byte("shelf.example.com"))
	b := append(append([]byte{}, h[:]...), flags, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(b[33:], counter)
	return b
}
func (v *virtualKey) registration(t *testing.T, challenge, origin string) map[string]any {
	t.Helper()
	pub, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: v.key.X.FillBytes(make([]byte, 32)), -3: v.key.Y.FillBytes(make([]byte, 32))})
	must(t, err)
	data := append(v.authData(0x45, 0), make([]byte, 16)...)
	data = append(append(append(data, 0, byte(len(v.id))), v.id...), pub...)
	att, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": data})
	must(t, err)
	return map[string]any{"id": b64(v.id), "rawId": b64(v.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64(clientData(challenge, "webauthn.create", origin)), "attestationObject": b64(att), "transports": []string{"internal"}}}
}
func (v *virtualKey) assertion(t *testing.T, challenge, origin string, flags byte) map[string]any {
	t.Helper()
	cd, ad := clientData(challenge, "webauthn.get", origin), v.authData(flags, 1)
	h := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, v.key, digest[:])
	must(t, err)
	return map[string]any{"id": b64(v.id), "rawId": b64(v.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64(cd), "authenticatorData": b64(ad), "signature": b64(sig), "userHandle": b64(v.handle)}}
}
func challenge(t *testing.T, res *httptest.ResponseRecorder) string {
	t.Helper()
	var v struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	must(t, json.Unmarshal(res.Body.Bytes(), &v))
	return v.PublicKey.Challenge
}
func (r *rig) enroll(t *testing.T, c *http.Cookie) *virtualKey {
	t.Helper()
	v := newVirtualKey(t)
	a, err := r.s.account(bg, "Alice")
	must(t, err)
	v.handle = a.Handle
	start := r.request(t, "POST", "/api/auth/passkeys/begin", nil, c)
	requireStatus(t, start, 200)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkeys/finish?name=Phone", v.registration(t, challenge(t, start), testOrigin), c, cookie(t, start, ceremonyCookie)), 200)
	return v
}

func TestPasskeysLifecycleSecurityAndCeremonies(t *testing.T) {
	r := newRig(t)
	r.add(t, "Alice")
	r.add(t, "Bob")
	c := r.login(t, "Alice")
	v := r.enroll(t, c)
	keys := r.request(t, "GET", "/api/auth/passkeys", nil, c)
	requireStatus(t, keys, 200)
	if !strings.Contains(keys.Body.String(), `"last_used_at":null`) {
		t.Fatal(keys.Body)
	}
	begin := r.request(t, "POST", "/api/auth/passkey/begin", nil)
	requireStatus(t, begin, 200)
	proof, cc := v.assertion(t, challenge(t, begin), testOrigin, 0x05), cookie(t, begin, ceremonyCookie)
	res := r.request(t, "POST", "/api/auth/passkey/finish", proof, cc)
	requireStatus(t, res, 200)
	signed := cookie(t, res, cookieName)
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, signed), 200)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkey/finish", proof, cc), 401)
	id := b64(v.id)
	requireStatus(t, r.request(t, "DELETE", "/api/auth/passkeys/"+id, nil, r.login(t, "Bob")), 404)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkeys/"+id+"/name", map[string]string{"name": "Laptop"}, c), 200)
	requireStatus(t, r.request(t, "DELETE", "/api/auth/passkeys/"+id, nil, c), 200)
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, signed), 401)

	// Atomic ceremony consumption.
	c = r.login(t, "Alice")
	v = r.enroll(t, c)
	start := r.request(t, "POST", "/api/auth/passkey/begin", nil)
	proof, cc = v.assertion(t, challenge(t, start), testOrigin, 0x05), cookie(t, start, ceremonyCookie)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Go(func() { codes <- r.request(t, "POST", "/api/auth/passkey/finish", proof, cc).Code })
	}
	wg.Wait()
	close(codes)
	okCount := 0
	for code := range codes {
		if code == 200 {
			okCount++
		} else if code != 401 {
			t.Fatal(code)
		}
	}
	if okCount != 1 {
		t.Fatalf("successful finishes: %d", okCount)
	}

	// Passkey reset revokes credentials and sessions.
	must(t, r.s.Reset(bg, "Alice", "", true))
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, c), 401)
	c = r.login(t, "Alice")
	if res := r.request(t, "GET", "/api/auth/passkeys", nil, c); res.Code != 200 || !strings.Contains(res.Body.String(), `"passkeys":[]`) {
		t.Fatal(res.Code, res.Body)
	}
}

func TestPasskeyRejections(t *testing.T) {
	for _, mode := range []string{"origin", "uv", "reset", "expired", "handle", "rpid", "challenge", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t)
			r.add(t, "Alice")
			v := r.enroll(t, r.login(t, "Alice"))
			begin := r.request(t, "POST", "/api/auth/passkey/begin", nil)
			requireStatus(t, begin, 200)
			origin, flags, ch := testOrigin, byte(0x05), challenge(t, begin)
			switch mode {
			case "origin":
				origin = "https://evil.example"
			case "uv":
				flags = 0x01
			case "reset":
				must(t, r.s.Reset(bg, "Alice", "new sufficiently long password", false))
			case "expired":
				r.s.now = func() time.Time { return time.Now().Add(6 * time.Minute) }
			case "handle":
				v.handle = randomBytes(32)
			case "challenge":
				ch = b64(randomBytes(32))
			}
			proof := v.assertion(t, ch, origin, flags)
			if mode == "rpid" {
				resp := proof["response"].(map[string]any)
				raw, err := base64.RawURLEncoding.DecodeString(resp["authenticatorData"].(string))
				must(t, err)
				raw[0] ^= 0xff
				resp["authenticatorData"] = b64(raw)
			}
			if mode == "unknown" {
				id := b64(randomBytes(16))
				proof["id"], proof["rawId"] = id, id
			}
			requireStatus(t, r.request(t, "POST", "/api/auth/passkey/finish", proof, cookie(t, begin, ceremonyCookie)), 401)
		})
	}
	for _, mode := range []string{"other-session", "reset"} {
		t.Run("reg-"+mode, func(t *testing.T) {
			r := newRig(t)
			r.add(t, "Alice")
			c := r.login(t, "Alice")
			v := newVirtualKey(t)
			start := r.request(t, "POST", "/api/auth/passkeys/begin", nil, c)
			requireStatus(t, start, 200)
			if mode == "reset" {
				must(t, r.s.Reset(bg, "Alice", testPassword, false))
			}
			c = r.login(t, "Alice")
			requireStatus(t, r.request(t, "POST", "/api/auth/passkeys/finish?name=Phone", v.registration(t, challenge(t, start), testOrigin), c, cookie(t, start, ceremonyCookie)), 401)
		})
	}
}

func TestProofExpiryAndPasswordChange(t *testing.T) {
	r := newRig(t)
	r.add(t, "Alice")
	c := r.login(t, "Alice")
	started := time.Now()
	now := started.Add(4*time.Minute + 40*time.Second)
	r.s.now = func() time.Time { return now }
	begin := r.request(t, "POST", "/api/auth/passkeys/begin", nil, c)
	requireStatus(t, begin, 200)
	now = started.Add(5*time.Minute + 10*time.Second)
	v := newVirtualKey(t)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkeys/finish?name=Phone", v.registration(t, challenge(t, begin), testOrigin), c, cookie(t, begin, ceremonyCookie)), 200)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkeys/begin", nil, c), 403)
	requireStatus(t, r.request(t, "POST", "/api/auth/verify", map[string]string{"password": testPassword}, c), 200)
	requireStatus(t, r.request(t, "POST", "/api/auth/passkeys/begin", nil, c), 200)
	requireStatus(t, r.request(t, "POST", "/api/auth/password", map[string]string{"current_password": testPassword, "password": "another sufficiently long password"}, c), 200)
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, c), 401)
}

func TestSetupFlowAndValidations(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, setup := range []bool{false, true} {
			r := newRig(t)
			r.s.Enabled, r.s.SetupUI = enabled, setup
			res := r.request(t, "GET", "/api/auth", nil)
			requireStatus(t, res, 200)
			var st struct {
				SetupUI     bool `json:"setup_ui"`
				SetupNeeded bool `json:"setup_needed"`
			}
			must(t, json.Unmarshal(res.Body.Bytes(), &st))
			if st.SetupUI != (enabled && setup) || st.SetupNeeded != enabled {
				t.Fatalf("unexpected status: %s", res.Body)
			}
		}
	}
	for _, tc := range []struct {
		name               string
		enabled, setup     bool
		username, password string
		code               int
	}{
		{"disabled UI", true, false, "Alice", testPassword, 404},
		{"provider none", false, true, "Alice", testPassword, 404},
		{"short password", true, true, "Alice", "short", 400},
		{"oversized password", true, true, "Alice", strings.Repeat("a", 513), 400},
		{"bad username", true, true, "bad name", testPassword, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.s.Enabled, r.s.SetupUI = tc.enabled, tc.setup
			requireStatus(t, r.request(t, "POST", "/api/auth/setup", map[string]string{"username": tc.username, "password": tc.password}), tc.code)
			if rows, err := r.s.List(bg); err != nil || len(rows) != 0 {
				t.Fatalf("accounts %v: %v", rows, err)
			}
		})
	}
	// Success, duplicate rejection, and bad JSON + rate limit.
	r := newRig(t)
	r.s.SetupUI = true
	res := r.request(t, "POST", "/api/auth/setup", map[string]string{"username": "Alice", "password": testPassword})
	requireStatus(t, res, 200)
	c := cookie(t, res, cookieName)
	if !c.Secure || !c.HttpOnly || c.Path != "/" || c.MaxAge != int(sessionLife.Seconds()) {
		t.Fatalf("bad cookie: %+v", c)
	}
	requireStatus(t, r.request(t, "GET", "/api/secret", nil, c), 200)
	a, err := r.s.account(bg, "Alice")
	if err != nil || !r.s.argon.matches(a.Hash, testPassword) || len(a.Handle) != 32 {
		t.Fatalf("bad account: %v", err)
	}
	if res = r.request(t, "POST", "/api/auth/setup", map[string]string{"username": "Bob", "password": testPassword}); res.Code != 409 || !strings.Contains(res.Body.String(), ErrSetupDone.Error()) {
		t.Fatal(res.Code, res.Body)
	}
	req := httptest.NewRequest("POST", "/api/auth/setup", strings.NewReader("{"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.e.ServeHTTP(rec, req)
	requireStatus(t, rec, 400)
	for range 5 {
		r.s.allow("setup")
	}
	requireStatus(t, r.request(t, "POST", "/api/auth/setup", map[string]string{"username": "Alice", "password": testPassword}), 429)

	// Concurrent setup lets only one win.
	r2 := newRig(t)
	r2.s.SetupUI = true
	start, results := make(chan struct{}), make(chan int, 2)
	for _, name := range []string{"Alice", "Bob"} {
		go func() {
			<-start
			results <- r2.request(t, "POST", "/api/auth/setup", map[string]string{"username": name, "password": testPassword}).Code
		}()
	}
	close(start)
	codes := map[int]int{}
	for range 2 {
		codes[<-results]++
	}
	if codes[200] != 1 || codes[409] != 1 {
		t.Fatalf("statuses: %v", codes)
	}
}
