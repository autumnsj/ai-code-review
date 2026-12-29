package report

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/notifier"
	"github.com/ai-code-review/aicr/internal/store"
)

func TestDefaultReportSendAt(t *testing.T) {
	if domain.DefaultReportSendAt != "08:00" {
		t.Fatalf("expected DefaultReportSendAt=08:00, got %q", domain.DefaultReportSendAt)
	}
	var cfg domain.ReportScheduleConfig
	n := cfg.Normalize()
	if n.Daily.SendAt != "08:00" || n.Weekly.SendAt != "08:00" {
		t.Fatalf("expected normalized send_at=08:00, got daily=%q weekly=%q", n.Daily.SendAt, n.Weekly.SendAt)
	}
}

func TestServiceBuild_MultiAuthorProjectsAndFiltering(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(store.DriverSQLite, ":memory:", nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := store.New(db, store.DriverSQLite)

	repoA, err := st.CreateRepo(ctx, store.CreateRepoInput{
		Provider:      domain.ProviderGitHub,
		CloneURL:      "https://example.com/a.git",
		Name:          "org/project-a",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("create repoA: %v", err)
	}
	repoB, err := st.CreateRepo(ctx, store.CreateRepoInput{
		Provider:      domain.ProviderGitHub,
		CloneURL:      "https://example.com/b.git",
		Name:          "org/project-b",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("create repoB: %v", err)
	}

	now := time.Now().In(Location())
	start, _ := Period(KindDaily, now)
	finishedAt := start.Add(10 * time.Hour)

	// 审查 1：project-a，多作者（alice + bob），含重复标题用于验证去重。
	rv1, err := st.CreateReview(ctx, store.CreateReviewInput{
		RepoID:      repoA.ID,
		PublicToken: "tok-r1",
		CommitSHA:   "1111111111111111111111111111111111111111",
		TargetRef:   "main",
		Author:      "alice@example.com",
		EventType:   "push",
	})
	if err != nil {
		t.Fatalf("create rv1: %v", err)
	}
	stats1 := `{"change_origin":"new_code","features":[{"title":"订单导出","detail":"支持 CSV 导出","author":"alice@example.com"},{"title":"权限校验","detail":"补充接口鉴权","author":"bob@example.com"}]}`
	if err := st.FinishReview(ctx, rv1.ID, store.FinishReviewParams{
		Status: "succeeded", Author: "alice@example.com", Summary: "订单导出与权限校验。",
		ScoreTotal: 85, ScoreArch: 86, ScoreQuality: 84, ScoreSecurity: 88, ScoreMaint: 82,
		ScoreDimensions: "{}", Stats: stats1, Additions: 150, Deletions: 25, FilesChanged: 5,
	}); err != nil {
		t.Fatalf("finish rv1: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE reviews SET finished_at = ? WHERE id = ?`, finishedAt, rv1.ID); err != nil {
		t.Fatalf("update rv1 finished_at: %v", err)
	}
	if err := st.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
		ReviewID: rv1.ID, Author: "alice@example.com", AuthorName: "Alice", PublicToken: "ar-1a",
		Summary: "订单导出", ScoreTotal: 84, ScoreArch: 86, ScoreQuality: 82, ScoreSecurity: 88, ScoreMaint: 80,
		ScoreDimensions: "{}", FindingsCount: 1, HighCount: 1,
		Additions: 100, Deletions: 15, FilesChanged: 3, FeatureCount: 1,
	}); err != nil {
		t.Fatalf("upsert ar1a: %v", err)
	}
	if err := st.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
		ReviewID: rv1.ID, Author: "bob@example.com", AuthorName: "Bob", PublicToken: "ar-1b",
		Summary: "权限校验", ScoreTotal: 90, ScoreArch: 90, ScoreQuality: 90, ScoreSecurity: 92, ScoreMaint: 88,
		ScoreDimensions: "{}", Additions: 50, Deletions: 10, FilesChanged: 2, FeatureCount: 1,
	}); err != nil {
		t.Fatalf("upsert ar1b: %v", err)
	}
	if err := st.InsertFindings(ctx, rv1.ID, []*domain.Finding{
		{
			Source: "llm", RuleID: "r1", Severity: "high", Category: "security",
			FilePath: "internal/order/export.go", LineStart: 42, LineEnd: 42,
			Title: "导出未限制最大行数", Message: "可能 OOM", Author: "alice@example.com",
		},
		{
			Source: "llm", RuleID: "r2", Severity: "critical", Category: "security",
			FilePath: "internal/legacy/old.go", LineStart: 7, LineEnd: 7,
			Title: "历史 SQL 拼接", Message: "风险", Author: "legacy@example.com",
		},
	}); err != nil {
		t.Fatalf("insert findings: %v", err)
	}

	// 审查 2：project-a，alice 再次推送同名功能（应去重）但累加代码量。
	rv2, err := st.CreateReview(ctx, store.CreateReviewInput{
		RepoID:      repoA.ID,
		PublicToken: "tok-r2",
		CommitSHA:   "2222222222222222222222222222222222222222",
		TargetRef:   "main",
		Author:      "alice@example.com",
		EventType:   "push",
	})
	if err != nil {
		t.Fatalf("create rv2: %v", err)
	}
	stats2 := `{"change_origin":"new_code","features":[{"title":"订单导出","detail":"补充表头字段","author":"alice@example.com"}]}`
	if err := st.FinishReview(ctx, rv2.ID, store.FinishReviewParams{
		Status: "succeeded", Author: "alice@example.com", Summary: "补充导出字段。",
		ScoreTotal: 88, ScoreArch: 88, ScoreQuality: 88, ScoreSecurity: 88, ScoreMaint: 88,
		ScoreDimensions: "{}", Stats: stats2, Additions: 20, Deletions: 5, FilesChanged: 1,
	}); err != nil {
		t.Fatalf("finish rv2: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE reviews SET finished_at = ? WHERE id = ?`, finishedAt.Add(time.Minute), rv2.ID); err != nil {
		t.Fatalf("update rv2 finished_at: %v", err)
	}
	if err := st.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
		ReviewID: rv2.ID, Author: "alice@example.com", AuthorName: "Alice", PublicToken: "ar-2a",
		Summary: "补充导出字段", ScoreTotal: 88, ScoreArch: 88, ScoreQuality: 88, ScoreSecurity: 88, ScoreMaint: 88,
		ScoreDimensions: "{}", Additions: 20, Deletions: 5, FilesChanged: 1, FeatureCount: 1,
	}); err != nil {
		t.Fatalf("upsert ar2a: %v", err)
	}

	// 审查 3：project-b，copied_import，功能应被过滤掉。
	rv3, err := st.CreateReview(ctx, store.CreateReviewInput{
		RepoID:      repoB.ID,
		PublicToken: "tok-r3",
		CommitSHA:   "3333333333333333333333333333333333333333",
		TargetRef:   "main",
		Author:      "alice@example.com",
		EventType:   "push",
	})
	if err != nil {
		t.Fatalf("create rv3: %v", err)
	}
	stats3 := `{"change_origin":"copied_import","features":[{"title":"导入的模板功能","author":"alice@example.com"}]}`
	if err := st.FinishReview(ctx, rv3.ID, store.FinishReviewParams{
		Status: "succeeded", Author: "alice@example.com", Summary: "导入项目模板。",
		ScoreTotal: 80, ScoreDimensions: "{}", Stats: stats3,
	}); err != nil {
		t.Fatalf("finish rv3: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE reviews SET finished_at = ? WHERE id = ?`, finishedAt.Add(2*time.Minute), rv3.ID); err != nil {
		t.Fatalf("update rv3 finished_at: %v", err)
	}
	if err := st.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
		ReviewID: rv3.ID, Author: "alice@example.com", AuthorName: "Alice", PublicToken: "ar-3a",
		Summary: "导入项目模板", ScoreTotal: 80, ScoreDimensions: "{}",
	}); err != nil {
		t.Fatalf("upsert ar3a: %v", err)
	}

	svc := NewService(st, nil, zap.NewNop())
	title, md, _, _, err := svc.Build(ctx, KindDaily, now)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if title != "团队工作日报（预览）" {
		t.Fatalf("unexpected title: %q", title)
	}
	for _, want := range []string{
		"## 📊 团队工作日报总览",
		"活跃成员 **2** 人｜涉及项目 **2** 个｜完成功能 **2** 项",
		"总代码量 **+170 / -30**（6 文件）",
		"## 📝 alice 的工作日报",
		"完成 **1** 项功能（涉及 **2** 个项目）｜代码量 **+120 / -20**（4 文件，3 次审查）",
		"（架构 87 / 质量 85 / 安全 88 / 可维护 84）",
		"**📦 org/project-a**（+120 / -20，4 文件",
		"- ✅ **订单导出**",
		"**📦 org/project-b**",
		"导出未限制最大行数",
		"历史 SQL 拼接（未归属责任人）",
		"## 📝 bob 的工作日报",
		"- ✅ **权限校验**：补充接口鉴权",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in report markdown:\n%s", want, md)
		}
	}
	if strings.Contains(md, "导入的模板功能") {
		t.Fatalf("expected copied_import feature to be skipped, got:\n%s", md)
	}
}

