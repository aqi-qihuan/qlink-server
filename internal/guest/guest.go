package guest

import (
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// Config is the explicit guest-demo contract: feature flags, retention,
// limits and unlock triggers. Guest data is strictly L0 example data.
type Config struct {
	Enabled        bool     `json:"enabled"`
	RetentionHours int      `json:"retentionHours"`
	MaxDrafts      int      `json:"maxDrafts"`
	SampleDomain   string   `json:"sampleDomain"`
	ReadRatePerMin int      `json:"readRatePerMin"`
	AIRatePerMin   int      `json:"aiRatePerMin"`
	FeatureScope   []string `json:"featureScope"`
	UnlockTriggers []string `json:"unlockTriggers"`
	Notice         string   `json:"notice"`
}

// DefaultConfig is fail-closed: the guest layer is off unless explicitly
// enabled by GUEST_DEMO_ENABLED=true.
func DefaultConfig() Config {
	return Config{
		Enabled:        false,
		RetentionHours: 24,
		MaxDrafts:      20,
		SampleDomain:   "example.invalid",
		ReadRatePerMin: 120,
		AIRatePerMin:   10,
		FeatureScope: []string{
			"browse_samples", "create_local_draft", "delete_local_draft",
			"sample_stats", "sample_abtest", "sample_account", "guided_ask",
		},
		UnlockTriggers: []string{
			"save_history", "cross_device_sync", "create_real_link",
			"custom_domain", "password", "ab_test", "export",
			"api_token", "orders", "account_center",
		},
		Notice: "游客演示模式：仅展示 L0 示例数据，草稿仅保存在本机并在 24 小时后自动清除；登录后可迁移到账号。",
	}
}

// ConfigFromEnv reads guest-demo settings from the environment.
func ConfigFromEnv() Config {
	cfg := DefaultConfig()
	if v := strings.TrimSpace(os.Getenv("GUEST_DEMO_ENABLED")); strings.EqualFold(v, "true") || v == "1" {
		cfg.Enabled = true
	}
	if v, err := strconv.Atoi(os.Getenv("GUEST_RETENTION_HOURS")); err == nil && v > 0 && v <= 168 {
		cfg.RetentionHours = v
	}
	if v, err := strconv.Atoi(os.Getenv("GUEST_MAX_DRAFTS")); err == nil && v > 0 && v <= 100 {
		cfg.MaxDrafts = v
	}
	if v, err := strconv.Atoi(os.Getenv("GUEST_READ_RATE_PER_MIN")); err == nil && v > 0 {
		cfg.ReadRatePerMin = v
	}
	if v, err := strconv.Atoi(os.Getenv("GUEST_AI_RATE_PER_MIN")); err == nil && v > 0 {
		cfg.AIRatePerMin = v
	}
	return cfg
}

// EnabledMiddleware enforces the guest-demo feature switch (fail-closed).
func EnabledMiddleware(cfg Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !cfg.Enabled {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
				"code": http.StatusNotFound, "data": nil, "msg": "guest demo disabled", "sample": true,
			})
			return
		}
		c.Next()
	}
}

// writeSample writes a uniform guest response explicitly flagged as sample.
func writeSample(c *gin.Context, data any) {
	c.JSON(http.StatusOK, gin.H{
		"code": 0, "data": data, "msg": "", "sample": true,
	})
}

func writeSampleError(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, gin.H{
		"code": status, "data": nil, "msg": msg, "sample": true,
	})
}
