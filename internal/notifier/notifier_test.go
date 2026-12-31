package notifier

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-code-review/aicr/internal/domain"
)

func TestBuildAuthorMarkdown_IncludesBriefSummaryAndFeatures(t *testing.T) {
	r := &domain.Review{
		RepoName:  "develop/amz-server",
		CommitSHA: "abcdef1234567890",
		TargetRef: "main",
		PRTitle:   "feat(market): 认证卖家提现",
		Summary:   "本次改动新增认证卖家提现申请与审核接口。其余代码整体结构清晰，但部分边界校验需要补充。",
		Stats:     `{"features":[{"kind":"add","title":"认证卖家提现","author":"alice@example.com"},{"kind":"add","title":"认证卖家提现","author":"alice@example.com"},{"kind":"add","title":"他人功能","author":"bob@example.com"},{"kind":"modify","title":"提现额度校验"}]}`,
	}
	ar := &domain.ReviewAuthorReport{
		Author:       "alice@example.com",
		AuthorName:   "Alice",
		ScoreTotal:   88,
		Additions:    120,
		Deletions:    15,
		FilesChanged: 4,
		Summary:      r.Summary,
	}

	md := BuildAuthorMarkdown(r, ar, nil, "https://aicr.example/author-reports/tok", "爱丽丝")
	if !strings.Contains(md, "**本次改动**：[新增] 认证卖家提现；[修改] 提现额度校验") {
		t.Fatalf("expected deduplicated tagged author features under 本次改动, got:\n%s", md)
	}
	if strings.Contains(md, "**涉及功能**") {
		t.Fatalf("did not expect separate 涉及功能 line, got:\n%s", md)
	}
	if strings.Contains(md, "其余代码整体结构清晰") {
		t.Fatalf("expected summary to be omitted when features exist, got:\n%s", md)
	}
	if strings.Contains(md, "他人功能") {
		t.Fatalf("did not expect other author's feature, got:\n%s", md)
	}
}

func TestBuildAuthorMarkdown_FallbackTitleAndNoFeatures(t *testing.T) {
	r := &domain.Review{
		RepoName:  "develop/amz-web",
		CommitSHA: "1234567890abcdef",
		TargetRef: "dev",
		Stats:     `{"commit_subject":"fix(isa): 修复 PO 窗口期跨年误判"}`,
	}
	ar := &domain.ReviewAuthorReport{
		Author:       "alice@example.com",
		ScoreTotal:   92,
		Additions:    3,
		Deletions:    1,
		FilesChanged: 1,
	}

	md := BuildAuthorMarkdown(r, ar, nil, "https://aicr.example/author-reports/tok2", "")
	if !strings.Contains(md, "**本次改动**：fix(isa): 修复 PO 窗口期跨年误判") {
		t.Fatalf("expected fallback to commit_subject, got:\n%s", md)
	}
	if strings.Contains(md, "**涉及功能**") {
		t.Fatalf("did not expect features line when empty, got:\n%s", md)
	}
}

func TestBuildMarkdown_BriefSummaryAndFeatures(t *testing.T) {
	long := "本次改动" + strings.Repeat("改", 150) + "。第二句。"
	r := &domain.Review{
		RepoName:   "develop/amz",
		CommitSHA:  "deadbeef00000000",
		Status:     "succeeded",
		ScoreTotal: 80,
		Summary:    long,
		Stats:      `{"features":[{"title":"功能A"},{"title":"功能B"},{"title":"功能C"},{"title":"功能D"}]}`,
	}

	md := BuildMarkdown(r, nil, "https://aicr.example/reports/tok", "")
	if !strings.Contains(md, "**本次改动**：功能A；功能B；功能C") || strings.Contains(md, "功能D") {
		t.Fatalf("expected top 3 features under 本次改动, got:\n%s", md)
	}
	if strings.Contains(md, "**涉及功能**") {
		t.Fatalf("did not expect separate 涉及功能 line, got:\n%s", md)
	}

	rNoFeats := &domain.Review{
		RepoName:   "develop/amz",
		CommitSHA:  "deadbeef00000001",
		Status:     "succeeded",
		ScoreTotal: 82,
		Summary:    "本次改动实现了货件同步队列。其余细节略。",
	}
	mdNoFeats := BuildMarkdown(rNoFeats, nil, "https://aicr.example/reports/tok2", "")
	if !strings.Contains(mdNoFeats, "**本次改动**：实现了货件同步队列。") {
		t.Fatalf("expected stripped duplicate prefix in fallback summary, got:\n%s", mdNoFeats)
	}
	if strings.Contains(mdNoFeats, "本次改动：本次改动") {
		t.Fatalf("did not expect duplicated 本次改动 prefix, got:\n%s", mdNoFeats)
	}
}

