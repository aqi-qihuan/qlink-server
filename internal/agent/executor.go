package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/aqi/qlink-server/internal/common/util"
	linkmodel "github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/sharding"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func interceptorAccount(c *gin.Context) int64 {
	if u := interceptor.GetLoginUser(c); u != nil {
		return u.AccountNo
	}
	return 0
}

func (h *Handler) execute(c *gin.Context, name string, args map[string]any) gin.H {
	if args == nil {
		args = map[string]any{}
	}
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		return ToolError("authentication required")
	}
	if name == "link_create" || name == "guest_drafts_migrate" {
		if key := strArg(args, "idempotencyKey"); key != "" {
			if !validIdemKey(key) {
				return ToolError("idempotencyKey must be 8-128 chars of [A-Za-z0-9_-]")
			}
			if cached, ok := h.getIdem(loginUser.AccountNo, name, key); ok {
				return cached
			}
			res := h.dispatchTool(c, name, args)
			if fmt.Sprint(res["code"]) == "0" {
				h.setIdem(loginUser.AccountNo, name, key, res)
			}
			return res
		}
	}
	return h.dispatchTool(c, name, args)
}

func (h *Handler) dispatchTool(c *gin.Context, name string, args map[string]any) gin.H {
	loginUser := interceptor.GetLoginUser(c)
	if loginUser == nil {
		return ToolError("authentication required")
	}
	token := c.GetHeader("token")
	switch name {
	case "link_create":
		return h.toolLinkCreate(loginUser.AccountNo, token, args)
	case "link_resolve":
		return h.toolLinkResolve(loginUser.AccountNo, args)
	case "link_insights":
		return h.toolLinkInsights(token, args)
	case "link_disable":
		return h.toolLinkDisable(loginUser.AccountNo, token, args)
	case "guest_drafts_migrate":
		return h.toolGuestMigrate(loginUser.AccountNo, token, args)
	case "link_search_by_intent":
		return h.toolLinkSearch(loginUser.AccountNo, token, args)
	default:
		return ToolError("unknown tool")
	}
}

func (h *Handler) callInternal(method, url, token string, body any) (map[string]any, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, string(data))
	}
	if out["code"] == nil || fmt.Sprint(out["code"]) != "0" {
		return nil, fmt.Errorf("%v", out["msg"])
	}
	return out, nil
}

func strArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func (h *Handler) defaults(token string) (groupId json.Number, domainId int64, err error) {
	groups, err := h.callInternal(http.MethodGet, h.selfBase+"/api/group/v1/list", token, nil)
	if err != nil {
		return "", 0, err
	}
	if list, ok := groups["data"].([]any); ok && len(list) > 0 {
		if first, ok := list[0].(map[string]any); ok {
			groupId = json.Number(fmt.Sprint(first["id"]))
		}
	}
	if groupId == "" {
		created, err := h.callInternal(http.MethodPost, h.selfBase+"/api/group/v1/add", token, map[string]any{"title": "Agent 迁移"})
		if err != nil {
			return "", 0, err
		}
		if d, ok := created["data"].(map[string]any); ok {
			groupId = json.Number(fmt.Sprint(d["id"]))
		}
	}
	if groupId == "" {
		return "", 0, fmt.Errorf("no available group")
	}
	domains, err := h.callInternal(http.MethodGet, h.selfBase+"/api/domain/v1/list", token, nil)
	if err == nil {
		if list, ok := domains["data"].([]any); ok {
			var fallback int64
			for _, item := range list {
				d, ok := item.(map[string]any)
				if !ok {
					continue
				}
				id, _ := d["id"].(json.Number)
				n, _ := id.Int64()
				if n == 0 {
					continue
				}
				if fallback == 0 {
					fallback = n
				}
				if fmt.Sprint(d["state"]) == "ACTIVE" && !strings.HasPrefix(fmt.Sprint(d["value"]), "link.") {
					domainId = n
					break
				}
			}
			if domainId == 0 {
				domainId = fallback
			}
		}
	}
	return groupId, domainId, nil
}

