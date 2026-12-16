// 本文件为账号域全量修复（P-01~P-07、P-13、S-01 及 ACC-P2-1~6）的行为回归单元测试套件。
package accounts

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestR29P01RemapTransferPathCrossPlatform 验证跨平台 CLI 密钥环与配置文件重映射及 web-adc.json 大小写归一化。
func TestR29P01RemapTransferPathCrossPlatform(t *testing.T) {
	if got, ok := safeTransferPath("Web-ADC.json"); !ok || got != "web-adc.json" {
		t.Fatalf("safeTransferPath 必须规范化 Web-ADC.json 为小写，实际 got=%q ok=%v", got, ok)
	}
	if got, ok := safeTransferPath("WEB-ADC.JSON"); !ok || got != "web-adc.json" {
		t.Fatalf("safeTransferPath 必须规范化 WEB-ADC.JSON 为小写，实际 got=%q ok=%v", got, ok)
	}

	cases := []struct {
		src  string
		goos string
		want string
	}{
		{".local/share/Python Keyring/keyring_pass.cfg", "linux", ".local/share/python_keyring/keyring_pass.cfg"},
		{"AppData/Local/Python Keyring/keyring_pass.cfg", "linux", ".local/share/python_keyring/keyring_pass.cfg"},
		{"Library/Application Support/python_keyring/keyring_pass.cfg", "linux", ".local/share/python_keyring/keyring_pass.cfg"},
		{".local/share/python_keyring/keyring_pass.cfg", "windows", ".local/share/Python Keyring/keyring_pass.cfg"},
		{"Library/Application Support/python_keyring/keyring_pass.cfg", "windows", ".local/share/Python Keyring/keyring_pass.cfg"},
		{".local/share/python_keyring/keyring_pass.cfg", "darwin", "Library/Application Support/python_keyring/keyring_pass.cfg"},
		{"AppData/Local/Python Keyring/crypted_pass.cfg", "darwin", "Library/Application Support/python_keyring/crypted_pass.cfg"},
		{"AppData/Local/colab-cli/settings.json", "linux", ".config/colab-cli/settings.json"},
		{".config/colab-cli/settings.json", "windows", ".local/share/colab-cli/settings.json"},
		{".config/colab-cli/settings.json", "darwin", "Library/Application Support/colab-cli/settings.json"},
		{"Web-ADC.json", "linux", "web-adc.json"},
		{"settings.json", "linux", "settings.json"},
	}
	for _, tc := range cases {
		if got := remapTransferPathForOS(tc.src, tc.goos); got != tc.want {
			t.Errorf("remapTransferPathForOS(%q, %q) = %q，期望 %q", tc.src, tc.goos, got, tc.want)
		}
	}
}

// TestR29P01ImportRejectsIncompleteAndCollisionAndNormalizesWebADC 验证导入侧对称校验非空凭据、拒绝路径冲突并规范化 web-adc.json。
func TestR29P01ImportRejectsIncompleteAndCollisionAndNormalizesWebADC(t *testing.T) {
	ctx := t.Context()

	t.Run("仅含settings.json的原生CLI残缺包必须拒绝且不残留目录", func(t *testing.T) {
		dst, store, dir := qaTransferEnv(t)
		bundle, err := plainTransfer(transferPayload{
			Accounts: []transferAccount{{
				Alias:    "残缺原生号",
				Email:    "incomplete-native@example.invalid",
				Role:     "compute",
				Tier:     "free",
				CLIFiles: map[string]string{"settings.json": base64.StdEncoding.EncodeToString([]byte(`{}`))},
			}},
		}, dst.now())
		if err != nil {
			t.Fatal(err)
		}
		res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(bundle)}, "admin")
		if err != nil {
			t.Fatalf("逐项校验失败不应中止整批解析: %v", err)
		}
		if res.Created != 0 || res.Failed != 1 || !strings.Contains(res.Items[0].Message, "keyring_pass.cfg") {
			t.Fatalf("仅含 settings.json 的残缺包应被拒绝，实际=%+v", res)
		}
		var cnt int
		if err := store.SQL.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("拒绝残缺包后不应写入账号，cnt=%d err=%v", cnt, err)
		}
		checkTransferProfiles(t, dir, 0)
	})

	t.Run("空白密钥环与仅含配置的网页CLI包必须拒绝", func(t *testing.T) {
		dst, _, dir := qaTransferEnv(t)
		bundle, err := plainTransfer(transferPayload{
			Accounts: []transferAccount{
				{
					Alias: "空白密钥环",
					Email: "blank-key@example.invalid",
					Role:  "compute",
					Tier:  "free",
					CLIFiles: map[string]string{
						".local/share/python_keyring/keyring_pass.cfg": base64.StdEncoding.EncodeToString([]byte("  \n\t ")),
					},
				},
				{
					Alias:       "无凭据网页CLI",
					Email:       "nowebadc@example.invalid",
					Role:        "compute",
					Tier:        "free",
					Credentials: map[string]any{"colab_api": "public_v1beta", "mode": "live", "google_email": "nowebadc@example.invalid"},
					CLIFiles:    map[string]string{"settings.json": base64.StdEncoding.EncodeToString([]byte(`{}`))},
				},
			},
		}, dst.now())
		if err != nil {
			t.Fatal(err)
		}
		res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(bundle)}, "admin")
		if err != nil || res.Created != 0 || res.Failed != 2 {
			t.Fatalf("两类无非空凭据残缺包都必须拒绝，实际 res=%+v err=%v", res, err)
		}
		checkTransferProfiles(t, dir, 0)
	})

	t.Run("大小写变体Web-ADC.json规范化为小写且同包路径冲突被拒绝", func(t *testing.T) {
		dst, _, dir := qaTransferEnv(t)
		webADCRaw := base64.StdEncoding.EncodeToString([]byte(`{"type":"authorized_user","refresh_token":"FAKE-WEB-ADC-TEST-ONLY"}`))
		keyRaw := base64.StdEncoding.EncodeToString([]byte("[google_2Dcolab_2Dcli]\noauth_5ftoken = FAKE-KEY-TEST-ONLY\n"))
		bundle, err := plainTransfer(transferPayload{
			Accounts: []transferAccount{
				{
					Alias:       "大写WebADC",
					Email:       "upper-adc@example.invalid",
					Role:        "compute",
					Tier:        "free",
					Credentials: map[string]any{"colab_api": "public_v1beta", "mode": "live", "google_email": "upper-adc@example.invalid"},
					CLIFiles:    map[string]string{"Web-ADC.json": webADCRaw},
				},
				{
					Alias: "双平台密钥环冲突",
					Email: "dup-keyring@example.invalid",
					Role:  "compute",
					Tier:  "free",
					CLIFiles: map[string]string{
						".local/share/Python Keyring/keyring_pass.cfg":  keyRaw,
						"AppData/Local/Python Keyring/keyring_pass.cfg": keyRaw,
					},
				},
			},
		}, dst.now())
		if err != nil {
			t.Fatal(err)
		}
		res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(bundle)}, "admin")
		if err != nil || res.Created != 1 || res.Failed != 1 {
			t.Fatalf("大写 Web-ADC 应规范化落盘，同包冲突应拒绝，实际 res=%+v err=%v", res, err)
		}
		profileDir, err := dst.ManagedCLIProfile(ctx, res.Items[0].AccountID)
		if err != nil || profileDir == "" {
			t.Fatalf("规范化后的网页 CLI 账号应可正常读取目录: dir=%q err=%v", profileDir, err)
		}
		if _, err := os.Stat(filepath.Join(profileDir, "web-adc.json")); err != nil {
			t.Fatalf("Web-ADC.json 必须以小写 web-adc.json 落盘: %v", err)
		}
		checkTransferProfiles(t, dir, 1)
	})
}

