package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// ToolSpec describes an agent-callable capability (OpenAI Function Calling
// compatible, also served via MCP tools/list). All tool invocations pass
// through LoginInterceptor: no token => HTTP 401 fail-closed.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Constraints []string       `json:"constraints"`
}

var ToolSpecs = []ToolSpec{
	{
		Name:        "link_create",
		Description: "为当前登录账号创建真实短链，并写入标题/标签/活动/受众/目标签名等语义元数据",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"originalUrl": map[string]any{"type": "string", "format": "uri", "description": "http/https 目标地址"},
				"title":       map[string]any{"type": "string", "description": "短链标题/语义摘要"},
				"groupId":     map[string]any{"type": "string", "description": "可选，分组雪花 ID（裸数字字符串）"},
				"domainId":    map[string]any{"type": "integer", "description": "可选，域名 ID"},
				"expired":     map[string]any{"type": "string", "description": "可选，过期时间 YYYY-MM-DD HH:mm:ss，-1 表示永久"},
				"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "最多 16 个语义标签"},
				"campaign":    map[string]any{"type": "string", "description": "所属活动"},
				"audience":    map[string]any{"type": "string", "description": "目标受众"},
			},
			"required":             []string{"originalUrl"},
			"additionalProperties": false,
		},
		Constraints: []string{"必须携带合法 token", "消耗账号流量包", "目标地址仅允许 http/https", "写工具账号级限流 30 次/分", "支持 idempotencyKey 幂等重放 10 分钟"},
	},
	{
		Name:        "link_resolve",
		Description: "按短链 code 解析当前账号拥有的真实目标 URL 与语义元数据（不返回密码明文）",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{"type": "string", "description": "短链 code"},
			},
			"required":             []string{"code"},
			"additionalProperties": false,
		},
		Constraints: []string{"只能解析 token 所属账号的短链", "密码短链仅返回 hasPassword=true"},
	},
	{
		Name:        "link_insights",
		Description: "按短链 code 与时间窗口获取点击归因（PV/UV/趋势/来源/地区/设备）",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":      map[string]any{"type": "string"},
				"startTime": map[string]any{"type": "string", "description": "YYYYMMDD，默认近 30 天"},
				"endTime":   map[string]any{"type": "string", "description": "YYYYMMDD，默认今天"},
			},
			"required":             []string{"code"},
			"additionalProperties": false,
		},
		Constraints: []string{"只读真实 ClickHouse 统计", "受账号归属校验"},
	},
	{
		Name:        "link_disable",
		Description: "停用当前账号的短链（置为 INACTIVE），使分发返回 410",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{"type": "string"},
			},
			"required":             []string{"code"},
			"additionalProperties": false,
		},
		Constraints: []string{"仅停用，不物理删除", "操作记入 operation_log"},
	},
	{
		Name:        "guest_drafts_migrate",
		Description: "将客户端显式提交的游客草稿批量转为当前账号的真实短链；服务端不保存游客草稿",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"drafts": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":          map[string]any{"type": "string"},
							"title":       map[string]any{"type": "string"},
							"originalUrl": map[string]any{"type": "string", "format": "uri"},
							"expired":     map[string]any{"type": "string"},
						},
						"required":             []string{"id", "originalUrl"},
						"additionalProperties": false,
					},
				},
				"dryRun":         map[string]any{"type": "boolean", "description": "仅校验不创建"},
				"idempotencyKey": map[string]any{"type": "string", "description": "可选幂等键（8-128 位字母数字-_），10 分钟内重放返回首次结果"},
			},
			"required":             []string{"drafts"},
			"additionalProperties": false,
		},
		Constraints: []string{"必须携带合法 token 与用户显式迁移意图", "最多 20 条", "仅接受 http/https", "单条失败不影响其余草稿", "写工具账号级限流 30 次/分", "支持 idempotencyKey 幂等重放 10 分钟"},
	},
	{
		Name:        "link_search_by_intent",
		Description: "按意图/标签/活动/受众/目标签名检索当前账号短链，使 Agent 无需知道 code 即可选链",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"intent":          map[string]any{"type": "string", "description": "自然语言意图关键词"},
				"tags":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"campaign":        map[string]any{"type": "string"},
				"audience":        map[string]any{"type": "string"},
				"targetSignature": map[string]any{"type": "string", "description": "SHA-256 目标签名"},
				"limit":           map[string]any{"type": "integer", "description": "1-50，默认 20"},
			},
			"additionalProperties": false,
		},
		Constraints: []string{"规则打分 mode=rule，不伪装为大模型语义理解", "结果严格限定当前账号"},
	},
}

