package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// AuthorFeature 表示按作者、按 ISO 周由 AI 跨提交/跨仓库归并去重后的实际业务功能。
type AuthorFeature struct {
	ID        int64     `json:"id"`
	Author    string    `json:"author"`
	Period    string    `json:"period"` // ISO 周一日期 YYYY-MM-DD
	Title     string    `json:"title"`
	Detail    string    `json:"detail"`
	RepoIDs   string    `json:"-"` // 逗号包裹如 ,1,3,5,
	RepoNames string    `json:"repo_names"`
	ReviewIDs string    `json:"review_ids"` // 逗号分隔如 1849,1850
	FirstAt   time.Time `json:"first_at"`
	LastAt    time.Time `json:"last_at"`
}

// FeatureSourceReview 是用于按周归并去重的源审查记录（一条 author_report 对应一行）。
type FeatureSourceReview struct {
	ReviewID   int64
	Author     string
	RepoID     int64
	RepoName   string
	TargetRef  string
	CommitSHA  string
	FinishedAt time.Time
	Additions  int
	Deletions  int
	Summary    string
	Stats      string
}

// ListFeatureSourceReviews 查询所有 succeeded 的作者审查记录，供按 (author, week) 归并。
func (s *Store) ListFeatureSourceReviews(ctx context.Context) ([]FeatureSourceReview, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			rar.review_id,
			LOWER(rar.author),
			rv.repo_id,
			rp.name,
			rv.target_ref,
			rv.commit_sha,
			rv.finished_at,
			rar.additions,
			rar.deletions,
			rar.summary,
			rv.stats
		FROM review_author_reports rar
		JOIN reviews rv ON rv.id = rar.review_id
		JOIN repos rp ON rp.id = rv.repo_id
		WHERE rv.status = 'succeeded' AND rar.author <> '' AND rv.finished_at IS NOT NULL
		ORDER BY rv.finished_at ASC, rv.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FeatureSourceReview
	for rows.Next() {
		var r FeatureSourceReview
		var finished flexibleTime
		if err := rows.Scan(
			&r.ReviewID, &r.Author, &r.RepoID, &r.RepoName,
			&r.TargetRef, &r.CommitSHA, &finished,
			&r.Additions, &r.Deletions, &r.Summary, &r.Stats,
		); err != nil {
			return nil, fmt.Errorf("scan feature source review: %w", err)
		}
		r.FinishedAt = finished.t
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListFeatureSyncSigs 读取已同步的 (author, period) -> source_sig 映射。
func (s *Store) ListFeatureSyncSigs(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT LOWER(author), period, source_sig FROM author_feature_syncs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var author, period, sig string
		if err := rows.Scan(&author, &period, &sig); err != nil {
			return nil, err
		}
		out[author+"|"+period] = sig
	}
	return out, rows.Err()
}

// ReplaceAuthorPeriodFeatures 在单个事务内替换某作者某周的归并功能并更新同步签名。
func (s *Store) ReplaceAuthorPeriodFeatures(ctx context.Context, author, period, sourceSig string, items []AuthorFeature) error {
	author = strings.ToLower(strings.TrimSpace(author))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM author_features WHERE author = ? AND period = ?`), author, period); err != nil {
		return err
	}
	ins := s.rebind(`
		INSERT INTO author_features (author, period, title, detail, repo_ids, repo_names, review_ids, first_at, last_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	for _, it := range items {
		if _, err := tx.ExecContext(ctx, ins,
			author, period, it.Title, it.Detail, it.RepoIDs, it.RepoNames, it.ReviewIDs, it.FirstAt, it.LastAt,
		); err != nil {
			return err
		}
	}

	now := time.Now().UTC()
	switch s.drv {
	case DriverPostgres:
		_, err = tx.ExecContext(ctx, `
			INSERT INTO author_feature_syncs (author, period, source_sig, synced_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (author, period) DO UPDATE SET
				source_sig = EXCLUDED.source_sig,
				synced_at = EXCLUDED.synced_at`,
			author, period, sourceSig, now)
	case DriverMySQL:
		_, err = tx.ExecContext(ctx, `
			INSERT INTO author_feature_syncs (author, period, source_sig, synced_at)
			VALUES (?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE
				source_sig = VALUES(source_sig),
				synced_at = VALUES(synced_at)`,
			author, period, sourceSig, now)
	default:
		_, err = tx.ExecContext(ctx, `
			INSERT INTO author_feature_syncs (author, period, source_sig, synced_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (author, period) DO UPDATE SET
				source_sig = excluded.source_sig,
				synced_at = excluded.synced_at`,
			author, period, sourceSig, now)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ListAuthorFeatures 查询某作者归并去重后的实际功能列表，按完成时间倒序。
func (s *Store) ListAuthorFeatures(ctx context.Context, author string, days int, repoID int64, limit int) ([]AuthorFeature, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var b strings.Builder
	b.WriteString(`
		SELECT id, author, period, title, detail, repo_ids, repo_names, review_ids, first_at, last_at
		FROM author_features
		WHERE LOWER(author) = LOWER(?)`)
	args := []any{strings.TrimSpace(author)}
	if days > 0 {
		b.WriteString(" AND last_at >= ?")
		args = append(args, time.Now().Add(-time.Duration(days)*24*time.Hour))
	}
	if repoID > 0 {
		b.WriteString(" AND repo_ids LIKE ?")
		args = append(args, fmt.Sprintf("%%,%d,%%", repoID))
	}
	b.WriteString(" ORDER BY last_at DESC, id DESC LIMIT ?")
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, s.rebind(b.String()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AuthorFeature, 0)
	for rows.Next() {
		var f AuthorFeature
		var first, last flexibleTime
		if err := rows.Scan(
			&f.ID, &f.Author, &f.Period, &f.Title, &f.Detail,
			&f.RepoIDs, &f.RepoNames, &f.ReviewIDs, &first, &last,
		); err != nil {
			return nil, fmt.Errorf("scan author feature: %w", err)
		}
		f.FirstAt = first.t
		f.LastAt = last.t
		out = append(out, f)
	}
	return out, rows.Err()
}