func createPayload(originalURL, title string, expired any, groupId json.Number, domainId int64) map[string]any {
	if title == "" {
		title = originalURL
	}
	if len(title) > 255 {
		title = title[:255]
	}
	body := map[string]any{
		"originalUrl": originalURL, "title": title,
		"groupId": groupId, "domainType": "OFFICIAL",
	}
	if domainId > 0 {
		body["domainId"] = domainId
	}
	if s, ok := expired.(string); ok && s != "" {
		body["expired"] = s
	}
	return body
}

func semanticFromArgs(args map[string]any) SemanticInput {
	in := SemanticInput{
		Title:           strArg(args, "title"),
		Campaign:        strArg(args, "campaign"),
		Audience:        strArg(args, "audience"),
		TargetSignature: strArg(args, "targetSignature"),
	}
	if tags, ok := args["tags"].([]any); ok {
		for _, t := range tags {
			if s, ok := t.(string); ok {
				in.Tags = append(in.Tags, s)
			}
		}
	}
	return in
}

func (h *Handler) toolLinkCreate(accountNo int64, token string, args map[string]any) gin.H {
	url := strArg(args, "originalUrl")
	if err := util.ValidateRedirectURL(url); err != nil {
		return ToolError("invalid original url: " + err.Error())
	}
	groupId, domainId, err := h.defaults(token)
	if err != nil {
		return ToolError("resolve defaults failed: " + err.Error())
	}
	if custom := strArg(args, "groupId"); custom != "" {
		groupId = json.Number(custom)
	}
	if v, ok := args["domainId"].(float64); ok && v > 0 {
		domainId = int64(v)
	}
	body := createPayload(url, strArg(args, "title"), args["expired"], groupId, domainId)
	resp, err := h.callInternal(http.MethodPost, h.selfBase+"/api/link/v1/add", token, body)
	if err != nil {
		return ToolError("create failed: " + err.Error())
	}
	data, _ := resp["data"].(map[string]any)
	code := fmt.Sprint(data["code"])
	sem := semanticFromArgs(args)
	if len(sem.TargetSignature) != 64 {
		sem.TargetSignature = TargetSignature(url)
	}
	_ = UpsertSemantic(h.db, accountNo, code, url, sem)
	return ToolEnvelope(gin.H{
		"code": code, "groupId": groupId, "title": body["title"],
		"originalUrl": url, "targetSignature": sem.TargetSignature,
		"semantic": sem,
	})
}

