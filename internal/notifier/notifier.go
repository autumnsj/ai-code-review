// Package notifier 把审查结果推送到企业微信/飞书/钉钉机器人。
package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-code-review/aicr/internal/domain"
)

// Channel 一个通知渠道配置。
type Channel struct {
	Type       string `json:"type"`        // wecom | feishu | dingtalk
	WebhookURL string `json:"webhook_url"`
	Secret     string `json:"secret"`      // 加签密钥（钉钉/飞书）
	Enabled    bool   `json:"enabled"`
}

// Notifier 发送单条通知。
type Notifier interface {
	Send(ctx context.Context, title, markdown string) error
}

// New 根据渠道类型构造 Notifier。
func New(ch Channel) (Notifier, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	switch ch.Type {
	case "wecom":
		return &weComNotifier{webhook: ch.WebhookURL, client: client}, nil
	case "dingtalk":
		return &dingTalkNotifier{webhook: ch.WebhookURL, secret: ch.Secret, client: client}, nil
	case "feishu":
		return &feiShuNotifier{webhook: ch.WebhookURL, secret: ch.Secret, client: client}, nil
	default:
		return nil, fmt.Errorf("unknown notifier type: %s", ch.Type)
	}
}

func postJSON(ctx context.Context, client *http.Client, url string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned %d: %s", resp.StatusCode, string(respBody))
	}
	// 校验各平台业务错误码（HTTP 200 时企微/钉钉/飞书仍会通过 JSON 返回非 0 errcode/code/StatusCode）。
	var apiResp struct {
		ErrCode       *int   `json:"errcode"`
		ErrMsg        string `json:"errmsg"`
		Code          *int   `json:"code"`
		Msg           string `json:"msg"`
		StatusCode    *int   `json:"StatusCode"`
		StatusMessage string `json:"StatusMessage"`
	}
	if json.Unmarshal(respBody, &apiResp) == nil {
		if apiResp.ErrCode != nil && *apiResp.ErrCode != 0 {
			return fmt.Errorf("webhook error errcode=%d: %s", *apiResp.ErrCode, firstNonEmpty(apiResp.ErrMsg, string(respBody)))
		}
		if apiResp.Code != nil && *apiResp.Code != 0 {
			return fmt.Errorf("webhook error code=%d: %s", *apiResp.Code, firstNonEmpty(apiResp.Msg, apiResp.ErrMsg, string(respBody)))
		}
		if apiResp.StatusCode != nil && *apiResp.StatusCode != 0 {
			return fmt.Errorf("webhook error StatusCode=%d: %s", *apiResp.StatusCode, firstNonEmpty(apiResp.StatusMessage, string(respBody)))
		}
	}
	return nil
}

// formatAuthor 组合通知里展示的作者名：有成员备注时显示「真实姓名（账号）」，
// 否则回退「git 提交名 <账号>」，再退裸账号。
func formatAuthor(account, gitName, memberName string) string {
	account = strings.TrimSpace(account)
	memberName = strings.TrimSpace(memberName)
	if memberName != "" {
		if account != "" {
			return fmt.Sprintf("%s（%s）", memberName, account)
		}
		return memberName
	}
	gitName = strings.TrimSpace(gitName)
	if gitName != "" && account != "" {
		return fmt.Sprintf("%s <%s>", gitName, account)
	}
	if gitName != "" {
		return gitName
	}
	return account
}