func TestBuildPersonalReportMarkdown_ProjectsAndTruncation(t *testing.T) {
	start := time.Date(2026, 12, 27, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	end := start.AddDate(0, 0, 1)

	feats := make([]ReportFeature, 0, 14)
	for i := 1; i <= 14; i++ {
		kind := ""
		if i == 1 {
			kind = "add"
		} else if i == 2 {
			kind = "modify"
		}
		feats = append(feats, ReportFeature{
			Repo:      "proj-a",
			Kind:      kind,
			Title:     fmt.Sprintf("功能%02d", i),
			Detail:    "完成核心接口开发",
			Score:     85,
			ReportURL: fmt.Sprintf("https://aicr.example/author-reports/tok-%02d", i),
		})
	}
	findings := make([]ReportFinding, 0, 6)
	for i := 1; i <= 6; i++ {
		sev := "high"
		if i == 1 {
			sev = "critical"
		}
		findings = append(findings, ReportFinding{
			Repo:     "proj-a",
			Severity: sev,
			Location: fmt.Sprintf("svc/a.go:%d", i),
			Title:    fmt.Sprintf("问题%d", i),
		})
	}

	p := PersonalReportSummary{
		Author:       "张三",
		ReviewCount:  3,
		FeatureCount: 14,
		Additions:    320,
		Deletions:    45,
		FilesChanged: 12,
		AvgTotal:     86,
		AvgArch:      88,
		AvgQuality:   84,
		AvgSecurity:  90,
		AvgMaint:     82,
		Critical:     1,
		High:         5,
		Projects: []ReportProject{
			{
				Repo:         "proj-a",
				Additions:    200,
				Deletions:    30,
				FilesChanged: 8,
				AvgScore:     85,
				Features:     feats,
			},
			{
				Repo:         "proj-b",
				Additions:    120,
				Deletions:    15,
				FilesChanged: 4,
				AvgScore:     88,
				Features: []ReportFeature{
					{Repo: "proj-b", Title: "不会被展示的功能", Score: 88},
				},
			},
		},
		Findings: findings,
	}

	workURL := "https://aicr.example/work-reports/tok-alice"
	md := BuildPersonalReportMarkdown("daily", start, end, p, workURL)
	for _, want := range []string{
		"## 📝 张三 的工作日报（2026-12-27）",
		"完成 **14** 项功能（涉及 **2** 个项目）｜代码量 **+320 / -45**（12 文件，3 次审查）",
		"（架构 88 / 质量 84 / 安全 90 / 可维护 82）",
		"重点问题 🔴 1 / 🟠 5",
		"**📦 proj-a**（+200 / -30，8 文件",
		"- ✅ **[新增] 功能01**：完成核心接口开发",
		"- ✅ **[修改] 功能02**：完成核心接口开发",
		"…其余 7 项功能已省略，详见下方完整报告",
		"…其余 1 条重点问题，详见下方完整报告",
		"[📄 查看完整报告](https://aicr.example/work-reports/tok-alice)",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in markdown:\n%s", want, md)
		}
	}
	if got := strings.Count(md, workURL); got != 1 {
		t.Fatalf("expected report URL to appear once, got %d:\n%s", got, md)
	}
	if strings.Contains(md, "功能09") || strings.Contains(md, "不会被展示的功能") {
		t.Fatalf("expected features beyond 8 to be truncated, got:\n%s", md)
	}

	fullMD := BuildPersonalReportFullMarkdown("daily", start, end, p)
	for _, want := range []string{
		"[新增] 功能01",
		"[修改] 功能02",
		"功能13",
		"功能14",
		"不会被展示的功能",
		"问题6",
		"[审查详情](https://aicr.example/author-reports/tok-14)",
	} {
		if !strings.Contains(fullMD, want) {
			t.Fatalf("expected %q in full markdown:\n%s", want, fullMD)
		}
	}
	if strings.Contains(fullMD, "已省略") {
		t.Fatalf("did not expect truncation notice in full markdown:\n%s", fullMD)
	}
}

