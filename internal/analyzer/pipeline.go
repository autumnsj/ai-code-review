// Package analyzer 编排代码审查流程：拉取代码、调用 Pi Agent、解析报告、落库。
package analyzer

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/store"
)

// newPublicToken 生成 32 字节随机、URL 安全的公开报告 token（crypto/rand）。
func newPublicToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// PiAgent 抽象对 Pi Agent CLI 的调用，便于测试与替换。
type PiAgent interface {
	// Run 在工作目录执行审查，返回结构化报告。
	Run(ctx context.Context, in PiAgentInput) (*PiAgentReport, error)
}

// PiAgentInput 是传给 Pi Agent 的任务输入（序列化为 spec JSON）。
type PiAgentInput struct {
	RepoID      int64             `json:"repo_id"`
	CloneURL    string            `json:"clone_url"`
	AccessToken string            `json:"access_token,omitempty"`
	// SSHPrivateKey 是 SSH 凭据的私钥 PEM。不写入 input.json（json:"-"），
	// 由 CLI 写入仅当前用户可读的临时 key 文件后通过 GIT_SSH_COMMAND 注入给 git。
	SSHPrivateKey string          `json:"-"`
	CommitSHA     string          `json:"commit_sha"`
	BaseSHA       string          `json:"base_sha,omitempty"`
	TargetRef     string          `json:"target_ref,omitempty"`
	SourceRef     string          `json:"source_ref,omitempty"`
	PR            *PRInfo         `json:"pr,omitempty"`
	Config        *ReviewConfig   `json:"config,omitempty"`
	LLM           *domain.LLMConfig `json:"llm,omitempty"`
	// ReviewedCommits 是该仓库最近已审/在审的 commit_sha 列表，
	// 供 pi-agent 跳过「被合并分支已审查」的纯合并提交。
	ReviewedCommits []string `json:"reviewed_commits,omitempty"`
}

type PRInfo struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Author string `json:"author"`
}

// ReviewConfig 传给 Pi Agent 的审查配置（随 input.json）。
type ReviewConfig struct {
	Dimensions   []domain.DimensionSpec `json:"dimensions,omitempty"`
	IgnorePaths  []string               `json:"ignore_paths,omitempty"`
	CustomPrompt string                 `json:"custom_prompt,omitempty"`
	// Limits 是后台可配的审查范围/时长护栏（N 天窗口、文件数上限、墙钟超时）。
	Limits domain.ReviewLimits `json:"limits"`
}

