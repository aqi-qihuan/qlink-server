package guest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func newTestRouter(cfg Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewController(cfg)
	g := r.Group("/api/guest/v1", EnabledMiddleware(cfg))
	{
		g.GET("/config", ctrl.Config)
		g.GET("/sample/links", ctrl.SampleLinks)
		g.GET("/sample/stats", ctrl.SampleStats)
		g.GET("/sample/abtest", ctrl.SampleABTest)
		g.GET("/sample/account", ctrl.SampleAccount)
		g.POST("/ask", ctrl.Ask)
	}
	return r
}

func TestGuestDisabledFailClosed(t *testing.T) {
	r := newTestRouter(DefaultConfig())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/guest/v1/config", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("disabled guest = %d, want 404", w.Code)
	}
}

func TestGuestSampleResponsesFlagged(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	r := newTestRouter(cfg)
	for _, path := range []string{"/api/guest/v1/config", "/api/guest/v1/sample/links", "/api/guest/v1/sample/stats", "/api/guest/v1/sample/abtest", "/api/guest/v1/sample/account"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, w.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s invalid json: %v", path, err)
		}
		if body["sample"] != true || body["code"] != float64(0) {
			t.Fatalf("%s missing sample:true: %v", path, body)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/guest/v1/sample/links", nil))
	if !bytes.Contains(w.Body.Bytes(), []byte("example.invalid")) {
		t.Fatalf("sample links must use reserved domain: %s", w.Body.String())
	}
}

func TestGuestAskControlledEnumAndMode(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	r := newTestRouter(cfg)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/guest/v1/ask", bytes.NewBufferString(`{"question":"stats"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("ask = %d %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data := body["data"].(map[string]any)
	if body["sample"] != true || data["mode"] != "rule" || data["notice"] == "" {
		t.Fatalf("ask must declare sample:true and rule mode: %v", body)
	}

	// Free text / real data must be rejected.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/guest/v1/ask", bytes.NewBufferString(`{"question":"tell me account 13900002026"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("uncontrolled question = %d, want 400", w.Code)
	}
}

func TestGuestToolsSampleOnly(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	gin.SetMode(gin.TestMode)
	r := gin.New()
	ctrl := NewController(cfg)
	r.GET("/api/guest/v1/tools", ctrl.GuestTools)
	r.POST("/api/guest/v1/tools/call", ctrl.GuestToolCall)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/guest/v1/tools", nil))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != 200 || body["sample"] != true {
		t.Fatalf("guest tools must be sample:true: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/guest/v1/tools/call", bytes.NewBufferString(`{"name":"sample_intent_search","arguments":{"intent":"docs"}}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data := body["data"].(map[string]any)
	if w.Code != 200 || body["sample"] != true || data["mode"] != "rule" || data["count"].(float64) != 1 {
		t.Fatalf("guest tool call failed: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/guest/v1/tools/call", bytes.NewBufferString(`{"name":"link_create","arguments":{}}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("real tool names must be rejected for guest: %d", w.Code)
	}
}
