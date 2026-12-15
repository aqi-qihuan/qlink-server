-- ClickHouse visit_stats table
-- NOTE: ORDER BY was reordered to (account_no, code, start_time, ...) so
-- per-account/per-code queries prune data faster. This is a DDL record for
-- NEW deployments only — changing the sort key on an existing table requires
-- a rebuild + data backfill and is explicitly out of scope for this change.
-- This file is NOT executed by MySQL docker-entrypoint.
-- Apply manually against ClickHouse HTTP port (8123):
--   curl -X POST "http://<ch-host>:8123/?user=default&password=<pwd>" \
--        --data-binary @clickhouse_visit_stats.sql

CREATE TABLE IF NOT EXISTS visit_stats.visit_stats
(
    `code`         String,
    `referer`      String,
    `is_new`       UInt64,
    `account_no`   UInt64,
    `province`     String,
    `city`         String,
    `ip`           String,
    `browser_name` String,
    `os`           String,
    `device_type`  String,
    `pv`           UInt64,
    `uv`           UInt64,
    `start_time`   DateTime,
    `end_time`     DateTime,
    `ts`           UInt64
)
ENGINE = ReplacingMergeTree(ts)
PARTITION BY toYYYYMMDD(start_time)
ORDER BY (account_no, code, start_time, end_time, province, city, referer, is_new, ip, browser_name, os, device_type)
TTL start_time + INTERVAL 180 DAY
SETTINGS index_granularity = 8192;
