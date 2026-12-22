package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/link/component"
	linkmodel "github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/aqi/qlink-server/internal/link/sharding"
	linkvo "github.com/aqi/qlink-server/internal/link/vo"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

type ShortLinkService struct {
	dbs         []*gorm.DB // ds0, ds1, dsa
	rdb         *redis.Client
	accountAddr string // e.g. "http://localhost:8001"
	rpcToken    string // inter-service auth token
	httpClient  *http.Client
}

func NewShortLinkService(dbs []*gorm.DB, rdb *redis.Client, accountAddr, rpcToken string) *ShortLinkService {
	return &ShortLinkService{dbs: dbs, rdb: rdb, accountAddr: accountAddr, rpcToken: rpcToken,
		httpClient: &http.Client{Timeout: 10 * time.Second}}
}

// maxAddCollisionRetries bounds collision retries. The old implementation
// recursed without limit (and could loop forever when addReq.Code was fixed),
// causing stack growth / runaway MQ handlers on Redis failure (P0-1).
const maxAddCollisionRetries = 5

// errCodeCollision signals that the current code is taken and the handler
// should retry with a fresh one. It is an internal sentinel, not a user error.
var errCodeCollision = errors.New("short link code collision")

// normalizeShortDomain keeps only host-like values and stores a canonical
// scheme-prefixed URL. Legacy MQ messages stored the domainType
// ("OFFICIAL"/"CUSTOM") in the domain field; persisting those would make the
// frontend build a broken URL like https://OFFICIAL/<code>. Keeping the scheme
// also lets older cached frontend bundles treat the value as an explicit host.
func normalizeShortDomain(v string) string {
	h := strings.TrimSpace(v)
	h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
	h = strings.Trim(h, "/")
	if h == "" || strings.ContainsAny(h, "/ \t:") || !strings.Contains(h, ".") {
		return ""
	}
	return "https://" + h
}

// HandleAddShortLink processes add events from both link and mapping queues.
// Collision retries are a bounded loop, never recursion — see P0-1.
func (s *ShortLinkService) HandleAddShortLink(eventMessage *model.EventMessage) bool {
	var addReq request.ShortLinkAddRequest
	if err := json.Unmarshal([]byte(eventMessage.Content), &addReq); err != nil {
		log.Printf("[MQ] unmarshal add request failed: %v", err)
		return false
	}

	accountNo := eventMessage.AccountNo
	messageType := eventMessage.EventMessageType
	// Keep the original code from the controller so the link returned to the
	// user resolves; versioned codes are only tried on collision.
	originalCode := addReq.Code

	for attempt := 0; attempt < maxAddCollisionRetries; attempt++ {
		shortLinkCode := addReq.Code
		if shortLinkCode == "" {
			shortLinkCode = component.CreateShortLinkCode(util.AddUrlPrefix(addReq.OriginalUrl))
		}

		acquired, err := s.acquireCodeLock(shortLinkCode, accountNo)
		if err != nil {
			// Redis failure is NOT a lock collision. Return false so the MQ
			// listener nacks and retries later — never recurse on failure.
			log.Printf("[MQ] acquire code lock failed (attempt %d): %v", attempt+1, err)
			return false
		}
		if !acquired {
			// Genuine lock contention: back off and try again.
			time.Sleep(100 * time.Millisecond)
			continue
		}

		var err2 error
		switch {
		case messageType == string(enums.SHORT_LINK_ADD_LINK):
			err2 = s.handleAddCLink(&addReq, shortLinkCode, accountNo)
		case messageType == string(enums.SHORT_LINK_ADD_MAPPING):
			err2 = s.handleAddMapping(&addReq, shortLinkCode, accountNo)
		default:
			return false
		}
		if err2 == nil {
			s.releaseCodeLock(shortLinkCode, accountNo)
			return true
		}
		if !errors.Is(err2, errCodeCollision) {
			// Non-collision failure (DB error, traffic deduct error, etc.)
			// must not be retried inside this loop — let MQ handle it.
			return false
		}

		// Collision: generate a fresh code from a versioned URL. On the first
		// retry clear the controller-provided code so it can be regenerated.
		// Regenerate a fresh code from a new snowflake prefix on collision;
		// never mutate OriginalUrl (query strings contain '&').
		addReq.Code = ""
		time.Sleep(100 * time.Millisecond)
	}

	// Exhausted all retries — restore the original code in the message in case
	// the caller decides to re-enqueue; return false so MQ can retry/nack.
	addReq.Code = originalCode
	log.Printf("[MQ] add link exhausted %d collision retries (code=%s)", maxAddCollisionRetries, originalCode)
	return false
}

