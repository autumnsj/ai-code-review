package featuresync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/store"
	"go.uber.org/zap"
)

const (
	maxConcurrentBuckets = 3
	maxReviewsPerBucket  = 80
	maxLineRunes         = 240
)

// SyncResult 单次归并同步的执行摘要。
type SyncResult struct {
	AlreadyRunning bool `json:"already_running"`
	TotalBuckets   int  `json:"total_buckets"`
	SyncedBuckets  int  `json:"synced_buckets"`
	SkippedBuckets int  `json:"skipped_buckets"`
	FailedBuckets  int  `json:"failed_buckets"`
	FeaturesSaved  int  `json:"features_saved"`
}

// Service 负责按 (author, ISO周) 增量调用 LLM，将跨提交/跨仓库的代码审查记录
// 归并去重为真实的业务功能列表，并写入 author_features。
type Service struct {
	store  *store.Store
	log    *zap.Logger
	client *http.Client
	mu     sync.Mutex
}

func NewService(st *store.Store, log *zap.Logger) *Service {
	return &Service{
		store:  st,
		log:    log,
		client: &http.Client{Timeout: 120 * time.Second},
	}
}

type bucket struct {
	author    string
	period    string // ISO 周一 YYYY-MM-DD
	sourceSig string
	reviews   []store.FeatureSourceReview
}

type reviewStats struct {
	CommitSubject string                 `json:"commit_subject"`
	ChangeOrigin  string                 `json:"change_origin"`
	Features      []domain.ReviewFeature `json:"features"`
}

const mergeSystemPrompt = `你是一名研发效能分析专家。下面给出同一位开发者在同一周内的多次代码审查记录（可能涉及多个仓库、前后端配合、子模块指针同步或分支 Merge）。
你的任务是从中识别出该开发者这一周真正完成的**独立业务功能/完整需求模块**，并跨提交、跨仓库去重合并。

严格规则：
1. 同一功能跨多次提交、跨前后端仓库、子模块更新、分支 Merge，必须合并为 1 条，并在 review_ids 中列出所有相关 review_id。
2. 以下内容一律过滤掉，**不要**计入功能：
   - 零散 bugfix / 异常兼容 / 边界修补
   - UI / 样式 / 图标 / 文案微调
   - 纯子模块指针更新 / 同步依赖 / 版本号修改
   - 纯 Merge / 回滚 / 冲突解决
   - 纯重构 / 格式化 / 配置调整 / 文档 / 脚本杂项
3. 仅保留真正新增或明显升级的业务功能/完整需求模块。如果这一周全部都是小修或杂项，返回空数组 {"features":[]}。
4. 只输出合法 JSON，不要输出任何额外说明或 Markdown 解释，格式如下：
{"features":[{"title":"简短中文功能名","detail":"一句话说明功能价值或范围","review_ids":[1849,1850]}]}`

// SyncPending 增量归并尚未同步或有新提交的 (author, week) 桶。
// force=true 时忽略 source_sig，全量重新归并。
func (s *Service) SyncPending(ctx context.Context, force bool) (*SyncResult, error) {
	if !s.mu.TryLock() {
		return &SyncResult{AlreadyRunning: true}, nil
	}
	defer s.mu.Unlock()

	var llmSettings domain.LLMSettings
	if err := s.store.GetSetting(ctx, "llm", &llmSettings); err != nil {
		if store.IsSettingNotFound(err) {
			s.log.Info("featuresync: LLM not configured, skipping")
			return &SyncResult{}, nil
		}
		return nil, fmt.Errorf("load llm settings: %w", err)
	}
	llm, ok := llmSettings.Default()
	if !ok {
		s.log.Info("featuresync: no active default LLM profile, skipping")
		return &SyncResult{}, nil
	}

	reviews, err := s.store.ListFeatureSourceReviews(ctx)
	if err != nil {
		return nil, fmt.Errorf("list feature source reviews: %w", err)
	}
	sigs, err := s.store.ListFeatureSyncSigs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list feature sync sigs: %w", err)
	}

	buckets := groupIntoBuckets(reviews)
	res := &SyncResult{TotalBuckets: len(buckets)}

	var pending []bucket
	for _, b := range buckets {
		key := b.author + "|" + b.period
		if !force && sigs[key] == b.sourceSig {
			res.SkippedBuckets++
			continue
		}
		pending = append(pending, b)
	}
	if len(pending) == 0 {
		return res, nil
	}

	// 最近周期优先处理，让排行榜最新数据最快更新。
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].period != pending[j].period {
			return pending[i].period > pending[j].period
		}
		return pending[i].author < pending[j].author
	})

	var synced, failed, saved atomic.Int64
	jobs := make(chan bucket)
	var wg sync.WaitGroup
	workers := maxConcurrentBuckets
	if len(pending) < workers {
		workers = len(pending)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range jobs {
				if ctx.Err() != nil {
					return
				}
				n, err := s.syncBucket(ctx, llm, b)
				if err != nil {
					failed.Add(1)
					s.log.Warn("featuresync: bucket failed",
						zap.String("author", b.author),
						zap.String("period", b.period),
						zap.Error(err))
					continue
				}
				synced.Add(1)
				saved.Add(int64(n))
			}
		}()
	}

	for _, b := range pending {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			res.SyncedBuckets = int(synced.Load())
			res.FailedBuckets = int(failed.Load())
			res.FeaturesSaved = int(saved.Load())
			return res, ctx.Err()
		case jobs <- b:
		}
	}
	close(jobs)
	wg.Wait()

	res.SyncedBuckets = int(synced.Load())
	res.FailedBuckets = int(failed.Load())
	res.FeaturesSaved = int(saved.Load())
	return res, nil
}

