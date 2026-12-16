//go:build !race

package app

import "time"

// phase2GracefulShutdownBudgets 在常规非竞态构建下严格维持 3 秒停机上下文上限与 2 秒耗时红线。
func phase2GracefulShutdownBudgets() (ctxTimeout, maxElapsed time.Duration) {
	return 3 * time.Second, 2 * time.Second
}
