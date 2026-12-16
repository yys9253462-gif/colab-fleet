//go:build race

package app

import "time"

// phase2GracefulShutdownBudgets 在高并发 -race 竞态检测器负载下放宽调度抖动预算，
// 同时仍严格低于系统停机强杀阈值，绝不放过真正的活跃长连接阻塞故障。
func phase2GracefulShutdownBudgets() (ctxTimeout, maxElapsed time.Duration) {
	return 10 * time.Second, 8 * time.Second
}