func (s *Service) syncBucket(ctx context.Context, llm *domain.LLMConfig, b bucket) (int, error) {
	// 过滤 copied_import（复制/导入/批量清理），不参与功能归并。
	eligible := make([]store.FeatureSourceReview, 0, len(b.reviews))
	byID := make(map[int64]store.FeatureSourceReview, len(b.reviews))
	for _, r := range b.reviews {
		st := parseReviewStats(r.Stats)
		if st.ChangeOrigin == "copied_import" {
			continue
		}
		eligible = append(eligible, r)
		byID[r.ReviewID] = r
	}
	if len(eligible) == 0 {
		if err := s.store.ReplaceAuthorPeriodFeatures(ctx, b.author, b.period, b.sourceSig, nil); err != nil {
			return 0, err
		}
		return 0, nil
	}

	prompt := buildBucketPrompt(b.author, b.period, eligible)
	rawReply, err := s.callLLM(ctx, llm, prompt)
	if err != nil {
		return 0, err
	}
	parsed, err := parseMergedFeatures(rawReply)
	if err != nil {
		return 0, fmt.Errorf("parse llm response: %w", err)
	}

	items := make([]store.AuthorFeature, 0, len(parsed))
	for _, f := range parsed {
		title := strings.TrimSpace(f.Title)
		if title == "" {
			continue
		}
		// 仅保留当前桶内合法的 review_id 并反查涉及的仓库与时间区间。
		seenRev := make(map[int64]bool, len(f.ReviewIDs))
		var validIDs []int64
		repoIDSet := make(map[int64]bool)
		repoNameSet := make(map[string]bool)
		var firstAt, lastAt time.Time
		for _, rid := range f.ReviewIDs {
			if seenRev[rid] {
				continue
			}
			rv, ok := byID[rid]
			if !ok {
				continue
			}
			seenRev[rid] = true
			validIDs = append(validIDs, rid)
			repoIDSet[rv.RepoID] = true
			if rv.RepoName != "" {
				repoNameSet[rv.RepoName] = true
			}
			if firstAt.IsZero() || rv.FinishedAt.Before(firstAt) {
				firstAt = rv.FinishedAt
			}
			if lastAt.IsZero() || rv.FinishedAt.After(lastAt) {
				lastAt = rv.FinishedAt
			}
		}
		if len(validIDs) == 0 {
			// LLM 未给出桶内有效 review_id 时跳过，防止无法按仓库/时间过滤的幽灵记录。
			continue
		}
		sort.Slice(validIDs, func(i, j int) bool { return validIDs[i] < validIDs[j] })
		items = append(items, store.AuthorFeature{
			Author:    b.author,
			Period:    b.period,
			Title:     title,
			Detail:    strings.TrimSpace(f.Detail),
			RepoIDs:   formatIntIDSet(repoIDSet),
			RepoNames: formatStringSet(repoNameSet),
			ReviewIDs: joinInt64s(validIDs),
			FirstAt:   firstAt,
			LastAt:    lastAt,
		})
	}

	if err := s.store.ReplaceAuthorPeriodFeatures(ctx, b.author, b.period, b.sourceSig, items); err != nil {
		return 0, err
	}
	return len(items), nil
}