var toolNames = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range ToolSpecs {
		m[t.Name] = true
	}
	return m
}()

// Handler exposes the MCP / Function Calling surface of an already authenticated account.
type Handler struct {
	db         *gorm.DB
	dbs        []*gorm.DB
	rdb        *redis.Client
	selfBase   string
	dataBase   string
	client     *http.Client
	subs       *SubscriptionManager
	readLimit  int
	writeLimit int
}

func NewHandler(db *gorm.DB, dbs []*gorm.DB, rdb *redis.Client, selfBase, dataBase string, subs *SubscriptionManager) *Handler {
	return &Handler{
		db: db, dbs: dbs, rdb: rdb,
		selfBase:  strings.TrimRight(selfBase, "/"),
		dataBase:  strings.TrimRight(dataBase, "/"),
		client:    &http.Client{Timeout: 10 * time.Second}, // 10s
		subs:      subs,
		readLimit: 120, writeLimit: 30,
	}
}

// SetRateLimits configures per-account agent tool limits (requests per minute).
func (h *Handler) SetRateLimits(readPerMin, writePerMin int) {
	if readPerMin > 0 {
		h.readLimit = readPerMin
	}
	if writePerMin > 0 {
		h.writeLimit = writePerMin
	}
}

func isWriteTool(name string) bool {
	return name == "link_create" || name == "link_disable" || name == "guest_drafts_migrate"
}

// allowRate enforces a per-account fixed-window limit, fail-open only if Redis is unavailable.
func (h *Handler) allowRate(accountNo int64, tool string) bool {
	if h.rdb == nil {
		return true
	}
	bucket, limit := "read", h.readLimit
	if isWriteTool(tool) {
		bucket, limit = "write", h.writeLimit
	}
	if limit <= 0 {
		return true
	}
	key := fmt.Sprintf("qlink:ratelimit:agent:%s:%d:%d", bucket, accountNo, time.Now().Unix()/60)
	cnt, err := h.rdb.Incr(context.Background(), key).Result()
	if err != nil {
		return true
	}
	if cnt == 1 {
		_ = h.rdb.Expire(context.Background(), key, 2*time.Minute).Err()
	}
	return cnt <= int64(limit)
}

func validIdemKey(k string) bool {
	if len(k) < 8 || len(k) > 128 {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func idemRedisKey(accountNo int64, tool, key string) string {
	return fmt.Sprintf("qlink:agent:idem:%d:%s:%s", accountNo, tool, key)
}

func (h *Handler) getIdem(accountNo int64, tool, key string) (gin.H, bool) {
	if h.rdb == nil {
		return nil, false
	}
	raw, err := h.rdb.Get(context.Background(), idemRedisKey(accountNo, tool, key)).Result()
	if err != nil || raw == "" {
		return nil, false
	}
	var out gin.H
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, false
	}
	if data, ok := out["data"].(map[string]any); ok {
		data["idempotentReplay"] = true
	}
	return out, true
}

func (h *Handler) setIdem(accountNo int64, tool, key string, result gin.H) {
	if h.rdb == nil {
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return
	}
	_ = h.rdb.Set(context.Background(), idemRedisKey(accountNo, tool, key), string(raw), 10*time.Minute).Err()
}

// ToolEnvelope wraps every real-data tool result with non-sample and mode markers.
func ToolEnvelope(data any) gin.H {
	return gin.H{
		"code": 0, "data": data, "msg": "",
		"sample": false, "mode": "tool",
		"notice": "AGI 工具调用：真实账号数据，受 token 授权与审计约束",
	}
}

func ToolRateLimitError() gin.H {
	return gin.H{
		"code": -1, "data": nil, "msg": "rate limit exceeded, please retry later",
		"sample": false, "mode": "tool",
		"notice": "AGI 工具调用触发账号级限流（写 30/min、读 120/min）",
	}
}

func ToolError(msg string) gin.H {
	return gin.H{
		"code": -1, "data": nil, "msg": msg,
		"sample": false, "mode": "tool",
		"notice": "AGI 工具调用失败，未产生真实数据变更",
	}
}

// GetTools serves GET /api/agent/v1/tools (Function Calling discovery).
func (h *Handler) GetTools(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"code": 0,
		"data": gin.H{
			"server": "stardust-link-agent", "protocolVersion": "2025-06-18",
			"sample": false, "mode": "tool", "tools": ToolSpecs,
			"limits": gin.H{"readPerMin": h.readLimit, "writePerMin": h.writeLimit, "idempotencyTtlSeconds": 600},
		},
		"msg": "", "sample": false, "mode": "tool",
	})
}