// BuildMarkdown 生成审查通知的 markdown 内容。memberName 为成员备注的真实姓名（可为空）。
func BuildMarkdown(r *domain.Review, findings []*domain.Finding, reportURL, memberName string) string {
	status := "✅ 审查完成"
	if r.Status == "failed" {
		status = "❌ 审查失败"
	} else if r.Status == "succeeded" && r.IsMerge() {
		status = "✅ 审查完成（合并提交）"
	}
	score := fmt.Sprintf("%d", r.ScoreTotal)
	md := fmt.Sprintf("## %s\n", status)
	md += fmt.Sprintf("**仓库**：[%s](%s)\n", r.RepoName, reportURL)
	if r.PRTitle != "" {
		md += fmt.Sprintf("**PR**：%s\n", r.PRTitle)
	}
	if r.TargetRef != "" {
		md += fmt.Sprintf("**分支**：`%s`\n", r.TargetRef)
	}
	md += fmt.Sprintf("**Commit**：`%s`\n", shortSHA(r.CommitSHA))
	md += fmt.Sprintf("**作者**：%s\n", formatAuthor(r.Author, "", memberName))
	if r.Status == "succeeded" {
		md += fmt.Sprintf("**综合评分**：<font color=\"%s\">**%s**</font>\n", scoreColor(r.ScoreTotal), score)
		if len(r.ScoreDimensions) > 0 {
			keys := make([]string, 0, len(r.ScoreDimensions))
			for k := range r.ScoreDimensions {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				d := r.ScoreDimensions[k]
				label := d.Label
				if label == "" {
					label = k
				}
				parts = append(parts, fmt.Sprintf("%s %d", label, d.Score))
			}
			md += "> " + strings.Join(parts, " ｜ ") + "\n"
		} else {
			md += fmt.Sprintf("> 架构 %d ｜ 质量 %d ｜ 安全 %d ｜ 可维护 %d\n",
				r.ScoreArch, r.ScoreQuality, r.ScoreSecurity, r.ScoreMaint)
		}
		merged := formatMergedFeatures(r.MergedFeatures(), 3)
		if merged != "" {
			md += fmt.Sprintf("\n**合入功能**：%s（不计入本次功能数）\n", merged)
		}
		sep := "\n"
		if merged != "" {
			sep = ""
		}
		if feats := authorFeatureTitles(r, "", 3); len(feats) > 0 {
			md += fmt.Sprintf("%s**本次改动**：%s\n", sep, strings.Join(feats, "；"))
		} else if brief := briefSummary(r.Summary, r.FeatureTitle(), 120); brief != "" {
			md += fmt.Sprintf("%s**本次改动**：%s\n", sep, brief)
		}
		// 列出最高严重度的问题（最多 5 条）
		if top := topFindings(findings, 5); len(top) > 0 {
			md += "\n**主要问题**：\n"
			for _, f := range top {
				md += fmt.Sprintf("- [%s] %s (`%s:%d`)\n", f.Severity, f.Title, f.FilePath, f.LineStart)
			}
		}
	} else if r.Error != "" {
		md += fmt.Sprintf("\n> 错误：%s\n", r.Error)
	}
	md += fmt.Sprintf("\n[查看完整报告](%s)", reportURL)
	return md
}

// BuildAuthorMarkdown 生成按作者拆分的审查通知 markdown（每位参与者一条）。
// memberName 为成员备注的真实姓名（可为空）。
func BuildAuthorMarkdown(r *domain.Review, ar *domain.ReviewAuthorReport, findings []*domain.Finding, reportURL, memberName string) string {
	heading := "## ✅ 代码审查报告\n"
	if r.IsMerge() {
		heading = "## ✅ 代码审查报告（合并提交）\n"
	}
	md := heading
	md += fmt.Sprintf("**仓库**：[%s](%s)\n", r.RepoName, reportURL)
	if r.PRTitle != "" {
		md += fmt.Sprintf("**PR**：%s\n", r.PRTitle)
	}
	if r.TargetRef != "" {
		md += fmt.Sprintf("**分支**：`%s`\n", r.TargetRef)
	}
	md += fmt.Sprintf("**Commit**：`%s`\n", shortSHA(r.CommitSHA))
	md += fmt.Sprintf("**提交者**：%s\n", formatAuthor(ar.Author, ar.AuthorName, memberName))
	md += fmt.Sprintf("**你的评分**：<font color=\"%s\">**%d**</font>\n", scoreColor(ar.ScoreTotal), ar.ScoreTotal)
	if len(ar.ScoreDimensions) > 0 {
		keys := make([]string, 0, len(ar.ScoreDimensions))
		for k := range ar.ScoreDimensions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			d := ar.ScoreDimensions[k]
			label := d.Label
			if label == "" {
				label = k
			}
			parts = append(parts, fmt.Sprintf("%s %d", label, d.Score))
		}
		md += "> " + strings.Join(parts, " ｜ ") + "\n"
	} else {
		md += fmt.Sprintf("> 架构 %d ｜ 质量 %d ｜ 安全 %d ｜ 可维护 %d\n",
			ar.ScoreArch, ar.ScoreQuality, ar.ScoreSecurity, ar.ScoreMaint)
	}
	md += fmt.Sprintf("> 改动 +%d / -%d，涉及 %d 个文件\n", ar.Additions, ar.Deletions, ar.FilesChanged)
	summary := ar.Summary
	if strings.TrimSpace(summary) == "" {
		summary = r.Summary
	}
	merged := formatMergedFeatures(r.MergedFeatures(), 3)
	if merged != "" {
		md += fmt.Sprintf("\n**合入功能**：%s（不计入本次功能数）\n", merged)
	}
	sep := "\n"
	if merged != "" {
		sep = ""
	}
	if feats := authorFeatureTitles(r, ar.Author, 3); len(feats) > 0 {
		md += fmt.Sprintf("%s**本次改动**：%s\n", sep, strings.Join(feats, "；"))
	} else if brief := briefSummary(summary, r.FeatureTitle(), 100); brief != "" {
		md += fmt.Sprintf("%s**本次改动**：%s\n", sep, brief)
	}
	if top := topFindings(findings, 5); len(top) > 0 {
		md += "\n**需要你关注的问题**：\n"
		for _, f := range top {
			md += fmt.Sprintf("- [%s] %s (`%s:%d`)\n", f.Severity, f.Title, f.FilePath, f.LineStart)
		}
	}
	md += fmt.Sprintf("\n[查看你的完整报告](%s)", reportURL)
	return md
}