type chatRequest struct {
	Model       string        `json:"model"`
	Temperature float64       `json:"temperature"`
	Messages    []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (s *Service) callLLM(ctx context.Context, llm *domain.LLMConfig, userPrompt string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(llm.BaseURL), "/")
	endpoint := base + "/chat/completions"
	body, err := json.Marshal(chatRequest{
		Model:       llm.Model,
		Temperature: 0.1,
		Messages: []chatMessage{
			{Role: "system", Content: mergeSystemPrompt},
			{Role: "user", Content: userPrompt},
		},
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if llm.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+llm.APIKey)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("llm http %d: %s", resp.StatusCode, truncateRunes(string(raw), 300))
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", fmt.Errorf("decode chat response: %w", err)
	}
	if cr.Error != nil && cr.Error.Message != "" {
		return "", fmt.Errorf("llm error: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("llm returned empty choices")
	}
	return cr.Choices[0].Message.Content, nil
}

type mergedFeatureItem struct {
	Title     string  `json:"title"`
	Detail    string  `json:"detail"`
	ReviewIDs []int64 `json:"review_ids"`
}

func parseMergedFeatures(raw string) ([]mergedFeatureItem, error) {
	s := strings.TrimSpace(raw)
	// 去除可能的 ```json ... ``` 包裹
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return nil, fmt.Errorf("no JSON object found in response: %s", truncateRunes(raw, 200))
	}
	jsonText := s[start : end+1]

	var wrapper struct {
		Features []mergedFeatureItem `json:"features"`
	}
	if err := json.Unmarshal([]byte(jsonText), &wrapper); err != nil {
		return nil, fmt.Errorf("invalid JSON %s: %w", truncateRunes(jsonText, 200), err)
	}
	return wrapper.Features, nil
}

func groupIntoBuckets(reviews []store.FeatureSourceReview) []bucket {
	type key struct {
		author string
		period string
	}
	m := make(map[key]*bucket)
	for _, r := range reviews {
		author := strings.ToLower(strings.TrimSpace(r.Author))
		if author == "" {
			continue
		}
		period := isoWeekMonday(r.FinishedAt)
		k := key{author: author, period: period}
		b, ok := m[k]
		if !ok {
			b = &bucket{author: author, period: period}
			m[k] = b
		}
		b.reviews = append(b.reviews, r)
	}
	out := make([]bucket, 0, len(m))
	for _, b := range m {
		var maxID int64
		for _, r := range b.reviews {
			if r.ReviewID > maxID {
				maxID = r.ReviewID
			}
		}
		b.sourceSig = fmt.Sprintf("%d:%d", len(b.reviews), maxID)
		out = append(out, *b)
	}
	return out
}

func isoWeekMonday(t time.Time) string {
	u := t.UTC()
	wd := int(u.Weekday())
	if wd == 0 {
		wd = 7 // Sunday -> 7
	}
	monday := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(wd - 1))
	return monday.Format("2006-01-02")
}

func buildBucketPrompt(author, period string, reviews []store.FeatureSourceReview) string {
	selected := reviews
	if len(selected) > maxReviewsPerBucket {
		// 超出上限时优先保留代码变动较大的提交，避免上下文溢出。
		cp := make([]store.FeatureSourceReview, len(reviews))
		copy(cp, reviews)
		sort.Slice(cp, func(i, j int) bool {
			return (cp[i].Additions + cp[i].Deletions) > (cp[j].Additions + cp[j].Deletions)
		})
		selected = cp[:maxReviewsPerBucket]
		sort.Slice(selected, func(i, j int) bool {
			if !selected[i].FinishedAt.Equal(selected[j].FinishedAt) {
				return selected[i].FinishedAt.Before(selected[j].FinishedAt)
			}
			return selected[i].ReviewID < selected[j].ReviewID
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "开发者：%s\n周期（ISO 周起点）：%s\n共 %d 条审查记录：\n\n", author, period, len(selected))
	for _, r := range selected {
		st := parseReviewStats(r.Stats)
		var parts []string
		if subj := strings.TrimSpace(st.CommitSubject); subj != "" {
			parts = append(parts, subj)
		}
		if len(st.Features) > 0 {
			titles := make([]string, 0, len(st.Features))
			for _, f := range st.Features {
				if t := strings.TrimSpace(f.Title); t != "" {
					titles = append(titles, t)
				}
			}
			if len(titles) > 0 {
				parts = append(parts, "初标:"+strings.Join(titles, "；"))
			}
		}
		if fs := firstSentence(r.Summary); fs != "" {
			parts = append(parts, fs)
		}
		desc := truncateRunes(strings.Join(parts, " | "), maxLineRunes)
		fmt.Fprintf(&b, "[#%d | %s | %s | +%d/-%d] %s\n",
			r.ReviewID, r.RepoName, r.FinishedAt.Format("2006-01-02"), r.Additions, r.Deletions, desc)
	}
	return b.String()
}

func parseReviewStats(raw string) reviewStats {
	if raw == "" || !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return reviewStats{}
	}
	var st reviewStats
	_ = json.Unmarshal([]byte(raw), &st)
	return st
}

func firstSentence(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if s == "" {
		return ""
	}
	for _, sep := range []string{"。", "！", "!", "；", ";"} {
		if idx := strings.Index(s, sep); idx > 0 {
			return s[:idx+len(sep)]
		}
	}
	return s
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

func formatIntIDSet(set map[int64]bool) string {
	if len(set) == 0 {
		return ""
	}
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return "," + strings.Join(parts, ",") + ","
}

func formatStringSet(set map[string]bool) string {
	if len(set) == 0 {
		return ""
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func joinInt64s(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}
