package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/response"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/link/component"
	linkmodel "github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/aqi/qlink-server/internal/link/service"
	"github.com/aqi/qlink-server/internal/link/sharding"
	linkvo "github.com/aqi/qlink-server/internal/link/vo"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type ShortLinkController struct {
	dbs   []*gorm.DB // 3 datasources: ds0, ds1, dsa
	rdb   *redis.Client
	rmq   *mq.RabbitMQ
	kafka *mq.KafkaProducer
	opLog *service.OperationLogService
}

func NewShortLinkController(dbs []*gorm.DB, rdb *redis.Client, rmq *mq.RabbitMQ, kafka *mq.KafkaProducer, opLog *service.OperationLogService) *ShortLinkController {
	return &ShortLinkController{dbs: dbs, rdb: rdb, rmq: rmq, kafka: kafka, opLog: opLog}
}

// Check handles GET /api/link/v1/check (RPC internal).
func (ctrl *ShortLinkController) Check(c *gin.Context) {
	var req request.ShortLinkCheckRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("code is required"))
		return
	}
	code := req.Code
	if !sharding.IsValidShortLinkCode(code) {
		response.JSON(c, response.BuildSuccessData(false))
		return
	}
	// Check existence across shards
	dbPrefix, tableSuffix := sharding.RouteShortLink(code)
	dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
	tableName := sharding.GetTableName("short_link", tableSuffix)

	var count int64
	if err := ctrl.dbs[dbIdx].Table(tableName).Where("code = ? AND del = 0", code).Count(&count).Error; err != nil {
		response.JSON(c, response.BuildError("query failed"))
		return
	}
	response.JSON(c, response.BuildSuccessData(count > 0))
}