// briefSummary 提取摘要首句并限制长度；摘要为空时回退到 fallback（如 PR/commit 标题）。
func briefSummary(summary, fallback string, maxRunes int) string {
	s := strings.TrimSpace(summary)
	if s != "" {
		// 按换行或句末标点取首句，保持推送消息简短易扫。
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[:idx]
		}
		for _, sep := range []string{"。", "！", "!"} {
			if idx := strings.Index(s, sep); idx >= 0 {
				s = s[:idx+len(sep)]
				break
			}
		}
		s = strings.TrimSpace(s)
		for _, prefix := range []string{"本次改动：", "本次改动:", "本次改动"} {
			if strings.HasPrefix(s, prefix) {
				if rest := strings.TrimSpace(strings.TrimPrefix(s, prefix)); rest != "" {
					s = rest
				}
				break
			}
		}
	}
	if s == "" {
		s = strings.TrimSpace(fallback)
	}
	if maxRunes > 0 && utf8.RuneCountInString(s) > maxRunes {
		r := []rune(s)
		return strings.TrimSpace(string(r[:maxRunes])) + "…"
	}
	return s
}

func featureKindLabel(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "add":
		return "[新增] "
	case "modify":
		return "[修改] "
	case "fix":
		return "[修复] "
	case "refactor":
		return "[重构] "
	default:
		return ""
	}
}

func formatMergedFeatures(items []string, maxShow int) string {
	if len(items) == 0 || maxShow <= 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(items))
	uniq := make([]string, 0, len(items))
	for _, raw := range items {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		uniq = append(uniq, t)
	}
	if len(uniq) == 0 {
		return ""
	}
	if len(uniq) > maxShow {
		return fmt.Sprintf("%s 等 %d 项", strings.Join(uniq[:maxShow], "；"), len(uniq))
	}
	return strings.Join(uniq, "；")
}

