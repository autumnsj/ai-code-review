package notifier

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"
)

// weComMaxBytes 为企业微信群机器人 markdown.content 预留安全余量（硬上限 4096 字节）。
const weComMaxBytes = 4000

// 企业微信群机器人
type weComNotifier struct {
	webhook string
	client  *http.Client
}

func (n *weComNotifier) Send(ctx context.Context, title, markdown string) error {
	payload := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"content": truncateWeComMarkdown(markdown, weComMaxBytes),
		},
	}
	return postJSON(ctx, n.client, n.webhook, payload)
}

// truncateWeComMarkdown 按 UTF-8 字节数安全截断企微 markdown，并尽量保留末尾的公开报告链接。
func truncateWeComMarkdown(md string, maxBytes int) string {
	if maxBytes <= 0 || len(md) <= maxBytes {
		return md
	}
	trimmed := strings.TrimRight(md, " \t\r\n")
	lines := strings.Split(trimmed, "\n")

	footer := ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, ")") {
			footer = line
			lines = lines[:i]
		}
		break
	}

	notice := "\n\n> …内容过长已截断"
	if footer != "" {
		notice += "\n" + footer
	}
	budget := maxBytes - len(notice)
	if budget <= 0 {
		return truncateUTF8Bytes(md, maxBytes)
	}

	var b strings.Builder
	for _, line := range lines {
		need := len(line)
		if b.Len() > 0 {
			need++ // '\n'
		}
		if b.Len()+need > budget {
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	if b.Len() == 0 && len(lines) > 0 {
		b.WriteString(truncateUTF8Bytes(lines[0], budget))
	}
	return strings.TrimRight(b.String(), "\n") + notice
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
