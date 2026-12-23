package controller

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/response"
	"github.com/aqi/qlink-server/internal/common/util"
	linkmodel "github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/aqi/qlink-server/internal/link/service"
	"github.com/aqi/qlink-server/internal/link/sharding"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type BatchController struct {
	dbs   []*gorm.DB
	rdb   *redis.Client
	rmq   *mq.RabbitMQ
	opLog *service.OperationLogService
}

func NewBatchController(dbs []*gorm.DB, rdb *redis.Client, rmq *mq.RabbitMQ, opLog *service.OperationLogService) *BatchController {
	return &BatchController{dbs: dbs, rdb: rdb, rmq: rmq, opLog: opLog}
}

// Delete handles POST /api/link/v1/batch_delete.
// Soft-deletes multiple group_code_mapping entries and their short_link counterparts.
func (ctrl *BatchController) Delete(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.BatchDeleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}
	if ctrl.rmq == nil {
		response.JSON(c, response.BuildError("message queue unavailable, please retry later"))
		return
	}

	dbIdx, tableIdx := sharding.RouteGroupCodeMapping(loginUser.AccountNo, int64(req.GroupID))
	tableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))

	// Batch delete via MQ (async) for audit trail and reliability.
	// Each event must carry the short link code so the link consumer can
	// soft-delete the short_link row as well (previously code was empty and
	// the redirect kept working after batch delete).
	deleted := 0
	failed := 0
	for _, id := range req.IDs {
		var mapping linkmodel.GroupCodeMappingDO
		if err := ctrl.dbs[dbIdx].Table(tableName).
			Where("id = ? AND account_no = ? AND group_id = ? AND del = 0", id, loginUser.AccountNo, int64(req.GroupID)).
			First(&mapping).Error; err != nil {
			log.Printf("[BatchDelete] lookup mapping id=%d failed: %v", id, err)
			failed++
			continue
		}

		eventMsg := model.EventMessage{
			MessageId:        util.GenerateUUID(),
			EventMessageType: string(enums.SHORT_LINK_DEL),
			BizId:            fmt.Sprintf("%d", util.GenerateSnowflakeID()),
			AccountNo:        loginUser.AccountNo,
		}
		content, _ := json.Marshal(map[string]any{
			"groupId":   int64(req.GroupID),
			"mappingId": int64(id),
			"code":      mapping.Code,
			"accountNo": loginUser.AccountNo,
		})
		eventMsg.Content = string(content)

		if err := ctrl.rmq.PublishJSON("short_link.event.exchange",
			"short_link.del.link.mapping.routing.key", eventMsg); err != nil {
			log.Printf("[MQ] batch delete publish error: %v", err)
			failed++
			continue
		}

		// Also sync delete from group_code_mapping. Track actual success count
		// instead of assuming all deletions succeed — previously returned
		// "deleted: N" even when every DB update failed.
		result := ctrl.dbs[dbIdx].Table(tableName).
			Where("id = ? AND account_no = ? AND group_id = ?", int64(id), loginUser.AccountNo, int64(req.GroupID)).
			Update("del", 1)
		if result.Error != nil {
			log.Printf("[BatchDelete] delete id=%d failed: %v", id, result.Error)
			failed++
		} else {
			// The async del_mapping consumer may have already soft-deleted the
			// row, making RowsAffected=0 even though deletion succeeded. The
			// lookup + publish above already proved this ID was deleted.
			deleted++
		}
	}

	ctrl.opLog.Record(loginUser.AccountNo, "link:batch_delete", "short_link", "", c.ClientIP(), c.GetHeader("User-Agent"),
		map[string]any{"count": deleted, "ids": req.IDs})

	if failed > 0 {
		response.JSON(c, response.BuildError(fmt.Sprintf("deleted %d, failed %d", deleted, failed)))
		return
	}
	response.JSON(c, response.BuildSuccessData(gin.H{"deleted": deleted}))
}

// Status handles POST /api/link/v1/batch_status.
// Toggles state for a single short link (one-at-a-time batch UX).
func (ctrl *BatchController) Status(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.BatchStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}

	allowedStates := map[string]bool{"ACTIVE": true, "INACTIVE": true, "LOCK": true}
	if !allowedStates[req.State] {
		response.JSON(c, response.BuildError("invalid state"))
		return
	}
	if !sharding.IsValidShortLinkCode(req.Code) {
		response.JSON(c, response.BuildError("invalid short link code"))
		return
	}

	dbPrefix, tableSuffix := sharding.RouteShortLink(req.Code)
	dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
	tableName := sharding.GetTableName("short_link", tableSuffix)

	result := ctrl.dbs[dbIdx].Table(tableName).
		Where("code = ? AND account_no = ? AND del = 0", req.Code, loginUser.AccountNo).
		Update("state", req.State)
	if result.Error != nil {
		response.JSON(c, response.BuildError("update failed: "+result.Error.Error()))
		return
	}
	if result.RowsAffected == 0 {
		response.JSON(c, response.BuildError("short link not found"))
		return
	}

	// Keep the list-side mapping table in sync.
	mDbIdx, mTableIdx := sharding.RouteGroupCodeMapping(loginUser.AccountNo, int64(req.GroupID))
	mTableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", mTableIdx))
	if err := ctrl.dbs[mDbIdx].Exec(
		"UPDATE "+mTableName+" SET state = ? WHERE code = ? AND account_no = ? AND group_id = ? AND del = 0",
		req.State, req.Code, loginUser.AccountNo, int64(req.GroupID),
	).Error; err != nil {
		log.Printf("[BatchStatus] update mapping state failed: %v", err)
	}

	if ctrl.rdb != nil {
		service.InvalidateRedirectCache(ctrl.rdb, req.Code)
	}

	ctrl.opLog.Record(loginUser.AccountNo, "link:status", "short_link", req.Code, c.ClientIP(), c.GetHeader("User-Agent"),
		map[string]any{"state": req.State})

	response.JSON(c, response.BuildSuccess())
}
