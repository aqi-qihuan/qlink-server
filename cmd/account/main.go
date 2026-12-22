package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/joho/godotenv"

	"github.com/aqi/qlink-server/internal/account/config"
	"github.com/aqi/qlink-server/internal/account/controller"
	"github.com/aqi/qlink-server/internal/account/listener"
	"github.com/aqi/qlink-server/internal/account/service"
	commonconfig "github.com/aqi/qlink-server/internal/common/config"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/middleware"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/registry"
	"github.com/aqi/qlink-server/internal/common/scheduler"
	"github.com/aqi/qlink-server/internal/common/sms"
	"github.com/aqi/qlink-server/internal/common/storage"
	"github.com/aqi/qlink-server/internal/common/telemetry"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

const serviceName = "qlink-account"

func main() {
	godotenv.Load()

	shutdown := telemetry.Setup(serviceName)
	defer telemetry.ShutdownWithTimeout(shutdown)

	// Startup security checks
	if err := util.ValidateJWTSecret(); err != nil {
		log.Fatalf("[FATAL] %v", err)
	}

	port := getEnv("PORT", "8001")
	mysqlHost := getEnv("MYSQL_HOST", "localhost")
	mysqlPort := getEnv("MYSQL_PORT", "3306")
	mysqlUser := getEnv("MYSQL_USER", "root")
	mysqlPwd := getEnv("MYSQL_PWD", "")
	redisHost := getEnv("REDIS_HOST", "localhost")
	redisPort := getEnv("REDIS_PORT", "26379")
	redisPwd := getEnv("REDIS_PWD", "")
	rabbitURL := getEnv("RABBITMQ_URL", "")
	rpcToken := getEnv("RPC_TOKEN", "rpc-token-default")
	shopServiceURL := getEnv("SHOP_SERVICE", "http://localhost:8005")
	storageType := getEnv("STORAGE_TYPE", "local") // "local" or "rustfs"

	// Account DB
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/aqicloud_account?charset=utf8mb4&parseTime=True&loc=Local&timeout=5s&readTimeout=30s&writeTimeout=30s",
		mysqlUser, mysqlPwd, mysqlHost, mysqlPort)
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatalf("connect account db failed: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(15) // budget with MySQL max_connections=200
		sqlDB.SetMaxIdleConns(5)
	}

	// Traffic tables (traffic_0, traffic_1) are in the same aqicloud_account database
	// Sharding is done at the application layer by table name
	trafficDBs := []*gorm.DB{db, db}

	// Redis
	rdb := redis.NewClient(&redis.Options{
		Addr:     fmt.Sprintf("%s:%s", redisHost, redisPort),
		Password: redisPwd,
	})

	// RabbitMQ
	rmq, err := mq.NewRabbitMQ(rabbitURL)
	if err != nil {
		log.Fatalf("rabbitmq connect failed: %v (required dependency, exiting for supervisor restart)", err)
	}
	// P0-4: exit non-zero on connection loss so systemd restarts us with a
	// fresh connection and re-declared topology; never idle with dead consumers.
	if rmq != nil {
		go rmq.FailOnFatal()
	}

	// Setup MQ exchanges and queues
	if rmq != nil {
		config.SetupExchangesAndQueues(rmq)
	}

	// SMS provider
	smsProvider := getEnv("SMS_PROVIDER", "log") // "log", "alibaba", "tencent"
	smsProv := sms.NewProvider(smsProvider, map[string]string{
		"access_key":    getEnv("SMS_ACCESS_KEY", ""),
		"access_secret": getEnv("SMS_ACCESS_SECRET", ""),
		"sign_name":     getEnv("SMS_SIGN_NAME", "AqiCloud"),
		"app_id":        getEnv("SMS_APP_ID", ""),
		"secret_id":     getEnv("SMS_SECRET_ID", ""),
		"secret_key":    getEnv("SMS_SECRET_KEY", ""),
	})

	// OAuth (optional, enabled via OAUTH_GOOGLE_CLIENT_ID etc.)
	oauthCfg := config.LoadOAuthConfig()

	// Services
	notifySvc := service.NewNotifyService(rdb, smsProv)
	accountSvc := service.NewAccountService(db, rdb, rmq, notifySvc)
	trafficSvc := service.NewTrafficService(trafficDBs, rdb, rmq, shopServiceURL, db)
	apiTokenSvc := service.NewApiTokenService(db)

	// Start MQ listeners
	if rmq != nil {
		listener.StartTrafficListeners(rmq, trafficSvc)
		log.Println("Traffic MQ listeners started")
	}

	// Scheduler (replaces XXL-JOB). Tasks are registered below after all
	// dependencies (including storage) are ready, then started once.
	sched := scheduler.New()
	sched.SetRedis(rdb)
	sched.Register(&scheduler.Task{
		Name:     "trafficExpiredHandler",
		Interval: 1 * time.Hour,
		Handler:  trafficSvc.DeleteExpireTraffic,
	})

	// Service Registry (replaces Nacos)
	reg := registry.New(30 * time.Second)
	reg.Register(&registry.ServiceInstance{
		ServiceName: "aqicloud-account",
		Host:        getEnv("HOST", "localhost"),
		Port:        port,
	})

	// SMS provider guard: never fall back to the dev log provider in prod.
	if getEnv("APP_ENV", "dev") == "prod" && getEnv("SMS_PROVIDER", "log") == "log" {
		log.Fatalf("[FATAL] SMS_PROVIDER=log is not allowed in production (verification codes would be logged)")
	}

	// File storage
	var store storage.Storage
	switch storageType {
	case "rustfs":
		rustfsEndpoint := getEnv("RUSTFS_ENDPOINT", "localhost:9000")
		rustfsBucket := getEnv("RUSTFS_BUCKET", "aqicloud-link")
		rustfsAccessKey := getEnv("RUSTFS_ACCESS_KEY", "")
		rustfsSecretKey := getEnv("RUSTFS_SECRET_KEY", "")
		rustfsPublicURL := getEnv("RUSTFS_PUBLIC_URL", "http://localhost:9010/aqicloud-link")
		useSSL := getEnv("RUSTFS_USE_SSL", "false") == "true"
		rustfsStore, err := storage.NewRustFSStorage(rustfsEndpoint, rustfsBucket, rustfsAccessKey, rustfsSecretKey, rustfsPublicURL, useSSL)
		if err != nil {
			log.Fatalf("invalid RUSTFS_ENDPOINT %q: %v", rustfsEndpoint, err)
		}
		store = rustfsStore
		log.Printf("Using RustFS storage: %s/%s", rustfsEndpoint, rustfsBucket)
	default:
		localPath := getEnv("UPLOAD_PATH", "/data/uploads")
		localURL := getEnv("UPLOAD_URL", fmt.Sprintf("http://localhost:%s/uploads", port))
		store = storage.NewLocalStorage(localPath, localURL)
		log.Printf("Using local storage: %s", localPath)
	}

	// Periodically clean up avatar objects that are no longer referenced by
	// any account (e.g. upload then abandon registration). Only runs when the
	// backend supports listing; max age avoids touching in-flight uploads.
	if _, ok := store.(*storage.RustFSStorage); ok {
		cleanupSvc := service.NewStorageCleanupService(db, store, 24*time.Hour)
		sched.Register(&scheduler.Task{
			Name:     "orphanAvatarCleanup",
			Interval: 6 * time.Hour,
			Handler:  cleanupSvc.CleanupOrphans,
		})
	}
	sched.Start()

	// Controllers
	accountCtrl := controller.NewAccountController(accountSvc, store)
	trafficCtrl := controller.NewTrafficController(trafficSvc)
	apiTokenCtrl := controller.NewApiTokenController(apiTokenSvc)

	// Gin router
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.SetTrustedProxies([]string{"127.0.0.1", "::1", "172.17.0.0/16", "172.21.0.0/16"})
	r.Use(telemetry.HTTPMiddleware(serviceName))
	r.Use(middleware.CorsMiddleware())
	r.GET("/metrics", telemetry.MetricsHandler())

	// OAuth controller (only active when at least one provider is configured)
	if len(oauthCfg.Providers) > 0 {
		oauthSvc := service.NewOAuthService(db, rdb)
		oauthCtrl := controller.NewOAuthController(oauthSvc, oauthCfg)
		r.GET("/api/account/v1/oauth/providers", oauthCtrl.Providers)
		r.GET("/api/account/v1/oauth/:provider/login", oauthCtrl.Login)
		r.GET("/api/account/v1/oauth/:provider/callback", oauthCtrl.Callback)
		log.Println("OAuth routes registered")
	}
	// Health check (Docker HEALTHCHECK)
	r.GET("/health", middleware.HealthHandler("account"))
	r.GET("/readyz", middleware.ReadyHandler("account", middleware.GormReady(db), middleware.RedisReady(rdb), middleware.RabbitReady(rmq)))

	// Serve uploaded files (local storage only)
	if storageType == "local" {
		localPath := getEnv("UPLOAD_PATH", "/data/uploads")
		r.Static("/uploads", localPath)
	}

	// Public endpoints (no login required)
	r.POST("/api/account/v1/register", accountCtrl.Register)
	r.POST("/api/account/v1/login",
		middleware.RedisRateLimiterWithPrefix(rdb, "ratelimit:login:", 10, 60*time.Second),
		accountCtrl.Login)
	// Avatar upload happens before registration (user has no account/token yet),
	// so it cannot require login. Apply a dedicated per-IP quota to prevent abuse.
	r.POST("/api/account/v1/upload",
		middleware.RedisRateLimiterWithPrefix(rdb, "ratelimit:upload:", 10, 60*time.Second),
		accountCtrl.Upload)
	r.GET("/api/notify/v1/captcha", accountCtrl.Captcha(notifySvc))
	r.POST("/api/notify/v1/send_code", accountCtrl.SendCode(notifySvc))
	// Backward-compatible aliases (Java legacy paths)
	r.GET("/api/account/v1/captcha", accountCtrl.Captcha(notifySvc))
	r.POST("/api/account/v1/send_code", accountCtrl.SendCode(notifySvc))
	r.POST("/api/traffic/v1/reduce", middleware.RpcTokenMiddleware(rpcToken), trafficCtrl.Reduce)   // RPC internal
	r.POST("/api/traffic/v1/confirm", middleware.RpcTokenMiddleware(rpcToken), trafficCtrl.Confirm) // RPC internal

	// Protected endpoints (login required)
	auth := r.Group("")
	auth.Use(interceptor.LoginInterceptor())
	{
		auth.GET("/api/account/v1/detail", accountCtrl.Detail)
		auth.POST("/api/account/v1/update", accountCtrl.Update)
		auth.GET("/api/traffic/v1/page", trafficCtrl.Page)
		auth.GET("/api/traffic/v1/detail/:trafficId", trafficCtrl.Detail)
		auth.GET("/api/traffic/v1/claim_free", trafficCtrl.ClaimFree)

		// API Token management
		apiToken := auth.Group("/api/account/v1/api_token")
		{
			apiToken.POST("/create", apiTokenCtrl.Create)
			apiToken.POST("/list", apiTokenCtrl.List)
			apiToken.POST("/delete", apiTokenCtrl.Delete)
		}
	}

	srv := commonconfig.NewHTTPServer(port, r)
	log.Printf("Account service starting on port %s", port)
	if err := commonconfig.RunHTTPServer(context.Background(), srv, sched.Stop, reg.Stop); err != nil {
		log.Fatalf("server start failed: %v", err)
	}
}

func getEnv(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
