package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/data/vo"
)

const dashboardCacheTTL = 60 * time.Second

// GetDashboard returns aggregated dashboard stats for a user account.
// Results are cached in Redis for 60 seconds to reduce ClickHouse load.
func (s *VisitStatsService) GetDashboard(ctx context.Context, accountNo int64, code, startTime, endTime string) (*vo.DashboardVO, error) {

	// Default range: last 30 days — resolved BEFORE the cache key is built,
	// so an empty-range request caches under its resolved dates
	// (data:dashboard:<no>:<start>:<end>) instead of a shared
	// "data:dashboard:<no>::" key whose payload goes stale across midnight.
	if startTime == "" {
		startTime = time.Now().AddDate(0, 0, -30).Format("20060102")
	}
	if endTime == "" {
		endTime = time.Now().Format("20060102")
	}

	// Optional per-code filter: empty means all links of this account.
	codeFilter := ""
	rangeArgs := []any{accountNo, startTime, endTime}
	if code != "" {
		codeFilter = " AND code = $4"
		rangeArgs = append(rangeArgs, code)
	}

	// Check Redis cache first
	cacheKey := constant.RedisKey(fmt.Sprintf("data:dashboard:%d:%s:%s:%s", accountNo, code, startTime, endTime))
	if s.rdb != nil {
		cached, err := s.rdb.Get(ctx, cacheKey).Result()
		if err == nil && cached != "" {
			var d vo.DashboardVO
			if json.Unmarshal([]byte(cached), &d) == nil {
				return &d, nil
			}
		}
	}

	today := time.Now().Format("20060102")

	d := &vo.DashboardVO{}

	// Total PV/UV/IP in range
	err := s.conn.QueryRow(ctx,
		`SELECT toInt64(sum(pv)), toInt64(sum(uv)), toInt64(count(DISTINCT ip))
		 FROM visit_stats FINAL WHERE account_no = $1
		 AND toYYYYMMDD(start_time) BETWEEN $2 AND $3`+codeFilter,
		rangeArgs...).Scan(&d.TotalPV, &d.TotalUV, &d.TotalIPCount)
	if err != nil {
		return nil, fmt.Errorf("dashboard total stats: %w", err)
	}

	// Today's stats
	todayFilter := ""
	todayArgs := []any{accountNo, today}
	if code != "" {
		todayFilter = " AND code = $3"
		todayArgs = append(todayArgs, code)
	}
	err = s.conn.QueryRow(ctx,
		`SELECT toInt64(sum(pv)), toInt64(sum(uv)), toInt64(count(DISTINCT ip)), toInt64(sum(if(is_new=1, uv, 0)))
		 FROM visit_stats FINAL WHERE account_no = $1 AND toYYYYMMDD(start_time) = $2`+todayFilter,
		todayArgs...).Scan(&d.TodayPV, &d.TodayUV, &d.TodayIPCount, &d.TodayNewUV)
	if err != nil {
		return nil, fmt.Errorf("dashboard today stats: %w", err)
	}

	// Top 10 links by PV
	rows, err := s.conn.Query(ctx,
		`SELECT code, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1
		 AND toYYYYMMDD(start_time) BETWEEN $2 AND $3`+codeFilter+`
		 GROUP BY code ORDER BY pv_count DESC LIMIT 10`,
		rangeArgs...)
	if err != nil {
		return nil, fmt.Errorf("dashboard top links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t vo.TopLinkVO
		if err := rows.Scan(&t.Code, &t.PVCount); err != nil {
			return nil, err
		}
		d.TopLinks = append(d.TopLinks, t)
	}

	// Daily trend (last 7 days within range for chart)
	trendStart := startTime
	if trendStart == "" {
		trendStart = time.Now().AddDate(0, 0, -7).Format("20060102")
	}
	trendEnd := endTime
	if trendEnd == "" {
		trendEnd = time.Now().Format("20060102")
	}
	trendArgs := []any{accountNo, trendStart, trendEnd}
	trendFilter := ""
	if code != "" {
		trendFilter = " AND code = $4"
		trendArgs = append(trendArgs, code)
	}
	trendRows, err := s.conn.Query(ctx,
		`SELECT toString(toYYYYMMDD(start_time)) AS dt, toInt64(sum(pv)) AS pv_count, toInt64(sum(uv)) AS uv_count
		 FROM visit_stats FINAL WHERE account_no = $1
		 AND toYYYYMMDD(start_time) BETWEEN $2 AND $3`+trendFilter+`
		 GROUP BY dt ORDER BY dt ASC`,
		trendArgs...)
	if err != nil {
		// Non-fatal: trend is bonus data
		return d, nil
	}
	defer trendRows.Close()
	for trendRows.Next() {
		var t vo.DashboardTrendVO
		if err := trendRows.Scan(&t.Date, &t.PVCount, &t.UVCount); err != nil {
			return nil, err
		}
		d.DailyTrend = append(d.DailyTrend, t)
	}

	// Cache the result in Redis
	if s.rdb != nil {
		if data, err := json.Marshal(d); err == nil {
			s.rdb.Set(ctx, cacheKey, string(data), dashboardCacheTTL)
		}
	}

	return d, nil
}

// GetAnalysis returns aggregated analysis for a single short link.
func (s *VisitStatsService) GetAnalysis(ctx context.Context, accountNo int64, code, startTime, endTime string) (*vo.AnalysisVO, error) {

	if startTime == "" {
		startTime = time.Now().AddDate(0, 0, -30).Format("20060102")
	}
	if endTime == "" {
		endTime = time.Now().Format("20060102")
	}

	analysisErr := false
	// The analysis endpoint issues 7 serial ClickHouse queries. Cache the
	// assembled result briefly so repeat dashboard loads stay cheap.
	cacheKey := constant.RedisKey(fmt.Sprintf("data:analysis:%d:%s:%s:%s", accountNo, code, startTime, endTime))
	if s.rdb != nil {
		if cached, err := s.rdb.Get(ctx, cacheKey).Result(); err == nil && cached != "" {
			var cachedAnalysis vo.AnalysisVO
			if json.Unmarshal([]byte(cached), &cachedAnalysis) == nil {
				return &cachedAnalysis, nil
			}
		}
	}

	a := &vo.AnalysisVO{Code: code}

	// Total PV/UV/NewUV
	err := s.conn.QueryRow(ctx,
		`SELECT toInt64(sum(pv)), toInt64(sum(uv)), toInt64(sum(if(is_new=1, uv, 0)))
		 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4`,
		accountNo, code, startTime, endTime).Scan(&a.TotalPV, &a.TotalUV, &a.NewUV)
	if err != nil {
		return nil, fmt.Errorf("analysis total: %w", err)
	}

	// Top referrers
	refRows, err := s.conn.Query(ctx,
		`SELECT referer, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 GROUP BY referer ORDER BY pv_count DESC LIMIT 10`,
		accountNo, code, startTime, endTime)
	if err != nil {
		return nil, fmt.Errorf("analysis referer query: %w", err)
	}
	{
		defer refRows.Close()
		for refRows.Next() {
			var r vo.RefererItemVO
			if err := refRows.Scan(&r.Referer, &r.PVCount); err != nil {
				return nil, err
			}
			a.TopReferers = append(a.TopReferers, r)
		}
	}

	// Regions
	regRows, err := s.conn.Query(ctx,
		`SELECT province, city, toInt64(sum(pv)) AS pv_count, toInt64(sum(uv)) AS uv_count, toInt64(count(DISTINCT ip)) AS ip_count
		 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 GROUP BY province, city ORDER BY pv_count DESC`,
		accountNo, code, startTime, endTime)
	if err != nil {
		analysisErr = true
	} else {
		defer regRows.Close()
		for regRows.Next() {
			var r vo.RegionDayVO
			if err := regRows.Scan(&r.Province, &r.City, &r.PVCount, &r.UVCount, &r.IPCount); err != nil {
				return nil, err
			}
			a.Regions = append(a.Regions, r)
		}
	}

	// Device distribution
	devRows, err := s.conn.Query(ctx,
		`SELECT device_type, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 GROUP BY device_type ORDER BY pv_count DESC`,
		accountNo, code, startTime, endTime)
	if err != nil {
		analysisErr = true
	} else {
		defer devRows.Close()
		for devRows.Next() {
			var d vo.DeviceItemVO
			if err := devRows.Scan(&d.Name, &d.PVCount); err != nil {
				return nil, err
			}
			d.DeviceType = d.Name
			a.Devices = append(a.Devices, d)
		}
	}

	// OS
	osRows, err := s.conn.Query(ctx,
		`SELECT os, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 GROUP BY os ORDER BY pv_count DESC`,
		accountNo, code, startTime, endTime)
	if err != nil {
		analysisErr = true
	} else {
		defer osRows.Close()
		for osRows.Next() {
			var o vo.DeviceItemVO
			if err := osRows.Scan(&o.Name, &o.PVCount); err != nil {
				return nil, err
			}
			o.OS = o.Name
			a.OSList = append(a.OSList, o)
		}
	}

	// Browsers
	brRows, err := s.conn.Query(ctx,
		`SELECT browser_name, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 GROUP BY browser_name ORDER BY pv_count DESC`,
		accountNo, code, startTime, endTime)
	if err != nil {
		analysisErr = true
	} else {
		defer brRows.Close()
		for brRows.Next() {
			var b vo.DeviceItemVO
			if err := brRows.Scan(&b.Name, &b.PVCount); err != nil {
				return nil, err
			}
			b.Browser = b.Name
			a.Browsers = append(a.Browsers, b)
		}
	}

	// Daily trend
	trendRows, err := s.conn.Query(ctx,
		`SELECT toString(toYYYYMMDD(start_time)) AS dt,
		 toInt64(sum(if(is_new=1, uv, 0))) AS new_uv, toInt64(sum(uv)) AS uv_count,
		 toInt64(sum(pv)) AS pv_count, toInt64(count(DISTINCT ip)) AS ip_count
		 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 GROUP BY dt ORDER BY dt ASC`,
		accountNo, code, startTime, endTime)
	if err != nil {
		analysisErr = true
	} else {
		defer trendRows.Close()
		for trendRows.Next() {
			var t vo.VisitTrendVO
			if err := trendRows.Scan(&t.DateTimeStr, &t.NewUVCount, &t.UVCount, &t.PVCount, &t.IPCount); err != nil {
				return nil, err
			}
			a.DailyTrend = append(a.DailyTrend, t)
		}
	}

	if analysisErr {
		return nil, fmt.Errorf("analysis query failed")
	}
	if s.rdb != nil {
		if data, err := json.Marshal(a); err == nil {
			s.rdb.Set(ctx, cacheKey, string(data), dashboardCacheTTL)
		}
	}

	return a, nil
}

// ExportCSV returns all visit records as CSV content for a code.
func safeCSVField(v string) string {
	if v != "" && strings.ContainsRune("=+-@", rune(v[0])) {
		return "'" + v
	}
	return v
}

func validYYYYMMDD(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (s *VisitStatsService) ExportCSV(ctx context.Context, accountNo int64, code, startTime, endTime string) ([]string, [][]string, error) {
	if !validYYYYMMDD(startTime) || !validYYYYMMDD(endTime) {
		endTime = time.Now().Format("20060102")
		startTime = time.Now().AddDate(0, 0, -29).Format("20060102")
	}

	header := []string{"code", "referer", "visit_time", "is_new", "ip", "province", "city",
		"browser", "os", "device", "pv", "uv"}

	rows, err := s.conn.Query(ctx,
		`SELECT code, referer, toString(start_time) AS visit_time, is_new, ip, province, city,
		 browser_name, os, device_type, pv, uv
		 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN $3 AND $4
		 ORDER BY start_time DESC LIMIT 10000`,
		accountNo, code, startTime, endTime)
	if err != nil {
		return nil, nil, fmt.Errorf("export query: %w", err)
	}
	defer rows.Close()

	var data [][]string
	for rows.Next() {
		var code, referer, visitTime, ip, province, city, browser, oss, device string
		var isNew, pv, uv uint64
		if err := rows.Scan(&code, &referer, &visitTime, &isNew, &ip, &province, &city,
			&browser, &oss, &device, &pv, &uv); err != nil {
			return nil, nil, err
		}
		row := []string{
			code, referer, visitTime, fmt.Sprintf("%d", isNew), ip, province, city,
			browser, oss, device, fmt.Sprintf("%d", pv), fmt.Sprintf("%d", uv),
		}
		for i := range row {
			row[i] = safeCSVField(row[i])
		}
		data = append(data, row)
	}

	return header, data, nil
}

// GetGeo returns map-ready geo data (province → pv count).
func (s *VisitStatsService) GetGeo(ctx context.Context, accountNo int64, code, startTime, endTime string) ([]vo.GeoVO, error) {

	if startTime == "" {
		startTime = time.Now().AddDate(0, 0, -30).Format("20060102")
	}
	if endTime == "" {
		endTime = time.Now().Format("20060102")
	}

	query := `SELECT province, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1
		 AND toYYYYMMDD(start_time) BETWEEN $2 AND $3`
	args := []any{accountNo, startTime, endTime}

	if code != "" {
		query += ` AND code = $4 GROUP BY province ORDER BY pv_count DESC`
		args = append(args, code)
	} else {
		query += ` GROUP BY province ORDER BY pv_count DESC`
	}

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("geo query: %w", err)
	}
	defer rows.Close()

	list := make([]vo.GeoVO, 0)
	for rows.Next() {
		var g vo.GeoVO
		if err := rows.Scan(&g.Name, &g.Value); err != nil {
			return nil, err
		}
		list = append(list, g)
	}
	return list, nil
}
