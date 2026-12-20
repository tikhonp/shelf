// Package web holds shared HTTP utilities: error handling, security headers,
// cross-origin protection, weak ETag matching, and server-sent events.
package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	CSP = "default-src 'self'; img-src 'self' https://static.qobuz.com https://*.mzstatic.com data: blob:; " +
		"style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; font-src 'self'; frame-ancestors 'none'; " +
		"base-uri 'none'; form-action 'self'"
	KeepAlive = 15 * time.Second
)

func IsAPI(path string) bool { return path == "/api" || strings.HasPrefix(path, "/api/") }

type ErrorBody struct {
	Error string `json:"error"`
}

func ErrorHandler(c *echo.Context, err error) {
	if r, _ := echo.UnwrapResponse(c.Response()); r != nil && r.Committed {
		return
	}
	code := echo.StatusCode(err)
	if code == 0 {
		code = http.StatusInternalServerError
	}
	msg := http.StatusText(code)
	var he *echo.HTTPError
	if errors.As(err, &he) && he.Message != "" {
		msg = he.Message
	}
	if c.Request().Method == http.MethodHead {
		_ = c.NoContent(code)
		return
	}
	if IsAPI(c.Request().URL.Path) {
		_ = c.JSON(code, ErrorBody{Error: msg})
		return
	}
	_ = c.String(code, msg+"\n")
}

func SecurityHeaders() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			h := c.Response().Header()
			h.Set("Content-Security-Policy", CSP)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "no-referrer")
			return next(c)
		}
	}
}

func CrossOrigin(publicURL *url.URL) echo.MiddlewareFunc {
	cop := http.NewCrossOriginProtection()
	if publicURL != nil {
		_ = cop.AddTrustedOrigin(publicURL.Scheme + "://" + publicURL.Host)
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if err := cop.Check(c.Request()); err != nil {
				return echo.NewHTTPError(http.StatusForbidden, "cross-origin request refused")
			}
			return next(c)
		}
	}
}

func ETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	if len(target) < 2 || target[0] != '"' || target[len(target)-1] != '"' {
		return false
	}
	for part := range strings.SplitSeq(ifNoneMatch, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || strings.TrimPrefix(p, "W/") == target {
			return true
		}
	}
	return false
}

type Stream struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func OpenStream(c *echo.Context) (*Stream, error) {
	w := c.Response()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	s := &Stream{w: w, rc: http.NewResponseController(w)}
	return s, s.rc.Flush()
}

func LastEventID(c *echo.Context) string {
	return strings.TrimSpace(c.Request().Header.Get("Last-Event-ID"))
}

func (s *Stream) Send(event, id string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var b strings.Builder
	if event != "" {
		fmt.Fprintf(&b, "event: %s\n", oneLine(event))
	}
	if id != "" {
		fmt.Fprintf(&b, "id: %s\n", oneLine(id))
	}
	fmt.Fprintf(&b, "data: %s\n\n", data)
	return s.write(b.String())
}

func (s *Stream) Ping() error { return s.write(": keepalive\n\n") }

func (s *Stream) write(text string) error {
	if _, err := s.w.Write([]byte(text)); err != nil {
		return err
	}
	return s.rc.Flush()
}

func oneLine(s string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(s) }
