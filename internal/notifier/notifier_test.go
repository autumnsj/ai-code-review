package notifier

import (
	"strings"
	"testing"

	"github.com/ai-code-review/aicr/internal/domain"
)

func TestBuildAuthorMarkdown_IncludesBriefSummaryAndFeatures(t *testing.T) {
	r := &domain.Review{
		RepoName:  "develop/amz-server",
		CommitSHA: "abcdef1234567890",
		TargetRef: "main",
		PRTitle:   "feat(market): 认证卖家提现",
		Summary:   "新增认证卖家提现申请与审核接口。其余代码整体结构清晰，但部分边界校验需要补充。",
		Stats:     `{"features":[{"title":"认证卖家提现","author":"alice@example.com"},{"title":"认证卖家提现","author":"alice@example.com"},{"title":"他人功能","author":"bob@example.com"},{"title":"提现额度校验"}]}`,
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
	if !strings.Contains(md, "**本次改动**：新增认证卖家提现申请与审核接口。") {
		t.Fatalf("expected brief summary first sentence, got:\n%s", md)
	}
	if strings.Contains(md, "其余代码整体结构清晰") {
		t.Fatalf("expected summary to be truncated to first sentence, got:\n%s", md)
	}
	if !strings.Contains(md, "**涉及功能**：认证卖家提现；提现额度校验") {
		t.Fatalf("expected deduplicated author features, got:\n%s", md)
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
	long := strings.Repeat("改", 150) + "。第二句。"
	r := &domain.Review{
		RepoName:   "develop/amz",
		CommitSHA:  "deadbeef00000000",
		Status:     "succeeded",
		ScoreTotal: 80,
		Summary:    long,
		Stats:      `{"features":[{"title":"功能A"},{"title":"功能B"},{"title":"功能C"},{"title":"功能D"}]}`,
	}

	md := BuildMarkdown(r, nil, "https://aicr.example/reports/tok", "")
	if !strings.Contains(md, "**本次改动**："+strings.Repeat("改", 120)+"…") {
		t.Fatalf("expected truncated brief summary, got:\n%s", md)
	}
	if !strings.Contains(md, "**涉及功能**：功能A；功能B；功能C") || strings.Contains(md, "功能D") {
		t.Fatalf("expected top 3 features, got:\n%s", md)
	}
}