// InvalidateRedirectCache deletes the redirect cache immediately and once
// more after a short delay, closing the read-then-delete race where Dispatch
// re-populates a stale ACTIVE row after a concurrent update/delete.
func InvalidateRedirectCache(rdb *redis.Client, code string) {
	if rdb == nil || code == "" {
		return
	}
	key := constant.FormatShortLinkCacheKey(code)
	ctx := context.Background()
	if err := rdb.Del(ctx, key).Err(); err != nil {
		log.Printf("[Cache] invalidate redirect cache %s failed: %v", code, err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		if err := rdb.Del(ctx, key).Err(); err != nil {
			log.Printf("[Cache] delayed invalidate redirect cache %s failed: %v", code, err)
		}
	}()
}

// handleAddCLink inserts into short_link table (C-side / client-facing).
// Returns errCodeCollision when the code is taken so the caller can retry with
// a fresh code; other errors are returned as-is and handled by MQ.
func (s *ShortLinkService) handleAddCLink(addReq *request.ShortLinkAddRequest, code string, accountNo int64) error {
	dbPrefix, tableSuffix := sharding.RouteShortLink(code)
	dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
	tableName := sharding.GetTableName("short_link", tableSuffix)

	var existing linkmodel.ShortLinkDO
	err := s.dbs[dbIdx].Table(tableName).Where("code = ?", code).First(&existing).Error
	if err == nil {
		// Bounded MQ retries can redeliver an already-committed add event.
		// Treat an identical row as success instead of generating a second
		// versioned code (which would create a duplicate short link).
		if existing.AccountNo == accountNo && existing.OriginalUrl == addReq.OriginalUrl {
			s.confirmTraffic(accountNo, code)
			return nil
		}
		return errCodeCollision
	}
	if err != gorm.ErrRecordNotFound {
		return fmt.Errorf("check short_link code: %w", err)
	}

	// Deduct traffic (call account service)
	if !s.reduceTraffic(accountNo, code) {
		return fmt.Errorf("traffic reduce failed for account %d", accountNo)
	}

	sign := util.MD5(addReq.OriginalUrl)

	// Hash password if provided
	var passwordHash string
	if addReq.Password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(addReq.Password), bcrypt.DefaultCost)
		if err != nil {
			return fmt.Errorf("hash password failed: %w", err)
		}
		passwordHash = string(hash)
	}

	shortLinkDO := linkmodel.ShortLinkDO{
		ID:          int64(util.GenerateSnowflakeID()),
		AccountNo:   accountNo,
		Code:        code,
		Title:       addReq.Title,
		OriginalUrl: addReq.OriginalUrl,
		Domain:      normalizeShortDomain(addReq.Domain),
		GroupID:     int64(addReq.GroupID),
		Expired:     parseExpired(addReq.Expired),
		Sign:        sign,
		State:       string(enums.SL_ACTIVE),
		Password:    passwordHash,
		Del:         0,
	}

	if err := s.dbs[dbIdx].Table(tableName).Create(&shortLinkDO).Error; err != nil {
		if strings.Contains(err.Error(), "Duplicate entry") {
			return errCodeCollision
		}
		return fmt.Errorf("insert short_link: %w", err)
	}
	// Mark the traffic task FINISH only after the short link really exists;
	// otherwise the delayed release message refunds the deduction. Retries
	// hit the idempotent branch above and call this again until it succeeds.
	if !s.confirmTraffic(accountNo, code) {
		return fmt.Errorf("traffic confirm failed for account %d", accountNo)
	}
	// The create API returned the code before this async write completed. If a
	// visitor hit the code in between, Dispatch cached a "not found" marker.
	// Drop it now so the very next request resolves the link that now exists.
	s.invalidateRedirectCache(code)
	return nil
}

