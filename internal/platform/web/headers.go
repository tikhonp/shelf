package web

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v5"
)

// CSP allows shelf's own origin, inline styles, and covers from the sources'
// image hosts, which are the only outside resources the UI shows.
const CSP = "default-src 'self'; img-src 'self' https://static.qobuz.com https://*.mzstatic.com data:; " +
	"style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; font-src 'self'; frame-ancestors 'none'; " +
	"base-uri 'none'; form-action 'self'"

// SecurityHeaders sets the CSP and the other security headers on every
// answer, errors included.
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

// CrossOrigin refuses cross-site requests with unsafe methods, using
// Sec-Fetch-Site and Origin. It also trusts the public URL's origin,
// because a reverse proxy may rewrite Host.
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

// ETagMatches reports whether an If-None-Match header matches etag under
// RFC 9110 weak comparison.
func ETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	target := stripWeak(strings.TrimSpace(etag))
	if len(target) < 2 || target[0] != '"' || target[len(target)-1] != '"' {
		return false
	}
	for part := range strings.SplitSeq(ifNoneMatch, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || stripWeak(p) == target {
			return true
		}
	}
	return false
}

func stripWeak(s string) string {
	return strings.TrimPrefix(s, "W/")
}