// TestR29P02SingleCardDelayedBillingAcross72hWindow 验证单卡停机后经中途同步推进观测时间、随后谷歌延迟出账仍准确归属停机卡。
func TestR29P02SingleCardDelayedBillingAcross72hWindow(t *testing.T) {
	for _, tc := range []struct {
		name           string
		runDur         time.Duration
		delayAfterSync time.Duration
		cuRate         float64
		consumed       float64
		withStoppedCol bool
	}{
		{"单卡运行10分钟停机冲回后20分钟出账", 10 * time.Minute, 20 * time.Minute, 12.0, 2.0, false},
		{"单卡运行3小时冲回后延迟12小时出账超短窗上限仍归账", 3 * time.Hour, 12 * time.Hour, 1.96, 5.88, false},
		{"带stopped_at列且改备注推进updated_at仍以stopped_at护账", 30 * time.Minute, 25 * time.Minute, 12.0, 6.0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, _, _ := newTestEnv(t, core.ModeLive)
			ctx := t.Context()
			if tc.withStoppedCol {
				// 若测试库尚未运行 0031 迁移则按需补列；已运行 0031 时直接复用现有 stopped_at 列。
				_, _ = store.SQL.ExecContext(ctx, `ALTER TABLE pool_nodes ADD COLUMN stopped_at TEXT NOT NULL DEFAULT ''`)
			}
			base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			t0 := base
			t1 := t0.Add(tc.runDur)
			t2 := t1.Add(5 * time.Minute)
			t3 := t2.Add(tc.delayAfterSync)

			if _, err := store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES('acc','单卡号','single@example.invalid',?,?)`, formatISOUTC(t0), formatISOUTC(t0)); err != nil {
				t.Fatal(err)
			}
			runReconcile := func(at time.Time, bal, rate float64) float64 {
				t.Helper()
				tx, err := store.SQL.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				logged, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", bal, rate, true, at)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				return logged
			}

			// T0: 首次同步余额 100 CU，随后开机并运行至 T1 停机确认（无任何常驻陪跑卡！）。
			runReconcile(t0, 100, tc.cuRate)
			if tc.withStoppedCol {
				// 故意把 updated_at 推进到 T3+10天 模拟改备注或刷新干扰，检验 stopped_at 优先级。
				if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,verified_stopped,mode,created_at,stopped_at,updated_at,last_heartbeat_at)
					VALUES('node-single','唯一云卡','acc','colab','L4',?,'stopped',1,'live',?,?,?,?)`,
					tc.cuRate, formatISOUTC(t0), formatISOUTC(t1), formatISOUTC(t3.Add(240*time.Hour)), formatISOUTC(t1)); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,verified_stopped,mode,created_at,updated_at,last_heartbeat_at)
					VALUES('node-single','唯一云卡','acc','colab','L4',?,'stopped',1,'live',?,?,?)`,
					tc.cuRate, formatISOUTC(t0), formatISOUTC(t1), formatISOUTC(t1)); err != nil {
					t.Fatal(err)
				}
			}
			// T1: 停机结算扣本地批次并写估算流水。
			tx, err := store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := deductCUFIFOExec(ctx, tx, "acc", tc.consumed, t1); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_records(id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,mode,note,created_at)
				VALUES('est-1','acc','单卡号','node-single','L4',10,?,'live','节点停机估算补记：单卡测试',?)`, tc.consumed, formatISOUTC(t1)); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			// T2: 谷歌尚未出账，同步返回 100 CU、燃速 0，触发冲回并推进 last_cu_observed_at=T2, rate=0。
			runReconcile(t2, 100, 0)

			// T3: 谷歌正式延迟出账，余额降至 100 - consumed，当前无活跃卡、燃速仍为 0。
			logged := runReconcile(t3, round4(100-tc.consumed), 0)
			if round4(logged) != round4(tc.consumed) {
				t.Fatalf("延迟出账实扣应归属唯一停机卡 %.4f CU，实际 logged=%.4f", tc.consumed, logged)
			}

			var netConsumed, adjSum float64
			var syncNodeID string
			if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0), COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id='acc'`).Scan(&netConsumed, &adjSum); err != nil {
				t.Fatal(err)
			}
			if round4(netConsumed) != round4(tc.consumed) || adjSum != 0 {
				t.Fatalf("账本净耗应为 %.4f 且零余额调整，实际 net=%.4f adj=%.4f", tc.consumed, netConsumed, adjSum)
			}
			if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(node_id,'') FROM ledger_records WHERE account_id='acc' AND note LIKE ?`, LiveBalanceSyncLedgerNotePrefix+"%").Scan(&syncNodeID); err != nil || syncNodeID != "node-single" {
				t.Fatalf("官方同步实扣未绑定到停机单卡 node-single: got=%q err=%v", syncNodeID, err)
			}
		})
	}

	t.Run("余额暴跌超过停机卡生命周期上限仍必须落入余额调整", func(t *testing.T) {
		_, store, _, _ := newTestEnv(t, core.ModeLive)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		t1 := t0.Add(10 * time.Minute)
		t2 := t1.Add(5 * time.Minute)
		t3 := t2.Add(20 * time.Minute)
		_, _ = store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES('acc','暴跌护栏','drop@example.invalid',?,?)`, formatISOUTC(t0), formatISOUTC(t0))
		_, _ = store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,verified_stopped,mode,created_at,updated_at,last_heartbeat_at)
			VALUES('tiny-card','短时T4','acc','colab','T4',1.96,'stopped',1,'live',?,?,?)`, formatISOUTC(t0), formatISOUTC(t1), formatISOUTC(t1))

		reconcile := func(at time.Time, bal float64) float64 {
			tx, err := store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			got, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", bal, 0, true, at)
			if err != nil {
				t.Fatal(err)
			}
			_ = tx.Commit()
			return got
		}
		reconcile(t2, 150)
		// 短时 T4 仅运行 10 分钟（含 30 分钟宽限上限仅 ~1.31 CU），突降 100 CU 绝不能误扣到该卡。
		if got := reconcile(t3, 50); got != 0 {
			t.Fatalf("超限暴跌不应归属停机卡，期望 logged=0 实际=%.4f", got)
		}
		var adj float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id='acc'`).Scan(&adj); err != nil || adj != -100 {
			t.Fatalf("超限暴跌应写入 -100 余额调整，实际 adj=%.4f err=%v", adj, err)
		}
	})
}

// TestR29P05PruneExhaustedBatchSingleCardNoDoubleCount 验证单卡无常驻陪跑卡时“停机扣空→清批→冲回→延迟出账”零双重记账且累计授信零虚增。
func TestR29P05PruneExhaustedBatchSingleCardNoDoubleCount(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := base
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	_, err := store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES('acc','清批单卡号','prune-single@example.invalid',?,?)`, formatISOUTC(base), formatISOUTC(base))
	if err != nil {
		t.Fatal(err)
	}
	reconcile := func(at time.Time, bal, rate float64) float64 {
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", bal, rate, true, at)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	reconcile(base, 5.0, 12.0)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET cu_total_granted=100 WHERE id='acc'`); err != nil {
		t.Fatal(err)
	}
	t1 := base.Add(25 * time.Minute)
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,verified_stopped,mode,created_at,updated_at,last_heartbeat_at)
		VALUES('solo-card','唯一L4','acc','colab','L4',12.0,'stopped',1,'live',?,?,?)`, formatISOUTC(base), formatISOUTC(t1), formatISOUTC(t1)); err != nil {
		t.Fatal(err)
	}
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deductCUFIFOExec(ctx, tx, "acc", 5.0, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_records(id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,mode,note,created_at)
		VALUES('est-solo','acc','清批单卡号','solo-card','L4',25,5.0,'live','节点停机估算补记：唯一卡',?)`, formatISOUTC(t1)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	now = t1.Add(time.Minute)
	if n, err := svc.DeleteExpiredBatches(ctx, "acc", "admin"); err != nil || n != 1 {
		t.Fatalf("清批应删除唯一已耗尽批次，n=%d err=%v", n, err)
	}

	// 延迟出账前同步返回 5.0 CU -> len(batches)==0 && target>0，应先冲回 5.0，累计授信保持 100。
	t2 := t1.Add(3 * time.Minute)
	reconcile(t2, 5.0, 0)
	var granted float64
	if err := store.Reader().QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id='acc'`).Scan(&granted); err != nil || round4(granted) != 100 {
		t.Fatalf("清批冲回后累计授信不应虚增，期望 100 实际 %.4f err=%v", granted, err)
	}

	// 延迟出账扣款降至 0 -> 仍归属 solo-card，账本净耗恰好 5.0，累计授信仍 100。
	t3 := t2.Add(15 * time.Minute)
	if logged := reconcile(t3, 0, 0); round4(logged) != 5.0 {
		t.Fatalf("清批冲回后延迟出账应准确记实扣 5.0，实际 %.4f", logged)
	}
	var net, adj float64
	_ = store.Reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0), COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id='acc'`).Scan(&net, &adj)
	_ = store.Reader().QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id='acc'`).Scan(&granted)
	if round4(net) != 5.0 || adj != 0 || round4(granted) != 100 {
		t.Fatalf("最终账目不平: net=%.4f adj=%.4f granted=%.4f", net, adj, granted)
	}
}

// TestR29P03UpdateAccountBlocksBoundOAuthAndDuplicateEmail 验证 UpdateAccount 拦截已绑定 OAuth 账号改邮箱并执行全表邮箱查重。
func TestR29P03UpdateAccountBlocksBoundOAuthAndDuplicateEmail(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)

	accA, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "普通甲", Email: "alpha@example.invalid"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	accB, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "普通乙", Email: "beta@example.invalid"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// 1. 普通账号修改邮箱为另一普通账号同邮箱（大小写不同）必须被拦截（不再仅限 CLI 账号）。
	dupEmail := "ALPHA@example.invalid"
	if _, err := svc.UpdateAccount(ctx, accB.ID, AccountUpdateInput{Email: &dupEmail}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("修改为其他普通账号同邮箱应返回 ErrConflict，实际=%v", err)
	}
	// 修改为全新未占用邮箱允许成功。
	newEmail := "beta-new@example.invalid"
	updatedB, err := svc.UpdateAccount(ctx, accB.ID, AccountUpdateInput{Email: &newEmail}, "admin")
	if err != nil || updatedB.Email != newEmail {
		t.Fatalf("改为全新邮箱应成功: out=%+v err=%v", updatedB, err)
	}

	// 2. 给 accA 写入 google_account_bindings 绑定记录，验证禁止直接篡改邮箱，但原样传相同邮箱放行。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key,google_subject_hash) VALUES(?, 'live', 'alpha@example.invalid', 'hash-a')`, accA.ID); err != nil {
		t.Fatal(err)
	}
	otherEmail := "tampered@example.invalid"
	if _, err := svc.UpdateAccount(ctx, accA.ID, AccountUpdateInput{Email: &otherEmail}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("已绑定 google_account_bindings 的 OAuth 账号禁止改邮箱，实际=%v", err)
	}
	sameCaseEmail := "ALPHA@example.invalid"
	note := "仅改备注不改邮箱"
	if _, err := svc.UpdateAccount(ctx, accA.ID, AccountUpdateInput{Email: &sameCaseEmail, Note: &note}, "admin"); err != nil {
		t.Fatalf("未变更邮箱仅更新其他字段应放行，实际=%v", err)
	}
}

