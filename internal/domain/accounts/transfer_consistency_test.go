package accounts

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func qaTransferEnv(t *testing.T) (*Service, *db.Store, string) {
	t.Helper()
	return transferEnv(t, strings.Repeat("q", 36), WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "qa.invalid"}))
}

func qaTransferCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("合成数据准备或读取失败 %T", err)
	}
}

func qaTransferCreate(t *testing.T, s *Service, role string, amount float64, linked *string) *AccountOut {
	t.Helper()
	a, err := s.CreateAccount(t.Context(), AccountCreateInput{
		Alias: role, Email: role + "@example.invalid", Role: role, CUBalance: amount, StorageAccountID: linked,
	}, "test")
	qaTransferCheck(t, err)
	return a
}

func qaTransferExport(t *testing.T, s *Service) CredentialImportInput {
	t.Helper()
	e, err := s.ExportCredentials(t.Context(), "", "test")
	qaTransferCheck(t, err)
	return CredentialImportInput{Bundle: e.Bundle}
}

func qaTransferRestore(t *testing.T, s *Service, in CredentialImportInput) *AccountOut {
	t.Helper()
	r, err := s.ImportCredentials(t.Context(), in, "test")
	qaTransferCheck(t, err)
	if r.Created != 1 || r.Failed != 0 {
		t.Fatalf("新建 %d 失败 %d", r.Created, r.Failed)
	}
	out, err := s.GetAccount(t.Context(), r.Items[0].AccountID)
	qaTransferCheck(t, err)
	return out
}

func TestQAClaudeTransferStorageBinding(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "normal"
		if fail {
			name = "write-error"
		}
		t.Run(name, func(t *testing.T) {
			src, _, _ := qaTransferEnv(t)
			dst, store, _ := qaTransferEnv(t)
			a := qaTransferCreate(t, src, "storage", 0, nil)
			qaTransferCreate(t, src, "compute", 10, &a.ID)
			if fail {
				_, err := store.SQL.Exec("CREATE TRIGGER qa_fail BEFORE UPDATE OF storage_account_id ON accounts BEGIN SELECT RAISE(ABORT,'synthetic failure'); END")
				qaTransferCheck(t, err)
			}
			in := qaTransferExport(t, src)
			r, err := dst.ImportCredentials(t.Context(), in, "test")
			if fail {
				if err == nil || r.Created != 0 {
					t.Fatal("关联错误时应回滚整次导入")
				}
				var rows int
				qaTransferCheck(t, store.SQL.QueryRow("SELECT COUNT(*) FROM accounts").Scan(&rows))
				if rows != 0 {
					t.Fatal("绑定写入失败后仍残留账号")
				}
				_, err = store.SQL.Exec("DROP TRIGGER qa_fail")
				qaTransferCheck(t, err)
				r, err = dst.ImportCredentials(t.Context(), in, "test")
			}
			qaTransferCheck(t, err)
			var count int
			qaTransferCheck(t, store.SQL.QueryRow("SELECT COUNT(*) FROM accounts c JOIN accounts s ON c.storage_account_id=s.id WHERE c.role='compute' AND s.role='storage'").Scan(&count))
			if count != 1 || r.Created != 2 || r.Failed != 0 || r.Skipped != 0 {
				t.Fatal("首次导入或故障解除后重试未恢复存储绑定")
			}
		})
	}
}

// 只包裹测试库的查询接口，在读账号和批次之间准确排入一次正常补录，或模拟批次迭代中断。
type qaReadConnector struct {
	d         driver.Driver
	file      string
	before    func() error
	interrupt bool
}

func (c qaReadConnector) Driver() driver.Driver { return c.d }

func (c qaReadConnector) Connect(ctx context.Context) (driver.Conn, error) {
	real, err := c.d.Open(c.file)
	if err != nil {
		return nil, err
	}
	return &qaReadConn{real, c}, nil
}

type qaReadConn struct {
	driver.Conn
	c qaReadConnector
}