// Call serves POST /api/agent/v1/call {name, arguments}.
func (h *Handler) Call(c *gin.Context) {
	var req struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !toolNames[req.Name] {
		c.JSON(http.StatusBadRequest, ToolError("unknown tool name"))
		return
	}
	if !h.allowRate(interceptorAccount(c), req.Name) {
		c.JSON(http.StatusTooManyRequests, ToolRateLimitError())
		return
	}
	c.JSON(http.StatusOK, h.execute(c, req.Name, req.Arguments))
}

func (h *Handler) toolAlias(name string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var args map[string]any
		if err := c.ShouldBindJSON(&args); err != nil {
			c.JSON(http.StatusBadRequest, ToolError("invalid arguments"))
			return
		}
		if !h.allowRate(interceptorAccount(c), name) {
			c.JSON(http.StatusTooManyRequests, ToolRateLimitError())
			return
		}
		result := h.execute(c, name, args)
		code := http.StatusOK
		if result["code"] != 0 {
			code = http.StatusBadRequest
		}
		c.JSON(code, result)
	}
}

func (h *Handler) RegisterToolAliases(group *gin.RouterGroup) {
	for _, name := range []string{"link_create", "link_resolve", "link_insights", "link_disable", "guest_drafts_migrate", "link_search_by_intent"} {
		group.POST("/"+name, h.toolAlias(name))
	}
}

// MCP implements JSON-RPC 2.0 for MCP clients (initialize / tools/list / tools/call / ping).
func (h *Handler) MCP(c *gin.Context) {
	var req struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      any            `json:"id"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"jsonrpc": "2.0", "id": nil, "error": gin.H{"code": -32700, "message": "parse error"}})
		return
	}
	rpcOK := func(result any) {
		c.JSON(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	rpcErr := func(code int, msg string) {
		c.JSON(http.StatusBadRequest, gin.H{"jsonrpc": "2.0", "id": req.ID, "error": gin.H{"code": code, "message": msg}})
	}
	switch req.Method {
	case "initialize":
		rpcOK(gin.H{
			"protocolVersion": "2025-06-18", "capabilities": gin.H{"tools": gin.H{"listChanged": false}},
			"serverInfo": gin.H{"name": "stardust-link-agent", "version": "1.0.0"},
			"sample":     false, "mode": "tool",
		})
	case "ping":
		rpcOK(gin.H{})
	case "tools/list":
		rpcOK(gin.H{"tools": ToolSpecs, "sample": false, "mode": "tool"})
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		if !toolNames[name] {
			rpcErr(-32602, "unknown tool: "+name)
			return
		}
		if !h.allowRate(interceptorAccount(c), name) {
			res := ToolRateLimitError()
			text, _ := json.Marshal(res)
			rpcOK(gin.H{"content": []gin.H{{"type": "text", "text": string(text)}}, "structuredContent": res, "isError": true})
			return
		}
		res := h.execute(c, name, args)
		text, _ := json.Marshal(res)
		rpcOK(gin.H{
			"content":           []gin.H{{"type": "text", "text": string(text)}},
			"structuredContent": res,
			"isError":           res["code"] != 0,
		})
	default:
		rpcErr(-32601, "method not found: "+req.Method)
	}
}
