package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestCorsMiddleware_AllowlistOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://good.example, https://two.example")

	r := gin.New()
	r.Use(CorsMiddleware())
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	do := func(origin string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		r.ServeHTTP(w, req)
		return w
	}

	t.Run("allowed origin echoed without credentials", func(t *testing.T) {
		w := do("https://good.example")
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://good.example" {
			t.Fatalf("ACAO = %q, want allowed origin", got)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials must not be set, got %q", got)
		}
		if got := w.Header().Get("Access-Control-Allow-Headers"); strings.Contains(got, "rpc-token") || strings.Contains(got, "Authorization") {
			t.Fatalf("internal auth headers must not be exposed via CORS: %q", got)
		}
		if got := w.Header().Get("Access-Control-Allow-Methods"); strings.Contains(got, "PATCH") {
			t.Fatalf("unused PATCH method must not be allowed: %q", got)
		}
		if got := w.Header().Get("Vary"); got != "Origin" {
			t.Fatalf("Vary = %q, want Origin", got)
		}
	})

	t.Run("disallowed origin gets no ACAO", func(t *testing.T) {
		w := do("https://evil.example")
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("ACAO = %q, want empty for disallowed origin", got)
		}
		if got := w.Header().Get("Access-Control-Allow-Methods"); got != "" {
			t.Fatalf("ACAM must not be emitted for disallowed origin, got %q", got)
		}
	})
}

func TestCorsMiddleware_DefaultDeny(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("CORS_ALLOWED_ORIGINS", "")

	r := gin.New()
	r.Use(CorsMiddleware())
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "https://anything.example")
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("ACAO = %q, want empty when allowlist unset", got)
	}
}

func TestCorsMiddleware_InvalidAllowlistAndPreflight(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Wildcard / malformed entries must be ignored.
	t.Setenv("CORS_ALLOWED_ORIGINS", "* , http://good.example, https://good.example/path, https://good.example?x=1, https://good.example")

	r := gin.New()
	r.Use(CorsMiddleware())
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	// Exact allowlisted origin still works.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "https://good.example")
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://good.example" {
		t.Fatalf("ACAO = %q, want exact allowlisted origin", got)
	}

	// Plain HTTP production origin must not be accepted.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "http://good.example")
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("plaintext HTTP origin must be rejected, got %q", got)
	}

	// Wildcard origin must not be accepted.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "*")
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("wildcard origin must be rejected, got %q", got)
	}

	// Preflight from disallowed origin must not be allowed.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodOptions, "/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("OPTIONS from disallowed origin = %d, want 403", w.Code)
	}
}

// Negative fixtures intentionally use a non-allowlisted origin ("evil.example")
// to assert that CORS headers are never emitted and cross-origin writes fail.
func TestCorsMiddleware_MutatingRequestGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://good.example")

	r := gin.New()
	r.Use(CorsMiddleware())
	r.POST("/submit", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	do := func(origin, host, proto string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "http://"+host+"/submit", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		r.ServeHTTP(w, req)
		return w
	}

	if w := do("https://evil.example", "link.aqi125.cn", "https"); w.Code != http.StatusForbidden {
		t.Fatalf("disallowed cross-origin POST = %d, want 403", w.Code)
	}
	if w := do("https://good.example", "link.aqi125.cn", "https"); w.Code != http.StatusOK ||
		w.Header().Get("Access-Control-Allow-Origin") != "https://good.example" {
		t.Fatalf("allowlisted POST failed: %d %v", w.Code, w.Header())
	}
	if w := do("https://link.aqi125.cn", "link.aqi125.cn", "https"); w.Code != http.StatusOK {
		t.Fatalf("same-origin POST must work without allowlist: %d", w.Code)
	}
}
