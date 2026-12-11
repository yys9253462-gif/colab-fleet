package proxies

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func openImportTestStore(t *testing.T, path string) *db.Store {
	t.Helper()
	store, err := db.Open(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestConcurrentSubscriptionAdmission(t *testing.T) {
	// 节点仅用作导入元数据，不执行测活，订阅下载只会访问本地 httptest 服务。
	const content = "http://93.184.216.34:8080#fixture"
	for _, tc := range []struct {
		name  string
		seed  int
		paste bool
		want  error
	}{
		{"相同链接", 0, false, ErrConflict},
		{"相同粘贴内容", 0, true, ErrConflict},
		{"不同链接竞争最后一个名额", MaxTotalSubscriptions - 1, false, ErrLimitExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			path := filepath.Join(tmp, "admission.db")
			stores := []*db.Store{openImportTestStore(t, path), openImportTestStore(t, path)}
			control := openImportTestStore(t, path)
			for i := 0; i < tc.seed; i++ {
				_, err := control.SQL.ExecContext(t.Context(), `INSERT INTO proxy_subscriptions(id,name,source_type,created_at,updated_at) VALUES(?, ?, 'content','','')`, fmt.Sprint(i), fmt.Sprint(i))
				if err != nil {
					t.Fatal(err)
				}
			}

			entered, release := make(chan struct{}, 2), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				entered <- struct{}{}
				select {
				case <-release:
					fmt.Fprintln(w, content)
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			vault := core.NewVaultWithSecret(tmp, t.Name())
			var unblock func()
			if tc.paste {
				// WAL 读查询可并行；与两个服务不同的连接先占住写事务。
				tx, err := control.SQL.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				unblock = func() { _ = tx.Rollback() }
			} else {
				unblock = func() { close(release) }
			}
			results := make(chan error, 2)
			for i, store := range stores {
				svc := NewService(store, vault, WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}))
				input := CreateSubscriptionInput{Name: fmt.Sprintf("fixture-%d", i), URL: server.URL}
				if tc.seed != 0 {
					input.URL += fmt.Sprintf("/%d", i)
				}
				if tc.paste {
					input.URL = ""
					input.Content = content
				}
				go func() { _, err := svc.CreateSubscription(ctx, input, "test"); results <- err }()
			}
			if tc.paste {
				for _, store := range stores {
					for ctx.Err() == nil {
						probe, stop := context.WithTimeout(ctx, 50*time.Millisecond)
						var one int
						err := store.SQL.QueryRowContext(probe, "SELECT 1").Scan(&one)
						stop()
						if errors.Is(err, context.DeadlineExceeded) {
							break
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					if ctx.Err() != nil {
						t.Fatal("导入未到达并发写入阶段")
					}
				}
			} else {
				for range stores {
					select {
					case <-entered:
					case <-ctx.Done():
						t.Fatal("两个订阅下载应能并行完成")
					}
				}
			}
			unblock()
			var accepted, rejected int
			for range stores {
				select {
				case err := <-results:
					switch {
					case err == nil:
						accepted++
					case errors.Is(err, tc.want):
						rejected++
					default:
						t.Fatalf("导入返回意外错误：%v", err)
					}
				case <-ctx.Done():
					t.Fatal("并发导入未按时返回")
				}
			}
			var subs, nodes int
			if err := control.SQL.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM proxy_subscriptions),(SELECT COUNT(*) FROM proxy_nodes)`).Scan(&subs, &nodes); err != nil {
				t.Fatal(err)
			}
			if accepted != 1 || rejected != 1 || subs != tc.seed+1 || nodes != 1 {
				t.Fatalf("已接收=%d 已拒绝=%d 订阅=%d 节点=%d，预期 1/1/%d/1", accepted, rejected, subs, nodes, tc.seed+1)
			}
		})
	}
}
