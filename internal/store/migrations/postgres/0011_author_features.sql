-- 0011: 作者按周归并去重后的实际功能表（PostgreSQL）

CREATE TABLE IF NOT EXISTS author_features (
    id          BIGSERIAL PRIMARY KEY,
    author      TEXT NOT NULL,
    period      TEXT NOT NULL,
    title       TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    repo_ids    TEXT NOT NULL DEFAULT '',
    repo_names  TEXT NOT NULL DEFAULT '',
    review_ids  TEXT NOT NULL DEFAULT '',
    first_at    TIMESTAMPTZ NOT NULL,
    last_at     TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_author_features_author_period ON author_features(author, period);
CREATE INDEX IF NOT EXISTS idx_author_features_author_last_at ON author_features(author, last_at);

CREATE TABLE IF NOT EXISTS author_feature_syncs (
    author      TEXT NOT NULL,
    period      TEXT NOT NULL,
    source_sig  TEXT NOT NULL,
    synced_at   TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (author, period)
);
