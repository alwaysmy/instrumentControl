package hub

import (
	"context"
	"log"
	"time"

	"github.com/alwaysmy/instrumentHub/internal/store"
)

// eventPruneInterval 是事件/审计日志的裁剪周期（B11）。
//
// 为什么是每小时：日志膨胀是"慢性"问题，秒级/分钟级裁剪纯属浪费；
// 而一天一次又会让"一次长跑实验"在当天就把库撑到几个 G。一小时是
// "内存/磁盘压力"与"额外 I/O"之间的平衡点。
const eventPruneInterval = time.Hour

// startEventPruner 启动日志裁剪循环：**启动时立刻跑一次**，之后每小时一次。
//
// 启动那一次很关键：上一版留下的波形转储必须在服务可用之前清掉，
// 否则事件页打开的第一眼仍然是几十万行旧数据。
func (h *Hub) startEventPruner(ctx context.Context) {
	rows, days := h.cfg.EffectiveEventRetention()
	policy := store.PrunePolicy{KeepRows: rows, MaxAgeDays: days}
	// 配置里的值已经过 EffectiveEventRetention 归一，这里仍再校验一次：
	// store 是最后一道闸，策略非法时宁可不裁（并记一行日志），也不能删错。
	if err := policy.Validate(); err != nil {
		log.Printf("instrument-hub: event retention disabled: %v", err)
		return
	}

	prune := func() {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := h.store.Prune(callCtx, policy); err != nil {
			// 裁剪失败不该影响服务：下一轮会重试，库只是暂时偏大。
			log.Printf("instrument-hub: prune events: %v", err)
		}
	}
	prune()

	go func() {
		ticker := time.NewTicker(eventPruneInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				prune()
			}
		}
	}()
}
