// Package autosync 提供平台仓库的自动发现与 push Webhook 监控接入。
//
// 当用户配置了 Gitea、GitHub、GitLab、Gitee 等平台的 HTTPS Token 凭据后，
// autosync 会调用平台 API 扫描该账号名下可见的所有代码仓库；对于尚未接入的仓库，
// 自动在本地创建记录并向平台注册 push Webhook，实现无需手动逐个导入的一键/定时自动发现与监控。
package autosync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/platform"
	"github.com/ai-code-review/aicr/internal/store"
	"github.com/ai-code-review/aicr/internal/webhook"
)

// WebhookRegisterResult 单个仓库的注册结果。
type WebhookRegisterResult struct {
	RepoID               int64  `json:"repo_id"`
	RepoName             string `json:"repo_name"`
	Created              bool   `json:"created"`
	AlreadyExists        bool   `json:"already_exists"`
	HookID               string `json:"hook_id,omitempty"`
	HookURL              string `json:"hook_url,omitempty"`
	DefaultBranch        string `json:"default_branch,omitempty"`         // 从平台同步到的默认分支
	DefaultBranchChanged bool   `json:"default_branch_changed,omitempty"` // 是否回写更新了本地记录
	Skipped              string `json:"skipped,omitempty"`                // 非空表示跳过原因
	Error                string `json:"error,omitempty"`
}

// SyncResult 单个凭据的仓库自动同步/发现结果。
type SyncResult struct {
	CredentialID   int64  `json:"credential_id"`
	CredentialName string `json:"credential_name"`
	Discovered     int    `json:"discovered"`
	Created        int    `json:"created"`
	Updated        int    `json:"updated"`
	HookFailed     int    `json:"hook_failed"`
	Summary        string `json:"summary"`
	Error          string `json:"error,omitempty"`
}

type Service struct {
	st             *store.Store
	log            *zap.Logger
	defaultBaseURL string
	mu             sync.Mutex
}

func NewService(st *store.Store, log *zap.Logger, defaultBaseURL string) *Service {
	return &Service{
		st:             st,
		log:            log,
		defaultBaseURL: strings.TrimRight(defaultBaseURL, "/"),
	}
}

func (s *Service) getBaseURL(ctx context.Context) string {
	cfg, err := s.st.GetServerSettings(ctx)
	if err == nil && cfg.BaseURL != "" {
		return strings.TrimRight(cfg.BaseURL, "/")
	}
	return s.defaultBaseURL
}

func newHookSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// EnsureRepoWebhook 为单个仓库幂等注册 push webhook；缺 secret 时自动生成并落库。
// 同时从平台拉取仓库元数据，把真实的默认分支同步回本地。
func (s *Service) EnsureRepoWebhook(ctx context.Context, repo *domain.Repo) WebhookRegisterResult {
	baseURL := s.getBaseURL(ctx)
	res := WebhookRegisterResult{RepoID: repo.ID, RepoName: repo.Name, HookURL: baseURL + "/hooks/" + repo.HookToken}
	if repo.CredentialID == 0 {
		res.Skipped = "未绑定 HTTPS Token 凭据"
		return res
	}
	cred, err := s.st.GetCredential(ctx, repo.CredentialID)
	if err != nil {
		res.Error = "获取仓库绑定的凭据失败: " + err.Error()
		return res
	}
	if cred.Type != domain.CredentialHTTPSToken {
		res.Skipped = "请绑定 HTTPS Token 类型的凭据"
		return res
	}
	p := strings.TrimSpace(string(repo.Provider))
	if p == "" {
		p = cred.Provider
	}
	client, err := platform.New(p, cred.APIBaseURL, cred.Secret)
	if err != nil {
		res.Error = err.Error()
		return res
	}

	// 1) 从平台同步默认分支（失败不阻断 webhook 注册）。
	if info, err := client.GetRepo(ctx, repo.Name); err != nil {
		s.log.Warn("同步仓库默认分支失败", zap.String("repo", repo.Name), zap.Error(err))
	} else if info.DefaultBranch != "" {
		res.DefaultBranch = info.DefaultBranch
		if info.DefaultBranch != repo.DefaultBranch {
			branch := info.DefaultBranch
			if err := s.st.UpdateRepo(ctx, repo.ID, nil, &branch, nil, nil, nil, nil); err != nil {
				s.log.Warn("回写默认分支失败", zap.String("repo", repo.Name), zap.Error(err))
			} else {
				res.DefaultBranchChanged = true
				repo.DefaultBranch = info.DefaultBranch
			}
		}
	}

	// 2) 缺签名 secret 时自动生成并落库。
	secret := repo.HookSecret
	if secret == "" {
		secret, err = newHookSecret()
		if err != nil {
			res.Error = err.Error()
			return res
		}
		if err := s.st.UpdateRepo(ctx, repo.ID, nil, nil, nil, &secret, nil, nil); err != nil {
			res.Error = err.Error()
			return res
		}
		repo.HookSecret = secret
	}

	// 3) 注册 push webhook；把默认分支作为平台侧分支过滤器（Gitea/GitLab 支持）
	branchFilter := repo.DefaultBranch
	if branchFilter == "" {
		branchFilter = "main"
	}
	created, hookID, err := client.EnsureWebhook(ctx, repo.Name, res.HookURL, secret, branchFilter)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Created = created
	res.AlreadyExists = !created
	res.HookID = hookID
	return res
}