// TestR29P04ReauthorizeBackfillsNullSubjectHash 验证缺失 google_subject_hash（NULL）的历史/迁移 OAuth 账号可成功定向重授权并回填哈希。
func TestR29P04ReauthorizeBackfillsNullSubjectHash(t *testing.T) {
	ctx := t.Context()
	f := &bindingOAuthFixture{
		email:   "nullsub@example.invalid",
		subject: "real-subject-001",
		scope:   colab.GoogleDriveFileScope,
		token:   "FAKE-REAUTH-TOKEN-TEST-ONLY",
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture", ClientSecret: "fixture-secret", RedirectURI: "https://site.invalid/callback"}),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }),
	)

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "早期迁移号", Email: f.email, Role: "storage"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET status='expired', last_error='旧令牌失效' WHERE id=?`, acc.ID); err != nil {
		t.Fatal(err)
	}
	// 写入缺失 google_subject_hash（NULL）的绑定行，复现早期迁移包场景。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key,google_subject_hash) VALUES(?, 'live', ?, NULL)`, acc.ID, strings.ToLower(f.email)); err != nil {
		t.Fatal(err)
	}

	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", ReauthorizeAccountID: acc.ID}, "admin")
	if err != nil {
		t.Fatalf("启动缺失主体哈希账号重授权失败: %v", err)
	}
	done, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "fixture-code"}, "admin")
	if err != nil {
		t.Fatalf("缺失 google_subject_hash 的账号定向重授权不得死锁: %v", err)
	}
	if done.Account.ID != acc.ID || done.Account.Status != "active" || done.Account.LastError != nil {
		t.Fatalf("重授权后应恢复 active 状态并清理旧报错，实际=%+v", done.Account)
	}

	var storedHash sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT google_subject_hash FROM google_account_bindings WHERE account_id=?`, acc.ID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	wantHash := (&oauthBinding{subject: "real-subject-001"}).subjectHash()
	if !storedHash.Valid || storedHash.String != wantHash {
		t.Fatalf("定向重授权未安全回填 google_subject_hash: got=%+v want=%q", storedHash, wantHash)
	}

	// 回填后，再拿不同 Google 主体尝试定向重授权必须被拦截。
	f.subject = "attacker-subject-002"
	start2, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", ReauthorizeAccountID: acc.ID}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start2.SessionID, State: start2.State, Code: "fixture-code-2"}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("回填哈希后换用不同主体必须拒绝，实际=%v", err)
	}
}

// TestR29P06SystemDefaultProxyFailureBlocksDirectConnect 验证系统默认出口代理解析或解密失败时全链路阻断直连谷歌。
func TestR29P06SystemDefaultProxyFailureBlocksDirectConnect(t *testing.T) {
	ctx := t.Context()
	var colabCalls, oauthCalls atomic.Int32
	grant := &bindingOAuthFixture{email: "p06@example.invalid", subject: "sub-p06", scope: colab.GoogleDriveFileScope, token: "FAKE-AT-TEST-ONLY"}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture-id", ClientSecret: "fixture-secret", RedirectURI: "https://site.invalid/callback"}),
		WithColabClientFactory(func(string) (ColabAPI, error) {
			colabCalls.Add(1)
			return stagedSyncResponse{balance: 10, rate: 0}, nil
		}),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) {
			oauthCalls.Add(1)
			return grant, nil
		}),
	)

	// 1. 未配置默认代理时应返回空串无错。
	if p, err := svc.resolveSystemDefaultProxy(ctx); err != nil || p != "" {
		t.Fatalf("未配置默认代理应返回空串无错: p=%q err=%v", p, err)
	}

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "默认代理风控号",
		Email: "p06-sync@example.invalid",
		CredentialsJSON: map[string]any{
			"access_token": "FAKE-AT-TEST-ONLY",
			"expires_at":   svc.now().Add(time.Hour).Format(time.RFC3339),
		},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	pkceStart, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "PKCE风控号", Role: "storage"}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	// 写入损坏密文与损坏 JSON 逐一测试。
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"密文损坏", `"corrupted-ciphertext-not-valid"`},
		{"JSON损坏", `{broken-json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('default_proxy_encrypted', ?, ?)`, tc.raw, core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
			colabCalls.Store(0)
			oauthCalls.Store(0)

			if _, err := svc.resolveSystemDefaultProxy(ctx); err == nil {
				t.Fatal("损坏的默认代理必须返回显式错误")
			}
			if _, err := svc.accountEgressProxy(ctx, acc.ID); err == nil {
				t.Fatal("accountEgressProxy 在默认代理异常时必须返回错误")
			}
			if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err == nil {
				t.Fatal("EnsureAccountAccess 在默认代理异常时必须阻断")
			}
			if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err == nil {
				t.Fatal("SyncAccount 在默认代理异常时必须阻断")
			}
			if colabCalls.Load() != 0 {
				t.Fatalf("默认代理异常时绝不能回退直连构造 Colab 客户端，实际调用 %d 次", colabCalls.Load())
			}
			if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: pkceStart.SessionID, State: pkceStart.State, Code: "code-1"}, "admin"); err == nil {
				t.Fatal("ExchangeOAuthPKCE 在默认代理异常时必须阻断")
			}
			if oauthCalls.Load() != 0 {
				t.Fatalf("默认代理异常时绝不能回退直连构造 OAuth 客户端，实际调用 %d 次", oauthCalls.Load())
			}

			// VerifyCLIProfile 同样必须阻断并返回 unavailable。
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			profDir := filepath.Join(t.TempDir(), "p06-cli-prof")
			if err := os.MkdirAll(profDir, 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(profDir, 0o700)
			t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
			t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", profDir)
			if st := svc.VerifyCLIProfile(ctx); st.Status != "unavailable" || !strings.Contains(st.Message, "默认出口代理") {
				t.Fatalf("VerifyCLIProfile 遇默认代理异常应阻断并返回明确提示，实际=%+v", st)
			}
		})
	}
}

// TestR29P07CleanupCLIEnvironmentsIsolatesFailuresAndUnblocksOps 验证单目录清理失败不阻断其余目录清理、全池对账与新建环境。
func TestR29P07CleanupCLIEnvironmentsIsolatesFailuresAndUnblocksOps(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) {
			return stagedSyncResponse{balance: 10, rate: 0}, nil
		}),
	)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	// 1. 构造一个坏 ID 过期记录（必触发 cleanupExpiredCLIEnvironment 报错）与一个正常过期环境目录。
	goodEnv, err := svc.startCLIEnvironment(ctx, "可清理环境")
	if err != nil {
		t.Fatal(err)
	}
	goodDir, err := checkedCLIProfile(svc.settings.DataDir, goodEnv.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	past := formatISOUTC(now.Add(-time.Hour))
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO cli_account_environments(id,alias,expires_at,result_status) VALUES('bad-invalid-id','坏目录',?,'expired')`, past); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET expires_at=? WHERE id=?`, past, goodEnv.EnvironmentID); err != nil {
		t.Fatal(err)
	}

	// cleanupCLIEnvironments 应返回聚合错误，但同时必须把 goodEnv 清理干净。
	if cleanErr := svc.cleanupCLIEnvironments(ctx); cleanErr == nil {
		t.Fatal("存在无法清理的异常记录时应返回聚合错误")
	}
	if _, err := os.Stat(goodDir); !os.IsNotExist(err) {
		t.Fatalf("前一条清理报错不得阻断后续正常过期目录清理，目录仍存在: %v", err)
	}
	var goodRowCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM cli_account_environments WHERE id=?`, goodEnv.EnvironmentID).Scan(&goodRowCnt)
	if goodRowCnt != 0 {
		t.Fatalf("正常过期环境数据库记录应已被删除，实际=%d", goodRowCnt)
	}

	// 2. 即使 bad-invalid-id 仍残留，后台全池账单对账与创建新 CLI 环境绝不能被阻断。
	if _, err := svc.startCLIEnvironment(ctx, "故障容错新环境"); err != nil {
		t.Fatalf("单条旧环境清理失败不得阻断创建新 CLI 环境: %v", err)
	}
	recRes, err := svc.ReconcileActiveAccountsOnce(ctx)
	if err != nil || recRes == nil || !recRes.OK {
		t.Fatalf("单条旧环境清理失败不得阻断全池定时账单对账: res=%+v err=%v", recRes, err)
	}

	// 3. cli_profiles 根目录不存在时，数据库中的过期记录仍应被直接回收且不报错。
	svc2, store2, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	missingID := "cli-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	if _, err := store2.SQL.ExecContext(ctx, `INSERT INTO cli_account_environments(id,alias,expires_at,result_status) VALUES(?,'无目录过期',?,'expired')`, missingID, past); err != nil {
		t.Fatal(err)
	}
	if err := svc2.cleanupCLIEnvironments(ctx); err != nil {
		t.Fatalf("根目录不存在时应直接清理过期库记录而不报错: %v", err)
	}
	var left int
	_ = store2.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM cli_account_environments WHERE id=?`, missingID).Scan(&left)
	if left != 0 {
		t.Fatalf("无目录过期记录未被删除: left=%d", left)
	}
}

// TestR29S01ValidateProxyURLHardening 验证账号独立代理校验阻断非法协议、隐式云元数据、未授权回环及恶意 DNS 解析。
func TestR29S01ValidateProxyURLHardening(t *testing.T) {
	blocked := []string{
		"ftp://proxy.example.invalid:21",
		"file:///etc/passwd",
		"http:169.254.169.254",
		"http://proxy.example.invalid:8080/path",
		"http://proxy.example.invalid:8080?a=1",
		"http://proxy.example.invalid:8080#frag",
		"http://proxy.example.invalid:",
		"http://0.0.0.0:7890",
		"http://[::]:7890",
		"http://0x7f000001:7890",
		"http://2130706433:7890",
		"http://127.0.0.2:7890",
		"http://[::ffff:127.0.0.1]:7890",
		"http://127.0.0.1",
		"http://127.0.0.1:80",
		"http://localhost:22",
		"http://sub.localhost:7890",
		"http://ip6-localhost:7890",
		"http://[64:ff9b::169.254.169.254]:80",
		"http://[2002:a9fe:a9fe::1]:80",
		"http://[fe80::1]:80",
		"http://169.254.169.254.nip.io:80",
		"http://169-254-169-254.sslip.io:80",
		"http://sub.metadata.google.internal:80",
		"http://instance-data.ec2.internal:80",
	}
	for _, raw := range blocked {
		if _, err := validateProxyURL(raw); err == nil {
			t.Errorf("不安全或未授权代理地址必须被拦截: %q", raw)
		}
	}

	allowed := []string{
		"http://127.0.0.1:7890",
		"socks5h://u:p@[::1]:10808",
		"http://localhost:7890",
		"https://proxy.example.invalid:8443",
		"socks5://198.51.100.8:1080",
	}
	for _, raw := range allowed {
		if got, err := validateProxyURL(raw); err != nil || got != raw {
			t.Errorf("合法代理地址不应被误拦: %q -> got=%q err=%v", raw, got, err)
		}
	}

	// 验证 DNS 解析指向云元数据或本机回环的域名在入口校验即被阻断。
	origLookup := lookupProxyHostIPs
	t.Cleanup(func() { lookupProxyHostIPs = origLookup })
	lookupProxyHostIPs = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "rebind-meta.evil":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "rebind-loopback.evil":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "clean-pub.good":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		default:
			return nil, errors.New("nxdomain")
		}
	}
	if _, err := validateProxyURL("http://rebind-meta.evil:8080"); err == nil {
		t.Fatal("DNS 解析指向 169.254.169.254 的代理域名必须拦截")
	}
	if _, err := validateProxyURL("http://rebind-loopback.evil:8080"); err == nil {
		t.Fatal("DNS 解析指向 127.0.0.1 的代理域名必须拦截")
	}
	if _, err := validateProxyURL("http://clean-pub.good:8080"); err != nil {
		t.Fatalf("解析到正常公网地址的代理域名应放行: %v", err)
	}
}

// TestR29ACCP2_1SyncRechecksActiveAfterLockAndPersistsDeadlineError 验证拿锁后复核活跃态以及超时落盘 last_error。
func TestR29ACCP2_1SyncRechecksActiveAfterLockAndPersistsDeadlineError(t *testing.T) {
	ctx := t.Context()

	t.Run("等待同步锁期间账号被冻结拿锁后立即中止", func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		svc, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
			entered <- struct{}{}
			<-release
			return stagedSyncResponse{balance: 50, rate: 0}, nil
		}))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "等锁冻结号",
			Email: "freeze-wait@example.invalid",
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-AT-TEST-ONLY",
				"expires_at":   svc.now().Add(time.Hour).Format(time.RFC3339),
			},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		firstDone := make(chan error, 1)
		go func() {
			_, e := svc.SyncAccount(ctx, acc.ID, "admin")
			firstDone <- e
		}()
		<-entered

		// 第二个同步开始排队等待账号锁，随后管理员在等待期间将账号冻结。
		secondDone := make(chan error, 1)
		go func() {
			_, e := svc.SyncAccount(ctx, acc.ID, "admin")
			secondDone <- e
		}()
		time.Sleep(40 * time.Millisecond)
		frozen := "frozen"
		if _, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Status: &frozen}, "admin"); err != nil {
			t.Fatal(err)
		}
		close(release)
		<-firstDone
		if err := <-secondDone; !errors.Is(err, ErrAccountFrozen) {
			t.Fatalf("等锁期间被冻结的账号拿锁后必须返 ErrAccountFrozen，实际=%v", err)
		}
		select {
		case <-entered:
			t.Fatal("已冻结的第二个同步绝不能再触发上游云端调用")
		default:
		}
	})

	t.Run("单账号同步超时必须落盘last_error", func(t *testing.T) {
		svc, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
			return stagedSyncResponse{
				balance: 10,
				wait: func(callCtx context.Context) error {
					<-callCtx.Done()
					return callCtx.Err()
				},
			}, nil
		}))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "超时落盘号",
			Email: "timeout-err@example.invalid",
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-AT-TEST-ONLY",
				"expires_at":   svc.now().Add(time.Hour).Format(time.RFC3339),
			},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		shortCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		if _, err := svc.SyncAccount(shortCtx, acc.ID, "admin"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望返回 DeadlineExceeded，实际=%v", err)
		}
		got, err := svc.GetAccount(ctx, acc.ID)
		if err != nil || got.LastError == nil || strings.TrimSpace(*got.LastError) == "" {
			t.Fatalf("单账号同步超时后必须落盘 last_error，实际 got=%+v err=%v", got, err)
		}
	})
}

// TestR29ACCP2_2CLIAuthenticatingZombieRecoveryAndShortTTL 验证无主 authenticating 僵尸态自愈、清理锁文件及临近过期拒绝强拉子进程。
func TestR29ACCP2_2CLIAuthenticatingZombieRecoveryAndShortTTL(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := base
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	t.Cleanup(svc.Shutdown)

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	// 1. 模拟崩溃残留 authenticating 态（无进程持 .login.lock），completeCLIEnvironment 应自动探锁归位并完成登记。
	env, err := svc.startCLIEnvironment(ctx, "僵尸态自愈号")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "whoami", "Email: zombie-recover@example.invalid\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n")
	writeCLIReply(t, dir, "usage", "Current balance: 15.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")

	if _, err := store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='authenticating' WHERE id=?`, env.EnvironmentID); err != nil {
		t.Fatal(err)
	}
	comp, err := svc.completeCLIEnvironment(ctx, env.EnvironmentID)
	if err != nil || comp.Status != "registered" {
		t.Fatalf("无主 authenticating 僵尸态必须自动归位并完成登记，实际=%+v err=%v", comp, err)
	}
	if _, err := os.Stat(dir + ".login.lock"); !os.IsNotExist(err) {
		t.Fatalf("登记成功后应顺手清理 .login.lock 锁文件，实际=%v", err)
	}

	// 2. 剩余有效期不足 60 秒时，StartCLIWebLogin 应直接拒绝并提示重建环境。
	envShort, err := svc.startCLIEnvironment(ctx, "临期拒绝号")
	if err != nil {
		t.Fatal(err)
	}
	now = base.Add(29*time.Minute + 30*time.Second) // 剩余仅 30 秒
	if _, err := svc.StartCLIWebLogin(ctx, envShort.EnvironmentID, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("剩余有效期不足 60 秒时应返回 ErrConflict 提示重建，实际=%v", err)
	}
}

