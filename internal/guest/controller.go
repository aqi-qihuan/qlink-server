package guest

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// Controller serves strictly read-only L0 fixtures. It never touches business
// databases, private object storage, user credentials or real short links.
type Controller struct {
	cfg Config
}

func NewController(cfg Config) *Controller { return &Controller{cfg: cfg} }

type sampleLink struct {
	Code        string `json:"code"`
	Title       string `json:"title"`
	OriginalUrl string `json:"originalUrl"`
	Domain      string `json:"domain"`
	Sample      bool   `json:"sample"`
}

type sampleStat struct {
	Date       string `json:"date"`
	PVCount    int    `json:"pvCount"`
	UVCount    int    `json:"uvCount"`
	IPCount    int    `json:"ipCount"`
	NewUVCount int    `json:"newUvCount"`
}

type sampleAnswer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Mode     string `json:"mode"`
	Notice   string `json:"notice"`
}

var controlledAnswers = map[string]string{
	"how_to_create": "在游客工作台输入 https://example.invalid/... 的目标地址与标题，即可创建仅保存在本机的示例草稿；登录后可一键迁移为真实短链。",
	"traffic_limit": "游客草稿不消耗真实流量包；登录后创建真实短链时按账号流量包计费，免费账号每日有基础额度。",
	"stats":         "游客统计为 L0 示例数据，仅用于体验趋势与来源分析；真实访问统计需登录后查看。",
	"pricing":       "套餐与价格可在定价方案页浏览；下单与支付需要登录账号。",
}

// Config returns the guest capability contract.
func (ctrl *Controller) Config(c *gin.Context) {
	writeSample(c, ctrl.cfg)
}

// SampleLinks returns L0 example links using reserved example.invalid hosts.
func (ctrl *Controller) SampleLinks(c *gin.Context) {
	host := ctrl.cfg.SampleDomain
	if host == "" {
		host = "example.invalid"
	}
	writeSample(c, gin.H{
		"mode":   "rule",
		"notice": "L0 示例数据，保留域名 example.invalid，不指向任何真实服务",
		"list": []sampleLink{
			{Code: "demo0a", Title: "示例：活动落地页", OriginalUrl: "https://" + host + "/campaign", Domain: host, Sample: true},
			{Code: "demo0b", Title: "示例：文档导航", OriginalUrl: "https://" + host + "/docs", Domain: host, Sample: true},
			{Code: "demo0c", Title: "示例：产品发布", OriginalUrl: "https://" + host + "/release", Domain: host, Sample: true},
		},
	})
}

// SampleStats returns deterministic L0 statistics for preview widgets.
func (ctrl *Controller) SampleStats(c *gin.Context) {
	writeSample(c, gin.H{
		"mode":   "rule",
		"notice": "L0 示例统计，非真实访问数据",
		"summary": gin.H{
			"pv": 128, "uv": 42, "ip": 37, "newUv": 15,
		},
		"trend": []sampleStat{
			{Date: "示例-3", PVCount: 28, UVCount: 12, IPCount: 11, NewUVCount: 5},
			{Date: "示例-2", PVCount: 46, UVCount: 18, IPCount: 16, NewUVCount: 6},
			{Date: "示例-1", PVCount: 54, UVCount: 12, IPCount: 10, NewUVCount: 4},
		},
	})
}

// SampleABTest returns L0 example AB test data.
func (ctrl *Controller) SampleABTest(c *gin.Context) {
	writeSample(c, gin.H{
		"mode":   "rule",
		"notice": "L0 示例 AB 测试，仅作展示",
		"list": []gin.H{
			{
				"id": "demo-ab-1", "name": "示例：落地页按钮文案", "status": "running",
				"trafficSplit": "weighted",
				"variants": []gin.H{
					{"name": "A / 立即体验", "weight": 50, "clickCount": 62},
					{"name": "B / 免费试用", "weight": 50, "clickCount": 71},
				},
			},
		},
	})
}

// SampleAccount returns L0 example account/traffic data (no real account fields).
func (ctrl *Controller) SampleAccount(c *gin.Context) {
	writeSample(c, gin.H{
		"mode":    "rule",
		"notice":  "L0 示例账号视图，不包含任何真实账号信息",
		"account": gin.H{"username": "游客", "auth": "GUEST"},
		"traffic": gin.H{"dayLimit": 10, "dayUsed": 0, "level": "EXAMPLE"},
	})
}

// Ask accepts ONLY a controlled question enum and returns a deterministic
// rule/template answer with explicit mode and degradation notice.
func (ctrl *Controller) Ask(c *gin.Context) {
	var req struct {
		Question string `json:"question"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeSampleError(c, http.StatusBadRequest, "invalid request body")
		return
	}
	q := strings.TrimSpace(req.Question)
	answer, ok := controlledAnswers[q]
	if !ok {
		writeSampleError(c, http.StatusBadRequest, "question must be one of the controlled demo enums")
		return
	}
	writeSample(c, sampleAnswer{
		Question: q,
		Answer:   answer,
		Mode:     "rule",
		Notice:   "演示模式：由规则/模板生成，未调用大模型",
	})
}

// GuestTools returns the L0-only MCP/Function Calling catalog.
// Every response carries sample:true; no real business endpoint is referenced.
func (ctrl *Controller) GuestTools(c *gin.Context) {
	writeSample(c, gin.H{
		"mode":   "rule",
		"notice": "游客工具目录仅提供 L0 示例能力；真实操作需登录后使用 /api/agent/v1/*（401 fail-closed）",
		"tools": []gin.H{
			{
				"name":        "sample_intent_search",
				"description": "按受控意图关键词检索 L0 示例短链，返回 sample:true 的示例数据",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"intent": map[string]any{"type": "string", "description": "示例关键词，如 campaign/docs/release"},
					},
					"additionalProperties": false,
				},
			},
		},
	})
}

// GuestToolCall handles only the controlled sample_intent_search tool.
func (ctrl *Controller) GuestToolCall(c *gin.Context) {
	var req struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Name != "sample_intent_search" {
		writeSampleError(c, http.StatusBadRequest, "unknown guest tool")
		return
	}
	intent, _ := req.Arguments["intent"].(string)
	host := ctrl.cfg.SampleDomain
	if host == "" {
		host = "example.invalid"
	}
	all := []sampleLink{
		{Code: "demo0a", Title: "示例：活动落地页", OriginalUrl: "https://" + host + "/campaign", Domain: host, Sample: true},
		{Code: "demo0b", Title: "示例：文档导航", OriginalUrl: "https://" + host + "/docs", Domain: host, Sample: true},
		{Code: "demo0c", Title: "示例：产品发布", OriginalUrl: "https://" + host + "/release", Domain: host, Sample: true},
	}
	matches := make([]sampleLink, 0)
	for _, item := range all {
		if intent == "" || strings.Contains(strings.ToLower(item.Title+item.OriginalUrl), strings.ToLower(intent)) {
			matches = append(matches, item)
		}
	}
	writeSample(c, gin.H{
		"mode": "rule", "notice": "L0 示例工具调用，未触达真实业务库",
		"matches": matches, "count": len(matches),
	})
}
