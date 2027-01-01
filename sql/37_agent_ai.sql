-- AGI toolization: semantic metadata + Webhook/Stream subscriptions
-- Idempotent-create tables in existing aqicloud_link_0 database (no ALTER on hot sharded tables).

CREATE TABLE IF NOT EXISTS aqicloud_link_0.short_link_semantic (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  account_no BIGINT NOT NULL,
  code VARCHAR(16) NOT NULL,
  title VARCHAR(255) NOT NULL DEFAULT '',
  tags_json TEXT,
  campaign VARCHAR(128) NOT NULL DEFAULT '',
  audience VARCHAR(128) NOT NULL DEFAULT '',
  target_signature CHAR(64) NOT NULL DEFAULT '',
  intent_text TEXT,
  status VARCHAR(16) NOT NULL DEFAULT 'ACTIVE',
  gmt_create DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  gmt_modified DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  UNIQUE KEY uk_account_code (account_no, code),
  KEY idx_account_campaign (account_no, campaign),
  KEY idx_account_signature (account_no, target_signature)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS aqicloud_link_0.agent_event_subscription (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  account_no BIGINT NOT NULL,
  endpoint VARCHAR(512) NOT NULL,
  secret VARCHAR(128) NOT NULL,
  event_types VARCHAR(256) NOT NULL DEFAULT 'visit',
  filters_json TEXT,
  status VARCHAR(16) NOT NULL DEFAULT 'ACTIVE',
  last_cursor BIGINT UNSIGNED NOT NULL DEFAULT 0,
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  KEY idx_account_status (account_no, status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS aqicloud_link_0.agent_event_delivery_log (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  subscription_id BIGINT UNSIGNED NOT NULL,
  account_no BIGINT NOT NULL,
  event_id VARCHAR(64) NOT NULL,
  status VARCHAR(16) NOT NULL,
  http_status INT NOT NULL DEFAULT 0,
  error_msg VARCHAR(512) NOT NULL DEFAULT '',
  delivered_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_sub_time (subscription_id, delivered_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
