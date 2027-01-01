package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/joho/godotenv"

	"github.com/aqi/qlink-server/internal/agent"
	"github.com/aqi/qlink-server/internal/common/alert"
	commonconfig "github.com/aqi/qlink-server/internal/common/config"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/middleware"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/registry"
	"github.com/aqi/qlink-server/internal/common/scheduler"
	"github.com/aqi/qlink-server/internal/common/telemetry"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/guest"
	"github.com/aqi/qlink-server/internal/link/config"
	"github.com/aqi/qlink-server/internal/link/controller"
	"github.com/aqi/qlink-server/internal/link/listener"
	"github.com/aqi/qlink-server/internal/link/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

const serviceName = "qlink-link"

func main() {
	godotenv.Load()

	shutdown := telemetry.Setup(serviceName)
	defer telemetry.ShutdownWithTimeout(shutdown)

	// Startup security checks
	if err := util.ValidateJWTSecret(); err != nil {
		log.Fatalf("[FATAL] %v", err)
	}
	if err := middleware.ValidateRPCToken(); err != nil {
		log.Fatalf("[FATAL] invalid RPC_TOKEN: %v", err)
	}

	port := getEnv("PORT", "8003")
	mysqlHost := getEnv("MYSQL_HOST", "localhost")
	mysqlPort := getEnv("MYSQL_PORT", "3306")
	mysqlUser := getEnv("MYSQL_USER", "root")
	mysqlPwd := getEnv("MYSQL_PWD", "")
	redisHost := getEnv("REDIS_HOST", "localhost")
	redisPort := getEnv("REDIS_PORT", "26379")
	redisPwd := getEnv("REDIS_PWD", "")
	rabbitURL := getEnv("RABBITMQ_URL", "")
	kafkaBrokers := getEnv("KAFKA_BROKERS", "localhost:29092")
	accountAddr := getEnv("ACCOUNT_SERVICE", "http://localhost:8001")
	rpcToken := getEnv("RPC_TOKEN", "")

	// Connect to 3 MySQL datasources (sharded)
	dsn0 := fmt.Sprintf("%s:%s@tcp(%s:%s)/aqicloud_link_0?charset=utf8mb4&parseTime=True&loc=Local&timeout=5s&readTimeout=30s&writeTimeout=30s", mysqlUser, mysqlPwd, mysqlHost, mysqlPort)
	dsn1 := fmt.Sprintf("%s:%s@tcp(%s:%s)/aqicloud_link_1?charset=utf8mb4&parseTime=True&loc=Local&timeout=5s&readTimeout=30s&writeTimeout=30s", mysqlUser, mysqlPwd, mysqlHost, mysqlPort)
	dsnA := fmt.Sprintf("%s:%s@tcp(%s:%s)/aqicloud_link_a?charset=utf8mb4&parseTime=True&loc=Local&timeout=5s&readTimeout=30s&writeTimeout=30s", mysqlUser, mysqlPwd, mysqlHost, mysqlPort)

	db0, err := gorm.Open(mysql.Open(dsn0), &gorm.Config{})
	if err != nil {
		log.Fatalf("connect link_0 failed: %v", err)
	}
	db1, err := gorm.Open(mysql.Open(dsn1), &gorm.Config{})
	if err != nil {
		log.Fatalf("connect link_1 failed: %v", err)
	}
	dbA, err := gorm.Open(mysql.Open(dsnA), &gorm.Config{})
	if err != nil {
		log.Fatalf("connect link_a failed: %v", err)
	}
	dbs := []*gorm.DB{db0, db1, dbA}
	// 配置连接池
	for _, db := range dbs {
		sqlDB, _ := db.DB()
		sqlDB.SetMaxOpenConns(12)
		sqlDB.SetMaxIdleConns(4)
		sqlDB.SetConnMaxLifetime(5 * time.Minute)
	}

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

	// Kafka producer
	kafka := mq.NewKafkaProducer([]string{kafkaBrokers}, "ods_link_visit_topic")

	// Setup MQ exchanges and queues
	if rmq != nil {
		config.SetupExchangesAndQueues(rmq)
	}

	// Service layer (used by MQ listeners)
	shortLinkSvc := service.NewShortLinkService(dbs, rdb, accountAddr, rpcToken)

	// Alert notification
	alerter := alert.NewAlerter()

	// Start MQ listeners
	if rmq != nil {
		listener.StartAddLinkListener(rmq, shortLinkSvc)
		listener.StartAddMappingListener(rmq, shortLinkSvc)
		listener.StartDelLinkListener(rmq, shortLinkSvc)
		listener.StartDelMappingListener(rmq, shortLinkSvc)
		listener.StartUpdateLinkListener(rmq, shortLinkSvc)
		listener.StartUpdateMappingListener(rmq, shortLinkSvc)
		listener.StartErrorListener(rmq, alerter)
		log.Println("All MQ listeners started")
	}

	// AB Test service (uses ds0, non-sharded)
	abTestService := service.NewABTestService(db0, rdb, dbs...)

	// Operation log service (ds0 only, non-sharded audit trail)
	opLogSvc := service.NewOperationLogService(db0)

	// URL Safety Checker
	urlChecker := service.NewURLSafeChecker()

	// Controllers
	shortLinkCtrl := controller.NewShortLinkController(dbs, rdb, rmq, kafka, opLogSvc)
	linkGroupCtrl := controller.NewLinkGroupController(dbs[:2]) // ds0, ds1 only
	domainCtrl := controller.NewDomainController(db0, opLogSvc)
	abTestCtrl := controller.NewABTestController(db0, rdb, dbs...)
	defer kafka.Close()
	linkApiCtrl := controller.NewLinkApiController(dbs, kafka, rdb)
	linkApiCtrl.SetABTestService(abTestService)
	linkPublicCtrl := controller.NewLinkPublicController(dbs, rdb)
	opLogCtrl := controller.NewOperationLogController(opLogSvc)
	batchCtrl := controller.NewBatchController(dbs, rdb, rmq, opLogSvc)
	safeCheckCtrl := controller.NewSafeCheckController(urlChecker)
	abuseCtrl := controller.NewAbuseReportController(db0, opLogSvc)
	brandCtrl := controller.NewBrandConfigController(db0)

	// Gin router
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.SetTrustedProxies([]string{"127.0.0.1", "::1", "172.17.0.0/16", "172.21.0.0/16"})
	r.Use(telemetry.HTTPMiddleware(serviceName))
	r.GET("/metrics", telemetry.MetricsHandler())
	r.Use(middleware.CorsMiddleware())

	// Health check (Docker HEALTHCHECK)
	r.GET("/health", middleware.HealthHandler("link"))
	r.GET("/readyz", middleware.ReadyHandler("link", middleware.GormReady(db0), middleware.RedisReady(rdb), middleware.RabbitReady(rmq)))

	// Short link redirect (hot path, no auth)
	r.GET("/:shortLinkCode", middleware.RedisRateLimiterWithPrefix(rdb, "ratelimit:dispatch:", 100, time.Second), linkApiCtrl.Dispatch)

	// Preview page (public)
	r.GET("/preview/:code", linkPublicCtrl.Preview)

	// ClickHouse for AGI event stream subscriptions (best-effort; dispatcher no-op if unavailable).
	chAddr := getEnv("CLICKHOUSE_ADDR", "clickhouse:8123")
	chConn, chErr := clickhouse.Open(&clickhouse.Options{
		Addr: []string{chAddr},
		Auth: clickhouse.Auth{
			Database: getEnv("CLICKHOUSE_DB", "visit_stats"),
			Username: getEnv("CLICKHOUSE_USER", "default"),
			Password: getEnv("CLICKHOUSE_PWD", ""),
		},
		Protocol:    clickhouse.HTTP,
		DialTimeout: 10 * time.Second,
	})
	if chErr != nil {
		log.Printf("[WARN] ClickHouse unavailable for event stream: %v", chErr)
	} else if err := chConn.Ping(context.Background()); err != nil {
		log.Printf("[WARN] ClickHouse ping failed for event stream: %v", err)
		chConn = nil
	}

	// AGI toolization: Webhook / Stream subscriptions + MCP / Function Calling gateway.
	subs := agent.NewSubscriptionManager(db0, chConn, rdb, getEnv("AGENT_WEBHOOK_ALLOW_PRIVATE", "false") == "true")
	agentHandler := agent.NewHandler(db0, dbs, rdb,
		getEnv("LINK_SELF_BASE", "http://127.0.0.1:"+port),
		getEnv("DATA_SERVICE", "http://127.0.0.1:8002"), subs)
	agentHandler.SetRateLimits(getEnvInt("AGENT_READ_RATE_PER_MIN", 120), getEnvInt("AGENT_WRITE_RATE_PER_MIN", 30))

	// Guest-first L0 demo layer: explicit fail-closed whitelist, no real data.
	guestCfg := guest.ConfigFromEnv()
	guestCtrl := guest.NewController(guestCfg)
	guestGroup := r.Group("/api/guest/v1")
	{
		guestGroup.Use(
			guest.EnabledMiddleware(guestCfg),
			middleware.RedisRateLimiterWithPrefix(rdb, "ratelimit:guest:read:", guestCfg.ReadRatePerMin, time.Minute),
		)
		guestGroup.GET("/config", guestCtrl.Config)
		guestGroup.GET("/sample/links", guestCtrl.SampleLinks)
		guestGroup.GET("/sample/stats", guestCtrl.SampleStats)
		guestGroup.GET("/sample/abtest", guestCtrl.SampleABTest)
		guestGroup.GET("/sample/account", guestCtrl.SampleAccount)
		guestGroup.POST("/ask",
			middleware.RedisRateLimiterWithPrefix(rdb, "ratelimit:guest:ai:", guestCfg.AIRatePerMin, time.Minute),
			guestCtrl.Ask)
		guestGroup.GET("/tools", guestCtrl.GuestTools)
		guestGroup.POST("/tools/call", guestCtrl.GuestToolCall)
	}

	// API routes
	api := r.Group("/api")
	{
		// RPC internal (requires rpc-token)
		api.POST("/link/v1/check", middleware.RpcTokenMiddleware(rpcToken), shortLinkCtrl.Check)

		// Public password verify (no auth)
		api.POST("/public/link/verify-password",
			middleware.RedisRateLimiterWithPrefix(rdb, "ratelimit:verifypwd:", 10, 60*time.Second),
			linkPublicCtrl.VerifyPassword)

		// Public brand config (used by preview page, no auth)
		api.GET("/public/brand_config/:account_no", brandCtrl.PublicGet)

		// Protected routes (login required)
		auth := api.Group("")
		auth.Use(interceptor.LoginInterceptor())
		{
			link := auth.Group("/link/v1")
			{
				link.POST("/add", shortLinkCtrl.Add)
				link.POST("/page", shortLinkCtrl.Page)
				link.POST("/detail", shortLinkCtrl.Detail)
				link.POST("/del", shortLinkCtrl.Del)
				link.POST("/update", shortLinkCtrl.Update)
				link.POST("/status", shortLinkCtrl.Status)
				link.POST("/summary", shortLinkCtrl.Summary)
			}
			group := auth.Group("/group/v1")
			{
				group.POST("/add", linkGroupCtrl.Add)
				group.DELETE("/del/:group_id", linkGroupCtrl.Del)
				group.GET("/detail/:group_id", linkGroupCtrl.Detail)
				group.GET("/list", linkGroupCtrl.List)
				group.PUT("/update", linkGroupCtrl.Update)
			}
			domain := auth.Group("/domain/v1")
			{
				domain.GET("/list", domainCtrl.List)
				domain.POST("/create", domainCtrl.Create)
				domain.POST("/update", domainCtrl.Update)
				domain.POST("/delete", domainCtrl.Delete)
				domain.POST("/status", domainCtrl.Status)
			}
			abTest := auth.Group("/ab_test/v1")
			{
				abTest.POST("/add", abTestCtrl.Create)
				abTest.POST("/page", abTestCtrl.List)
				abTest.POST("/detail", abTestCtrl.Detail)
				abTest.POST("/update", abTestCtrl.Update)
				abTest.POST("/start", abTestCtrl.Start)
				abTest.POST("/stop", abTestCtrl.Stop)
				abTest.POST("/del", abTestCtrl.Delete)
				abTest.POST("/statistics", abTestCtrl.Statistics)
			}

			batch := auth.Group("/link/v1")
			{
				batch.POST("/batch_delete", batchCtrl.Delete)
				batch.POST("/batch_status", batchCtrl.Status)
			}

			opLog := auth.Group("/operation_log/v1")
			{
				opLog.POST("/page", opLogCtrl.Page)
				opLog.GET("/action_types", opLogCtrl.ActionTypes)
			}

			// P3: URL Safety Check
			auth.POST("/link/v1/url_safe_check", safeCheckCtrl.Check)

			// P3: Abuse Report
			abuse := auth.Group("/abuse_report/v1")
			{
				abuse.POST("/create", abuseCtrl.Create)
				abuse.POST("/list", abuseCtrl.List)
			}

			// P3: Brand Configuration
			// AGI tools (401 fail-closed via LoginInterceptor; real account data only)
			ag := auth.Group("/agent/v1")
			{
				ag.GET("/tools", agentHandler.GetTools)
				ag.POST("/call", agentHandler.Call)
				ag.POST("/mcp", agentHandler.MCP)
				agentHandler.RegisterToolAliases(ag)
				subsGroup := ag.Group("/subscriptions")
				{
					subsGroup.POST("/create", subs.Create)
					subsGroup.GET("/list", subs.List)
					subsGroup.POST("/del", subs.Delete)
					subsGroup.GET("/stream", subs.Stream)
					subsGroup.GET("/deliveries", subs.ListDeliveries)
				}
			}

			brand := auth.Group("/brand_config/v1")
			{
				brand.POST("/save", brandCtrl.Save)
				brand.GET("/get", brandCtrl.Get)
				brand.POST("/delete", brandCtrl.Delete)
			}
		}
	}

	// Scheduler: expire old links, reconcile the dual-written tables.
	sched := scheduler.New()
	sched.SetRedis(rdb)
	sched.Register(&scheduler.Task{
		Name:     "expiredLinkCleanup",
		Interval: 1 * time.Hour,
		Handler:  shortLinkSvc.CleanupExpiredLinks,
	})
	sched.Register(&scheduler.Task{
		Name:     "linkTableReconcile",
		Interval: 6 * time.Hour,
		Handler:  shortLinkSvc.ReconcileLinkTables,
	})
	sched.Register(&scheduler.Task{
		Name:     "agentEventDispatch",
		Interval: 10 * time.Second,
		Handler:  func() { subs.DispatchOnce(context.Background()) },
	})
	sched.Register(&scheduler.Task{
		Name:     "agentDeliveryCleanup",
		Interval: 6 * time.Hour,
		Handler:  func() { subs.CleanupDeliveryLogs(30) },
	})
	sched.Start()

	// Service Registry (replaces Nacos)
	reg := registry.New(30 * time.Second)
	reg.Register(&registry.ServiceInstance{
		ServiceName: "aqicloud-link",
		Host:        getEnv("HOST", "localhost"),
		Port:        port,
	})

	srv := commonconfig.NewHTTPServer(port, r)
	log.Printf("Link service starting on port %s", port)
	if err := commonconfig.RunHTTPServer(context.Background(), srv, reg.Stop, sched.Stop); err != nil {
		log.Fatalf("server start failed: %v", err)
	}
}

func getEnvInt(key string, defaultVal int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return defaultVal
}

func getEnv(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
