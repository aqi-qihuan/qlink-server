package service

import (
	"context"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPageRecord_RealCH_UInt64Scan reproduces the production bug: CH stores
// ts/is_new/account_no as UInt64, and scanning them into VO int64/int fields
// fails with "converting UInt64 to *int64 is unsupported". gated on a local
// CH at 127.0.0.1:19001 with visit_stats.visit_stats seeded, so CI without
// CH skips it.
func TestPageRecord_RealCH_UInt64Scan(t *testing.T) {
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{"127.0.0.1:19001"},
		Auth: clickhouse.Auth{Database: "visit_stats", Username: "default", Password: ""},
	})
	if err != nil {
		t.Skipf("no local CH: %v", err)
	}
	if err := conn.Ping(context.Background()); err != nil {
		t.Skipf("local CH not reachable: %v", err)
	}
	defer conn.Close()

	svc := NewVisitStatsService(conn, nil)
	page, err := svc.PageRecord(context.Background(), 650028960930857170, "14kWhgU0", 1, 10)
	require.NoError(t, err)
	require.NotNil(t, page)
	assert.GreaterOrEqual(t, page.Total, int64(1))
	require.NotEmpty(t, page.Data)
	assert.Equal(t, int64(650028960930857170), page.Data[0].AccountNo)
	assert.Equal(t, "14kWhgU0", page.Data[0].Code)
	assert.NotZero(t, page.Data[0].VisitTime, "ts must be scanned via uint64 then cast")
	assert.NotEmpty(t, page.Data[0].StartTime)
}