// authorFeatureTitles 提取本次审查中归属指定作者的功能标题（author 为空时不过滤作者），
// 去重并最多保留 maxItems 条。
func authorFeatureTitles(r *domain.Review, author string, maxItems int) []string {
	feats := r.Features()
	if len(feats) == 0 || maxItems <= 0 {
		return nil
	}
	target := strings.ToLower(strings.TrimSpace(author))
	seen := make(map[string]bool, len(feats))
	out := make([]string, 0, maxItems)
	for _, f := range feats {
		t := strings.TrimSpace(f.Title)
		if t == "" || seen[t] {
			continue
		}
		if target != "" {
			fa := strings.ToLower(strings.TrimSpace(f.Author))
			// 未标注 author 时归入当前报告（常见于单作者提交）；标注了他人则跳过。
			if fa != "" && fa != target {
				continue
			}
		}
		seen[t] = true
		label := featureKindLabel(f.Kind)
		if label != "" && !strings.HasPrefix(t, "[") {
			t = label + t
		}
		out = append(out, t)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

// ReportReview 日报/周报工作清单中的一条审查。
// Author 为已格式化的展示名；Title 为功能标题（PR 标题/commit 标题，空时回退分支）；
// Desc 为功能概述（AI summary 首句，可空）。
type ReportReview struct {
	Repo   string
	Title  string
	Desc   string
	Ref    string
	Commit string
	Author string
	Score  int
	Status string // succeeded | failed
	Error  string
}

// ReportFeature 日报/周报「本期完成功能」清单中的一条。
// 来自 AI 看代码判断的功能/工作项（pi-agent features）；老审查回退为一条审查标题。
type ReportFeature struct {
	Repo      string
	Kind      string
	Title     string
	Detail    string
	Score     int
	ReportURL string // 单次个人审查公开报告链接（完整版日报/周报展示）
}

// ReportFinding 日报/周报「重点问题」清单中的一条（critical/high）。
// Location 为已截短的「文件:行」；Author 为已格式化的责任人展示名（可空）。
type ReportFinding struct {
	Repo     string
	Severity string
	Location string
	Title    string
	Author   string
}

// ReportProject 个人报告中单个项目的汇总数据。
type ReportProject struct {
	Repo         string
	Additions    int
	Deletions    int
	FilesChanged int
	AvgScore     int
	Features     []ReportFeature
}

// PersonalReportSummary 某位成员在周期内的个人工作日报/周报汇总数据。
type PersonalReportSummary struct {
	Author       string
	ReviewCount  int
	FeatureCount int
	Additions    int
	Deletions    int
	FilesChanged int
	AvgTotal     int
	AvgArch      int
	AvgQuality   int
	AvgSecurity  int
	AvgMaint     int
	Critical     int
	High         int
	Medium       int
	Low          int
	Projects     []ReportProject
	Findings     []ReportFinding
	ReportURL    string // 该成员本周期完整日报/周报公开链接
}

// reportPeriod 返回报告类型对应的中文词与统计周期文案（窗口 [start, end)，北京时间）。
func reportPeriod(kind string, start, end time.Time) (word, period string) {
	word, period = "日报", start.Format("2006-01-02")+"（全天）"
	if kind == "weekly" {
		word = "周报"
		period = start.Format("2006-01-02") + " ～ " + end.AddDate(0, 0, -1).Format("2006-01-02")
	}
	return word, period
}

// formatFourDims 在至少有一项维度分 > 0 时格式化四维均分。
func formatFourDims(arch, qual, sec, maint int) string {
	if arch <= 0 && qual <= 0 && sec <= 0 && maint <= 0 {
		return ""
	}
	return fmt.Sprintf("（架构 %d / 质量 %d / 安全 %d / 可维护 %d）", arch, qual, sec, maint)
}

// BuildPersonalReportMarkdown 生成某位成员的推送摘要版工作日报/周报（适配企微 4KB 限制，附完整报告链接）。
func BuildPersonalReportMarkdown(kind string, start, end time.Time, p PersonalReportSummary, reportURL string) string {
	return buildPersonalReportMarkdown(kind, start, end, p, false, reportURL)
}

// BuildPersonalReportFullMarkdown 生成某位成员的完整工作日报/周报（不截断功能、详情与重点问题，附单次审查链接）。
func BuildPersonalReportFullMarkdown(kind string, start, end time.Time, p PersonalReportSummary) string {
	return buildPersonalReportMarkdown(kind, start, end, p, true, "")
}

func buildPersonalReportMarkdown(kind string, start, end time.Time, p PersonalReportSummary, full bool, reportURL string) string {
	word, period := reportPeriod(kind, start, end)
	md := fmt.Sprintf("## 📝 %s 的工作%s（%s）\n", p.Author, word, start.Format("2006-01-02"))
	md += fmt.Sprintf("**统计周期**：%s（北京时间）\n", period)

	md += fmt.Sprintf("> 完成 **%d** 项功能（涉及 **%d** 个项目）｜代码量 **+%d / -%d**（%d 文件，%d 次审查）\n",
		p.FeatureCount, len(p.Projects), p.Additions, p.Deletions, p.FilesChanged, p.ReviewCount)
	md += fmt.Sprintf("> 综合均分 <font color=\"%s\">**%d**</font> 分%s｜重点问题 🔴 %d / 🟠 %d\n",
		scoreColor(p.AvgTotal), p.AvgTotal, formatFourDims(p.AvgArch, p.AvgQuality, p.AvgSecurity, p.AvgMaint), p.Critical, p.High)

	const maxFeaturesShown = 8
	shown := 0
	omitted := 0
	if len(p.Projects) > 0 {
		md += "\n**🧑‍💻 项目与完成功能**\n"
		for _, proj := range p.Projects {
			if !full && shown >= maxFeaturesShown {
				omitted += len(proj.Features)
				continue
			}
			md += fmt.Sprintf("\n**📦 %s**（+%d / -%d，%d 文件，均分 <font color=\"%s\">**%d**</font>）\n",
				proj.Repo, proj.Additions, proj.Deletions, proj.FilesChanged, scoreColor(proj.AvgScore), proj.AvgScore)
			if len(proj.Features) == 0 {
				md += "- （本周期无新增功能项，仅代码改动/导入记录）\n"
				continue
			}
			for _, f := range proj.Features {
				if !full && shown >= maxFeaturesShown {
					omitted++
					continue
				}
				subject := firstNonEmpty(f.Title, proj.Repo)
				desc := strings.TrimSpace(f.Detail)
				if !full {
					subject = truncateRune(subject, 32)
					desc = truncateRune(desc, 45)
				}
				if label := featureKindLabel(f.Kind); label != "" && !strings.HasPrefix(subject, "[") {
					subject = label + subject
				}
				line := fmt.Sprintf("- ✅ **%s**", subject)
				if desc != "" {
					line += "：" + desc
				}
				line += fmt.Sprintf("（<font color=\"%s\">**%d**</font> 分）", scoreColor(f.Score), f.Score)
				if full && f.ReportURL != "" {
					line += fmt.Sprintf(" · [审查详情](%s)", f.ReportURL)
				}
				md += line + "\n"
				shown++
			}
		}
		if !full && omitted > 0 {
			if reportURL != "" {
				md += fmt.Sprintf("\n> …其余 %d 项功能已省略，详见下方完整报告\n", omitted)
			} else {
				md += fmt.Sprintf("\n> …其余 %d 项功能已省略，请在平台查看完整记录\n", omitted)
			}
		}
	}

	if len(p.Findings) > 0 {
		md += "\n**🚨 需关注的重点问题**\n"
		const maxFindingsShown = 5
		limit := len(p.Findings)
		if !full && limit > maxFindingsShown {
			limit = maxFindingsShown
		}
		for _, f := range p.Findings[:limit] {
			mark := "🟠"
			if f.Severity == "critical" {
				mark = "🔴"
			}
			title := strings.TrimSpace(f.Title)
			if !full {
				title = truncateRune(title, 46)
			}
			md += fmt.Sprintf("- %s **[%s]** `%s` %s\n", mark, f.Repo, f.Location, title)
		}
		if !full && len(p.Findings) > maxFindingsShown {
			if reportURL != "" {
				md += fmt.Sprintf("> …其余 %d 条重点问题，详见下方完整报告\n", len(p.Findings)-maxFindingsShown)
			} else {
				md += fmt.Sprintf("> …其余 %d 条重点问题请在平台查看\n", len(p.Findings)-maxFindingsShown)
			}
		}
	}
	if !full && reportURL != "" {
		md += fmt.Sprintf("\n[📄 查看完整报告](%s)\n", reportURL)
	}
	return md
}

// BuildTeamSummaryMarkdown 生成团队工作日报/周报总览推送版（合并异常提醒到末尾，附完整报告链接）。
// 无任何审查记录时返回存活简报。
func BuildTeamSummaryMarkdown(kind string, start, end time.Time, persons []PersonalReportSummary, failed []ReportReview, orphanFindings []ReportFinding, hasAnyReview bool, reportURL string) string {
	return buildTeamSummaryMarkdown(kind, start, end, persons, failed, orphanFindings, hasAnyReview, false, reportURL)
}

// BuildTeamSummaryFullMarkdown 生成团队工作日报/周报总览完整版（不截断异常，成员名可链接至个人完整报告）。
func BuildTeamSummaryFullMarkdown(kind string, start, end time.Time, persons []PersonalReportSummary, failed []ReportReview, orphanFindings []ReportFinding, hasAnyReview bool) string {
	return buildTeamSummaryMarkdown(kind, start, end, persons, failed, orphanFindings, hasAnyReview, true, "")
}

func buildTeamSummaryMarkdown(kind string, start, end time.Time, persons []PersonalReportSummary, failed []ReportReview, orphanFindings []ReportFinding, hasAnyReview bool, full bool, reportURL string) string {
	word, period := reportPeriod(kind, start, end)
	periodLine := fmt.Sprintf("**统计周期**：%s（北京时间）\n", period)

	if !hasAnyReview {
		md := fmt.Sprintf("## 📊 团队工作%s总览（%s）\n%s\n本周期暂无代码审查记录。\n",
			word, start.Format("2006-01-02"), periodLine)
		if !full && reportURL != "" {
			md += fmt.Sprintf("\n[📄 查看完整团队报告](%s)\n", reportURL)
		}
		return md
	}

	repoSet := map[string]struct{}{}
	totalFeatures := 0
	totalAdd, totalDel, totalFiles := 0, 0, 0
	totalCrit, totalHigh := 0, 0
	weightedScore, totalReviews := 0, 0
	for _, p := range persons {
		totalFeatures += p.FeatureCount
		totalAdd += p.Additions
		totalDel += p.Deletions
		totalFiles += p.FilesChanged
		totalCrit += p.Critical
		totalHigh += p.High
		weightedScore += p.AvgTotal * p.ReviewCount
		totalReviews += p.ReviewCount
		for _, proj := range p.Projects {
			if proj.Repo != "" {
				repoSet[proj.Repo] = struct{}{}
			}
		}
	}
	for _, f := range orphanFindings {
		if f.Severity == "critical" {
			totalCrit++
		} else {
			totalHigh++
		}
	}
	avgScore := 0
	if totalReviews > 0 {
		avgScore = int(math.Round(float64(weightedScore) / float64(totalReviews)))
	}

	md := fmt.Sprintf("## 📊 团队工作%s总览（%s）\n%s", word, start.Format("2006-01-02"), periodLine)
	md += fmt.Sprintf("> 活跃成员 **%d** 人｜涉及项目 **%d** 个｜完成功能 **%d** 项\n",
		len(persons), len(repoSet), totalFeatures)
	md += fmt.Sprintf("> 总代码量 **+%d / -%d**（%d 文件）｜团队均分 <font color=\"%s\">**%d**</font> 分｜重点问题 🔴 %d / 🟠 %d\n",
		totalAdd, totalDel, totalFiles, scoreColor(avgScore), avgScore, totalCrit, totalHigh)

	if len(persons) > 0 {
		sorted := append([]PersonalReportSummary(nil), persons...)
		sort.Slice(sorted, func(i, j int) bool {
			ci, cj := sorted[i].Additions+sorted[i].Deletions, sorted[j].Additions+sorted[j].Deletions
			if ci != cj {
				return ci > cj
			}
			if sorted[i].FeatureCount != sorted[j].FeatureCount {
				return sorted[i].FeatureCount > sorted[j].FeatureCount
			}
			return sorted[i].Author < sorted[j].Author
		})
		md += "\n**👥 成员产出速览**\n"
		for _, p := range sorted {
			repos := make([]string, 0, len(p.Projects))
			for _, proj := range p.Projects {
				if proj.Repo != "" {
					repos = append(repos, proj.Repo)
				}
			}
			repoText := ""
			if len(repos) > 0 {
				repoText = "（" + strings.Join(repos, "、") + "）"
			}
			name := fmt.Sprintf("**%s**", p.Author)
			if full && p.ReportURL != "" {
				name = fmt.Sprintf("**[%s](%s)**", p.Author, p.ReportURL)
			}
			md += fmt.Sprintf("- %s：%d 项功能 · +%d / -%d · 均分 <font color=\"%s\">**%d**</font>%s\n",
				name, p.FeatureCount, p.Additions, p.Deletions, scoreColor(p.AvgTotal), p.AvgTotal, repoText)
		}
	}

	if len(failed) > 0 || len(orphanFindings) > 0 {
		md += "\n**⚠️ 本期异常提醒**\n"
		if len(failed) > 0 {
			const maxFailed = 10
			limit := len(failed)
			if !full && limit > maxFailed {
				limit = maxFailed
			}
			for _, r := range failed[:limit] {
				commit := shortSHA(r.Commit)
				errMsg := strings.TrimSpace(r.Error)
				if !full {
					errMsg = truncateRune(errMsg, 50)
				}
				md += fmt.Sprintf("- ❌ [%s] %s `%s`：%s\n",
					r.Repo, firstNonEmpty(r.Ref, "-"), commit, errMsg)
			}
			if !full && len(failed) > maxFailed {
				if reportURL != "" {
					md += fmt.Sprintf("> …其余 %d 条失败审查，详见下方完整团队报告\n", len(failed)-maxFailed)
				} else {
					md += fmt.Sprintf("> …其余 %d 条失败审查请在平台查看\n", len(failed)-maxFailed)
				}
			}
		}
		if len(orphanFindings) > 0 {
			const maxOrphan = 10
			limit := len(orphanFindings)
			if !full && limit > maxOrphan {
				limit = maxOrphan
			}
			for _, f := range orphanFindings[:limit] {
				mark := "🟠"
				if f.Severity == "critical" {
					mark = "🔴"
				}
				title := strings.TrimSpace(f.Title)
				if !full {
					title = truncateRune(title, 42)
				}
				md += fmt.Sprintf("- %s **[%s]** `%s` %s（未归属责任人）\n", mark, f.Repo, f.Location, title)
			}
			if !full && len(orphanFindings) > maxOrphan {
				if reportURL != "" {
					md += fmt.Sprintf("> …其余 %d 条未归属重点问题，详见下方完整团队报告\n", len(orphanFindings)-maxOrphan)
				} else {
					md += fmt.Sprintf("> …其余 %d 条未归属重点问题请在平台查看\n", len(orphanFindings)-maxOrphan)
				}
			}
		}
	}
	if !full && reportURL != "" {
		md += fmt.Sprintf("\n[📄 查看完整团队报告](%s)\n", reportURL)
	}
	return md
}

// BuildTeamNoticeMarkdown 生成团队级简报/异常提醒（不归属任何个人考核报告）。
// hasAnyReview=false（窗口内一条审查都没有）→ 存活简报；有失败审查或无主重点问题
// （无法 blame 到作者）→ 异常提醒；都没有则返回空串表示无需发送。
func BuildTeamNoticeMarkdown(kind string, start, end time.Time, failed []ReportReview, orphanFindings []ReportFinding, hasAnyReview bool) string {
	word, period := reportPeriod(kind, start, end)
	periodLine := fmt.Sprintf("**统计周期**：%s（北京时间）\n", period)

	if !hasAnyReview {
		return fmt.Sprintf("## 📝 团队工作%s（%s）\n%s\n本周期暂无代码审查记录。\n",
			word, start.Format("2006-01-02"), periodLine)
	}
	if len(failed) == 0 && len(orphanFindings) == 0 {
		return ""
	}
	md := fmt.Sprintf("## ⚠️ 工作%s · 本期异常提醒（%s）\n%s\n", word, start.Format("2006-01-02"), periodLine)
	if len(failed) > 0 {
		md += "\n**❌ 审查失败**\n"
		for _, r := range failed {
			commit := r.Commit
			if len(commit) > 8 {
				commit = commit[:8]
			}
			md += fmt.Sprintf("- [%s] %s `%s`：%s\n",
				r.Repo, firstNonEmpty(r.Ref, "-"), commit, truncateRune(r.Error, 50))
		}
	}
	if len(orphanFindings) > 0 {
		md += "\n**🚨 未归属责任人的重点问题**\n"
		for _, f := range orphanFindings {
			mark := "🟠"
			if f.Severity == "critical" {
				mark = "🔴"
			}
			md += fmt.Sprintf("- %s **[%s]** `%s` %s\n", mark, f.Repo, f.Location, truncateRune(f.Title, 46))
		}
	}
	return md
}

// firstNonEmpty 返回第一个去空白后非空的字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// truncateRune 按 rune 截断字符串，超长加省略号。
func truncateRune(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func scoreColor(s int) string {
	switch {
	case s >= 80:
		return "info" // 企微 markdown 不支持绿色字，用 info
	case s >= 60:
		return "comment"
	default:
		return "warning"
	}
}

func topFindings(fs []*domain.Finding, n int) []*domain.Finding {
	out := make([]*domain.Finding, 0, n)
	for _, f := range fs {
		if f.Severity == "info" || f.Severity == "low" {
			continue
		}
		out = append(out, f)
		if len(out) >= n {
			break
		}
	}
	return out
}
