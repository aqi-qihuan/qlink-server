package service

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/aqi/qlink-server/internal/data/vo"
	"github.com/redis/go-redis/v9"
)

type VisitStatsService struct {
	conn driver.Conn
	rdb  *redis.Client
}

func NewVisitStatsService(conn driver.Conn, rdb *redis.Client) *VisitStatsService {
	return &VisitStatsService{conn: conn, rdb: rdb}
}

// PageRecord returns paginated visit records.
func (s *VisitStatsService) PageRecord(ctx context.Context, accountNo int64, code string, page, size int) (*vo.VisitRecordPageVO, error) {
	if page <= 0 || size <= 0 || page > 1000 || size > 100 || int64(page)*int64(size) > 1000 {
		return nil, fmt.Errorf("query limit exceeded")
	}

	var total uint64
	err := s.conn.QueryRow(ctx, "SELECT count(1) FROM visit_stats FINAL WHERE account_no = $1 AND code = $2", accountNo, code).Scan(&total)
	if err != nil {
		return nil, err
	}

	from := (page - 1) * size
	rows, err := s.conn.Query(ctx,
		`SELECT code, referer, ts, is_new, account_no, province, city, ip, browser_name, os, device_type, start_time
		 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
		 ORDER BY ts DESC LIMIT $3, $4`,
		accountNo, code, from, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]vo.VisitRecordVO, 0)
	for rows.Next() {
		var r vo.VisitRecordVO
		var startTime time.Time
		// ClickHouse stores ts/is_new/account_no as UInt64; clickhouse-go
		// refuses UInt64 -> *int64/*int. Scan into uint64, then convert.
		var ts, isNew, accountNo uint64
		if err := rows.Scan(&r.Code, &r.Referer, &ts, &isNew, &accountNo,
			&r.Province, &r.City, &r.IP, &r.BrowserName, &r.OS, &r.DeviceType, &startTime); err != nil {
			return nil, err
		}
		r.VisitTime = int64(ts)
		r.IsNew = int(isNew)
		r.AccountNo = int64(accountNo)
		r.StartTime = startTime.Format("2006-01-02 15:04:05")
		list = append(list, r)
	}

	totalPage := int(math.Ceil(float64(total) / float64(size)))
	return &vo.VisitRecordPageVO{
		Total:       int64(total),
		CurrentPage: page,
		TotalPage:   totalPage,
		Data:        list,
	}, nil
}

// RegionDay returns region distribution for a date range.
func (s *VisitStatsService) RegionDay(ctx context.Context, accountNo int64, code, startTime, endTime string) ([]vo.RegionDayVO, error) {
	rows, err := s.conn.Query(ctx,
		`SELECT province, city, toInt64(sum(pv)) AS pv_count, toInt64(sum(uv)) AS uv_count, toInt64(count(DISTINCT ip)) AS ip_count
		 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
		 AND toYYYYMMDD(start_time) BETWEEN toYYYYMMDD(parseDateTimeBestEffort($3)) AND toYYYYMMDD(parseDateTimeBestEffort($4))
		 GROUP BY province, city ORDER BY pv_count DESC`,
		accountNo, code, startTime, endTime)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]vo.RegionDayVO, 0)
	for rows.Next() {
		var r vo.RegionDayVO
		if err := rows.Scan(&r.Province, &r.City, &r.PVCount, &r.UVCount, &r.IPCount); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, nil
}

