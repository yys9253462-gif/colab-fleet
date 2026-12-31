package runtimes

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestS94Issue03BasaltAndStrataIntegrityVerification 离线实跑原 basalt_resolver.py 与 strata_resolver.py，
// 完整覆盖 Issue #03（主议题与评论 1）全部边界与故障注入场景：
// 1. Basalt：已有同名超大缓存（120 > 100）、截断缓存（39 < 100）、fresh 下载截断（39）、fresh 下载超大（120）、
//    同路径 revision 变化重下、元数据不可用标记 size_verified=false、正常 100 字节缓存复用不重下；
// 2. Strata：双分片第一片截断（39+100）拒发 manifest、第二片缺失（100+缺）拒发 manifest、已有超大缓存触发重下、
//    正常双分片 100+100 校验通过且不重下、join_strata_parts 面对 1 字节残缺成品+两完好分卷时绝不误删分卷并原子重建完好成品。
func TestS94Issue03BasaltAndStrataIntegrityVerification(t *testing.T) {
	py := requirePythonForTest(t)

	t.Run("Basalt精确字节校验与修订变化重下", func(t *testing.T) {
		script := `
import json, os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

ns = {"__name__": "test_s94_basalt_res"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
Usage = namedtuple("Usage", "total used free")

def run_case(local_init_bytes, dl_bytes, meta_size=100, rev="rev_v1", prev_rev=None, meta_avail=True):
    with tempfile.TemporaryDirectory() as td:
        td_p = pathlib.Path(td)
        cache_root = td_p / "basalt_cache"
        slug_dir = cache_root / "org_demo"
        slug_dir.mkdir(parents=True)
        rel = "model-NVFP4.basalt"
        if local_init_bytes is not None:
            (slug_dir / rel).write_bytes(b"A" * local_init_bytes)
        if prev_rev is not None:
            (slug_dir / ".nexus_pack_meta.json").write_text(
                json.dumps({"files": {rel: {"size_bytes": local_init_bytes or 0, "revision": prev_rev, "lfs_sha256": ""}}}),
                encoding="utf-8",
            )
        path_file = td_p / "path.txt"
        man_file = td_p / "manifest.json"
        snap_calls = []

        class FakeHfApi:
            def __init__(self, **kw): pass
            def repo_info(self, repo_id, files_metadata=True):
                if not meta_avail:
                    raise RuntimeError("metadata api unavailable")
                return types.SimpleNamespace(
                    sha=rev,
                    siblings=[types.SimpleNamespace(rfilename=rel, size=meta_size, lfs={"size": meta_size, "sha256": f"sha_{rev}"})],
                )
            def list_repo_files(self, repo_id):
                return [rel]

        def fake_snapshot(repo_id, allow_patterns, local_dir, max_workers=4, **kw):
            snap_calls.append({"patterns": list(allow_patterns), "revision": kw.get("revision")})
            if dl_bytes is not None:
                p = pathlib.Path(local_dir) / rel
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_bytes(b"B" * dl_bytes)

        fake_hub = types.SimpleNamespace(HfApi=FakeHfApi, snapshot_download=fake_snapshot)
        env = {
            "NEXUS_BASALT_REPO": "org/demo",
            "NEXUS_BASALT_VARIANT": "NVFP4",
            "NEXUS_BASALT_CACHE_DIR": str(cache_root),
            "NEXUS_BASALT_PATH_FILE": str(path_file),
            "NEXUS_BASALT_MANIFEST_FILE": str(man_file),
        }
        err_msg = ""
        try:
            with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), \
                 patch.dict(os.environ, env), \
                 patch.object(shutil, "disk_usage", lambda p: Usage(10**11, 0, 10**11)):
                ns["cmd_resolve"]()
        except Exception as exc:
            err_msg = str(exc)
        man = json.loads(man_file.read_text(encoding="utf-8")) if man_file.is_file() else None
        return err_msg, len(snap_calls), snap_calls, man, (slug_dir / rel).exists()

# 1. 已有同名超大缓存（120 != 100）：绝不直接复用，必须清理重下后按 100 通过
err, cnt, calls, man, exists = run_case(120, 100, meta_size=100)
assert not err and cnt == 1 and man is not None and man["size_bytes"] == 100 and man["size_verified"] is True, (err, cnt, man)
assert calls[0]["revision"] == "rev_v1", calls

# 2. fresh 下载截断（39 != 100）：硬报错且绝不写 manifest、清理残片
err, cnt, _, man, exists = run_case(None, 39, meta_size=100)
assert "预期 100 字节，实际 39 字节" in err and cnt == 1 and man is None and not exists, (err, cnt, man, exists)

# 3. fresh 下载超大（120 != 100）：硬报错且绝不写 manifest、清理异常包
err, cnt, _, man, exists = run_case(None, 120, meta_size=100)
assert "预期 100 字节，实际 120 字节" in err and cnt == 1 and man is None and not exists, (err, cnt, man, exists)

# 4. 缓存小于预期（40 < 100）：触发重下并按 100 校验发布
err, cnt, _, man, _ = run_case(40, 100, meta_size=100)
assert not err and cnt == 1 and man is not None and man["size_bytes"] == 100, (err, cnt, man)

# 5. 正常尺寸缓存（100 == 100，同修订）：0 次重下直接复用
err, cnt, _, man, _ = run_case(100, 100, meta_size=100, rev="rev_v1", prev_rev="rev_v1")
assert not err and cnt == 0 and man is not None and man["size_bytes"] == 100 and man["size_verified"] is True, (err, cnt, man)

# 6. 同路径同尺寸但仓库 revision 变更（rev_v1 -> rev_v2）：必须重新下载，不静默复用旧文件
err, cnt, calls, man, _ = run_case(100, 100, meta_size=100, rev="rev_v2", prev_rev="rev_v1")
assert not err and cnt == 1 and calls[0]["revision"] == "rev_v2" and man["revision"] == "rev_v2", (err, cnt, calls, man)

# 7. 元数据不可用：明确记录 size_verified=False，绝不伪称精确校验通过
err, cnt, _, man, _ = run_case(None, 77, meta_avail=False)
assert not err and cnt == 1 and man is not None and man["size_bytes"] == 77 and man["size_verified"] is False, (err, cnt, man)
print("S94_BASALT_INTEGRITY_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "basalt_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S94_BASALT_INTEGRITY_OK") {
			t.Fatalf("Basalt 完整性校验回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Strata分片精确校验与残缺拼接成品不误删分卷", func(t *testing.T) {
		script := `
import json, os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

ns = {"__name__": "test_s94_strata_int"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
Usage = namedtuple("Usage", "total used free")

s1 = "Qwen4-UD-Q6_K-00001-of-00002.gguf"
s2 = "Qwen4-UD-Q6_K-00002-of-00002.gguf"

def run_strata(init_sizes, dl_sizes, meta_sizes=None):
    meta = meta_sizes if meta_sizes is not None else {s1: 100, s2: 100}
    with tempfile.TemporaryDirectory() as td:
        td_p = pathlib.Path(td)
        cache_root = td_p / "strata_cache"
        slug_dir = cache_root / "org_qwen4"
        slug_dir.mkdir(parents=True)
        for fn, sz in (init_sizes or {}).items():
            (slug_dir / fn).write_bytes(b"I" * sz)
        path_file = td_p / "path.txt"
        man_file = td_p / "manifest.json"
        snap_calls = []

        class FakeHfApi:
            def __init__(self, **kw): pass
            def repo_info(self, repo_id, files_metadata=True):
                return types.SimpleNamespace(
                    sha="rev_s1",
                    siblings=[types.SimpleNamespace(rfilename=k, size=v, lfs={"size": v}) for k, v in meta.items()],
                )

        def fake_snapshot(repo_id, allow_patterns, local_dir, max_workers=4, **kw):
            snap_calls.append(list(allow_patterns))
            for fn in allow_patterns:
                if fn in dl_sizes and dl_sizes[fn] is not None:
                    fp = pathlib.Path(local_dir) / fn
                    fp.parent.mkdir(parents=True, exist_ok=True)
                    fp.write_bytes(b"D" * dl_sizes[fn])

        fake_hub = types.SimpleNamespace(HfApi=FakeHfApi, snapshot_download=fake_snapshot)
        env = {
            "NEXUS_STRATA_REPO": "org/qwen4",
            "NEXUS_STRATA_VARIANT": "UD-Q6_K",
            "NEXUS_STRATA_FAMILY": "q4_lite",
            "NEXUS_STRATA_CACHE_DIR": str(cache_root),
            "NEXUS_STRATA_PATH_FILE": str(path_file),
            "NEXUS_STRATA_MANIFEST_FILE": str(man_file),
        }
        err_msg = ""
        try:
            with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), \
                 patch.dict(os.environ, env), \
                 patch.dict(ns, {"_shm_available": lambda: False}), \
                 patch.object(shutil, "disk_usage", lambda p: Usage(10**11, 0, 10**11)):
                ns["cmd_resolve"]()
        except Exception as exc:
            err_msg = str(exc)
        man = json.loads(man_file.read_text(encoding="utf-8")) if man_file.is_file() else None
        return err_msg, snap_calls, man

# 1. 第一片截短 39、第二片 100 -> 严禁发布 manifest
err, _, man = run_strata({}, {s1: 39, s2: 100})
assert "完整性校验失败" in err and "39" in err and man is None, (err, man)

# 2. 第一片 100、第二片缺失 -> 严禁发布 manifest
err, _, man = run_strata({}, {s1: 100})
assert "完整性校验失败" in err and "缺失" in err and man is None, (err, man)

# 3. 已有超大缓存（120）触发重下并恢复 100+100
err, calls, man = run_strata({s1: 120, s2: 100}, {s1: 100, s2: 100})
assert not err and len(calls) == 1 and calls[0] == [s1] and man is not None and man["size_verified"] is True, (err, calls, man)

# 4. 正常双片缓存命中 100+100 -> 0 次下载且通过
err, calls, man = run_strata({s1: 100, s2: 100}, {})
assert not err and len(calls) == 0 and man is not None and man["size_verified"] is True, (err, calls, man)

# 5. join_strata_parts 恢复缺陷回归：1 字节残缺成品 + 两完好分卷（各 100 字节）-> 必须原子重拼 200 字节而非删卷保留 1 字节
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    joined_name = "Ling-SQ-96.strata"
    pa, pb = joined_name + ".part-aa", joined_name + ".part-ab"
    (td_p / joined_name).write_bytes(b"X")
    (td_p / pa).write_bytes(b"A" * 100)
    (td_p / pb).write_bytes(b"B" * 100)
    out_p = ns["join_strata_parts"](td_p, joined_name, [pa, pb], expected_bytes=200, part_sizes={pa: 100, pb: 100})
    assert out_p.stat().st_size == 200 and out_p.read_bytes() == (b"A" * 100 + b"B" * 100)
    assert not (td_p / pa).exists() and not (td_p / pb).exists()

# 6. 分卷自身截断时中止拼接且绝不删除可恢复分卷
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    joined_name = "Ling-SQ-96.strata"
    pa, pb = joined_name + ".part-aa", joined_name + ".part-ab"
    (td_p / pa).write_bytes(b"A" * 100)
    (td_p / pb).write_bytes(b"B" * 39)
    failed = False
    try:
        ns["join_strata_parts"](td_p, joined_name, [pa, pb], expected_bytes=200, part_sizes={pa: 100, pb: 100})
    except RuntimeError as exc:
        failed = ("完整性校验失败" in str(exc) and "39" in str(exc))
    assert failed and (td_p / pa).exists() and (td_p / pb).exists(), "分卷截断中止时绝不可删除原分卷"
print("S94_STRATA_INTEGRITY_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S94_STRATA_INTEGRITY_OK") {
			t.Fatalf("Strata 完整性与分卷拼接回归失败: err=%v\n%s", err, string(out))
		}
	})
}