func (h *Handler) findOwnedShortLink(dbs []*gorm.DB, accountNo int64, code string) (*linkmodel.ShortLinkDO, error) {
	if !sharding.IsValidShortLinkCode(code) {
		return nil, fmt.Errorf("invalid short link code")
	}
	prefix, suffix := sharding.RouteShortLink(code)
	idx := sharding.GetDBIndexByPrefix(prefix)
	if idx < 0 || idx >= len(dbs) {
		return nil, fmt.Errorf("shard unavailable")
	}
	var row linkmodel.ShortLinkDO
	err := dbs[idx].Table(sharding.GetTableName("short_link", suffix)).
		Where("code = ? AND account_no = ? AND del = 0", code, accountNo).First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (h *Handler) toolLinkResolve(accountNo int64, args map[string]any) gin.H {
	code := strArg(args, "code")
	row, err := h.findOwnedShortLink(h.dbs, accountNo, code)
	if err != nil {
		return ToolError("link not found or not owned by account")
	}
	var sem ShortLinkSemantic
	_ = h.db.Where("account_no = ? AND code = ?", accountNo, code).First(&sem).Error
	var tags []string
	_ = json.Unmarshal([]byte(sem.TagsJSON), &tags)
	return ToolEnvelope(gin.H{
		"code": row.Code, "title": row.Title, "originalUrl": row.OriginalUrl,
		"state": row.State, "expired": row.Expired, "hasPassword": row.Password != "",
		"domain": row.Domain, "tags": tags, "campaign": sem.Campaign,
		"audience": sem.Audience, "targetSignature": TargetSignature(row.OriginalUrl),
	})
}

func (h *Handler) toolLinkInsights(token string, args map[string]any) gin.H {
	code := strArg(args, "code")
	if code == "" {
		return ToolError("code is required")
	}
	now := time.Now()
	start := strArg(args, "startTime")
	end := strArg(args, "endTime")
	if start == "" {
		start = now.AddDate(0, 0, -30).Format("20060102")
	}
	if end == "" {
		end = now.Format("20060102")
	}
	resp, err := h.callInternal(http.MethodPost, h.dataBase+"/api/visit_stats/v1/overview", token,
		map[string]any{"code": code, "startTime": start, "endTime": end})
	if err != nil {
		return ToolError("insights unavailable: " + err.Error())
	}
	return ToolEnvelope(gin.H{"code": code, "startTime": start, "endTime": end, "overview": resp["data"]})
}

func (h *Handler) findOwnedMapping(dbs []*gorm.DB, accountNo int64, code string) (*linkmodel.GroupCodeMappingDO, error) {
	for dbIdx := 0; dbIdx < 2 && dbIdx < len(dbs); dbIdx++ {
		for tableIdx := 0; tableIdx < 2; tableIdx++ {
			var row linkmodel.GroupCodeMappingDO
			table := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))
			err := dbs[dbIdx].Table(table).
				Where("code = ? AND account_no = ? AND del = 0", code, accountNo).First(&row).Error
			if err == nil {
				return &row, nil
			}
		}
	}
	return nil, fmt.Errorf("mapping not found")
}

func (h *Handler) toolLinkDisable(accountNo int64, token string, args map[string]any) gin.H {
	code := strArg(args, "code")
	mapping, err := h.findOwnedMapping(h.dbs, accountNo, code)
	if err != nil {
		return ToolError("link not found or not owned by account")
	}
	_, err = h.callInternal(http.MethodPost, h.selfBase+"/api/link/v1/status", token,
		map[string]any{"code": code, "groupId": json.Number(fmt.Sprint(mapping.GroupID)), "state": "INACTIVE"})
	if err != nil {
		return ToolError("disable failed: " + err.Error())
	}
	_ = SetSemanticStatus(h.db, accountNo, code, "INACTIVE")
	return ToolEnvelope(gin.H{"code": code, "state": "INACTIVE", "groupId": mapping.GroupID})
}

type guestDraftArg struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	OriginalUrl string `json:"originalUrl"`
	Expired     string `json:"expired"`
}

func (h *Handler) toolGuestMigrate(accountNo int64, token string, args map[string]any) gin.H {
	raw, ok := args["drafts"].([]any)
	if !ok || len(raw) == 0 {
		return ToolError("drafts array is required")
	}
	if len(raw) > 20 {
		return ToolError("at most 20 drafts per call")
	}
	dryRun, _ := args["dryRun"].(bool)
	results := make([]gin.H, 0, len(raw))
	migrated := 0
	var groupId json.Number
	var domainId int64
	if !dryRun {
		var err error
		groupId, domainId, err = h.defaults(token)
		if err != nil {
			return ToolError("resolve defaults failed: " + err.Error())
		}
	}
	for _, item := range raw {
		b, _ := json.Marshal(item)
		var d guestDraftArg
		_ = json.Unmarshal(b, &d)
		if len(d.ID) == 0 || len(d.ID) > 64 {
			results = append(results, gin.H{"id": d.ID, "status": "failed", "error": "invalid draft id"})
			continue
		}
		if err := util.ValidateRedirectURL(d.OriginalUrl); err != nil {
			results = append(results, gin.H{"id": d.ID, "status": "failed", "error": "invalid original url"})
			continue
		}
		if dryRun {
			results = append(results, gin.H{"id": d.ID, "status": "valid"})
			continue
		}
		body := createPayload(d.OriginalUrl, d.Title, d.Expired, groupId, domainId)
		resp, err := h.callInternal(http.MethodPost, h.selfBase+"/api/link/v1/add", token, body)
		if err != nil {
			results = append(results, gin.H{"id": d.ID, "status": "failed", "error": err.Error()})
			continue
		}
		data, _ := resp["data"].(map[string]any)
		code := fmt.Sprint(data["code"])
		_ = UpsertSemantic(h.db, accountNo, code, d.OriginalUrl, SemanticInput{Title: d.Title})
		migrated++
		results = append(results, gin.H{"id": d.ID, "status": "migrated", "code": code, "title": body["title"]})
	}
	return ToolEnvelope(gin.H{"migrated": migrated, "failed": len(results) - migrated, "dryRun": dryRun, "results": results})
}