func TestBuildTeamSummaryMarkdown_NormalAndEmpty(t *testing.T) {
	start := time.Date(2026, 12, 21, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	end := start.AddDate(0, 0, 7)

	emptyMD := BuildTeamSummaryMarkdown("weekly", start, end, nil, nil, nil, false, "https://aicr.example/work-reports/empty")
	if !strings.Contains(emptyMD, "本周期暂无代码审查记录") ||
		!strings.Contains(emptyMD, "2026-12-21 ～ 2026-12-27") ||
		!strings.Contains(emptyMD, "[📄 查看完整团队报告](https://aicr.example/work-reports/empty)") {
		t.Fatalf("unexpected empty weekly summary:\n%s", emptyMD)
	}

	persons := []PersonalReportSummary{
		{
			Author:       "Alice",
			ReviewCount:  2,
			FeatureCount: 3,
			Additions:    100,
			Deletions:    20,
			FilesChanged: 5,
			AvgTotal:     80,
			Critical:     1,
			Projects:     []ReportProject{{Repo: "repo-1"}, {Repo: "repo-2"}},
			ReportURL:    "https://aicr.example/work-reports/alice",
		},
		{
			Author:       "Bob",
			ReviewCount:  1,
			FeatureCount: 2,
			Additions:    300,
			Deletions:    50,
			FilesChanged: 8,
			AvgTotal:     92,
			High:         2,
			Projects:     []ReportProject{{Repo: "repo-2"}},
			ReportURL:    "https://aicr.example/work-reports/bob",
		},
	}
	failed := make([]ReportReview, 0, 12)
	for i := 1; i <= 12; i++ {
		failed = append(failed, ReportReview{Repo: "repo-1", Ref: "main", Commit: "1234567890", Error: fmt.Sprintf("timeout-%d", i)})
	}
	orphans := []ReportFinding{
		{Repo: "repo-2", Severity: "high", Location: "x.go:10", Title: "无主问题"},
	}

	teamURL := "https://aicr.example/work-reports/team"
	md := BuildTeamSummaryMarkdown("weekly", start, end, persons, failed, orphans, true, teamURL)
	for _, want := range []string{
		"## 📊 团队工作周报总览（2026-12-21）",
		"活跃成员 **2** 人｜涉及项目 **2** 个｜完成功能 **5** 项",
		"总代码量 **+400 / -70**（13 文件）｜团队均分 <font color=\"info\">**84**</font> 分｜重点问题 🔴 1 / 🟠 3",
		"**⚠️ 本期异常提醒**",
		"timeout-1",
		"…其余 2 条失败审查，详见下方完整团队报告",
		"无主问题（未归属责任人）",
		"[📄 查看完整团队报告](https://aicr.example/work-reports/team)",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in team summary:\n%s", want, md)
		}
	}
	if got := strings.Count(md, teamURL); got != 1 {
		t.Fatalf("expected team report URL to appear once, got %d:\n%s", got, md)
	}
	if strings.Index(md, "**Bob**") > strings.Index(md, "**Alice**") {
		t.Fatalf("expected Bob (higher churn) before Alice, got:\n%s", md)
	}

	fullMD := BuildTeamSummaryFullMarkdown("weekly", start, end, persons, failed, orphans, true)
	for _, want := range []string{
		"**[Bob](https://aicr.example/work-reports/bob)**",
		"**[Alice](https://aicr.example/work-reports/alice)**",
		"timeout-12",
	} {
		if !strings.Contains(fullMD, want) {
			t.Fatalf("expected %q in full team summary:\n%s", want, fullMD)
		}
	}
	if strings.Contains(fullMD, "其余 2 条失败审查") {
		t.Fatalf("did not expect truncation in full team summary:\n%s", fullMD)
	}
}

