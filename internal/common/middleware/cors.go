package middleware

import (
	"os"
	"strings"

	"github.com/gin-gonic/gin"
)

// CorsMiddleware applies an explicit origin allowlist configured via
// CORS_ALLOWED_ORIGINS (comma separated). Only listed origins receive an
// Access-Control-Allow-Origin header; when the variable is unset no
// cross-origin access is granted (same-origin requests are unaffected).
// Credentials are intentionally not enabled: authentication uses the token
// request header, not cookies, so allowing credentials would only widen
// the CSRF/CORS attack surface.
func CorsMiddleware() gin.HandlerFunc {
	allowed := make([]string, 0)
	for _, o := range strings.Split(os.Getenv("CORS_ALLOWED_ORIGINS"), ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			allowed = append(allowed, o)
		}
	}

	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")
		if origin != "" {
			c.Header("Vary", "Origin")
			for _, o := range allowed {
				if o == origin {
					// Echo the configured allowlist entry, never an unvalidated origin.
					c.Header("Access-Control-Allow-Origin", o)
					break
				}
			}
		}
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, PATCH")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, token, request-token, rpc-token, X-Requested-With")
		c.Header("Access-Control-Max-Age", "86400")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	}
}
