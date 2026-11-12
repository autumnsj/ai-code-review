-- 0010: 凭据自动发现与监控仓库配置

ALTER TABLE credentials ADD COLUMN auto_sync INTEGER NOT NULL DEFAULT 1;
ALTER TABLE credentials ADD COLUMN last_sync_at DATETIME;
ALTER TABLE credentials ADD COLUMN sync_status TEXT NOT NULL DEFAULT '';
