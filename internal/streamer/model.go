package streamer

// RawEvent represents the raw JSON event from ods_link_visit_topic.
// The link service publishes visit events with this structure.
type RawEvent struct {
	IP    string         `json:"ip"`
	Event string         `json:"event"`
	BizID string         `json:"bizId"`
	TS    int64          `json:"ts"`
	Data  map[string]any `json:"data"`
}

// ShortLinkWide is the enriched wide table record produced by DWM-Wide.
type ShortLinkWide struct {
	Code               string `json:"code"`
	AccountNo          int64  `json:"accountNo"`
	VisitTime          int64  `json:"visitTime"`
	Referer            string `json:"referer"`
	IsNew              int    `json:"isNew"`
	BrowserName        string `json:"browserName"`
	OS                 string `json:"os"`
	OSVersion          string `json:"osVersion"`
	DeviceType         string `json:"deviceType"`
	DeviceManufacturer string `json:"deviceManufacturer"`
	UDID               string `json:"udid"`
	Country            string `json:"country"`
	Province           string `json:"province"`
	City               string `json:"city"`
	ISP                string `json:"isp"`
	IP                 string `json:"ip"`
}

// VisitStats is the aggregated record written to ClickHouse.
type VisitStats struct {
	Code        string
	Referer     string
	IsNew       int
	AccountNo   int64
	Province    string
	City        string
	IP          string
	BrowserName string
	OS          string
	DeviceType  string
	PV          int64
	UV          int64
	StartTime   string
	EndTime     string
	VisitTime   int64 // ClickHouse ts column: deterministic WindowBucket
}

// StatsKey is the 9-dimensional composite key for DWS aggregation, plus the
// 10s event-time bucket. The bucket is part of the key so a redelivered batch
// maps to the same ClickHouse ORDER BY key and ReplacingMergeTree can dedupe.
type StatsKey struct {
	Code         string
	Referer      string
	IsNew        int
	Province     string
	City         string
	IP           string
	BrowserName  string
	OS           string
	DeviceType   string
	WindowBucket int64 // visitTime truncated to windowDuration (ms)
}

// Column names must match the ClickHouse table exactly (snake_case, ts not visitTime).
const insertSQL = `INSERT INTO visit_stats (
	code, referer, is_new, account_no,
	province, city, ip, browser_name, os, device_type,
	pv, uv, start_time, end_time, ts
) VALUES`
