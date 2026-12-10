package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestQueuedAccountSyncHonorsDeadline(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	endFirst := errors.New("测试同步已释放")
	svc, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		entered <- struct{}{}
		<-release
		return nil, endFirst
	}))
	account, err := svc.CreateAccount(context.Background(), AccountCreateInput{
		Alias: "同步排队", Email: "sync@example.invalid",
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	start := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := svc.SyncAccount(ctx, account.ID, "test")
			done <- err
		}()
		return done
	}
	first := start(context.Background())
	select {
	case <-entered:
	case err := <-first:
		close(release)
		t.Fatalf("首个同步提前退出：%v", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("首个同步未进入客户端工厂")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	second := start(ctx)
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("等待同一账号同步得到 %v，应返回超时", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("等待中的同步已超时，仍被上一个同步阻塞")
		close(release)
		<-first
		<-second
		return
	}
	close(release)
	if err := <-first; !errors.Is(err, endFirst) {
		t.Fatalf("等待者超时影响了首个同步：%v", err)
	}
	select {
	case <-entered:
		t.Error("已取消的同步仍然构造了云端客户端")
	default:
	}
}

func TestAccountViewsReadWithWriterOccupied(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "读写分离", Email: "read@example.invalid"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 12.3456, ValidDays: 30}, "test"); err != nil {
		t.Fatal(err)
	}
	writer, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	t.Run("列表", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		list, err := svc.ListAccounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if list.Total != 1 || list.Items[0].CUBalance != 12.3456 || len(list.Items[0].Batches) != 1 {
			t.Fatal("列表未返回已提交的余额与批次")
		}
	})
	t.Run("详情", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		account, err := svc.GetAccount(ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if account.CUBalance != 12.3456 || len(account.Batches) != 1 {
			t.Fatal("详情未返回已提交的余额与批次")
		}
	})
}

func TestSyncAllDistinguishesLookupFailureFromMissingAccount(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	input := SyncAllInputBody{AccountIDs: []string{"missing"}}
	result, err := svc.SyncAllAccounts(ctx, input, "test")
	if err != nil || result == nil || len(result.Items) != 1 || result.Items[0].Status != "not_found" {
		t.Fatalf("缺失账号应有明确的逐项结果：%v，%v", result, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.SyncAllAccounts(ctx, input, "test"); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的目标查询未返回取消错误：%v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if result, err := svc.SyncAllAccounts(context.Background(), input, "test"); err == nil || result != nil {
		t.Fatalf("数据库已关闭，批量同步却返回了逐项结果：%v，%v", result, err)
	}
}