// Add handles POST /api/link/v1/add.
func (ctrl *ShortLinkController) Add(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}

	var req request.ShortLinkAddRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}
	if err := util.ValidateRedirectURL(req.OriginalUrl); err != nil {
		response.JSON(c, response.BuildError("invalid original url: "+err.Error()))
		return
	}
	if len(req.Password) > 72 {
		response.JSON(c, response.BuildError("password must be at most 72 bytes"))
		return
	}
	if ctrl.rmq == nil {
		response.JSON(c, response.BuildError("message queue unavailable, please retry later"))
		return
	}

	// Validate domain exists
	if req.DomainType != "" {
		normalizedType := strings.ToUpper(req.DomainType)
		// Handle common frontend typo: "offical" "OFFICIAL"
		if normalizedType == "OFFICAL" {
			normalizedType = "OFFICIAL"
		}
		req.DomainType = normalizedType
		var domain linkmodel.DomainDO
		err := ctrl.dbs[0].Table("domain").
			Where("domain_type = ? AND del = 0", req.DomainType).First(&domain).Error
		if err != nil {
			response.JSON(c, response.BuildError("domain not found"))
			return
		}
	}

	// Resolve the domain selected in the UI to its actual host. short_link.domain /
	// group_code_mapping.domain must carry the host (e.g. aqi125.cn), not the
	// domainType: otherwise the frontend has to fall back to the admin origin
	// (link.aqi125.cn) and the dropdown selection has no effect.
	domainValue := ""
	if req.DomainID > 0 {
		var selected linkmodel.DomainDO
		err := ctrl.dbs[0].Table("domain").
			Where("id = ? AND del = 0 AND state = ? AND (account_no = ? OR account_no = 0)",
				req.DomainID, "ACTIVE", loginUser.AccountNo).First(&selected).Error
		if err != nil {
			response.JSON(c, response.BuildError("domain not found"))
			return
		}
		domainValue = strings.TrimSuffix(strings.TrimSpace(selected.Value), "/")
	}

	// Validate group exists
	if int64(req.GroupID) > 0 {
		groupDbIdx := sharding.RouteLinkGroup(loginUser.AccountNo)
		var group linkmodel.LinkGroupDO
		err := ctrl.dbs[groupDbIdx].Table("link_group").
			Where("id = ? AND account_no = ?", int64(req.GroupID), loginUser.AccountNo).First(&group).Error
		if err != nil {
			response.JSON(c, response.BuildError("group not found"))
			return
		}
	}

	// Check traffic quota via Redis Lua
	if !ctrl.checkTrafficQuota(c.Request.Context(), loginUser.AccountNo) {
		response.JSON(c, response.BuildResult(enums.TRAFFIC_REDUCE_FAIL))
		return
	}

	// Generate short link code with collision retry
	prefixedUrl := util.AddUrlPrefix(req.OriginalUrl)
	sign := util.MD5(req.OriginalUrl)
	code := component.CreateShortLinkCode(prefixedUrl)

	// Check for collision and retry
	maxRetries := 5
	for i := 0; i < maxRetries; i++ {
		exists := ctrl.checkCodeExists(code)
		if !exists {
			break
		}
		// Collision: increment version and re-hash
		prefixedUrl = util.AddUrlPrefixVersion(prefixedUrl)
		code = component.CreateShortLinkCode(prefixedUrl)
	}

	// Acquire distributed lock via Redis Lua
	acquired := ctrl.acquireCodeLock(c.Request.Context(), code, loginUser.AccountNo)
	if !acquired {
		response.JSON(c, response.BuildError("short link code locked by another user"))
		return
	}

	// Publish MQ event for async DB writes
	eventMsg := model.EventMessage{
		MessageId:        util.GenerateUUID(),
		EventMessageType: string(enums.SHORT_LINK_ADD),
		BizId:            fmt.Sprintf("%d", util.GenerateSnowflakeID()),
		AccountNo:        loginUser.AccountNo,
	}
	content, _ := json.Marshal(map[string]any{
		"groupId":      int64(req.GroupID),
		"title":        req.Title,
		"originalUrl":  req.OriginalUrl,
		"domain":       domainValue,
		"domainType":   req.DomainType,
		"code":         code,
		"sign":         sign,
		"expired":      req.Expired,
		"accountNo":    loginUser.AccountNo,
		"password":     req.Password,
		"passwordHint": req.PasswordHint,
		"state":        string(enums.SL_ACTIVE),
		"linkType":     string(enums.TRAFFIC_FIRST),
	})
	eventMsg.Content = string(content)

	if err := ctrl.rmq.PublishJSON("short_link.event.exchange",
		"short_link.add.link.mapping.routing.key", eventMsg); err != nil {
		log.Printf("[MQ] publish short link add error: %v", err)
		// Roll back the Redis quota pre-decrement and code lock so the user can retry.
		if ctrl.rdb != nil {
			// Do not INCR the remaining-quota key here: account service may
			// have already deducted it. Deleting lets next Reduce recompute.
			ctrl.rdb.Del(c.Request.Context(), constant.FormatDayTotalTrafficKey(loginUser.AccountNo))
			ctrl.rdb.Del(c.Request.Context(), constant.FormatCodeLockKey(code))
		}
		response.JSON(c, response.BuildError("create short link failed, please retry"))
		return
	}

	response.JSON(c, response.BuildSuccessData(gin.H{
		"code":         code,
		"original_url": req.OriginalUrl,
		"title":        req.Title,
	}))

	if ctrl.opLog != nil {
		ctrl.opLog.Record(loginUser.AccountNo, "link:create", "short_link", code,
			c.ClientIP(), c.GetHeader("User-Agent"),
			map[string]any{"title": req.Title, "domain": domainValue})
	}
}

// Page handles POST /api/link/v1/page.
func (ctrl *ShortLinkController) Page(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.ShortLinkPageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.Size <= 0 {
		req.Size = 20
	}

	dbIdx, tableIdx := sharding.RouteGroupCodeMapping(loginUser.AccountNo, int64(req.GroupID))
	tableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))

	var total int64
	if err := ctrl.dbs[dbIdx].Table(tableName).
		Where("account_no = ? AND group_id = ? AND del = 0", loginUser.AccountNo, int64(req.GroupID)).
		Count(&total).Error; err != nil {
		response.JSON(c, response.BuildError("query failed"))
		return
	}

	var list []linkmodel.GroupCodeMappingDO
	offset := (req.Page - 1) * req.Size
	if err := ctrl.dbs[dbIdx].Table(tableName).
		Where("account_no = ? AND group_id = ? AND del = 0", loginUser.AccountNo, int64(req.GroupID)).
		Order("gmt_create DESC").
		Offset(offset).Limit(req.Size).
		Find(&list).Error; err != nil {
		response.JSON(c, response.BuildError("query failed"))
		return
	}

	response.JSON(c, response.BuildSuccessData(gin.H{
		"page":  req.Page,
		"size":  req.Size,
		"total": total,
		"list":  list,
	}))
}

