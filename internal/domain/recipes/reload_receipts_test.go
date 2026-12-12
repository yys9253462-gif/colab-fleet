package recipes

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// 模拟另一个页面探测恰好看到重载主动清理的旧端口。执行器不连接外部网络。
func TestAuditNormalProbeDuringReload(t *testing.T) {
	for _, state := range []string{"running", "starting"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("HF_TOKEN", "")
			t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
			svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
			node := "synthetic-reload"
			insertTestNode(t, store, node, "演练卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
			dep, depErr := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-gpt-oss-120b-gguf", NodeID: &node, ForceOverride: true}, "", "test")
			if depErr != nil {
				t.Fatal("演练部署失败")
			}
			if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status=? WHERE id=?", state, dep.ID); err != nil {
				t.Fatal(err)
			}
			reloadStarted := make(chan struct{})
			resume := make(chan struct{})
			svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
				if strings.Contains(cmd, "__NEXUS_HTTP__") {
					return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0", "", 0, nil
				}
				close(reloadStarted)
				<-resume
				return "ok", "", 0, nil
			})
			done := make(chan error, 1)
			go func() {
				_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"ctx_size": 131072}, ForceOverride: true}, "", "test")
				done <- err
			}()
			select {
			case <-reloadStarted:
			case err := <-done:
				t.Fatalf("重配未触发: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("等待启动超时")
			}
			p, perr := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
			close(resume)
			err := <-done
			after := readTuningState(t, store, dep.ID)
			t.Logf("重配中探测=%s 探测错误=%v 重配冲突=%t 旧状态=%s 部署总数=%d 启用数=%d", p.Stage, perr, errors.Is(err, ErrConflict), after.status, after.deployments, after.enabledKeys)
			if perr != nil || p.Stage == "failed" || p.Ready {
				t.Error("重配未完成时不能返回失败或就绪")
			}
			if err != nil || after.deployments != 2 || after.enabledKeys != 1 || after.status != "stopped" {
				t.Error("探测不得将成功重配的间歇中断判为终态")
			}
		})
	}
}

func TestAuditLiveStatusFromLateProbe(t *testing.T) {
	for _, first := range []string{"ready", "failed"} {
		t.Run(first, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			ok := "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName
			fail := "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0"
			earlier, later := ok, fail
			if first == "failed" {
				earlier, later = fail, ok
			}
			started := make(chan struct{})
			resume := make(chan struct{})
			svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
				select {
				case <-started:
					return later, "", 0, nil
				default:
					close(started)
					<-resume
					return earlier, "", 0, nil
				}
			})
			done := make(chan DeploymentLiveStatusResponse, 1)
			go func() {
				p, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
				if err != nil {
					t.Error("旧探测请求异常")
				}
				done <- p
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("等待探测超时")
			}
			p, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
			close(resume)
			old := <-done
			if err != nil {
				t.Fatal("新探测请求异常")
			}
			after := readTuningState(t, store, dep.ID)
			t.Logf("新版回执=%s 旧探测迟到回执=%s 旧探测宣称就绪=%t 数据库状态=%s 启用数=%d", p.Stage, old.Stage, old.Ready, after.status, after.enabledKeys)
			if p.Stage != old.Stage || p.Ready != old.Ready || p.ReadyAt != old.ReadyAt || p.Stage == first {
				t.Error("迟到探测与已经生效的状态不一致")
			}
		})
	}
}

