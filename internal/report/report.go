// Package report 生成并推送定时日报/周报。
//
// 报告输出「团队总览 + 每人一份（按项目分组，含完成的功能、代码量、四维质量评分与重点问题）」。
// 触发方式有两种：定时调度（cmd/server/reportcron.go，幂等键按周期去重）
// 与管理端「立即发送」（manual，幂等键按时间戳，允许重复触发）。
package report

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/notifier"
	"github.com/ai-code-review/aicr/internal/store"
)

// newPublicToken 生成 32 字节随机、URL 安全的公开报告 token。
func newPublicToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

const (
	KindDaily  = "daily"
	KindWeekly = "weekly"

	// SettingsKey 定时调度配置在 settings 表的键。
	SettingsKey = "report_schedules"

	maxReviews       = 200
	maxAuthorReports = 500
	maxFindings      = 50
)

// JobPayload 是 report 类型 job 的 payload。
// 统计窗口在入队时就固定下来，worker 延迟执行也不会漂移周期。
type JobPayload struct {
	Kind        string    `json:"kind"` // daily | weekly
	PeriodStart time.Time `json:"period_start"`
	PeriodEnd   time.Time `json:"period_end"`
	Manual      bool      `json:"manual,omitempty"`
}

// Service 组装报告内容并推送。
type Service struct {
	st         *store.Store
	dispatcher *notifier.Dispatcher
	log        *zap.Logger
}

func NewService(st *store.Store, d *notifier.Dispatcher, log *zap.Logger) *Service {
	return &Service{st: st, dispatcher: d, log: log}
}

// reportData 一个周期聚合出的全部报告素材：按人分组的个人报告 + 团队级异常。
type reportData struct {
	persons []notifier.PersonalReportSummary // 按展示名排序
	failed  []notifier.ReportReview
	orphans []notifier.ReportFinding // 无法 blame 到具体成员的重点问题
	hasAny  bool                     // 窗口内是否有任何审查（含失败）
}

type parsedStats struct {
	CommitSubject string                 `json:"commit_subject"`
	ChangeOrigin  string                 `json:"change_origin"`
	Features      []domain.ReviewFeature `json:"features"`
}

// HandleJob 满足 queue.Handler：解析 payload → 按人按项目聚合 → 先发团队总览再逐人落库并推送。
// 单人落库/推送失败只记日志不影响其他人，job 整体成功，避免重试导致已发送的人重复收到
// （(job_id,author) 唯一约束兜底）。
func (s *Service) HandleJob(ctx context.Context, job *domain.Job) error {
	var p JobPayload
	if err := json.Unmarshal([]byte(job.Payload), &p); err != nil {
		return fmt.Errorf("parse report payload: %w", err)
	}
	data, err := s.aggregate(ctx, p)
	if err != nil {
		return err
	}
	loc := Location()
	start, end := p.PeriodStart.In(loc), p.PeriodEnd.In(loc)
	word := "日报"
	if p.Kind == KindWeekly {
		word = "周报"
	}
	suffix := ""
	if p.Manual {
		suffix = "（手动发送）"
	}
	trigger := "scheduled"
	if p.Manual {
		trigger = "manual"
	}

	persistAndSend := func(author, token, title, fullMD, pushMD string) {
		if err := s.st.CreateReport(ctx, store.CreateReportInput{
			Kind: p.Kind, TriggerType: trigger, Author: author,
			PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd,
			Title: title, Content: fullMD, PublicToken: token, JobID: job.ID,
		}); err != nil {
			s.log.Warn("report: persist", zap.String("author", author), zap.Error(err))
			return
		}
		s.dispatcher.SendMarkdown(ctx, title, pushMD)
	}

	baseURL := s.dispatcher.BaseURL()
	workReportURL := func(token string) string {
		if baseURL == "" || token == "" {
			return ""
		}
		return baseURL + "/work-reports/" + token
	}

	if !data.hasAny {
		teamToken := newPublicToken()
		teamURL := workReportURL(teamToken)
		fullMD := notifier.BuildTeamSummaryFullMarkdown(p.Kind, start, end, nil, nil, nil, false)
		pushMD := notifier.BuildTeamSummaryMarkdown(p.Kind, start, end, nil, nil, nil, false, teamURL)
		persistAndSend("", teamToken, "团队工作"+word+suffix, fullMD, pushMD)
		s.log.Info("report sent (empty)", zap.String("kind", p.Kind))
		return nil
	}

	personTokens := make([]string, len(data.persons))
	for i := range data.persons {
		token := newPublicToken()
		personTokens[i] = token
		data.persons[i].ReportURL = workReportURL(token)
	}

	teamToken := newPublicToken()
	teamURL := workReportURL(teamToken)
	teamFullMD := notifier.BuildTeamSummaryFullMarkdown(p.Kind, start, end, data.persons, data.failed, data.orphans, true)
	teamPushMD := notifier.BuildTeamSummaryMarkdown(p.Kind, start, end, data.persons, data.failed, data.orphans, true, teamURL)
	persistAndSend("", teamToken, "团队工作"+word+suffix, teamFullMD, teamPushMD)
	for i, person := range data.persons {
		fullMD := notifier.BuildPersonalReportFullMarkdown(p.Kind, start, end, person)
		pushMD := notifier.BuildPersonalReportMarkdown(p.Kind, start, end, person, person.ReportURL)
		persistAndSend(person.Author, personTokens[i], person.Author+" · 工作"+word+suffix, fullMD, pushMD)
	}
	s.log.Info("report sent", zap.String("kind", p.Kind), zap.Int("persons", len(data.persons)))
	return nil
}

