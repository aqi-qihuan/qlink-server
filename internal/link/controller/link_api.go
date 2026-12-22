package controller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/telemetry"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/link/service"
	"github.com/aqi/qlink-server/internal/link/sharding"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const (
	shortLinkCacheTTL = 10 * time.Minute
	// negativeCacheTTL bounds the window in which a newly created link may
	// still be invisible while its MQ write is in flight. Keep it short so a
	// "create then share immediately" flow recovers in seconds, not minutes.
	negativeCacheTTL = 5 * time.Second
	// negativeCacheField marks a cache entry as "DB lookup missed" instead of
	// reusing del=1, which is the state of a genuinely deleted/locked link.
	// Mixing the two made a freshly created link answer 403 for a full minute.
	negativeCacheField = "nf"
)

type LinkApiController struct {
	dbs           []*gorm.DB // 3 sharded DBs: ds0, ds1, dsa
	rdb           *redis.Client
	kafka         *mq.KafkaProducer
	codeRegexp    *regexp.Regexp
	abTestService *service.ABTestService
	visitCh       chan visitLogItem
	inflight      flightGroup
}

func NewLinkApiController(dbs []*gorm.DB, kafka *mq.KafkaProducer, rdb *redis.Client) *LinkApiController {
	ctrl := &LinkApiController{
		dbs:        dbs,
		kafka:      kafka,
		rdb:        rdb,
		codeRegexp: regexp.MustCompile(`^[a-z0-9A-Z]+$`),
		visitCh:    make(chan visitLogItem, 4096),
	}
	if kafka != nil {
		for i := 0; i < 4; i++ {
			go ctrl.visitWorker()
		}
	}
	return ctrl
}

type visitLogItem struct {
	ctx       context.Context
	code      string
	accountNo int64
	ip        string
	userAgent string
	referer   string
	ts        int64
}

type flightCall struct {
	done chan struct{}
	val  any
	err  error
}

type flightGroup struct {
	mu sync.Mutex
	m  map[string]*flightCall
}

// Do deduplicates concurrent cache-miss DB loads for the same short code.
func (g *flightGroup) Do(key string, fn func() (any, error)) (any, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*flightCall)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		<-c.done
		return c.val, c.err
	}
	c := &flightCall{done: make(chan struct{})}
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	close(c.done)
	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	return c.val, c.err
}

type shortLinkRow struct {
	OriginalUrl string     `gorm:"column:original_url"`
	Expired     *time.Time `gorm:"column:expired"`
	State       string     `gorm:"column:state"`
	Del         int        `gorm:"column:del"`
	Code        string     `gorm:"column:code"`
	Password    string     `gorm:"column:password"`
	AccountNo   int64      `gorm:"column:account_no"`
}

