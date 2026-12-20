package runtimes

import (
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

// TestS67MuseGlimmer15RuntimeSupport 验证 v2.2.67 针对 Muse Glimmer 1.5 的三项底层运行保障：
// 1. gguf_resolver.py 必须屏蔽 dflash 投机草稿头、mmproj 视觉投影与 LoRA 权重，严禁在 unsloth/AtomicChat 仓误选非主权重；
// 2. vllm_parser_probe.py 家族候选表识别 muse_glimmer，返回 muse_glimmer / muse 解析器优先级；
// 3. vllm_launcher.sh 原文件将 muse_glimmer 纳入前沿夜间版白名单且不超 500 行。
func TestS67MuseGlimmer15RuntimeSupport(t *testing.T) {
	// 1. 静态检查 vllm_launcher.sh 原文件前沿白名单与 500 行红线
	rawVL, readErr := fs.ReadFile(embeddedAssetsFS, "assets/vllm_launcher.sh")
	if readErr != nil {
		t.Fatalf("读取 assets/vllm_launcher.sh 失败: %v", readErr)
	}
	vl := string(rawVL)
	if !strings.Contains(vl, "muse[-_]?glimmer") {
		t.Fatalf("vllm_launcher.sh 前沿夜间版白名单未收录 muse[-_]?glimmer")
	}
	if lines := strings.Count(vl, "\n"); lines > 500 {
		t.Fatalf("vllm_launcher.sh 原文件超过 500 行红线，实际 %d 行", lines)
	}

	var pyBin string
	for _, cand := range []string{"python3", "python"} {
		if p, err := exec.LookPath(cand); err == nil && exec.Command(p, "-c", "import sys; raise SystemExit(0 if sys.version_info[0] >= 3 else 1)").Run() == nil {
			pyBin = p
			break
		}
	}
	if pyBin == "" {
		t.Skip("本机未找到可用 Python 3，跳过脚本动态校验")
	}

	// 2. 真实 Python 实跑 gguf_resolver.py，模拟 unsloth 与 AtomicChat 仓库真实文件列表（含 dflash / mmproj / LoRA）
	resolverSrc := mustReadAsset("gguf_resolver.py")
	harnessResolver := `
import sys
src = sys.stdin.buffer.read().decode("utf-8")
ns = {"__name__": "gguf_resolver_mod"}
exec(compile(src, "gguf_resolver.py", "exec"), ns)
select_gguf_files = ns["select_gguf_files"]
unsloth_files = [
    "dflash-Muse-Glimmer-1.5-30B-Q4_K_M.gguf",
    "dflash/dflash-Muse-Glimmer-1.5-30B-BF16.gguf",
    "mmproj-Muse-Glimmer-1.5-30B-Q4_K_M.gguf",
    "Muse-Glimmer-1.5-30B-UD-Q4_K_XL.gguf",
    "Muse-Glimmer-1.5-30B-NVFP4.gguf",
    "Muse-Glimmer-1.5-30B-Q8_0.gguf",
]
entry1, _, _ = select_gguf_files(unsloth_files, "UD-Q4_K_XL")
assert entry1 == "Muse-Glimmer-1.5-30B-UD-Q4_K_XL.gguf", f"UD-Q4_K_XL 选错: {entry1}"
entry2, _, _ = select_gguf_files(unsloth_files, "Q4_K_M")
assert "dflash" not in entry2.lower() and "mmproj" not in entry2.lower(), f"误选草稿头或视觉投影: {entry2}"

atomic_files = [
    "Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf",
    "mmproj-Muse-Glimmer-1.5-30B-Uncensored-BF16.gguf",
    "Muse-Glimmer-1.5-30B-Uncensored-Q4_K_M.gguf",
    "Muse-Glimmer-1.5-30B-Uncensored-Q8_0.gguf",
]
entry3, _, _ = select_gguf_files(atomic_files, "Q4_K_M")
assert entry3 == "Muse-Glimmer-1.5-30B-Uncensored-Q4_K_M.gguf", f"AtomicChat Q4_K_M 选错: {entry3}"
print("GGUF_RESOLVER_MUSE15_OK")
`
	cmd1 := exec.Command(pyBin, "-X", "utf8", "-c", harnessResolver)
	cmd1.Stdin = strings.NewReader(resolverSrc)
	out, runErr := cmd1.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "GGUF_RESOLVER_MUSE15_OK") {
		t.Fatalf("gguf_resolver.py 动态校验失败: %v\n%s", runErr, string(out))
	}

	// 3. 真实 Python 实跑 vllm_parser_probe.py 家族候选表
	probeSrc := mustReadAsset("vllm_parser_probe.py")
	harnessProbe := `
import sys
src = sys.stdin.buffer.read().decode("utf-8")
ns = {"__name__": "vllm_parser_probe_mod"}
exec(compile(src, "vllm_parser_probe.py", "exec"), ns)
_family_candidates = ns["_family_candidates"]
r_cands, t_cands, want_prefix = _family_candidates("meta-models/muse-glimmer-1.5-30b")
assert r_cands == ("muse_glimmer", "muse"), f"reasoning 候选异常: {r_cands}"
assert t_cands[:2] == ("muse_glimmer", "muse"), f"tool 候选异常: {t_cands}"
assert want_prefix is True
print("PARSER_PROBE_MUSE15_OK")
`
	cmd2 := exec.Command(pyBin, "-X", "utf8", "-c", harnessProbe)
	cmd2.Stdin = strings.NewReader(probeSrc)
	out2, runErr2 := cmd2.CombinedOutput()
	if runErr2 != nil || !strings.Contains(string(out2), "PARSER_PROBE_MUSE15_OK") {
		t.Fatalf("vllm_parser_probe.py 动态校验失败: %v\n%s", runErr2, string(out2))
	}
}
