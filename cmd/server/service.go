package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/ai-code-review/aicr/internal/autosync"
	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/featuresync"
	"github.com/ai-code-review/aicr/internal/platform"
	"github.com/ai-code-review/aicr/internal/queue"
	"github.com/ai-code-review/aicr/internal/report"
	"github.com/ai-code-review/aicr/internal/server"
	"github.com/ai-code-review/aicr/internal/store"
	"go.uber.org/zap"
)

// adminService 装配手动触发、任务管理与 dashboard，供 HTTP 层调用。
type adminService struct {
	store       *store.Store
	enq         *reviewEnqueuer
	reportSvc   *report.Service
	sched       *queue.Scheduler
	autosync    *autosync.Service
	featuresync *featuresync.Service
	log         *zap.Logger
}

func newAdminService(st *store.Store, enq *reviewEnqueuer, reportSvc *report.Service, sched *queue.Scheduler, autoSync *autosync.Service, featureSync *featuresync.Service, log *zap.Logger) *adminService {
	return &adminService{store: st, enq: enq, reportSvc: reportSvc, sched: sched, autosync: autoSync, featuresync: featureSync, log: log}
}

func (s *adminService) SyncCredential(ctx context.Context, credID int64, forceWebhook bool) (*autosync.SyncResult, error) {
	return s.autosync.SyncCredential(ctx, credID, forceWebhook)
}

func (s *adminService) SyncAllCredentials(ctx context.Context, forceWebhook bool) ([]*autosync.SyncResult, error) {
	return s.autosync.SyncAll(ctx, forceWebhook)
}

func (s *adminService) EnsureRepoWebhook(ctx context.Context, repo *domain.Repo) autosync.WebhookRegisterResult {
	return s.autosync.EnsureRepoWebhook(ctx, repo)
}

// GetReportSchedules 返回定时报告调度配置（缺省时为归一化默认，日报/周报均关闭）。
func (s *adminService) GetReportSchedules(ctx context.Context) (domain.ReportScheduleConfig, error) {
	return s.reportSvc.Config(ctx), nil
}

// SaveReportSchedules 保存调度配置。
func (s *adminService) SaveReportSchedules(ctx context.Context, cfg domain.ReportScheduleConfig) error {
	return s.reportSvc.SaveConfig(ctx, cfg)
}

// PreviewReport 生成当前周期的日报/周报内容但不发送。
func (s *adminService) PreviewReport(ctx context.Context, kind string) (string, string, error) {
	title, markdown, _, _, err := s.reportSvc.Build(ctx, kind, time.Now())
	return title, markdown, err
}

// RunReportNow 立即入队一条手动报告任务（幂等键带时间戳，允许重复发送）。
func (s *adminService) RunReportNow(ctx context.Context, kind string) error {
	payload, key := report.PayloadFor(kind, time.Now(), true)
	_, err := s.sched.Enqueue(ctx, "report", payload, key)
	return err
}

func newPublicToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// StartReview 手动创建一条审查记录并入队。支持三种模式：
// commit（指定 commit_sha）、branch（解析 ref 分支的 HEAD）、repo（评审默认分支当前状态）。
func (s *adminService) StartReview(ctx context.Context, repoID int64, in server.StartReviewInput) (int64, string, bool, error) {
	repo, err := s.store.GetRepoByID(ctx, repoID)
	if err != nil {
		return 0, "", false, err
	}

	commitSHA := strings.TrimSpace(in.CommitSHA)
	ref := in.TargetRef
	sourceRef := in.SourceRef

	switch strings.ToLower(in.Mode) {
	case "branch":
		sha, err := s.resolveRef(ctx, repo, in.Ref)
		if err != nil {
			return 0, "", false, err
		}
		commitSHA = sha
		if ref == "" {
			ref = in.Ref
		}
		if sourceRef == "" {
			sourceRef = in.Ref
		}
	case "repo":
		sha, err := s.resolveRef(ctx, repo, repo.DefaultBranch)
		if err != nil {
			return 0, "", false, err
		}
		commitSHA = sha
		if ref == "" {
			ref = repo.DefaultBranch
		}
	}
	if ref == "" {
		ref = repo.DefaultBranch
	}

	rv, err := s.store.CreateReview(ctx, store.CreateReviewInput{
		RepoID:      repoID,
		PublicToken: newPublicToken(),
		CommitSHA:   commitSHA,
		BaseSHA:     in.BaseSHA,
		TargetRef:   ref,
		SourceRef:   sourceRef,
		Author:      "admin", // 占位：审查完成后会被被审 commit 的 git 作者覆盖。
		EventType:   "manual",
	})
	if err != nil {
		if !errors.Is(err, store.ErrDuplicate) {
			return 0, "", false, err
		}
		if !in.Force {
			return 0, "", true, nil
		}
		// 重新审查：复用已有 review 行，清空旧结果，重新入队。
		existing, gerr := s.store.GetReviewByCommit(ctx, repoID, commitSHA, ref)
		if gerr != nil {
			return 0, "", false, gerr
		}
		if err := s.store.ResetReviewForRecheck(ctx, existing.ID); err != nil {
			return 0, "", false, err
		}
		rv = existing
	}
	payload := domain.ReviewPayload{
		ReviewID:  rv.ID,
		RepoID:    repoID,
		CommitSHA: commitSHA,
		BaseSHA:   in.BaseSHA,
		TargetRef: ref,
		SourceRef: sourceRef,
		Author:    "admin",
		EventType: "manual",
	}
	key := "review:" + strconv.FormatInt(repoID, 10) + ":" + commitSHA + ":" + ref
	if in.Force {
		// 强制重跑用带时间戳的幂等键，绕开历史已完成 job 占用的同名键。
		key = key + ":rerun:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	if err := s.enq.EnqueueReview(ctx, payload, key); err != nil {
		return rv.ID, rv.PublicToken, false, err
	}
	return rv.ID, rv.PublicToken, false, nil
}

