-- 0011: 作者按周归并去重后的实际功能表（MySQL）

CREATE TABLE IF NOT EXISTS author_features (
    id          BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    author      VARCHAR(255) NOT NULL,
    period      VARCHAR(16) NOT NULL,
    title       TEXT NOT NULL,
    detail      TEXT NOT NULL,
    repo_ids    VARCHAR(512) NOT NULL DEFAULT '',
    repo_names  VARCHAR(1024) NOT NULL DEFAULT '',
    review_ids  VARCHAR(1024) NOT NULL DEFAULT '',
    first_at    DATETIME NOT NULL,
    last_at     DATETIME NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    INDEX idx_author_features_author_period (author, period),
    INDEX idx_author_features_author_last_at (author, last_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS author_feature_syncs (
    author      VARCHAR(255) NOT NULL,
    period      VARCHAR(16) NOT NULL,
    source_sig  VARCHAR(128) NOT NULL,
    synced_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (author, period)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