// TestS94Issue08StrataNoSilentDowngradeAndNoCrossQuantMix 完整回归 Issue #08：
// 1. 显式请求 UD-Q6_K 但仓库仅有 UD-Q3_K_XL -> 硬报错并列出可用完整档位，绝不静默降档；
// 2. Q6 缺第 2 片且仓库有 Q3 第 2 片 -> 硬报错绝不跨量化混拼；
// 3. 缺片且无候选、多候选含糊匹配均硬报错；
// 4. 真正的无量化标签同源共享 PLE 分片（如 Qwen3.8-Flash-Next-00002-of-00002.gguf）、同档完整双片、auto 自动挑选均正常放行。
func TestS94Issue08StrataNoSilentDowngradeAndNoCrossQuantMix(t *testing.T) {
	py := requirePythonForTest(t)
	script := `
import pathlib, sys

ns = {"__name__": "test_s94_strata_i08"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
sel_fn = ns["select_strata_files"]

# 反例 1：显式请求 UD-Q6_K，但仓库仅有 UD-Q3_K_XL 两片 -> 必抛 ValueError 且列出可用完整档位
try:
    sel_fn(["Qwen4-UD-Q3_K_XL-00001-of-00002.gguf", "Qwen4-UD-Q3_K_XL-00002-of-00002.gguf"], variant="UD-Q6_K", family="q4_lite")
    raise AssertionError("缺失显式档位 UD-Q6_K 时绝不可静默降档为 UD-Q3_K_XL")
except ValueError as exc:
    msg = str(exc)
    assert "UD-Q6_K" in msg and "UD-Q3_K_XL" in msg and "严禁静默降档" in msg, msg

# 反例 2：Q6 缺第 2 片，仓库另有 Q3 第 2 片 -> 必抛 ValueError，绝不跨量化混拼
try:
    sel_fn(["Qwen4-UD-Q6_K-00001-of-00002.gguf", "Qwen4-UD-Q3_K_XL-00002-of-00002.gguf"], variant="UD-Q6_K", family="q4_lite")
    raise AssertionError("绝不可将 UD-Q6_K 首片与 UD-Q3_K_XL 次片跨量化混拼")
except ValueError as exc:
    msg = str(exc)
    assert "分片不完整" in msg and "[2]" in msg and "严禁跨量化混拼" in msg, msg

# 反例 3：Q6 缺第 2 片且无任何其他分片
try:
    sel_fn(["Qwen4-UD-Q6_K-00001-of-00002.gguf"], variant="UD-Q6_K", family="q4_lite")
    raise AssertionError("缺片无候选时必须报错")
except ValueError as exc:
    assert "分片不完整" in str(exc), str(exc)

# 反例 4：含糊匹配多个完整候选时报错提示精确指定
try:
    sel_fn([
        "Qwen4-UD-Q6_K-00001-of-00002.gguf", "Qwen4-UD-Q6_K-00002-of-00002.gguf",
        "Qwen4-UD-Q6_K_XL-00001-of-00002.gguf", "Qwen4-UD-Q6_K_XL-00002-of-00002.gguf",
    ], variant="Qwen4", family="q4_lite")
    raise AssertionError("含糊多候选必须报错")
except ValueError as exc:
    assert "匹配到多个候选" in str(exc), str(exc)

# 正例 1：精确区分 UD-Q6_K / UD-Q6_K_XL / UD-Q8_K_XL / UD-Q3_K_XL
full_repo = [
    "UD-Q6_K/Qwen4-UD-Q6_K-00001-of-00002.gguf", "UD-Q6_K/Qwen4-UD-Q6_K-00002-of-00002.gguf",
    "UD-Q6_K_XL/Qwen4-UD-Q6_K_XL-00001-of-00002.gguf", "UD-Q6_K_XL/Qwen4-UD-Q6_K_XL-00002-of-00002.gguf",
    "UD-Q8_K_XL/Qwen4-UD-Q8_K_XL-00001-of-00002.gguf", "UD-Q8_K_XL/Qwen4-UD-Q8_K_XL-00002-of-00002.gguf",
    "UD-Q3_K_XL/Qwen4-UD-Q3_K_XL-00001-of-00002.gguf", "UD-Q3_K_XL/Qwen4-UD-Q3_K_XL-00002-of-00002.gguf",
]
for v in ("UD-Q6_K", "UD-Q6_K_XL", "UD-Q8_K_XL", "UD-Q3_K_XL"):
    e, sel, _, _, _ = sel_fn(full_repo, variant=v, family="q4_lite")
    assert e == f"{v}/Qwen4-{v}-00001-of-00002.gguf", (v, e)
    assert sel == [f"{v}/Qwen4-{v}-00001-of-00002.gguf", f"{v}/Qwen4-{v}-00002-of-00002.gguf"], (v, sel)

# 正例 2：真正无量化标签同源共享 PLE 分片可正常补位
shared_repo = [
    "Qwen3.8-Flash-Next-IQ2_XS-00001-of-00002.gguf",
    "Qwen3.8-Flash-Next-IQ3_S-00001-of-00002.gguf",
    "Qwen3.8-Flash-Next-00002-of-00002.gguf",
]
e_sh, sel_sh, _, _, _ = sel_fn(shared_repo, variant="IQ2_XS")
assert e_sh == "Qwen3.8-Flash-Next-IQ2_XS-00001-of-00002.gguf" and "Qwen3.8-Flash-Next-00002-of-00002.gguf" in sel_sh, (e_sh, sel_sh)

# 正例 3：auto / 空 variant 允许按完整组回退选择，但仍跳过不完整组
e_auto, sel_auto, _, _, _ = sel_fn([
    "Qwen4-IQ2_S-00001-of-00002.gguf",  # 缺片不完整
    "Qwen4-UD-Q3_K_XL-00001-of-00002.gguf", "Qwen4-UD-Q3_K_XL-00002-of-00002.gguf",
], variant="auto", family="q4_lite")
assert e_auto == "Qwen4-UD-Q3_K_XL-00001-of-00002.gguf" and len(sel_auto) == 2, (e_auto, sel_auto)
print("S94_ISSUE08_STRATA_VARIANT_GUARD_OK")
`
	out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_resolver.py")).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S94_ISSUE08_STRATA_VARIANT_GUARD_OK") {
		t.Fatalf("Issue #08 Strata 严禁静默降档与跨量化混拼回归失败: err=%v\n%s", err, string(out))
	}
}