// Trend returns visit trend data with DAY/HOUR/MINUTE granularity.
func (s *VisitStatsService) Trend(ctx context.Context, accountNo int64, code, trendType, startTime, endTime string) ([]vo.VisitTrendVO, error) {
	var query string
	var args []any

	trendType = strings.ToUpper(trendType)
	switch trendType {
	case "DAY":
		query = `SELECT toString(toYYYYMMDD(start_time)) AS dt,
				 toInt64(sum(if(is_new = 1, uv, 0))) AS new_uv, toInt64(sum(uv)) AS uv_count,
				 toInt64(sum(pv)) AS pv_count, toInt64(count(DISTINCT ip)) AS ip_count
				 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
				 AND toYYYYMMDD(start_time) BETWEEN toYYYYMMDD(parseDateTimeBestEffort($3)) AND toYYYYMMDD(parseDateTimeBestEffort($4))
				 GROUP BY dt ORDER BY dt ASC`
		args = []any{accountNo, code, startTime, endTime}
	case "HOUR":
		query = `SELECT toString(toHour(start_time)) AS dt,
				 toInt64(sum(if(is_new = 1, uv, 0))) AS new_uv, toInt64(sum(uv)) AS uv_count,
				 toInt64(sum(pv)) AS pv_count, toInt64(count(DISTINCT ip)) AS ip_count
				 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
				 AND toYYYYMMDD(start_time) = toYYYYMMDD(parseDateTimeBestEffort($3))
				 GROUP BY dt ORDER BY dt ASC`
		args = []any{accountNo, code, startTime}
	case "MINUTE":
		// Keep start_time bare on the left of the comparison: wrapping it in
		// toYYYYMMDDhhmmss() prevented ClickHouse from pruning day partitions.
		query = `SELECT toString(toStartOfMinute(start_time)) AS dt,
				 toInt64(sum(if(is_new = 1, uv, 0))) AS new_uv, toInt64(sum(uv)) AS uv_count,
				 toInt64(sum(pv)) AS pv_count, toInt64(count(DISTINCT ip)) AS ip_count
				 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
				 AND start_time >= parseDateTimeBestEffort(toString($3))
				 AND start_time < parseDateTimeBestEffort(toString($4))
				 GROUP BY dt ORDER BY dt ASC`
		args = []any{accountNo, code, startTime, endTime}
	case "WEEK":
		query = `SELECT concat(toString(toISOYear(start_time)), toString(toISOWeek(start_time))) AS dt,
				 toInt64(sum(if(is_new = 1, uv, 0))) AS new_uv, toInt64(sum(uv)) AS uv_count,
				 toInt64(sum(pv)) AS pv_count, toInt64(count(DISTINCT ip)) AS ip_count
				 FROM visit_stats FINAL WHERE account_no = $1 AND code = $2
				 AND toYYYYMMDD(start_time) BETWEEN toYYYYMMDD(parseDateTimeBestEffort($3)) AND toYYYYMMDD(parseDateTimeBestEffort($4))
				 GROUP BY dt ORDER BY dt ASC`
		args = []any{accountNo, code, startTime, endTime}
	default:
		return nil, fmt.Errorf("unsupported trend type: %s", trendType)
	}

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]vo.VisitTrendVO, 0)
	for rows.Next() {
		var r vo.VisitTrendVO
		if err := rows.Scan(&r.DateTimeStr, &r.NewUVCount, &r.UVCount, &r.PVCount, &r.IPCount); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, nil
}

// rangeClause narrows a stats query to an inclusive YYYYMMDD range. Empty
// bounds keep the legacy behaviour (all history) for backward compatibility.
func rangeClause(startTime, endTime string) string {
	if startTime == "" || endTime == "" {
		return ""
	}
	return ` AND toYYYYMMDD(start_time) BETWEEN toYYYYMMDD(parseDateTimeBestEffort($3)) AND toYYYYMMDD(parseDateTimeBestEffort($4))`
}

// Overview aggregates the dashboard charts in one server request. Queries run
// concurrently against ClickHouse; each result defaults to an empty value.
type OverviewVO struct {
	Dashboard *vo.DashboardVO    `json:"dashboard"`
	Trend     []vo.VisitTrendVO  `json:"trend"`
	Region    []vo.RegionDayVO   `json:"region"`
	Referer   []vo.RefererItemVO `json:"referer"`
	Device    any                `json:"device"`
}

