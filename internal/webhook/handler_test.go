package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/store"
)

type spyEnqueuer struct {
	payloads []domain.ReviewPayload
}

func (s *spyEnqueuer) EnqueueReview(_ context.Context, payload domain.ReviewPayload, _ string) error {
	s.payloads = append(s.payloads, payload)
	return nil
}

func TestHandle_NonDefaultBranchAllowedAndTagIgnored(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := store.Open(store.DriverSQLite, ":memory:", zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	st := store.New(db, store.DriverSQLite)

	repo, err := st.CreateRepo(context.Background(), store.CreateRepoInput{
		Provider:      domain.ProviderGitea,
		Name:          "develop/demo",
		CloneURL:      "https://git.example.com/develop/demo.git",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}

	enq := &spyEnqueuer{}
	h := NewHandler(st, zap.NewNop(), enq)
	r := gin.New()
	h.Register(r)

	send := func(ref, after string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"ref":    ref,
			"before": "0000000000000000000000000000000000000000",
			"after":  after,
			"repository": map[string]any{
				"clone_url":      repo.CloneURL,
				"full_name":      repo.Name,
				"default_branch": "main",
			},
			"pusher": map[string]any{"login": "alice"},
		})
		req := httptest.NewRequest(http.MethodPost, "/hooks/"+repo.HookToken, bytes.NewReader(body))
		req.Header.Set("X-Gitea-Event", "push")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 非默认分支 push 应当触发审查并入队。
	w := send("refs/heads/feature/any-branch", "1111111111111111111111111111111111111111")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for feature branch, got %d: %s", w.Code, w.Body.String())
	}
	if len(enq.payloads) != 1 || enq.payloads[0].TargetRef != "feature/any-branch" {
		t.Fatalf("expected feature branch enqueued, got %+v", enq.payloads)
	}

	// 标签推送应被忽略。
	wTag := send("refs/tags/v1.0.0", "2222222222222222222222222222222222222222")
	if wTag.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for tag push, got %d: %s", wTag.Code, wTag.Body.String())
	}
	if len(enq.payloads) != 1 {
		t.Fatalf("expected tag push ignored, got %+v", enq.payloads)
	}
}

func TestHandle_DuplicateCommitAcrossBranchesIgnored(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := store.Open(store.DriverSQLite, ":memory:", zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	st := store.New(db, store.DriverSQLite)

	repo, err := st.CreateRepo(context.Background(), store.CreateRepoInput{
		Provider:      domain.ProviderGitea,
		Name:          "develop/merge-demo",
		CloneURL:      "https://git.example.com/develop/merge-demo.git",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}

	enq := &spyEnqueuer{}
	h := NewHandler(st, zap.NewNop(), enq)
	r := gin.New()
	h.Register(r)

	send := func(ref, after string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"ref":    ref,
			"before": "0000000000000000000000000000000000000000",
			"after":  after,
			"repository": map[string]any{
				"clone_url":      repo.CloneURL,
				"full_name":      repo.Name,
				"default_branch": "main",
			},
			"pusher": map[string]any{"login": "alice"},
		})
		req := httptest.NewRequest(http.MethodPost, "/hooks/"+repo.HookToken, bytes.NewReader(body))
		req.Header.Set("X-Gitea-Event", "push")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wDev := send("refs/heads/dev", sha)
	if wDev.Code != http.StatusOK {
		t.Fatalf("expected 200 for dev push, got %d: %s", wDev.Code, wDev.Body.String())
	}
	if len(enq.payloads) != 1 {
		t.Fatalf("expected 1 enqueued payload, got %d", len(enq.payloads))
	}

	// Fast-Forward 合并到 main（相同 commit_sha）应被跳过，不再重复创建审查或入队。
	wMain := send("refs/heads/main", sha)
	if wMain.Code != http.StatusOK {
		t.Fatalf("expected 200 for main push, got %d: %s", wMain.Code, wMain.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(wMain.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["ignored"] != "duplicate_commit" {
		t.Fatalf("expected ignored=duplicate_commit, got %+v", resp)
	}
	if len(enq.payloads) != 1 {
		t.Fatalf("expected duplicate commit not enqueued, got %d payloads", len(enq.payloads))
	}
}