// TestS94Issue07BasaltInstallerSM120OnlyGate 回归 Issue #07 安装器侧：
// 拒绝 SM100/103 数据中心 Blackwell（B100/B200/B300/GB200/GB300/B40）与泛词 "Blackwell"，仅放行真实 SM120/SM121。
func TestS94Issue07BasaltInstallerSM120OnlyGate(t *testing.T) {
	py := requirePythonForTest(t)
	script := `
import pathlib, sys

ns = {"__name__": "test_s94_basalt_sm120"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)

gate = ns["check_hardware_gate"]
is_sm120 = ns["is_sm120_gpu_name"]

# SM100/103 反例（即使实报 10.0/10.3 或错误上报更高 cap，按卡名与 cap 双门禁均硬拒）
for gpu, cap in [
    ("NVIDIA B100", (10, 0)),
    ("NVIDIA B200", (10, 0)),
    ("NVIDIA GB200", (10, 0)),
    ("NVIDIA B300", (10, 3)),
    ("NVIDIA GB300", (10, 3)),
    ("NVIDIA B40", (10, 0)),
    ("NVIDIA L4", (8, 9)),
    ("NVIDIA Blackwell", (10, 0)),
]:
    assert is_sm120(gpu) is False, f"{gpu} 不应被判为 SM120"
    try:
        gate(cap, (580, 95, 5), gpu)
        raise AssertionError(f"未拦截非 SM120 显卡: {gpu} cap={cap}")
    except ns["ArchIncompatibleError"]:
        pass

# 泛词 "Blackwell" 与空串绝不能凭卡名放行
assert is_sm120("") is False
assert is_sm120("NVIDIA Blackwell") is False

# SM120/SM121 正例全部放行
for gpu, cap in [
    ("G4-Blackwell-96GB", (12, 0)),
    ("NVIDIA RTX PRO 6000 Blackwell", (12, 0)),
    ("NVIDIA GeForce RTX 5090", (12, 0)),
    ("NVIDIA GeForce RTX 5080", (12, 0)),
    ("NVIDIA GeForce RTX 5070", (12, 0)),
    ("NVIDIA DGX Spark GB10", (12, 1)),
]:
    assert is_sm120(gpu) is True, f"{gpu} 应被判为 SM120/SM121"
    gate(cap, (580, 95, 5), gpu)
print("S94_ISSUE07_INSTALLER_SM120_OK")
`
	out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "basalt_installer.py")).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S94_ISSUE07_INSTALLER_SM120_OK") {
		t.Fatalf("Issue #07 Basalt 安装器 SM120 门禁回归失败: err=%v\n%s", err, string(out))
	}
}