// resolveRef 用仓库绑定的 HTTPS Token 凭据把分支/ref 解析为 commit SHA。
func (s *adminService) resolveRef(ctx context.Context, repo *domain.Repo, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("分支名不能为空")
	}
	if repo.CredentialID == 0 {
		return "", errors.New("该模式需要仓库绑定 HTTPS Token 凭据以解析分支")
	}
	cred, err := s.store.GetCredential(ctx, repo.CredentialID)
	if err != nil {
		return "", err
	}
	if cred.Type != domain.CredentialHTTPSToken {
		return "", errors.New("绑定的凭据不是 HTTPS Token 类型，无法解析分支")
	}
	prov := cred.Provider
	if prov == "" {
		prov = string(repo.Provider)
	}
	client, err := platform.New(prov, cred.APIBaseURL, cred.Secret)
	if err != nil {
		return "", err
	}
	sha, err := client.ResolveCommit(ctx, repo.Name, ref)
	if err != nil {
		return "", errors.New("解析 commit 失败（请检查凭据权限/分支名）: " + err.Error())
	}
	return sha, nil
}

// ListJobs 透传 store。
func (s *adminService) ListJobs(ctx context.Context, status string, limit, offset int) ([]*domain.Job, int, error) {
	return s.store.ListJobs(ctx, status, limit, offset)
}

// RetryJob 透传 store。
func (s *adminService) RetryJob(ctx context.Context, jobID int64) error {
	return s.store.RetryJob(ctx, jobID)
}

// Dashboard 透传 store 并组装为 server.DashboardSummary。
func (s *adminService) Dashboard(ctx context.Context) (*server.DashboardSummary, error) {
	d, err := s.store.Dashboard(ctx)
	if err != nil {
		return nil, err
	}
	recent, _, err := s.store.ListReviews(ctx, 0, 8, 0)
	if err != nil {
		return nil, err
	}
	type item struct {
		ID         int64   `json:"id"`
		RepoName   string  `json:"repo_name"`
		Status     string  `json:"status"`
		ScoreTotal int     `json:"score_total"`
		CommitSHA  string  `json:"commit_sha"`
		TargetRef  string  `json:"target_ref"`
		FinishedAt *string `json:"finished_at"`
	}
	items := make([]item, 0, len(recent))
	for _, r := range recent {
		var fin *string
		if r.FinishedAt != nil {
			s := r.FinishedAt.Format("2006-01-02 15:04")
			fin = &s
		}
		items = append(items, item{
			ID: r.ID, RepoName: r.RepoName, Status: r.Status, ScoreTotal: r.ScoreTotal,
			CommitSHA: shortSHA(r.CommitSHA), TargetRef: r.TargetRef, FinishedAt: fin,
		})
	}
	return &server.DashboardSummary{
		RepoCount:     d.RepoCount,
		ReviewCount:   d.ReviewCount,
		Succeeded:     d.Succeeded,
		Failed:        d.Failed,
		Running:       d.Pending,
		AvgScore:      roundFloat(d.AvgScore, 1),
		RecentReviews: items,
	}, nil
}

// ListAuthors 返回作者维度统计排行。
func (s *adminService) ListAuthors(ctx context.Context, days int, repoID int64, sortBy string, limit, offset int) ([]server.AuthorSummary, error) {
	rows, err := s.store.ListAuthorStats(ctx, store.AuthorFilter{
		Days: days, RepoID: repoID, Sort: sortBy, Limit: limit, Offset: offset,
	})
	if err != nil {
		return nil, err
	}
	out := make([]server.AuthorSummary, 0, len(rows))
	for _, a := range rows {
		out = append(out, toAuthorSummary(a))
	}
	return out, nil
}

