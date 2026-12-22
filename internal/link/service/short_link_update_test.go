package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/stretchr/testify/require"
)

func TestParseExpiredUsesLocalTimezone(t *testing.T) {
	orig := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = orig }()

	got := parseExpired("2026-12-31 23:59:59")
	require.NotNil(t, got)
	require.Equal(t, 2026, got.In(time.Local).Year())
	require.Equal(t, time.December, got.In(time.Local).Month())
	require.Equal(t, 31, got.In(time.Local).Day())
	require.Equal(t, 23, got.In(time.Local).Hour())
	require.Equal(t, 59, got.In(time.Local).Minute())
}

func TestShortLinkUpdateRequestClearFlags(t *testing.T) {
	var req request.ShortLinkUpdateRequest
	require.NoError(t, json.Unmarshal([]byte(`{"mappingId":"650131277604717002","clearPassword":true,"clearExpired":true,"clearDomain":true}`), &req))
	require.Equal(t, int64(650131277604717002), int64(req.ID))
	require.True(t, req.ClearPassword)
	require.True(t, req.ClearExpired)
	require.True(t, req.ClearDomain)
}
