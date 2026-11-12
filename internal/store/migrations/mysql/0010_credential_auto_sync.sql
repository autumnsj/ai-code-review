-- 0010: 凭据自动发现与监控仓库配置 (MySQL)

SET @col_exists := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'credentials' AND COLUMN_NAME = 'auto_sync'
);
SET @col_sql := IF(@col_exists = 0,
    'ALTER TABLE credentials ADD COLUMN auto_sync TINYINT NOT NULL DEFAULT 1',
    'SELECT 1');
PREPARE stmt FROM @col_sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @col_exists := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'credentials' AND COLUMN_NAME = 'last_sync_at'
);
SET @col_sql := IF(@col_exists = 0,
    'ALTER TABLE credentials ADD COLUMN last_sync_at DATETIME NULL',
    'SELECT 1');
PREPARE stmt FROM @col_sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @col_exists := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'credentials' AND COLUMN_NAME = 'sync_status'
);
SET @col_sql := IF(@col_exists = 0,
    'ALTER TABLE credentials ADD COLUMN sync_status VARCHAR(1024) NOT NULL DEFAULT ''''',
    'SELECT 1');
PREPARE stmt FROM @col_sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