// Build 管理端预览：把团队总览与全员个人报告拼接成一份完整版 markdown（实际推送为摘要版 + 完整链接），不落库。
func (s *Service) Build(ctx context.Context, kind string, now time.Time) (title, markdown string, start, end time.Time, err error) {
	start, end = Period(kind, now)
	p := JobPayload{Kind: kind, PeriodStart: start, PeriodEnd: end, Manual: true}
	data, err := s.aggregate(ctx, p)
	if err != nil {
		return
	}
	loc := Location()
	st, en := start.In(loc), end.In(loc)
	word := "日报"
	if kind == KindWeekly {
		word = "周报"
	}
	var parts []string
	if !data.hasAny {
		parts = append(parts, notifier.BuildTeamSummaryFullMarkdown(kind, st, en, nil, nil, nil, false))
	} else {
		parts = append(parts, notifier.BuildTeamSummaryFullMarkdown(kind, st, en, data.persons, data.failed, data.orphans, true))
		for _, person := range data.persons {
			parts = append(parts, notifier.BuildPersonalReportFullMarkdown(kind, st, en, person))
		}
	}
	title = "团队工作" + word + "（预览）"
	markdown = "> 预览为团队总览与全员完整版报告拼接；实际推送时发送摘要版并附免登录完整报告链接。\n\n" + strings.Join(parts, "\n---\n")
	return
}