// TestR29ACCP2_3WebOAuthCleanupCookieAndPreTxAuthURL 验证网页 CLI 回调清除 Cookie、异常清理目录及 BuildAuthURL 前置不留孤儿会话。
func TestR29ACCP2_3WebOAuthCleanupCookieAndPreTxAuthURL(t *testing.T) {
	ctx := t.Context()

	t.Run("BuildAuthURL失败不留孤儿PKCE会话", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "cid", ClientSecret: "csec", RedirectURI: "https://panel.example.invalid/oauth/callback"}),
			WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) {
				return nil, errors.New("模拟构造 OAuth 客户端失败")
			}),
		)
		if _, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "不留孤儿号"}, "admin"); err == nil {
			t.Fatal("oauthFactory 失败应返回错误")
		}
		var cnt int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_pkce_sessions`).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("BuildAuthURL/oauthFactory 失败时不得残留孤儿会话，cnt=%d", cnt)
		}
	})

	t.Run("网页CLI回调下发MaxAge=-1清除Cookie且异常无web-adc.json残留", func(t *testing.T) {
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
		cfg := colab.OAuthConfig{ClientType: "web", ClientID: "fid", ClientSecret: "fsec", RedirectURI: "https://console.example.invalid/oauth/callback"}
		grant := &webGrantFixture{consentFixture: consentFixture{scope: colab.DefaultGoogleScopes, refresh: "fixture-bad-refresh"}}
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg), WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return grant, nil }))
		adminSvc := auth.NewService(store, 24)
		adminTok, _, err := adminSvc.SetupAdmin(ctx, "FAKE-P23-ADMIN-PASS-TEST-ONLY")
		if err != nil {
			t.Fatal(err)
		}
		router := chi.NewRouter()
		registerCLIWebOAuth(humachi.New(router, huma.DefaultConfig("web-oauth-cleanup", "test")), svc, adminSvc)
		router.Get(colab.OAuthCallbackPath, svc.OAuthCallback)

		reqStart := httptest.NewRequest(http.MethodPost, "/api/accounts/cli/oauth/start", strings.NewReader(`{"alias":"清理验证"}`))
		reqStart.Header.Set("Content-Type", "application/json")
		reqStart.Header.Set("Authorization", "Bearer "+adminTok)
		recStart := httptest.NewRecorder()
		router.ServeHTTP(recStart, reqStart)
		if recStart.Code != http.StatusOK {
			t.Fatalf("启动失败: %d %s", recStart.Code, recStart.Body.String())
		}
		var startOut CLIWebOAuthStart
		_ = json.Unmarshal(recStart.Body.Bytes(), &startOut)
		startCookie := recStart.Result().Cookies()[0]
		var state string
		_ = store.Reader().QueryRowContext(ctx, `SELECT state FROM oauth_pkce_sessions WHERE session_id=?`, startOut.SessionID).Scan(&state)

		cbReq := httptest.NewRequest(http.MethodGet, colab.OAuthCallbackPath+"?state="+url.QueryEscape(state)+"&code=fixture-code", nil)
		cbReq.AddCookie(startCookie)
		cbRec := httptest.NewRecorder()
		router.ServeHTTP(cbRec, cbReq)
		if !strings.Contains(cbRec.Header().Get("Location"), "cli_oauth=failed") {
			t.Fatalf("期望回调失败重定向，实际=%q", cbRec.Header().Get("Location"))
		}
		clearedCookie := false
		for _, c := range cbRec.Result().Cookies() {
			if c.Name == "__Host-colab-cli-"+startOut.SessionID && c.MaxAge < 0 {
				clearedCookie = true
			}
		}
		if !clearedCookie {
			t.Fatalf("回调响应应下发 MaxAge=-1 清除一次性 Cookie，实际 Set-Cookie=%v", cbRec.Header().Values("Set-Cookie"))
		}
		// 校验 cli_profiles 目录下无残留 web-adc.json 目录，且环境已标记 expired。
		checkTransferProfiles(t, svc.settings.DataDir, 0)
		var envStatus string
		_ = store.Reader().QueryRowContext(ctx, `SELECT result_status FROM cli_account_environments LIMIT 1`).Scan(&envStatus)
		if envStatus != "expired" {
			t.Fatalf("失败后的网页 CLI 环境应标记 expired，实际=%q", envStatus)
		}
	})
}

// TestR29ACCP2_4OpenTransferPassphraseAndOAuthClientChecks 验证 openTransfer 防明文旁路口令、OAuth 客户端差异与批次上限校验。
func TestR29ACCP2_4OpenTransferPassphraseAndOAuthClientChecks(t *testing.T) {
	ctx := t.Context()
	dst, _, _ := qaTransferEnv(t)

	// 1. 明文迁移包传入非空口令必须拒绝。
	plainRaw, err := plainTransfer(transferPayload{
		Accounts: []transferAccount{{Alias: "明文测试", Email: "plain@example.invalid"}},
	}, dst.now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openTransfer(string(plainRaw), "any-passphrase-123"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("明文包传非空口令应拒绝防旁路，实际=%v", err)
	}

	// 2. 同时包含 payload 与 ciphertext 的畸形混合包必须拒绝。
	var mixed map[string]any
	_ = json.Unmarshal(plainRaw, &mixed)
	mixed["ciphertext"] = "AAAA"
	mixedRaw, _ := json.Marshal(mixed)
	if _, err := openTransfer(string(mixedRaw), ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("同时含 payload 与 ciphertext 的畸形包必须拒绝，实际=%v", err)
	}

	// 3. adoptTransferOAuthClient：同 ClientID 不同 ClientSecret 返回 different；非法 ClientType 报错。
	dstWithClient, _, _ := transferEnv(t, "FAKE-P24-MASTER-TEST-ONLY-1234567890",
		WithOAuthConfigOverride(colab.OAuthConfig{ClientType: "web", ClientID: "same-id", ClientSecret: "FAKE-SECRET-OLD"}))
	if st, err := dstWithClient.adoptTransferOAuthClient(ctx, transferOAuthClient{ClientType: "web", ClientID: "same-id", ClientSecret: "FAKE-SECRET-NEW"}); err != nil || st != "different" {
		t.Fatalf("同 ClientID 不同 ClientSecret 应返回 different，实际 st=%q err=%v", st, err)
	}
	if _, err := dst.adoptTransferOAuthClient(ctx, transferOAuthClient{ClientType: "malicious", ClientID: "id-1"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("非法 client_type 应返回 ErrInvalidInput，实际=%v", err)
	}

	// 4. 批次授信额超过 MaxSingleBatchGrantedCU 必须拦截。
	hugeBatch, _ := plainTransfer(transferPayload{
		Accounts: []transferAccount{{
			Alias: "超限批次号",
			Email: "huge-batch@example.invalid",
			Batches: []transferBatch{{
				GrantedCU:   MaxSingleBatchGrantedCU + 1,
				RemainingCU: 1,
				GrantedAt:   formatISOUTC(dst.now()),
				ExpiresAt:   formatISOUTC(dst.now().Add(24 * time.Hour)),
				Note:        "超限",
			}},
		}},
	}, dst.now())
	res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(hugeBatch)}, "admin")
	if err != nil || res.Created != 0 || res.Failed != 1 {
		t.Fatalf("超限批次必须被拒绝，实际 res=%+v err=%v", res, err)
	}
}

// TestR29ACCP2_5PrecisionAndMultiCardAllocation 验证多卡分摊四位精度守恒及 SyncAllAccounts 保留微余额四位精度。
func TestR29ACCP2_5PrecisionAndMultiCardAllocation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc, _, _, _ := newTestEnv(t, core.ModeSimulation, WithClock(func() time.Time { return now }))

	// 1. SyncAllAccounts 返回的 CUBalance 保留四位精度，不将 0.001 CU 抹零。
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "微余额批量同步号",
		Email:     "tiny-syncall@example.invalid",
		CUBalance: 0.001,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	allRes, err := svc.SyncAllAccounts(ctx, SyncAllInputBody{AccountIDs: []string{acc.ID}}, "admin")
	if err != nil || len(allRes.Items) != 1 || allRes.Items[0].CUBalance == nil || *allRes.Items[0].CUBalance != 0.001 {
		t.Fatalf("SyncAllAccounts 不得将 0.001 CU 截断为 0，实际=%+v err=%v", allRes, err)
	}

	// 2. 三张同权重活跃卡分摊 1.0000 CU（除不尽 0.3333+0.3333+0.3334），实写明细之和必须精确等于 1.0000。
	_, liveStore, _, _ := newTestEnv(t, core.ModeLive)
	t0 := formatISOUTC(now.Add(-time.Hour))
	_, _ = liveStore.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES('m-acc','多卡号','multi@example.invalid',?,?)`, t0, t0)
	for _, nid := range []string{"n1", "n2", "n3"} {
		_, _ = liveStore.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,mode,created_at,updated_at,last_heartbeat_at)
			VALUES(?,?,'m-acc','colab','T4',2.0,'running','live',?,?,?)`, nid, nid, t0, t0, t0)
	}
	tx, err := liveStore.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	logged, err := writeBalanceSyncLedgerTx(ctx, tx, "m-acc", 10.0, 9.0, 1.0, 6.0, formatISOUTC(now), formatISOUTC(now), t0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id='m-acc'`).Scan(&sum)
	if math.Abs(logged-1.0) > 1e-6 || math.Abs(sum-logged) > 1e-6 {
		t.Fatalf("多卡分摊返回值与实际落库明细之和必须精确守恒: logged=%.6f sum=%.6f", logged, sum)
	}
}