func (h *Handler) toolLinkSearch(accountNo int64, token string, args map[string]any) gin.H {
	raw, _ := json.Marshal(args)
	var q SemanticQuery
	_ = json.Unmarshal(raw, &q)
	matches, err := SearchSemantic(h.db, accountNo, q)
	if err != nil {
		return ToolError("semantic search failed: " + err.Error())
	}
	if len(matches) > 0 {
		return ToolEnvelope(gin.H{
			"matches": matches, "count": len(matches), "mode": "rule",
			"notice": "规则打分检索（语义元数据），未调用大模型",
		})
	}
	// Fallback for legacy links without semantic rows: score titles from owned groups.
	if q.Intent == "" && len(q.Tags) == 0 {
		return ToolEnvelope(gin.H{"matches": []SemanticMatch{}, "count": 0, "mode": "rule", "notice": "无匹配的语义元数据"})
	}
	groups, err := h.callInternal(http.MethodGet, h.selfBase+"/api/group/v1/list", token, nil)
	if err != nil {
		return ToolEnvelope(gin.H{"matches": []SemanticMatch{}, "count": 0, "mode": "rule", "notice": "无匹配的语义元数据"})
	}
	intentTokens := tokens(q.Intent)
	fallback := make([]SemanticMatch, 0)
	if list, ok := groups["data"].([]any); ok {
		seen := map[string]bool{}
		for _, g := range list {
			gm, ok := g.(map[string]any)
			if !ok {
				continue
			}
			page, err := h.callInternal(http.MethodPost, h.selfBase+"/api/link/v1/page", token,
				map[string]any{"page": 1, "size": 50, "groupId": json.Number(fmt.Sprint(gm["id"]))})
			if err != nil {
				continue
			}
			rows, _ := page["data"].(map[string]any)["list"].([]any)
			for _, r := range rows {
				rm, ok := r.(map[string]any)
				if !ok {
					continue
				}
				code := fmt.Sprint(rm["code"])
				if code == "" || seen[code] {
					continue
				}
				seen[code] = true
				title := fmt.Sprint(rm["title"])
				hay := tokens(title + " " + fmt.Sprint(rm["original_url"]) + " " + fmt.Sprint(rm["originalUrl"]))
				score := 0
				for tok := range intentTokens {
					if hay[tok] {
						score += 3
					}
				}
				if score > 0 {
					fallback = append(fallback, SemanticMatch{
						Code: code, Title: title, Status: fmt.Sprint(rm["state"]),
						TargetSignature: TargetSignature(fmt.Sprint(rm["originalUrl"])), Score: score,
					})
				}
			}
		}
	}
	limit := q.Limit
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	if len(fallback) > limit {
		fallback = fallback[:limit]
	}
	return ToolEnvelope(gin.H{
		"matches": fallback, "count": len(fallback), "mode": "rule",
		"notice": "回退至历史短链标题规则检索，未调用大模型",
	})
}