// aggregate 加载窗口内的多作者报告、失败审查与重点问题，按成员及项目分组汇总。
func (s *Service) aggregate(ctx context.Context, p JobPayload) (*reportData, error) {
	authorReports, err := s.st.ListAuthorReportsInRange(ctx, p.PeriodStart, p.PeriodEnd, maxAuthorReports)
	if err != nil {
		return nil, fmt.Errorf("load author reports in range: %w", err)
	}
	rvs, err := s.st.ListReviewsInRange(ctx, p.PeriodStart, p.PeriodEnd, maxReviews)
	if err != nil {
		return nil, fmt.Errorf("load reviews in range: %w", err)
	}
	fs, err := s.st.ListTopFindingsInRange(ctx, p.PeriodStart, p.PeriodEnd, maxFindings)
	if err != nil {
		return nil, fmt.Errorf("load findings in range: %w", err)
	}
	names := authorNamer{st: s.st}

	data := &reportData{}
	for _, r := range rvs {
		if r.Status == "failed" {
			data.failed = append(data.failed, notifier.ReportReview{
				Repo:   r.RepoName,
				Title:  r.FeatureTitle(),
				Ref:    r.TargetRef,
				Commit: r.CommitSHA,
				Score:  r.ScoreTotal,
				Status: r.Status,
				Error:  r.Error,
			})
		}
	}
	data.hasAny = len(authorReports) > 0 || len(data.failed) > 0

	type projectAcc struct {
		repo         string
		additions    int
		deletions    int
		filesChanged int
		scoreSum     int
		scoreCnt     int
		features     []notifier.ReportFeature
	}
	type personAcc struct {
		summary     notifier.PersonalReportSummary
		totalSum    int
		totalCnt    int
		archSum     int
		archCnt     int
		qualSum     int
		qualCnt     int
		secSum      int
		secCnt      int
		maintSum    int
		maintCnt    int
		projects    map[string]*projectAcc
		seenFeature map[string]struct{}
	}

	avgInt := func(sum, cnt int) int {
		if cnt <= 0 {
			return 0
		}
		return int(math.Round(float64(sum) / float64(cnt)))
	}

	baseURL := s.dispatcher.BaseURL()
	byAuthor := map[string]*personAcc{}
	for _, ar := range authorReports {
		email := strings.ToLower(strings.TrimSpace(ar.Author))
		if email == "" || strings.EqualFold(email, "admin") {
			continue
		}
		pa, ok := byAuthor[email]
		if !ok {
			pa = &personAcc{
				summary:     notifier.PersonalReportSummary{Author: names.name(ctx, email)},
				projects:    map[string]*projectAcc{},
				seenFeature: map[string]struct{}{},
			}
			byAuthor[email] = pa
		}
		pa.summary.ReviewCount++
		pa.summary.Additions += ar.Additions
		pa.summary.Deletions += ar.Deletions
		pa.summary.FilesChanged += ar.FilesChanged
		pa.summary.Critical += ar.CriticalCount
		pa.summary.High += ar.HighCount
		pa.summary.Medium += ar.MediumCount
		pa.summary.Low += ar.LowCount
		pa.totalSum += ar.ScoreTotal
		pa.totalCnt++
		if ar.ScoreArch > 0 {
			pa.archSum += ar.ScoreArch
			pa.archCnt++
		}
		if ar.ScoreQuality > 0 {
			pa.qualSum += ar.ScoreQuality
			pa.qualCnt++
		}
		if ar.ScoreSecurity > 0 {
			pa.secSum += ar.ScoreSecurity
			pa.secCnt++
		}
		if ar.ScoreMaint > 0 {
			pa.maintSum += ar.ScoreMaint
			pa.maintCnt++
		}

		repo := strings.TrimSpace(ar.RepoName)
		proj, ok := pa.projects[repo]
		if !ok {
			proj = &projectAcc{repo: repo}
			pa.projects[repo] = proj
		}
		proj.additions += ar.Additions
		proj.deletions += ar.Deletions
		proj.filesChanged += ar.FilesChanged
		proj.scoreSum += ar.ScoreTotal
		proj.scoreCnt++

		var st parsedStats
		if strings.TrimSpace(ar.Stats) != "" {
			_ = json.Unmarshal([]byte(ar.Stats), &st)
		}
		if st.ChangeOrigin == "copied_import" {
			continue
		}

		var picked []domain.ReviewFeature
		for _, f := range st.Features {
			fa := strings.ToLower(strings.TrimSpace(f.Author))
			if fa == "" || fa == email {
				picked = append(picked, f)
			}
		}
		if len(picked) == 0 && len(st.Features) == 0 {
			title := firstNonEmpty(st.CommitSubject, ar.TargetRef, repo)
			picked = []domain.ReviewFeature{{
				Title:  title,
				Detail: firstSentence(ar.Summary),
			}}
		}
		for _, f := range picked {
			title := strings.TrimSpace(f.Title)
			if title == "" {
				continue
			}
			dedupKey := strings.ToLower(strings.TrimSpace(repo + "\x00" + title))
			if _, exists := pa.seenFeature[dedupKey]; exists {
				continue
			}
			pa.seenFeature[dedupKey] = struct{}{}
			var reviewURL string
			if baseURL != "" && ar.PublicToken != "" {
				reviewURL = baseURL + "/author-reports/" + ar.PublicToken
			}
			proj.features = append(proj.features, notifier.ReportFeature{
				Repo:      repo,
				Kind:      f.Kind,
				Title:     title,
				Detail:    strings.TrimSpace(f.Detail),
				Score:     ar.ScoreTotal,
				ReportURL: reviewURL,
			})
			pa.summary.FeatureCount++
		}
	}

	for _, f := range fs {
		ff := notifier.ReportFinding{
			Repo:     f.RepoName,
			Severity: f.Severity,
			Location: shortLocation(f.FilePath, f.LineStart),
			Title:    f.Title,
		}
		key := strings.ToLower(strings.TrimSpace(f.Author))
		if pa, ok := byAuthor[key]; ok {
			pa.summary.Findings = append(pa.summary.Findings, ff)
			continue
		}
		data.orphans = append(data.orphans, ff)
	}

	data.persons = make([]notifier.PersonalReportSummary, 0, len(byAuthor))
	for _, pa := range byAuthor {
		pa.summary.AvgTotal = avgInt(pa.totalSum, pa.totalCnt)
		pa.summary.AvgArch = avgInt(pa.archSum, pa.archCnt)
		pa.summary.AvgQuality = avgInt(pa.qualSum, pa.qualCnt)
		pa.summary.AvgSecurity = avgInt(pa.secSum, pa.secCnt)
		pa.summary.AvgMaint = avgInt(pa.maintSum, pa.maintCnt)

		projs := make([]notifier.ReportProject, 0, len(pa.projects))
		for _, proj := range pa.projects {
			projs = append(projs, notifier.ReportProject{
				Repo:         proj.repo,
				Additions:    proj.additions,
				Deletions:    proj.deletions,
				FilesChanged: proj.filesChanged,
				AvgScore:     avgInt(proj.scoreSum, proj.scoreCnt),
				Features:     proj.features,
			})
		}
		sort.Slice(projs, func(i, j int) bool { return projs[i].Repo < projs[j].Repo })
		pa.summary.Projects = projs
		data.persons = append(data.persons, pa.summary)
	}
	sort.Slice(data.persons, func(i, j int) bool { return data.persons[i].Author < data.persons[j].Author })
	return data, nil
}