type singleFlightOAuthMock struct {
	OAuthAPI
	mu            sync.Mutex
	calls         int
	seenSecret    string
	refreshDelay  time.Duration
	accessCounter int
}

func (m *singleFlightOAuthMock) RefreshToken(_ context.Context, _, _, _, clientSecret string) (*colab.TokenResponse, error) {
	if m.refreshDelay > 0 {
		time.Sleep(m.refreshDelay)
	}
	m.mu.Lock()
	m.calls++
	m.seenSecret = clientSecret
	m.accessCounter++
	idx := m.accessCounter
	m.mu.Unlock()
	return &colab.TokenResponse{
		AccessToken:  "FAKE-FRESH-ACCESS-" + string(rune('0'+idx)) + "-TEST-ONLY",
		RefreshToken: "FAKE-ROTATED-REFRESH-TEST-ONLY",
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}, nil
}

// TestR29ACCP2_6TokenRefreshSingleFlightSecretRotationAndVerifyLock 验证令牌刷新单飞、密钥轮换解冻与 VerifyCLIProfile 目录锁。
func TestR29ACCP2_6TokenRefreshSingleFlightSecretRotationAndVerifyLock(t *testing.T) {
	ctx := t.Context()

	t.Run("并发临期令牌刷新单飞且使用站点最新ClientSecret", func(t *testing.T) {
		mock := &singleFlightOAuthMock{refreshDelay: 80 * time.Millisecond}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithOAuthConfigOverride(colab.OAuthConfig{
				ClientType:   "web",
				ClientID:     "site-client-id",
				ClientSecret: "FAKE-NEW-ROTATED-SECRET-TEST-ONLY",
				RedirectURI:  "https://panel.example.invalid/oauth/callback",
			}),
			WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return mock, nil }),
		)
		// 写入历史账号凭据：内含已过期的 access_token 以及旧版冻结的 client_secret。
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "单飞轮换号",
			Email: "sf-rotate@example.invalid",
			CredentialsJSON: map[string]any{
				"colab_api":     "public_v1beta",
				"client_id":     "site-client-id",
				"client_secret": "FAKE-OLD-FROZEN-SECRET-TEST-ONLY",
				"access_token":  "FAKE-EXPIRED-ACCESS-TEST-ONLY",
				"refresh_token": "FAKE-REFRESH-TEST-ONLY",
				"expires_at":    svc.now().Add(-time.Minute).Format(time.RFC3339),
			},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}

		const workers = 8
		var wg sync.WaitGroup
		tokens := make([]string, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				tok, _, _, e := svc.EnsureAccountAccess(ctx, acc.ID)
				tokens[idx], errs[idx] = tok, e
			}(i)
		}
		close(start)
		wg.Wait()

		for i, e := range errs {
			if e != nil || tokens[i] != "FAKE-FRESH-ACCESS-1-TEST-ONLY" {
				t.Fatalf("协程 %d 获取刷新令牌异常: tok=%q err=%v", i, tokens[i], e)
			}
		}
		mock.mu.Lock()
		calls, seenSecret := mock.calls, mock.seenSecret
		mock.mu.Unlock()
		if calls != 1 {
			t.Fatalf("8 协程并发刷新临期令牌应受单飞保护仅调用 1 次上游刷新，实际=%d 次", calls)
		}
		if seenSecret != "FAKE-NEW-ROTATED-SECRET-TEST-ONLY" {
			t.Fatalf("同 ClientID 刷新应使用站点最新 ClientSecret，实际=%q", seenSecret)
		}
		// 确认回写库中的密文已清理旧静态 client_secret。
		var enc string
		_ = store.Reader().QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, acc.ID).Scan(&enc)
		var saved map[string]any
		if err := svc.vault.DecryptJSON(enc, &saved); err != nil {
			t.Fatal(err)
		}
		if _, hasOldSecret := saved["client_secret"]; hasOldSecret {
			t.Fatalf("刷新成功后应解除旧静态 client_secret 冻结，实际仍存在")
		}
	})

	t.Run("VerifyCLIProfile尊重目录操作锁并返回busy", func(t *testing.T) {
		svc, _, _, _ := newTestEnv(t, core.ModeLive)
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		profDir := filepath.Join(t.TempDir(), "locked-cli-prof")
		if err := os.MkdirAll(profDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(profDir, 0o700)
		t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
		t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", profDir)

		// 预先持有 .nexus-operation.lock 模拟活跃抢卡/同步任务。
		lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(profDir, ".nexus-operation.lock"))
		if err != nil || !ok {
			t.Fatalf("测试预占目录锁失败: ok=%v err=%v", ok, err)
		}
		defer lease.Close()

		got := svc.VerifyCLIProfile(ctx)
		if got.Status != "busy" {
			t.Fatalf("目标目录操作锁被占用时 VerifyCLIProfile 应返回 busy，实际=%+v", got)
		}
	})
}

