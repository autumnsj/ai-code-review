package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/autosync"
)

const autoSyncCronEvery = 10 * time.Minute

// startAutoSync 启动定时自动发现与监控仓库的后台任务。
// 定期拉取开启了 auto_sync 的 HTTPS Token 凭据，发现新仓库并自动注册 Webhook 接入审查。
func (a *application) startAutoSync(ctx context.Context, svc *autosync.Service) {
	go func() {
		// 启动后稍等 20 秒，避开启动与初始化高峰，然后进行首次自动发现与同步。
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Second):
		}
		a.autoSyncOnce(ctx, svc)

		ticker := time.NewTicker(autoSyncCronEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.autoSyncOnce(ctx, svc)
			}
		}
	}()
}

func (a *application) autoSyncOnce(ctx context.Context, svc *autosync.Service) {
	defer func() {
		if r := recover(); r != nil {
			a.log.Error("autosync cron panic", zap.Any("recover", r))
		}
	}()
	results, err := svc.SyncAll(ctx, false)
	if err != nil {
		a.log.Warn("autosync scan failed", zap.Error(err))
		return
	}
	for _, res := range results {
		if res.Created > 0 {
			a.log.Info("autosync discovered new repos",
				zap.Int64("cred_id", res.CredentialID),
				zap.String("name", res.CredentialName),
				zap.Int("new_repos", res.Created))
		}
	}
}
