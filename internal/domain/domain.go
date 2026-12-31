// Package domain 定义纯领域模型，不依赖任何外部包。
package domain

import (
	"encoding/json"
	"strings"
	"time"
)

// Provider 表示 Git 平台类型。
type Provider string

const (
	ProviderGitHub Provider = "github"
	ProviderGitLab Provider = "gitlab"
	ProviderGitee  Provider = "gitee"
	ProviderCoding Provider = "coding"
	ProviderGitea  Provider = "gitea"
)

// Repo 是一个被接入审查的代码仓库。
type Repo struct {
	ID            int64     `json:"id"`
	Provider      Provider  `json:"provider"`
	CloneURL      string    `json:"clone_url"`
	WebURL        string    `json:"web_url"`
	Name          string    `json:"name"`
	DefaultBranch string    `json:"default_branch"`
	AccessToken   string    `json:"access_token,omitempty"`  // 私有仓库 clone 凭证，不对外返回
	CredentialID  int64     `json:"credential_id,omitempty"` // 绑定的可复用凭据（credentials.id），0 表示未绑定
	HookToken     string    `json:"hook_token,omitempty"`    // hookUrl 路径段，创建/重置时返回
	HookSecret    string    `json:"hook_secret,omitempty"`   // 平台签名校验 secret，可选
	Status        string    `json:"status"`                  // active | disabled
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Credential 类型。
const (
	CredentialSSH        = "ssh"
	CredentialHTTPSToken = "https_token"
)

// Credential 是可跨仓库复用的 clone 凭据（SSH 密钥对或 HTTPS Token）。
type Credential struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Type        string     `json:"type"` // ssh | https_token
	Secret      string     `json:"-"`    // SSH 私钥 PEM / HTTPS Token，永不通过 API 返回
	PublicKey   string     `json:"public_key,omitempty"`
	Fingerprint string     `json:"fingerprint,omitempty"`
	Provider    string     `json:"provider,omitempty"`     // https_token 时：github|gitlab|gitee|gitea，用于平台 API
	APIBaseURL  string     `json:"api_base_url,omitempty"` // 自建实例 API 地址（如 Gitea/GH Enterprise/GitLab 自建）
	AutoSync    bool       `json:"auto_sync"`              // 是否自动发现并监控该账号下的仓库
	LastSyncAt  *time.Time `json:"last_sync_at,omitempty"` // 最近一次同步/发现时间
	SyncStatus  string     `json:"sync_status,omitempty"`  // 最近一次同步结果状态简报
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// Review 一次代码审查记录。
type Review struct {
	ID            int64     `json:"id"`
	RepoID        int64     `json:"repo_id"`
	RepoName      string    `json:"repo_name,omitempty"`
	PublicToken   string    `json:"public_token"`
	CommitSHA     string    `json:"commit_sha"`
	BaseSHA       string    `json:"base_sha,omitempty"`
	TargetRef     string    `json:"target_ref,omitempty"`
	SourceRef     string    `json:"source_ref,omitempty"`
	PRNumber      int       `json:"pr_number,omitempty"`
	PRTitle       string    `json:"pr_title,omitempty"`
	PRURL         string    `json:"pr_url,omitempty"`
	Author        string    `json:"author,omitempty"`
	EventType     string    `json:"event_type"` // push | pull_request | merge_request
	Status        string    `json:"status"`     // pending | running | succeeded | failed
	Summary       string    `json:"summary,omitempty"`
	ScoreTotal    int       `json:"score_total"`
	ScoreArch     int       `json:"score_arch"`
	ScoreQuality  int       `json:"score_quality"`
	ScoreSecurity int       `json:"score_security"`
	ScoreMaint    int       `json:"score_maint"`
	// ScoreDimensions 各维度评分（含展示名与评分理由），JSON 列。四维默认维度时同时回填上面四列。
	ScoreDimensions map[string]DimensionScore `json:"score_dimensions,omitempty"`
	Stats         string    `json:"stats,omitempty"` // JSON: files_changed, additions, deletions...
	DiffTruncated bool      `json:"diff_truncated"`
	Error         string    `json:"error,omitempty"`
	TokensUsed    int       `json:"tokens_used"`
	Additions     int       `json:"additions"`
	Deletions     int       `json:"deletions"`
	FilesChanged  int       `json:"files_changed"`
	TriggeredAt   time.Time `json:"triggered_at"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
}

// FeatureTitle 返回本次改动实现的功能标题，用于工作日报/功能台账：
// PR 标题 → head 提交标题（stats.commit_subject）→ 目标分支名。
func (r *Review) FeatureTitle() string {
	if t := strings.TrimSpace(r.PRTitle); t != "" {
		return t
	}
	if sub := commitSubject(r.Stats); sub != "" {
		return sub
	}
	return strings.TrimSpace(r.TargetRef)
}

// commitSubject 从 stats JSON 中取 head 提交标题（无 PR 时作为功能描述）。
func commitSubject(statsJSON string) string {
	if strings.TrimSpace(statsJSON) == "" {
		return ""
	}
	var st struct {
		CommitSubject string `json:"commit_subject"`
	}
	if err := json.Unmarshal([]byte(statsJSON), &st); err != nil {
		return ""
	}
	return strings.TrimSpace(st.CommitSubject)
}

// ReviewFeature AI 看代码判断出的一个「完成功能/工作项」（存于 reviews.stats.features）。
type ReviewFeature struct {
	Kind   string `json:"kind,omitempty"`   // add | modify | fix | refactor
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Author string `json:"author,omitempty"` // AI 标注的主要实现者 email，可空
}

// Features 从 stats JSON 中取 AI 判断的功能清单；老审查（无该字段）返回空，
// 调用方按一条审查一个功能回退。
func (r *Review) Features() []ReviewFeature {
	if strings.TrimSpace(r.Stats) == "" {
		return nil
	}
	var st struct {
		Features []ReviewFeature `json:"features"`
	}
	if err := json.Unmarshal([]byte(r.Stats), &st); err != nil {
		return nil
	}
	return st.Features
}

// IsMerge 判断本次审查区间是否包含合并提交（存放在 reviews.stats.is_merge）。
func (r *Review) IsMerge() bool {
	if strings.TrimSpace(r.Stats) == "" {
		return false
	}
	var st struct {
		IsMerge bool `json:"is_merge"`
	}
	if err := json.Unmarshal([]byte(r.Stats), &st); err != nil {
		return false
	}
	return st.IsMerge
}

// MergedFeatures 返回本次合并提交带入的功能标题（仅作展示，不计入完成功能数）。
func (r *Review) MergedFeatures() []string {
	if strings.TrimSpace(r.Stats) == "" {
		return nil
	}
	var st struct {
		MergedFeatures []string `json:"merged_features"`
	}
	if err := json.Unmarshal([]byte(r.Stats), &st); err != nil {
		return nil
	}
	return st.MergedFeatures
}

// ReviewAuthorReport 是一次审查中按作者（git blame 归属）拆分出的个人报告。
// 一次 base..head 审查可能涉及多位作者，每位作者一条独立记录，拥有自己的
// public_token、评分与问题计数，通知与公开报告均以作者为单位。
type ReviewAuthorReport struct {
	ID              int64                  `json:"id"`
	ReviewID        int64                  `json:"review_id"`
	Author          string                 `json:"author"` // email 稳定键
	AuthorName      string                 `json:"author_name"`
	PublicToken     string                 `json:"public_token"`
	RepoName        string                 `json:"repo_name,omitempty"`
	CommitSHA       string                 `json:"commit_sha,omitempty"`
	BaseSHA         string                 `json:"base_sha,omitempty"`
	TargetRef       string                 `json:"target_ref,omitempty"`
	Summary         string                 `json:"summary,omitempty"`
	ScoreTotal      int                    `json:"score_total"`
	ScoreArch       int                    `json:"score_arch"`
	ScoreQuality    int                    `json:"score_quality"`
	ScoreSecurity   int                    `json:"score_security"`
	ScoreMaint      int                    `json:"score_maint"`
	ScoreDimensions map[string]DimensionScore `json:"score_dimensions,omitempty"`
	FindingsCount   int                    `json:"findings_count"`
	CriticalCount   int                    `json:"critical_count"`
	HighCount       int                    `json:"high_count"`
	MediumCount     int                    `json:"medium_count"`
	LowCount        int                    `json:"low_count"`
	InfoCount       int                    `json:"info_count"`
	Additions       int                    `json:"additions"`
	Deletions       int                    `json:"deletions"`
	FilesChanged    int                    `json:"files_changed"`
	// FeatureCount 是 AI 看代码判断出的、归属该作者的功能/工作项数量（0 = 老数据，统计时按 1 回退）。
	FeatureCount    int                    `json:"feature_count"`
	TriggeredAt     time.Time              `json:"triggered_at"`
	FinishedAt      *time.Time             `json:"finished_at,omitempty"`
	// Stats 是所属 review 的 stats JSON 字符串（提交时间区间、窗口收窄、文件抽样等），
	// 供个人报告页展示；由 store JOIN reviews.stats 填充，前端自行 JSON.parse。
	Stats string `json:"stats,omitempty"`
}

// DimensionScore 单个维度的评分结果（落入 reviews.score_dimensions）。
type DimensionScore struct {
	Score     int    `json:"score"`
	Label     string `json:"label"`
	Rationale string `json:"rationale,omitempty"`
}

// DimensionSpec 一个打分维度的定义（settings.score_dimensions，全局一套）。
type DimensionSpec struct {
	Key         string  `json:"key"`                   // slug，[a-z0-9_]+，报告里的维度键
	Label       string  `json:"label"`                 // 展示名
	Description string  `json:"description,omitempty"` // 评分标准描述（喂给 LLM）
	Weight      float64 `json:"weight"`                // 权重，保存时归一化
}

// DefaultDimensions 返回内置默认打分维度（架构/质量/安全/可维护）。
func DefaultDimensions() []DimensionSpec {
	return []DimensionSpec{
		{Key: "architecture", Label: "架构", Weight: 0.2, Description: "代码结构、模块划分、耦合度、抽象与设计合理性。"},
		{Key: "quality", Label: "质量", Weight: 0.3, Description: "代码正确性、可读性、命名、重复、测试覆盖与边界处理。"},
		{Key: "security", Label: "安全", Weight: 0.3, Description: "注入、硬编码凭据、越权、敏感信息泄露、不安全依赖等安全风险。"},
		{Key: "maintainability", Label: "可维护性", Weight: 0.2, Description: "可扩展性、复杂度、注释文档、未来修改成本与技术债。"},
	}
}

// Author 是 git login 到真人的备注映射（成员管理）。
type Author struct {
	ID          int64     `json:"id"`
	GitLogin    string    `json:"git_login"`
	DisplayName string    `json:"display_name"`
	Team        string    `json:"team"`
	Note        string    `json:"note"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Finding 一条具体问题。
type Finding struct {
	ID         int64     `json:"id"`
	ReviewID   int64     `json:"review_id"`
	Source     string    `json:"source"` // static | llm
	RuleID     string    `json:"rule_id"`
	Severity   string    `json:"severity"` // critical | high | medium | low | info
	Category   string    `json:"category"` // security | quality | architecture | maintainability | style
	FilePath   string    `json:"file_path"`
	LineStart  int       `json:"line_start"`
	LineEnd    int       `json:"line_end"`
	Title      string    `json:"title"`
	Message    string    `json:"message"`
	Snippet    string    `json:"snippet,omitempty"`
	Suggestion string    `json:"suggestion,omitempty"`
	Confidence string    `json:"confidence,omitempty"` // high | medium | low
	// Author 是该问题所在行经 git blame 归属的提交者 email（小写）；空表示无法归属。
	Author     string    `json:"author,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Job 异步任务。
type Job struct {
	ID             int64     `json:"id"`
	Kind           string    `json:"kind"` // review
	Payload        string    `json:"payload"`
	Status         string    `json:"status"` // pending | running | succeeded | failed | dead
	LeaseOwner     string    `json:"lease_owner,omitempty"`
	LeaseUntil     *time.Time `json:"lease_until,omitempty"`
	Attempts       int       `json:"attempts"`
	MaxAttempts    int       `json:"max_attempts"`
	LastError      string    `json:"last_error,omitempty"`
	IdempotencyKey string    `json:"idempotency_key"`
	CreatedAt      time.Time `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	AvailableAt    time.Time `json:"available_at"`
}

// ReviewConfig 每仓库审查配置（各字段以 JSON 存储）。
type ReviewConfig struct {
	RepoID           int64    `json:"repo_id"`
	EnabledCheckers  []string `json:"enabled_checkers"`
	EnabledDimensions []string `json:"enabled_dimensions"`
	// Dimensions 是本次审查实际使用的维度定义（全局维度快照），随 input.json 传给 Pi Agent。
	Dimensions       []DimensionSpec `json:"dimensions,omitempty"`
	IgnorePaths      []string `json:"ignore_paths"`
	CustomPrompt     string   `json:"custom_prompt,omitempty"`
	ScoreWeights     map[string]float64 `json:"score_weights"`
	NotifyOn         []string `json:"notify_on"` // success | failure
	MinSeverity      string   `json:"min_severity"` // 通知里最低展示级别
	LLMModelOverride string   `json:"llm_model_override,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Notification 一条通知发送记录。
type Notification struct {
	ID           int64     `json:"id"`
	RepoID       int64     `json:"repo_id"`
	ReviewID     int64     `json:"review_id"`
	Channel      string    `json:"channel"` // wecom | feishu | dingtalk
	WebhookURL   string    `json:"webhook_url"`
	Secret       string    `json:"secret,omitempty"`
	Status       string    `json:"status"` // pending | sent | failed
	ResponseCode int       `json:"response_code,omitempty"`
	Error        string    `json:"error,omitempty"`
	SentAt       *time.Time `json:"sent_at,omitempty"`
}

// LLMConfig 传给 Pi Agent 的单个 LLM 连接配置（settings.llm 中某个 profile 选中后的形态）。
type LLMConfig struct {
	BaseURL       string  `json:"base_url"`
	APIKey        string  `json:"api_key"`
	Model         string  `json:"model"`
	Temperature   float64 `json:"temperature"`
	MaxTokens     int     `json:"max_tokens"`
	TimeoutSec    int     `json:"timeout_sec"`
	ContextWindow int     `json:"context_window"`
}

// LLMProfile 一个可配置的模型条目（UI 可配多个）。
type LLMProfile struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	BaseURL       string  `json:"base_url"`
	APIKey        string  `json:"api_key,omitempty"`
	Model         string  `json:"model"`
	Temperature   float64 `json:"temperature"`
	MaxTokens     int     `json:"max_tokens"`
	TimeoutSec    int     `json:"timeout_sec"`
	ContextWindow int     `json:"context_window"`
	Enabled       bool    `json:"enabled"`
}

// LLMSettings 多模型配置（settings.llm），DefaultID 指向当前使用的 profile。
type LLMSettings struct {
	Profiles  []LLMProfile `json:"profiles"`
	DefaultID string       `json:"default_id"`
}

// Default 返回当前选中模型对应的 LLMConfig；没有可用默认时返回 nil,false。
func (s LLMSettings) Default() (*LLMConfig, bool) {
	for _, p := range s.Profiles {
		if p.ID == s.DefaultID {
			return &LLMConfig{
				BaseURL:       p.BaseURL,
				APIKey:        p.APIKey,
				Model:         p.Model,
				Temperature:   p.Temperature,
				MaxTokens:     p.MaxTokens,
				TimeoutSec:    p.TimeoutSec,
				ContextWindow: p.ContextWindow,
			}, true
		}
	}
	return nil, false
}

// NotifierChannel 通知渠道配置。
type NotifierChannel struct {
	Type       string `json:"type"`        // wecom | feishu | dingtalk
	WebhookURL string `json:"webhook_url"`
	Secret     string `json:"secret,omitempty"`
	Enabled    bool   `json:"enabled"`
}

// ServerConfig 服务级设置（settings.server）。
type ServerConfig struct {
	AdminPasswordHash string `json:"admin_password_hash"`
	JWTSecret         string `json:"jwt_secret"`
	BaseURL           string `json:"base_url"`
}

// 审查范围/时长护栏的默认值（settings.review_limits 缺省时使用）。
const (
	DefaultReviewWindowDays = 5   // 只审距离 head 最近 N 天的提交
	DefaultReviewMaxFiles   = 40  // 超过则只把最近改动的一批交给 AI
	DefaultReviewTimeoutSec = 600 // 墙钟硬超时（秒），约 10 分钟
)

// ReviewLimits 审查范围与时长护栏（settings.review_limits，后台可配）。
// 零值会在 Normalize 时填默认值，因此调用方拿到的总是有效配置。
type ReviewLimits struct {
	WindowDays int `json:"window_days"`
	MaxFiles   int `json:"max_files"`
	TimeoutSec int `json:"timeout_sec"`
}

// Normalize 把零值/越界值修正为安全默认值，返回归一化后的副本。
func (l ReviewLimits) Normalize() ReviewLimits {
	if l.WindowDays <= 0 {
		l.WindowDays = DefaultReviewWindowDays
	}
	if l.MaxFiles < 0 {
		l.MaxFiles = 0
	}
	if l.MaxFiles == 0 {
		l.MaxFiles = DefaultReviewMaxFiles
	}
	if l.TimeoutSec < 60 {
		l.TimeoutSec = DefaultReviewTimeoutSec
	}
	return l
}

// 定时报告（日报/周报）默认值与配置（settings.report_schedules）。
const (
	DefaultReportSendAt  = "08:00" // 北京时间默认推送时间
	DefaultReportWeekday = 1      // 周报默认周一（1=周一…7=周日）
)

// ReportSchedule 单类定时报告（日报或周报）的调度配置。
type ReportSchedule struct {
	Enabled bool   `json:"enabled"`
	SendAt  string `json:"send_at"`  // "HH:MM"，按 Asia/Shanghai 解释
	Weekday int    `json:"weekday"`  // 仅周报用：1=周一…7=周日
}

// ReportScheduleConfig 日报/周报调度配置；零值经 Normalize 后总是有效。
type ReportScheduleConfig struct {
	Daily  ReportSchedule `json:"daily"`
	Weekly ReportSchedule `json:"weekly"`
}

// Normalize 修正缺失/越界值为安全默认，返回归一化副本。enabled 保持用户设置（默认关）。
func (c ReportScheduleConfig) Normalize() ReportScheduleConfig {
	fix := func(s ReportSchedule, weekday int) ReportSchedule {
		if !isValidHHMM(s.SendAt) {
			s.SendAt = DefaultReportSendAt
		}
		if s.Weekday < 1 || s.Weekday > 7 {
			s.Weekday = weekday
		}
		return s
	}
	c.Daily = fix(c.Daily, DefaultReportWeekday)
	c.Weekly = fix(c.Weekly, DefaultReportWeekday)
	return c
}

// Report 一条已发送的日报/周报（reports 表）。报告发送时落库，平台可回看；
// 预览不产生记录。JobID 关联 jobs 表，唯一约束保证 job 重试不重复落库。
type Report struct {
	ID          int64     `json:"id"`
	Kind        string    `json:"kind"`         // daily | weekly
	TriggerType string    `json:"trigger_type"` // scheduled | manual
	Author      string    `json:"author"`       // 个人报告的成员展示名；空串 = 团队简报/异常提醒
	PeriodStart time.Time `json:"period_start"`
	PeriodEnd   time.Time `json:"period_end"`
	Title       string    `json:"title"`
	Content     string    `json:"content,omitempty"` // 列表查询不填充
	PublicToken string    `json:"public_token,omitempty"`
	JobID       int64     `json:"job_id"`
	CreatedAt   time.Time `json:"created_at"`
}

// isValidHHMM 校验 "HH:MM"（24 小时制）。
func isValidHHMM(v string) bool {
	if len(v) != 5 || v[2] != ':' {
		return false
	}
	digit := func(b byte) (int, bool) {
		if b < '0' || b > '9' {
			return 0, false
		}
		return int(b - '0'), true
	}
	d0, ok0 := digit(v[0])
	d1, ok1 := digit(v[1])
	d3, ok3 := digit(v[3])
	d4, ok4 := digit(v[4])
	if !ok0 || !ok1 || !ok3 || !ok4 {
		return false
	}
	h, m := d0*10+d1, d3*10+d4
	return h <= 23 && m <= 59
}

// WebhookEvent 各平台解析后的统一事件。
type WebhookEvent struct {
	Provider      Provider
	EventType     string // push | pull_request | merge_request
	RepoURL       string
	RepoWebURL    string
	RepoName      string
	DefaultBranch string
	CommitSHA     string
	BaseSHA       string
	TargetRef     string
	SourceRef     string
	PRNumber      int
	PRTitle       string
	PRURL         string
	Author        string
}

// ReviewPayload 是 review 类型 job 的 payload。
type ReviewPayload struct {
	ReviewID  int64  `json:"review_id"`
	RepoID    int64  `json:"repo_id"`
	CommitSHA string `json:"commit_sha"`
	BaseSHA   string `json:"base_sha"`
	TargetRef string `json:"target_ref"`
	SourceRef string `json:"source_ref"`
	PRNumber  int    `json:"pr_number"`
	PRTitle   string `json:"pr_title"`
	PRURL     string `json:"pr_url"`
	Author    string `json:"author"`
	EventType string `json:"event_type"`
}

// ReviewLog 是一次审查执行过程中产生的一行进度日志，供前端实时轮询展示。
type ReviewLog struct {
	ID        int64     `json:"id"`
	ReviewID  int64     `json:"review_id"`
	Level     string    `json:"level"` // info|warn|error
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}
