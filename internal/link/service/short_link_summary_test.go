package service

import (
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	linkmodel "github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/sharding"
)

// newSummaryDB creates one link shard with both physical tables.
func newSummaryDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	for _, suffix := range sharding.TableSuffixList {
		require.NoError(t, db.Table("short_link_"+suffix).AutoMigrate(&linkmodel.ShortLinkDO{}))
	}
	return db
}

func seedSummaryLink(t *testing.T, db *gorm.DB, table string, id int64, state string, del int, created time.Time) {
	t.Helper()
	row := linkmodel.ShortLinkDO{
		ID:        id,
		AccountNo: 42,
		Code:      table + "-code",
		State:     state,
		Del:       del,
		GmtCreate: created,
	}
	require.NoError(t, db.Table(table).Create(&row).Error)
	// GORM's autoCreateTime may rewrite the value; force the intended date.
	require.NoError(t, db.Exec("UPDATE "+table+" SET gmt_create = ? WHERE id = ?", created, id).Error)
}

// TestGetLinkSummary_AllShardCombinations: the old code used DB prefixes
// ["0","1","a"] as table suffixes and queried a non-existent short_link_1,
// so every summary request failed. Only DB×table combinations exist.
func TestGetLinkSummary_AllShardCombinations(t *testing.T) {
	dbs := make([]*gorm.DB, len(sharding.DBPrefixList))
	for i := range dbs {
		dbs[i] = newSummaryDB(t)
	}

	now := time.Now()
	yesterday := now.AddDate(0, 0, -1)
	seedSummaryLink(t, dbs[0], "short_link_0", 1, "ACTIVE", 0, now)
	seedSummaryLink(t, dbs[0], "short_link_0", 2, "ACTIVE", 0, yesterday)
	seedSummaryLink(t, dbs[1], "short_link_a", 3, "ACTIVE", 0, now)
	seedSummaryLink(t, dbs[1], "short_link_a", 4, "INACTIVE", 0, now)
	seedSummaryLink(t, dbs[1], "short_link_a", 5, "ACTIVE", 1, now)
	seedSummaryLink(t, dbs[2], "short_link_0", 6, "ACTIVE", 0, now)

	svc := NewShortLinkService(dbs, nil, "", "")
	summary, err := svc.GetLinkSummary(42)
	require.NoError(t, err, "no query must target a missing shard table")

	assert.Equal(t, int64(5), summary.TotalLinks)
	assert.Equal(t, int64(4), summary.ActiveLinks)
	assert.Equal(t, int64(4), summary.TodayCreated)
}