func TestPostJSON_ReturnsErrorOnNonZeroErrCode(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "wecom errcode",
			body:    `{"errcode":40058,"errmsg":"markdown.content exceed max length"}`,
			wantErr: "errcode=40058",
		},
		{
			name:    "feishu code",
			body:    `{"code":19001,"msg":"bad request"}`,
			wantErr: "code=19001",
		},
		{
			name:    "feishu StatusCode",
			body:    `{"StatusCode":1,"StatusMessage":"fail"}`,
			wantErr: "StatusCode=1",
		},
		{
			name:    "ok",
			body:    `{"errcode":0,"errmsg":"ok"}`,
			wantErr: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			err := postJSON(context.Background(), srv.Client(), srv.URL, map[string]string{"x": "y"})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestTruncateWeComMarkdown_EnforcesByteLimitAndPreservesFooter(t *testing.T) {
	footer := "[📄 查看完整报告](https://aicr.example/work-reports/tok)"
	var b strings.Builder
	b.WriteString("## 📝 测试日报\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "- ✅ **功能项 %02d**：这是一段较长的中文功能描述，用于测试企业微信四千字节限制截断逻辑。\n", i)
	}
	b.WriteString("\n" + footer + "\n")
	md := b.String()
	if len(md) <= 6000 {
		t.Fatalf("expected test input > 6000 bytes, got %d", len(md))
	}

	got := truncateWeComMarkdown(md, weComMaxBytes)
	if len(got) > weComMaxBytes {
		t.Fatalf("expected len <= %d, got %d", weComMaxBytes, len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated output is not valid UTF-8")
	}
	if !strings.Contains(got, "内容过长已截断") {
		t.Fatalf("expected truncation notice in output:\n%s", got)
	}
	if !strings.HasSuffix(got, footer) {
		t.Fatalf("expected footer %q preserved at end, got:\n%s", footer, got)
	}
}

func TestMergeCommitHeadingLabel(t *testing.T) {
	rMerge := &domain.Review{
		RepoName:   "develop/shipro",
		CommitSHA:  "501f0e2082ca1c84",
		Status:     "succeeded",
		ScoreTotal: 72,
		Stats:      `{"is_merge":true,"merged_features":["功能1","功能2","功能3","功能4"]}`,
	}
	ar := &domain.ReviewAuthorReport{
		Author:     "sun2000way@163.com",
		ScoreTotal: 72,
	}
	if len(rMerge.Features()) != 0 {
		t.Fatalf("expected merged_features not to be counted in Features(), got %v", rMerge.Features())
	}
	wantMerged := "**合入功能**：功能1；功能2；功能3 等 4 项（不计入本次功能数）"
	gotMain := BuildMarkdown(rMerge, nil, "https://aicr.example/reports/1", "")
	if !strings.Contains(gotMain, "## ✅ 审查完成（合并提交）") || !strings.Contains(gotMain, wantMerged) {
		t.Fatalf("expected merge label and merged features in BuildMarkdown, got:\n%s", gotMain)
	}
	gotAuthor := BuildAuthorMarkdown(rMerge, ar, nil, "https://aicr.example/author-reports/1", "")
	if !strings.Contains(gotAuthor, "## ✅ 代码审查报告（合并提交）") || !strings.Contains(gotAuthor, wantMerged) {
		t.Fatalf("expected merge label and merged features in BuildAuthorMarkdown, got:\n%s", gotAuthor)
	}

	rNormal := &domain.Review{
		RepoName:   "develop/shipro",
		CommitSHA:  "abcdef1234567890",
		Status:     "succeeded",
		ScoreTotal: 80,
		Stats:      `{"is_merge":false}`,
	}
	if got := BuildMarkdown(rNormal, nil, "https://aicr.example/reports/2", ""); strings.Contains(got, "合并提交") {
		t.Fatalf("did not expect merge label for normal commit in BuildMarkdown, got:\n%s", got)
	}
	if got := BuildAuthorMarkdown(rNormal, ar, nil, "https://aicr.example/author-reports/2", ""); strings.Contains(got, "合并提交") {
		t.Fatalf("did not expect merge label for normal commit in BuildAuthorMarkdown, got:\n%s", got)
	}
}