// invalidateRedirectCache removes the redirect cache entry for code. It is
// intentionally a DEL (not a write-through): Dispatch is the single writer of
// the positive cache and owns the DB read, so the next request simply reloads
// the authoritative row. Errors are logged but never fail the MQ handler —
// the short negative TTL is the fallback.
func (s *ShortLinkService) invalidateRedirectCache(code string) {
	if s.rdb == nil {
		return
	}
	ctx := context.Background()
	if err := s.rdb.Del(ctx, constant.FormatShortLinkCacheKey(code)).Err(); err != nil {
		log.Printf("[MQ] invalidate redirect cache for %s: %v", code, err)
	}
}

// handleAddMapping inserts into group_code_mapping table (B-side / admin).
// Returns errCodeCollision on code conflict so the caller can retry with a
// fresh code; other errors are returned as-is for MQ retry.
func (s *ShortLinkService) handleAddMapping(addReq *request.ShortLinkAddRequest, code string, accountNo int64) error {
	dbIdx, tableIdx := sharding.RouteGroupCodeMapping(accountNo, int64(addReq.GroupID))
	tableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))

	var existing linkmodel.GroupCodeMappingDO
	// Check code globally: the table has a unique key on code, so a row owned
	// by another account/group must be a collision, not an insert error.
	err := s.dbs[dbIdx].Table(tableName).Where("code = ?", code).First(&existing).Error
	if err == nil {
		if existing.AccountNo == accountNo && existing.GroupID == int64(addReq.GroupID) &&
			existing.OriginalUrl == addReq.OriginalUrl {
			return nil // idempotent redelivery
		}
		return errCodeCollision
	}
	if err != gorm.ErrRecordNotFound {
		return fmt.Errorf("check group_code_mapping: %w", err)
	}

	sign := util.MD5(addReq.OriginalUrl)
	mappingDO := linkmodel.GroupCodeMappingDO{
		ID:          int64(util.GenerateSnowflakeID()),
		AccountNo:   accountNo,
		Code:        code,
		Title:       addReq.Title,
		OriginalUrl: addReq.OriginalUrl,
		Domain:      normalizeShortDomain(addReq.Domain),
		GroupID:     int64(addReq.GroupID),
		Expired:     parseExpired(addReq.Expired),
		Sign:        sign,
		State:       string(enums.SL_ACTIVE),
		Del:         0,
	}

	if err := s.dbs[dbIdx].Table(tableName).Create(&mappingDO).Error; err != nil {
		if strings.Contains(err.Error(), "Duplicate entry") {
			return errCodeCollision
		}
		return fmt.Errorf("insert group_code_mapping: %w", err)
	}
	return nil
}

// HandleDelShortLink processes delete events (soft delete).
func (s *ShortLinkService) HandleDelShortLink(eventMessage *model.EventMessage) bool {
	var delReq request.ShortLinkDelRequest
	if err := json.Unmarshal([]byte(eventMessage.Content), &delReq); err != nil {
		log.Printf("[MQ] unmarshal del request failed: %v", err)
		return false
	}

	accountNo := eventMessage.AccountNo
	messageType := eventMessage.EventMessageType

	if messageType == string(enums.SHORT_LINK_DEL_LINK) {
		dbPrefix, tableSuffix := sharding.RouteShortLink(delReq.Code)
		dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
		tableName := sharding.GetTableName("short_link", tableSuffix)

		result := s.dbs[dbIdx].Table(tableName).
			Where("code = ? AND account_no = ? AND del = 0", delReq.Code, accountNo).
			Update("del", 1)
		if result.Error != nil {
			log.Printf("[MQ] del short_link error: %v", result.Error)
			return false
		}
		log.Printf("[MQ] deleted C-side short link, rows=%d", result.RowsAffected)
		// 失效 Redis 缓存
		if s.rdb != nil {
			cacheKey := constant.FormatShortLinkCacheKey(delReq.Code)
			s.rdb.Del(context.Background(), cacheKey)
		}
		return true

	} else if messageType == string(enums.SHORT_LINK_DEL_MAPPING) {
		dbIdx, tableIdx := sharding.RouteGroupCodeMapping(accountNo, int64(delReq.GroupID))
		tableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))

		result := s.dbs[dbIdx].Table(tableName).
			Where("id = ? AND account_no = ? AND group_id = ? AND del = 0", delReq.MappingID, accountNo, int64(delReq.GroupID)).
			Update("del", 1)
		if result.Error != nil {
			log.Printf("[MQ] del group_code_mapping error: %v", result.Error)
			return false
		}
		log.Printf("[MQ] deleted B-side mapping, rows=%d", result.RowsAffected)
		return true
	}
	return false
}

