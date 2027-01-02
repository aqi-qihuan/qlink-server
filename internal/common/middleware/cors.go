package middleware

import (
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
)

// parseAllowedOrigins keeps only well-formed http(s) origins without path,
// query, fragment or embedded credentials. A wildcard or malformed entry is
// ignored so a configuration typo cannot accidentally widen CORS.
func parseAllowedOrigins(raw string) map[string]struct{} {
	allowed := make(map[string]struct{})
	for _, o := range strings.Split(raw, ",") {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		u, err := url.Parse(o)
		loopback := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
		// Production origins must be HTTPS; plain HTTP is only permitted for
		// local loopback development to prevent downgrade / mixed-content CORS.
		validScheme := u.Scheme == "https" || (u.Scheme == "http" && loopback)
		if err != nil || !validScheme ||
			u.Host == "" || u.User != nil || u.Path != "" ||
			u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		allowed[o] = struct{}{}
	}
	return allowed
}

// CorsMiddleware applies an explicit origin allowlist configured via
// CORS_ALLOWED_ORIGINS (comma separated). CORS response headers are emitted
// only for an exact allowlisted Origin; when the variable is unset or
// malformed no cross-origin access is granted (same-origin is unaffected).
// Credentials are intentionally never enabled: authentication uses the token
// request header, not cookies, so allowing credentials would widen CSRF risk.
func CorsMiddleware() gin.HandlerFunc {
	allowed := parseAllowedOrigins(os.Getenv("CORS_ALLOWED_ORIGINS"))

	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")
		_, ok := allowed[origin]
		sameOrigin := isSameOrigin(c, origin)
		if origin != "" {
			c.Header("Vary", "Origin")
		}
		if ok {
			c.Header("Access-Control-Allow-Origin", origin) // allowed[origin] verified above; no wildcard or credentials
			// Browser clients never need internal rpc-token or Authorization
			// bearer credentials; keep the preflight surface minimal.
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Content-Type, token, request-token, X-Requested-With")
			c.Header("Access-Control-Max-Age", "86400")
		}

		if c.Request.Method == "OPTIONS" {
			if origin != "" && !ok && !sameOrigin {
				c.AbortWithStatus(403)
				return
			}
			c.AbortWithStatus(204)
			return
		}
		// Simple (non-preflighted) cross-origin writes such as POST with
		// text/plain bypass CORS preflight; reject them unless the origin is
		// explicitly allowlisted or same-origin. Same-origin needs no CORS
		// headers and remains unaffected.
		if origin != "" && !ok && !sameOrigin && isMutatingMethod(c.Request.Method) {
			c.AbortWithStatus(403)
			return
		}
		c.Next()
	}
}

func isSameOrigin(c *gin.Context, origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(u.Host, c.Request.Host) {
		return false
	}
	scheme := u.Scheme
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	} else if c.Request.TLS != nil {
		scheme = "https"
	}
	return strings.EqualFold(scheme, u.Scheme)
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	default:
		return false
	}
}
