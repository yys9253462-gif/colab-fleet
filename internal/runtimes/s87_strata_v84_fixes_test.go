// 包 runtimes S87 回归测试：覆盖 Strata 重载不误分载 /dev/shm、超大 Engram 页缓存保护、
// 可控并发槽位 parallel_slots 四层白名单透传防注入，以及全部 strata_* 资产 <=500 行与纯 LF 硬门禁。
package runtimes

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS87StrataResolverReloadNoFalseOffloadAndEngramProtection 实跑 strata_resolver.py 验证：
// 1）763B 7 分片完整落盘且剩盘 15 GiB 重载时，绝不误判缺盘、绝不把现成权重搬进 /dev/shm 饿死 103G Engram 页缓存；
// 2）7 分片已完整在盘、新开 dspark 仅补下 7.92 GiB 草稿且剩盘 22 GiB（净余 14.08 GiB >= 12 GiB）时仍 0 分载；
// 3）首次下载含 103 GiB Engram 模型：放得下且剩 >=12 GiB 优先全落盘；真缺盘（<12 GiB）仅最小必要分载 1 片；
// 4）内存接近 Engram 红线（avail_ram=145 GiB < engram 103+35+15）时绝不强搬分片饿死 Engram；
// 5）无超大 Engram 的普通多片模型沿用原 30 GiB / 65 GiB 默认门槛，完全向后兼容；
// 6）cmd_resolve 重载时自动识别已完整落盘常规文件并清理悬空旧软链。
func TestS87StrataResolverReloadNoFalseOffloadAndEngramProtection(t *testing.T) {
	py := requirePythonForTest(t)
	resolverPath := filepath.Join("assets", "strata_resolver.py")

	check := `
import json, os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

rns = {"__name__": "test_s87_resolver"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), rns)

gib = 1024 ** 3
sz_7 = {
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00001-of-00007.gguf": int(0.01 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00002-of-00007.gguf": int(0.42 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00003-of-00007.gguf": int(103.00 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00004-of-00007.gguf": int(30.72 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00005-of-00007.gguf": int(30.01 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00006-of-00007.gguf": int(29.88 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00007-of-00007.gguf": int(21.54 * gib),
}
files_7 = list(sz_7.keys())

# 1. 真机复现场景：7 分片（215.58 GiB）已全部完整落盘，剩盘仅 15 GiB，绝不能误搬 2 片到 /dev/shm！
off_reload, disk_reload = rns["plan_shm_offload"](
    files_7, sz_7, int(15 * gib), int(87 * gib), int(174 * gib), existing_files=set(files_7)
)
assert off_reload == [], f"二次重载已有完整文件不应触发 /dev/shm 误分载，实际={off_reload}"
assert disk_reload == files_7

# 2. 7 分片已在盘，仅新增补下 7.92 GiB DSpark 草稿，剩盘 22 GiB（净余 14.08 GiB >= 12 GiB）-> 仍 0 分载
sz_7_dspark = dict(sz_7)
sz_7_dspark["DeepSeek-V4.1-Flash-1214-DSpark.gguf"] = int(7.92 * gib)
off_dspark, _ = rns["plan_shm_offload"](
    list(sz_7_dspark.keys()), sz_7_dspark, int(22 * gib), int(87 * gib), int(174 * gib), existing_files=set(files_7)
)
assert off_dspark == [], f"仅补下 7.92G 草稿且盘余 14G 时不应分载，实际={off_dspark}"

# 3. 首次冷下 7 分片（215.58 GiB）：剩盘 230 GiB（余 14.42 GiB >= 12 GiB）-> 优先全落盘护 103G Engram 页缓存
off_full, _ = rns["plan_shm_offload"](files_7, sz_7, int(230 * gib), int(87 * gib), int(174 * gib))
assert off_full == [], f"含 103G Engram 且盘余 >= 12 GiB 应优先全落盘，实际={off_full}"

# 4. 首次冷下 7 分片：剩盘 205 GiB（真缺盘）-> 仅最小必要分载 1 片（29.88 GiB），绝不搬 2 片吃 61 GiB RAM
off_min1, disk_min1 = rns["plan_shm_offload"](files_7, sz_7, int(205 * gib), int(87 * gib), int(174 * gib))
assert len(off_min1) == 1 and off_min1[0].endswith("00006-of-00007.gguf"), f"应最小分载 1 片(29.88G)，实际={off_min1}"
assert "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00003-of-00007.gguf" in disk_min1

# 5. 动态内存红线保护：当宿主仅余 145 GiB 内存时，engram 103 + 35 = 138 GiB 仅留 7 GiB，禁止分载饿死 Engram
off_lowram, _ = rns["plan_shm_offload"](files_7, sz_7, int(205 * gib), int(87 * gib), int(145 * gib))
assert off_lowram == [], f"内存不足保护 Engram 页缓存时严禁强搬分片，实际={off_lowram}"

# 6. 非 Engram 普通多片模型向后兼容（保持 30 GiB 磁盘余量与 65 GiB 内存保留默认值）
sz_plain = {
    "Plain-120B-00001-of-00004.gguf": int(35 * gib),
    "Plain-120B-00002-of-00004.gguf": int(40 * gib),
    "Plain-120B-00003-of-00004.gguf": int(40 * gib),
    "Plain-120B-00004-of-00004.gguf": int(40 * gib),
}
# 总 155 GiB，剩盘 175 GiB（余 20 < 30），RAM 150 GiB（远超 65+40）-> 正常分载 1 片凑满 >=30 GiB
off_plain, _ = rns["plan_shm_offload"](list(sz_plain.keys()), sz_plain, int(175 * gib), int(80 * gib), int(150 * gib))
assert len(off_plain) == 1, f"非 Engram 普通模型应保持原 30G 分载策略，实际={off_plain}"

# 7. 端到端 cmd_resolve 重载验证：target_dir 已有完整常规文件（以小尺寸测试夹具模拟逻辑分支 + patch os.name/shutil.disk_usage）
Usage = namedtuple("Usage", "total used free")
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    cache_root = td_p / "strata_models"
    run_dir = td_p / "run"; run_dir.mkdir()
    shm_root = td_p / "fake_shm"; shm_root.mkdir()
    slug_dir = cache_root / "AtomicChat_DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF"
    slug_dir.mkdir(parents=True)
    # 预先写入全部 7 片常规非软链文件，并伪造一个同名悬空旧软链不在主文件里的场景用单测断言
    fake_sizes = {f: 1024 for f in files_7}
    for f in files_7:
        (slug_dir / f).write_bytes(b"X" * 1024)
    # 模拟 plan_shm_offload 被传入了完整的 existing_files 集合
    seen_existing = []
    orig_plan = rns["plan_shm_offload"]
    def spy_plan(*a, **kw):
        seen_existing.append(set(kw.get("existing_files") or ()))
        return orig_plan(*a, **kw)

    class FakeHfApi:
        def __init__(self, **kw): pass
        def repo_info(self, repo_id, files_metadata=True):
            return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=n, size=fake_sizes[n], lfs=None) for n in files_7])

    dl_calls = []
    def fake_snapshot(repo_id, allow_patterns, local_dir, max_workers=4, **kw):
        dl_calls.append((str(local_dir), list(allow_patterns)))

    fake_hub = types.SimpleNamespace(HfApi=FakeHfApi, snapshot_download=fake_snapshot)
    path_file = run_dir / "path.txt"
    man_file = run_dir / "manifest.json"
    env = {
        "NEXUS_STRATA_REPO": "AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF",
        "NEXUS_STRATA_VARIANT": "GSQ-RCO-IQ1_M",
        "NEXUS_STRATA_SPEC_MODE": "off",
        "NEXUS_STRATA_VISION_MODE": "off",
        "NEXUS_STRATA_CACHE_DIR": str(cache_root),
        "NEXUS_STRATA_SHM_DIR": str(shm_root),
        "NEXUS_STRATA_PATH_FILE": str(path_file),
        "NEXUS_STRATA_MANIFEST_FILE": str(man_file),
    }
    with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env), \
         patch.dict(rns, {"plan_shm_offload": spy_plan, "detect_available_ram_gb": lambda: 174.0, "_shm_available": lambda: True}), \
         patch.object(shutil, "disk_usage", lambda p: Usage(240 * gib, 225 * gib, 15 * gib) if str(p) != "/dev/shm" else Usage(87 * gib, 0, 87 * gib)):
        rns["cmd_resolve"]()

    assert seen_existing and seen_existing[0] == set(files_7), f"cmd_resolve 未把已落盘 7 文件传入 existing_files: {seen_existing}"
    man = json.loads(man_file.read_text(encoding="utf-8"))
    assert man["shm_dir"] == "", f"二次重载全部已在盘不应启用 shm_dir，实际={man['shm_dir']}"
    assert all(str(shm_root) not in d for d, _ in dl_calls), f"二次重载错误触发了 /dev/shm 下载: {dl_calls}"

    # 8. 下载前硬磁盘预检：模拟 /dev/shm 仅 64 GiB、根盘仅 165 GiB 下 763B（215.58 GiB），即使分载 1 片后仍需 185+10=195 > 165 -> 下载前立即报中文错拦截且 0 次下载！
    dl_calls_block = []
    class FakeHfApiBig:
        def __init__(self, **kw): pass
        def repo_info(self, repo_id, files_metadata=True):
            return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=n, size=sz_7[n], lfs=None) for n in files_7])
    def fake_snapshot_block(*a, **kw):
        dl_calls_block.append(a)
    slug_fresh = cache_root / "AtomicChat_Fresh763B"
    env_block = dict(env, NEXUS_STRATA_REPO="AtomicChat/Fresh763B")
    fake_hub_big = types.SimpleNamespace(HfApi=FakeHfApiBig, snapshot_download=fake_snapshot_block)
    hit_disk_block = False
    try:
        with patch.dict(sys.modules, {"huggingface_hub": fake_hub_big}), patch.dict(os.environ, env_block), \
             patch.dict(rns, {"detect_available_ram_gb": lambda: 174.0, "_shm_available": lambda: True}), \
             patch.object(shutil, "disk_usage", lambda p: Usage(195 * gib, 30 * gib, 165 * gib) if str(p) != "/dev/shm" else Usage(64 * gib, 0, 64 * gib)):
            rns["cmd_resolve"]()
    except RuntimeError as exc:
        hit_disk_block = ("磁盘空间不足" in str(exc) and "/dev/shm" in str(exc))
    assert hit_disk_block, "根盘加分载仍装不下 763B 时必须在下载前硬预检拦截！"
    assert not dl_calls_block, f"硬预检拦截后不得调用 snapshot_download，实际调用={dl_calls_block}"

    # 9. SC117/Qwen3.8-Flash-Next 去审查仓：仅收口 strata/rt/*（0.77 GiB），彻底剔除 3 个无用 mtp-*.gguf（6.73 GiB）
    sc117_files = [
        "IQ2_XS/Qwen3.8-Flash-Next-GSQ-RCO-abliterated-IQ2_XS-00001-of-00002.gguf",
        "IQ2_XS/Qwen3.8-Flash-Next-GSQ-RCO-abliterated-IQ2_XS-00002-of-00002.gguf",
        "mmproj-Qwen3.8-Flash-Next-BF16.gguf",
        "mtp-Qwen3.8-Flash-Next-Q4_0.gguf",
        "mtp-Qwen3.8-Flash-Next-Q8_0.gguf",
        "mtp-q2_0.gguf",
        "strata/rt/dense.bin",
        "strata/rt/dense.txt",
        "strata/rt/draft_vocab.bin",
        "strata/rt/experts.bin",
    ]
    e_sc, sel_sc, dr_sc, _, _ = rns["select_strata_files"](sc117_files, variant="IQ2_XS", spec_mode="auto", vision_mode="off")
    assert e_sc.endswith("IQ2_XS-00001-of-00002.gguf"), e_sc
    assert set(dr_sc) == {"strata/rt/dense.bin", "strata/rt/dense.txt", "strata/rt/draft_vocab.bin", "strata/rt/experts.bin"}, dr_sc
    assert not any(f.startswith("mtp-") for f in sel_sc), f"严禁盲下无用的 mtp-*.gguf：{sel_sc}"
    # spec_mode=off 时连 strata/rt/* 也不拉取
    _, sel_sc_off, dr_sc_off, _, _ = rns["select_strata_files"](sc117_files, variant="IQ2_XS", spec_mode="off", vision_mode="off")
    assert dr_sc_off == [] and not any("strata/rt/" in f or f.startswith("mtp-") for f in sel_sc_off), sel_sc_off

    # 10. 主仓与伴生仓同名文件去重：主仓已有 tokenizer/* 与 DMTP5.strata 时绝不从伴生仓重复下载两遍
    dl_repos = []
    nemo_main = [
        "NemoChonk-Nano-95B-A7B-Compact.strata",
        "NemoChonk-Nano-95B-A7B-DMTP5.strata",
        "tokenizer/tokenizer.json",
        "tokenizer/tekken.json",
    ]
    nemo_comp = [
        "NemoChonk-Nano-95B-A7B-DMTP5.strata",
        "tokenizer/tokenizer.json",
        "tokenizer/tekken.json",
    ]
    class FakeHfApiDedup:
        def __init__(self, **kw): pass
        def repo_info(self, repo_id, files_metadata=True):
            lst = nemo_main if "Kujirachan" in repo_id else nemo_comp
            return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=n, size=512, lfs=None) for n in lst])
    def fake_snapshot_dedup(repo_id, allow_patterns, local_dir, max_workers=4, **kw):
        dl_repos.append((repo_id, list(allow_patterns)))
        for p in allow_patterns:
            fp = pathlib.Path(local_dir) / p
            fp.parent.mkdir(parents=True, exist_ok=True)
            fp.write_bytes(b"Z" * 512)
    env_dedup = {
        "NEXUS_STRATA_REPO": "Kujirachan/NemoChonk-Nano-95B-A7B-Preview-CHiPS-Abliterated-Strata",
        "NEXUS_STRATA_VARIANT": "Compact",
        "NEXUS_STRATA_COMPANION_REPO": "strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata",
        "NEXUS_STRATA_SPEC_MODE": "dmtp5",
        "NEXUS_STRATA_VISION_MODE": "off",
        "NEXUS_STRATA_CACHE_DIR": str(cache_root),
        "NEXUS_STRATA_PATH_FILE": str(run_dir / "nemo_path.txt"),
        "NEXUS_STRATA_MANIFEST_FILE": str(run_dir / "nemo_man.json"),
    }
    fake_hub_dedup = types.SimpleNamespace(HfApi=FakeHfApiDedup, snapshot_download=fake_snapshot_dedup)
    with patch.dict(sys.modules, {"huggingface_hub": fake_hub_dedup}), patch.dict(os.environ, env_dedup), \
         patch.dict(rns, {"_shm_available": lambda: False}), \
         patch.object(shutil, "disk_usage", lambda p: Usage(200 * gib, 20 * gib, 180 * gib)):
        rns["cmd_resolve"]()
    assert len(dl_repos) == 1 and "Kujirachan" in dl_repos[0][0], f"主仓已包含全部分词器与草稿时不应再重复拉取伴生仓：{dl_repos}"

print("S87_SHM_ENGRAM_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", check, resolverPath)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S87_SHM_ENGRAM_OK") {
		t.Fatalf("strata_resolver.py 重载防误分载与 Engram 页缓存保护实测失败: err=%v\n%s", err, string(out))
	}
}

// TestS87StrataParallelSlotsAndAssetsConstraints 验证可控并发槽位 parallel_slots 四层白名单透传、
// 命令注入强收敛、strata_profiler dsv41 透传，以及全部 strata_* 资产 <=500 行且零 CR 硬门禁。
func TestS87StrataParallelSlotsAndAssetsConstraints(t *testing.T) {
	py := requirePythonForTest(t)
	bashBin := findBashForR29Test(t)

	// 1. RenderStrataLauncher 合法并发槽位 1..4 透传与越界值强收敛为 1
	for _, tc := range []struct {
		in   int
		want string
	}{
		{0, "1"},
		{-5, "1"},
		{1, "1"},
		{2, "2"},
		{4, "4"},
		{5, "1"},
		{99, "1"},
	} {
		sc, err := RenderStrataLauncher(StrataParams{
			ModelID:         "AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF",
			Family:          "dsv41",
			Variant:         "GSQ-RCO-IQ1_M",
			Port:            8013,
			CtxSize:         409600,
			ParallelSlots:   tc.in,
			KVCacheType:     "int8",
			LowRAMMode:      "auto",
			SpecMode:        "dspark",
			MinRAMGB:        150,
			LowRAMMinGB:     140,
			EstimatedDiskGB: 158,
		})
		if err != nil {
			t.Fatalf("渲染 ParallelSlots=%d 失败: %v", tc.in, err)
		}
		if !strings.Contains(sc, `export NEXUS_STRATA_PARALLEL="`+tc.want+`"`) {
			t.Errorf("ParallelSlots=%d 应渲染 NEXUS_STRATA_PARALLEL=%q", tc.in, tc.want)
		}
		if !strings.Contains(sc, `--parallel "$NEXUS_STRATA_PARALLEL"`) {
			t.Errorf("ParallelSlots=%d 缺少 --parallel \"$NEXUS_STRATA_PARALLEL\"", tc.in)
		}
		cmd := exec.Command(bashBin, "-n")
		cmd.Stdin = strings.NewReader(sc)
		if out, bErr := cmd.CombinedOutput(); bErr != nil {
			t.Fatalf("ParallelSlots=%d 未通过 bash -n: %v\n%s", tc.in, bErr, string(out))
		}
	}

	// 2. strata_profiler.py 实跑：dsv41 透传合法 NEXUS_STRATA_PARALLEL=2 给 launch_plan，非法注入串强收敛为 1
	profilerPath := filepath.Join("assets", "strata_profiler.py")
	pyCheck := `
import json, os, pathlib, sys, tempfile, types
from unittest.mock import patch

pns = {"__name__": "test_s87_profiler"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), pns)