func (s *VisitStatsService) Overview(ctx context.Context, accountNo int64, code, startTime, endTime string) (*OverviewVO, error) {
	out := &OverviewVO{
		Trend:   make([]vo.VisitTrendVO, 0),
		Region:  make([]vo.RegionDayVO, 0),
		Referer: make([]vo.RefererItemVO, 0),
	}
	errs := make([]error, 5)
	var wg sync.WaitGroup
	wg.Add(5)
	go func() {
		defer wg.Done()
		out.Dashboard, errs[0] = s.GetDashboard(ctx, accountNo, code, startTime, endTime)
	}()
	go func() { defer wg.Done(); out.Trend, errs[1] = s.Trend(ctx, accountNo, code, "day", startTime, endTime) }()
	go func() { defer wg.Done(); out.Region, errs[2] = s.RegionDay(ctx, accountNo, code, startTime, endTime) }()
	go func() {
		defer wg.Done()
		out.Referer, errs[3] = s.FrequentReferer(ctx, accountNo, code, startTime, endTime)
	}()
	go func() {
		defer wg.Done()
		out.Device, errs[4] = s.DeviceInfo(ctx, accountNo, code, "", startTime, endTime)
	}()
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FrequentIP returns top IPs by visit count.
func (s *VisitStatsService) FrequentIP(ctx context.Context, accountNo int64, code string) ([]vo.FrequentItemVO, error) {
	return s.frequentQuery(ctx, accountNo, code, "ip", "", "")
}

// FrequentReferer returns top referrers by visit count.
func (s *VisitStatsService) FrequentReferer(ctx context.Context, accountNo int64, code, startTime, endTime string) ([]vo.RefererItemVO, error) {
	query := `SELECT referer, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
			 WHERE account_no = $1 AND code = $2` + rangeClause(startTime, endTime) + `
			 GROUP BY referer ORDER BY pv_count DESC LIMIT 10`
	args := []any{accountNo, code}
	if startTime != "" && endTime != "" {
		args = append(args, startTime, endTime)
	}
	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]vo.RefererItemVO, 0)
	for rows.Next() {
		var r vo.RefererItemVO
		if err := rows.Scan(&r.Referer, &r.PVCount); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, nil
}

func (s *VisitStatsService) frequentQuery(ctx context.Context, accountNo int64, code, field, startTime, endTime string) ([]vo.FrequentItemVO, error) {
	query := fmt.Sprintf(
		`SELECT %s, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1 AND code = $2`+rangeClause(startTime, endTime)+`
		 GROUP BY %s ORDER BY pv_count DESC LIMIT 10`, field, field)
	args := []any{accountNo, code}
	if startTime != "" && endTime != "" {
		args = append(args, startTime, endTime)
	}
	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]vo.FrequentItemVO, 0)
	for rows.Next() {
		var r vo.FrequentItemVO
		if err := rows.Scan(&r.Name, &r.PVCount); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, nil
}

// DeviceInfo returns device distribution. When field is empty, returns combined
// {device:[], os:[]} response; otherwise returns a flat array for the given field.
func (s *VisitStatsService) DeviceInfo(ctx context.Context, accountNo int64, code, field, startTime, endTime string) (any, error) {

	if field == "" {
		// Combined response: frontend expects {device: [{pvCount, deviceType}], os: [{pvCount, os}]}
		deviceList, err := s.queryDeviceField(ctx, accountNo, code, "device_type", startTime, endTime)
		if err != nil {
			return nil, err
		}
		osList, err := s.queryDeviceField(ctx, accountNo, code, "os", startTime, endTime)
		if err != nil {
			return nil, err
		}

		devices := make([]vo.DeviceItemVO, len(deviceList))
		for i, item := range deviceList {
			devices[i] = vo.DeviceItemVO{Name: item.Name, PVCount: item.PVCount, DeviceType: item.Name}
		}
		osItems := make([]vo.DeviceItemVO, len(osList))
		for i, item := range osList {
			osItems[i] = vo.DeviceItemVO{Name: item.Name, PVCount: item.PVCount, OS: item.Name}
		}

		return &vo.DeviceInfoResponseVO{Device: devices, OS: osItems}, nil
	}

	// Single field query (legacy support)
	var groupCol string
	switch field {
	case "os":
		groupCol = "os"
	case "browser", "browser_name":
		groupCol = "browser_name"
	case "device", "device_type":
		groupCol = "device_type"
	default:
		return nil, fmt.Errorf("unsupported device field: %s", field)
	}

	return s.queryDeviceField(ctx, accountNo, code, groupCol, startTime, endTime)
}

func (s *VisitStatsService) queryDeviceField(ctx context.Context, accountNo int64, code, column, startTime, endTime string) ([]vo.DeviceInfoVO, error) {
	query := fmt.Sprintf(
		`SELECT %s, toInt64(sum(pv)) AS pv_count FROM visit_stats FINAL
		 WHERE account_no = $1 AND code = $2`+rangeClause(startTime, endTime)+`
		 GROUP BY %s ORDER BY pv_count DESC`, column, column)
	args := []any{accountNo, code}
	if startTime != "" && endTime != "" {
		args = append(args, startTime, endTime)
	}
	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]vo.DeviceInfoVO, 0)
	for rows.Next() {
		var r vo.DeviceInfoVO
		if err := rows.Scan(&r.Name, &r.PVCount); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, nil
}