// TestS94Issue09StrataHCQ8FixAndSemanticProbe 回归 Issue #09 运行时侧：
// 1. strata_launcher.sh 与 strata_profiler.py 为 q4_lite GGUF 显式设置 STRATA_HC_Q8=0，并在索引包缺 BF16 hc_attn_up.weight 时自动重建/阻断；
// 2. RenderHealthProbe 对 strata 与 strata-q4-lite 放行 NEXUS_SEMANTIC_PROBE='1'；
// 3. 真实本地假 HTTP 引擎实跑 model_speed_probe.py，验证：
//    - /health 200 但 /v1/chat/completions 返回 HTTP 400 `prefill: hc_attn_up.weight is not a resident BF16 tensor` -> 输出 fail,resident_bf16_error；
//    - /v1/chat/completions 返回 HTTP 200 空内容 -> 输出 fail,empty_output；
//    - /v1/chat/completions 返回 HTTP 503 engine stopped / restarting -> 输出 skip,reloading（不标就绪）；
//    - /v1/chat/completions 返回正常非空 JSON 回答 -> 输出 ok,200。
func TestS94Issue09StrataHCQ8FixAndSemanticProbe(t *testing.T) {
	py := requirePythonForTest(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("未找到 curl，跳过本地假 HTTP 语义探活回归")
	}

	// 1. 启动脚本与 RenderHealthProbe 合同
	sc, err := RenderStrataLauncher(StrataParams{
		ModelID: "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF", Family: "q4_lite", Variant: "UD-Q6_K",
		Port: 8018, CtxSize: 32768, KVCacheType: "int8", SpecMode: "auto",
	})
	if err != nil {
		t.Fatalf("渲染 q4_lite 启动脚本失败: %v", err)
	}
	if !strings.Contains(sc, `export STRATA_HC_Q8="${STRATA_HC_Q8:-0}"`) {
		t.Fatal("strata_launcher.sh 缺少 q4_lite 的 STRATA_HC_Q8=0 防护导出")
	}
	for _, eng := range []string{"strata", "strata-q4-lite"} {
		hp, err := RenderHealthProbe(HealthProbeParams{
			Port: 8018, HealthPath: "/health", ExpectedLogFile: "nexus_strata_8018.log",
			SpeedEngine: eng, SpeedModel: "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF", SemanticProbe: true,
		})
		if err != nil {
			t.Fatalf("渲染 %s 语义探活探针失败: %v", eng, err)
		}
		if !strings.Contains(hp, "NEXUS_SEMANTIC_PROBE='1'") {
			t.Fatalf("RenderHealthProbe(%s, SemanticProbe=true) 必须下发 NEXUS_SEMANTIC_PROBE='1'", eng)
		}
	}

	// 2. strata_profiler.py 注入 env.STRATA_HC_Q8="0" 及校验索引包 BF16 hc_attn_up.weight
	profCheck := `
import pathlib, sys, tempfile
ns = {"__name__": "test_s94_prof_hc"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)

with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    # 含非法非 BF16 hc_attn_up.weight (kind=8) 的索引包必被 _verify_q4_lite_pack_bf16 拦截
    bad_pack = td_p / "bad_pack"; bad_pack.mkdir()
    (bad_pack / "dense.bin").write_bytes(b"\x00" * 64)
    (bad_pack / "index.txt").write_text("blk.0.hc_attn_up.weight 0 8 0 16 0 16 4 4 0 0 0 1 0 0 0 0 0 0 0\n", encoding="utf-8")
    assert ns["_verify_q4_lite_pack_bf16"](bad_pack) is False

    # 合法 BF16 hc_attn_up.weight (kind=4) + 非空 dense.bin 通过
    good_pack = td_p / "good_pack"; good_pack.mkdir()
    (good_pack / "dense.bin").write_bytes(b"\x00" * 64)
    (good_pack / "index.txt").write_text("blk.0.hc_attn_up.weight 0 4 0 16 0 16 4 4 0 0 0 1 0 0 0 0 0 0 0\n", encoding="utf-8")
    assert ns["_verify_q4_lite_pack_bf16"](good_pack) is True

    # 生成 profile 时，GGUF 路线必带 env.STRATA_HC_Q8="0"
    s1 = td_p / "Q4-00001-of-00002.gguf"; s1.write_bytes(b"G1")
    s2 = td_p / "Q4-00002-of-00002.gguf"; s2.write_bytes(b"G2")
    meta = {"engine_bin": "/bin/strata", "engine_dir": "/bin", "ctrl_dir": "", "family": "q4_lite"}
    man = {"model_dir": str(td_p), "main_file": str(s1), "tokenizer": str(td_p), "files": [s1.name, s2.name]}
    cfg = {"alias": "SC117/Qwen4", "variant": "UD-Q6_K", "port": 8018, "ctx_size": 32768, "parallel": 1, "kv_cache_type": "int8", "spec_mode": "auto", "vision_mode": "off", "engine_log": "/tmp/e.log", "use_low_ram": False, "avail_ram_gb": 50.0}
    prof = ns["_build_q4_lite_profile"](meta, man, cfg)
    assert prof.get("env", {}).get("STRATA_HC_Q8") == "0", prof
print("S94_PROFILER_HC_Q8_OK")
`
	out, err := exec.Command(py, "-B", "-X", "utf8", "-c", profCheck, filepath.Join("assets", "strata_profiler.py")).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S94_PROFILER_HC_Q8_OK") {
		t.Fatalf("strata_profiler.py STRATA_HC_Q8=0 与索引校验失败: err=%v\n%s", err, string(out))
	}

	// 3. 本地假 HTTP 服务器实跑 model_speed_probe.py 对 Strata 的 4 类语义探活响应
	const model = "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF"
	cases := []struct {
		name         string
		healthBody   string
		chatStatus   int
		chatBody     string
		wantSemantic string
		wantChatHits int32
	}{
		{
			name:         "健康200但首推理报hc_attn_up非驻留BF16",
			healthBody:   `{"status":"ok","loaded":true,"model":"SC117/Qwen4-35B-A3B-abliterated-UD-GGUF"}`,
			chatStatus:   400,
			chatBody:     `{"error":{"type":"invalid_request_error","message":"prefill: hc_attn_up.weight is not a resident BF16 tensor"}}`,
			wantSemantic: "fail,resident_bf16_error,prefill: hc_attn_up.weight is not a resident BF16 tensor",
			wantChatHits: 1,
		},
		{
			name:         "健康200但推理返回空内容",
			healthBody:   `{"status":"ok","loaded":true,"model":"SC117/Qwen4-35B-A3B-abliterated-UD-GGUF"}`,
			chatStatus:   200,
			chatBody:     `{"choices":[{"message":{"role":"assistant","content":""}}]}`,
			wantSemantic: "fail,empty_output,推理返回空输出",
			wantChatHits: 1,
		},
		{
			name:         "引擎崩溃自动重载中返回503",
			healthBody:   `{"status":"ok","loaded":true,"model":"SC117/Qwen4-35B-A3B-abliterated-UD-GGUF"}`,
			chatStatus:   503,
			chatBody:     `{"error":{"message":"the engine stopped unexpectedly (exit code 1); the next request restarts it"}}`,
			wantSemantic: "skip,reloading,",
			wantChatHits: 1,
		},
		{
			name:         "正常短推理返回非空内容通过语义门禁",
			healthBody:   `{"status":"ok","loaded":true,"model":"SC117/Qwen4-35B-A3B-abliterated-UD-GGUF"}`,
			chatStatus:   200,
			chatBody:     `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`,
			wantSemantic: "ok,200",
			wantChatHits: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var chatHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/chat/completions" {
					chatHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.chatStatus)
					_, _ = fmt.Fprint(w, tc.chatBody)
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			respFile := filepath.Join(t.TempDir(), "health.json")
			if err := os.WriteFile(respFile, []byte(tc.healthBody), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(py, "-B", "-X", "utf8", filepath.Join("assets", "model_speed_probe.py"))
			cmd.Env = append(os.Environ(),
				"NEXUS_RESP_FILE="+respFile,
				"NEXUS_SPEED_PORT="+strings.TrimPrefix(srv.URL, "http://127.0.0.1:"),
				"NEXUS_SPEED_ENGINE=strata-q4-lite",
				"NEXUS_SPEED_MODEL="+base64.StdEncoding.EncodeToString([]byte(model)),
				"NEXUS_SEMANTIC_PROBE=1",
			)
			rawOut, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("model_speed_probe.py 执行失败: %v\n%s", runErr, string(rawOut))
			}
			gotSem := ""
			for _, ln := range strings.Split(string(rawOut), "\n") {
				if v, ok := strings.CutPrefix(strings.TrimSpace(ln), "__NEXUS_SEMANTIC__:"); ok {
					gotSem = v
				}
			}
			if !strings.HasPrefix(gotSem, tc.wantSemantic) || chatHits.Load() != tc.wantChatHits {
				t.Fatalf("语义探活结果不符: got=%q wantPrefix=%q chatHits=%d raw=\n%s", gotSem, tc.wantSemantic, chatHits.Load(), string(rawOut))
			}
		})
	}
}