func (ctrl *LinkApiController) fetchShortLink(code string, dbIdx int, tableName string) (*shortLinkRow, error) {
	v, err := ctrl.inflight.Do("sl:"+code, func() (any, error) {
		var row shortLinkRow
		if err := ctrl.dbs[dbIdx].Table(tableName).Where("code = ? AND del = 0", code).First(&row).Error; err != nil {
			return nil, err
		}
		return &row, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*shortLinkRow), nil
}

// SetABTestService injects AB test service for Dispatch routing.
func (ctrl *LinkApiController) SetABTestService(svc *service.ABTestService) {
	ctrl.abTestService = svc
}

// Dispatch handles GET /{shortLinkCode} -> 302 redirect.
// This is the hot path for short link resolution.
// Cache strategy: Cache-Aside with Redis Hash (10min TTL).
func (ctrl *LinkApiController) Dispatch(c *gin.Context) {
	code := c.Param("shortLinkCode")
	if code == "" || !ctrl.codeRegexp.MatchString(code) {
		c.String(http.StatusBadRequest, "invalid short link code")
		return
	}
	// Reject codes that would route to a non-existent physical shard (e.g. a
	// crawler guessing "NotExistCode123"). Without this check GORM reports a
	// missing table and we leak a 500 instead of a clean 404.
	if !sharding.IsValidShortLinkCode(code) {
		c.String(http.StatusNotFound, "short link not found")
		return
	}

	// Step 1: 尝试从 Redis 缓存获取
	cacheKey := constant.FormatShortLinkCacheKey(code)
	if ctrl.rdb != nil {
		cached, err := ctrl.rdb.HGetAll(c, cacheKey).Result()
		if err == nil && len(cached) > 0 {
			// 缓存命中
			telemetry.RecordRedirectCache("qlink-link", "hit")
			// 负缓存：仅表示"上次回源未找到"，随时可能被异步落库推翻，返回 404。
			if cached[negativeCacheField] == "1" {
				telemetry.RecordRedirectCache("qlink-link", "negative")
				c.String(http.StatusNotFound, "short link not found")
				return
			}
			if isExpiredUnix(cached["expired"]) {
				c.String(http.StatusGone, "short link is expired")
				return
			}
			if cached["del"] == "1" || cached["state"] == "LOCK" {
				c.String(http.StatusForbidden, "short link is locked or deleted")
				return
			}
			if cached["state"] == "INACTIVE" {
				c.String(http.StatusGone, "short link is inactive")
				return
			}
			if cached["password"] != "" {
				c.Redirect(http.StatusFound, "/preview/"+code)
				return
			}
			cachedAccountNo, _ := strconv.ParseInt(cached["account_no"], 10, 64)
			ctrl.sendVisitLog(c, code, cachedAccountNo)
			originalUrl := util.RemoveUrlPrefix(cached["url"])
			ctrl.redirectWithAB(c, code, originalUrl, cachedAccountNo)
			return
		}
	}

	// Step 2: 缓存未命中，回源 MySQL
	dbPrefix, tableSuffix := sharding.RouteShortLink(code)
	dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
	tableName := sharding.GetTableName("short_link", tableSuffix)

	telemetry.RecordRedirectCache("qlink-link", "miss")
	shortLink, err := ctrl.fetchShortLink(code, dbIdx, tableName)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Cache negative result (cache penetration protection) ONLY for
			// genuine "not found" — NOT for DB connection failures, which
			// would otherwise cause all requests to return 404 even after
			// the DB recovers.
			//
			// Use a dedicated nf field + a short TTL: this link may be in the
			// middle of an async MQ insert (the create API returns before the
			// DB write completes). Reusing del=1 here made such links answer
			// 403 until the cache expired, and the MQ consumer had no way to
			// tell a negative placeholder from a real deletion.
			//
			// Race note: if this lookup read the DB just before the MQ commit
			// and writes nf after the consumer's DEL, the marker can survive
			// for up to negativeCacheTTL. That window now yields a clean 404
			// (not 403) and self-heals in seconds, which is the intended
			// trade-off for keeping cache penetration protection.
			if ctrl.rdb != nil {
				// P0-2: HSET + EXPIRE must be atomic. Two separate commands can
				// leave a key with no TTL if the process dies between them —
				// a negative cache without TTL would 404 forever.
				if err := hSetWithTTL(c.Request.Context(), ctrl.rdb, cacheKey,
					[]string{negativeCacheField, "1"}, negativeCacheTTL); err != nil {
					log.Printf("[Dispatch] set negative cache for %s: %v", code, err)
				}
			}
			c.String(http.StatusNotFound, "short link not found")
			return
		}
		// DB error: do NOT cache, return 500
		c.String(http.StatusInternalServerError, "internal error")
		return
	}

	// Step 3: 写入 Redis 缓存（HSET + EXPIRE 原子，避免无 TTL 的永久脏缓存）
	expiredField := ""
	if shortLink.Expired != nil {
		expiredField = strconv.FormatInt(shortLink.Expired.Unix(), 10)
	}
	if ctrl.rdb != nil {
		ctx := c.Request.Context()
		fields := []string{
			"url", shortLink.OriginalUrl,
			"del", fmt.Sprintf("%d", shortLink.Del),
			"state", shortLink.State,
			"password", shortLink.Password,
			"account_no", fmt.Sprintf("%d", shortLink.AccountNo),
			"expired", expiredField,
		}
		if err := hSetWithTTL(ctx, ctrl.rdb, cacheKey, fields, shortLinkCacheTTL); err != nil {
			log.Printf("[Dispatch] set redirect cache for %s: %v", code, err)
		}
	}

	if shortLink.Expired != nil && shortLink.Expired.Before(time.Now()) {
		c.String(http.StatusGone, "short link is expired")
		return
	}
	if shortLink.Del == 1 || shortLink.State == "LOCK" {
		c.String(http.StatusForbidden, "short link is locked or deleted")
		return
	}
	if shortLink.State == "INACTIVE" {
		c.String(http.StatusGone, "short link is inactive")
		return
	}

	// Password check: redirect to preview page instead of target URL.
	// Done before logging so password-protected previews are not counted as
	// redirect visits (consistent with the cache-hit path).
	if shortLink.Password != "" {
		c.Redirect(http.StatusFound, "/preview/"+code)
		return
	}

	// Record visit log AFTER status/password checks pass.
	ctrl.sendVisitLog(c, code, shortLink.AccountNo)

	originalUrl := util.RemoveUrlPrefix(shortLink.OriginalUrl)
	ctrl.redirectWithAB(c, code, originalUrl, shortLink.AccountNo)
}