func TestAuditRepeatedReloadReceiptsPreserveInUseAndManual(t *testing.T) {
	svc, store, executor, _, _, dep := tuningFixture(t)
	ctx := t.Context()
	if _, err := store.SQL.Exec("INSERT INTO gateway_keys (id, name, key_hash, key_prefix, scopes_json, rate_limit_rpm, enabled, created_at) VALUES ('synthetic', '手工', 'placeholder', 'manual', '[]', 120, 1, ?)", core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	replacement, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 9876}, ForceOverride: true}, "", "test")
	if err != nil {
		t.Fatal("重配失败")
	}
	for _, status := range core.ActiveDeploymentStatuses {
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status=? WHERE id=?", status, replacement.Deployment.ID); err != nil {
			t.Fatal(err)
		}
		svc.markDeploymentAfterFailedReload(ctx, dep.ID, true, "重复记录")
		after := readTuningState(t, store, dep.ID)
		if after.status != "stopped" || after.enabledKeys != 2 {
			t.Fatalf("%s 仍在使用继承的密钥", status)
		}
	}
	executor.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0"
	for i := 0; i < 2; i++ {
		if _, err := svc.GetDeploymentLiveStatus(ctx, replacement.Deployment.ID); err != nil {
			t.Fatal(err)
		}
		after := readTuningState(t, store, replacement.Deployment.ID)
		if after.enabledKeys != 1 || after.status != "failed" {
			t.Fatal("重复失败时应只剩手工启用")
		}
	}
	var manual, misreported int
	if err := store.Reader().QueryRow("SELECT enabled FROM gateway_keys WHERE id='synthetic'").Scan(&manual); err != nil || manual != 1 {
		t.Fatal("手工密钥不应受影响")
	}
	if err := store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='deployment.reconfigure_failed' AND detail LIKE '%标记为 failed%'").Scan(&misreported); err != nil {
		t.Fatal(err)
	}
	if misreported != 0 {
		t.Fatalf("重复回执产生了 %d 条不实失败审计", misreported)
	}
}

func TestAuditFailedReloadReceiptCannotClaimStatusChange(t *testing.T) {
	for _, cause := range []string{"已结算", "写入失败"} {
		t.Run(cause, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			ctx := t.Context()
			if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='running' WHERE id=?", dep.ID); err != nil {
				t.Fatal(err)
			}
			if cause == "写入失败" {
				if _, err := store.SQL.Exec("CREATE TRIGGER test_reject_update BEFORE UPDATE OF enabled ON gateway_keys BEGIN SELECT RAISE(ABORT, 'fixture database write failure'); END"); err != nil {
					t.Fatal(err)
				}
			}
			svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
				if cause == "已结算" {
					tx, err := store.SQL.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					if _, err := pool.CascadeStopNodeDeploymentsInTx(ctx, tx, dep.NodeID, "测试结算", core.UTCNowISO()); err != nil {
						t.Fatal(err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				return runtimes.PortGuardDoneMarker, "", 1, nil
			})
			_, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
			if err == nil {
				t.Fatal("重配本应失败")
			}
			after := readTuningState(t, store, dep.ID)
			var reported int
			if err := store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='deployment.reconfigure_failed' AND detail LIKE '%标记为 failed%'").Scan(&reported); err != nil {
				t.Fatal(err)
			}
			t.Logf("实际=%s 启用数=%d 声称已标记 failed 的审计数量=%d", after.status, after.enabledKeys, reported)
			if reported > 0 && after.status != "failed" {
				t.Error("重配失败回写未发生，审计却声称已标记为 failed")
			}
			var detail string
			if qErr := store.Reader().QueryRow("SELECT detail FROM audit_logs WHERE action='deployment.reconfigure_failed'").Scan(&detail); qErr != nil {
				t.Fatal("应保留重配失败审计", qErr)
			}
			if cause == "已结算" {
				if !errors.Is(err, ErrConflict) || after.status != "stopped" || after.enabledKeys != 0 || !strings.Contains(detail, "已不再运行") {
					t.Error("并发停服应保留最终状态，向调用方和审计说明冲突")
				}
			} else if !strings.Contains(mapServiceError(err).Error(), "回写失败") || !strings.Contains(err.Error(), "回写失败") || !strings.Contains(detail, "回写失败") || after.status != "running" || after.enabledKeys != 1 {
				t.Error("回滚后应保留原状态，向调用方和审计说明回写失败")
			}
		})
	}
}

// 探测期间被结算的部署即使原状态为 running（无需更新），也不得回显旧进程的就绪信息。
func TestProbeReturnsStoppedAfterConcurrentSettlement(t *testing.T) {
	for _, state := range []string{"running", "starting"} {
		t.Run(state, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status=? WHERE id=?", state, dep.ID); err != nil {
				t.Fatal(err)
			}
			svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='stopped' WHERE id=?", dep.ID); err != nil {
					t.Fatal(err)
				}
				return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName, "", 0, nil
			})
			res, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
			if err != nil || res.Ready || res.ProcessAlive || res.Stage != "stopped" || res.ReadyAt != "" || res.InferenceSpeed != nil {
				t.Errorf("并发停服仍返回旧探测状态 %s，就绪=%t，错误=%v", res.Stage, res.Ready, err)
			}
		})
	}
}
