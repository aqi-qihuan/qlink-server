package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/aqi/qlink-server/internal/common/interceptor"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type EventSubscription struct {
	ID          uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	AccountNo   int64     `gorm:"column:account_no" json:"account_no"`
	Endpoint    string    `gorm:"column:endpoint;size:512" json:"endpoint"`
	Secret      string    `gorm:"column:secret;size:128" json:"secret"`
	EventTypes  string    `gorm:"column:event_types;size:256" json:"event_types"`
	FiltersJSON string    `gorm:"column:filters_json;type:text" json:"filters_json"`
	Status      string    `gorm:"column:status;size:16" json:"status"`
	LastCursor  uint64    `gorm:"column:last_cursor" json:"last_cursor"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (EventSubscription) TableName() string { return "aqicloud_link_0.agent_event_subscription" }

type EventDeliveryLog struct {
	ID             uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	SubscriptionID uint64    `gorm:"column:subscription_id" json:"subscription_id"`
	AccountNo      int64     `gorm:"column:account_no" json:"account_no"`
	EventID        string    `gorm:"column:event_id;size:64" json:"event_id"`
	Status         string    `gorm:"column:status;size:16" json:"status"`
	HTTPStatus     int       `gorm:"column:http_status" json:"http_status"`
	ErrorMsg       string    `gorm:"column:error_msg;size:512" json:"error_msg"`
	DeliveredAt    time.Time `gorm:"column:delivered_at;autoCreateTime" json:"delivered_at"`
}

// deliveryLogTable is fully qualified for MySQL; unit tests override it.
var deliveryLogTable = "aqicloud_link_0.agent_event_delivery_log"

func (EventDeliveryLog) TableName() string { return deliveryLogTable }

// VisitEvent is the normalized ClickHouse visit stream payload for external agents.
type VisitEvent struct {
	EventID   string `json:"eventId"`
	Type      string `json:"type"`
	AccountNo int64  `json:"accountNo"`
	Code      string `json:"code"`
	PV        uint64 `json:"pv"`
	UV        uint64 `json:"uv"`
	Referer   string `json:"referer"`
	Province  string `json:"province"`
	City      string `json:"city"`
	Browser   string `json:"browserName"`
	OS        string `json:"os"`
	Device    string `json:"deviceType"`
	StartTime string `json:"startTime"`
	EndTime   string `json:"endTime"`
	Sample    bool   `json:"sample"`
	Mode      string `json:"mode"`
}

type SubscriptionManager struct {
	db        *gorm.DB
	ch        clickhouse.Conn
	rdb       *redis.Client
	client    *http.Client
	allowPriv bool
}

func NewSubscriptionManager(db *gorm.DB, ch clickhouse.Conn, rdb *redis.Client, allowPrivate bool) *SubscriptionManager {
	client := &http.Client{Timeout: 6 * time.Second}
	// SSRF hardening: every redirect hop is re-validated with the same
	// public-host policy, so a public endpoint cannot 302 into intranet.
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return fmt.Errorf("too many redirects")
		}
		if _, err := ValidateWebhookURL(req.URL.String(), allowPrivate); err != nil {
			return fmt.Errorf("redirect blocked: %w", err)
		}
		return nil
	}
	return &SubscriptionManager{
		db: db, ch: ch, rdb: rdb, allowPriv: allowPrivate,
		client: client,
	}
}

// ValidateWebhookURL blocks SSRF: only public http/https hosts are accepted by default.
func ValidateWebhookURL(raw string, allowPrivate bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid webhook url")
	}
	if len(u.String()) > 512 {
		return "", fmt.Errorf("webhook url too long")
	}
	host := u.Hostname()
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("cannot resolve webhook host")
	}
	for _, ip := range ips {
		if !allowPrivate && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()) {
			return "", fmt.Errorf("webhook host resolves to a non-public address")
		}
	}
	return u.String(), nil
}

// Sign returns the X-QLink-Signature header value: sha256=<HMAC-SHA256(secret, ts.body)>.
func Sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func randomSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func subEnvelope(data any) gin.H {
	return gin.H{
		"code": 0, "data": data, "msg": "",
		"sample": false, "mode": "stream",
		"notice": "ClickHouse 事件订阅：真实账号数据，Webhook 使用 HMAC-SHA256 签名",
	}
}

func subError(msg string) gin.H {
	return gin.H{"code": -1, "data": nil, "msg": msg, "sample": false, "mode": "stream"}
}

// Create handles POST /api/agent/v1/subscriptions/create.
func (m *SubscriptionManager) Create(c *gin.Context) {
	user := interceptor.GetLoginUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, subError("authentication required"))
		return
	}
	var req struct {
		Endpoint   string         `json:"endpoint"`
		EventTypes []string       `json:"eventTypes"`
		Filters    map[string]any `json:"filters"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, subError("invalid request body"))
		return
	}
	endpoint, err := ValidateWebhookURL(req.Endpoint, m.allowPriv)
	if err != nil {
		c.JSON(http.StatusBadRequest, subError(err.Error()))
		return
	}
	if len(req.EventTypes) == 0 {
		req.EventTypes = []string{"visit"}
	}
	secret, err := randomSecret()
	if err != nil {
		c.JSON(http.StatusInternalServerError, subError("secret generation failed"))
		return
	}
	typesJSON, _ := json.Marshal(req.EventTypes)
	filtersJSON, _ := json.Marshal(req.Filters)
	row := EventSubscription{
		AccountNo: user.AccountNo, Endpoint: endpoint, Secret: secret,
		EventTypes: string(typesJSON), FiltersJSON: string(filtersJSON), Status: "ACTIVE",
	}
	if err := m.db.Create(&row).Error; err != nil {
		c.JSON(http.StatusInternalServerError, subError("create subscription failed"))
		return
	}
	c.JSON(http.StatusOK, subEnvelope(gin.H{
		"id": row.ID, "endpoint": row.Endpoint, "eventTypes": req.EventTypes,
		"secret": row.Secret, "status": row.Status,
	}))
}

