package registry

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPHandlerRequiresRPCToken(t *testing.T) {
	t.Setenv("RPC_TOKEN", "test-rpc-token")
	r := New(0)

	w := httptest.NewRecorder()
	r.HTTPHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/registry/services", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing rpc-token = %d, want 401", w.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/registry/services", nil)
	req.Header.Set("rpc-token", "test-rpc-token")
	w = httptest.NewRecorder()
	r.HTTPHandler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid rpc-token = %d, want 200", w.Code)
	}
}
