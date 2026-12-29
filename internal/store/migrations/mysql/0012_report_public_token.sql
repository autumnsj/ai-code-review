-- 0012: 日报/周报支持免登录公开链接（MySQL）。
-- MySQL 的 ALTER/ADD INDEX 无 IF NOT EXISTS，使用 information_schema + PREPARE 保证幂等。

SET @col_exists := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'reports' AND COLUMN_NAME = 'public_token'
);
SET @col_sql := IF(@col_exists = 0,
    'ALTER TABLE reports ADD COLUMN public_token VARCHAR(128) NOT NULL DEFAULT ''''',
    'SELECT 1');
PREPARE stmt FROM @col_sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @idx_exists := (
    SELECT COUNT(*) FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'reports' AND INDEX_NAME = 'idx_reports_public_token'
);
SET @idx_sql := IF(@idx_exists = 0,
    'ALTER TABLE reports ADD KEY idx_reports_public_token (public_token)',
    'SELECT 1');
PREPARE stmt FROM @idx_sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