// HandleUpdateShortLink processes update events.
func (s *ShortLinkService) HandleUpdateShortLink(eventMessage *model.EventMessage) bool {
	var updateReq request.ShortLinkUpdateRequest
	if err := json.Unmarshal([]byte(eventMessage.Content), &updateReq); err != nil {
		log.Printf("[MQ] unmarshal update request failed: %v", err)
		return false
	}

	accountNo := eventMessage.AccountNo
	messageType := eventMessage.EventMessageType

	if messageType == string(enums.SHORT_LINK_UPDATE_LINK) {
		if updateReq.Code == "" {
			log.Printf("[MQ] update short_link skipped: empty code (mappingId=%d)", updateReq.ID)
			return true
		}
		dbPrefix, tableSuffix := sharding.RouteShortLink(updateReq.Code)
		dbIdx := sharding.GetDBIndexByPrefix(dbPrefix)
		tableName := sharding.GetTableName("short_link", tableSuffix)

		updates := map[string]any{}
		if updateReq.Title != "" {
			updates["title"] = updateReq.Title
		}
		if updateReq.ClearDomain {
			updates["domain"] = ""
		} else if updateReq.Domain != "" {
			if d := normalizeShortDomain(updateReq.Domain); d != "" {
				updates["domain"] = d
			}
		}
		if updateReq.OriginalUrl != "" {
			updates["original_url"] = updateReq.OriginalUrl
		}
		if updateReq.ClearExpired {
			updates["expired"] = nil
		} else if updateReq.Expired != "" {
			updates["expired"] = parseExpired(updateReq.Expired)
		}
		if updateReq.ClearPassword {
			updates["password"] = ""
		} else if updateReq.Password != "" {
			hash, err := bcrypt.GenerateFromPassword([]byte(updateReq.Password), bcrypt.DefaultCost)
			if err != nil {
				return false
			}
			updates["password"] = string(hash)
		}
		if len(updates) == 0 {
			return true
		}

		result := s.dbs[dbIdx].Table(tableName).
			Where("code = ? AND account_no = ? AND del = 0", updateReq.Code, accountNo).
			Updates(updates)
		if result.Error != nil {
			log.Printf("[MQ] update short_link error: %v", result.Error)
			return false
		}
		log.Printf("[MQ] updated C-side short link, rows=%d", result.RowsAffected)
		// 失效 Redis 缓存
		if s.rdb != nil {
			cacheKey := constant.FormatShortLinkCacheKey(updateReq.Code)
			s.rdb.Del(context.Background(), cacheKey)
		}
		return true

	} else if messageType == string(enums.SHORT_LINK_UPDATE_MAPPING) {
		dbIdx, tableIdx := sharding.RouteGroupCodeMapping(accountNo, int64(updateReq.GroupID))
		tableName := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", tableIdx))

		updates := map[string]any{}
		if updateReq.Title != "" {
			updates["title"] = updateReq.Title
		}
		if updateReq.ClearDomain {
			updates["domain"] = ""
		} else if updateReq.Domain != "" {
			if d := normalizeShortDomain(updateReq.Domain); d != "" {
				updates["domain"] = d
			}
		}
		if updateReq.OriginalUrl != "" {
			updates["original_url"] = updateReq.OriginalUrl
		}
		if updateReq.ClearExpired {
			updates["expired"] = nil
		} else if updateReq.Expired != "" {
			updates["expired"] = parseExpired(updateReq.Expired)
		}
		if len(updates) == 0 {
			return true
		}

		result := s.dbs[dbIdx].Table(tableName).
			Where("id = ? AND account_no = ? AND group_id = ? AND del = 0", updateReq.ID, accountNo, int64(updateReq.GroupID)).
			Updates(updates)
		if result.Error != nil {
			log.Printf("[MQ] update group_code_mapping error: %v", result.Error)
			return false
		}
		log.Printf("[MQ] updated B-side mapping, rows=%d", result.RowsAffected)
		return true
	}
	return false
}

