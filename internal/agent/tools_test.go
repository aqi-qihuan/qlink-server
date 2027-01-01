package agent

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestToolSpecsAndMCPDispatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	want := map[string]bool{
		"link_create": true, "link_resolve": true, "link_insights": true,
		"link_disable": true, "guest_drafts_migrate": true, "link_search_by_intent": true,
	}
	if len(ToolSpecs) != len(want) {
		t.Fatalf("tool count = %d", len(ToolSpecs))
	}
	for _, spec := range ToolSpecs {
		if !want[spec.Name] || len(spec.Constraints) == 0 || spec.Parameters["type"] != "object" {
			t.Fatalf("incomplete tool spec: %+v", spec)
		}
	}
	h := NewHandler(nil, nil, nil, "http://127.0.0.1:8003", "http://127.0.0.1:8002", nil)
	r := gin.New()
	r.POST("/mcp", h.MCP)

	call := func(body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, out := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := out["result"].(map[string]any)["tools"].([]any)
	if code != 200 || len(tools) != 6 || out["result"].(map[string]any)["sample"] != false {
		t.Fatalf("tools/list failed: %v", out)
	}
	code, out = call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"unknown_tool"}}`)
	if code != 400 || out["error"].(map[string]any)["code"].(float64) != -32602 {
		t.Fatalf("unknown tool must be rejected: %v", out)
	}
	_, out = call(`{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	if out["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Fatalf("unknown method must be rejected: %v", out)
	}
}
