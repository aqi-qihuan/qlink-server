package agent

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

func TestAgentRateLimitBuckets(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatal(err)
	}
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	h := NewHandler(nil, nil, rdb, "http://127.0.0.1:8003", "http://127.0.0.1:8002", nil)
	h.SetRateLimits(2, 1)

	if !h.allowRate(1001, "link_search_by_intent") || !h.allowRate(1001, "link_resolve") {
		t.Fatal("read tools should be allowed within limit")
	}
	if h.allowRate(1001, "link_search_by_intent") {
		t.Fatal("third read call must be rate limited")
	}
	if !h.allowRate(1001, "link_create") {
		t.Fatal("first write call should be allowed")
	}
	if h.allowRate(1001, "link_disable") {
		t.Fatal("second write call must be rate limited")
	}
	// Another account has an independent bucket
	if !h.allowRate(2002, "link_create") {
		t.Fatal("rate limit must be per account")
	}
	// Tool severity classification
	for _, name := range []string{"link_create", "link_disable", "guest_drafts_migrate"} {
		if !isWriteTool(name) {
			t.Fatalf("%s must be write tool", name)
		}
	}
	if isWriteTool("link_resolve") || isWriteTool("link_insights") || isWriteTool("link_search_by_intent") {
		t.Fatal("read tools misclassified as write")
	}
}

func TestIdempotencyCacheAndValidation(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatal(err)
	}
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	h := NewHandler(nil, nil, rdb, "http://127.0.0.1:8003", "http://127.0.0.1:8002", nil)

	for _, bad := range []string{"", "short", "has space key", "key@invalid", string(make([]byte, 130))} {
		if validIdemKey(bad) {
			t.Fatalf("invalid key accepted: %q", bad)
		}
	}
	key := "idem-valid_123"
	if !validIdemKey(key) {
		t.Fatal("valid key rejected")
	}
	res := ToolEnvelope(gin.H{"code": "ab1c2d0", "title": "demo"})
	h.setIdem(1001, "link_create", key, res)
	if ttl := mr.TTL(idemRedisKey(1001, "link_create", key)); ttl <= 0 || ttl > 10*time.Minute {
		t.Fatalf("unexpected idempotency TTL: %v", ttl)
	}
	cached, ok := h.getIdem(1001, "link_create", key)
	if !ok {
		t.Fatal("idempotency cache miss")
	}
	data := cached["data"].(map[string]any)
	if data["idempotentReplay"] != true || data["code"] != "ab1c2d0" {
		t.Fatalf("replay payload wrong: %v", cached)
	}
	if _, ok := h.getIdem(2002, "link_create", key); ok {
		t.Fatal("idempotency cache must be account-scoped")
	}
	if _, ok := h.getIdem(1001, "guest_drafts_migrate", key); ok {
		t.Fatal("idempotency cache must be tool-scoped")
	}
}
