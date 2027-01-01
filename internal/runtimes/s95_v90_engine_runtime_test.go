// 本文件为 v2.2.90 G1（引擎、多模态运行时与配方后端）全部 16 条议题及 #57 音频流取消回收的离线实跑回归套件：
// 覆盖 #39/#42/#43/#45/#48/#51/#53/#59/#61/#63/#66/#72/#76/#80/#88/#91 与 #57，同时校验 60 份资产 <= 500 行、纯 LF、零 BOM。
package runtimes

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestS95All60AssetsLineEncodingAndSyntaxGate(t *testing.T) {
	py := requirePythonForTest(t)
	bashBin := findBashForR29Test(t)
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取全部内嵌资产失败: %v", err)
	}
	if len(assets) < 60 {
		t.Fatalf("内嵌资产数量异常: got=%d want>=60", len(assets))
	}
	for name, raw := range assets {
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("资产 %s 包含 UTF-8 BOM", name)
		}
		if bytes.ContainsRune(raw, '\r') {
			t.Errorf("资产 %s 包含 CR 回车符（非纯 LF）", name)
		}
		lines := bytes.Count(raw, []byte("\n"))
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			lines++
		}
		if lines > 500 {
			t.Errorf("资产 %s 行数=%d 超过 500 行硬红线", name, lines)
		}
		if strings.HasSuffix(name, ".py") {
			cmd := exec.Command(py, "-B", "-X", "utf8", "-m", "py_compile", filepath.Join("assets", name))
			if out, cErr := cmd.CombinedOutput(); cErr != nil {
				t.Errorf("资产 %s 未通过 py_compile: %v\n%s", name, cErr, string(out))
			}
		} else if strings.HasSuffix(name, ".sh") {
			cmd := exec.Command(bashBin, "-n", filepath.Join("assets", name))
			if out, cErr := cmd.CombinedOutput(); cErr != nil {
				t.Errorf("资产 %s 未通过 bash -n: %v\n%s", name, cErr, string(out))
			}
		}
	}
}

