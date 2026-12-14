package accounts

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 在保险箱序列化合成凭据时同步执行，避免依赖文件大小或调度时序。
type transferProbe func()

func (p transferProbe) MarshalJSON() ([]byte, error) {
	p()
	return []byte("true"), nil
}

func transferCLIAccount(alias string) transferAccount {
	return transferAccount{
		Alias: alias,
		Email: alias + "@example.invalid",
		CLIFiles: map[string]string{
			"settings.json": "e30=",
			".local/share/python_keyring/keyring_pass.cfg": base64.StdEncoding.EncodeToString([]byte("[google_2Dcolab_2Dcli]\noauth_5ftoken = FAKE-PREP-TOKEN-TEST-ONLY\n")),
		},
	}
}

func checkTransferProfiles(t *testing.T, dir string, want int) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "cli_profiles"))
	if want == 0 && os.IsNotExist(err) {
		return
	}
	qaTransferCheck(t, err)
	if len(entries) != want {
		t.Fatalf("CLI 目录有 %d 项，预期 %d 项", len(entries), want)
	}
}

func TestTransferPreparationLeavesWriterAvailable(t *testing.T) {
	svc, store, dir := qaTransferEnv(t)
	first, second := transferCLIAccount("first"), transferCLIAccount("second")
	called := false
	second.Credentials = map[string]any{"probe": transferProbe(func() {
		called = true
		checkTransferProfiles(t, dir, 2) // 临时目录与同名的外部回收租约。
		var reserved int
		if err := store.SQL.QueryRow("SELECT COUNT(*) FROM cli_account_environments WHERE result_status='expired' AND account_id IS NULL").Scan(&reserved); err != nil || reserved != 1 {
			t.Errorf("未持久登记中断可回收的暂存目录 %d %v", reserved, err)
		}
		before := store.SQL.Stats()
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "手动录入", Email: first.Email}, "test")
		t.Logf("写连接占用 %d/%d，手动录入耗时 %v，等待次数 %d", before.InUse, before.MaxOpenConnections, time.Since(start), store.SQL.Stats().WaitCount-before.WaitCount)
		if err != nil || before.InUse != 0 {
			t.Errorf("迁移准备期间写连接不可用，错误类型 %T", err)
		}
	})}
	out, _, err := svc.importTransferRows(t.Context(), []transferAccount{first, second})
	qaTransferCheck(t, err)
	if !called || out.Created != 1 || out.Skipped != 1 || out.Items[0].Result != "skipped" || out.Items[1].Result != "created" {
		t.Fatal("未在提交前重新核对已录入的邮箱")
	}
	checkTransferProfiles(t, dir, 1)
}

func TestTransferPreparationCleanup(t *testing.T) {
	t.Run("事务开启失败", func(t *testing.T) {
		svc, store, dir := qaTransferEnv(t)
		qaTransferCheck(t, store.SQL.Close())
		_, _, err := svc.importTransferRows(t.Context(), []transferAccount{transferCLIAccount("first")})
		if err == nil {
			t.Fatal("写池已关闭，导入应失败")
		}
		checkTransferProfiles(t, dir, 0)
	})
	t.Run("取消", func(t *testing.T) {
		svc, _, dir := qaTransferEnv(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		row := transferCLIAccount("cancel")
		row.Credentials = map[string]any{"probe": transferProbe(cancel)}
		_, _, err := svc.importTransferRows(ctx, []transferAccount{transferCLIAccount("first"), row})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消未返回预期错误，错误类型 %T", err)
		}
		checkTransferProfiles(t, dir, 0)
	})
	t.Run("关联回滚", func(t *testing.T) {
		svc, store, dir := qaTransferEnv(t)
		_, err := store.SQL.Exec("CREATE TRIGGER fail_link BEFORE UPDATE OF storage_account_id ON accounts BEGIN SELECT RAISE(ABORT,'test'); END")
		qaTransferCheck(t, err)
		a, b := transferCLIAccount("a"), transferCLIAccount("b")
		a.StorageEmail, b.Role = b.Email, "storage"
		_, _, err = svc.importTransferRows(t.Context(), []transferAccount{a, b})
		if err == nil {
			t.Fatal("存储绑定出错后仍然提交")
		}
		checkTransferProfiles(t, dir, 0)
	})
	t.Run("逐项失败和查重", func(t *testing.T) {
		svc, store, dir := qaTransferEnv(t)
		_, err := store.SQL.Exec("CREATE TRIGGER fail_cli BEFORE UPDATE OF account_id ON cli_account_environments WHEN (SELECT alias FROM accounts WHERE id=NEW.account_id)='bad' BEGIN SELECT RAISE(ABORT,'test'); END")
		qaTransferCheck(t, err)
		large, bad, good, dup := transferCLIAccount("large"), transferCLIAccount("bad"), transferCLIAccount("good"), transferCLIAccount("dup")
		maxPayload := make([]byte, transferMaxCLIBytes)
		for i := range maxPayload {
			maxPayload[i] = 'A'
		}
		large.CLIFiles["extra"] = base64.StdEncoding.EncodeToString(maxPayload)
		good.CLIFiles = map[string]string{
			".local/share/python_keyring/keyring_pass.cfg": base64.StdEncoding.EncodeToString(maxPayload) + "\r\n",
		}
		bad.Email, dup.Email = good.Email, good.Email
		dup.CLIFiles["broken"] = "!"
		out, _, err := svc.importTransferRows(t.Context(), []transferAccount{large, bad, good, dup})
		qaTransferCheck(t, err)
		if out.Created != 1 || out.Failed != 2 || out.Skipped != 1 || out.Items[2].Result != "created" || out.Items[3].Result != "skipped" {
			t.Fatal("超限、写入失败或重复邮箱处理有误")
		}
		checkTransferProfiles(t, dir, 1)
		profile, err := svc.NativeCLIProfile(t.Context(), out.Items[2].AccountID)
		qaTransferCheck(t, err)
		info, err := os.Stat(filepath.Join(profile, filepath.FromSlash(targetTransferOSPath(".local/share/python_keyring/keyring_pass.cfg"))))
		qaTransferCheck(t, err)
		if info.Size() != transferMaxCLIBytes {
			t.Fatal("刚好达到上限的 CLI 文件未完整保留")
		}
	})
}
