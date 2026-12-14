package app

import (
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 通过实际应用装配、回环 SSH 替身和正式探针解析器，全程不运行收到的命令。
func TestR35OnlyStructuredProbeWritesTemperature(t *testing.T) {
	a := newTestApp(t, core.RoleControl, core.ModeLive)
	a.bridge.tunnels.SetAllowLoopbackSSHForTest(true)
	const password = "synthetic-test-only"
	host, port := startMiniSSHServerForAppTest(t, "fixture", password, func(cmd string) (string, int) {
		if cmd == "fixture-log" {
			return `{"gpu_temperature_c":36}`, 0
		}
		return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n" + `{"gpu_temperature_c":37}` +
			"\n__NEXUS_LOG_END__\n__NEXUS_GPU__:24576,8192,42,55\n", 0
	})
	enc, err := a.bridge.vault.Encrypt(password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.SQL.Exec(`INSERT INTO pool_nodes (id,name,source_type,gpu_type,status,mode,created_at,updated_at,last_heartbeat_at,
 ssh_host,ssh_port,ssh_user,ssh_auth_type,ssh_credential_encrypted,gpu_revision,gpu_sample_revision)
 VALUES ('qa-gpu','test','ssh','T4','running','live','','','',?,?,'fixture','password',?,7,6)`, host, port, enc); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,model_name,mode,created_at)
 VALUES('qa-dep','model-voxcpm2','test','qa-gpu','starting','demo','live','')`); err != nil {
		t.Fatal(err)
	}
	check := func(wantRev, wantSample int, wantTemp float64) {
		t.Helper()
		var rev, applied int
		var temp float64
		if err := a.Store.SQL.QueryRow("SELECT gpu_revision,gpu_sample_revision,COALESCE(gpu_temperature_c,0) FROM pool_nodes WHERE id='qa-gpu'").Scan(&rev, &applied, &temp); err != nil {
			t.Fatal(err)
		}
		if rev != wantRev || applied != wantSample || temp != wantTemp {
			t.Errorf("读数序号 %d/%d，温度 %v，预期 %d/%d、%v", rev, applied, temp, wantRev, wantSample, wantTemp)
		}
	}
	if out, _, code, err := a.bridge.ExecNodeCommand(t.Context(), "qa-gpu", "fixture-log", 5*time.Second); err != nil || code != 0 || !strings.Contains(out, "gpu_temperature_c") {
		t.Fatalf("回环替身执行异常 %v %d", err, code)
	}
	check(7, 6, 0)
	live, err := a.Recipes.GetDeploymentLiveStatus(t.Context(), "qa-dep")
	if err != nil || live.VRAMUsedGB == nil || *live.VRAMUsedGB != 8 || live.GPUUtilPercent == nil || *live.GPUUtilPercent != 42 || live.GPUTemperatureC == nil || *live.GPUTemperatureC != 55 {
		t.Errorf("包含温度日志的探针丢失有效样本，err=%v", err)
	}
	check(8, 8, 55)
}
