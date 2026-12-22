package middleware

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// rateBucket is a mutex-protected token bucket for per-IP rate limiting.
// Previously used lock-free atomic operations, but the refill+consume logic
// was not atomic across goroutines — multiple goroutines each added tokens
// based on the same lastRefill timestamp, effectively multiplying the refill
// rate by the concurrency level and making the limiter ineffective.
type rateBucket struct {
	mu         sync.Mutex
	tokens     int64
	maxTokens  int64
	refillRate int64
	lastRefill int64
}

func newRateBucket(rps float64, burst int) *rateBucket {
	return &rateBucket{
		tokens:     int64(burst) * 1000,
		maxTokens:  int64(burst) * 1000,
		refillRate: int64(rps * 1000),
		lastRefill: time.Now().UnixNano(),
	}
}

func (b *rateBucket) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().UnixNano()
	elapsed := now - b.lastRefill
	if elapsed > 0 {
		add := elapsed * b.refillRate / 1e9
		b.tokens += add
		if b.tokens > b.maxTokens {
			b.tokens = b.maxTokens
		}
		b.lastRefill = now
	}

	if b.tokens < 1000 {
		return false
	}
	b.tokens -= 1000
	return true
}

// LocalRateLimiter is a per-IP token-bucket limiter with a background cleanup
// loop that evicts idle buckets. The loop has an explicit stop signal, so the
// limiter must be closed (defer limiter.Close()) when the owner shuts down.
type LocalRateLimiter struct {
	limiters *sync.Map
	stopCh   chan struct{}
	stopOnce sync.Once
	rps      float64
	burst    int
}

// NewLocalRateLimiter starts a local limiter and its cleanup goroutine.
func NewLocalRateLimiter(rps float64, burst int) *LocalRateLimiter {
	l := &LocalRateLimiter{
		limiters: &sync.Map{},
		stopCh:   make(chan struct{}),
		rps:      rps,
		burst:    burst,
	}
	go l.cleanupLoop()
	return l
}

// cleanupLoop evicts buckets idle for more than 10 minutes. It exits on Close().
func (l *LocalRateLimiter) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			now := time.Now().UnixNano()
			l.limiters.Range(func(key, value any) bool {
				bucket := value.(*rateBucket)
				bucket.mu.Lock()
				last := bucket.lastRefill
				bucket.mu.Unlock()
				if now-last > 10*int64(time.Minute) {
					l.limiters.Delete(key)
				}
				return true
			})
		case <-l.stopCh:
			return
		}
	}
}

// Allow consumes one token for ip without going through Gin (local fallback).
func (l *LocalRateLimiter) Allow(ip string) bool {
	val, _ := l.limiters.LoadOrStore(ip, newRateBucket(l.rps, l.burst))
	return val.(*rateBucket).allow()
}

// Close stops the cleanup goroutine. Safe to call multiple times.
func (l *LocalRateLimiter) Close() error {
	l.stopOnce.Do(func() { close(l.stopCh) })
	return nil
}

// Middleware returns the gin handler backed by this limiter.
func (l *LocalRateLimiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()
		val, _ := l.limiters.LoadOrStore(ip, newRateBucket(l.rps, l.burst))
		bucket := val.(*rateBucket)
		if !bucket.allow() {
			c.JSON(http.StatusTooManyRequests, gin.H{"code": 500101, "msg": "rate limit exceeded"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// RedisRateLimiter returns a distributed sliding-window rate limiter using Redis.
// If Redis is unavailable it falls back to a per-process local token bucket.
func RedisRateLimiter(rdb *redis.Client, maxReqs int, window time.Duration) gin.HandlerFunc {
	ctx := context.Background()

	// Lua script for atomic sliding window check
	script := redis.NewScript(`
		local key = KEYS[1]
		local max_reqs = tonumber(ARGV[1])
		local window = tonumber(ARGV[2])
		local now = tonumber(ARGV[3])

		-- Remove expired entries
		redis.call('ZREMRANGEBYSCORE', key, 0, now - window)

		-- Count current requests
		local count = redis.call('ZCARD', key)

		if count < max_reqs then
			-- Add current request
			redis.call('ZADD', key, now, ARGV[4])
			redis.call('EXPIRE', key, math.ceil(window / 1000))
			return 1
		else
			return 0
		end
	`)

	// Local fallback keeps rate limiting active when Redis is unavailable.
	burst := maxReqs
	if burst < 1 {
		burst = 1
	}
	fallback := NewLocalRateLimiter(float64(maxReqs)/window.Seconds(), burst)
	return func(c *gin.Context) {
		ip := c.ClientIP()
		key := constant.RedisKey(fmt.Sprintf("ratelimit:%s", ip))
		now := time.Now().UnixMilli()

		result, err := script.Run(ctx, rdb, []string{key}, maxReqs, window.Milliseconds(), now, util.GenerateUUID()).Int()
		if err != nil {
			if !fallback.Allow(ip) {
				c.JSON(http.StatusTooManyRequests, gin.H{"code": 500101, "msg": "rate limit exceeded"})
				c.Abort()
				return
			}
			c.Next()
			return
		}

		if result == 0 {
			c.JSON(http.StatusTooManyRequests, gin.H{"code": 500101, "msg": "rate limit exceeded"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// RedisRateLimiterWithPrefix is like RedisRateLimiter but namespaces the Redis
// key so an endpoint can have its own quota instead of sharing the global
// per-IP bucket (e.g. the public avatar upload endpoint).
func RedisRateLimiterWithPrefix(rdb *redis.Client, keyPrefix string, maxReqs int, window time.Duration) gin.HandlerFunc {
	ctx := context.Background()
	script := redis.NewScript(`
		local key = KEYS[1]
		local max_reqs = tonumber(ARGV[1])
		local window = tonumber(ARGV[2])
		local now = tonumber(ARGV[3])
		redis.call('ZREMRANGEBYSCORE', key, 0, now - window)
		if redis.call('ZCARD', key) < max_reqs then
			redis.call('ZADD', key, now, now .. '-' .. math.random(100000))
			redis.call('EXPIRE', key, math.ceil(window / 1000))
			return 1
		end
		return 0
	`)
	return func(c *gin.Context) {
		ip := c.ClientIP()
		key := constant.RedisKey(fmt.Sprintf("%s%s", keyPrefix, ip))
		now := time.Now().UnixMilli()
		result, err := script.Run(ctx, rdb, []string{key}, maxReqs, window.Milliseconds(), now).Int()
		if err != nil {
			c.Next() // fail open
			return
		}
		if result == 0 {
			c.JSON(http.StatusTooManyRequests, gin.H{"code": 500101, "msg": "rate limit exceeded"})
			c.Abort()
			return
		}
		c.Next()
	}
}