// Detail handles POST /api/link/v1/detail.
func (ctrl *ShortLinkController) Detail(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.ShortLinkDetailRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}

	dbIdx, tableIdx := sharding.RouteGroupCodeMapping(loginUser.AccountNo, int64(req.GroupID))
	tableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))

	var mapping linkmodel.GroupCodeMappingDO
	err := ctrl.dbs[dbIdx].Table(tableName).
		Where("id = ? AND account_no = ? AND group_id = ? AND del = 0", req.MappingID, loginUser.AccountNo, int64(req.GroupID)).
		First(&mapping).Error
	if err != nil {
		response.JSON(c, response.BuildError("short link not found"))
		return
	}

	response.JSON(c, response.BuildSuccessData(mapping))
}

// Del handles POST /api/link/v1/del.
func (ctrl *ShortLinkController) Del(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.ShortLinkDelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}
	if req.Code != "" && !sharding.IsValidShortLinkCode(req.Code) {
		response.JSON(c, response.BuildError("invalid short link code"))
		return
	}
	if ctrl.rmq == nil {
		response.JSON(c, response.BuildError("message queue unavailable, please retry later"))
		return
	}

	// Publish delete event
	eventMsg := model.EventMessage{
		MessageId:        util.GenerateUUID(),
		EventMessageType: string(enums.SHORT_LINK_DEL),
		BizId:            fmt.Sprintf("%d", util.GenerateSnowflakeID()),
		AccountNo:        loginUser.AccountNo,
	}
	content, _ := json.Marshal(map[string]any{
		"groupId":   int64(req.GroupID),
		"mappingId": req.MappingID,
		"code":      req.Code,
		"accountNo": loginUser.AccountNo,
	})
	eventMsg.Content = string(content)

	if err := ctrl.rmq.PublishJSON("short_link.event.exchange",
		"short_link.del.link.mapping.routing.key", eventMsg); err != nil {
		log.Printf("[MQ] publish short link delete error: %v", err)
		response.JSON(c, response.BuildError("delete short link failed, please retry"))
		return
	}

	response.JSON(c, response.BuildSuccess())

	if ctrl.opLog != nil {
		ctrl.opLog.Record(loginUser.AccountNo, "link:delete", "short_link", req.Code,
			c.ClientIP(), c.GetHeader("User-Agent"),
			map[string]any{"mapping_id": req.MappingID, "group_id": int64(req.GroupID)})
	}
}

// updateEventContent builds the RabbitMQ update payload. The consumer
// unmarshals it into ShortLinkUpdateRequest where the row id tag is
// "mappingId"; keep both "id" and "mappingId" so C-side and B-side updates
// agree (missing mappingId made B-side rows=0 and title/url edits vanish).
func updateEventContent(req request.ShortLinkUpdateRequest, accountNo int64) map[string]any {
	return map[string]any{
		"id":            int64(req.ID),
		"mappingId":     int64(req.ID),
		"groupId":       int64(req.GroupID),
		"title":         req.Title,
		"originalUrl":   req.OriginalUrl,
		"domain":        req.Domain,
		"code":          req.Code,
		"expired":       req.Expired,
		"password":      req.Password,
		"passwordHint":  req.PasswordHint,
		"clearPassword": req.ClearPassword,
		"clearExpired":  req.ClearExpired,
		"clearDomain":   req.ClearDomain,
		"accountNo":     accountNo,
	}
}

