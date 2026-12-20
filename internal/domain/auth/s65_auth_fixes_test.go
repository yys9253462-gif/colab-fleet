package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestS65_P2_076_A29_05_PrivBucketMergeSingleReleaseAndSnapshot(t *testing.T) {
	t.Run("满表切回主表必须合并预留桶失败计数严禁突破10次上限", func(t *testing.T) {
		svc := openTestAuthService(t)
		ctx := context.Background()
		if _, _, err := svc.SetupAdmin(ctx, "S65-Correct-Admin-Pass!"); err != nil {
			t.Fatalf("初始化管理员失败：%v", err)
		}

		// 填满 2048 个公网已锁定来源：其中第 0 条即将过期，其余 2047 条保持 3 分钟锁定。
		now := time.Now()
		svc.limitMu.Lock()
		for i := 0; i < loginMaxTrackedKeys; i++ {
			ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
			ts := make([]time.Time, loginMaxFailures)
			for j := range ts {
				ts[j] = now
			}
			svc.failures[ip] = ts
			if i == 0 {
				svc.lockedUntil[ip] = now.Add(80 * time.Millisecond)
			} else {
				svc.lockedUntil[ip] = now.Add(3 * time.Minute)
			}
		}
		svc.limitMu.Unlock()

		// 满表期间本机回环 127.0.0.1 连续错密码 9 次，应记入独立预留桶。
		for i := 0; i < 9; i++ {
			_, _, _, err := svc.Login(ctx, "wrong-pass", "127.0.0.1")
			if !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("第 %d 次错密码预期返回 ErrInvalidCredentials，实际 %v", i+1, err)
			}
		}

		// 1) 快照必须包含预留桶里的本机回环记录，且与 ClearAllLockouts 计数口径一致（先查快照）。
		snap, err := svc.LockoutsSnapshotContext(ctx)
		if err != nil {
			t.Fatalf("读取锁定快照失败：%v", err)
		}
		foundLoopback := false
		for _, item := range snap {
			if item.MaskedSource == "本机回环" && item.FailedAttempts == 9 {
				foundLoopback = true
				break
			}
		}
		if !foundLoopback {
			t.Fatalf("LockoutsSnapshotContext 存在监控盲区，遗漏了预留桶内的本机回环失败记录（快照总数=%d）", len(snap))
		}

		// 2) 等待 1 条公网锁定过期腾出 1 个主表空位，第 10 次错密码必须合并预留桶 9 次计数立即触发锁定！
		time.Sleep(110 * time.Millisecond)
		_, _, retrySec, err := svc.Login(ctx, "wrong-pass", "127.0.0.1")
		if !errors.Is(err, ErrRateLimited) || retrySec <= 0 {
			t.Fatalf("主表空出槽位后第 10 次错密码未合并预留桶计数，被绕过至更高上限：err=%v retrySec=%d", err, retrySec)
		}
	})

	t.Run("预占归还仅扣减对应来源桶绝不双倍释放", func(t *testing.T) {
		svc := openTestAuthService(t)
		ctx := context.Background()
		now := time.Now()
		privKey := loopbackPrivKey("127.0.0.1")

		svc.limitMu.Lock()
		svc.failures["127.0.0.1"] = []time.Time{now, now, now}
		svc.privFailures[privKey] = []time.Time{now, now}
		svc.limitMu.Unlock()

		// 未初始化状态下登录会先预占再因 ErrNotInitialized 归还：归还前后总失败数应严格保持不变，绝不能双桶同扣！
		_, _, _, err := svc.Login(ctx, "any-pass", "127.0.0.1")
		if !errors.Is(err, ErrNotInitialized) {
			t.Fatalf("未初始化登录预期返回 ErrNotInitialized，实际 %v", err)
		}

		svc.limitMu.Lock()
		totalAfter := len(svc.failures["127.0.0.1"]) + len(svc.privFailures[privKey])
		svc.limitMu.Unlock()
		if totalAfter != 5 {
			t.Fatalf("单次预占归还发生双桶误扣：归还前总失败数=5，归还后总失败数=%d", totalAfter)
		}
	})

	t.Run("预留桶触发锁定后快照条数与清空返回条数完全一致", func(t *testing.T) {
		svc := openTestAuthService(t)
		ctx := context.Background()
		if _, _, err := svc.SetupAdmin(ctx, "S65-Correct-Admin-Pass-2!"); err != nil {
			t.Fatalf("初始化管理员失败：%v", err)
		}
		now := time.Now()
		svc.limitMu.Lock()
		for i := 0; i < loginMaxTrackedKeys; i++ {
			ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
			ts := make([]time.Time, loginMaxFailures)
			for j := range ts {
				ts[j] = now
			}
			svc.failures[ip] = ts
			svc.lockedUntil[ip] = now.Add(3 * time.Minute)
		}
		svc.limitMu.Unlock()

		// 回环 10 次错密码触发预留桶锁定
		for i := 0; i < loginMaxFailures; i++ {
			_, _, _, _ = svc.Login(ctx, "wrong-pass", "127.0.0.1")
		}

		snap, err := svc.LockoutsSnapshotContext(ctx)
		if err != nil {
			t.Fatalf("读取锁定快照失败：%v", err)
		}
		cleared, err := svc.ClearAllLockoutsContext(ctx)
		if err != nil {
			t.Fatalf("清空锁定失败：%v", err)
		}
		if len(snap) != cleared {
			t.Fatalf("快照条数(%d)与清空返回条数(%d)不一致，预留桶未纳入监控快照", len(snap), cleared)
		}
	})
}