// isExpiredUnix reports whether the unix-second timestamp string is in the past.
func isExpiredUnix(v string) bool {
	if v == "" {
		return false
	}
	exp, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix() > exp
}

// redirectWithAB applies an active AB test (if any) and issues the 302.
// AB resolution runs on both cache-hit and cache-miss paths; the active test
// lookup is cached in Redis by ABTestService so this stays cheap.
func (ctrl *LinkApiController) redirectWithAB(c *gin.Context, code, originalUrl string, accountNo int64) {
	target := originalUrl
	if ctrl.abTestService != nil {
		ctx := c.Request.Context()
		if abURL, _ := ctrl.abTestService.GetVariantForDispatch(ctx, code, accountNo, c.ClientIP(), c.GetHeader("User-Agent")); abURL != "" {
			target = util.RemoveUrlPrefix(abURL)
		}
	}
	if err := util.ValidateRedirectURL(target); err != nil {
		log.Printf("[Dispatch] blocked invalid redirect target for %s: %v", code, err)
		c.String(http.StatusInternalServerError, "invalid redirect target")
		return
	}
	c.Redirect(http.StatusFound, target)
}

// hSetWithTTL writes a Redis hash and sets its expiry in a single atomic Lua
// script. Splitting HSET and EXPIRE into two commands risks a key with no TTL
// if the process dies between them — a permanent stale redirect cache (P0-2).
func hSetWithTTL(ctx context.Context, rdb *redis.Client, key string, fieldValues []string, ttl time.Duration) error {
	if rdb == nil {
		return nil
	}
	args := make([]any, 0, len(fieldValues)+1)
	args = append(args, ttl.Milliseconds())
	for _, fv := range fieldValues {
		args = append(args, fv)
	}
	return setHashWithTTL.Run(ctx, rdb, []string{key}, args...).Err()
}

var setHashWithTTL = redis.NewScript(`
	redis.call('HSET', KEYS[1], unpack(ARGV, 2))
	redis.call('PEXPIRE', KEYS[1], ARGV[1])
	return 1
`)

// sendVisitLog enqueues a visit log to the bounded async queue.
// A full queue drops the event instead of blocking the redirect response.
func (ctrl *LinkApiController) sendVisitLog(c *gin.Context, code string, accountNo int64) {
	if ctrl.kafka == nil || ctrl.visitCh == nil {
		return
	}
	asyncCtx := context.WithoutCancel(c.Request.Context())
	item := visitLogItem{
		ctx:       asyncCtx,
		code:      code,
		accountNo: accountNo,
		ip:        c.ClientIP(),
		userAgent: c.GetHeader("User-Agent"),
		referer:   c.GetHeader("Referer"),
		ts:        util.GetCurrentTimestamp(),
	}
	select {
	case ctrl.visitCh <- item:
	default:
		telemetry.RecordVisitLogDropped()
	}
}

func (ctrl *LinkApiController) visitWorker() {
	for item := range ctrl.visitCh {
		logRecord := model.LogRecord{
			IP:    item.ip,
			Ts:    item.ts,
			Event: "SHORT_LINK_TYPE",
			BizId: item.code,
			Data: map[string]any{
				"user-agent": item.userAgent,
				"referer":    item.referer,
				"accountNo":  item.accountNo,
			},
		}
		if err := ctrl.kafka.PublishJSON(item.ctx, item.code, logRecord); err != nil {
			log.Printf("[Kafka] publish visit log error: %v", err)
		}
	}
}