// Config 读取调度配置；缺省/损坏时返回归一化默认（默认全关）。
func (s *Service) Config(ctx context.Context) domain.ReportScheduleConfig {
	var cfg domain.ReportScheduleConfig
	if err := s.st.GetSetting(ctx, SettingsKey, &cfg); err != nil {
		if !store.IsSettingNotFound(err) {
			s.log.Warn("report: load schedule config", zap.Error(err))
		}
	}
	return cfg.Normalize()
}

// SaveConfig 保存调度配置（写入前归一化）。
func (s *Service) SaveConfig(ctx context.Context, cfg domain.ReportScheduleConfig) error {
	return s.st.SetSetting(ctx, SettingsKey, cfg.Normalize())
}

// Location 返回报告时区：Asia/Shanghai，加载失败回退进程本地时区。
func Location() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.Local
	}
	return loc
}

// Period 返回某类报告在 now 时刻对应的统计窗口 [start, end)：
// daily=[昨日 00:00, 今日 00:00)，weekly=[7 天前 00:00, 今日 00:00)，
// 均按北京时间对齐到自然日。
func Period(kind string, now time.Time) (start, end time.Time) {
	loc := Location()
	n := now.In(loc)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	if kind == KindWeekly {
		return today.AddDate(0, 0, -7), today
	}
	return today.AddDate(0, 0, -1), today
}

// PayloadFor 构造入队载荷与幂等键。
// 定时触发：键按周期起始日（report:daily:2026-09-04），重复 tick/重启不重复入队；
// 手动触发：键带纳秒时间戳，允许重复发送。
func PayloadFor(kind string, now time.Time, manual bool) (payload any, idempotencyKey string) {
	start, end := Period(kind, now)
	p := JobPayload{Kind: kind, PeriodStart: start, PeriodEnd: end, Manual: manual}
	if manual {
		return p, fmt.Sprintf("report:manual:%s:%d", kind, now.UnixNano())
	}
	return p, "report:" + kind + ":" + start.Format("2006-01-02")
}

// authorNamer 把作者归属键（小写 email/login）解析为展示名，单次报告内缓存：
// 有成员备注用备注真名；否则用 email 前缀（@ 之前部分），避免报告里一长串邮箱。
type authorNamer struct {
	st    *store.Store
	cache map[string]string
}

func (n *authorNamer) name(ctx context.Context, key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return ""
	}
	if n.cache != nil {
		if v, ok := n.cache[key]; ok {
			return v
		}
	}
	out := key
	if a, err := n.st.GetAuthorByLogin(ctx, key); err == nil {
		if dn := strings.TrimSpace(a.DisplayName); dn != "" {
			out = dn
		}
	} else if i := strings.Index(key, "@"); i > 0 {
		out = key[:i]
	}
	if n.cache == nil {
		n.cache = make(map[string]string)
	}
	n.cache[key] = out
	return out
}

// firstNonEmpty 返回第一个去空白后非空的字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// firstSentence 取摘要的第一句（按中英文句读切分），作为工作日报的功能概述。
func firstSentence(summary string) string {
	s := strings.TrimSpace(summary)
	if s == "" {
		return ""
	}
	for i, r := range s {
		if r == '。' || r == '！' || r == '？' || r == '.' || r == '!' || r == '?' || r == '\n' {
			return strings.TrimSpace(s[:i])
		}
	}
	return s
}

// shortLocation 把文件路径截短为最后两段 + 行号（a/b/c.go:12 → b/c.go:12），
// 控制卡片长度；无路径分隔符时原样返回。
func shortLocation(file string, line int) string {
	file = strings.TrimSpace(file)
	if file == "" {
		return "-"
	}
	dir, base := path.Split(file)
	if dir != "" {
		if parent := path.Base(strings.TrimRight(dir, "/")); parent != "" && parent != "." {
			base = parent + "/" + base
		}
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", base, line)
	}
	return base
}