// Update handles POST /api/link/v1/update.
func (ctrl *ShortLinkController) Update(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.ShortLinkUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}
	if req.Code != "" && !sharding.IsValidShortLinkCode(req.Code) {
		response.JSON(c, response.BuildError("invalid short link code"))
		return
	}
	if req.OriginalUrl != "" {
		if err := util.ValidateRedirectURL(req.OriginalUrl); err != nil {
			response.JSON(c, response.BuildError("invalid original url: "+err.Error()))
			return
		}
	}
	if len(req.Password) > 72 {
		response.JSON(c, response.BuildError("password must be at most 72 bytes"))
		return
	}
	if req.Domain == "" && int64(req.DomainId) > 0 {
		var dom struct {
			Value string `gorm:"column:value"`
		}
		if err := ctrl.dbs[0].Table("domain").
			Where("id = ? AND del = 0 AND (account_no = ? OR account_no = 0)", int64(req.DomainId), loginUser.AccountNo).
			First(&dom).Error; err == nil {
			req.Domain = dom.Value
		}
	}
	if ctrl.rmq == nil {
		response.JSON(c, response.BuildError("message queue unavailable, please retry later"))
		return
	}

	// Publish update event
	eventMsg := model.EventMessage{
		MessageId:        util.GenerateUUID(),
		EventMessageType: string(enums.SHORT_LINK_UPDATE),
		BizId:            fmt.Sprintf("%d", util.GenerateSnowflakeID()),
		AccountNo:        loginUser.AccountNo,
	}
	content, _ := json.Marshal(updateEventContent(req, loginUser.AccountNo))
	eventMsg.Content = string(content)

	if err := ctrl.rmq.PublishJSON("short_link.event.exchange",
		"short_link.update.link.mapping.routing.key", eventMsg); err != nil {
		log.Printf("[MQ] publish short link update error: %v", err)
		response.JSON(c, response.BuildError("update short link failed, please retry"))
		return
	}

	response.JSON(c, response.BuildSuccess())

	if ctrl.opLog != nil {
		ctrl.opLog.Record(loginUser.AccountNo, "link:update", "short_link", req.Code,
			c.ClientIP(), c.GetHeader("User-Agent"),
			map[string]any{"id": int64(req.ID), "title": req.Title, "domain": req.Domain})
	}
}

// Status handles POST /api/link/v1/status.
// Toggles short link state: ACTIVE ↔ INACTIVE ↔ LOCK.
func (ctrl *ShortLinkController) Status(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.ShortLinkStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}

	// Validate state value
	allowedStates := map[string]bool{"ACTIVE": true, "INACTIVE": true, "LOCK": true}
	if !allowedStates[req.State] {
		response.JSON(c, response.BuildError("invalid state, must be ACTIVE/INACTIVE/LOCK"))
		return
	}
	if !sharding.IsValidShortLinkCode(req.Code) {
		response.JSON(c, response.BuildError("invalid short link code"))
		return
	}

	// Direct DB update (sync, no MQ needed for simple state toggle)
	dbPrefix, tableSuffix := sharding.RouteShortLink(req.Code)
	dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
	tableName := sharding.GetTableName("short_link", tableSuffix)

	// Use raw SQL to avoid GORM quirks with sharded tables
	result := ctrl.dbs[dbIdx].Exec(
		"UPDATE "+tableName+" SET state = ? WHERE code = ? AND account_no = ? AND del = 0",
		req.State, req.Code, loginUser.AccountNo,
	)
	if result.Error != nil {
		response.JSON(c, response.BuildError("update failed: "+result.Error.Error()))
		return
	}
	// Derive group_id from the redirect row so omitting groupId cannot leave
	// the list-side mapping stale until the next reconcile run.
	var groupID int64
	if err := ctrl.dbs[dbIdx].Raw("SELECT group_id FROM "+tableName+" WHERE code = ? AND account_no = ? AND del = 0 LIMIT 1", req.Code, loginUser.AccountNo).Scan(&groupID).Error; err != nil {
		response.JSON(c, response.BuildError("short link not found"))
		return
	}
	if int64(req.GroupID) != 0 {
		groupID = int64(req.GroupID)
	}

	// Keep the list-side mapping table in sync with the redirect table.
	mDbIdx, mTableIdx := sharding.RouteGroupCodeMapping(loginUser.AccountNo, groupID)
	mTableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", mTableIdx))
	if err := ctrl.dbs[mDbIdx].Exec(
		"UPDATE "+mTableName+" SET state = ? WHERE code = ? AND account_no = ? AND group_id = ? AND del = 0",
		req.State, req.Code, loginUser.AccountNo, groupID,
	).Error; err != nil {
		log.Printf("[Status] update mapping state failed: %v", err)
	}

	// Invalidate Redis cache so next Dispatch picks up new state
	if ctrl.rdb != nil {
		service.InvalidateRedirectCache(ctrl.rdb, req.Code)
	}

	response.JSON(c, response.BuildSuccess())

	if ctrl.opLog != nil {
		ctrl.opLog.Record(loginUser.AccountNo, "link:status", "short_link", req.Code,
			c.ClientIP(), c.GetHeader("User-Agent"),
			map[string]any{"state": req.State})
	}
}

