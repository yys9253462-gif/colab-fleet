package training

import (
	"strings"
	"testing"
)

// TestS84P1_9_TrainingRunnerVenvLockAndCUDASecurity 覆盖 P1-9：
// 1）pythonCmd("prep") 禁止不安全的 9>"${E}.lock" 重定向，改用 O_NOFOLLOW + fstat 属主/权限原子开锁；
// 2）对 /opt/nexus-envs 与解释器执行逐跳防软链、属主与禁组/他人写权限校验；
// 3）按宿主机 GPU compute_cap / CUDA 版本选择 PyTorch 官方 CUDA 轮子源并锁约束安装 funasr；
// 4）非 prep 阶段（train/export）同样强制经 _nexus_train_py_safe 核验后再采用 $PY。
func TestS84P1_9_TrainingRunnerVenvLockAndCUDASecurity(t *testing.T) {
	prepCmd := pythonCmd("prep", specOf("voxcpm2"))
	if strings.Contains(prepCmd, `9>"${E}.lock"`) {
		t.Fatal("pythonCmd(prep) 不得再使用存在软链截断风险的 9>\"${E}.lock\" 重定向")
	}
	for _, want := range []string{
		"_nexus_train_pick_env_base",
		"_nexus_train_py_safe",
		"_nexus_train_dir_usable",
		"O_NOFOLLOW",
		"stat.S_ISREG(st.st_mode)",
		"https://download.pytorch.org/whl/cu130",
		"https://download.pytorch.org/whl/cu128",
		`[ ! -L "$E" ]`,
		`rm -rf -- "$E"`,
		`uv venv -q --clear --python 3.11 "$E"`,
	} {
		if !strings.Contains(prepCmd, want) {
			t.Errorf("pythonCmd(prep) 缺少安全加固或 CUDA 源锚点 %q", want)
		}
	}

	for _, sub := range []string{"train", "export"} {
		cmd := pythonCmd(sub, specOf("voxcpm2"))
		if !strings.Contains(cmd, "_nexus_train_py_safe") {
			t.Errorf("pythonCmd(%s) 必须先经 _nexus_train_py_safe 校验解释器防软链与属主安全", sub)
		}
	}
}
