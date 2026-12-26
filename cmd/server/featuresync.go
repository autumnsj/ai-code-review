package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/featuresync"
)

const featureSyncCronEvery = 10 * time.Minute

// startFeatureSync 启动按 (author, 周) 增量归并实际业务功能的后台任务。
func (a *application) startFeatureSync(ctx context.Context, svc *featuresync.Service) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		a.featureSyncOnce(ctx, svc)

		ticker := time.NewTicker(featureSyncCronEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.featureSyncOnce(ctx, svc)
			}
		}
	}()
}

func (a *application) featureSyncOnce(ctx context.Context, svc *featuresync.Service) {
	defer func() {
		if r := recover(); r != nil {
			a.log.Error("featuresync cron panic", zap.Any("recover", r))
		}
	}()
	res, err := svc.SyncPending(ctx, false)
	if err != nil {
		a.log.Warn("featuresync failed", zap.Error(err))
		return
	}
	if res.SyncedBuckets > 0 || res.FailedBuckets > 0 {
		a.log.Info("featuresync completed",
			zap.Int("total", res.TotalBuckets),
			zap.Int("synced", res.SyncedBuckets),
			zap.Int("skipped", res.SkippedBuckets),
			zap.Int("failed", res.FailedBuckets),
			zap.Int("features_saved", res.FeaturesSaved))
	}
}
