package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/joho/godotenv"

	commonconfig "github.com/aqi/qlink-server/internal/common/config"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/middleware"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/registry"
	"github.com/aqi/qlink-server/internal/common/telemetry"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/shop/component"
	"github.com/aqi/qlink-server/internal/shop/config"
	"github.com/aqi/qlink-server/internal/shop/controller"
	"github.com/aqi/qlink-server/internal/shop/listener"
	"github.com/aqi/qlink-server/internal/shop/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

const serviceName = "qlink-shop"

func main() {
	godotenv.Load()

	shutdown := telemetry.Setup(serviceName)
	defer telemetry.ShutdownWithTimeout(shutdown)

	// Startup security checks
	if err := util.ValidateJWTSecret(); err != nil {
		log.Fatalf("[FATAL] %v", err)
	}

	port := getEnv("PORT", "8005")
	mysqlHost := getEnv("MYSQL_HOST", "localhost")
	mysqlPort := getEnv("MYSQL_PORT", "3306")
	mysqlUser := getEnv("MYSQL_USER", "root")
	mysqlPwd := getEnv("MYSQL_PWD", "")
	redisHost := getEnv("REDIS_HOST", "localhost")
	redisPort := getEnv("REDIS_PORT", "26379")
	redisPwd := getEnv("REDIS_PWD", "")
	rabbitURL := getEnv("RABBITMQ_URL", "")

	// Shop DB
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/aqicloud_shop?charset=utf8mb4&parseTime=True&loc=Local&timeout=5s&readTimeout=30s&writeTimeout=30s",
		mysqlUser, mysqlPwd, mysqlHost, mysqlPort)
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatalf("connect shop db failed: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(10)
		sqlDB.SetMaxIdleConns(4)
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

	// Setup MQ
	if rmq != nil {
		config.SetupExchangesAndQueues(rmq)
	}

	// Payment strategies
	payCfg := component.PayConfigFromEnv()
	payFactory := component.NewPayFactory()
	payFactory.Register("ALI_PAY", component.NewAliPayStrategy(&payCfg))
	payFactory.Register("WECHAT_PAY", component.NewWechatPayStrategy(&payCfg))
	if payCfg.AliEnabled() {
		log.Println("Alipay sandbox enabled")
	} else {
		log.Println("Alipay sandbox not configured, using mock mode")
	}
	if payCfg.WechatEnabled() {
		log.Println("WeChat Pay sandbox enabled")
	} else {
		log.Println("WeChat Pay sandbox not configured, using mock mode")
	}

	// Services
	productSvc := service.NewProductService(db)
	orderSvc := service.NewOrderService(db, rdb, rmq, payFactory)

	// Start MQ listeners
	if rmq != nil {
		listener.StartOrderListeners(rmq, orderSvc)
		log.Println("Order MQ listeners started")
	}

	// Controllers
	productCtrl := controller.NewProductController(productSvc)
	orderCtrl := controller.NewOrderController(orderSvc)
	callbackCtrl := controller.NewCallbackController(rdb, rmq, &payCfg, db)

	// Gin router
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.SetTrustedProxies([]string{"127.0.0.1", "::1", "172.17.0.0/16", "172.21.0.0/16"})
	r.Use(telemetry.HTTPMiddleware(serviceName))
	r.GET("/metrics", telemetry.MetricsHandler())
	r.Use(middleware.CorsMiddleware())

	// Health check (Docker HEALTHCHECK)
	r.GET("/health", middleware.HealthHandler("shop"))
	r.GET("/readyz", middleware.ReadyHandler("shop", middleware.GormReady(db), middleware.RedisReady(rdb), middleware.RabbitReady(rmq)))

	// Public endpoints
	r.GET("/api/product/v1/list", productCtrl.List)
	r.GET("/api/product/v1/detail/:product_id", productCtrl.Detail)
	r.Any("/api/callback/order/v1/wechat", callbackCtrl.WechatCallback)
	r.Any("/api/callback/order/v1/alipay", callbackCtrl.AlipayCallback)

	// Protected endpoints
	auth := r.Group("")
	auth.Use(interceptor.LoginInterceptor())
	{
		auth.GET("/api/order/v1/get_token", orderCtrl.GetToken)
		auth.POST("/api/order/v1/page", orderCtrl.Page)
		auth.GET("/api/order/v1/query_state", orderCtrl.QueryState)
		auth.POST("/api/order/v1/confirm", orderCtrl.Confirm)
	}

	// Service Registry (replaces Nacos)
	reg := registry.New(30 * time.Second)
	reg.Register(&registry.ServiceInstance{
		ServiceName: "aqicloud-shop",
		Host:        getEnv("HOST", "localhost"),
		Port:        port,
	})

	srv := commonconfig.NewHTTPServer(port, r)
	log.Printf("Shop service starting on port %s", port)
	if err := commonconfig.RunHTTPServer(context.Background(), srv, reg.Stop); err != nil {
		log.Fatalf("server start failed: %v", err)
	}
}

func getEnv(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
