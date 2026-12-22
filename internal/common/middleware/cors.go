package middleware

import (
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
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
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
		if origin != "" {
			c.Header("Vary", "Origin")
		}
		if ok {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, PATCH")
			c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, token, request-token, rpc-token, X-Requested-With")
			c.Header("Access-Control-Max-Age", "86400")
		}

		if c.Request.Method == "OPTIONS" {
			if origin != "" && !ok {
				c.AbortWithStatus(403)
				return
			}
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	}
}
