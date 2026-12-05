package middleware

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// ========== #6 限流器并发安全（mutex 替代有缺陷的 lock-free）==========

func TestRateBucket_AllowRespectsBurst(t *testing.T) {
	b := newRateBucket(0, 1) // burst=1 → 初始 1000 tokens，禁用 refill 保证断言确定性
	assert.True(t, b.allow(), "第 1 次应放行")
	assert.False(t, b.allow(), "burst 耗尽后应拒绝（无 refill 时）")
}

func TestRateBucket_AllowRespectsBurstMultiple(t *testing.T) {
	burst := 5
	b := newRateBucket(0, burst) // 禁用 refill，避免 race 模式下墙钟推进造成偶发放行
	allowed := 0
	for i := 0; i < burst+3; i++ {
		if b.allow() {
			allowed++
		}
	}
	assert.Equal(t, burst, allowed, "初始只应放行 burst 次")
}

func TestRateBucket_ConcurrentNoPanic(t *testing.T) {
	b := newRateBucket(0, 2) // 禁用 refill，只验证并发下 token 消费的原子性
	const N = 200
	var wg sync.WaitGroup
	allowed := int64(0)
	var mu sync.Mutex
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			if b.allow() {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	// 瞬时（elapsed≈0，无 refill）放行的数量不应超过 burst
	assert.LessOrEqual(t, int(allowed), 2, "并发瞬时放行不应超过 burst（修复前 lock-free 会按并发数放大 refill）")
}

// ========== #38 RPC token 常量时间比较 ==========

func TestValidateRPCToken_DefaultRejected(t *testing.T) {
	t.Setenv("RPC_TOKEN", "rpc-token-default")
	err := ValidateRPCToken()
	assert.Error(t, err, "使用默认 rpc-token 应报错（强制要求安全值）")
}

func TestValidateRPCToken_SecureAccepted(t *testing.T) {
	t.Setenv("RPC_TOKEN", "a-secure-random-token-9f3c")
	err := ValidateRPCToken()
	assert.NoError(t, err, "配置了安全 rpc-token 应通过校验")
}

func TestRpcTokenMiddleware_AcceptAndReject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const expected = "rpc-token-secret-xyz"

	ok := false
	r := gin.New()
	r.Use(RpcTokenMiddleware(expected))
	r.GET("/protected", func(c *gin.Context) {
		ok = true
		c.Status(http.StatusOK)
	})

	// 有效 token → 通过
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("rpc-token", expected)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.True(t, ok, "有效 rpc-token 应放行到 handler")
	assert.Equal(t, http.StatusOK, w.Code)

	// 无效 token → 拒绝（且不应进入 handler）
	ok = false
	req2 := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req2.Header.Set("rpc-token", "wrong-token")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	assert.False(t, ok, "无效 rpc-token 不应进入 handler")
}

// ========== LocalRateLimiter 生命周期 ==========

func TestLocalRateLimiterCloseStopsCleanup(t *testing.T) {
	before := runtime.NumGoroutine()
	const n = 20
	limiters := make([]*LocalRateLimiter, n)
	for i := range limiters {
		limiters[i] = NewLocalRateLimiter(1, 10)
	}
	after := runtime.NumGoroutine()
	assert.GreaterOrEqual(t, after-before, n, "每个 limiter 应启动一个 cleanup goroutine")

	for _, l := range limiters {
		assert.NoError(t, l.Close())
		assert.NoError(t, l.Close()) // 幂等
		assert.NotNil(t, l.Middleware())
	}
	// 给调度器时间回收已退出的 goroutine
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), before+2,
		"Close 后 cleanup goroutine 应全部退出（允许 ±2 调度抖动）")
}
