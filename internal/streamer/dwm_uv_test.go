package streamer

import (
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// TestCheckUniqueVisitor_RedisSetFailure: the date-refresh SET error used to
// be ignored, so a Redis outage could silently drop or inflate UV counts.
func TestCheckUniqueVisitor_RedisSetFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close() // force SETNX to fail

	j := &DWMUVJob{rdb: rdb}
	raw := []byte(fmt.Sprintf(`{"udid":"u1","visitTime":%d}`, time.Now().UnixMilli()))
	unique, err := j.checkUniqueVisitor(t.Context(), raw)
	if err == nil {
		t.Fatal("expected error when Redis is down")
	}
	if unique {
		t.Error("must not report a unique visitor when state write failed")
	}
}

func TestCheckUniqueVisitor_FirstAndRepeat(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	j := &DWMUVJob{rdb: rdb}
	raw := []byte(fmt.Sprintf(`{"udid":"u2","visitTime":%d}`, time.Now().UnixMilli()))
	first, err := j.checkUniqueVisitor(t.Context(), raw)
	if err != nil || !first {
		t.Fatalf("first visit: unique=%v err=%v", first, err)
	}
	repeat, err := j.checkUniqueVisitor(t.Context(), raw)
	if err != nil || repeat {
		t.Fatalf("repeat visit: unique=%v err=%v", repeat, err)
	}
	if ttl := mr.TTL("streamer:uv:u2"); ttl <= 0 {
		t.Errorf("UV key must have a TTL, got %v", ttl)
	}
}
