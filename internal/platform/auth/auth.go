// Package auth implements optional account authentication for Shelf.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"golang.org/x/crypto/argon2"
	"golang.org/x/time/rate"
)

var (
	ErrSetupDone    = errors.New("an account already exists; sign in")
	ErrCredentials  = errors.New("credentials changed or incorrect; sign in again")
	ErrNotFound     = errors.New("account not found")
	ErrLimited      = errors.New("too many attempts; try again later")
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
)

const (
	sessionLife    = 30 * 24 * time.Hour
	proofLife      = 5 * time.Minute
	cookieName     = "__Host-shelf_session"
	ceremonyCookie = "__Host-shelf_ceremony"
	accountCols    = `id, username, password_hash, user_handle, credential_gen, created_at`
)

// Account excludes credential material when encoded as JSON.
type Account struct {
	ID          int64   `db:"id" json:"id"`
	Username    string  `db:"username" json:"username"`
	Hash        string  `db:"password_hash" json:"-"`
	Handle      []byte  `db:"user_handle" json:"-"`
	Gen         int64   `db:"credential_gen" json:"-"`
	CreatedAt   db.Time `db:"created_at" json:"created_at"`
	credentials []webauthn.Credential
}

func (a Account) WebAuthnID() []byte                         { return a.Handle }
func (a Account) WebAuthnName() string                       { return a.Username }
func (a Account) WebAuthnDisplayName() string                { return a.Username }
func (a Account) WebAuthnCredentials() []webauthn.Credential { return a.credentials }

type session struct {
	Account
	TokenHash string  `db:"token_hash"`
	Verified  db.Time `db:"verified_at"`
	Expires   db.Time `db:"expires_at"`
}

type attempt struct {
	limiter *rate.Limiter
	touched time.Time
}

type ceremony struct {
	Generations       map[int64]int64
	Data              webauthn.SessionData
	AccountID, Gen    int64
	SessionHash, Kind string
	Expires           time.Time
}

type activeRequest struct {
	hash    string
	account int64
	cancel  context.CancelFunc
}

type argonConfig struct {
	time, mem uint32
	params    string
}

var prodArgon = argonConfig{time: 3, mem: 64 * 1024, params: "m=65536,t=3,p=1"}

// Service owns accounts and the requests that their sessions authorize.
type Service struct {
	DB           *db.DB
	Enabled      bool
	SetupUI      bool
	webauthn     *webauthn.WebAuthn
	slots        chan struct{}
	passkeyLimit *rate.Limiter
	mu           sync.Mutex
	limits       map[string]attempt
	ceremonies   map[string]ceremony
	active       map[*activeRequest]struct{}
	now          func() time.Time
	argon        argonConfig
}

// New starts no goroutines and performs no database access.
func New(d *db.DB, enabled bool, origin string) (*Service, error) {
	s := &Service{
		DB: d, Enabled: enabled, slots: make(chan struct{}, 2),
		passkeyLimit: rate.NewLimiter(rate.Every(time.Second), 10),
		limits:       map[string]attempt{}, ceremonies: map[string]ceremony{},
		active: map[*activeRequest]struct{}{}, now: time.Now, argon: prodArgon,
	}
	if enabled {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return nil, errors.New("authentication needs an HTTPS origin")
		}
		w, err := webauthn.New(&webauthn.Config{
			RPID: u.Hostname(), RPDisplayName: "Music Shelf", RPOrigins: []string{origin},
			AuthenticatorSelection: protocol.AuthenticatorSelection{
				ResidentKey: protocol.ResidentKeyRequirementRequired, UserVerification: protocol.VerificationRequired,
			},
			AttestationPreference: protocol.PreferNoAttestation,
		})
		if err != nil {
			return nil, err
		}
		s.webauthn = w
	}
	return s, nil
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}
func randomToken() string       { return base64.RawURLEncoding.EncodeToString(randomBytes(32)) }
func tokenHash(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

func (a argonConfig) hash(password string) (string, error) {
	if n := utf8.RuneCountInString(password); !utf8.ValidString(password) || n < 8 || n > 128 {
		return "", errors.New("password must contain 8 to 128 Unicode characters")
	}
	salt := randomBytes(16)
	key := argon2.IDKey([]byte(password), salt, a.time, a.mem, 1, 32)
	return "$argon2id$v=19$" + a.params + "$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(key), nil
}

func (a argonConfig) matches(hash, password string) bool {
	parts := strings.Split(hash, "$")
	// Only parameters written by this version are accepted. Never allocate from unchecked DB values.
	salt, want, valid := make([]byte, 16), make([]byte, 32), false
	if len(parts) == 6 && parts[1] == "argon2id" && parts[2] == "v=19" && parts[3] == a.params {
		s, e1 := base64.RawStdEncoding.DecodeString(parts[4])
		w, e2 := base64.RawStdEncoding.DecodeString(parts[5])
		if e1 == nil && e2 == nil && len(s) == 16 && len(w) == 32 {
			salt, want, valid = s, w, true
		}
	}
	got := argon2.IDKey([]byte(password), salt, a.time, a.mem, 1, 32)
	return subtle.ConstantTimeCompare(got, want) == 1 && valid
}

func (s *Service) findAccount(ctx context.Context, where string, arg any) (Account, error) {
	var a Account
	err := s.DB.R.GetContext(ctx, &a, `SELECT `+accountCols+` FROM accounts WHERE `+where, arg)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Service) account(ctx context.Context, username string) (Account, error) {
	return s.findAccount(ctx, "username = ?", username)
}

func checkGeneration(ctx context.Context, tx *sqlx.Tx, a Account) error {
	var n int
	if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM accounts WHERE id=? AND credential_gen=?`, a.ID, a.Gen); err != nil {
		return err
	}
	if n != 1 {
		return ErrCredentials
	}
	return nil
}

func (s *Service) writeAccount(ctx context.Context, a Account, fn func(*sqlx.Tx) error) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := checkGeneration(ctx, tx, a); err != nil {
			return err
		}
		return fn(tx)
	})
}

func revokeAccount(ctx context.Context, tx *sqlx.Tx, id int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET credential_gen=credential_gen+1 WHERE id=?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM account_sessions WHERE account_id=?`, id)
	return err
}