func (c *qaReadConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if tx, ok := c.Conn.(driver.ConnBeginTx); ok {
		return tx.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *qaReadConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	batches := strings.Contains(q, "FROM cu_batches")
	if batches && c.c.before != nil {
		if err := c.c.before(); err != nil {
			return nil, err
		}
	}
	r, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if batches && c.c.interrupt && err == nil {
		return &qaReadRows{r, false}, nil
	}
	return r, err
}

type qaReadRows struct {
	driver.Rows
	started bool
}

func (r *qaReadRows) Next(values []driver.Value) error {
	if r.started {
		return errors.New("synthetic read interruption")
	}
	r.started = true
	return r.Rows.Next(values)
}

func qaWrapTransferReader(t *testing.T, st *db.Store, before func() error, interrupt bool) {
	t.Helper()
	ro := st.ReadSQL
	tmp := sql.OpenDB(qaReadConnector{d: st.SQL.Driver(), file: st.DSN, before: before, interrupt: interrupt})
	st.ReadSQL = tmp
	t.Cleanup(func() { st.ReadSQL = ro; _ = tmp.Close() })
}

func TestQAClaudeTransferConsistentSnapshot(t *testing.T) {
	src, store, _ := qaTransferEnv(t)
	dst, _, _ := qaTransferEnv(t)
	a := qaTransferCreate(t, src, "compute", 100, nil)
	once := false
	qaWrapTransferReader(t, store, func() error {
		if once {
			return nil
		}
		once = true
		_, err := src.AddBatch(t.Context(), a.ID, AddBatchInput{GrantedCU: 5}, "test")
		return err
	}, false)
	in := qaTransferExport(t, src)
	if !once {
		t.Fatal("夹具未命中")
	}
	p, err := openTransfer(in.Bundle, "")
	qaTransferCheck(t, err)
	got := qaTransferRestore(t, dst, in)
	if got.CUTotalGranted != got.CUBalance || got.CUBalance != p.Accounts[0].CUBalance {
		t.Errorf("导出时补录5 CU，文件余额 %.2f，导入后余额 %.2f，累计授信 %.2f，批次数 %d", p.Accounts[0].CUBalance, got.CUBalance, got.CUTotalGranted, len(got.Batches))
	}
}

func TestQAClaudeTransferInterruptedBatchRead(t *testing.T) {
	src, store, _ := qaTransferEnv(t)
	dst, _, _ := qaTransferEnv(t)
	a := qaTransferCreate(t, src, "compute", 100, nil)
	_, err := src.AddBatch(t.Context(), a.ID, AddBatchInput{GrantedCU: 5}, "test")
	qaTransferCheck(t, err)
	qaWrapTransferReader(t, store, nil, true)
	e, err := src.ExportCredentials(t.Context(), "", "test")
	if err != nil {
		return
	}
	got := qaTransferRestore(t, dst, CredentialImportInput{Bundle: e.Bundle})
	t.Errorf("批次迭代中断却返回成功，2 批次→%d，余额 105→%.2f，授信 %.2f", len(got.Batches), got.CUBalance, got.CUTotalGranted)
}

func TestQAClaudeTransferDuplicateBindings(t *testing.T) {
	src, _, _ := qaTransferEnv(t)
	dst, store, _ := qaTransferEnv(t)
	now := time.Now().UTC().Truncate(time.Second)
	src.clock = func() time.Time { return now }
	st1 := qaTransferCreate(t, src, "storage", 0, nil)
	st2, err := src.CreateAccount(t.Context(), AccountCreateInput{Alias: "storage2", Email: "storage2@example.invalid", Role: "storage"}, "test")
	qaTransferCheck(t, err)
	a := qaTransferCreate(t, src, "compute", 50, &st1.ID)
	now = now.Add(time.Second)
	b, err := src.CreateAccount(t.Context(), AccountCreateInput{Alias: "compute2", Email: "second@example.invalid", Role: "compute", StorageAccountID: &st2.ID}, "test")
	qaTransferCheck(t, err)
	_, err = src.UpdateAccount(t.Context(), b.ID, AccountUpdateInput{Email: &a.Email}, "test")
	if err != nil {
		t.Skip("当前源版本不支持同邮箱历史记录")
	}
	out, err := dst.ImportCredentials(t.Context(), qaTransferExport(t, src), "test")
	qaTransferCheck(t, err)
	var newAlias string
	qaTransferCheck(t, store.SQL.QueryRow("SELECT st.alias FROM accounts c JOIN accounts st ON st.id=c.storage_account_id WHERE c.alias='compute'").Scan(&newAlias))
	if newAlias != st1.Alias {
		t.Errorf("源账号绑定 %s，迁移到 %s；已跳过 %d 条同邮箱历史记录，却采用了被跳过记录的存储绑定", st1.Alias, newAlias, out.Skipped)
	}
}

func TestQAClaudeTransferControl(t *testing.T) {
	src, _, _ := qaTransferEnv(t)
	dst, _, _ := qaTransferEnv(t)
	a := qaTransferCreate(t, src, "compute", 100, nil)
	_, err := src.AddBatch(t.Context(), a.ID, AddBatchInput{GrantedCU: 5.0599, ValidDays: 30}, "test")
	qaTransferCheck(t, err)
	got := qaTransferRestore(t, dst, qaTransferExport(t, src))
	if got.CUBalance != 105.0599 || got.CUTotalGranted != 105.0599 || len(got.Batches) != 2 {
		t.Fatal("普通两笔授信回读失败")
	}
}
