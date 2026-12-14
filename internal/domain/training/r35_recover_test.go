package training

import (
	"strings"
	"testing"
)

func TestR35RecoverPreparationEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, token, status     string
		verified, allow, finish bool
	}{
		{"已删节点", "synthetic", "deleted", false, false, true},
		{"已确认停机", "synthetic", "stopped", true, false, true},
		{"已确认停机旧任务", "", "stopped", true, false, true},
		{"已删节点旧任务", "released", "deleted", false, false, true},
		{"未确认停机", "synthetic", "stopped", false, false, false},
		{"无令牌确认空闲", "", "running", false, true, true},
		{"历史释放确认空闲", "released", "running", false, true, true},
		{"无令牌仍有进程", "", "running", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			node := r33Node{newV27NodeStub(), func(cmd string) (string, error) {
				calls++
				if !strings.Contains(cmd, `"verify_idle":true`) {
					t.Error("旧令牌不得调用强制停止")
				}
				if tc.allow {
					return resultMark + `{"ok":true,"idle":true}`, nil
				}
				return resultMark + `{"ok":true,"stopped":true,"idle":false}`, nil
			}}
			s, _, store, _ := setupV27TrainingFixture(t, node)
			seedClaim(t, s, StatusPreparing, "former")
			if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token=?, owner_heartbeat_at='2000-01-01T00:00:00Z',updated_at='2000-01-01T00:00:00Z'", tc.token); err != nil {
				t.Fatal(err)
			}
			if tc.status == "deleted" {
				if _, err := store.SQL.Exec("DELETE FROM pool_nodes"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.SQL.Exec("UPDATE pool_nodes SET status=?,verified_stopped=?", tc.status, tc.verified); err != nil {
					t.Fatal(err)
				}
			}
			s.RecoverStaleJobs(t.Context())
			j, err := s.Get(t.Context(), testClaimID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == "deleted" && !strings.Contains(j.Error, "远端状态未知") {
				t.Error("本地任务结束应说明远端未核实")
			}
			if (j.Status == StatusFailed) != tc.finish {
				t.Errorf("回收状态 %s 期望结束=%v", j.Status, tc.finish)
			}
			if (tc.status == "running") != (calls == 1) {
				t.Error("远端确认次数异常", calls)
			}
			busy, err := s.HasActiveTrainingOnNode(t.Context(), "node-v27")
			if err != nil || busy == tc.finish {
				t.Error("节点占用错误", busy, err)
			}
		})
	}
}