func (s *Service) Ready(ctx context.Context) error {
	var n int
	if err := s.DB.R.GetContext(ctx, &n, `SELECT count(*) FROM accounts`); err != nil {
		return fmt.Errorf("account tables unavailable; run shelf manage migrate up first: %w", err)
	}
	return nil
}

func (s *Service) Add(ctx context.Context, username, password string) error {
	if !usernamePattern.MatchString(username) {
		return errors.New("username must contain 1 to 32 ASCII letters, digits, dots, underscores, or hyphens")
	}
	hash, err := s.argon.hash(password)
	if err != nil {
		return err
	}
	_, err = s.DB.W.ExecContext(ctx, `INSERT INTO accounts(username,password_hash,user_handle,created_at) VALUES(?,?,?,?)`, username, hash, randomBytes(32), db.At(s.now()))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errors.New("username already exists")
	}
	return err
}

func (s *Service) List(ctx context.Context) ([]Account, error) {
	a := []Account{}
	err := s.DB.R.SelectContext(ctx, &a, `SELECT `+accountCols+` FROM accounts ORDER BY id`)
	return a, err
}

// Reset changes credentials and revokes sessions atomically. An empty password is used only for passkey reset.
func (s *Service) Reset(ctx context.Context, username, password string, removePasskeys bool) error {
	a, err := s.account(ctx, username)
	if err != nil {
		return err
	}
	var hash string
	if !removePasskeys {
		if hash, err = s.argon.hash(password); err != nil {
			return err
		}
	}
	err = s.writeAccount(ctx, a, func(tx *sqlx.Tx) error {
		if removePasskeys {
			_, err = tx.ExecContext(ctx, `DELETE FROM account_passkeys WHERE account_id=?`, a.ID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE accounts SET password_hash=? WHERE id=?`, hash, a.ID)
		}
		if err != nil {
			return err
		}
		return revokeAccount(ctx, tx, a.ID)
	})
	if err == nil {
		s.cancelActive(func(r *activeRequest) bool { return r.account == a.ID })
	}
	return err
}

func (s *Service) Delete(ctx context.Context, username string) error {
	a, err := s.account(ctx, username)
	if err != nil {
		return err
	}
	err = s.writeAccount(ctx, a, func(tx *sqlx.Tx) error {
		if err := revokeAccount(ctx, tx, a.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE id=?`, a.ID)
		return err
	})
	if err == nil {
		s.cancelActive(func(r *activeRequest) bool { return r.account == a.ID })
	}
	return err
}

func (s *Service) createSession(ctx context.Context, tx *sqlx.Tx, a Account, token string) error {
	if err := checkGeneration(ctx, tx, a); err != nil {
		return err
	}
	now := s.now()
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_sessions WHERE expires_at<=?`, db.At(now)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO account_sessions(token_hash,account_id,credential_gen,verified_at,expires_at) VALUES(?,?,?,?,?)`,
		tokenHash(token), a.ID, a.Gen, db.At(now), db.At(now.Add(sessionLife)))
	return err
}

