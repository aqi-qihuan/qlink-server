package controller

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/aqi/qlink-server/internal/common/constant"
)

// TestDispatch_ExpiredLinkGone verifies an expired link returns 410 on the
// cached hot path (expired unix timestamp stored in the redirect cache).
func TestDispatch_ExpiredLinkGone(t *testing.T) {
	f := newDispatchFixture(t)
	code := "0expire0a"
	key := constant.FormatShortLinkCacheKey(code)
	expired := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	if err := f.rdb.HSet(t.Context(), key,
		"url", "https://example.com",
		"del", "0", "state", "ACTIVE", "account_no", "1", "expired", expired).Err(); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	w := f.request(code)
	if w.Code != http.StatusGone {
		t.Fatalf("expired dispatch = %d, want 410 (body=%s)", w.Code, w.Body.String())
	}
}

// TestPreview_HidesPasswordProtectedURL verifies the preview endpoint never
// exposes the destination URL of a password-protected link.
func TestPreview_HidesPasswordProtectedURL(t *testing.T) {
	f := newDispatchFixture(t)
	code := "0previewa"
	key := constant.FormatShortLinkCacheKey(code)
	if err := f.rdb.HSet(t.Context(), key,
		"url", "https://secret.example/target",
		"del", "0", "state", "ACTIVE", "password", "$2a$10$hash").Err(); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	ctrl := NewLinkPublicController(f.dbs, f.rdb)
	r := gin.New()
	r.GET("/preview/:code", ctrl.Preview)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/preview/"+code, nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "secret.example") || strings.Contains(body, "original_url") {
		t.Fatalf("preview leaked destination URL: %s", body)
	}
	if !strings.Contains(body, `"has_password":true`) {
		t.Fatalf("preview missing has_password flag: %s", body)
	}
}