// acquireCodeLock tries to acquire a distributed lock via Redis Lua.
// Distinguishes genuine lock contention (false, nil) from Redis failures
// (false, err) so callers never recurse on infrastructure errors (P0-1).
func (s *ShortLinkService) acquireCodeLock(code string, accountNo int64) (bool, error) {
	if s.rdb == nil {
		return true, nil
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
	result, err := script.Run(context.Background(), s.rdb, []string{constant.FormatCodeLockKey(code)},
		fmt.Sprintf("%d", accountNo), 30).Int()
	if err != nil {
		return false, fmt.Errorf("acquire code lock: %w", err)
	}
	return result == 1 || result == 2, nil
}

// releaseCodeLock frees the code lock once the DB write succeeds so a
// different account colliding on the same code is not blocked for the full TTL.
func (s *ShortLinkService) releaseCodeLock(code string, accountNo int64) {
	if s.rdb == nil {
		return
	}
	script := redis.NewScript(`
		if redis.call('get', KEYS[1]) == ARGV[1] then
			return redis.call('del', KEYS[1])
		end
		return 0
	`)
	if err := script.Run(context.Background(), s.rdb, []string{constant.FormatCodeLockKey(code)},
		fmt.Sprintf("%d", accountNo)).Err(); err != nil {
		log.Printf("[MQ] release code lock failed (%s): %v", code, err)
	}
}

// reduceTraffic calls the account service to deduct traffic via HTTP RPC.
func (s *ShortLinkService) reduceTraffic(accountNo int64, bizId string) bool {
	if s.accountAddr == "" {
		return true // skip if not configured
	}
	payload, _ := json.Marshal(map[string]any{
		"accountNo": accountNo,
		"bizId":     bizId,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", s.accountAddr+"/api/traffic/v1/reduce", bytes.NewReader(payload))
	if err != nil {
		log.Printf("[RPC] create traffic reduce request error: %v", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("rpc-token", s.rpcToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		log.Printf("[RPC] traffic reduce call error: %v", err)
		return false
	}
	defer resp.Body.Close()

	var result struct {
		Code int `json:"code"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	return result.Code == 0
}

// confirmTraffic tells the account service to mark the traffic task FINISH
// after the link has been persisted. Best-effort with MQ retry: a failure
// returns false so the event is retried (the add handler is idempotent).
func (s *ShortLinkService) confirmTraffic(accountNo int64, bizID string) bool {
	if s.accountAddr == "" || bizID == "" {
		return true
	}
	payload, _ := json.Marshal(map[string]any{
		"accountNo": accountNo,
		"bizId":     bizID,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", s.accountAddr+"/api/traffic/v1/confirm", bytes.NewReader(payload))
	if err != nil {
		log.Printf("[RPC] traffic confirm request error: %v", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("rpc-token", s.rpcToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		log.Printf("[RPC] traffic confirm call error: %v", err)
		return false
	}
	defer resp.Body.Close()
	var result struct {
		Code int `json:"code"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		log.Printf("[RPC] traffic confirm decode error: %v", err)
		return false
	}
	return result.Code == 0
}

func parseExpired(expired any) *time.Time {
	if expired == nil {
		return nil
	}
	var s string
	switch v := expired.(type) {
	case string:
		s = v
	case float64:
		if v < 0 {
			return nil // -1 = permanent
		}
		s = fmt.Sprintf("%.0f", v)
	case json.Number:
		n, _ := v.Int64()
		if n < 0 {
			return nil
		}
		s = v.String()
	default:
		return nil
	}
	if s == "" || s == "-1" {
		return nil
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02", s, time.Local)
		if err != nil {
			return nil
		}
	}
	return &t
}

// GetLinkSummary returns aggregate link counts across all shards.
func (s *ShortLinkService) GetLinkSummary(accountNo int64) (*linkvo.LinkSummaryVO, error) {
	result := &linkvo.LinkSummaryVO{}
	today := time.Now().Format("2006-01-02")

	// Iterate DB shards × table shards. The old code used the DB prefixes
	// ["0","1","a"] as table suffixes, querying a non-existent short_link_1
	// and failing the whole summary; only table suffix "0" and "a" exist.
	for _, prefix := range sharding.DBPrefixList {
		dbIdx := sharding.GetDBIndexByPrefix(prefix)
		for _, suffix := range sharding.TableSuffixList {
			tableName := sharding.GetTableName("short_link", suffix)

			// Total (del=0)
			var total int64
			if err := s.dbs[dbIdx].Table(tableName).Where("account_no = ? AND del = 0", accountNo).Count(&total).Error; err != nil {
				return nil, fmt.Errorf("query total failed: %w", err)
			}

			// Active
			var active int64
			if err := s.dbs[dbIdx].Table(tableName).Where("account_no = ? AND state = 'ACTIVE' AND del = 0", accountNo).Count(&active).Error; err != nil {
				return nil, fmt.Errorf("query active failed: %w", err)
			}

			// Today created
			var todayCreated int64
			if err := s.dbs[dbIdx].Table(tableName).Where("account_no = ? AND gmt_create >= ? AND del = 0", accountNo, today).Count(&todayCreated).Error; err != nil {
				return nil, fmt.Errorf("query today created failed: %w", err)
			}

			result.TotalLinks += total
			result.ActiveLinks += active
			result.TodayCreated += todayCreated
		}
	}

	return result, nil
}

// CleanupExpiredLinks marks expired short links as deleted and purges rows
// that have been soft-deleted for more than 30 days. Runs hourly via the
// scheduler. Cache entries for expired links are invalidated so the next
// request observes the expired state immediately.
func (s *ShortLinkService) CleanupExpiredLinks() {
	now := time.Now()
	ctx := context.Background()
	marked, purged := 0, 0
	cutoff := now.AddDate(0, 0, -30)

	for dbIdx, db := range s.dbs {
		for _, suffix := range sharding.TableSuffixList {
			table := sharding.GetTableName("short_link", suffix)
			var codes []string
			if err := db.Table(table).
				Where("expired IS NOT NULL AND expired < ? AND del = 0", now).
				Limit(1000).Pluck("code", &codes).Error; err != nil {
				log.Printf("[Cleanup] scan expired %d.%s failed: %v", dbIdx, table, err)
				continue
			}
			if len(codes) > 0 {
				res := db.Table(table).Where("code IN ? AND del = 0", codes).Update("del", 1)
				if res.Error != nil {
					log.Printf("[Cleanup] mark expired %d.%s failed: %v", dbIdx, table, res.Error)
				} else {
					marked += int(res.RowsAffected)
					if s.rdb != nil {
						for _, code := range codes {
							s.rdb.Del(ctx, constant.FormatShortLinkCacheKey(code))
						}
					}
				}
			}
			res := db.Exec("DELETE FROM "+table+" WHERE del = 1 AND gmt_modified < ? LIMIT 2000", cutoff)
			if res.Error != nil {
				log.Printf("[Cleanup] purge deleted %d.%s failed: %v", dbIdx, table, res.Error)
			} else {
				purged += int(res.RowsAffected)
			}
		}
	}

	// group_code_mapping lives in DB shards 0/1 only (account_no%2).
	for dbIdx := 0; dbIdx < 2 && dbIdx < len(s.dbs); dbIdx++ {
		db := s.dbs[dbIdx]
		for _, suffix := range []string{"0", "1"} {
			table := sharding.GetTableName("group_code_mapping", suffix)
			res := db.Table(table).Where("expired IS NOT NULL AND expired < ? AND del = 0", now).Update("del", 1)
			if res.Error != nil {
				log.Printf("[Cleanup] mark expired mapping %d.%s failed: %v", dbIdx, table, res.Error)
			} else {
				marked += int(res.RowsAffected)
			}
			res = db.Exec("DELETE FROM "+table+" WHERE del = 1 AND gmt_modified < ? LIMIT 2000", cutoff)
			if res.Error != nil {
				log.Printf("[Cleanup] purge deleted mapping %d.%s failed: %v", dbIdx, table, res.Error)
			} else {
				purged += int(res.RowsAffected)
			}
		}
	}
	log.Printf("[Cleanup] expired links marked=%d purged=%d", marked, purged)
}

// ReconcileLinkTables repairs drift between short_link (redirect source of
// truth for del/state) and group_code_mapping (list source of truth for
// title). It scans a bounded number of rows per run to stay cheap.
func (s *ShortLinkService) ReconcileLinkTables() {
	checked, fixed := 0, 0
	const pageSize = 1000
	const maxRows = 20000

	for dbIdx, db := range s.dbs {
		for _, suffix := range sharding.TableSuffixList {
			table := sharding.GetTableName("short_link", suffix)
			var lastID int64
			tableChecked := 0 // per-table budget so later shards are never starved
			for tableChecked < maxRows {
				var rows []struct {
					ID        int64  `gorm:"column:id"`
					Code      string `gorm:"column:code"`
					AccountNo int64  `gorm:"column:account_no"`
					GroupID   int64  `gorm:"column:group_id"`
					Title     string `gorm:"column:title"`
					State     string `gorm:"column:state"`
					Del       int    `gorm:"column:del"`
				}
				if err := db.Table(table).
					Select("id, code, account_no, group_id, title, state, del").
					Where("id > ?", lastID).Order("id ASC").Limit(pageSize).Find(&rows).Error; err != nil {
					log.Printf("[Reconcile] scan %d.%s failed: %v", dbIdx, table, err)
					break
				}
				if len(rows) == 0 {
					break
				}
				for _, r := range rows {
					lastID = r.ID
					checked++
					tableChecked++
					mDbIdx, mTableIdx := sharding.RouteGroupCodeMapping(r.AccountNo, r.GroupID)
					mTable := sharding.GetTableName("group_code_mapping", fmt.Sprintf("%d", mTableIdx))
					var m struct {
						ID    int64  `gorm:"column:id"`
						Title string `gorm:"column:title"`
						State string `gorm:"column:state"`
						Del   int    `gorm:"column:del"`
					}
					if err := s.dbs[mDbIdx].Table(mTable).
						Select("id, title, state, del").
						Where("code = ? AND account_no = ? AND group_id = ?", r.Code, r.AccountNo, r.GroupID).
						First(&m).Error; err != nil {
						// Missing mapping row: rebuild from short_link (redirect source of truth)
						// instead of skipping, which left links redirectable but invisible in lists.
						if errors.Is(err, gorm.ErrRecordNotFound) && r.Del == 0 {
							var c linkmodel.ShortLinkDO
							if e := db.Table(table).Where("id = ?", r.ID).First(&c).Error; e == nil {
								repair := linkmodel.GroupCodeMappingDO{
									ID:          int64(util.GenerateSnowflakeID()),
									AccountNo:   c.AccountNo,
									Code:        c.Code,
									Title:       c.Title,
									OriginalUrl: c.OriginalUrl,
									Domain:      c.Domain,
									GroupID:     c.GroupID,
									Expired:     c.Expired,
									Sign:        c.Sign,
									State:       c.State,
									Del:         0,
								}
								if e := s.dbs[mDbIdx].Table(mTable).Create(&repair).Error; e == nil {
									fixed++
								} else {
									log.Printf("[Reconcile] rebuild mapping %s failed: %v", r.Code, e)
								}
							}
						}
						continue
					}
					if m.Del != r.Del {
						// short_link is the source of truth for del/state; never
						// delete a live short_link just because mapping was soft-deleted.
						s.dbs[mDbIdx].Table(mTable).Where("id = ?", m.ID).Update("del", r.Del)
						InvalidateRedirectCache(s.rdb, r.Code)
						fixed++
					}
					if m.State != "" && r.State != "" && m.State != r.State {
						s.dbs[mDbIdx].Table(mTable).Where("id = ?", m.ID).Update("state", r.State)
						if s.rdb != nil {
							InvalidateRedirectCache(s.rdb, r.Code)
						}
						fixed++
					}
					if m.Title != "" && m.Title != r.Title {
						db.Table(table).Where("id = ?", r.ID).Update("title", m.Title)
						fixed++
					}
				}
				if len(rows) < pageSize {
					break
				}
			}
		}
	}
	log.Printf("[Reconcile] checked=%d fixed=%d", checked, fixed)
}
