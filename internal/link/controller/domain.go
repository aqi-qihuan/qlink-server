package controller

import (
	"strings"

	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/response"
	"github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/aqi/qlink-server/internal/link/service"
	"github.com/aqi/qlink-server/internal/link/vo"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// normalizeDomainValue trims/lowercases a domain host value (no scheme/path).
func normalizeDomainValue(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	v = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(v, "https://"), "http://"), "/")
	return v
}

// isValidDomainValue accepts plain hostnames like aqi125.cn (no scheme/port/path).
func isValidDomainValue(v string) bool {
	if v == "" || len(v) > 253 || strings.ContainsAny(v, " /:?&#@") {
		return false
	}
	labels := strings.Split(v, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") {
			return false
		}
		for _, r := range l {
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
				return false
			}
		}
	}
	return true
}

type DomainController struct {
	db    *gorm.DB
	opLog *service.OperationLogService
}

func NewDomainController(db *gorm.DB, opLog *service.OperationLogService) *DomainController {
	return &DomainController{db: db, opLog: opLog}
}

// List handles GET /api/domain/v1/list - all active domains.
func (ctrl *DomainController) List(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var domains []model.DomainDO
	// Filter by account_no to prevent cross-account data leakage.
	// account_no = 0 represents system default domains available to all users.
	// Previously returned all domains from all accounts.
	// INACTIVE domains must not be offered in the create-link dropdown —
	// selecting one would generate a short link that cannot resolve.
	if err := ctrl.db.Where("del = 0 AND state = ? AND (account_no = ? OR account_no = 0)",
		"ACTIVE", loginUser.AccountNo).Find(&domains).Error; err != nil {
		response.JSON(c, response.BuildError("query failed"))
		return
	}
	list := make([]vo.DomainVO, len(domains))
	for i, d := range domains {
		list[i] = vo.DomainVO{
			ID:         d.ID,
			AccountNo:  d.AccountNo,
			DomainType: d.DomainType,
			Value:      d.Value,
			State:      d.State,
		}
	}
	response.JSON(c, response.BuildSuccessData(list))
}

// Create handles POST /api/domain/v1/create.
func (ctrl *DomainController) Create(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.DomainCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}

	domainType := strings.ToUpper(strings.TrimSpace(req.DomainType))
	if domainType == "" {
		domainType = "CUSTOM"
	}
	// Only system (account_no=0) data may be OFFICIAL; regular users can only
	// bind CUSTOM domains, otherwise they could masquerade as official hosts.
	if domainType != "CUSTOM" {
		response.JSON(c, response.BuildError("only CUSTOM domains can be created"))
		return
	}
	value := normalizeDomainValue(req.Value)
	if !isValidDomainValue(value) {
		response.JSON(c, response.BuildError("invalid domain value"))
		return
	}
	var dup int64
	if err := ctrl.db.Model(&model.DomainDO{}).Where("value = ? AND del = 0", value).Count(&dup).Error; err != nil {
		response.JSON(c, response.BuildError("query failed"))
		return
	}
	if dup > 0 {
		response.JSON(c, response.BuildError("domain already exists"))
		return
	}
	d := model.DomainDO{
		AccountNo:  loginUser.AccountNo,
		DomainType: domainType,
		Value:      value,
		State:      "ACTIVE",
	}
	if err := ctrl.db.Create(&d).Error; err != nil {
		response.JSON(c, response.BuildError("create domain failed: "+err.Error()))
		return
	}

	ctrl.opLog.Record(loginUser.AccountNo, "domain:create", "domain", "", c.ClientIP(), c.GetHeader("User-Agent"),
		map[string]any{"value": req.Value, "type": req.DomainType})

	response.JSON(c, response.BuildSuccessData(vo.DomainVO{
		ID: d.ID, AccountNo: d.AccountNo, DomainType: d.DomainType, Value: d.Value, State: d.State,
	}))
}

// Update handles POST /api/domain/v1/update.
func (ctrl *DomainController) Update(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.DomainUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}

	updates := map[string]any{}
	if req.DomainType != "" {
		if strings.ToUpper(strings.TrimSpace(req.DomainType)) != "CUSTOM" {
			response.JSON(c, response.BuildError("only CUSTOM domains can be updated"))
			return
		}
		updates["domain_type"] = "CUSTOM"
	}
	if req.Value != "" {
		value := normalizeDomainValue(req.Value)
		if !isValidDomainValue(value) {
			response.JSON(c, response.BuildError("invalid domain value"))
			return
		}
		var dup int64
		if err := ctrl.db.Model(&model.DomainDO{}).
			Where("value = ? AND id <> ? AND del = 0", value, int64(req.ID)).Count(&dup).Error; err != nil {
			response.JSON(c, response.BuildError("query failed"))
			return
		}
		if dup > 0 {
			response.JSON(c, response.BuildError("domain already exists"))
			return
		}
		updates["value"] = value
	}
	if len(updates) == 0 {
		response.JSON(c, response.BuildError("nothing to update"))
		return
	}

	result := ctrl.db.Model(&model.DomainDO{}).
		Where("id = ? AND del = 0 AND account_no = ?", int64(req.ID), loginUser.AccountNo).Updates(updates)
	if result.RowsAffected == 0 {
		response.JSON(c, response.BuildError("domain not found"))
		return
	}

	ctrl.opLog.Record(loginUser.AccountNo, "domain:update", "domain", "", c.ClientIP(), c.GetHeader("User-Agent"),
		map[string]any{"id": int64(req.ID), "updates": updates})

	response.JSON(c, response.BuildSuccess())
}

// Delete handles POST /api/domain/v1/delete.
func (ctrl *DomainController) Delete(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.DomainDeleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}

	result := ctrl.db.Model(&model.DomainDO{}).
		Where("id = ? AND del = 0 AND account_no = ?", int64(req.ID), loginUser.AccountNo).Update("del", 1)
	if result.RowsAffected == 0 {
		response.JSON(c, response.BuildError("domain not found"))
		return
	}

	ctrl.opLog.Record(loginUser.AccountNo, "domain:delete", "domain", "", c.ClientIP(), c.GetHeader("User-Agent"),
		map[string]any{"id": int64(req.ID)})

	response.JSON(c, response.BuildSuccess())
}

// Status handles POST /api/domain/v1/status - toggle ACTIVE/INACTIVE.
func (ctrl *DomainController) Status(c *gin.Context) {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		response.JSON(c, response.BuildResult(enums.ACCOUNT_UNLOGIN))
		return
	}
	var req request.DomainStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.JSON(c, response.BuildError("invalid request body"))
		return
	}
	if req.State != "ACTIVE" && req.State != "INACTIVE" {
		response.JSON(c, response.BuildError("state must be ACTIVE or INACTIVE"))
		return
	}

	result := ctrl.db.Model(&model.DomainDO{}).
		Where("id = ? AND del = 0 AND account_no = ?", int64(req.ID), loginUser.AccountNo).Update("state", req.State)
	if result.RowsAffected == 0 {
		response.JSON(c, response.BuildError("domain not found"))
		return
	}

	ctrl.opLog.Record(loginUser.AccountNo, "domain:status", "domain", "", c.ClientIP(), c.GetHeader("User-Agent"),
		map[string]any{"id": int64(req.ID), "state": req.State})

	response.JSON(c, response.BuildSuccess())
}