func (s *Service) lookupSession(ctx context.Context, hash string) (session, error) {
	var v session
	err := s.DB.R.GetContext(ctx, &v, `SELECT a.id,a.username,a.password_hash,a.user_handle,a.credential_gen,a.created_at,s.token_hash,s.verified_at,s.expires_at
		FROM account_sessions s JOIN accounts a ON a.id=s.account_id AND a.credential_gen=s.credential_gen
		WHERE s.token_hash=? AND s.expires_at>?`, hash, db.At(s.now()))
	return v, err
}

func (s *Service) allow(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	a, ok := s.limits[name]
	if !ok {
		if len(s.limits) >= 1024 {
			var oldest string
			var t time.Time
			for k, v := range s.limits {
				if t.IsZero() || v.touched.Before(t) {
					oldest, t = k, v.touched
				}
			}
			delete(s.limits, oldest)
		}
		a = attempt{limiter: rate.NewLimiter(rate.Every(time.Minute/5), 5)}
	}
	a.touched = now
	s.limits[name] = a
	return a.limiter.AllowN(now, 1)
}

func (s *Service) AuthenticationEnabled() bool { return s.Enabled }

func (s *Service) Exists(ctx context.Context, id int64) (bool, error) {
	var n int
	err := s.DB.R.GetContext(ctx, &n, `SELECT count(*) FROM accounts WHERE id = ?`, id)
	return n > 0, err
}

type revokedWriter struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *revokedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *revokedWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}
func (w *revokedWriter) WriteHeader(code int) {
	if w.ctx.Err() != nil {
		return
	}
	if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") && w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *revokedWriter) FlushError() error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (s *Service) cancelActive(match func(*activeRequest) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for r := range s.active {
		if match(r) {
			r.cancel()
		}
	}
}

func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.cancelActive(func(*activeRequest) bool { return true })
			return
		case <-t.C:
			s.revalidate(ctx)
		}
	}
}

func (s *Service) revalidate(ctx context.Context) {
	s.mu.Lock()
	list := make([]*activeRequest, 0, len(s.active))
	for r := range s.active {
		list = append(list, r)
	}
	s.mu.Unlock()
	for start := 0; start < len(list); start += 500 {
		chunk := list[start:min(start+500, len(list))]
		hashes := make([]string, len(chunk))
		for i, r := range chunk {
			hashes[i] = r.hash
		}
		query, args, err := sqlx.In(`SELECT s.token_hash FROM account_sessions s JOIN accounts a ON a.id=s.account_id AND a.credential_gen=s.credential_gen WHERE s.expires_at>? AND s.token_hash IN (?)`, db.At(s.now()), hashes)
		var found []string
		if err == nil {
			err = s.DB.R.SelectContext(ctx, &found, query, args...)
		}
		valid := make(map[string]bool, len(found))
		for _, h := range found {
			valid[h] = true
		}
		for _, r := range chunk {
			if err != nil || !valid[r.hash] {
				r.cancel()
			}
		}
	}
}

