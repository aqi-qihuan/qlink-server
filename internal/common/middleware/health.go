package middleware

import (
	"context"
	"errors"
	"net/http"
	"runtime"

	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// BuildInfo is set at compile time via ldflags.
var (
	Version   = "dev"
	BuildTime = "unknown"
	GitCommit = "unknown"
)

// HealthHandler returns a simple liveness probe handler.
// Usage: r.GET("/health", middleware.HealthHandler("service-name"))
func HealthHandler(service string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":    "ok",
			"service":   service,
			"version":   Version,
			"buildTime": BuildTime,
			"gitCommit": GitCommit,
			"goVersion": runtime.Version(),
		})
	}
}

// ReadyHandler checks critical dependencies before reporting readiness.
// Liveness (/health) stays lightweight; orchestrators should use /readyz
// for healthchecks so a service with dead dependencies is not sent traffic.
func ReadyHandler(service string, checks ...func(context.Context) error) gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, check := range checks {
			if err := check(c.Request.Context()); err != nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "service": service, "error": err.Error()})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready", "service": service})
	}
}

func RedisReady(rdb *redis.Client) func(context.Context) error {
	return func(ctx context.Context) error {
		if rdb == nil {
			return errors.New("redis unavailable")
		}
		return rdb.Ping(ctx).Err()
	}
}

func GormReady(db *gorm.DB) func(context.Context) error {
	return func(ctx context.Context) error {
		if db == nil {
			return errors.New("database unavailable")
		}
		return db.WithContext(ctx).Exec("SELECT 1").Error
	}
}

func RabbitReady(rmq *mq.RabbitMQ) func(context.Context) error {
	return func(ctx context.Context) error {
		if rmq == nil {
			return errors.New("rabbitmq unavailable")
		}
		select {
		case <-rmq.Fatal():
			return errors.New("rabbitmq connection lost")
		default:
			return nil
		}
	}
}