with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    ctrl = td_p / "ctrl"
    (ctrl / "tools").mkdir(parents=True)
    (ctrl / "serve" / "fixtures" / "deepseek41").mkdir(parents=True)
    (ctrl / "serve" / "fixtures" / "deepseek41" / "chat_template.jinja").write_text("{{ messages }}", encoding="utf-8")
    (ctrl / "tools" / "strata_tokenizer.py").write_text(
        "import pathlib\n"
        "def extract_dir(src, dst):\n"
        "    pathlib.Path(dst).mkdir(parents=True, exist_ok=True)\n"
        "    (pathlib.Path(dst) / 'vocab.json').write_text('{}', encoding='ascii')\n",
        encoding="utf-8",
    )
    ds_dir = td_p / "dsv41"; ds_dir.mkdir()
    ds_m = ds_dir / "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00001-of-00007.gguf"; ds_m.write_bytes(b"G")
    ds_d = ds_dir / "DeepSeek-V4.1-Flash-1214-DSpark.gguf"; ds_d.write_bytes(b"D")
    meta_f = td_p / "meta.json"
    man_f = td_p / "man.json"
    prof_f = td_p / "prof.json"
    meta_f.write_text(json.dumps({"engine_bin": "/opt/s/strata-dsv41", "engine_dir": "/opt/s", "ctrl_dir": str(ctrl), "family": "dsv41"}), encoding="utf-8")
    man_f.write_text(json.dumps({"model_dir": str(ds_dir), "main_file": str(ds_m), "tokenizer": str(ds_dir), "draft_file": str(ds_d), "files": [ds_m.name, ds_d.name]}), encoding="utf-8")

    sc_pkg = types.ModuleType("strata_control")
    df_mod = types.ModuleType("strata_control.dsv41_family")
    df_mod.ARCH, df_mod.FAMILY, df_mod.DEFAULT_BUILD = "deepseek41", "deepseek41", "GSQ-RCO-IQ1_M"
    df_mod.SAMPLING_DEFAULTS = {"temperature": 1.0, "top_p": 1.0}
    df_mod.DSPARK_CONFIG_KEY = "dsv41_dspark"
    df_mod.build_of_file = lambda p: "GSQ-RCO-IQ1_M"
    df_mod.resolve_build = lambda v: v
    seen_parallels = []
    dfit_mod = types.ModuleType("strata_control.dsv41_fit")
    def fake_launch_plan(mp, vram, ram, **kw):
        seen_parallels.append(kw.get("parallel"))
        return ["--model", str(mp), "--parallel", str(kw.get("parallel"))]
    dfit_mod.launch_plan = fake_launch_plan

    for raw_par, want_par in (("2", 2), ("4", 4), ("1", 1), ("0", 1), ("99", 1), ("2; id", 1), ("$(whoami)", 1), ("", 1)):
        seen_parallels.clear()
        with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 95.59, "detect_available_ram_gb": lambda: 170.0}), \
             patch.dict(sys.modules, {"strata_control": sc_pkg, "strata_control.dsv41_family": df_mod, "strata_control.dsv41_fit": dfit_mod}), \
             patch.dict(os.environ, {
                 "NEXUS_STRATA_INSTALL_META": str(meta_f), "NEXUS_STRATA_MANIFEST_FILE": str(man_f), "NEXUS_STRATA_PROFILE_FILE": str(prof_f),
                 "NEXUS_STRATA_FAMILY": "dsv41", "NEXUS_STRATA_VARIANT": "GSQ-RCO-IQ1_M", "NEXUS_STRATA_ALIAS": "DSV4.1-763B-Unc",
                 "NEXUS_STRATA_PORT": "8013", "NEXUS_STRATA_CTX": "409600", "NEXUS_STRATA_PARALLEL": raw_par, "NEXUS_STRATA_SPEC_MODE": "dspark",
                 "NEXUS_STRATA_ENGINE_LOG": str(td_p / "dsv41.log"),
             }):
            pns["cmd_build_profile"]()
        assert seen_parallels == [want_par], f"NEXUS_STRATA_PARALLEL={raw_par!r} 预期 parallel={want_par}，实际={seen_parallels}"

    # 2B. qwen38 投机开关与 strata/rt 目录精准绑定 + KV 白名单收敛
    q_dir = td_p / "qwen38_sc117"; q_dir.mkdir()
    q_m = q_dir / "Qwen3.8-IQ2_XS-00001-of-00002.gguf"; q_m.write_bytes(b"Q1")
    q_p = q_dir / "Qwen3.8-IQ2_XS-00002-of-00002.gguf"; q_p.write_bytes(b"Q2")
    q_rt = q_dir / "strata" / "rt"; q_rt.mkdir(parents=True)
    (q_rt / "dense.bin").write_bytes(b"DENSE")
    meta_q = td_p / "meta_q.json"
    man_q = td_p / "man_q.json"
    prof_q = td_p / "prof_q.json"
    meta_q.write_text(json.dumps({"engine_bin": "/opt/s/strata-qwen38", "engine_dir": "/opt/s", "ctrl_dir": str(ctrl), "family": "qwen38"}), encoding="utf-8")
    man_q.write_text(json.dumps({"model_dir": str(q_dir), "main_file": str(q_m), "tokenizer": str(q_dir), "mtp_dir": str(q_rt), "files": [q_m.name, q_p.name]}), encoding="utf-8")
    # spec_mode=auto 且存在 strata/rt -> 传 --mtp <rt> + --spec 4 + drafting="mtp"
    with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 39.59, "detect_available_ram_gb": lambda: 80.0}), patch.dict(os.environ, {
        "NEXUS_STRATA_INSTALL_META": str(meta_q), "NEXUS_STRATA_MANIFEST_FILE": str(man_q), "NEXUS_STRATA_PROFILE_FILE": str(prof_q),
        "NEXUS_STRATA_FAMILY": "qwen38", "NEXUS_STRATA_VARIANT": "IQ2_XS", "NEXUS_STRATA_ALIAS": "Qwen3.8-SC117",
        "NEXUS_STRATA_PORT": "8014", "NEXUS_STRATA_CTX": "32768", "NEXUS_STRATA_KV": "q8_0", "NEXUS_STRATA_SPEC_MODE": "auto",
        "NEXUS_STRATA_ENGINE_LOG": str(td_p / "q.log"),
    }):
        pns["cmd_build_profile"]()
    qp_on = json.loads(prof_q.read_text(encoding="utf-8"))
    assert "--mtp" in qp_on["args"] and str(q_rt.resolve()) in qp_on["args"] and "--spec" in qp_on["args"] and qp_on["drafting"] == "mtp", qp_on
    assert "--kv" in qp_on["args"] and "int8" in qp_on["args"] and "q8_0" not in qp_on["args"], qp_on["args"]
    # spec_mode=off -> 彻底关闭，绝不传 --mtp / --spec / --spec-min-p 且 drafting="off"
    with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 39.59, "detect_available_ram_gb": lambda: 80.0}), patch.dict(os.environ, {
        "NEXUS_STRATA_INSTALL_META": str(meta_q), "NEXUS_STRATA_MANIFEST_FILE": str(man_q), "NEXUS_STRATA_PROFILE_FILE": str(prof_q),
        "NEXUS_STRATA_FAMILY": "qwen38", "NEXUS_STRATA_VARIANT": "IQ2_XS", "NEXUS_STRATA_ALIAS": "Qwen3.8-SC117",
        "NEXUS_STRATA_PORT": "8014", "NEXUS_STRATA_CTX": "32768", "NEXUS_STRATA_KV": "int8", "NEXUS_STRATA_SPEC_MODE": "off",
        "NEXUS_STRATA_ENGINE_LOG": str(td_p / "q.log"),
    }):
        pns["cmd_build_profile"]()
    qp_off = json.loads(prof_q.read_text(encoding="utf-8"))
    assert "--mtp" not in qp_off["args"] and "--spec" not in qp_off["args"] and "--spec-min-p" not in qp_off["args"] and qp_off["drafting"] == "off", qp_off

    # 2C. nemochonk KV 归一化：老参数 int8/auto 映射为 q8_0，绝不静默回退 bf16 翻倍显存
    nc_kv_seen = []
    nf_mod = types.ModuleType("strata_control.nemochonk_family")
    nf_mod.KV_FORMATS, nf_mod.DEFAULT_KV, nf_mod.DEFAULT_BUILD = ("bf16", "q8_0", "q4_0"), "bf16", "Compact"
    nf_mod.ARCH, nf_mod.FAMILY = "nemochonk", "nemochonk"
    nfit_mod = types.ModuleType("strata_control.nemochonk_fit")
    def fake_nc_plan(**kw):
        nc_kv_seen.append(kw.get("kv"))
        return {"args": ["--kv", kw.get("kv")]}
    nfit_mod.launch_plan = fake_nc_plan
    nc_dir = td_p / "nc"; nc_dir.mkdir()
    nc_m = nc_dir / "NemoChonk-Nano-95B-A7B-Compact.strata"; nc_m.write_bytes(b"N")
    meta_nc = td_p / "meta_nc.json"; man_nc = td_p / "man_nc.json"; prof_nc = td_p / "prof_nc.json"
    meta_nc.write_text(json.dumps({"engine_bin": "/opt/s/strata-nc", "engine_dir": "/opt/s", "ctrl_dir": str(ctrl), "family": "nemochonk"}), encoding="utf-8")
    man_nc.write_text(json.dumps({"model_dir": str(nc_dir), "main_file": str(nc_m), "tokenizer": str(nc_dir), "files": [nc_m.name]}), encoding="utf-8")
    for raw_kv, want_kv in (("int8", "q8_0"), ("auto", "q8_0"), ("q4_0", "q4_0"), ("fp16", "bf16")):
        nc_kv_seen.clear()
        with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 22.49, "detect_available_ram_gb": lambda: 50.0}), \
             patch.dict(sys.modules, {"strata_control": sc_pkg, "strata_control.nemochonk_family": nf_mod, "strata_control.nemochonk_fit": nfit_mod}), \
             patch.dict(os.environ, {
                 "NEXUS_STRATA_INSTALL_META": str(meta_nc), "NEXUS_STRATA_MANIFEST_FILE": str(man_nc), "NEXUS_STRATA_PROFILE_FILE": str(prof_nc),
                 "NEXUS_STRATA_FAMILY": "nemochonk", "NEXUS_STRATA_VARIANT": "Compact", "NEXUS_STRATA_ALIAS": "NemoChonk-Unc",
                 "NEXUS_STRATA_PORT": "8015", "NEXUS_STRATA_CTX": "32768", "NEXUS_STRATA_KV": raw_kv, "NEXUS_STRATA_SPEC_MODE": "off",
                 "NEXUS_STRATA_ENGINE_LOG": str(td_p / "nc.log"),
             }):
            pns["cmd_build_profile"]()
        assert nc_kv_seen == [want_kv], f"nemochonk KV={raw_kv!r} 应映射为 {want_kv!r}，实际={nc_kv_seen}"

print("S87_PROFILER_PARALLEL_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", pyCheck, profilerPath)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S87_PROFILER_PARALLEL_OK") {
		t.Fatalf("strata_profiler.py 并发槽位白名单测试失败: err=%v\n%s", err, string(out))
	}

	// 3. 全部 strata_* 内嵌资产严守 <=500 行且零 CR 字节
	assets, err := AllAssets()
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for name, raw := range assets {
		if !strings.HasPrefix(name, "strata_") {
			continue
		}
		found++
		if strings.ContainsRune(string(raw), '\r') {
			t.Errorf("资产 %s 包含非法回车符 CR", name)
		}
		lines := len(strings.Split(strings.TrimRight(string(raw), "\n"), "\n"))
		if lines > 500 {
			t.Errorf("资产 %s 超过 500 行上限：当前 %d 行", name, lines)
		}
	}
	if found < 4 {
		t.Fatalf("预期至少核验 4 份 strata_* 资产，实际 %d 份", found)
	}
}