// PiAgentReport 是 Pi Agent 输出的标准报告结构（JSON）。
type PiAgentReport struct {
	Summary     string            `json:"summary"`
	Dimensions  map[string]Dimension `json:"dimensions"`
	Findings    []ReportFinding   `json:"findings"`
	Strengths   []string          `json:"strengths,omitempty"`
	Risks       []string          `json:"risks,omitempty"`
	Stats       ReportStats       `json:"stats"`
	TokensUsed  int               `json:"tokens_used,omitempty"`
	Truncated   bool              `json:"truncated,omitempty"`
	// CommitAuthor 是被审 commit 的真正作者（取自 git 元数据），
	// 覆盖创建 review 时写入的 pusher/触发者，确保评分归属到写代码的人。
	CommitAuthor CommitAuthor `json:"commit_author"`
	// Participants 是 base..head 区间内的所有提交作者（去重）。
	Participants []CommitAuthor `json:"participants,omitempty"`
	// AuthorStats 按 email 汇总每位作者在区间内的增删行与改动文件数。
	AuthorStats map[string]AuthorDiffStat `json:"author_stats,omitempty"`
	// Features 是 AI 看代码后判断的「本次实际完成的功能/工作项」，平台据此按人统计功能数。
	Features []ReportFeature `json:"features,omitempty"`
	// Skipped 为 true 表示 pi-agent 判定无需重复审查（如被合并分支已审过的纯合并提交）。
	Skipped    bool   `json:"skipped,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	// 合并提交带入的被合并分支提交 SHA 与兜底标题（用于复用已审 features 展示，不计入完成功能数）。
	MergedCommits  []string `json:"merged_commits,omitempty"`
	MergedSubjects []string `json:"merged_subjects,omitempty"`
}

// CommitAuthor git commit 元数据中的作者。
type CommitAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// AuthorDiffStat 某位作者在审查区间内的改动量。
type AuthorDiffStat struct {
	Additions    int `json:"additions"`
	Deletions    int `json:"deletions"`
	FilesChanged int `json:"files_changed"`
}

// ReportFeature AI 看代码判断出的一个「完成功能/工作项」。
// Author 为 AI 标注的主要实现者 email（可空，空则归属被审 commit 的作者）。
type ReportFeature struct {
	Kind   string `json:"kind,omitempty"` // add | modify | fix | refactor
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Author string `json:"author,omitempty"`
}

type Dimension struct {
	Score     int    `json:"score"`
	Rationale string `json:"rationale"`
}

type ReportFinding struct {
	RuleID     string `json:"rule_id"`
	Severity   string `json:"severity"`
	Category   string `json:"category"`
	FilePath   string `json:"file_path"`
	Line       int    `json:"line"`
	LineEnd    int    `json:"line_end,omitempty"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	Snippet    string `json:"snippet,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
	Confidence string `json:"confidence,omitempty"`
	Source     string `json:"source,omitempty"` // static | llm
	// Author 是 pi-agent 用 git blame 定位到的行作者 email（小写）；空表示无法归属。
	Author     string `json:"author,omitempty"`
	AuthorName string `json:"author_name,omitempty"`
}

type ReportStats struct {
	FilesChanged int `json:"files_changed"`
	Additions    int `json:"additions"`
	Deletions    int `json:"deletions"`
	// 实际审查的提交区间（base 可能被 N 天窗口/文件抽样收窄）。
	RangeBase     string `json:"range_base,omitempty"`
	RangeStartAt  string `json:"range_start_at,omitempty"`
	RangeEndAt    string `json:"range_end_at,omitempty"`
	WindowDays    int    `json:"window_days,omitempty"`
	RangeNarrowed bool   `json:"range_narrowed,omitempty"`
	// CommitSubject 是 head 提交标题（commit message 首行），供工作日报在无 PR 标题时描述功能。
	CommitSubject string `json:"commit_subject,omitempty"`
	// 文件数抽样：超过上限时只把最近改动的一批交给 AI。
	MaxFiles      int  `json:"max_files,omitempty"`
	FilesLimited  bool `json:"files_limited,omitempty"`
	ReviewedFiles int  `json:"reviewed_files,omitempty"`
	OmittedFiles  int  `json:"omitted_files,omitempty"`
	// 是否因墙钟超时被强制收束。
	TimedOut bool `json:"timed_out,omitempty"`
	// 代码来源判定：new_code（正常新写）| copied_import（复制/导入项目，不计入作者行数）| mixed（仅统计自写文件）。
	ChangeOrigin       string `json:"change_origin,omitempty"`
	ChangeOriginReason string `json:"change_origin_reason,omitempty"`
	// 本次审查区间是否包含合并提交（含纯合并与混合推送）。
	IsMerge bool `json:"is_merge,omitempty"`
	// 被合并分支带入的功能标题（仅作展示，不计入完成功能数/日报功能清单）。
	MergedFeatures []string `json:"merged_features,omitempty"`
}

// Notifier 审查完成后推送通知。成功时按作者逐条发送（NotifyAuthorReview），
// 失败时发一条整体失败通知（NotifyReview）。
type Notifier interface {
	NotifyReview(ctx context.Context, r *domain.Review, findings []*domain.Finding)
	NotifyAuthorReview(ctx context.Context, r *domain.Review)
}

// Pipeline 持有审查执行所需依赖。
type Pipeline struct {
	store    *store.Store
	agent    PiAgent
	log      *zap.Logger
	dataDir  string
	notifier Notifier
}

func NewPipeline(st *store.Store, agent PiAgent, log *zap.Logger, dataDir string) *Pipeline {
	return &Pipeline{store: st, agent: agent, log: log, dataDir: dataDir}
}

// SetNotifier 注入通知器（避免循环依赖）。
func (p *Pipeline) SetNotifier(n Notifier) {
	p.notifier = n
}

// HandleJob 实现 queue.Handler，处理 review 类型任务。
func (p *Pipeline) HandleJob(ctx context.Context, job *domain.Job) error {
	var payload domain.ReviewPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		return fmt.Errorf("parse payload: %w", err)
	}
	reviewID := payload.ReviewID
	if reviewID == 0 {
		return fmt.Errorf("payload missing review_id")
	}

	if err := p.store.SetReviewStatus(ctx, reviewID, "running"); err != nil {
		return fmt.Errorf("set running: %w", err)
	}

	// 把子进程逐行输出落库到 review_logs，供前端实时轮询查看进度。
	logLine := func(line string) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return
		}
		_ = p.store.AppendReviewLog(ctx, reviewID, levelFor(line), line)
	}
	ctx = withLogSink(ctx, logLine)
	shortSHA := payload.CommitSHA
	if len(shortSHA) > 10 {
		shortSHA = shortSHA[:10]
	}
	attempt := ""
	if job.MaxAttempts > 1 {
		attempt = fmt.Sprintf("（第 %d/%d 次尝试）", job.Attempts+1, job.MaxAttempts)
	}
	logLine(fmt.Sprintf("[review] 开始审查 commit %s%s", shortSHA, attempt))

	report, specs, runErr := p.run(ctx, payload)
	if runErr != nil {
		logLine("[review] 审查失败：" + runErr.Error())
		_ = p.store.FinishReview(ctx, reviewID, store.FinishReviewParams{
			Status: "failed",
			Error:  runErr.Error(),
		})
		// 队列会按 max_attempts 自动重试并退避；仅在最后一次尝试失败时通知，
		// 否则同一次逻辑失败会推送多条失败通知。
		if job.MaxAttempts == 0 || job.Attempts >= job.MaxAttempts {
			p.notifyFailure(ctx, reviewID)
		}
		return runErr
	}

	if report.Skipped {
		reason := strings.TrimSpace(report.SkipReason)
		if reason == "" {
			reason = strings.TrimSpace(report.Summary)
		}
		if reason == "" {
			reason = "纯合并提交，跳过重复审查"
		}
		statsJSON, _ := json.Marshal(report.Stats)
		author := strings.ToLower(strings.TrimSpace(report.CommitAuthor.Email))
		if err := p.store.FinishReview(ctx, reviewID, store.FinishReviewParams{
			Status:          "skipped",
			Author:          author,
			Summary:         reason,
			ScoreDimensions: "{}",
			Stats:           string(statsJSON),
			Additions:       0,
			Deletions:       0,
			FilesChanged:    0,
		}); err != nil {
			logLine("[review] 更新跳过状态失败：" + err.Error())
			return fmt.Errorf("finish skipped review: %w", err)
		}
		logLine("[review] 已跳过重复合并审查：" + reason)
		return nil
	}

	if err := p.persist(ctx, reviewID, payload.RepoID, specs, report); err != nil {
		logLine("[review] 结果落库失败：" + err.Error())
		return fmt.Errorf("persist report: %w", err)
	}
	logLine(fmt.Sprintf("[review] 审查完成，综合评分 %d，发现 %d 个问题",
		Score(report.Dimensions, specs, report.Findings), len(report.Findings)))
	p.notifySuccess(ctx, reviewID)
	return nil
}

func (p *Pipeline) run(ctx context.Context, payload domain.ReviewPayload) (*PiAgentReport, []domain.DimensionSpec, error) {
	repo, err := p.store.GetRepoByID(ctx, payload.RepoID)
	if err != nil {
		return nil, nil, err
	}
	var settings domain.LLMSettings
	if err := p.store.GetSetting(ctx, "llm", &settings); err != nil && !store.IsSettingNotFound(err) {
		return nil, nil, fmt.Errorf("load llm settings: %w", err)
	}
	llm, ok := settings.Default()
	if !ok {
		return nil, nil, fmt.Errorf("未配置默认模型：请在「设置 → AI 模型」中添加并选择一个默认模型")
	}

	// 读取全局打分维度（缺省用内置默认），随 input.json 传给 Pi Agent。
	var specs []domain.DimensionSpec
	if err := p.store.GetSetting(ctx, "score_dimensions", &specs); err != nil && !store.IsSettingNotFound(err) {
		return nil, nil, fmt.Errorf("load dimensions: %w", err)
	}
	if len(specs) == 0 {
		specs = domain.DefaultDimensions()
	}

	// 读取审查范围/时长护栏（缺省用内置默认），随 input 传给 Pi Agent。
	var limits domain.ReviewLimits
	if err := p.store.GetSetting(ctx, "review_limits", &limits); err != nil && !store.IsSettingNotFound(err) {
		return nil, nil, fmt.Errorf("load review_limits: %w", err)
	}
	limits = limits.Normalize()

	in := PiAgentInput{
		RepoID:      payload.RepoID,
		CloneURL:    repo.CloneURL,
		AccessToken: repo.AccessToken,
		CommitSHA:   payload.CommitSHA,
		BaseSHA:     payload.BaseSHA,
		TargetRef:   payload.TargetRef,
		SourceRef:   payload.SourceRef,
		LLM:         llm,
		Config: &ReviewConfig{
			Dimensions: specs,
			Limits:     limits,
		},
	}
	// 绑定了可复用凭据时，按类型覆盖内联 token 或注入 SSH 私钥。
	if repo.CredentialID > 0 {
		cred, err := p.store.GetCredential(ctx, repo.CredentialID)
		if err != nil {
			return nil, nil, fmt.Errorf("加载仓库凭据失败: %w", err)
		}
		switch cred.Type {
		case domain.CredentialHTTPSToken:
			in.AccessToken = cred.Secret
		case domain.CredentialSSH:
			in.SSHPrivateKey = cred.Secret
		}
	}
	if payload.PRNumber > 0 {
		in.PR = &PRInfo{
			Number: payload.PRNumber, Title: payload.PRTitle, URL: payload.PRURL, Author: payload.Author,
		}
	}
	if shas, err := p.store.ListReviewedCommitSHAs(ctx, repo.ID, 500); err != nil {
		p.log.Warn("load reviewed commits", zap.Error(err), zap.Int64("repo_id", repo.ID))
	} else {
		in.ReviewedCommits = shas
	}
	report, err := p.agent.Run(ctx, in)
	return report, specs, err
}

// notifySuccess 审查成功后按作者逐条发送通知。
func (p *Pipeline) notifySuccess(ctx context.Context, reviewID int64) {
	if p.notifier == nil {
		return
	}
	rv, err := p.store.GetReview(ctx, reviewID)
	if err != nil {
		p.log.Warn("notify: load review", zap.Error(err))
		return
	}
	p.notifier.NotifyAuthorReview(ctx, rv)
}

// notifyFailure 审查失败后发送一条整体失败通知（不按作者拆分）。
func (p *Pipeline) notifyFailure(ctx context.Context, reviewID int64) {
	if p.notifier == nil {
		return
	}
	rv, err := p.store.GetReview(ctx, reviewID)
	if err != nil {
		p.log.Warn("notify: load review", zap.Error(err))
		return
	}
	p.notifier.NotifyReview(ctx, rv, nil)
}

func (p *Pipeline) persist(ctx context.Context, reviewID, repoID int64, specs []domain.DimensionSpec, r *PiAgentReport) error {
	if r.Stats.IsMerge && (len(r.MergedCommits) > 0 || len(r.MergedSubjects) > 0) {
		seen := map[string]struct{}{}
		merged := make([]string, 0, 5)
		addTitle := func(raw string) {
			t := strings.TrimSpace(raw)
			if t == "" || len(merged) >= 5 {
				return
			}
			if _, ok := seen[t]; ok {
				return
			}
			seen[t] = struct{}{}
			merged = append(merged, t)
		}
		if statsList, err := p.store.ListReviewStatsByCommitSHAs(ctx, repoID, r.MergedCommits); err != nil {
			p.log.Warn("persist: load merged review stats", zap.Error(err))
		} else {
			for _, stJSON := range statsList {
				var st struct {
					Features []ReportFeature `json:"features"`
				}
				if json.Unmarshal([]byte(stJSON), &st) != nil {
					continue
				}
				for _, f := range st.Features {
					addTitle(f.Title)
				}
				if len(merged) >= 5 {
					break
				}
			}
		}
		if len(merged) == 0 {
			for _, sub := range r.MergedSubjects {
				addTitle(sub)
			}
		}
		r.Stats.MergedFeatures = merged
	}

	total := Score(r.Dimensions, specs, r.Findings)
	// stats JSON 内嵌 AI 判断的功能清单，供工作日报/功能数统计读取（reviews.stats 原样落库）。
	statsJSON, _ := json.Marshal(struct {
		ReportStats
		Features []ReportFeature `json:"features,omitempty"`
	}{ReportStats: r.Stats, Features: r.Features})

	// 组装带展示名的维度评分（落库 score_dimensions，使报告自包含）。
	labelByKey := make(map[string]string, len(specs))
	for _, s := range specs {
		labelByKey[s.Key] = s.Label
	}
	dimScores := make(map[string]domain.DimensionScore, len(r.Dimensions))
	for key, d := range r.Dimensions {
		label := labelByKey[key]
		if label == "" {
			label = key
		}
		dimScores[key] = domain.DimensionScore{Score: d.Score, Label: label, Rationale: d.Rationale}
	}
	dimJSON, _ := json.Marshal(dimScores)

	// 作者归属：用被审 commit 的 git 作者覆盖创建时写入的 pusher/触发者。
	// 以 email 作为稳定唯一键（便于按人聚合与成员备注映射），email 缺失回退 name。
	// 统一小写：participants/findings 的归属键都已小写，JOIN 成员备注时大小写不一致会漏匹配。
	author := strings.ToLower(strings.TrimSpace(r.CommitAuthor.Email))
	if author == "" {
		author = strings.ToLower(strings.TrimSpace(r.CommitAuthor.Name))
	}

	// 旧四维列在命中默认维度时回填，保持既有统计/UI 兼容。
	var arch, qual, sec, maint int
	if d, ok := r.Dimensions["architecture"]; ok {
		arch = d.Score
	}
	if d, ok := r.Dimensions["quality"]; ok {
		qual = d.Score
	}
	if d, ok := r.Dimensions["security"]; ok {
		sec = d.Score
	}
	if d, ok := r.Dimensions["maintainability"]; ok {
		maint = d.Score
	}

	if err := p.store.FinishReview(ctx, reviewID, store.FinishReviewParams{
		Status:          "succeeded",
		Author:          author,
		Summary:         r.Summary,
		ScoreTotal:      total,
		ScoreArch:       arch,
		ScoreQuality:    qual,
		ScoreSecurity:   sec,
		ScoreMaint:      maint,
		ScoreDimensions: string(dimJSON),
		Stats:           string(statsJSON),
		DiffTruncated:   r.Truncated,
		TokensUsed:      r.TokensUsed,
		Additions:       r.Stats.Additions,
		Deletions:       r.Stats.Deletions,
		FilesChanged:    r.Stats.FilesChanged,
	}); err != nil {
		return err
	}

	// findings 带上 pi-agent 用 git blame 归属的作者 email（已小写）。
	findings := make([]*domain.Finding, 0, len(r.Findings))
	for _, f := range r.Findings {
		source := f.Source
		if source == "" {
			source = "llm"
		}
		lineEnd := f.LineEnd
		if lineEnd == 0 {
			lineEnd = f.Line
		}
		findings = append(findings, &domain.Finding{
			Source:     source,
			RuleID:     f.RuleID,
			Severity:   normalizeSeverity(f.Severity),
			Category:   f.Category,
			FilePath:   f.FilePath,
			LineStart:  f.Line,
			LineEnd:    lineEnd,
			Title:      f.Title,
			Message:    f.Message,
			Snippet:    f.Snippet,
			Suggestion: f.Suggestion,
			Confidence: f.Confidence,
			Author:     strings.ToLower(strings.TrimSpace(f.Author)),
		})
	}
	if err := p.store.InsertFindings(ctx, reviewID, findings); err != nil {
		return err
	}

	// 多作者拆分：为 base..head 区间内的每位参与者生成独立报告与评分。
	// blame 到区间外旧作者的 finding 只保留在全量报告里，不归入任何参与者。
	return p.persistAuthorReports(ctx, reviewID, specs, labelByKey, r, findings)
}

// persistAuthorReports 按参与者把 findings 分组，每位作者计算独立评分并写入
// review_author_reports；重新审查时先清空旧报告。通知以作者为单位逐条发送。
func (p *Pipeline) persistAuthorReports(
	ctx context.Context, reviewID int64, specs []domain.DimensionSpec,
	labelByKey map[string]string, r *PiAgentReport, findings []*domain.Finding,
) error {
	if err := p.store.DeleteAuthorReports(ctx, reviewID); err != nil {
		return err
	}

	// 参与者集合（email 小写）。blame 作者不在其中的 finding 不拆给任何人。
	participants := make(map[string]string, len(r.Participants)) // email -> name
	for _, pa := range r.Participants {
		email := strings.ToLower(strings.TrimSpace(pa.Email))
		if email == "" {
			continue
		}
		if _, ok := participants[email]; !ok {
			participants[email] = pa.Name
		}
	}
	if len(participants) == 0 {
		return nil // 区间读不到参与者（浅克隆等），跳过拆分，全量报告仍可用。
	}

	// 按作者分桶 findings。
	byAuthor := make(map[string][]*domain.Finding, len(participants))
	for _, f := range findings {
		if f.Author == "" {
			continue
		}
		if _, ok := participants[f.Author]; !ok {
			continue // 区间外旧代码作者，不归属本次参与者
		}
		byAuthor[f.Author] = append(byAuthor[f.Author], f)
	}

	// AI 判断的功能数按作者归集：AI 标注了 author 就归该作者（须是本次参与者），
	// 未标注则归被审 commit 的作者；统计不到参与者的功能丢弃。
	featureCount := make(map[string]int, len(participants))
	fallbackAuthor := strings.ToLower(strings.TrimSpace(r.CommitAuthor.Email))
	for _, f := range r.Features {
		key := strings.ToLower(strings.TrimSpace(f.Author))
		if key == "" {
			key = fallbackAuthor
		}
		if key == "" {
			continue
		}
		if _, ok := participants[key]; !ok {
			// AI 标注的作者不在本次参与者区间内（可能误判），回退给 commit 作者。
			key = fallbackAuthor
		}
		if key != "" {
			if _, ok := participants[key]; ok {
				featureCount[key]++
			}
		}
	}

	// 稳定顺序：按 email 排序，便于测试与通知顺序一致。
	emails := make([]string, 0, len(participants))
	for e := range participants {
		emails = append(emails, e)
	}
	sort.Strings(emails)

	for _, email := range emails {
		authorFindings := byAuthor[email]
		// 把 domain.Finding 转回 scorer 需要的 ReportFinding 视图，复用评分逻辑。
		rf := make([]ReportFinding, 0, len(authorFindings))
		var counts [5]int // critical,high,medium,low,info
		for _, f := range authorFindings {
			rf = append(rf, ReportFinding{
				Severity: f.Severity, Category: f.Category,
			})
			switch f.Severity {
			case "critical":
				counts[0]++
			case "high":
				counts[1]++
			case "medium":
				counts[2]++
			case "low":
				counts[3]++
			default:
				counts[4]++
			}
		}

		scoreTotal := Score(r.Dimensions, specs, rf)
		// 维度扣分后的得分（与 scorer 内部一致地展示四维），这里用全量 dims 作基线，
		// 再扣减该作者问题，得到该作者各维度分。
		dimScores := authorDimensionScores(r.Dimensions, specs, rf, labelByKey)
		dimJSON, _ := json.Marshal(dimScores)

		var arch, qual, sec, maint int
		if d, ok := dimScores["architecture"]; ok {
			arch = d.Score
		}
		if d, ok := dimScores["quality"]; ok {
			qual = d.Score
		}
		if d, ok := dimScores["security"]; ok {
			sec = d.Score
		}
		if d, ok := dimScores["maintainability"]; ok {
			maint = d.Score
		}

		st := r.AuthorStats[email]
		if err := p.store.UpsertAuthorReport(ctx, store.UpsertAuthorReportParams{
			ReviewID:        reviewID,
			Author:          email,
			AuthorName:      participants[email],
			PublicToken:     newPublicToken(),
			Summary:         r.Summary,
			ScoreTotal:      scoreTotal,
			ScoreArch:       arch,
			ScoreQuality:    qual,
			ScoreSecurity:   sec,
			ScoreMaint:      maint,
			ScoreDimensions: string(dimJSON),
			FindingsCount:   len(authorFindings),
			CriticalCount:   counts[0],
			HighCount:       counts[1],
			MediumCount:     counts[2],
			LowCount:        counts[3],
			InfoCount:       counts[4],
			Additions:       st.Additions,
			Deletions:       st.Deletions,
			FilesChanged:    st.FilesChanged,
			FeatureCount:    featureCount[email],
		}); err != nil {
			return err
		}
	}
	return nil
}

// authorDimensionScores 在 agent 给出的整体维度原始分基础上，只对某作者的 findings
// 扣分，得到该作者的维度评分（与 scorer.Score 的扣分项保持一致）。
func authorDimensionScores(dims map[string]Dimension, specs []domain.DimensionSpec, findings []ReportFinding, labelByKey map[string]string) map[string]domain.DimensionScore {
	scores := make(map[string]int, len(specs))
	for _, s := range specs {
		if d, ok := dims[s.Key]; ok {
			scores[s.Key] = d.Score
		}
	}
	for _, f := range findings {
		if _, ok := scores[f.Category]; !ok {
			continue
		}
		switch f.Severity {
		case "critical":
			scores[f.Category] -= 20
			if f.Category != "security" {
				if _, ok := scores["security"]; ok {
					scores["security"] -= 10
				}
			}
		case "high":
			scores[f.Category] -= 10
		case "medium":
			scores[f.Category] -= 5
		case "low":
			scores[f.Category] -= 2
		}
	}
	out := make(map[string]domain.DimensionScore, len(scores))
	for key, v := range scores {
		label := labelByKey[key]
		if label == "" {
			label = key
		}
		out[key] = domain.DimensionScore{Score: clampScore(v), Label: label}
	}
	return out
}

func normalizeSeverity(s string) string {
	switch s {
	case "critical", "high", "medium", "low", "info":
		return s
	default:
		return "medium"
	}
}
