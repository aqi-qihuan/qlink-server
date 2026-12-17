package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/link/request"
)

// TestAcquireCodeLock_RedisError: a Redis failure must surface as an error,
// not as "lock not acquired" — otherwise callers recurse forever (P0-1).
func TestAcquireCodeLock_RedisError(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close() // force all commands to fail

	svc := &ShortLinkService{rdb: rdb}
	acquired, err := svc.acquireCodeLock("0abcdef0", 1)
	if err == nil {
		t.Fatal("expected error when Redis is down")
	}
	if acquired {
		t.Error("acquired must be false on Redis error")
	}
}

// TestHandleAddShortLink_RedisFailureNoRecursion: the old implementation
// called HandleAddShortLink recursively on Redis failure with no bound,
// eventually overflowing the stack. With a down Redis it must return
// promptly (false → MQ nack/retry) rather than spinning.
func TestHandleAddShortLink_RedisFailureNoRecursion(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close()

	svc := &ShortLinkService{rdb: rdb}
	content, _ := json.Marshal(request.ShortLinkAddRequest{
		Code: "0abcdef0", OriginalUrl: "https://example.com",
	})
	msg := &model.EventMessage{
		Content:          string(content),
		AccountNo:        1,
		EventMessageType: string(enums.SHORT_LINK_ADD_LINK),
	}

	done := make(chan bool, 1)
	go func() { done <- svc.HandleAddShortLink(msg) }()
	select {
	case ok := <-done:
		if ok {
			t.Error("HandleAddShortLink must fail when Redis is down")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HandleAddShortLink did not return — recursion/infinite retry regression")
	}
}

// TestErrorCodeCollisionSentinel: the collision signal must be identifiable
// with errors.Is so the retry loop can distinguish it from real failures.
func TestErrorCodeCollisionSentinel(t *testing.T) {
	if errCodeCollision == nil {
		t.Fatal("errCodeCollision sentinel missing")
	}
	if errCodeCollision.Error() == "" {
		t.Error("errCodeCollision has empty message")
	}
}

// TestNormalizeShortDomain: only the host chosen in the UI may be persisted.
// Legacy MQ payloads carried domainType in the domain field; those must not
// become a short-link host like https://OFFICIAL/<code>.
func TestNormalizeShortDomain(t *testing.T) {
	cases := map[string]string{
		"aqi125.cn":          "https://aqi125.cn",
		" https://g1.fit/ ":  "https://g1.fit",
		"http://devsq.cn":    "https://devsq.cn",
		"OFFICIAL":           "",
		"CUSTOM":             "",
		"":                   "",
		"https://bad.host/x": "",
		"localhost":          "",
	}
	for in, want := range cases {
		if got := normalizeShortDomain(in); got != want {
			t.Errorf("normalizeShortDomain(%q) = %q, want %q", in, got, want)
		}
	}
}