func (s *Service) StartServe(ctx context.Context) (int64, error) {
	if s.Enabled {
		return 0, nil
	}
	res, err := s.DB.W.ExecContext(ctx, `DELETE FROM account_sessions`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func publicRoute(path, method string) bool {
	return method == http.MethodGet && path == "/api/auth" ||
		method == http.MethodPost && (path == "/api/auth/setup" || path == "/api/auth/login" || path == "/api/auth/passkey/begin" || path == "/api/auth/passkey/finish")
}

// AgentPath reports a path of the agent API, which authenticates with its own bearer tokens.
func AgentPath(path string) bool {
	return path == "/api/agent" || strings.HasPrefix(path, "/api/agent/")
}

func bearer(h string) bool {
	scheme, _, _ := strings.Cut(strings.TrimSpace(h), " ")
	return strings.EqualFold(scheme, "Bearer")
}

func current(c *echo.Context) session { v, _ := c.Get("account.session").(session); return v }

func (s *Service) Middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		path := c.Request().URL.Path
		if path != "/api" && !strings.HasPrefix(path, "/api/") {
			return next(c)
		}
		agent := AgentPath(path)
		// Refuse agent tokens outside /api/agent so they never pass as anonymous in provider none.
		if !agent && bearer(c.Request().Header.Get("Authorization")) {
			c.Response().Header().Set("Cache-Control", "no-store")
			return echo.NewHTTPError(http.StatusUnauthorized, "agent credentials only work under /api/agent")
		}
		if agent {
			return next(c)
		}
		if strings.HasPrefix(path, "/api/auth") {
			c.Response().Header().Set("Cache-Control", "no-store")
		}
		if !s.Enabled {
			c.SetRequest(c.Request().WithContext(identity.With(c.Request().Context(), identity.Author{ID: "anonymous", Name: "Anonymous"})))
			return next(c)
		}
		var v session
		err := sql.ErrNoRows
		if cookie, e := c.Cookie(cookieName); e == nil && len(cookie.Value) == 43 {
			v, err = s.lookupSession(c.Request().Context(), tokenHash(cookie.Value))
		}
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if publicRoute(path, c.Request().Method) {
				return next(c)
			}
			c.Response().Header().Set("Cache-Control", "no-store")
			return echo.NewHTTPError(http.StatusUnauthorized, "Sign in to Shelf")
		}
		c.Set("account.session", v)
		ctx, cancel := context.WithCancel(identity.With(c.Request().Context(), identity.Account(v.ID, v.Username)))
		defer cancel()
		r := &activeRequest{hash: v.TokenHash, account: v.ID, cancel: cancel}
		s.mu.Lock()
		s.active[r] = struct{}{}
		s.mu.Unlock()
		defer func() { s.mu.Lock(); delete(s.active, r); s.mu.Unlock() }()
		c.SetRequest(c.Request().WithContext(ctx))
		// Recheck after registration so a concurrent reset cannot miss this request.
		if _, err := s.lookupSession(ctx, v.TokenHash); err != nil {
			c.Response().Header().Set("Cache-Control", "no-store")
			return echo.NewHTTPError(http.StatusUnauthorized, "Sign in to Shelf")
		}
		original := c.Response()
		c.SetResponse(&revokedWriter{ResponseWriter: original, ctx: ctx})
		defer c.SetResponse(original)
		return next(c)
	}
}

func (s *Service) Routes(api *echo.Group) {
	api.GET("/auth", s.status)
	g := api.Group("/auth", func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if !s.Enabled {
				return echo.ErrNotFound
			}
			return next(c)
		}
	})
	g.POST("/setup", s.setup)
	g.POST("/login", s.login)
	g.POST("/logout", s.logout)
	g.POST("/password", s.changePassword)
	g.POST("/verify", s.verify)
	g.GET("/passkeys", s.listPasskeys)
	g.POST("/passkeys/begin", s.registerBegin)
	g.POST("/passkeys/finish", s.registerFinish)
	g.POST("/passkeys/:id/name", s.renamePasskey)
	g.DELETE("/passkeys/:id", s.removePasskey)
	g.POST("/passkey/begin", s.loginBegin)
	g.POST("/passkey/finish", s.loginFinish)
}

func (s *Service) status(c *echo.Context) error {
	var a any
	setup, provider := false, "none"
	if s.Enabled {
		provider = "simple"
		if v := current(c); v.ID != 0 {
			a = struct {
				ID       int64  `json:"id"`
				Username string `json:"username"`
			}{v.ID, v.Username}
		}
		var n int
		if err := s.DB.R.GetContext(c.Request().Context(), &n, `SELECT count(*) FROM accounts`); err != nil {
			return err
		}
		setup = n == 0
	}
	return c.JSON(http.StatusOK, map[string]any{"provider": provider, "account": a, "setup_needed": setup, "setup_ui": s.Enabled && s.SetupUI})
}

func authError(err error) error {
	if errors.Is(err, ErrCredentials) || errors.Is(err, ErrNotFound) {
		return echo.NewHTTPError(http.StatusUnauthorized, "Incorrect credentials or credentials changed; sign in again")
	}
	if errors.Is(err, ErrLimited) {
		return echo.NewHTTPError(http.StatusTooManyRequests, ErrLimited.Error())
	}
	return err
}

func (s *Service) acquireSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrLimited
		}
		return nil, ctx.Err()
	}
}

func (s *Service) checkPassword(ctx context.Context, username, password string) (Account, error) {
	if len(username) > 32 || len(password) > 512 {
		return Account{}, ErrCredentials
	}
	if !s.allow("user:" + username) {
		return Account{}, ErrLimited
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := s.acquireSlot(ctx)
	if err != nil {
		return Account{}, err
	}
	defer release()
	a, err := s.account(ctx, username)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return a, err
	}
	if !s.argon.matches(a.Hash, password) || err != nil {
		return Account{}, ErrCredentials
	}
	return a, nil
}