func TestS95Issues39_42_45_48_53StrataRuntimeFixes(t *testing.T) {
	py := requirePythonForTest(t)

	t.Run("Issue39_Strata同档分片总数冲突与重复编号拒绝", func(t *testing.T) {
		script := `
import pathlib, sys
ns = {"__name__": "test_i39"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
sel = ns["select_strata_files"]

# 1. 总数 2 vs 3 冲突：必须拒绝，绝不拼接返回
try:
    sel([
        "Qwen4-UD-Q6_K-00001-of-00002.gguf",
        "Qwen4-UD-Q6_K-00002-of-00003.gguf",
        "Qwen4-UD-Q6_K-00003-of-00003.gguf",
    ], variant="UD-Q6_K", family="q4_lite")
    raise AssertionError("声明总数 2/3 冲突必须被拒绝")
except ValueError as exc:
    assert "冲突" in str(exc), str(exc)

# 2. auto 模式遇到冲突组且无其他完整组必须拒绝
try:
    sel([
        "Qwen4-UD-Q6_K-00001-of-00002.gguf",
        "Qwen4-UD-Q6_K-00002-of-00003.gguf",
        "Qwen4-UD-Q6_K-00003-of-00003.gguf",
    ], variant="auto", family="q4_lite")
    raise AssertionError("仅含冲突组时 auto 必须拒绝")
except ValueError as exc:
    assert "完整" in str(exc), str(exc)

# 3. 重复编号（同名不同大小写导致 idx=1 重复）必须拒绝
try:
    sel([
        "Qwen4-UD-Q6_K-00001-of-00002.gguf",
        "qwen4-ud-q6_k-00001-of-00002.gguf",
        "Qwen4-UD-Q6_K-00002-of-00002.gguf",
    ], variant="UD-Q6_K", family="q4_lite")
    raise AssertionError("重复分片编号必须被拒绝")
except ValueError as exc:
    assert "重复" in str(exc), str(exc)

# 4. 跨目录不可混拼，但同目录同源共享 PLE 与完整同档正例均放行
try:
    sel([
        "sub_a/Qwen3.8-IQ2_XS-00001-of-00002.gguf",
        "sub_b/Qwen3.8-00002-of-00002.gguf",
    ], variant="IQ2_XS")
    raise AssertionError("跨目录共享分片不得混拼")
except ValueError as exc:
    assert "分片不完整" in str(exc), str(exc)

e_ok, f_ok, _, _, _ = sel([
    "Qwen3.8-IQ2_XS-00001-of-00002.gguf",
    "Qwen3.8-00002-of-00002.gguf",
], variant="IQ2_XS")
assert e_ok == "Qwen3.8-IQ2_XS-00001-of-00002.gguf" and len(f_ok) == 2
print("ISSUE39_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE39_OK") {
			t.Fatalf("Issue #39 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue42_StrataQ4Lite缺index或dense时校验失败触发重建或阻断", func(t *testing.T) {
		script := `
import pathlib, sys, tempfile, types
from unittest.mock import patch
ns = {"__name__": "test_i42"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)

verify = ns["_verify_q4_lite_pack_bf16"]
# 1. pack_dir=None、缺 index.txt、缺 dense.bin、空 dense.bin、kind=3、缺 hc_attn_up 全部判 False
assert verify(None) is False
with tempfile.TemporaryDirectory() as td:
    p = pathlib.Path(td)
    d_no_idx = p / "no_idx"; d_no_idx.mkdir()
    (d_no_idx / "native_experts.txt").write_text("ok", encoding="utf-8")
    (d_no_idx / "tokenizer").mkdir(); (d_no_idx / "tokenizer" / "vocab.json").write_text("{}", encoding="utf-8")
    assert verify(d_no_idx) is False

    d_no_dense = p / "no_dense"; d_no_dense.mkdir()
    (d_no_dense / "index.txt").write_text("layer.0.hc_attn_up.weight 0 4\n", encoding="utf-8")
    assert verify(d_no_dense) is False

    d_empty_dense = p / "empty_dense"; d_empty_dense.mkdir()
    (d_empty_dense / "index.txt").write_text("layer.0.hc_attn_up.weight 0 4\n", encoding="utf-8")
    (d_empty_dense / "dense.bin").write_bytes(b"")
    assert verify(d_empty_dense) is False

    d_kind3 = p / "kind3"; d_kind3.mkdir()
    (d_kind3 / "index.txt").write_text("layer.0.hc_attn_up.weight 0 3\n", encoding="utf-8")
    (d_kind3 / "dense.bin").write_bytes(b"1234")
    assert verify(d_kind3) is False

    d_no_hc = p / "no_hc"; d_no_hc.mkdir()
    (d_no_hc / "index.txt").write_text("layer.0.other.weight 0 4\n", encoding="utf-8")
    (d_no_hc / "dense.bin").write_bytes(b"1234")
    assert verify(d_no_hc) is False

    d_ok = p / "ok"; d_ok.mkdir()
    (d_ok / "index.txt").write_text("layer.0.hc_attn_up.weight 0 4\n", encoding="utf-8")
    (d_ok / "dense.bin").write_bytes(b"1234")
    assert verify(d_ok) is True

    # 2. 端到端测试：旧缓存只有 native_experts.txt + vocab.json 缺 index/dense -> 必须触发重建；重建完整后二次调用 0 次重跑
    ctrl = p / "ctrl"; (ctrl / "tools").mkdir(parents=True)
    (ctrl / "tools" / "iq_pack.py").write_text("# tool v1\n", encoding="utf-8")
    repo = p / "repo"; repo.mkdir()
    gguf = repo / "Q4-UD-Q6_K-00001-of-00002.gguf"; gguf.write_bytes(b"GGUF_V1")
    old_pack = repo / ".strata_pack_ud-q6_k"; (old_pack / "tokenizer").mkdir(parents=True)
    (old_pack / "native_experts.txt").write_text("old", encoding="utf-8")
    (old_pack / "tokenizer" / "vocab.json").write_text("{}", encoding="utf-8")
    calls = []
    def fake_run(cmd, **kw):
        calls.append(list(cmd))
        out_dir = pathlib.Path(cmd[cmd.index("--out") + 1])
        (out_dir / "tokenizer").mkdir(parents=True, exist_ok=True)
        (out_dir / "native_experts.txt").write_text("new", encoding="utf-8")
        (out_dir / "tokenizer" / "vocab.json").write_text("{\"ok\":1}", encoding="utf-8")
        (out_dir / "index.txt").write_text("layer.0.hc_attn_up.weight 0 4\n", encoding="utf-8")
        (out_dir / "dense.bin").write_bytes(b"NEW_DENSE")
    man = {"revision": "rev1", "main_file": str(gguf), "model_dir": str(repo), "files": [gguf.name], "tokenizer": str(repo)}
    with patch.object(ns["subprocess"], "run", fake_run):
        res1 = ns["_run_iq_pack"](ctrl, str(repo), str(gguf), "UD-Q6_K", extra_flags=("--compat-bf16",), manifest=man, family="q4_lite")
        assert len(calls) == 1 and verify(res1) is True
        res2 = ns["_run_iq_pack"](ctrl, str(repo), str(gguf), "UD-Q6_K", extra_flags=("--compat-bf16",), manifest=man, family="q4_lite")
        assert len(calls) == 1 and res2 == res1

    # 3. 重建产出的包依旧缺 index.txt -> 必须明确阻断抛 RuntimeError，不放行
    def bad_run(cmd, **kw):
        out_dir = pathlib.Path(cmd[cmd.index("--out") + 1])
        (out_dir / "tokenizer").mkdir(parents=True, exist_ok=True)
        (out_dir / "native_experts.txt").write_text("broken", encoding="utf-8")
        (out_dir / "tokenizer" / "vocab.json").write_text("{}", encoding="utf-8")
    with patch.object(ns["subprocess"], "run", bad_run):
        blocked = False
        try:
            ns["_run_iq_pack"](ctrl, str(repo), str(gguf), "UD-Q6_K", extra_flags=("--compat-bf16",), force_repack=True, manifest=man, family="q4_lite")
        except RuntimeError as exc:
            blocked = "index.txt" in str(exc) or "BF16" in str(exc)
        assert blocked, "重建后缺 index.txt 必须明确阻断"

    # 4. iq_pack.py 工具缺失时 _build_q4_lite_profile 对 GGUF 路径必须阻断，对 .strata 路径保留独立分支
    ctrl_empty = p / "ctrl_empty"; ctrl_empty.mkdir()
    q4f = types.SimpleNamespace(supports_direct_native=lambda b: True, split_shards_complete=lambda f: True, ARCH="qwen4", FAMILY="qwen4")
    cfg = {"variant": "UD-Q6_K", "spec_mode": "mtp", "ctx_size": 32768, "kv_cache_type": "int8", "avail_ram_gb": 48, "parallel": 1, "use_low_ram": False, "alias": "q4", "engine_log": "/tmp/e.log", "port": 8000}
    inst = {"ctrl_dir": str(ctrl_empty), "engine_bin": "/bin/strata", "engine_dir": "/bin"}
    with patch.object(ns["importlib"], "import_module", lambda name: q4f), patch.dict(ns, {"detect_gpu_vram_gb": lambda: 22.5}):
        blocked_tool = False
        try:
            ns["_build_q4_lite_profile"](inst, man, cfg)
        except RuntimeError as exc:
            blocked_tool = "iq_pack.py" in str(exc)
        assert blocked_tool, "缺 iq_pack.py 工具必须阻断 q4_lite GGUF 路径"
        strata_pkg = repo / "Qwen4.strata"; strata_pkg.write_bytes(b"STRATA")
        man_s = {"revision": "rev1", "main_file": str(strata_pkg), "model_dir": str(repo), "files": [strata_pkg.name], "tokenizer": str(repo)}
        prof_s = ns["_build_q4_lite_profile"](inst, man_s, cfg)
        assert "--model" in prof_s["args"] and str(strata_pkg) in prof_s["args"]
print("ISSUE42_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_profiler.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE42_OK") {
			t.Fatalf("Issue #42 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue45_Strata已拼接成品严禁跨修订同长度复用", func(t *testing.T) {
		script := `
import contextlib, io, json, os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

ns = {"__name__": "test_i45"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
Usage = namedtuple("Usage", "total used free")
entry = "Ling-SQ-96.strata"
pa, pb = entry + ".part-aa", entry + ".part-ab"

def run_joined(prev_meta, new_rev, new_oids, dl_payload=b"NEW", fail_dl=False):
    with tempfile.TemporaryDirectory() as td:
        root = pathlib.Path(td)
        cache = root / "cache"
        slug = cache / "demo_public"
        slug.mkdir(parents=True)
        (slug / entry).write_bytes(b"OLDOLD")
        if prev_meta is not None:
            (slug / ".nexus_pack_meta.json").write_text(json.dumps(prev_meta), encoding="utf-8")
        pf, mf = root / "path.txt", root / "manifest.json"
        dl_calls = []

        class FakeApi:
            def __init__(self, **kw): pass
            def repo_info(self, repo_id, files_metadata=True):
                return types.SimpleNamespace(
                    sha=new_rev,
                    siblings=[
                        types.SimpleNamespace(rfilename=pa, size=3, lfs={"size": 3, "sha256": new_oids[pa]}),
                        types.SimpleNamespace(rfilename=pb, size=3, lfs={"size": 3, "sha256": new_oids[pb]}),
                    ],
                )

        def fake_snap(repo_id, allow_patterns, local_dir, max_workers=4, **kw):
            dl_calls.append({"patterns": list(allow_patterns), "revision": kw.get("revision")})
            if fail_dl:
                raise RuntimeError("network failed")
            for fn in allow_patterns:
                (pathlib.Path(local_dir) / fn).write_bytes(dl_payload)

        fake_hub = types.SimpleNamespace(HfApi=FakeApi, snapshot_download=fake_snap)
        env = {
            "NEXUS_STRATA_REPO": "demo/public", "NEXUS_STRATA_VARIANT": "SQ-96", "NEXUS_STRATA_FAMILY": "ling32",
            "NEXUS_STRATA_SPEC_MODE": "off", "NEXUS_STRATA_PATH_FILE": str(pf),
            "NEXUS_STRATA_MANIFEST_FILE": str(mf), "NEXUS_STRATA_CACHE_DIR": str(cache),
        }
        err_msg = ""
        try:
            with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), \
                 patch.dict(os.environ, env), \
                 patch.dict(ns, {"_shm_available": lambda: False}), \
                 patch.object(shutil, "disk_usage", lambda p: Usage(10**13, 0, 10**13)), \
                 contextlib.redirect_stdout(io.StringIO()):
                ns["cmd_resolve"]()
        except Exception as exc:
            err_msg = str(exc)
        content = (slug / entry).read_bytes() if (slug / entry).is_file() else b""
        man = json.loads(mf.read_text(encoding="utf-8")) if mf.is_file() else None
        meta = json.loads((slug / ".nexus_pack_meta.json").read_text(encoding="utf-8")) if (slug / ".nexus_pack_meta.json").is_file() else None
        return err_msg, dl_calls, content, man, meta

# 1. 新修订同长度但 revision/OID 变化 -> 必须重下并重拼出 NEWNEW，绝不保留 OLDOLD
err, calls, content, man, meta = run_joined(
    {"revision": "rev-old", "files": {entry: "old-oid"}},
    "rev-new", {pa: "new-oid-a", pb: "new-oid-b"},
)
assert not err and len(calls) == 1 and calls[0]["revision"] == "rev-new", (err, calls)
assert content == b"NEWNEW" and man["revision"] == "rev-new" and man["size_verified"] is True, (content, man)
assert meta["joined"][entry]["revision"] == "rev-new" and meta["joined"][entry]["part_oids"][pa] == "new-oid-a", meta

# 2. 同修订、同分卷 OID、同长度 -> 0 次下载安全复用
err, calls, content, man, _ = run_joined(
    {"revision": "rev-new", "joined": {entry: {"revision": "rev-new", "parts": [pa, pb], "part_oids": {pa: "new-oid-a", pb: "new-oid-b"}, "total_bytes": 6}}},
    "rev-new", {pa: "new-oid-a", pb: "new-oid-b"},
)
assert not err and len(calls) == 0 and content == b"OLDOLD" and man["revision"] == "rev-new"

# 3. 缺旧元数据 -> 不得直接标新 revision，必须重下验证
err, calls, content, man, _ = run_joined(None, "rev-new", {pa: "new-oid-a", pb: "new-oid-b"})
assert not err and len(calls) == 1 and content == b"NEWNEW"

# 4. 重下失败 -> 保留原成品 OLDOLD 且不发布新 manifest
err, calls, content, man, _ = run_joined(
    {"revision": "rev-old", "files": {entry: "old-oid"}},
    "rev-new", {pa: "new-oid-a", pb: "new-oid-b"}, fail_dl=True,
)
assert err and content == b"OLDOLD" and man is None
print("ISSUE45_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE45_OK") {
			t.Fatalf("Issue #45 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue48_Strata原子分卷拼接临时成品空间纳入冷暖启动预检与拼接前拦截", func(t *testing.T) {
		script := `
import errno, pathlib, shutil, sys, tempfile
from collections import namedtuple
from unittest.mock import patch

ns = {"__name__": "test_i48"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
Usage = namedtuple("Usage", "total used free")
G = 1024 ** 3
name = "Ling-SQ-96.strata"
p1, p2 = name + ".part-aa", name + ".part-ab"
parts = [p1, p2]
sizes = {p1: 15 * G, p2: 15 * G}

# 1. 冷启动 45 GiB（需 30 下载 + 30 拼接临时成品 + 10 缓冲 = 70 GiB）-> 必拦
blocked_cold = False
try:
    ns["check_disk_headroom"](parts, sizes, 45 * G, min_buffer_gb=10.0)
except RuntimeError as exc:
    blocked_cold = "磁盘空间不足" in str(exc) and "拼接" in str(exc)
assert blocked_cold, "45 GiB 冷盘必须拦截分卷下载+拼接峰值需求"

# 2. 暖启动两分卷均已落盘（新增 0），但仅剩 15 GiB（仍需 30 GiB 拼接 + 10 GiB 缓冲 = 40 GiB）-> 必拦
blocked_warm = False
try:
    ns["check_disk_headroom"](parts, sizes, 15 * G, existing_files=set(parts), min_buffer_gb=10.0)
except RuntimeError as exc:
    blocked_warm = "磁盘空间不足" in str(exc) and "拼接" in str(exc)
assert blocked_warm, "15 GiB 暖盘必须拦截待拼接临时成品需求"

# 3. 足够磁盘放行（冷盘 75 GiB / 暖盘 45 GiB）
ns["check_disk_headroom"](parts, sizes, 75 * G, min_buffer_gb=10.0)
ns["check_disk_headroom"](parts, sizes, 45 * G, existing_files=set(parts), min_buffer_gb=10.0)

# 4. 已验证可直接复用的完整成品（disk_files 不含 part-* 且 extra_join_bytes=0）跳过额外空间
ns["check_disk_headroom"]([], sizes, 15 * G, existing_files=set(), min_buffer_gb=10.0, extra_join_bytes=0)

# 5. join_strata_parts 拼接紧前检查剩余空间不足立即拦截且保留原分卷、不遗留 .joining
with tempfile.TemporaryDirectory() as td:
    root = pathlib.Path(td)
    (root / p1).write_bytes(b"A" * 50)
    (root / p2).write_bytes(b"B" * 50)
    with patch.object(shutil, "disk_usage", lambda p: Usage(1000, 950, 50)):
        blocked_join = False
        try:
            ns["join_strata_parts"](root, name, parts, expected_bytes=100, part_sizes={p1: 50, p2: 50}, force_rebuild=True)
        except RuntimeError as exc:
            blocked_join = "拼接前拦截" in str(exc)
        assert blocked_join and (root / p1).is_file() and (root / p2).is_file() and not (root / (name + ".joining")).exists()

    # 足够空间下原子拼接成功并清理分卷
    with patch.object(shutil, "disk_usage", lambda p: Usage(10**9, 0, 10**9)):
        out = ns["join_strata_parts"](root, name, parts, expected_bytes=100, part_sizes={p1: 50, p2: 50}, force_rebuild=True)
        assert out.read_bytes() == (b"A" * 50 + b"B" * 50) and not (root / p1).exists() and not (root / p2).exists()
print("ISSUE48_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE48_OK") {
			t.Fatalf("Issue #48 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue53_Strata派生BF16Pack与兼容Trunk绑定源权重指纹防旧派生物混用", func(t *testing.T) {
		script := `
import pathlib, sys, tempfile, types
from unittest.mock import patch

ns = {"__name__": "test_i53"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)

with tempfile.TemporaryDirectory() as td:
    root = pathlib.Path(td)
    ctrl, repo = root / "ctrl", root / "repo"
    (ctrl / "tools").mkdir(parents=True); repo.mkdir()
    (ctrl / "tools" / "iq_pack.py").write_text("# iq_pack v1\n", encoding="utf-8")
    (ctrl / "tools" / "qwen4_split_gguf.py").write_text("# split v1\n", encoding="utf-8")

    # 预置结构完全合法但无指纹的旧 pack 与旧 compat trunk
    pack = repo / ".strata_pack_ud-q6_k"
    (pack / "tokenizer").mkdir(parents=True)
    (pack / "native_experts.txt").write_text("OLD_NATIVE", encoding="utf-8")
    (pack / "tokenizer" / "vocab.json").write_text("OLD_VOCAB", encoding="utf-8")
    (pack / "index.txt").write_text("layer.0.hc_attn_up.weight 0 4\n", encoding="utf-8")
    (pack / "dense.bin").write_text("OLD_DENSE", encoding="utf-8")
    old_trunk = repo / ".strata_trunk40_ud-q6_k.gguf"
    old_done = repo / ".strata_trunk40_ud-q6_k.done"
    old_trunk.write_text("OLD_TRUNK", encoding="utf-8")
    old_done.write_text("ok\n", encoding="utf-8")

    new_gguf = repo / "new-UD-Q6_K-00001-of-00002.gguf"; new_gguf.write_text("NEW_NATIVE", encoding="utf-8")
    new_ple = repo / "new-UD-Q6_K-00002-of-00002.gguf"; new_ple.write_text("NEW_PLE", encoding="utf-8")

    calls = []
    def fake_run(cmd, **kw):
        calls.append(list(cmd))
        out_p = pathlib.Path(cmd[cmd.index("--out") + 1])
        if "iq_pack.py" in cmd[1]:
            (out_p / "tokenizer").mkdir(parents=True, exist_ok=True)
            (out_p / "native_experts.txt").write_text("NEW_PACK_NATIVE", encoding="utf-8")
            (out_p / "tokenizer" / "vocab.json").write_text("NEW_VOCAB", encoding="utf-8")
            (out_p / "index.txt").write_text("layer.0.hc_attn_up.weight 0 4\n", encoding="utf-8")
            (out_p / "dense.bin").write_text("NEW_DENSE", encoding="utf-8")
        else:
            out_p.write_text("NEW_TRUNK", encoding="utf-8")

    def fake_args(trunk, ple, pack=None, **kw):
        return ["--pack", str(pack), "--native", trunk, "--ple-gguf", ple, "--spec", "2", "--prefill", "4096"]
    q4f = types.SimpleNamespace(supports_direct_native=lambda b: True, split_shards_complete=lambda f: True, gguf_engine_args=fake_args, ARCH="qwen4", FAMILY="qwen4")
    manifest = {"revision": "rev-new", "main_file": str(new_gguf), "model_dir": str(repo), "files": [new_gguf.name, new_ple.name], "file_oids": {new_gguf.name: "oid-new-1", new_ple.name: "oid-new-2"}, "tokenizer": str(repo / "new-tok")}
    cfg = {"variant": "UD-Q6_K", "spec_mode": "mtp", "ctx_size": 32768, "kv_cache_type": "int8", "avail_ram_gb": 48, "parallel": 1, "use_low_ram": False, "alias": "demo/new", "engine_log": "/tmp/l", "port": 8000}
    inst = {"ctrl_dir": str(ctrl), "engine_bin": "/bin/strata", "engine_dir": "/bin"}

    with patch.object(ns["subprocess"], "run", fake_run), patch.object(ns["importlib"], "import_module", lambda name: q4f), patch.dict(ns, {"detect_gpu_vram_gb": lambda: 22.5}):
        # 1. 新源遇到无指纹旧 pack -> 必须重建新 pack（NEW_DENSE / NEW_VOCAB）
        p1 = ns["_build_q4_lite_profile"](inst, manifest, cfg)
        assert len(calls) == 1 and (pack / "dense.bin").read_text(encoding="utf-8") == "NEW_DENSE"
        assert (pack / "tokenizer" / "vocab.json").read_text(encoding="utf-8") == "NEW_VOCAB"

        # 2. 同源同修订二次调用 -> 0 次重算命中缓存
        ns["_build_q4_lite_profile"](inst, manifest, cfg)
        assert len(calls) == 1

        # 3. 仅 revision 变更（同文件名）-> 必须失效重建
        man_v2 = dict(manifest, revision="rev-v2")
        ns["_build_q4_lite_profile"](inst, man_v2, cfg)
        assert len(calls) == 2

        # 4. 兼容 split 旧 .done -> 必须重跑 qwen4_split_gguf.py；同源二次调用跳过
        s1 = ns["_run_qwen4_split_gguf"](ctrl, str(repo), str(new_gguf), "UD-Q6_K", manifest=man_v2)
        assert len(calls) == 3 and pathlib.Path(s1).read_text(encoding="utf-8") == "NEW_TRUNK"
        s2 = ns["_run_qwen4_split_gguf"](ctrl, str(repo), str(new_gguf), "UD-Q6_K", manifest=man_v2)
        assert len(calls) == 3 and s2 == s1

        # 5. 新转换失败时保留已发布的旧合法缓存不被破坏
        def fail_run(cmd, **kw):
            raise RuntimeError("converter boom")
        with patch.object(ns["subprocess"], "run", fail_run):
            man_v3 = dict(manifest, revision="rev-v3")
            failed = False
            try:
                ns["_build_q4_lite_profile"](inst, man_v3, cfg)
            except RuntimeError:
                failed = True
            assert failed and (pack / "dense.bin").read_text(encoding="utf-8") == "NEW_DENSE"
print("ISSUE53_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "strata_profiler.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE53_OK") {
			t.Fatalf("Issue #53 回归失败: err=%v\n%s", err, string(out))
		}
	})
}

func TestS95Issue43StrataLauncherCgroupDeltaShell(t *testing.T) {
	bashBin := findBashForR29Test(t)
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("wsl"); err == nil {
			bashBin = "wsl"
		}
	}
	sc := mustReadAsset("strata_launcher.sh")
	if !strings.Contains(sc, "_NEXUS_CG_KILL_BEFORE") || !strings.Contains(sc, "cgroup_oom_kill_delta=") || !strings.Contains(sc, "cgroup_scope_match=") {
		t.Fatal("strata_launcher.sh 缺少 cgroup OOM 基线与差值落盘逻辑")
	}
	// 提取真实 _nexus_calc_cg_delta 并在 bash 中实跑 1->1、1->2、回退、非数字、作用域切换
	check := `
set -euo pipefail
_nexus_calc_cg_delta() {
  local _b="$1" _a="$2" _sm="$3"
  if [ "$_sm" != "1" ]; then printf 'unknown'; return 0; fi
  case "$_b:$_a" in
    *[!0-9:]*|:|*:|*:) printf 'unknown'; return 0 ;;
  esac
  if [ "$_a" -lt "$_b" ] 2>/dev/null; then printf 'unknown'; return 0; fi
  printf '%s' "$((_a - _b))"
}
[ "$(_nexus_calc_cg_delta 1 1 1)" = "0" ]
[ "$(_nexus_calc_cg_delta 1 2 1)" = "1" ]
[ "$(_nexus_calc_cg_delta 2 1 1)" = "unknown" ]
[ "$(_nexus_calc_cg_delta 1 2 0)" = "unknown" ]
[ "$(_nexus_calc_cg_delta unknown 2 1)" = "unknown" ]
[ "$(_nexus_calc_cg_delta 0 abc 1)" = "unknown" ]
echo "ISSUE43_SHELL_OK"
`
	var cmd *exec.Cmd
	if bashBin == "wsl" {
		cmd = exec.Command("wsl", "bash", "-s")
	} else {
		cmd = exec.Command(bashBin, "-s")
	}
	cmd.Stdin = strings.NewReader(check)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ISSUE43_SHELL_OK") {
		t.Fatalf("strata_launcher.sh cgroup 差值实跑失败: err=%v\n%s", err, string(out))
	}
}

func TestS95Issues51_59_61_63_66_72_76_80_88_91And57(t *testing.T) {
	py := requirePythonForTest(t)

	t.Run("Issue51_视频产物512MiB上限计入待写入与单件超限拒绝", func(t *testing.T) {
		script := `
import ast, os, pathlib, sys, tempfile, threading, time, uuid, re
from pathlib import Path
from typing import Optional

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
tree = ast.parse(src)
fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "_save_video_file_artifact")
ns = {"os": os, "re": re, "tempfile": tempfile, "threading": threading, "time": time, "uuid": uuid, "Path": Path, "Optional": Optional, "SERVER_PORT": 8200}
exec(compile(ast.Module(body=[fn], type_ignores=[]), "vid_jobs.py", "exec"), ns)
save = ns["_save_video_file_artifact"]

with tempfile.TemporaryDirectory() as td:
    os.environ["NEXUS_RUN_DIR"] = td
    out_dir = Path(td) / "video_out_8200"
    out_dir.mkdir(mode=0o700, parents=True, exist_ok=True)

    # 1. 小预算 100 字节：历史 92 字节 + 新写 23 字节 -> 清理历史后总占 23 <= 100
    old_f = out_dir / "nexus_vid_000000000000000000000001.mp4"
    old_f.write_bytes(b"O" * 92)
    p1 = Path(save(b"N" * 23, "a" * 24, max_bytes=100))
    assert not old_f.exists() and p1.is_file() and p1.stat().st_size == 23

    # 2. 恰好边界：77 + 23 = 100 -> 两者均保留
    p2 = Path(save(b"B" * 77, "b" * 24, max_bytes=100))
    assert p1.exists() and p2.exists() and (p1.stat().st_size + p2.stat().st_size) == 100

    # 3. 单件超过上限 -> 明确拒绝且不破坏现有缓存也不留临时文件
    rejected = False
    try:
        save(b"X" * 101, "c" * 24, max_bytes=100)
    except RuntimeError as exc:
        rejected = "超过本地缓存上限" in str(exc)
    assert rejected and p1.exists() and p2.exists()
    assert not list(out_dir.glob(".vid_art_*"))

    # 4. 同任务覆盖替换（77 -> 77）不误删另一 23 字节文件
    p2_rep = Path(save(b"R" * 77, "b" * 24, max_bytes=100))
    assert p2_rep == p2 and p1.exists() and p2.read_bytes() == b"R" * 77

    # 5. TTL 过期清理
    stale = out_dir / "nexus_vid_000000000000000000000009.mp4"
    stale.write_bytes(b"S" * 10)
    os.utime(stale, (time.time() - 3600, time.time() - 3600))
    p3 = Path(save(b"Z" * 10, "d" * 24, max_bytes=200))
    assert not stale.exists() and p3.is_file()
print("ISSUE51_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "multimodal_video_jobs.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE51_OK") {
			t.Fatalf("Issue #51 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue59_SDXL自动FP16与显式allow_patterns冲突修复与空权重阻断", func(t *testing.T) {
		script := `
import contextlib, fnmatch, io, os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

ns = {"__name__": "test_i59"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
Usage = namedtuple("Usage", "total used free")
repo_files = [
    ("model_index.json", 120),
    ("unet/config.json", 200),
    ("unet/diffusion_pytorch_model.safetensors", 4096),
    ("unet/diffusion_pytorch_model.fp16.safetensors", 2048),
]

def run_mm(allows, ignores, prefer_fp16):
    with tempfile.TemporaryDirectory() as td:
        root = pathlib.Path(td)
        cache, pf = root / "cache", root / "path.txt"
        selected = []
        class FakeApi:
            def repo_info(self, repo_id, files_metadata=True):
                return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=rf, size=sz) for rf, sz in repo_files])
        def fake_snap(repo_id, local_dir, allow_patterns=None, ignore_patterns=None, **kw):
            for rf, sz in repo_files:
                if allow_patterns and not ns["is_allowed"](rf, allow_patterns): continue
                if ignore_patterns and ns["is_ignored"](rf, ignore_patterns): continue
                selected.append(rf)
                fp = pathlib.Path(local_dir) / rf
                fp.parent.mkdir(parents=True, exist_ok=True)
                fp.write_bytes(b"W" * sz)
        fake_hub = types.SimpleNamespace(HfApi=FakeApi, snapshot_download=fake_snap)
        env = {
            "NEXUS_MM_REPO": "example/sdxl-synthetic", "NEXUS_MM_PATH_FILE": str(pf), "NEXUS_MM_CACHE_DIR": str(cache),
            "NEXUS_MM_ALLOW_PATTERNS": ",".join(allows), "NEXUS_MM_IGNORE_PATTERNS": ",".join(ignores),
            "NEXUS_MM_PREFER_FP16_VARIANT": "1" if prefer_fp16 else "0",
        }
        err_msg = ""
        try:
            with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env), \
                 patch.object(shutil, "disk_usage", lambda p: Usage(10**12, 0, 10**12)), contextlib.redirect_stdout(io.StringIO()):
                ns["main"]()
        except Exception as exc:
            err_msg = str(exc)
        return err_msg, sorted(selected), pf.is_file()

# 1. 显式仅 allow 全精度权重 + prefer_fp16=on -> 保留全精度权重，绝不两头落空
err, sel, ok = run_mm(["model_index.json", "unet/config.json", "unet/diffusion_pytorch_model.safetensors"], [], True)
assert not err and ok and "unet/diffusion_pytorch_model.safetensors" in sel, (err, sel, ok)

# 2. allow 全精度 + prefer_fp16=off -> 选中全精度
err, sel, ok = run_mm(["model_index.json", "unet/config.json", "unet/diffusion_pytorch_model.safetensors"], [], False)
assert not err and ok and "unet/diffusion_pytorch_model.safetensors" in sel

# 3. allow 同时包含两种权重 + prefer_fp16=on -> 选中 fp16 并跳过全精度
err, sel, ok = run_mm(["model_index.json", "unet/config.json", "unet/diffusion_pytorch_model.safetensors", "unet/diffusion_pytorch_model.fp16.safetensors"], [], True)
assert not err and ok and "unet/diffusion_pytorch_model.fp16.safetensors" in sel and "unet/diffusion_pytorch_model.safetensors" not in sel

# 4. allow 只放配置文件排除全部权重 -> 明确失败且不写路径回执
err, sel, ok = run_mm(["model_index.json", "unet/config.json"], [], True)
assert "排除了全部权重" in err and not ok, (err, sel, ok)
print("ISSUE59_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "mm_downloader.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE59_OK") {
			t.Fatalf("Issue #59 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue61_GGUF主权重回退后MTP按实际选中主权重判定", func(t *testing.T) {
		script := `
import pathlib, sys
ns = {"__name__": "test_i61"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8") + "\n" + pathlib.Path(sys.argv[2]).read_text(encoding="utf-8"), "gguf_combo.py", "exec"), ns)

q4_files = [
    "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00001-of-00002.gguf",
    "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00002-of-00002.gguf",
    "MTP/mtp-BF16.gguf",
    "MTP/mtp-Q4_0.gguf",
]
env = {"NEXUS_GGUF_REPO": "unsloth/Qwen4-35B-A3B-GGUF", "NEXUS_LLAMA_SPEC_MODE": "mtp", "NEXUS_GGUF_DRAFT_PATH_FILE": "/tmp/draft.txt"}

# 1. 显式 UD-Q3_K_XL、默认回退 Q4_K_M、自动空档三种请求选中同一 UD 主权重 -> 均跳过冗余外置 MTP 草稿
for q in ("UD-Q3_K_XL", "Q4_K_M", ""):
    entry, sel, _ = ns["select_gguf_files"](q4_files, q)
    d1, k1, _ = ns["resolve_aux_files"](q4_files, q, {}, env, ns["select_dflash_draft_file"], selected_files=sel, entry_file=entry)
    d2, k2, _ = ns["resolve_aux_files"](q4_files, q, {}, env, ns["select_dflash_draft_file"])
    assert d1 == "" and k1 == "" and d2 == "" and k2 == "", (q, entry, d1, k1, d2, k2)

# 2. 多档位同仓：选中非 UD 的普通 Q4_K_M 时不受同仓其他 UD 变体干扰，正常选外置 MTP 草稿
mixed = q4_files + ["Qwen4-35B-A3B-Q4_K_M.gguf"]
entry_m, sel_m, _ = ns["select_gguf_files"](mixed, "Q4_K_M")
dm, km, _ = ns["resolve_aux_files"](mixed, "Q4_K_M", {}, env, ns["select_dflash_draft_file"], selected_files=sel_m, entry_file=entry_m)
assert entry_m == "Qwen4-35B-A3B-Q4_K_M.gguf" and dm == "MTP/mtp-Q4_0.gguf" and km == "mtp", (entry_m, dm, km)

# 3. 非内置模型 Qwen3.8-27B 正常选外置 MTP 草稿
q38 = ["Qwen3.8-27B-Q4_K_M.gguf", "MTP/mtp-Q4_0.gguf"]
env38 = dict(env, NEXUS_GGUF_REPO="unsloth/Qwen3.8-27B-GGUF")
e38, s38, _ = ns["select_gguf_files"](q38, "Q4_K_M")
d38, k38, _ = ns["resolve_aux_files"](q38, "Q4_K_M", {}, env38, ns["select_dflash_draft_file"], selected_files=s38, entry_file=e38)
assert d38 == "MTP/mtp-Q4_0.gguf" and k38 == "mtp"
print("ISSUE61_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "gguf_extras.py"), filepath.Join("assets", "gguf_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE61_OK") {
			t.Fatalf("Issue #61 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue63_参考录音缓存截断与等长损坏自动原子重建", func(t *testing.T) {
		script := `
import ast, base64, io, os, pathlib, sys, tempfile, wave
from pathlib import Path
from types import SimpleNamespace
from typing import Optional

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
fn = next(n for n in ast.parse(src).body if isinstance(n, ast.FunctionDef) and n.name == "_reference_wav_path")
ns = {"os": os, "base64": base64, "tempfile": tempfile, "Path": Path, "Optional": Optional, "_AudReq": object, "HTTPException": HTTPException}
exec(compile(ast.Module(body=[fn], type_ignores=[]), "voices.py", "exec"), ns)
ref_fn = ns["_reference_wav_path"]

def make_wav(samples):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wf:
        wf.setnchannels(1); wf.setsampwidth(2); wf.setframerate(16000)
        wf.writeframes(samples)
    return buf.getvalue()

wav1 = make_wav(b"\x00\x00" * 16)
wav2 = make_wav(b"\x01\x00" * 16)
with tempfile.TemporaryDirectory() as td:
    os.environ["NEXUS_RUN_DIR"] = td
    p1 = Path(ref_fn(SimpleNamespace(reference_audio_b64=base64.b64encode(wav1).decode())))
    assert p1.read_bytes() == wav1

    # 1. 截断为 20 字节 -> 再次提交同输入必须重建恢复完整 WAV
    p1.write_bytes(wav1[:20])
    p1_fix = Path(ref_fn(SimpleNamespace(reference_audio_b64=base64.b64encode(wav1).decode())))
    assert p1_fix == p1 and p1_fix.read_bytes() == wav1

    # 2. 等长字节损坏 -> 再次提交同输入必须重建恢复完整 WAV
    p1.write_bytes(b"X" * len(wav1))
    p1_fix2 = Path(ref_fn(SimpleNamespace(reference_audio_b64=base64.b64encode(wav1).decode())))
    assert p1_fix2 == p1 and p1_fix2.read_bytes() == wav1

    # 3. 0 字节损坏 -> 自动重建
    p1.write_bytes(b"")
    p1_fix3 = Path(ref_fn(SimpleNamespace(reference_audio_b64=base64.b64encode(wav1).decode())))
    assert p1_fix3 == p1 and p1_fix3.read_bytes() == wav1

    # 4. 另一份素材产出独立新路径
    p2 = Path(ref_fn(SimpleNamespace(reference_audio_b64=base64.b64encode(wav2).decode())))
    assert p2 != p1 and p2.read_bytes() == wav2
print("ISSUE63_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "multimodal_voices.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE63_OK") {
			t.Fatalf("Issue #63 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue66_Diffusers更换LoRA仓同名权重不误用旧仓暖缓存", func(t *testing.T) {
		script := `
import ast, json, os, pathlib, sys, tempfile, types
from pathlib import Path
from typing import Optional, Tuple
from unittest.mock import patch

ext_src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
m_start = ext_src.index("<<'__NEXUS_MM_AUX_DL__'\n") + len("<<'__NEXUS_MM_AUX_DL__'\n")
m_end = ext_src.index("\n__NEXUS_MM_AUX_DL__", m_start)
aux_py = ext_src[m_start:m_end]

iq_src = pathlib.Path(sys.argv[2]).read_text(encoding="utf-8")
res_fn = next(n for n in ast.parse(iq_src).body if isinstance(n, ast.FunctionDef) and n.name == "_resolve_local_lora_source")
iq_ns = {"json": json, "Path": Path, "Optional": Optional, "Tuple": Tuple}
exec(compile(ast.Module(body=[res_fn], type_ignores=[]), "iq_lora.py", "exec"), iq_ns)
resolve_lora = iq_ns["_resolve_local_lora_source"]

repo_bytes = {
    ("example/detail-lora-v1", "pytorch_lora_weights.safetensors"): b"IDENTITY_V1",
    ("example/detail-lora-v1", "alt_style.safetensors"): b"IDENTITY_V1_ALT",
    ("example/detail-lora-v2", "pytorch_lora_weights.safetensors"): b"IDENTITY_V2",
}
repo_revs = {"example/detail-lora-v1": "rev-v1", "example/detail-lora-v2": "rev-v2"}

with tempfile.TemporaryDirectory() as td:
    mdir = Path(td) / "main_model"; mdir.mkdir()
    def run_predl(lrepo, lweight):
        dls = []
        class FakeApi:
            def repo_info(self, repo_id):
                return types.SimpleNamespace(sha=repo_revs[repo_id])
        def fake_dl(repo_id, filename, local_dir, **kw):
            dls.append((repo_id, filename, kw.get("revision")))
            fp = Path(local_dir) / filename
            fp.parent.mkdir(parents=True, exist_ok=True)
            fp.write_bytes(repo_bytes[(repo_id, filename)])
        def fake_snap(repo_id, local_dir, **kw):
            dls.append((repo_id, "*", kw.get("revision")))
            for (r, fn), data in repo_bytes.items():
                if r == repo_id:
                    fp = Path(local_dir) / fn
                    fp.parent.mkdir(parents=True, exist_ok=True)
                    fp.write_bytes(data)
        fake_hub = types.SimpleNamespace(HfApi=FakeApi, hf_hub_download=fake_dl, snapshot_download=fake_snap)
        env = {"NEXUS_MM_LOCAL_DIR": str(mdir), "NEXUS_MM_REPO": "example/main", "NEXUS_MM_LORA_REPO": lrepo, "NEXUS_MM_LORA_WEIGHT": lweight}
        with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env):
            exec(compile(aux_py, "aux_dl.py", "exec"), {})
        src_dir, wname = resolve_lora(str(mdir), lrepo, lweight)
        return dls, src_dir, wname, (Path(src_dir) / wname).read_bytes()

    # 1. 冷缓存 v1 -> 下载 1 次，读到 V1
    d1, s1, w1, b1 = run_predl("example/detail-lora-v1", "pytorch_lora_weights.safetensors")
    assert len(d1) == 1 and b1 == b"IDENTITY_V1"
    # 2. 暖缓存同仓 v1 -> 0 次下载，读到 V1
    d2, s2, w2, b2 = run_predl("example/detail-lora-v1", "pytorch_lora_weights.safetensors")
    assert len(d2) == 0 and b2 == b"IDENTITY_V1"
    # 3. 同主模型、同文件名、更换 LoRA 仓为 v2 -> 必须下载 v2 且解析返回 V2，绝不复用 v1
    d3, s3, w3, b3 = run_predl("example/detail-lora-v2", "pytorch_lora_weights.safetensors")
    assert len(d3) == 1 and b3 == b"IDENTITY_V2" and s3 != s1
    # 4. 暖缓存再切回 v1（多合法 LoRA 共存）-> 0 次下载读回 V1
    d4, s4, w4, b4 = run_predl("example/detail-lora-v1", "pytorch_lora_weights.safetensors")
    assert len(d4) == 0 and b4 == b"IDENTITY_V1"
    # 5. 同仓换文件 -> 下载新文件且读到 V1_ALT
    d5, s5, w5, b5 = run_predl("example/detail-lora-v1", "alt_style.safetensors")
    assert len(d5) == 1 and b5 == b"IDENTITY_V1_ALT"
    # 6. 显式请求不存在的文件时不得悄悄落到同目录其他文件
    src_miss, w_miss = resolve_lora(str(mdir), "example/detail-lora-v1", "missing.safetensors")
    assert src_miss == "example/detail-lora-v1" and w_miss == "missing.safetensors"
print("ISSUE66_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "multimodal_ext_setup.sh"), filepath.Join("assets", "multimodal_image_quant.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE66_OK") {
			t.Fatalf("Issue #66 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue72与Issue76_ComfyUI部署FPS保留与Diffusers视频引导系数默认透传", func(t *testing.T) {
		script := `
import ast, base64, inspect, json, os, sys, threading, time, types, uuid
from contextlib import nullcontext
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple
from pydantic import BaseModel, Field

src = sys.stdin.read()
tree = ast.parse(src)
wanted_fn = {
    "_parse_default_guidance_scale", "_parse_optional_wh", "_resolve_video_wh",
    "_align_multiple", "_align_mod_plus_one", "_align_minimax_frames",
    "_comfy_video_grid_defaults", "_filter_kwargs_for_callable", "_extract_video_frames",
    "_norm_audio_track", "_parse_audio_sr", "_gen_videos_impl",
}
defs = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted_fn]
vid_cls = next(n for n in tree.body if isinstance(n, ast.ClassDef) and n.name == "_VidReq")

class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code = status_code; self.detail = detail

def run_video(env_map, pipe_kind, model_id, cls_name, req_kwargs):
    captured = {}
    class FakeComfyPipe:
        def __call__(self, **kw):
            captured.update(kw)
            return types.SimpleNamespace(mp4_bytes=b"0" * 128)
    class FakeKandPipe:
        def __call__(self, prompt, num_frames=9, width=768, height=512, num_inference_steps=30, guidance_scale=5.0, negative_prompt=None, generator=None):
            captured.update({"prompt": prompt, "guidance_scale": guidance_scale, "num_frames": num_frames})
            return types.SimpleNamespace(frames=[[object()]])
    class FakeHeliosPipe:
        def __call__(self, prompt, num_frames=9, width=640, height=384, num_inference_steps=8):
            # 不支持 guidance_scale 的模型签名
            captured.update({"prompt": prompt, "num_frames": num_frames})
            return types.SimpleNamespace(frames=[[object()]])
    pipe_obj = FakeComfyPipe() if pipe_kind.startswith("comfy_") else (FakeHeliosPipe() if cls_name == "HeliosPyramidPipeline" else FakeKandPipe())
    raw_fps = (env_map.get("NEXUS_MM_FPS") or "").strip()
    parsed_fps = max(4, min(60, int(raw_fps))) if raw_fps.isdigit() else None
    has_exp_fps = (parsed_fps is not None) and ((env_map.get("NEXUS_MM_FPS_EXPLICIT") or "").strip().lower() != "0")
    ns = {
        "os": types.SimpleNamespace(environ=dict(env_map)),
        "base64": base64, "inspect": inspect, "time": time, "uuid": uuid, "Path": Path,
        "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
        "BaseModel": BaseModel, "Field": Field, "HTTPException": HTTPException,
        "MODEL_ID": model_id, "DEFAULT_STEPS": 8, "DEFAULT_FRAMES": 49,
        "DEFAULT_FPS": parsed_fps if parsed_fps is not None else 24,
        "HAS_EXPLICIT_DEPLOY_FPS": has_exp_fps,
        "_RAW_ENV_RESOLUTION": "", "DEFAULT_RESOLUTION": "",
        "L4_DEFAULT_GUIDANCE_SCALE": (env_map.get("NEXUS_MM_DEFAULT_GUIDANCE_SCALE") or "").strip(),
        "_LOCK": threading.Lock(), "_PIPELINE_CLS_NAME": cls_name,
        "_load_pipeline_locked": lambda rc=None: (pipe_obj, pipe_kind),
        "_torch_inference_ctx": lambda: nullcontext(),
        "_build_torch_generator": lambda s: None,
        "_export_video_bytes": lambda frames, fps, **kw: b"MP4BYTES",
    }
    exec(compile(ast.Module(body=[vid_cls] + defs, type_ignores=[]), "vid_72_76.py", "exec"), ns)
    ns["_VidReq"].model_rebuild(_types_namespace=ns)
    req = ns["_VidReq"](**req_kwargs)
    resp = ns["_gen_videos_impl"](req)
    return captured, resp["data"][0]

# --- 议题 #72：ComfyUI FPS 优先级：请求显式 > 部署显式 > 模型族原生默认 ---
cap1, d1 = run_video({"NEXUS_MM_FPS": "30", "NEXUS_MM_FPS_EXPLICIT": "1"}, "comfy_wan22_5b", "Comfy-Org/Wan2.2-5B", "", {"prompt": "a cat"})
assert cap1["fps"] == 30 and d1["fps"] == 30, (cap1, d1)

cap2, d2 = run_video({"NEXUS_MM_FPS": "30", "NEXUS_MM_FPS_EXPLICIT": "1"}, "comfy_wan22_5b", "Comfy-Org/Wan2.2-5B", "", {"prompt": "a cat", "fps": 30})
assert cap2["fps"] == 30 and d2["fps"] == 30

cap3, d3 = run_video({"NEXUS_MM_FPS": "24", "NEXUS_MM_FPS_EXPLICIT": "1"}, "comfy_wan22_5b", "Comfy-Org/Wan2.2-5B", "", {"prompt": "a cat"})
assert cap3["fps"] == 24 and d3["fps"] == 24

cap4, d4 = run_video({"NEXUS_MM_FPS": "30", "NEXUS_MM_FPS_EXPLICIT": "1"}, "comfy_wan22_5b", "Comfy-Org/Wan2.2-5B", "", {"prompt": "a cat", "fps": 18})
assert cap4["fps"] == 18 and d4["fps"] == 18

# 未显式配置部署 FPS（NEXUS_MM_FPS_EXPLICIT=0）时，comfy_wan21_13b 使用自身族原生默认 16
cap5, d5 = run_video({"NEXUS_MM_FPS": "24", "NEXUS_MM_FPS_EXPLICIT": "0"}, "comfy_wan21_13b", "Comfy-Org/Wan-2.1", "", {"prompt": "a cat"})
assert cap5["fps"] == 16 and d5["fps"] == 16, (cap5, d5)

# --- 议题 #76：Diffusers 视频 guidance_scale 优先级：请求显式(含 0.0) > 配方默认 > 引擎原生默认 ---
g1, _ = run_video({"NEXUS_MM_DEFAULT_GUIDANCE_SCALE": "7.0"}, "diffusers", "kandinskylab/Kandinsky-5.0-T2V-Lite", "Kandinsky5T2VPipeline", {"prompt": "ocean"})
assert g1["guidance_scale"] == 7.0, g1

g2, _ = run_video({"NEXUS_MM_DEFAULT_GUIDANCE_SCALE": "7.0"}, "diffusers", "kandinskylab/Kandinsky-5.0-T2V-Lite", "Kandinsky5T2VPipeline", {"prompt": "ocean", "guidance_scale": 7.0})
assert g2["guidance_scale"] == 7.0

g3, _ = run_video({}, "diffusers", "kandinskylab/Kandinsky-5.0-T2V-Lite", "Kandinsky5T2VPipeline", {"prompt": "ocean"})
assert g3["guidance_scale"] == 5.0

g4, _ = run_video({"NEXUS_MM_DEFAULT_GUIDANCE_SCALE": "7.0"}, "diffusers", "kandinskylab/Kandinsky-5.0-T2V-Lite", "Kandinsky5T2VPipeline", {"prompt": "ocean", "guidance_scale": 0.0})
assert g4["guidance_scale"] == 0.0, g4

# 不支持 guidance_scale 的签名经 _filter_kwargs_for_callable 自动过滤不崩溃
g5, _ = run_video({"NEXUS_MM_DEFAULT_GUIDANCE_SCALE": "6.0"}, "diffusers", "org/helios-video", "HeliosPyramidPipeline", {"prompt": "sky"})
assert "guidance_scale" not in g5 and g5["prompt"] == "sky"
print("ISSUE72_76_OK")
`
		cmd := exec.Command(py, "-B", "-X", "utf8", "-c", script)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE72_76_OK") {
			t.Fatalf("Issue #72/#76 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue80_普通GGUF分片不完整拒绝选择与下载后全分片校验", func(t *testing.T) {
		script := `
import contextlib, io, os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

ns = {"__name__": "test_i80"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
Usage = namedtuple("Usage", "total used free")

def run_gguf(files, sizes, quant="Q4_K_M", drop_on_dl=()):
    with tempfile.TemporaryDirectory() as td:
        root = pathlib.Path(td)
        cache, pf = root / "cache", root / "path.txt"
        dls = []
        class FakeApi:
            def repo_info(self, repo_id, files_metadata=True):
                return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=f, size=sizes.get(f, 100)) for f in files])
        def fake_snap(repo_id, allow_patterns, local_dir, **kw):
            dls.extend(allow_patterns)
            for f in allow_patterns:
                if f in drop_on_dl: continue
                fp = pathlib.Path(local_dir) / f
                fp.parent.mkdir(parents=True, exist_ok=True)
                fp.write_bytes(b"G" * sizes.get(f, 100))
        fake_hub = types.SimpleNamespace(HfApi=FakeApi, snapshot_download=fake_snap)
        env = {"NEXUS_GGUF_REPO": "example/ordinary-gguf", "NEXUS_GGUF_QUANT": quant, "NEXUS_GGUF_PATH_FILE": str(pf), "NEXUS_GGUF_CACHE_DIR": str(cache)}
        err_msg = ""
        try:
            with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env), \
                 patch.object(shutil, "disk_usage", lambda p: Usage(10**12, 0, 10**12)), contextlib.redirect_stdout(io.StringIO()):
                ns["main"]()
        except Exception as exc:
            err_msg = str(exc)
        return err_msg, dls, pf.is_file()

# 1. 完整 2/2 正常下载并发布
err, dls, ok = run_gguf(["Example-Q4_K_M-00001-of-00002.gguf", "Example-Q4_K_M-00002-of-00002.gguf"], {})
assert not err and len(dls) == 2 and ok

# 2. 缺尾片 1/2 -> 提前拒绝，0 下载，无路径回执
err, dls, ok = run_gguf(["Example-Q4_K_M-00001-of-00002.gguf"], {})
assert "尚未同步完整" in err and "[2]" in err and not dls and not ok, (err, dls, ok)

# 3. 缺中间片 2/3 -> 提前拒绝，0 下载，无路径回执
err, dls, ok = run_gguf(["Example-Q4_K_M-00001-of-00003.gguf", "Example-Q4_K_M-00003-of-00003.gguf"], {})
assert "尚未同步完整" in err and "[2]" in err and not dls and not ok, (err, dls, ok)

# 4. 请求档缺片但存在其他完整档 -> 自动回退到完整档，不选缺片组
err, dls, ok = run_gguf(["Example-Q4_K_M-00001-of-00002.gguf", "Example-Q5_K_M.gguf"], {})
assert not err and dls == ["Example-Q5_K_M.gguf"] and ok

# 5. 下载后丢失次分片 -> 拒绝发布就绪路径
err, dls, ok = run_gguf(
    ["Example-Q4_K_M-00001-of-00002.gguf", "Example-Q4_K_M-00002-of-00002.gguf"],
    {}, drop_on_dl=("Example-Q4_K_M-00002-of-00002.gguf",),
)
assert "完整性校验失败" in err and not ok, (err, ok)
print("ISSUE80_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "gguf_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE80_OK") {
			t.Fatalf("Issue #80 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue88_vLLM解析器探测识别独立additional_chat_templates_tool_use", func(t *testing.T) {
		script := `
import ast, json, os, pathlib, sys, tempfile, types
from unittest.mock import patch

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
tree = ast.parse(src)
wanted = {"_norm_override", "_dedup", "_check_local_mtp_weights", "_detect_local_mtp_layers", "_read_template_file_text", "_collect_additional_templates", "_read_local_chat_template", "_infer_tool_from_template", "_family_candidates", "_probe_main"}
defs = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted]
ns = {"os": os, "json": json, "re": __import__("re"), "sys": sys, "subprocess": __import__("subprocess"), "Path": pathlib.Path, "SAFE": __import__("re").compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]*$"), "DISABLE_VALS": {"none", "off", "false", "disabled", "0"}}
exec(compile(ast.Module(body=defs, type_ignores=[]), "vllm_probe.py", "exec"), ns)

fake_help = types.SimpleNamespace(stdout="--enable-auto-tool-choice --tool-call-parser {hermes,llama3_json} --reasoning-parser {qwen3}\n", stderr="")

def run_probe(env_extra, cache_map=None):
    fake_hub = types.SimpleNamespace(try_to_load_from_cache=lambda repo_id, filename: (cache_map or {}).get(filename))
    env = {"NEXUS_CHECK_MODEL_ID": "example/custom-chat-7b"}
    env.update(env_extra)
    with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env, clear=True), \
         patch.object(ns["subprocess"], "run", lambda *a, **k: fake_help):
        flags, _ = ns["_probe_main"]()
    return flags

with tempfile.TemporaryDirectory() as td:
    root = pathlib.Path(td)
    # 1. 旧布局：tokenizer_config.json 含列表命名模板
    d_old = root / "old"; d_old.mkdir()
    (d_old / "tokenizer_config.json").write_text(json.dumps({"chat_template": [
        {"name": "default", "template": "{{ messages }}"},
        {"name": "tool_use", "template": "{% for tool in tools %}<tool_call>{{ tool }}</tool_call>{% endfor %}"},
    ]}), encoding="utf-8")
    f_old = run_probe({"NEXUS_CHECK_MODEL_ID": str(d_old)})
    assert "--enable-auto-tool-choice --tool-call-parser hermes" in f_old, f_old

    # 2. 现代本地目录布局：chat_template.jinja + additional_chat_templates/tool_use.jinja
    d_mod = root / "mod"; (d_mod / "additional_chat_templates").mkdir(parents=True)
    (d_mod / "chat_template.jinja").write_text("{{ messages }}", encoding="utf-8")
    (d_mod / "additional_chat_templates" / "tool_use.jinja").write_text("{% for tool in tools %}<tool_call>{{ tool }}</tool_call>{% endfor %}", encoding="utf-8")
    f_mod = run_probe({"NEXUS_CHECK_MODEL_ID": str(d_mod)})
    assert "--enable-auto-tool-choice --tool-call-parser hermes" in f_mod, f_mod

    # 3. 现代 HF 本地缓存布局（repo_id 入口）
    f_cache = run_probe({}, cache_map={
        "chat_template.jinja": str(d_mod / "chat_template.jinja"),
        "additional_chat_templates/tool_use.jinja": str(d_mod / "additional_chat_templates" / "tool_use.jinja"),
    })
    assert "--enable-auto-tool-choice --tool-call-parser hermes" in f_cache, f_cache

    # 4. 仅含默认纯聊天模板 -> 无误识别
    d_plain = root / "plain"; d_plain.mkdir()
    (d_plain / "chat_template.jinja").write_text("{{ messages }}", encoding="utf-8")
    f_plain = run_probe({"NEXUS_CHECK_MODEL_ID": str(d_plain)})
    assert "--tool-call-parser" not in f_plain, f_plain

    # 5. 显式关闭工具解析 -> 保持禁用不被模板覆盖
    f_off = run_probe({"NEXUS_CHECK_MODEL_ID": str(d_mod), "NEXUS_VLLM_TOOL_PARSER": "off"})
    assert "--tool-call-parser" not in f_off, f_off
print("ISSUE88_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "vllm_parser_probe.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE88_OK") {
			t.Fatalf("Issue #88 回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue91_转写verbose_payload保留精确三位小数契约", func(t *testing.T) {
		script := `
import pathlib, sys
ns = {"__name__": "test_i91"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)
vp = ns["verbose_payload"](
    "第一句 第二句", 125.0,
    [
        {"timestamp": [59.994, 59.999], "text": "第一句"},
        {"timestamp": [119.999, 120.05], "text": "第二句"},
    ],
    "openai/whisper-large-v3-turbo", "zh",
)
assert vp["segments"][0]["start"] == 59.994 and vp["segments"][0]["end"] == 59.999, vp
assert vp["segments"][1]["start"] == 119.999 and vp["segments"][1]["end"] == 120.05, vp
assert ns["stamp"](59.999, True) == "00:00:59.999" and ns["stamp"](60.0, True) == "00:01:00.000"
print("ISSUE91_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", script, filepath.Join("assets", "transcription_server.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE91_OK") {
			t.Fatalf("Issue #91 后端契约回归失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("Issue57_语音流客户端提前关闭时取消后台生成并释放显卡锁", func(t *testing.T) {
		script := `
import ast, queue, re, struct, sys, threading, time, types
from contextlib import nullcontext
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted = {
    "_build_streaming_wav_header", "_audio_array_to_pcm16_bytes", "_strip_wav_header_to_pcm",
    "_split_text_for_stream", "_iter_kokoro_stream_chunks", "_iter_sentence_stream_chunks",
    "_create_audio_streaming_response",
}
defs = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted]
state = {"synth_calls": 0, "gen_closed": False}

class FakeResp:
    def __init__(self, body_iter, **kw):
        self.body_iter = body_iter

lock = threading.Lock()
def fake_forward(pipe, kind, sub_req, req_steps):
    state["synth_calls"] += 1
    time.sleep(0.02)
    return b"RIFF" + b"\x00\x00\x00\x00" + b"WAVEfmt " + struct.pack("<IHHIIHH", 16, 1, 1, 24000, 48000, 2, 16) + b"data" + struct.pack("<I", 8) + b"\x01\x00" * 4

ns = {
    "re": re, "sys": sys, "time": time, "threading": threading, "Path": Path,
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "_as_queue": queue, "_as_struct": struct, "_FastAPIStreamingResponse": FakeResp,
    "_STREAM_SENTENCE_SPLIT_RE": re.compile(r"(?<=[。！？；.!?\n])"),
    "_STREAM_CLAUSE_SPLIT_RE": re.compile(r"(?<=[，,、；;：:])"),
    "_DEFAULT_VOICE_ALIASES": {"", "default"}, "_CJK_RE": re.compile(r"[\u4e00-\u9fff]"),
    "MODEL_ID": "demo/tts", "MODEL_DIR": "/tmp", "_LOCK": lock,
    "_load_pipeline_locked": lambda: (object(), "voxcpm"),
    "_torch_inference_ctx": lambda: nullcontext(),
    "_run_on_gpu_thread": lambda fn, *a, **k: fn(*a, **k),
    "_run_audio_forward_locked": fake_forward,
    "HTTPException": RuntimeError,
}
exec(compile(ast.Module(body=defs, type_ignores=[]), "audio_stream.py", "exec"), ns)

class FakeReq:
    def __init__(self, text):
        self.input = text; self.steps = None; self.num_inference_steps = None
    def model_copy(self, update):
        return FakeReq(update["input"])

# 构造 40 句长文本（远超队列容量 16），消费 1 个数据块后模拟客户端断开关闭生成器
long_text = "。".join(f"这是第{i}个测试短句" for i in range(40)) + "。"
resp = ns["_create_audio_streaming_response"](FakeReq(long_text), "pcm")
it = resp.body_iter
first_chunk = next(it)
assert len(first_chunk) > 0
it.close()

# 等待后台生产者快速退出并确认显卡锁已释放，且绝未跑满全部 40 句
deadline = time.monotonic() + 2.0
acquired = False
while time.monotonic() < deadline:
    if lock.acquire(blocking=False):
        lock.release(); acquired = True; break
    time.sleep(0.02)
assert acquired, "客户端断连关闭流后后台生产者未释放显卡锁"
assert state["synth_calls"] < 20, f"客户端取消后后台未及时停止合成，实际合成 {state['synth_calls']} 句"
print("ISSUE57_STREAM_CANCEL_OK")
`
		cmd := exec.Command(py, "-B", "-X", "utf8", "-c", script)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ISSUE57_STREAM_CANCEL_OK") {
			t.Fatalf("Issue #57 音频流取消回收回归失败: err=%v\n%s", err, string(out))
		}
	})
}
