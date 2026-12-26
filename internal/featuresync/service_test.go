package featuresync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/store"
	"go.uber.org/zap"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(store.DriverSQLite, ":memory:", zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return store.New(db, store.DriverSQLite)
}

func seedRepoAndReview(t *testing.T, st *store.Store, repoName, author, sha, subject string, add, del int, rawFeatCount int, finished time.Time) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	repos, err := st.ListRepos(ctx)
	if err != nil {
		t.Fatalf("list repos: %v", err)
	}
	var repoID int64
	for _, r := range repos {
		if r.Name == repoName {
			repoID = r.ID
			break
		}
	}
	if repoID == 0 {
		r, err := st.CreateRepo(ctx, store.CreateRepoInput{
			Provider: domain.ProviderGitea, Name: repoName, CloneURL: "https://example.com/" + repoName + ".git",
			DefaultBranch: "main", HookSecret: "sec-" + repoName,
		})
		if err != nil {
			t.Fatalf("create repo: %v", err)
		}
		repoID = r.ID
	}

	rv, err := st.CreateReview(ctx, store.CreateReviewInput{
		RepoID: repoID, CommitSHA: sha, BaseSHA: "0000", TargetRef: "main",
		PublicToken: "tok-" + sha, Author: author, EventType: "push",
	})
	if err != nil {
		t.Fatalf("create review: %v", err)
	}
	stats, _ := json.Marshal(map[string]any{
		"commit_subject": subject,
		"features":       []map[string]string{{"title": subject}},
	})
	if err := st.FinishReview(ctx, rv.ID, store.FinishReviewParams{
		Status: "succeeded", Author: author, Summary: subject,
		ScoreTotal: 85, Stats: string(stats), Additions: add, Deletions: del, FilesChanged: 2,
	}); err != nil {
		t.Fatalf("finish review: %v", err)
	}
	if err := st.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
		ReviewID: rv.ID, Author: author, AuthorName: author, PublicToken: "atok-" + sha,
		Summary: subject, ScoreTotal: 85, Additions: add, Deletions: del, FilesChanged: 2,
		FeatureCount: rawFeatCount,
	}); err != nil {
		t.Fatalf("upsert author report: %v", err)
	}
	_ = finished
	return repoID, rv.ID
}

func TestSyncPending_MergeSkipAndZeroFallback(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	var calls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		prompt := req.Messages[len(req.Messages)-1].Content

		content := `{"features":[]}`
		if strings.Contains(prompt, "alice@example.com") {
			if strings.Contains(prompt, "补充导出按钮") {
				content = "```json\n{\"features\":[{\"title\":\"认证卖家提现\",\"detail\":\"前后端打通提现申请与审核\",\"review_ids\":[1,2,4]}]}\n```"
			} else {
				content = `{"features":[{"title":"认证卖家提现","detail":"前后端打通提现申请与审核","review_ids":[1,2]}]}`
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": content}},
			},
		})
	}))
	defer srv.Close()

	if err := st.SetSetting(ctx, "llm", domain.LLMSettings{
		DefaultID: "p1",
		Profiles: []domain.LLMProfile{
			{ID: "p1", Name: "mock", BaseURL: srv.URL, APIKey: "sk-test", Model: "mock-model"},
		},
	}); err != nil {
		t.Fatalf("save llm settings: %v", err)
	}

	now := time.Now()
	serverRepoID, _ := seedRepoAndReview(t, st, "develop/amz-server", "alice@example.com", "sha1", "feat(market): 认证卖家提现", 460, 20, 2, now)
	webRepoID, _ := seedRepoAndReview(t, st, "develop/amz-web", "alice@example.com", "sha2", "feat(market): 认证卖家提现前端", 95, 0, 1, now)
	seedRepoAndReview(t, st, "develop/amz", "bob@example.com", "sha3", "chore: 同步子模块指针", 1, 1, 0, now)

	svc := NewService(st, zap.NewNop())

	// 1. 首次同步：alice 跨仓合并为 1 条，bob 全为杂项归并为 0 条（不回退为 1）。
	res, err := svc.SyncPending(ctx, false)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if res.SyncedBuckets != 2 || res.FeaturesSaved != 1 {
		t.Fatalf("unexpected first sync result: %+v", res)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 llm calls, got %d", got)
	}

	// 验证排行榜聚合与仓库过滤。
	allAuthors, err := st.ListAuthorStats(ctx, store.AuthorFilter{Sort: "feature_count"})
	if err != nil {
		t.Fatalf("list author stats: %v", err)
	}
	if len(allAuthors) != 2 {
		t.Fatalf("expected 2 authors, got %d", len(allAuthors))
	}
	if allAuthors[0].Author != "alice@example.com" || allAuthors[0].FeatureCount != 1 {
		t.Fatalf("expected alice feature_count=1, got %+v", allAuthors[0])
	}
	if allAuthors[1].Author != "bob@example.com" || allAuthors[1].FeatureCount != 0 {
		t.Fatalf("expected bob feature_count=0 (no ELSE 1 fallback), got %+v", allAuthors[1])
	}

	// 按 serverRepoID 和 webRepoID 过滤都应该命中合并后的 1 条功能。
	for _, rid := range []int64{serverRepoID, webRepoID} {
		feats, err := st.ListAuthorFeatures(ctx, "alice@example.com", 30, rid, 10)
		if err != nil {
			t.Fatalf("list features repo=%d: %v", rid, err)
		}
		if len(feats) != 1 || feats[0].Title != "认证卖家提现" {
			t.Fatalf("expected merged feature for repo=%d, got %+v", rid, feats)
		}
		statsByRepo, err := st.ListAuthorStats(ctx, store.AuthorFilter{Days: 30, RepoID: rid, AuthorExact: "alice@example.com"})
		if err != nil {
			t.Fatalf("stats by repo=%d: %v", rid, err)
		}
		if len(statsByRepo) != 1 || statsByRepo[0].FeatureCount != 1 {
			t.Fatalf("expected feature_count=1 for repo=%d, got %+v", rid, statsByRepo)
		}
	}

	// 2. 二次增量同步：source_sig 未变，应跳过 LLM。
	res2, err := svc.SyncPending(ctx, false)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if res2.SkippedBuckets != 2 || res2.SyncedBuckets != 0 || calls.Load() != 2 {
		t.Fatalf("expected 0 new llm calls, got res=%+v calls=%d", res2, calls.Load())
	}

	// 3. 新增 alice 的审查后应自动重新归并。
	seedRepoAndReview(t, st, "develop/amz-web", "alice@example.com", "sha4", "feat(market): 补充导出按钮", 30, 5, 1, now)
	res3, err := svc.SyncPending(ctx, false)
	if err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if res3.SyncedBuckets != 1 || res3.SkippedBuckets != 1 || calls.Load() != 3 {
		t.Fatalf("expected only alice re-synced, got res=%+v calls=%d", res3, calls.Load())
	}
}