// List handles GET /api/agent/v1/subscriptions/list (secret masked).
func (m *SubscriptionManager) List(c *gin.Context) {
	user := interceptor.GetLoginUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, subError("authentication required"))
		return
	}
	var rows []EventSubscription
	if err := m.db.Where("account_no = ? AND status = ?", user.AccountNo, "ACTIVE").Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, subError("list failed"))
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{
			"id": r.ID, "endpoint": r.Endpoint, "eventTypes": r.EventTypes,
			"status": r.Status, "lastCursor": r.LastCursor,
			"secret": r.Secret[:8] + "…",
		})
	}
	c.JSON(http.StatusOK, subEnvelope(out))
}

// Delete handles POST /api/agent/v1/subscriptions/del.
func (m *SubscriptionManager) Delete(c *gin.Context) {
	user := interceptor.GetLoginUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, subError("authentication required"))
		return
	}
	var req struct {
		ID uint64 `json:"id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.ID == 0 {
		c.JSON(http.StatusBadRequest, subError("id is required"))
		return
	}
	res := m.db.Model(&EventSubscription{}).
		Where("id = ? AND account_no = ?", req.ID, user.AccountNo).
		Update("status", "DELETED")
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, subError("subscription not found"))
		return
	}
	c.JSON(http.StatusOK, subEnvelope(gin.H{"id": req.ID, "status": "DELETED"}))
}

func (m *SubscriptionManager) queryEvents(ctx context.Context, accountNo int64, cursor uint64, limit int) ([]VisitEvent, error) {
	if m.ch == nil {
		return nil, fmt.Errorf("clickhouse unavailable")
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := m.ch.Query(ctx, `SELECT code, referer, is_new, account_no, province, city, ip,
		browser_name, os, device_type, pv, uv, start_time, end_time, ts
		FROM visit_stats.visit_stats FINAL
		WHERE account_no = ? AND ts >= ? ORDER BY ts LIMIT ?`,
		accountNo, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]VisitEvent, 0)
	for rows.Next() {
		var e VisitEvent
		var ts uint64
		var isNew uint64
		var ip string // intentionally discarded: visitor IP is never exposed to agents
		var startAt, endAt time.Time
		if err := rows.Scan(&e.Code, &e.Referer, &isNew, &e.AccountNo, &e.Province, &e.City,
			&ip, &e.Browser, &e.OS, &e.Device, &e.PV, &e.UV, &startAt, &endAt, &ts); err != nil {
			return nil, err
		}
		e.EventID = fmt.Sprintf("%s-%d", e.Code, ts)
		e.Type = "visit"
		e.StartTime = startAt.Format(time.RFC3339)
		e.EndTime = endAt.Format(time.RFC3339)
		e.Sample = false
		e.Mode = "stream"
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListDeliveries serves GET /api/agent/v1/subscriptions/deliveries for audit/retry inspection.
func (m *SubscriptionManager) ListDeliveries(c *gin.Context) {
	user := interceptor.GetLoginUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, subError("authentication required"))
		return
	}
	subID, _ := strconv.ParseUint(c.Query("subscriptionId"), 10, 64)
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	tx := m.db.Where("account_no = ?", user.AccountNo)
	if subID > 0 {
		tx = tx.Where("subscription_id = ?", subID)
	}
	var rows []EventDeliveryLog
	if err := tx.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, subError("query deliveries failed"))
		return
	}
	c.JSON(http.StatusOK, subEnvelope(rows))
}

// recentDeliveredIDs returns SUCCESS event IDs delivered recently for a
// subscription, used to dedupe same-second events around the cursor.
func (m *SubscriptionManager) recentDeliveredIDs(ctx context.Context, subID uint64) map[string]bool {
	out := map[string]bool{}
	if m.db == nil {
		return out
	}
	since := time.Now().Add(-24 * time.Hour)
	rows := []EventDeliveryLog{}
	if err := m.db.Where("subscription_id = ? AND status = ? AND delivered_at > ?", subID, "SUCCESS", since).
		Order("id DESC").Limit(1000).Find(&rows).Error; err != nil {
		return out
	}
	for _, r := range rows {
		out[r.EventID] = true
	}
	return out
}

// CleanupDeliveryLogs keeps delivery audit logs bounded (default 30 days).
func (m *SubscriptionManager) CleanupDeliveryLogs(days int) {
	if days <= 0 {
		days = 30
	}
	_ = m.db.Where("delivered_at < ?", time.Now().AddDate(0, 0, -days)).Delete(&EventDeliveryLog{}).Error
}

// Stream handles GET /api/agent/v1/subscriptions/stream (SSE with token header).
// Clients use fetch + ReadableStream (not native EventSource, which cannot set headers).
func (m *SubscriptionManager) Stream(c *gin.Context) {
	user := interceptor.GetLoginUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, subError("authentication required"))
		return
	}
	cursor, _ := strconv.ParseUint(c.Query("since"), 10, 64)
	if last := c.GetHeader("Last-Event-ID"); last != "" {
		if v, err := strconv.ParseUint(last, 10, 64); err == nil {
			cursor = v
		}
	}
	seen := map[string]bool{}
	c.Header("Content-Type", "text/event-stream; charset=utf-8")
	c.Header("Cache-Control", "no-cache, no-transform")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, subError("streaming unsupported"))
		return
	}
	_, _ = fmt.Fprintf(c.Writer, "event: ready\ndata: %s\n\n", `{"sample":false,"mode":"stream"}`)
	flusher.Flush()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		events, err := m.queryEvents(c.Request.Context(), user.AccountNo, cursor, 50)
		if err == nil {
			for _, e := range events {
				if seen[e.EventID] {
					continue
				}
				seen[e.EventID] = true
				b, _ := json.Marshal(e)
				_, _ = fmt.Fprintf(c.Writer, "event: visit\nid: %s\ndata: %s\n\n", e.EventID, b)
				if ts := strings.SplitN(e.EventID, "-", 2); len(ts) == 2 {
					if v, err := strconv.ParseUint(ts[1], 10, 64); err == nil && v > cursor {
						cursor = v
					}
				}
			}
			flusher.Flush()
		}
		select {
		case <-c.Request.Context().Done():
			return
		case <-ticker.C:
			_, _ = fmt.Fprint(c.Writer, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (m *SubscriptionManager) deliverOne(sub EventSubscription, ev VisitEvent) (int, string) {
	body, _ := json.Marshal(ev)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequest(http.MethodPost, sub.Endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, err.Error()
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-QLink-Event", ev.Type)
		req.Header.Set("X-QLink-Delivery", ev.EventID)
		req.Header.Set("X-QLink-Timestamp", ts)
		req.Header.Set("X-QLink-Signature", Sign(sub.Secret, ts, body))
		resp, err := m.client.Do(req)
		if err != nil {
			if attempt == 2 {
				return 0, err.Error()
			}
			time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.StatusCode, ""
		}
		if attempt == 2 {
			return resp.StatusCode, fmt.Sprintf("upstream HTTP %d", resp.StatusCode)
		}
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return 0, "delivery exhausted"
}

// DispatchOnce polls ClickHouse once and fans out to active webhook subscriptions.
// Called by the link service scheduler; guarded by a Redis lock for single execution.
func (m *SubscriptionManager) DispatchOnce(ctx context.Context) {
	if m.rdb != nil {
		locked, err := m.rdb.SetNX(ctx, "qlink:lock:agent:dispatch", "1", 20*time.Second).Result()
		if err != nil || !locked {
			return
		}
		defer m.rdb.Del(ctx, "qlink:lock:agent:dispatch")
	}
	var subs []EventSubscription
	if err := m.db.Where("status = ?", "ACTIVE").Limit(100).Find(&subs).Error; err != nil {
		return
	}
	byAccount := map[int64][]EventSubscription{}
	for _, s := range subs {
		byAccount[s.AccountNo] = append(byAccount[s.AccountNo], s)
	}
	for accountNo, list := range byAccount {
		// First-time subscriptions start at the current max(ts): a new webhook
		// receives events created after it, without replaying full history.
		for i := range list {
			if list[i].LastCursor == 0 {
				var maxTS uint64
				_ = m.ch.QueryRow(ctx, `SELECT coalesce(max(ts), 0) FROM visit_stats.visit_stats FINAL WHERE account_no = ?`, accountNo).Scan(&maxTS)
				_ = m.db.Model(&EventSubscription{}).Where("id = ?", list[i].ID).Update("last_cursor", maxTS).Error
				list[i].LastCursor = maxTS
			}
		}
		minCursor := uint64(0)
		for _, s := range list {
			if s.LastCursor > minCursor {
				minCursor = s.LastCursor
			}
		}
		// Inclusive lower bound + per-subscription SUCCESS dedupe so
		// same-second rows are no longer dropped by the cursor.
		events, err := m.queryEvents(ctx, accountNo, minCursor, 200)
		if err != nil || len(events) == 0 {
			continue
		}
		for _, sub := range list {
			delivered := m.recentDeliveredIDs(ctx, sub.ID)
			newCursor := sub.LastCursor
			for _, ev := range events {
				parts := strings.SplitN(ev.EventID, "-", 2)
				if len(parts) != 2 {
					continue
				}
				ts, _ := strconv.ParseUint(parts[1], 10, 64)
				if ts < sub.LastCursor || delivered[ev.EventID] {
					continue
				}
				status, errMsg := m.deliverOne(sub, ev)
				ok := errMsg == ""
				logRow := EventDeliveryLog{
					SubscriptionID: sub.ID, AccountNo: accountNo, EventID: ev.EventID,
					Status: "SUCCESS", HTTPStatus: status, ErrorMsg: errMsg,
				}
				if !ok {
					logRow.Status = "FAILED"
				}
				_ = m.db.Create(&logRow).Error
				if ok && ts > newCursor {
					newCursor = ts
				}
			}
			if newCursor != sub.LastCursor {
				_ = m.db.Model(&EventSubscription{}).Where("id = ?", sub.ID).Update("last_cursor", newCursor).Error
			}
		}
	}
}