// TestR29P13SyncReviveRestoresKeepAliveAndClearsHeartbeatFailed 验证定时账号同步复活未核实停机云卡时补开保活并清空心跳失败与停机时间。
func TestR29P13SyncReviveRestoresKeepAliveAndClearsHeartbeatFailed(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	earlier := formatISOUTC(now.Add(-time.Hour))
	upstream := stagedSyncResponse{
		balance: 90,
		rate:    2.0,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-revive-p13", Accelerator: "T4"}},
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "复活保活号",
		Email:     "revive-p13@example.invalid",
		CUBalance: 90,
		CredentialsJSON: map[string]any{
			"access_token": "FAKE-AT-P13-TEST-ONLY",
			"expires_at":   now.Add(time.Hour).Format(time.RFC3339),
		},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
		id,name,account_id,source_type,mode,status,verified_stopped,gpu_type,colab_endpoint,
		keep_alive_enabled,heartbeat_failed_at,stopped_at,last_heartbeat_at,created_at,updated_at,runtime_started_at
	) VALUES('node-p13','待复活卡',?,'colab','live','stopped',0,'T4-16GB','ep-revive-p13',0,?,?,?,?,?,?)`,
		acc.ID, earlier, earlier, earlier, earlier, earlier, earlier); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.SyncAccount(ctx, acc.ID, "system_billing_reconcile"); err != nil {
		t.Fatalf("同步复活失败: %v", err)
	}
	var status, stoppedAt string
	var keepAlive int
	var hbFailed sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, keep_alive_enabled, heartbeat_failed_at, COALESCE(stopped_at,'') FROM pool_nodes WHERE id='node-p13'`).
		Scan(&status, &keepAlive, &hbFailed, &stoppedAt); err != nil {
		t.Fatal(err)
	}
	if status != "running" || keepAlive != 1 || hbFailed.Valid || stoppedAt != "" {
		t.Fatalf("复活未核实停机卡后必须恢复 running/keep_alive_enabled=1 并清空 heartbeat_failed_at 与 stopped_at，实际 status=%q keep=%d hbFailed=%+v stoppedAt=%q", status, keepAlive, hbFailed, stoppedAt)
	}
}