func TestHandleJob_PersistsFullContentAndPublicToken(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(store.DriverSQLite, ":memory:", nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := store.New(db, store.DriverSQLite)

	repo, err := st.CreateRepo(ctx, store.CreateRepoInput{
		Provider:      domain.ProviderGitHub,
		CloneURL:      "https://example.com/big.git",
		Name:          "org/big-proj",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}

	now := time.Now().In(Location())
	start, end := Period(KindDaily, now)
	finishedAt := start.Add(9 * time.Hour)

	rv, err := st.CreateReview(ctx, store.CreateReviewInput{
		RepoID:      repo.ID,
		PublicToken: "tok-big",
		CommitSHA:   "4444444444444444444444444444444444444444",
		TargetRef:   "main",
		Author:      "alice@example.com",
		EventType:   "push",
	})
	if err != nil {
		t.Fatalf("create rv: %v", err)
	}

	var feats []domain.ReviewFeature
	for i := 1; i <= 15; i++ {
		feats = append(feats, domain.ReviewFeature{
			Title:  fmt.Sprintf("完整功能%02d", i),
			Detail: fmt.Sprintf("实现细节%02d", i),
			Author: "alice@example.com",
		})
	}
	statsBytes, _ := json.Marshal(map[string]any{
		"change_origin": "new_code",
		"features":      feats,
	})
	if err := st.FinishReview(ctx, rv.ID, store.FinishReviewParams{
		Status: "succeeded", Author: "alice@example.com", Summary: "批量功能。",
		ScoreTotal: 88, ScoreArch: 90, ScoreQuality: 86, ScoreSecurity: 88, ScoreMaint: 88,
		ScoreDimensions: "{}", Stats: string(statsBytes), Additions: 500, Deletions: 100, FilesChanged: 20,
	}); err != nil {
		t.Fatalf("finish rv: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE reviews SET finished_at = ? WHERE id = ?`, finishedAt, rv.ID); err != nil {
		t.Fatalf("update finished_at: %v", err)
	}
	if err := st.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
		ReviewID: rv.ID, Author: "alice@example.com", AuthorName: "Alice", PublicToken: "ar-big-alice",
		Summary: "批量功能", ScoreTotal: 88, ScoreArch: 90, ScoreQuality: 86, ScoreSecurity: 88, ScoreMaint: 88,
		ScoreDimensions: "{}", Additions: 500, Deletions: 100, FilesChanged: 20, FeatureCount: 15,
	}); err != nil {
		t.Fatalf("upsert author report: %v", err)
	}

	payload, _ := json.Marshal(JobPayload{Kind: KindDaily, PeriodStart: start, PeriodEnd: end})
	job := &domain.Job{ID: 101, Payload: string(payload)}

	dispatcher := notifier.NewDispatcher(st, zap.NewNop(), "https://aicr.example/")
	svc := NewService(st, dispatcher, zap.NewNop())
	if err := svc.HandleJob(ctx, job); err != nil {
		t.Fatalf("HandleJob: %v", err)
	}

	list, total, err := st.ListReports(ctx, "", 20, 0)
	if err != nil {
		t.Fatalf("ListReports: %v", err)
	}
	if total != 2 || len(list) != 2 {
		t.Fatalf("expected 2 reports (team + alice), got total=%d len=%d", total, len(list))
	}

	var teamRow, aliceRow *domain.Report
	for _, r := range list {
		if r.PublicToken == "" {
			t.Fatalf("expected non-empty public_token for report id=%d author=%q", r.ID, r.Author)
		}
		if r.Author == "" {
			teamRow = r
		} else {
			aliceRow = r
		}
	}
	if teamRow == nil || aliceRow == nil {
		t.Fatalf("expected both team and alice reports, got %+v", list)
	}

	gotAlice, err := st.GetReportByToken(ctx, aliceRow.PublicToken)
	if err != nil {
		t.Fatalf("GetReportByToken(alice): %v", err)
	}
	for _, want := range []string{
		"完整功能01",
		"完整功能13",
		"完整功能15",
		"[审查详情](https://aicr.example/author-reports/ar-big-alice)",
	} {
		if !strings.Contains(gotAlice.Content, want) {
			t.Fatalf("expected %q in persisted full alice report:\n%s", want, gotAlice.Content)
		}
	}
	if strings.Contains(gotAlice.Content, "已省略") {
		t.Fatalf("did not expect truncation in persisted alice report:\n%s", gotAlice.Content)
	}

	gotTeam, err := st.GetReportByToken(ctx, teamRow.PublicToken)
	if err != nil {
		t.Fatalf("GetReportByToken(team): %v", err)
	}
	wantAliceLink := "https://aicr.example/work-reports/" + aliceRow.PublicToken
	if !strings.Contains(gotTeam.Content, wantAliceLink) {
		t.Fatalf("expected team report to link to alice full report %q:\n%s", wantAliceLink, gotTeam.Content)
	}
}
