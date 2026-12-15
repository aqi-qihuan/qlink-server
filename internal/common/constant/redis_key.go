package constant

import (
	"fmt"
	"os"
	"strings"
)

// RedisNamespace is prepended to every qlink Redis key so multiple projects
// can share one Redis instance without collisions. Set REDIS_KEY_PREFIX=qlink:
// in deployments; empty keeps the historical local-dev behavior.
func RedisNamespace() string {
	return os.Getenv("REDIS_KEY_PREFIX")
}

func RedisKey(key string) string {
	prefix := RedisNamespace()
	if prefix == "" {
		return key
	}
	return strings.TrimSpace(prefix) + key
}

const (
	// CHECK_CODE_KEY is the Redis key pattern for verification codes.
	// Format: code:SEND_CODE_ENUM:phone
	CHECK_CODE_KEY = "code:%s:%s"

	// SUBMIT_ORDER_TOKEN_KEY is the Redis key for order submission idempotency.
	// Format: order:submit:accountNo:requestToken
	SUBMIT_ORDER_TOKEN_KEY = "order:submit:%d:%s"

	// DAY_TOTAL_TRAFFIC is the Redis key for daily traffic quota counter.
	// Format: lock:traffic:day_total:accountNo
	DAY_TOTAL_TRAFFIC = "lock:traffic:day_total:%d"

	// SHORT_LINK_CACHE_KEY is the Redis key for short link redirect cache (Hash).
	// Format: sl:redirect:{code}
	// Fields: url, del, state
	SHORT_LINK_CACHE_KEY = "sl:redirect:%s"

	// OAUTH_STATE_KEY is the Redis key for OAuth CSRF state token.
	// Format: oauth:state:{stateToken}
	// Value: redirectTo URL, TTL: 10 minutes
	OAUTH_STATE_KEY = "oauth:state:%s"

	// CODE_LOCK_KEY is the Redis key for the short-link code creation lock.
	// Format: lock:code:{code}
	CODE_LOCK_KEY = "lock:code:%s"
)

// FormatCodeLockKey formats the short-link code creation lock key.
func FormatCodeLockKey(code string) string {
	return RedisKey(fmt.Sprintf(CODE_LOCK_KEY, code))
}

// FormatCheckCodeKey formats the verification code Redis key.
func FormatCheckCodeKey(sendCodeType string, phone string) string {
	return RedisKey(fmt.Sprintf(CHECK_CODE_KEY, sendCodeType, phone))
}

// FormatSubmitOrderTokenKey formats the order token Redis key.
func FormatSubmitOrderTokenKey(accountNo int64, requestToken string) string {
	return RedisKey(fmt.Sprintf(SUBMIT_ORDER_TOKEN_KEY, accountNo, requestToken))
}

// FormatDayTotalTrafficKey formats the daily traffic Redis key.
func FormatDayTotalTrafficKey(accountNo int64) string {
	return RedisKey(fmt.Sprintf(DAY_TOTAL_TRAFFIC, accountNo))
}

// FormatShortLinkCacheKey formats the short link cache Redis key.
func FormatShortLinkCacheKey(code string) string {
	return RedisKey(fmt.Sprintf(SHORT_LINK_CACHE_KEY, code))
}

// FormatOAuthStateKey formats the OAuth CSRF state Redis key.
func FormatOAuthStateKey(state string) string {
	return RedisKey(fmt.Sprintf(OAUTH_STATE_KEY, state))
}
