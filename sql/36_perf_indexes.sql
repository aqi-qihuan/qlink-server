-- Performance indexes for qlink sharded tables (issue #8).
-- Apply once per database shard; safe to skip if the index already exists
-- (check information_schema.statistics before running on an existing cluster).

USE `aqicloud_link_0`;
ALTER TABLE `short_link_0` ADD INDEX `idx_account_del_state` (`account_no`, `del`, `state`);
ALTER TABLE `short_link_a` ADD INDEX `idx_account_del_state` (`account_no`, `del`, `state`);
ALTER TABLE `group_code_mapping_0` ADD INDEX `idx_account_group_del_create` (`account_no`, `group_id`, `del`, `gmt_create`);
ALTER TABLE `group_code_mapping_1` ADD INDEX `idx_account_group_del_create` (`account_no`, `group_id`, `del`, `gmt_create`);

USE `aqicloud_link_1`;
ALTER TABLE `short_link_0` ADD INDEX `idx_account_del_state` (`account_no`, `del`, `state`);
ALTER TABLE `short_link_a` ADD INDEX `idx_account_del_state` (`account_no`, `del`, `state`);
ALTER TABLE `group_code_mapping_0` ADD INDEX `idx_account_group_del_create` (`account_no`, `group_id`, `del`, `gmt_create`);
ALTER TABLE `group_code_mapping_1` ADD INDEX `idx_account_group_del_create` (`account_no`, `group_id`, `del`, `gmt_create`);

USE `aqicloud_link_a`;
ALTER TABLE `short_link_0` ADD INDEX `idx_account_del_state` (`account_no`, `del`, `state`);
ALTER TABLE `short_link_a` ADD INDEX `idx_account_del_state` (`account_no`, `del`, `state`);
