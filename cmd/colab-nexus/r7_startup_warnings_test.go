// 本文件验证第 7 轮启动摘要 PostgreSQL 脱敏展示及多角色拆分启动架构预警逻辑。
package main

import (
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestFormatServeStartupLogPostgresMasking(t *testing.T) {
	sqliteLine := formatServeStartupLog(core.Settings{
		Host:   "127.0.0.1",
		Port:   18765,
		Role:   core.RoleAll,
		Mode:   core.ModeLive,
		DBPath: "/var/lib/nexus/nexus_v2.db",
	})
	if !strings.Contains(sqliteLine, "数据库=/var/lib/nexus/nexus_v2.db") {
		t.Fatalf("SQLite 启动日志应打印本地 DBPath，实际: %s", sqliteLine)
	}

	pgLine := formatServeStartupLog(core.Settings{
		Host:        "0.0.0.0",
		Port:        18765,
		Role:        core.RoleGateway,
		Mode:        core.ModeLive,
		DBPath:      "/should/not/appear/nexus_v2.db",
		DatabaseURL: "postgres://nexus:FAKE-PG-PASS-TEST-ONLY@pg.internal:5432/colab_nexus?sslmode=require",
	})
	if strings.Contains(pgLine, "FAKE-PG-PASS-TEST-ONLY") {
		t.Fatalf("PostgreSQL 启动日志泄露了明文密码: %s", pgLine)
	}
	if strings.Contains(pgLine, "/should/not/appear/nexus_v2.db") {
		t.Fatalf("连接 PostgreSQL 时不应误打印本地 DBPath: %s", pgLine)
	}
	if !strings.Contains(pgLine, "PostgreSQL(postgres://nexus:***@pg.internal:5432/colab_nexus)") {
		t.Fatalf("PostgreSQL 启动日志缺少脱敏目标地址: %s", pgLine)
	}
}

func TestSplitRoleStartupWarnings(t *testing.T) {
	// 单体角色 all 不应报拆分架构预警。
	if warns := splitRoleWarnings(core.Settings{Role: core.RoleAll}); len(warns) != 0 {
		t.Fatalf("单体角色 all 不应触发拆分架构预警，实际: %v", warns)
	}

	// 拆分角色缺 PG 且缺 Redis 应同时输出两条中文架构预警。
	for _, role := range []core.ProcessRole{core.RoleControl, core.RoleGateway, core.RoleWorker} {
		warns := splitRoleWarnings(core.Settings{Role: role})
		if len(warns) != 2 {
			t.Fatalf("拆分角色 %s 缺 PG/Redis 应产生 2 条预警，实际 %d: %v", role, len(warns), warns)
		}
		joined := strings.Join(warns, "\n")
		if !strings.Contains(joined, "PostgreSQL") || !strings.Contains(joined, "Redis") || !strings.Contains(joined, "[架构预警]") {
			t.Fatalf("拆分角色 %s 预警内容不完整: %s", role, joined)
		}
	}

	// 配齐 PostgreSQL 与 Redis 的拆分角色应零预警。
	cleanWarns := splitRoleWarnings(core.Settings{
		Role:        core.RoleWorker,
		DatabaseURL: "postgres://nexus:FAKE-PASS-TEST-ONLY@127.0.0.1:5432/nexus",
		RedisURL:    "redis://127.0.0.1:6379/0",
	})
	if len(cleanWarns) != 0 {
		t.Fatalf("已配齐 PG 与 Redis 时不应触发预警，实际: %v", cleanWarns)
	}
}