// SyncCredential 自动拉取该凭据在平台上的所有仓库，自动创建未接入的仓库并配置 Webhook 监控。
func (s *Service) SyncCredential(ctx context.Context, credID int64, forceWebhook bool) (*SyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cred, err := s.st.GetCredential(ctx, credID)
	if err != nil {
		return nil, err
	}
	if cred.Type != domain.CredentialHTTPSToken {
		return nil, errors.New("只有 HTTPS Token 类型的凭据支持自动发现与监控仓库")
	}
	if strings.TrimSpace(cred.Secret) == "" {
		return nil, errors.New("凭据 Token 为空")
	}

	prov := strings.ToLower(strings.TrimSpace(cred.Provider))
	if prov == "" {
		prov = "github"
	}

	client, err := platform.New(prov, cred.APIBaseURL, cred.Secret)
	if err != nil {
		errMsg := "创建平台客户端失败: " + err.Error()
		_ = s.st.UpdateCredentialSyncResult(ctx, cred.ID, errMsg)
		return nil, errors.New(errMsg)
	}

	login, err := client.Me(ctx)
	if err != nil {
		errMsg := "Token 校验失败: " + err.Error()
		_ = s.st.UpdateCredentialSyncResult(ctx, cred.ID, errMsg)
		return nil, errors.New(errMsg)
	}

	repos, err := client.ListRepos(ctx)
	if err != nil {
		errMsg := "拉取仓库列表失败: " + err.Error()
		_ = s.st.UpdateCredentialSyncResult(ctx, cred.ID, errMsg)
		return nil, errors.New(errMsg)
	}

	existing, err := s.st.ListRepos(ctx)
	if err != nil {
		return nil, err
	}

	have := make(map[string]*domain.Repo, len(existing))
	for _, r := range existing {
		if n := webhook.NormalizeCloneURL(r.CloneURL); n != "" {
			have[n] = r
		}
	}

	createdN, updatedN, hookFailed := 0, 0, 0
	for _, r := range repos {
		key := webhook.NormalizeCloneURL(r.CloneURL)
		if key == "" {
			continue
		}

		if exist := have[key]; exist != nil {
			needUpdate := false
			if exist.CredentialID == 0 {
				credIDVal := cred.ID
				_ = s.st.UpdateRepo(ctx, exist.ID, nil, nil, nil, nil, &credIDVal, nil)
				exist.CredentialID = cred.ID
				needUpdate = true
			}
			if r.WebURL != "" && exist.WebURL != r.WebURL {
				_ = s.st.UpdateRepoWithWebURL(ctx, exist.ID, nil, nil, nil, nil, nil, nil, &r.WebURL)
				exist.WebURL = r.WebURL
				needUpdate = true
			}
			if forceWebhook || exist.HookSecret == "" {
				res := s.EnsureRepoWebhook(ctx, exist)
				if res.Error != "" {
					hookFailed++
				}
				needUpdate = true
			}
			if needUpdate {
				updatedN++
			}
		} else {
			branch := r.DefaultBranch
			if branch == "" {
				branch = "main"
			}
			newRepo, err := s.st.CreateRepo(ctx, store.CreateRepoInput{
				Provider:      domain.Provider(prov),
				CloneURL:      r.CloneURL,
				WebURL:        r.WebURL,
				Name:          r.Name,
				DefaultBranch: branch,
				CredentialID:  cred.ID,
			})
			if err != nil {
				s.log.Warn("自动创建仓库失败", zap.String("repo", r.Name), zap.Error(err))
				continue
			}
			have[key] = newRepo
			createdN++

			res := s.EnsureRepoWebhook(ctx, newRepo)
			if res.Error != "" {
				s.log.Warn("自动注册 webhook 失败", zap.String("repo", r.Name), zap.String("err", res.Error))
				hookFailed++
			} else {
				s.log.Info("已自动发现并监控仓库", zap.String("repo", r.Name), zap.String("hook_url", res.HookURL))
			}
		}
	}

	summary := fmt.Sprintf("@%s: 发现 %d 个仓库，新增监控 %d 个，同步 %d 个", login, len(repos), createdN, updatedN)
	if hookFailed > 0 {
		summary += fmt.Sprintf("（%d 个 Webhook 注册失败）", hookFailed)
	}
	_ = s.st.UpdateCredentialSyncResult(ctx, cred.ID, summary)

	return &SyncResult{
		CredentialID:   cred.ID,
		CredentialName: cred.Name,
		Discovered:     len(repos),
		Created:        createdN,
		Updated:        updatedN,
		HookFailed:     hookFailed,
		Summary:        summary,
	}, nil
}

// SyncAll 遍历所有开启了 auto_sync 的 HTTPS Token 凭据执行同步。
func (s *Service) SyncAll(ctx context.Context, forceWebhook bool) ([]*SyncResult, error) {
	creds, err := s.st.ListAutoSyncCredentials(ctx)
	if err != nil {
		return nil, err
	}
	var results []*SyncResult
	for _, c := range creds {
		res, err := s.SyncCredential(ctx, c.ID, forceWebhook)
		if err != nil {
			s.log.Warn("自动发现同步凭据仓库失败", zap.Int64("cred_id", c.ID), zap.String("name", c.Name), zap.Error(err))
			results = append(results, &SyncResult{
				CredentialID:   c.ID,
				CredentialName: c.Name,
				Error:          err.Error(),
				Summary:        "同步失败: " + err.Error(),
			})
			continue
		}
		results = append(results, res)
	}
	return results, nil
}