// Summary handles POST /api/link/v1/summary.
// Returns aggregate link counts for the dashboard by querying all shards.
func (ctrl *ShortLinkController) Summary(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}

	summaryCacheKey := constant.RedisKey(fmt.Sprintf("link:summary:%d", loginUser.AccountNo))
	if ctrl.rdb != nil {
		if cached, err := ctrl.rdb.Get(c.Request.Context(), summaryCacheKey).Result(); err == nil && cached != "" {
			var cachedVO linkvo.LinkSummaryVO
			if json.Unmarshal([]byte(cached), &cachedVO) == nil {
				response.JSON(c, response.BuildSuccessData(cachedVO))
				return
			}
		}
	}

	result := linkvo.LinkSummaryVO{}
	today := time.Now().Format("2006-01-02")
	var prefixes = []string{"0", "1", "a"}

	for _, prefix := range prefixes {
		dbIdx := sharding.GetDBIndexByPrefix(prefix)
		for _, suffix := range sharding.TableSuffixList {
			tableName := sharding.GetTableName("short_link", suffix)

			var total, active, todayCreated int64
			if err := ctrl.dbs[dbIdx].Table(tableName).Where("account_no = ? AND del = 0", loginUser.AccountNo).Count(&total).Error; err != nil {
				response.JSON(c, response.BuildError("query failed"))
				return
			}
			if err := ctrl.dbs[dbIdx].Table(tableName).Where("account_no = ? AND state = 'ACTIVE' AND del = 0", loginUser.AccountNo).Count(&active).Error; err != nil {
				response.JSON(c, response.BuildError("query failed"))
				return
			}
			if err := ctrl.dbs[dbIdx].Table(tableName).Where("account_no = ? AND gmt_create >= ? AND del = 0", loginUser.AccountNo, today).Count(&todayCreated).Error; err != nil {
				response.JSON(c, response.BuildError("query failed"))
				return
			}

			result.TotalLinks += total
			result.ActiveLinks += active
			result.TodayCreated += todayCreated
		}
	}

	if ctrl.rdb != nil {
		if b, err := json.Marshal(result); err == nil {
			ctrl.rdb.Set(c.Request.Context(), summaryCacheKey, string(b), 30*time.Second)
		}
	}
	response.JSON(c, response.BuildSuccessData(result))
}

// checkCodeExists checks if a short link code already exists in the database.
func (ctrl *ShortLinkController) checkCodeExists(code string) bool {
	dbPrefix, tableSuffix := sharding.RouteShortLink(code)
	dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
	tableName := sharding.GetTableName("short_link", tableSuffix)
	var count int64
	if err := ctrl.dbs[dbIdx].Table(tableName).Where("code = ?", code).Count(&count).Error; err != nil {
		log.Printf("[DB] checkCodeExists error: %v", err)
		return true // conservative: assume code exists to avoid collision
	}
	return count > 0
}

// acquireCodeLock acquires a distributed lock on a short link code via Redis Lua script.
// Returns true if lock acquired (1) or reentrant (2), false if locked by another user (0).
func (ctrl *ShortLinkController) acquireCodeLock(ctx context.Context, code string, accountNo int64) bool {
	if ctrl.rdb == nil {
		return true
	}
	script := redis.NewScript(`
		if redis.call('get',KEYS[1]) == ARGV[1] then
			return 2;
		end
		if redis.call('SET',KEYS[1],ARGV[1],'NX','EX',ARGV[2]) then
			return 1;
		else
			return 0;
		end
	`)
	result, err := script.Run(ctx, ctrl.rdb, []string{constant.FormatCodeLockKey(code)},
		fmt.Sprintf("%d", accountNo), 100).Int()
	if err != nil {
		log.Printf("[Redis] acquire code lock error: %v", err)
		return false
	}
	return result == 1 || result == 2
}

// checkTrafficQuota checks and decrements the daily traffic quota via Redis Lua.
// Returns true if quota available, false if exhausted.
func (ctrl *ShortLinkController) checkTrafficQuota(ctx context.Context, accountNo int64) bool {
	if ctrl.rdb == nil {
		return true
	}
	// The key is the account service's REMAINING quota (set by Reduce).
	// Never DECR it here; TrafficService.Reduce is the single atomic enforcer.
	script := redis.NewScript(`
		local val = redis.call('get', KEYS[1])
		if val then
			return tonumber(val)
		end
		return 1
	`)
	key := constant.FormatDayTotalTrafficKey(accountNo)
	result, err := script.Run(ctx, ctrl.rdb, []string{key}).Int()
	if err != nil {
		log.Printf("[Redis] check traffic quota error: %v", err)
		return false
	}
	return result >= 0
}
