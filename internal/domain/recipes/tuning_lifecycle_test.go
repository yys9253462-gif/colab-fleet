package recipes

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func tuningFixture(t *testing.T) (*Service, *db.Store, *stubExecutor, http.Handler, string, RecipeDeploymentOut) {
	t.Helper()
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	svc, store, _, token, executor, router := setupTestEnv(t, core.ModeLive)
	node := "fixture-tune"
	insertTestNode(t, store, node, "调参演练", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &node}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	return svc, store, executor, router, token, dep
}

type tuningState struct {
	tuning, status                      string
	deployments, enabledKeys, successes int
}

func readTuningState(t *testing.T, store *db.Store, id string) tuningState {
	t.Helper()
	var s tuningState
	if err := store.Reader().QueryRow(`SELECT runtime_tuning_json,status,
		(SELECT COUNT(*) FROM recipe_deployments),(SELECT COUNT(*) FROM gateway_keys WHERE enabled=1),
		(SELECT COUNT(*) FROM audit_logs WHERE action IN ('deployment.tuning','deployment.reconfigure') AND status='ok')
		FROM recipe_deployments WHERE id=?`, id).Scan(&s.tuning, &s.status, &s.deployments, &s.enabledKeys, &s.successes); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTuningRoutesRejectInactiveDeployments(t *testing.T) {
	for _, kind := range []string{"停服", "已替换", "失败"} {
		for _, op := range []struct{ name, method, path, body string }{
			{"热调", "PATCH", "tuning", `{"steps":24}`},
			{"重配热调", "POST", "reconfigure", `{"runtime_tuning":{"steps":24}}`},
			{"引擎重配", "POST", "reconfigure", `{"params":{"port":9876},"force_override":true}`},
		} {
			t.Run(kind+"/"+op.name, func(t *testing.T) {
				svc, store, executor, router, token, dep := tuningFixture(t)
				var replacement RecipeDeploymentOut
				var err error
				switch kind {
				case "停服":
					_, err = svc.StopDeployment(t.Context(), dep.ID, "test")
				case "已替换":
					replacement, err = svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: dep.RecipeID, NodeID: &dep.NodeID, ReplaceExisting: true}, "", "test")
				case "失败":
					_, err = store.SQL.Exec("UPDATE recipe_deployments SET status='failed' WHERE id=?", dep.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				before := readTuningState(t, store, dep.ID)
				calls := len(executor.calls)
				req := httptest.NewRequest(op.method, "/api/recipes/deployments/"+dep.ID+"/"+op.path, bytes.NewBufferString(op.body))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				resp := httptest.NewRecorder()
				router.ServeHTTP(resp, req)
				if resp.Code != http.StatusConflict {
					t.Errorf("旧部署操作应返回 409，实际 HTTP %d", resp.Code)
				}
				if after := readTuningState(t, store, dep.ID); after != before || len(executor.calls) != calls {
					t.Errorf("历史记录被修改或产生额外调用：部署数 %d→%d，远端测试执行器 %d→%d，成功审计 %d→%d", before.deployments, after.deployments, calls, len(executor.calls), before.successes, after.successes)
				}
				if replacement.ID != "" && !core.IsActiveDeploymentStatus(readTuningState(t, store, replacement.ID).status) {
					t.Error("当前替代部署被干扰")
				}
			})
		}
	}
}

func TestHotTuningUsesNodeOperationLock(t *testing.T) {
	svc, store, executor, _, _, dep := tuningFixture(t)
	_, release, err := svc.lockNodeOperation(t.Context(), dep.Mode, dep.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := readTuningState(t, store, dep.ID)
	calls := len(executor.calls)
	steps := 24
	if _, err := svc.UpdateDeploymentTuning(t.Context(), dep.ID, RuntimeTuningConfig{Steps: &steps}, "", "test"); !errors.Is(err, ErrConflict) {
		t.Errorf("同卡已有部署操作时，热调应返回冲突，实际 %v", err)
	}
	if before != readTuningState(t, store, dep.ID) || len(executor.calls) != calls {
		t.Error("未取得节点锁却改动了部署")
	}
}

func TestTuningDoesNotWriteIfStoppedBeforeCommit(t *testing.T) {
	for _, method := range []string{"热调", "重配热调"} {
		t.Run(method, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			original := readTuningState(t, store, dep.ID)
			tx, err := store.SQL.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec("UPDATE recipe_deployments SET status='stopped' WHERE id=?", dep.ID); err != nil {
				t.Fatal(err)
			}
			waiting := store.SQL.Stats().WaitCount
			done := make(chan error, 1)
			go func() {
				steps := 24
				cfg := RuntimeTuningConfig{Steps: &steps}
				if method == "热调" {
					_, err := svc.UpdateDeploymentTuning(t.Context(), dep.ID, cfg, "", "test")
					done <- err
					return
				}
				_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{RuntimeTuning: &cfg}, "", "test")
				done <- err
			}()
			deadline := time.Now().Add(3 * time.Second)
			for store.SQL.Stats().WaitCount == waiting && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if store.SQL.Stats().WaitCount == waiting {
				t.Fatal("调参未到达数据库写入阶段")
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, ErrConflict) {
				t.Errorf("写入前已停服，实际返回 %v", err)
			}
			after := readTuningState(t, store, dep.ID)
			if after.tuning != original.tuning || after.successes != original.successes {
				t.Error("迟到的保存改变了历史配置或写入成功审计")
			}
		})
	}
}

