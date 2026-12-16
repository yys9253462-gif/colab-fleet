//go:build windows

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestR45P1DesktopUpdateRenewsAndApprovesSuspendedRaces 验证桌面自更新前续期挂起租约至 now+5m，以及就绪后立即解除挂起为 -1。
func TestR45P1DesktopUpdateRenewsAndApprovesSuspendedRaces(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "nexus_v2.db")
	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}

	nearExpire := time.Now().Add(30 * time.Second).Unix()
	pendingReview := `{"Owned":{"AccountID":"acc-win","Claim":{"Kind":"cli","Endpoint":"m-s-win-owned"}}}`
	for _, stmt := range []struct {
		id, status, owner, review string
		lease                     int64
	}{
		{"suspended-normal", "queued", "", "", nearExpire},
		{"suspended-owned", "queued", "", pendingReview, nearExpire},
		{"still-running", "running", "owner-1", "", nearExpire},
	} {
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO racer_tasks(id,name,status,max_attempts,zero_cu_t4,created_at,owner_id,suspend_requested,review_json)
			 VALUES(?,?,?,0,0,?,?,?,?)`,
			stmt.id, stmt.id, stmt.status, core.UTCNowISO(), stmt.owner, stmt.lease, stmt.review,
		); err != nil {
			t.Fatalf("写入任务 %s 失败: %v", stmt.id, err)
		}
	}

	// 1. 备份前续期：普通已挂起任务租约应刷新至约 now + 5m；待登记胜卡与运行中任务不受影响。
	beforeRenew := time.Now()
	renewedUntil, err := renewPanelRacesSuspension(ctx, store)
	if err != nil {
		t.Fatalf("renewPanelRacesSuspension 失败: %v", err)
	}
	if renewedUntil < beforeRenew.Add(4*time.Minute+50*time.Second).Unix() {
		t.Fatalf("续期租约截止时间不足 5 分钟: got=%d", renewedUntil)
	}
	var gotNormal, gotOwned, gotRunning int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='suspended-normal'`).Scan(&gotNormal); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='suspended-owned'`).Scan(&gotOwned); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='still-running'`).Scan(&gotRunning); err != nil {
		t.Fatal(err)
	}
	if gotNormal != renewedUntil {
		t.Fatalf("普通已挂起任务未续期至新租约: got=%d want=%d", gotNormal, renewedUntil)
	}
	if gotOwned != nearExpire || gotRunning != nearExpire {
		t.Fatalf("续期误改了待登记胜卡或运行中任务: owned=%d running=%d want=%d", gotOwned, gotRunning, nearExpire)
	}

	// 2. 模拟更新助手在 waitDesktopReady 通过后经数据目录调用 approveDesktopSuspendedRaces 放行恢复。
	approveDesktopSuspendedRaces(dataDir)

	if err := store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='suspended-normal'`).Scan(&gotNormal); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='suspended-owned'`).Scan(&gotOwned); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='still-running'`).Scan(&gotRunning); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	if gotNormal != -1 {
		t.Fatalf("桌面更新就绪后已挂起任务 suspend_requested 必须置为 -1，实际 %d", gotNormal)
	}
	if gotOwned != nearExpire || gotRunning != nearExpire {
		t.Fatalf("解除挂起误改了待登记胜卡或运行中任务: owned=%d running=%d", gotOwned, gotRunning)
	}

	// 3. 核验 desktop_apply_windows.go 中 ApplyDesktopUpdate 的三条 waitDesktopReady 通过分支均已接入 approveDesktopSuspendedRaces。
	src, err := os.ReadFile("desktop_apply_windows.go")
	if err != nil {
		t.Fatalf("读取 desktop_apply_windows.go 失败: %v", err)
	}
	if cnt := strings.Count(string(src), "approveDesktopSuspendedRaces(data)"); cnt < 3 {
		t.Fatalf("ApplyDesktopUpdate 三条 waitDesktopReady 通过分支均须调用 approveDesktopSuspendedRaces(data)，实际仅 %d 处", cnt)
	}
}
