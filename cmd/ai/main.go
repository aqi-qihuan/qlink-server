package main

import (
	"context"
	"log"
	"os"

	"github.com/joho/godotenv"

	aiconfig "github.com/aqi/qlink-server/internal/ai/config"
	"github.com/aqi/qlink-server/internal/ai/handler"
	"github.com/aqi/qlink-server/internal/common/config"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/middleware"
	"github.com/aqi/qlink-server/internal/common/telemetry"
	"github.com/gin-gonic/gin"
)

const serviceName = "qlink-ai"

func main() {
	godotenv.Load()

	shutdown := telemetry.Setup(serviceName)
	defer telemetry.ShutdownWithTimeout(shutdown)

	port := getEnv("PORT", "8006")

	cfg := aiconfig.DefaultConfig()
	cm, err := cfg.NewChatModel()
	if err != nil {
		log.Fatalf("init chat model failed: %v", err)
	}
	aiHandler := handler.NewAIHandler(cm)

	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.SetTrustedProxies([]string{"127.0.0.1", "::1", "172.17.0.0/16", "172.21.0.0/16"})
	r.Use(telemetry.HTTPMiddleware(serviceName))
	r.GET("/metrics", telemetry.MetricsHandler())
	r.Use(middleware.CorsMiddleware())

	// Health check (Docker HEALTHCHECK)
	r.GET("/health", middleware.HealthHandler("ai"))
	r.GET("/readyz", middleware.ReadyHandler("ai"))

	api := r.Group("/api")
	{
		ai := api.Group("/ai/v1")
		ai.Use(interceptor.LoginInterceptor())
		{
			ai.POST("/recommend", aiHandler.Recommend)
			ai.POST("/analytics", aiHandler.Analytics)
			ai.POST("/check_safety", aiHandler.CheckSafety)
		}
	}

	srv := config.NewHTTPServer(port, r)
	log.Printf("AI service starting on port %s", port)
	if err := config.RunHTTPServer(context.Background(), srv); err != nil {
		log.Fatalf("AI service start failed: %v", err)
	}
}

func getEnv(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
