// 本文件为 CL64 数据库基础设施增量补修回归测试（B10-P2-4）。
package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCL64B10P24RebuildPostgresTimelineIndexReusesValidTempIndex(t *testing.T) {
	// 源码契约验证：在 DROP INDEX CONCURRENTLY IF EXISTS <TempName> 之前，
	// 必须先探测 spec.TempName 是否已通过 isPostgresTimelineIndexCollateC（indisvalid AND indisready 且全列 COLLATE "C"），
	// 避免上次在 ALTER INDEX RENAME 撞 5 秒锁超时后重启反复删建大表索引。
	raw, err := os.ReadFile(filepath.Join("db.go"))
	if err != nil {
		t.Fatalf("读取 db.go 失败: %v", err)
	}
	src := string(raw)
	probeIdx := strings.Index(src, "tempSpec.Name = spec.TempName")
	dropIdx := strings.Index(src, `"DROP INDEX CONCURRENTLY IF EXISTS "+spec.TempName`)
	if probeIdx < 0 || dropIdx < 0 || probeIdx > dropIdx {
		t.Fatalf("B10-P2-4 rebuildPostgresTimelineIndexCollateC 必须在 DROP 临时索引前先探测 tempSpec 就绪态 (probeIdx=%d dropIdx=%d)", probeIdx, dropIdx)
	}
	if !strings.Contains(src[probeIdx:dropIdx], "isPostgresTimelineIndexCollateC(ctx, conn, tempSpec)") ||
		!strings.Contains(src[probeIdx:dropIdx], "if !tempReady {") {
		t.Fatalf("B10-P2-4 缺少对临时索引就绪态跳过 DROP/CREATE 的守卫分支")
	}
}