func (s *Service) setup(c *echo.Context) error {
	if !s.SetupUI {
		return echo.ErrNotFound
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.ErrBadRequest
	}
	if !usernamePattern.MatchString(req.Username) {
		return echo.NewHTTPError(http.StatusBadRequest, "username must contain 1 to 32 ASCII letters, digits, dots, underscores, or hyphens")
	}
	if len(req.Password) > 512 {
		return echo.NewHTTPError(http.StatusBadRequest, "password must contain 8 to 128 Unicode characters")
	}
	if !s.allow("setup") {
		return authError(ErrLimited)
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 10*time.Second)
	defer cancel()
	release, err := s.acquireSlot(ctx)
	if err != nil {
		return authError(err)
	}
	hash, err := s.argon.hash(req.Password)
	release()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	token := randomToken()
	var a Account
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM accounts`); err != nil {
			return err
		}
		if n > 0 {
			return ErrSetupDone
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO accounts(username,password_hash,user_handle,created_at) VALUES(?,?,?,?)`, req.Username, hash, randomBytes(32), db.At(s.now())); err != nil {
			return err
		}
		if err := tx.GetContext(ctx, &a, `SELECT `+accountCols+` FROM accounts WHERE username=?`, req.Username); err != nil {
			return err
		}
		return s.createSession(ctx, tx, a, token)
	})
	if errors.Is(err, ErrSetupDone) {
		return echo.NewHTTPError(http.StatusConflict, ErrSetupDone.Error())
	}
	if err != nil {
		return authError(err)
	}
	setCookie(c, cookieName, token, sessionLife)
	return s.statusFor(c, a)
}

func (s *Service) login(c *echo.Context) error {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.ErrBadRequest
	}
	ctx := c.Request().Context()
	a, err := s.checkPassword(ctx, req.Username, req.Password)
	if err != nil {
		return authError(err)
	}
	token := randomToken()
	if err = s.writeAccount(ctx, a, func(tx *sqlx.Tx) error { return s.createSession(ctx, tx, a, token) }); err != nil {
		return authError(err)
	}
	setCookie(c, cookieName, token, sessionLife)
	return s.statusFor(c, a)
}

func (s *Service) statusFor(c *echo.Context, a Account) error {
	c.Set("account.session", session{Account: a})
	return s.status(c)
}

func setCookie(c *echo.Context, name, value string, life time.Duration) {
	age := int(life.Seconds())
	if life < 0 {
		age = -1
	}
	c.SetCookie(&http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: age, Expires: time.Now().Add(life)})
}

func (s *Service) logout(c *echo.Context) error {
	v := current(c)
	if _, err := s.DB.W.ExecContext(c.Request().Context(), `DELETE FROM account_sessions WHERE token_hash=?`, v.TokenHash); err != nil {
		return err
	}
	setCookie(c, cookieName, "", -time.Hour)
	err := c.JSON(http.StatusOK, map[string]bool{"ok": true})
	s.cancelActive(func(r *activeRequest) bool { return r.hash == v.TokenHash })
	return err
}

func (s *Service) verify(c *echo.Context) error {
	v := current(c)
	var req struct {
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.ErrBadRequest
	}
	ctx := c.Request().Context()
	a, err := s.checkPassword(ctx, v.Username, req.Password)
	if err != nil {
		return authError(err)
	}
	if a.Gen != v.Gen {
		return authError(ErrCredentials)
	}
	if err = s.writeAccount(ctx, a, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE account_sessions SET verified_at=? WHERE token_hash=?`, db.At(s.now()), v.TokenHash)
		return err
	}); err != nil {
		return authError(err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func (s *Service) changePassword(c *echo.Context) error {
	v := current(c)
	var req struct {
		Current  string `json:"current_password"`
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.ErrBadRequest
	}
	ctx := c.Request().Context()
	a, err := s.checkPassword(ctx, v.Username, req.Current)
	if err != nil {
		return authError(err)
	}
	if a.Gen != v.Gen {
		return authError(ErrCredentials)
	}
	hash, err := s.argon.hash(req.Password)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if err = s.writeAccount(ctx, a, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET password_hash=? WHERE id=?`, hash, a.ID); err != nil {
			return err
		}
		return revokeAccount(ctx, tx, a.ID)
	}); err != nil {
		return authError(err)
	}
	setCookie(c, cookieName, "", -time.Hour)
	err = c.JSON(http.StatusOK, map[string]bool{"ok": true})
	s.cancelActive(func(r *activeRequest) bool { return r.account == a.ID })
	return err
}

func (s *Service) recent(c *echo.Context) error {
	v := current(c)
	if v.ID == 0 {
		return echo.ErrUnauthorized
	}
	if s.now().Sub(v.Verified.Time) > proofLife {
		return echo.NewHTTPError(http.StatusForbidden, "Confirm your password or sign in with a passkey again")
	}
	return nil
}