// leaderboardMetrics 是排行榜页面展示的指标及其排序 key。
// 代码量类取「最多」、评分类取「最高」，均为降序，语义自洽。
var leaderboardMetrics = []string{
	"churn", "additions", "deletions", "feature_count", "review_count", "findings_total",
	"avg_total", "avg_arch", "avg_quality", "avg_security", "avg_maint",
}

// Leaderboard 一次性返回各指标的 Top N 作者。
func (s *adminService) Leaderboard(ctx context.Context, days int, repoID int64, limit int) (map[string][]server.AuthorSummary, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	out := make(map[string][]server.AuthorSummary, len(leaderboardMetrics))
	for _, m := range leaderboardMetrics {
		rows, err := s.store.ListAuthorStats(ctx, store.AuthorFilter{
			Days: days, RepoID: repoID, Sort: m, Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		items := make([]server.AuthorSummary, 0, len(rows))
		for _, a := range rows {
			items = append(items, toAuthorSummary(a))
		}
		out[m] = items
	}
	return out, nil
}

// GetAuthor 返回单个作者的统计明细及最近审查。
func (s *adminService) GetAuthor(ctx context.Context, author string, days int, repoID int64) (*server.AuthorDetail, error) {
	a, err := s.store.GetAuthorStats(ctx, store.AuthorFilter{
		Days: days, RepoID: repoID, AuthorExact: author,
	})
	if err != nil {
		return nil, err
	}
	recent, err := s.store.ListReviewsByAuthor(ctx, author, days, 10)
	if err != nil {
		return nil, err
	}
	// recentItem 是作者的「最近完成功能」台账条目：功能标题（PR/commit）+ 仓库 + 评分 + 行数变动 + 时间。
	type recentItem struct {
		ID         int64   `json:"id"`
		Title      string  `json:"title"`
		RepoName   string  `json:"repo_name"`
		ScoreTotal int     `json:"score_total"`
		Additions  int     `json:"additions"`
		Deletions  int     `json:"deletions"`
		FinishedAt *string `json:"finished_at"`
	}
	items := make([]any, 0, len(recent))
	for _, r := range recent {
		var fin *string
		if r.FinishedAt != nil {
			s := r.FinishedAt.Format("2006-01-02 15:04")
			fin = &s
		}
		items = append(items, recentItem{
			ID: r.ID, Title: r.FeatureTitle(), RepoName: r.RepoName, ScoreTotal: r.ScoreTotal,
			Additions: r.Additions, Deletions: r.Deletions, FinishedAt: fin,
		})
	}
	features, err := s.store.ListAuthorFeatures(ctx, author, days, repoID, 50)
	if err != nil {
		return nil, err
	}
	summary := toAuthorSummary(a)
	return &server.AuthorDetail{Summary: summary, Features: features, Recent: items}, nil
}

// TriggerFeatureSync 异步触发一次 AI 功能归并去重。
func (s *adminService) TriggerFeatureSync(force bool) bool {
	if s.featuresync == nil {
		return false
	}
	go func() {
		res, err := s.featuresync.SyncPending(context.Background(), force)
		if err != nil {
			s.log.Warn("manual featuresync failed", zap.Error(err))
			return
		}
		s.log.Info("manual featuresync done",
			zap.Bool("already_running", res.AlreadyRunning),
			zap.Int("synced", res.SyncedBuckets),
			zap.Int("skipped", res.SkippedBuckets),
			zap.Int("failed", res.FailedBuckets),
			zap.Int("features_saved", res.FeaturesSaved))
	}()
	return true
}

func toAuthorSummary(a *store.AuthorStats) server.AuthorSummary {
	return server.AuthorSummary{
		Author:        a.Author,
		DisplayName:   a.DisplayName,
		Team:          a.Team,
		ReviewCount:   a.ReviewCount,
		FeatureCount:  a.FeatureCount,
		AvgTotal:      roundFloat(a.AvgTotal, 1),
		AvgArch:       roundFloat(a.AvgArch, 1),
		AvgQuality:    roundFloat(a.AvgQuality, 1),
		AvgSecurity:   roundFloat(a.AvgSecurity, 1),
		AvgMaint:      roundFloat(a.AvgMaint, 1),
		Additions:     a.Additions,
		Deletions:     a.Deletions,
		FilesChanged:  a.FilesChanged,
		Churn:         a.Churn,
		TokensUsed:    a.TokensUsed,
		FindingsTotal: a.FindingsTotal,
		Critical:      a.Critical,
		High:          a.High,
		Medium:        a.Medium,
		Low:           a.Low,
		Info:          a.Info,
		LastReviewed:  a.LastReviewed.Format("2006-01-02 15:04"),
	}
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func roundFloat(v float64, n int) float64 {
	p := 1.0
	for i := 0; i < n; i++ {
		p *= 10
	}
	return float64(int(v*p+0.5)) / p
}