func TestEngineReloadCannotReviveDeploymentStoppedInFlight(t *testing.T) {
	for _, at := range []string{"清理后", "重载回执前"} {
		t.Run(at, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			calls := 0
			svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				calls++
				if at == "清理后" && calls == 1 || at == "重载回执前" && calls == 2 {
					if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='stopped' WHERE id=?", dep.ID); err != nil {
						t.Fatal(err)
					}
				}
				return "ok", "", 0, nil
			})
			_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 9876}, ForceOverride: true}, "", "test")
			if !errors.Is(err, ErrConflict) {
				t.Errorf("已停服的部署不能被迟到的重载回执重新上线，实际 %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "已自动清理节点") != (at == "重载回执前") {
				t.Errorf("孤儿进程清理提示与实际下发的重载阶段不符，err=%v", err)
			}
			expected := 3 // 清理旧端口 + 新端口重载 + 写库失败后自动清理新端口孤儿进程
			if at == "清理后" {
				expected = 1
			}
			after := readTuningState(t, store, dep.ID)
			if calls != expected || after.deployments != 1 || after.successes != 0 || after.status != "stopped" {
				t.Errorf("已有停服回执，测试执行器被调用 %d 次（期望 %d），部署数 %d，成功审计 %d", calls, expected, after.deployments, after.successes)
			}
		})
	}
}

func TestHotTuningPreservesActiveDeploymentStates(t *testing.T) {
	svc, store, executor, _, _, dep := tuningFixture(t)
	for i, status := range core.ActiveDeploymentStatuses {
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status=? WHERE id=?", status, dep.ID); err != nil {
			t.Fatal(err)
		}
		calls := len(executor.calls)
		steps := 24 + i
		cfg := RuntimeTuningConfig{Steps: &steps}
		out, err := svc.UpdateDeploymentTuning(t.Context(), dep.ID, cfg, "", "test")
		if err != nil || out.Status != status || out.RuntimeTuning.Steps == nil || *out.RuntimeTuning.Steps != steps {
			t.Errorf("%s 热调失败：%v", status, err)
		}
		update, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{RuntimeTuning: &cfg}, "", "test")
		if err != nil || update.Restarted || update.Deployment.ID != dep.ID || len(executor.calls) != calls {
			t.Errorf("%s 热调重配未保持原实例：%v", status, err)
		}
	}
}
