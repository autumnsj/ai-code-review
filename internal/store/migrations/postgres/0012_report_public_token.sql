-- 0012: 日报/周报支持免登录公开链接。
ALTER TABLE reports ADD COLUMN IF NOT EXISTS public_token TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_reports_public_token ON reports(public_token);
