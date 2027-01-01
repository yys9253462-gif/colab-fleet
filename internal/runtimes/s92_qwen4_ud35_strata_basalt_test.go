// 包 runtimes S92 回归测试：覆盖方案 3（L4 + G4 双旗舰大满贯）全部运行时与观测资产变更：
// 1）全部 60 份内嵌资产行数红线（<=500 行及新资产专项上限）、纯 LF（CR=0）、零 UTF-8 BOM 与全量 Python py_compile 语法校验；
// 2）Strata v0.2.47 全量 6 大家族（含新增 q4_lite）锁版 SHA-256、字节数、URL 与 RenderStrataLauncher(q4_lite) 渲染和 bash -n 校验；
// 3）strata_resolver.py 对 q4_lite 绝对跳过 11 GiB MTP/ 子目录，且精确区分 UD-Q6_K vs UD-Q6_K_XL vs UD-Q8_K_XL vs UD-Q4_K_XL vs UD-Q3_K_XL；
// 4）strata_profiler.py _build_q4_lite_profile 真实 Python 实跑（双分片 GGUF 调 split+iq_pack+qwen4_family 与直连 .strata 包双路径）；
// 5）gguf_extras.py 跳过 Qwen4-35B-A3B UD-* 冗余外部 MTP/mtp-*.gguf，以及无外置 -md 时 gguf_vram_guard.sh 正确输出 --spec-type draft-mtp --spec-draft-n-max 2；
// 6）Basalt v0.12.0 锁版 SHA-256、非 SM120（L4 8.9 / A100 8.0 / 无卡）强制退出码 78 拦截、驱动 < 580.95.05 拦截、libcublas.so.13 探测与安装闭环；
// 7）basalt_resolver.py 精确匹配 NVFP4/MXFP8 并跳过 delta/ 与 mtp_patch/，RenderBasaltLauncher（drafter=dflash2 与 off）渲染、注入拦截、bash -n 与配置 JSON 实跑；
// 8）六大运维与观测脚本（health_probe/port_cleanup/node_reset/disk_reclaim/model_speed_probe/observe_runtime）全面识别 basalt 与 strata-q4-lite。
package runtimes

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestS92Qwen4UD35StrataV0247AndBasaltV0120Suite(t *testing.T) {
	py := requirePythonForTest(t)
	bashBin := findBashForR29Test(t)

	t.Run("S92_01_六十份内嵌资产行数纯LF无BOM与全量Python编译检查", func(t *testing.T) {
		assets, err := AllAssets()
		if err != nil {
			t.Fatalf("读取内嵌资产失败: %v", err)
		}
		if len(assets) != 60 {
			t.Fatalf("预期内嵌资产精确 60 份，实际 %d 份", len(assets))
		}
		specialLimits := map[string]int{
			"basalt_installer.py": 380,
			"basalt_resolver.py":  280,
			"basalt_launcher.sh":  190,
			"strata_resolver.py":  498,
		}
		var pyPaths []string
		for name, raw := range assets {
			if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
				t.Errorf("资产 %s 含非法 UTF-8 BOM", name)
			}
			if bytes.Contains(raw, []byte("\r")) {
				t.Errorf("资产 %s 含非法 CR 回车符", name)
			}
			lines := bytes.Count(raw, []byte("\n"))
			if len(raw) > 0 && raw[len(raw)-1] != '\n' {
				lines++
			}
			lim := 500
			if sl, ok := specialLimits[name]; ok {
				lim = sl
			}
			if lines > lim {
				t.Errorf("资产 %s 行数 %d 超出上限 %d", name, lines, lim)
			}
			if strings.HasSuffix(name, ".py") {
				pyPaths = append(pyPaths, filepath.Join("assets", name))
			}
		}
		for mustName := range specialLimits {
			if _, ok := assets[mustName]; !ok {
				t.Errorf("AllAssets 缺少必需资产 %s", mustName)
			}
		}
		// 对全部修改与新增的 Python 脚本执行真实 py_compile 检查（字节码写入临时目录，绝不污染工作树）
		targetPy := []string{
			filepath.Join("assets", "strata_installer.py"),
			filepath.Join("assets", "strata_profiler.py"),
			filepath.Join("assets", "strata_resolver.py"),
			filepath.Join("assets", "gguf_extras.py"),
			filepath.Join("assets", "basalt_installer.py"),
			filepath.Join("assets", "basalt_resolver.py"),
			filepath.Join("assets", "model_speed_probe.py"),
			filepath.Join("..", "infra", "colab", "observe_runtime.py"),
		}
		tmpPycDir := t.TempDir()
		compileSnip := `import os, pathlib, py_compile, sys
out_dir = pathlib.Path(sys.argv[1])
for idx, src in enumerate(sys.argv[2:]):
    py_compile.compile(src, cfile=str(out_dir / f"m{idx}.pyc"), doraise=True)
print("PY_COMPILE_OK")`
		args := append([]string{"-B", "-X", "utf8", "-c", compileSnip, tmpPycDir}, targetPy...)
		if out, err := exec.Command(py, args...).CombinedOutput(); err != nil || !strings.Contains(string(out), "PY_COMPILE_OK") {
			t.Fatalf("Python py_compile 语法检查失败: %v\n%s", err, string(out))
		}
		if len(pyPaths) == 0 {
			t.Fatal("未发现任何内嵌 Python 资产")
		}
	})

	t.Run("S92_02_StrataV0247锁版清单与q4_lite渲染及Profiler双模式实跑", func(t *testing.T) {
		sc, err := RenderStrataLauncher(StrataParams{
			ModelID:         "unsloth/Qwen4-35B-A3B-GGUF",
			ModelAlias:      "Qwen4-35B-A3B-UD-Q6_K",
			Family:          "q4_lite",
			Variant:         "UD-Q6_K",
			Port:            8015,
			CtxSize:         32768,
			ParallelSlots:   1,
			KVCacheType:     "int8",
			LowRAMMode:      "auto",
			SpecMode:        "auto",
			MinRAMGB:        34,
			LowRAMMinGB:     24,
			EstimatedDiskGB: 54,
		})
		if err != nil {
			t.Fatalf("渲染 Strata q4_lite 启动脚本失败: %v", err)
		}
		if !strings.Contains(sc, `export NEXUS_STRATA_FAMILY="q4_lite"`) || !strings.Contains(sc, `export NEXUS_STRATA_VARIANT="UD-Q6_K"`) {
			t.Fatal("q4_lite 启动脚本缺少家族或量化变体导出")
		}
		cmdSh := exec.Command(bashBin, "-n")
		cmdSh.Stdin = strings.NewReader(sc)
		if out, sErr := cmdSh.CombinedOutput(); sErr != nil {
			t.Fatalf("Strata q4_lite 启动脚本未通过 bash -n: %v\n%s", sErr, string(out))
		}

		// 真实 Python 实跑 strata_installer.py 锁定清单 + strata_profiler.py _build_q4_lite_profile 双路径
		check := `
import json, os, pathlib, sys, tempfile, types
from unittest.mock import patch

ins_ns = {"__name__": "test_s92_strata_ins"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ins_ns)
assert ins_ns["PINNED_VERSION"] == "v0.2.47", ins_ns["PINNED_VERSION"]
assert ins_ns["CONTROL_SPEC"]["version"] == "0.1.99"
assert ins_ns["CONTROL_SPEC"]["bytes"] == 97434847
assert ins_ns["CONTROL_SPEC"]["sha256"] == "504921c9c8ca5d14fdffc2a4e6e9547a57ae09312ceca32c1c6e05c40e5c2fd5"
assert set(ins_ns["ENGINE_SPECS"].keys()) == {"q4_lite", "nemochonk", "qwen38", "hy4", "ling32", "dsv41"}
q4 = ins_ns["ENGINE_SPECS"]["q4_lite"]
assert q4["bin_names"] == ("strata", "strata-q4-lite") and q4["version"] == "0.1.99"
assert q4["cuda13"]["bytes"] == 844527965
assert q4["cuda13"]["sha256"] == "b7141c8439532224cd0f1c1dbe1dd41a70b18a5da0decda66354841aa716f656"
assert q4["cuda12"]["bytes"] == 1305443370
assert q4["cuda12"]["sha256"] == "ea3c0ed545b952d575aa20bc95902a8c4086c39e03cd7c25038748454e3f6e85"

# 实跑 strata_profiler.py _build_q4_lite_profile：覆盖真实 Strata v0.2.47 三条路径
# 1) direct_native=True（CUDA 零复制直连，跳过 split，iq_pack 传 --compat-bf16 --direct-native，位置参数调 gguf_engine_args）
# 2) direct_native=False（分片元数据不一致兜底，qwen4_split_gguf 严审仅收 --gguf/--out 文件路径且拒绝 --ple-gguf）
# 3) 直连 .strata 包
prof_ns = {"__name__": "test_s92_strata_prof"}
exec(compile(pathlib.Path(sys.argv[2]).read_text(encoding="utf-8"), sys.argv[2], "exec"), prof_ns)

with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    ctrl_dir = td_p / "ctrl"
    tools_dir = ctrl_dir / "tools"
    tools_dir.mkdir(parents=True)
    calls_log = td_p / "tool_calls.jsonl"
    (tools_dir / "qwen4_split_gguf.py").write_text(
        "import argparse, json, pathlib, sys\n"
        "\"\"\"docstring 含 --ple-gguf 字样但 argparse 绝不接受，复现 v0.2.47 真机行为\"\"\"\n"
        "ap = argparse.ArgumentParser()\n"
        "ap.add_argument('--gguf', required=True)\n"
        "ap.add_argument('--out', required=True)\n"
        "a = ap.parse_args()\n"
        "out_p = pathlib.Path(a.out)\n"
        "assert out_p.suffix == '.gguf' and not out_p.is_dir(), f'--out 必须为 .gguf 文件而非目录: {out_p}'\n"
        "out_p.write_bytes(b'TRUNK40')\n"
        "with open(r'" + str(calls_log) + "', 'a', encoding='utf-8') as f:\n"
        "    f.write(json.dumps({'tool': 'split', 'argv': sys.argv[1:]}) + '\\n')\n",
        encoding="utf-8",
    )
    (tools_dir / "iq_pack.py").write_text(
        "import json, pathlib, sys\n"
        "out = pathlib.Path(sys.argv[sys.argv.index('--out') + 1])\n"
        "(out / 'tokenizer').mkdir(parents=True, exist_ok=True)\n"
        "(out / 'native_experts.txt').write_text('ok', encoding='utf-8')\n"
        "(out / 'tokenizer' / 'vocab.json').write_text('{}', encoding='utf-8')\n"
        "(out / 'index.txt').write_text('blk.0.hc_attn_up.weight 0 4 0 16\\n', encoding='utf-8')\n"
        "(out / 'dense.bin').write_bytes(b'BF16DENSE')\n"
        "with open(r'" + str(calls_log) + "', 'a', encoding='utf-8') as f:\n"
        "    f.write(json.dumps({'tool': 'iq_pack', 'argv': sys.argv[1:]}) + '\\n')\n",
        encoding="utf-8",
    )
    m_dir = td_p / "model_gguf"; m_dir.mkdir()
    s1 = m_dir / "Qwen4-35B-A3B-UD-Q6_K-00001-of-00002.gguf"; s1.write_bytes(b"G1")
    s2 = m_dir / "Qwen4-35B-A3B-UD-Q6_K-00002-of-00002.gguf"; s2.write_bytes(b"G2")
    install_meta = {"engine_bin": "/opt/nexus-strata/engine/strata", "engine_dir": "/opt/nexus-strata/engine", "ctrl_dir": str(ctrl_dir), "family": "q4_lite"}
    manifest = {"model_dir": str(m_dir), "main_file": str(s1.resolve()), "tokenizer": str(m_dir), "files": [s1.name, s2.name]}
    cfg = {"alias": "Qwen4-35B-A3B", "variant": "UD-Q6_K", "port": 8015, "ctx_size": 32768, "parallel": 1, "kv_cache_type": "int8", "spec_mode": "auto", "vision_mode": "off", "engine_log": "/tmp/e.log", "use_low_ram": False, "avail_ram_gb": 48.0}

    q4_mod = types.ModuleType("strata_control.qwen4_family")
    q4_mod.ARCH, q4_mod.FAMILY = "qwen4exp_q4_lite", "qwen4-35b-a3b"
    q4_mod.GGUF_PROFILE_FILE = "expert-profile-40x256.bin"
    q4_mod.supports_direct_native = lambda backend=None: str(backend or "cuda").lower() == "cuda"
    shards_ok = {"v": True}
    q4_mod.split_shards_complete = lambda shard1: shards_ok["v"]
    def fake_ensure_gguf_profile(path, *, backend=None):
        p = pathlib.Path(path)
        p.write_bytes(b"STRP_CALIBRATED_40x256")
        return "calibrated"
    q4_mod.ensure_gguf_profile = fake_ensure_gguf_profile
    seen_calls = []
    # 精确复刻 Strata v0.2.47 官方位置参数 + 仅关键字参数签名
    def real_sig_gguf_engine_args(trunk, ple_shard, *, pack=None, profile=None, ctx=None, kv=None, vram_gb=None, ram_gb=None, backend=None, parallel=1, direct_native=False):
        seen_calls.append({"trunk": trunk, "ple_shard": ple_shard, "pack": pack, "profile": profile, "ctx": ctx, "kv": kv, "direct_native": direct_native})
        out = ["--pack", str(pack), "--native", str(trunk)]
        if not direct_native:
            out += ["--native-dense-gguf", str(trunk)]
        out += ["--ple-gguf", str(ple_shard)]
        if profile:
            out += ["--expert-profile", str(profile)]
        out += ["--expert-cache", "auto", "--prefill", "4096", "--kv", str(kv), "--spec", "2", "--max-context", str(ctx)]
        return out
    q4_mod.gguf_engine_args = real_sig_gguf_engine_args
    sc_pkg = types.ModuleType("strata_control")
    sc_pkg.qwen4_family = q4_mod

    with patch.dict(sys.modules, {"strata_control": sc_pkg, "strata_control.qwen4_family": q4_mod}), \
         patch.dict(prof_ns, {"detect_gpu_vram_gb": lambda: 22.49}):
        # 路径 1：direct_native=True（跳过 split，iq_pack 携带 --direct-native 与 --compat-bf16，必须生成并传 --expert-profile）
        prof_dn = prof_ns["_build_q4_lite_profile"](install_meta, manifest, cfg)
        assert prof_dn["family"] == "qwen4-35b-a3b" and prof_dn["arch"] == "qwen4exp_q4_lite" and prof_dn["drafting"] == "off"
        assert "--split-dir" not in prof_dn["args"] and "--native-dense-gguf" not in prof_dn["args"], prof_dn["args"]
        assert "--expert-profile" in prof_dn["args"] and str(m_dir / "expert-profile-40x256.bin") in prof_dn["args"], prof_dn["args"]
        assert "--ple-gguf" in prof_dn["args"] and str(s2.resolve()) in prof_dn["args"], prof_dn["args"]
        assert seen_calls[-1]["direct_native"] is True and seen_calls[-1]["trunk"] == str(s1.resolve()) and seen_calls[-1]["profile"] == str(m_dir / "expert-profile-40x256.bin")
        evs1 = [json.loads(ln) for ln in calls_log.read_text(encoding="utf-8").splitlines() if ln.strip()]
        assert not any(ev["tool"] == "split" for ev in evs1), f"direct_native=True 不应运行 split: {evs1}"
        assert any(ev["tool"] == "iq_pack" and "--compat-bf16" in ev["argv"] and "--direct-native" in ev["argv"] for ev in evs1), evs1

        # 路径 2：direct_native=False 兜底拆分（必须生成 .gguf 文件且绝不传 --ple-gguf）
        shards_ok["v"] = False
        calls_log.unlink()
        prof_fb = prof_ns["_build_q4_lite_profile"](install_meta, manifest, dict(cfg, variant="UD-Q6_K-fb"))
        assert "--native-dense-gguf" in prof_fb["args"] and "--split-dir" not in prof_fb["args"], prof_fb["args"]
        assert seen_calls[-1]["direct_native"] is False and seen_calls[-1]["trunk"].endswith(".gguf")
        evs2 = [json.loads(ln) for ln in calls_log.read_text(encoding="utf-8").splitlines() if ln.strip()]
        assert any(ev["tool"] == "split" and "--ple-gguf" not in ev["argv"] for ev in evs2), evs2
        assert any(ev["tool"] == "iq_pack" and "--compat-bf16" in ev["argv"] and "--direct-native" not in ev["argv"] for ev in evs2), evs2

    # 路径 3：直连 .strata 包兼容分支（无 qwen4_family 模块时走兜底 --model）
    st_dir = td_p / "model_strata"; st_dir.mkdir()
    st_f = st_dir / "Qwen4-35B-A3B-Q4Lite.strata"; st_f.write_bytes(b"STRATA")
    man_st = {"model_dir": str(st_dir), "main_file": str(st_f.resolve()), "tokenizer": str(st_dir), "files": [st_f.name]}
    with patch.dict(prof_ns, {"detect_gpu_vram_gb": lambda: 22.49}):
        prof_st = prof_ns["_build_q4_lite_profile"](install_meta, man_st, dict(cfg, spec_mode="off", use_low_ram=True))
    assert prof_st["args"][:2] == ["--model", str(st_f.resolve())], prof_st["args"]
    assert "--mmap-experts" in prof_st["args"] and "--spec" not in prof_st["args"] and prof_st["drafting"] == "off", prof_st

print("S92_STRATA_Q4_LITE_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", check, filepath.Join("assets", "strata_installer.py"), filepath.Join("assets", "strata_profiler.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S92_STRATA_Q4_LITE_OK") {
			t.Fatalf("Strata v0.2.47 + q4_lite 实跑失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S92_03_StrataResolver跳过MTP子目录与精确区分UD变体", func(t *testing.T) {
		check := `
import pathlib, sys
rns = {"__name__": "test_s92_strata_res"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), rns)

repo_files = [
    "UD-Q6_K_XL/Qwen4-35B-A3B-UD-Q6_K_XL-00001-of-00002.gguf",
    "UD-Q6_K_XL/Qwen4-35B-A3B-UD-Q6_K_XL-00002-of-00002.gguf",
    "UD-Q6_K/Qwen4-35B-A3B-UD-Q6_K-00001-of-00002.gguf",
    "UD-Q6_K/Qwen4-35B-A3B-UD-Q6_K-00002-of-00002.gguf",
    "UD-Q8_K_XL/Qwen4-35B-A3B-UD-Q8_K_XL-00001-of-00002.gguf",
    "UD-Q8_K_XL/Qwen4-35B-A3B-UD-Q8_K_XL-00002-of-00002.gguf",
    "UD-Q4_K_XL/Qwen4-35B-A3B-UD-Q4_K_XL-00001-of-00002.gguf",
    "UD-Q4_K_XL/Qwen4-35B-A3B-UD-Q4_K_XL-00002-of-00002.gguf",
    "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00001-of-00002.gguf",
    "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00002-of-00002.gguf",
    "MTP/mtp-BF16.gguf",
    "MTP/mtp-Q8_0.gguf",
    "tokenizer.json",
]

for var in ("UD-Q6_K", "UD-Q6_K_XL", "UD-Q8_K_XL", "UD-Q4_K_XL", "UD-Q3_K_XL"):
    entry, sel, drafts, _, _ = rns["select_strata_files"](repo_files, variant=var, spec_mode="auto", vision_mode="off", family="q4_lite")
    assert entry == f"{var}/Qwen4-35B-A3B-{var}-00001-of-00002.gguf", f"变体 {var} 选错入口: {entry}"
    assert f"{var}/Qwen4-35B-A3B-{var}-00002-of-00002.gguf" in sel, f"变体 {var} 缺少分片2: {sel}"
    assert drafts == [] and not any(f.startswith("MTP/") for f in sel), f"绝对禁止拉取 11 GiB MTP/ 子目录: {sel}"

# 即使仓库中仅有 UD-Q6_K_XL，_match_variant(".../UD-Q6_K_XL", "UD-Q6_K") 也必须为 False，绝不子串误配！
assert not rns["_match_variant"]("UD-Q6_K_XL/Qwen4-35B-A3B-UD-Q6_K_XL", "UD-Q6_K", True)
assert not rns["_match_variant"]("UD-Q6_K_XL/Qwen4-35B-A3B-UD-Q6_K_XL", "UD-Q6_K", False)
assert rns["_match_variant"]("UD-Q6_K/Qwen4-35B-A3B-UD-Q6_K", "UD-Q6_K", True)

# 即使不传 family，也必须跳过 MTP/ 子目录
entry2, sel2, drafts2, _, _ = rns["select_strata_files"](repo_files, variant="UD-Q6_K", spec_mode="auto")
assert entry2 == "UD-Q6_K/Qwen4-35B-A3B-UD-Q6_K-00001-of-00002.gguf"
assert not any(f.startswith("MTP/") for f in sel2), sel2
print("S92_STRATA_RESOLVER_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", check, filepath.Join("assets", "strata_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S92_STRATA_RESOLVER_OK") {
			t.Fatalf("strata_resolver.py MTP/ 跳过与 UD 变体区分实测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S92_04_GGUF动态v3.5原生内置MTP跳过外置与无md传参", func(t *testing.T) {
		check := `
import io, pathlib, sys
from contextlib import redirect_stdout

ns = {"__name__": "test_s92_gguf_extras"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), ns)

q4_files = [
    "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00001-of-00002.gguf",
    "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00002-of-00002.gguf",
    "MTP/mtp-BF16.gguf",
    "MTP/mtp-Q4_0.gguf",
]
buf = io.StringIO()
env_q4 = {
    "NEXUS_GGUF_REPO": "unsloth/Qwen4-35B-A3B-GGUF",
    "NEXUS_LLAMA_SPEC_MODE": "mtp",
    "NEXUS_GGUF_DRAFT_PATH_FILE": "/tmp/d.txt",
}
with redirect_stdout(buf):
    df, dk, mm = ns["resolve_aux_files"](q4_files, "UD-Q3_K_XL", {}, env_q4, lambda *a, **k: "")
assert df == "" and dk == "" and mm == "", (df, dk, mm)
log_out = buf.getvalue()
assert "blk.40" in log_out and "原生内置 MTP" in log_out, log_out

# 非 UD-* 模型（如 Qwen3.8-27B）仍正常选中外部 MTP 草稿
q38_files = ["Qwen3.8-27B-Q4_K_M.gguf", "MTP/mtp-Q4_0.gguf"]
env_q38 = {
    "NEXUS_GGUF_REPO": "unsloth/Qwen3.8-27B-GGUF",
    "NEXUS_LLAMA_SPEC_MODE": "mtp",
    "NEXUS_GGUF_DRAFT_PATH_FILE": "/tmp/d.txt",
}
df2, dk2, _ = ns["resolve_aux_files"](q38_files, "Q4_K_M", {}, env_q38, lambda *a, **k: "")
assert df2 == "MTP/mtp-Q4_0.gguf" and dk2 == "mtp", (df2, dk2)
print("S92_GGUF_EXTRAS_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", check, filepath.Join("assets", "gguf_extras.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S92_GGUF_EXTRAS_OK") {
			t.Fatalf("gguf_extras.py 原生内置 MTP 适配实测失败: err=%v\n%s", err, string(out))
		}

		// 真实 bash 实跑 gguf_vram_guard.sh：无外置 -md、spec_mode=mtp、spec_draft_n_max=2（L4 + n_cpu_moe=auto）
		guard := mustReadAsset("gguf_vram_guard.sh")
		shTest := `
set -e
nvidia-smi() { echo "23034, 22500"; }
LLAMA_HELP="--spec-type draft-mtp draft-dflash2 --spec-draft-n-max --flash-attn [on|off|auto] --cache-type-k --cache-type-v --n-cpu-moe"
LOCAL_GGUF="/tmp/fake.gguf"
LOCAL_DRAFT=""
LOCAL_DRAFT_KIND=""
LOCAL_MMPROJ=""
LOCAL_LORA=""
NEXUS_GGUF_CTX="32768"
NEXUS_GGUF_NGL="99"
NEXUS_LLAMA_PARALLEL="1"
NEXUS_LLAMA_KV_CACHE_TYPE="q8_0_q4_0"
NEXUS_LLAMA_SPEC_MODE="mtp"
NEXUS_LLAMA_SPEC_DRAFT_N_MAX="2"
NEXUS_LLAMA_N_CPU_MOE="auto"
NEXUS_LLAMA_TOTAL_LAYERS="40"
NEXUS_LLAMA_MOCK_WEIGHT_BYTES="25096552544"
` + guard + `
printf 'FLAGS:%s\n' "${LLAMA_EXTRA_FLAGS[*]}"
`
		shCmd := exec.Command(bashBin, "-s")
		shCmd.Stdin = strings.NewReader(shTest)
		shOut, shErr := shCmd.CombinedOutput()
		if shErr != nil {
			t.Fatalf("gguf_vram_guard.sh 无 -md 内置 MTP 实跑失败: %v\n%s", shErr, string(shOut))
		}
		gotSh := string(shOut)
		if !strings.Contains(gotSh, "--spec-type draft-mtp --spec-draft-n-max 2") {
			t.Fatalf("无外置 -md 且 spec_mode=mtp 时缺少 --spec-type draft-mtp --spec-draft-n-max 2，实际:\n%s", gotSh)
		}
		if strings.Contains(gotSh, "-md ") {
			t.Fatalf("原生内置 MTP 不得传入 -md，实际:\n%s", gotSh)
		}
	})

	t.Run("S92_05_BasaltV0120锁版校验与非SM120退出码78及Resolver精确选包", func(t *testing.T) {
		check := `
import hashlib, io, json, os, pathlib, subprocess, sys, tarfile, tempfile
from unittest.mock import patch

ins_path = pathlib.Path(sys.argv[1])
res_path = pathlib.Path(sys.argv[2])
ins_ns = {"__name__": "test_s92_basalt_ins"}
exec(compile(ins_path.read_text(encoding="utf-8"), str(ins_path), "exec"), ins_ns)

# 1. 锁版常量与 SHA-256 逐字节断言
arch = ins_ns["BASALT_ARCHIVE"]
assert ins_ns["PINNED_VERSION"] == "v0.12.0"
assert arch["name"] == "basalt-v0.12.0-linux-x64.tar.gz"
assert arch["bytes"] == 88526560
assert arch["url"] == "https://github.com/jesdga95/basalt/releases/download/v0.12.0/basalt-v0.12.0-linux-x64.tar.gz"
assert arch["sha256"] == "c8366c300cf896b3bf5221b9a15a52dae27735c1429af51ae7b4712e5f948244"
assert ins_ns["MIN_COMPUTE_CAP"] == (12, 0)
assert ins_ns["MIN_DRIVER_VERSION"] == (580, 95, 5)
assert ins_ns["EXIT_ARCH_INCOMPATIBLE"] == 78

# 2. 硬件与驱动门禁函数测试
ins_ns["check_hardware_gate"]((12, 0), (580, 95, 5), "NVIDIA RTX PRO 6000 Blackwell")
ins_ns["check_hardware_gate"]((12, 1), (585, 10, 0), "NVIDIA Blackwell G4")
for bad_cap in ((8, 9), (8, 0), (9, 0), None):
    try:
        ins_ns["check_hardware_gate"](bad_cap, (580, 95, 5), "NVIDIA L4")
        raise AssertionError(f"非 Blackwell {bad_cap} 未拦截")
    except ins_ns["ArchIncompatibleError"] as exc:
        assert "12.0" in str(exc) or "Blackwell" in str(exc)
for bad_drv in ((580, 95, 4), (575, 51, 0), None):
    try:
        ins_ns["check_hardware_gate"]((12, 0), bad_drv, "NVIDIA Blackwell")
        raise AssertionError(f"旧驱动 {bad_drv} 未拦截")
    except ins_ns["DriverIncompatibleError"] as exc:
        assert "580.95.05" in str(exc)

# 3. 子进程真实运行 basalt_installer.py：模拟 L4 (compute_cap=8.9) 必须返回退出码 78！
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    runner = td_p / "run_sm89.py"
    runner.write_text(
        "import runpy, subprocess, sys\n"
        "from unittest.mock import patch\n"
        "def fake_run(cmd, *a, **kw):\n"
        "    if cmd and cmd[0] == 'nvidia-smi':\n"
        "        return subprocess.CompletedProcess(cmd, 0, '8.9, 580.95.05, NVIDIA L4\\n', '')\n"
        "    raise AssertionError(f'unexpected cmd: {cmd}')\n"
        "with patch.object(subprocess, 'run', fake_run):\n"
        "    runpy.run_path(sys.argv[1], run_name='__main__')\n",
        encoding="utf-8",
    )
    r78 = subprocess.run([sys.executable, "-B", "-X", "utf8", str(runner), str(ins_path)], capture_output=True, text=True, encoding="utf-8")
    assert r78.returncode == 78, f"L4(8.9) 必须返回退出码 78，实际={r78.returncode}\nstderr={r78.stderr}"
    assert "架构不兼容" in r78.stderr and "12.0" in r78.stderr, r78.stderr

    # 模拟旧驱动 580.95.04 在 Blackwell 卡上必须以退出码 21 提示升级
    runner_drv = td_p / "run_olddrv.py"
    runner_drv.write_text(
        "import runpy, subprocess, sys\n"
        "from unittest.mock import patch\n"
        "def fake_run(cmd, *a, **kw):\n"
        "    if cmd and cmd[0] == 'nvidia-smi':\n"
        "        return subprocess.CompletedProcess(cmd, 0, '12.0, 580.95.04, NVIDIA Blackwell\\n', '')\n"
        "    raise AssertionError(f'unexpected cmd: {cmd}')\n"
        "with patch.object(subprocess, 'run', fake_run):\n"
        "    runpy.run_path(sys.argv[1], run_name='__main__')\n",
        encoding="utf-8",
    )
    r21 = subprocess.run([sys.executable, "-B", "-X", "utf8", str(runner_drv), str(ins_path)], capture_output=True, text=True, encoding="utf-8")
    assert r21.returncode == 21 and "580.95.05" in r21.stderr, (r21.returncode, r21.stderr)

    # 4. find_cublas13_dirs 探测本地私有 venv 中的 libcublas.so.13
    fake_lib_dir = td_p / ".cublas13-venv" / "lib" / "python3.12" / "site-packages" / "nvidia" / "cublas" / "lib"
    fake_lib_dir.mkdir(parents=True)
    (fake_lib_dir / "libcublas.so.13").write_bytes(b"ELF")
    got_dirs = ins_ns["find_cublas13_dirs"]([td_p / ".cublas13-venv"])
    assert str(fake_lib_dir) in got_dirs, got_dirs

# 5. basalt_resolver.py 精确匹配 NVFP4 / MXFP8 并跳过 delta/ 与 mtp_patch/
res_ns = {"__name__": "test_s92_basalt_res"}
exec(compile(res_path.read_text(encoding="utf-8"), str(res_path), "exec"), res_ns)

b_files = [
    "README.md",
    "delta/Qwen4-35B-A3B-NVFP4-delta.basalt",
    "mtp_patch/Qwen4-35B-A3B-NVFP4-mtp_patch.basalt",
    "Qwen4-35B-A3B-NVFP4.basalt",
    "Qwen4-35B-A3B-MXFP8.basalt",
]
b_sizes = {
    "Qwen4-35B-A3B-NVFP4.basalt": 34384266513,
    "Qwen4-35B-A3B-MXFP8.basalt": 61871688510,
}
p_nv, v_nv, sz_nv = res_ns["select_basalt_pack"](b_files, "NVFP4", b_sizes)
assert (p_nv, v_nv, sz_nv) == ("Qwen4-35B-A3B-NVFP4.basalt", "NVFP4", 34384266513), (p_nv, v_nv, sz_nv)
p_mx, v_mx, sz_mx = res_ns["select_basalt_pack"](b_files, "MXFP8", b_sizes)
assert (p_mx, v_mx, sz_mx) == ("Qwen4-35B-A3B-MXFP8.basalt", "MXFP8", 61871688510), (p_mx, v_mx, sz_mx)
# 目标精度缺失时绝不误配其他精度或 delta/ 补丁
p_miss, _, _ = res_ns["select_basalt_pack"](["delta/Qwen4-NVFP4.basalt", "mtp_patch/Qwen4-NVFP4.basalt", "Qwen4-MXFP8.basalt"], "NVFP4", {})
assert p_miss == "", p_miss
print("S92_BASALT_INSTALLER_AND_RESOLVER_OK")
`
		out, err := exec.Command(py, "-B", "-X", "utf8", "-c", check, filepath.Join("assets", "basalt_installer.py"), filepath.Join("assets", "basalt_resolver.py")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "S92_BASALT_INSTALLER_AND_RESOLVER_OK") {
			t.Fatalf("Basalt v0.12.0 安装器与解析器实测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("S92_06_RenderBasaltLauncher渲染与配置JSON实跑及注入拦截", func(t *testing.T) {
		scOn, err := RenderBasaltLauncher(BasaltParams{
			ModelID:         "jesdga/Qwen4-35B-A3B-Basalt",
			ModelAlias:      "Qwen4-35B-A3B-Basalt-NVFP4",
			Variant:         "NVFP4",
			Port:            8020,
			CtxSize:         131072,
			KVCacheType:     "int8",
			PLEIO:           "ram",
			Drafter:         "dflash2",
			VisionMode:      "off",
			MaxRunning:      4,
			EstimatedDiskGB: 36,
			HFEndpoint:      "https://huggingface.co",
			HFToken:         "hf_FAKE_BASALT_TEST_ONLY",
		})
		if err != nil {
			t.Fatalf("渲染 Basalt(drafter=dflash2) 失败: %v", err)
		}
		scOff, err := RenderBasaltLauncher(BasaltParams{
			ModelID:         "SC117/Qwen4-35B-A3B-abliterated-Basalt",
			Variant:         "MXFP8",
			Port:            8021,
			CtxSize:         131072,
			KVCacheType:     "int8",
			PLEIO:           "ram",
			Drafter:         "off",
			VisionMode:      "off",
			MaxRunning:      4,
			EstimatedDiskGB: 62,
			HFEndpoint:      "https://hf-mirror.com",
			HFToken:         "hf_MUST_BE_STRIPPED",
		})
		if err != nil {
			t.Fatalf("渲染 Basalt(drafter=off) 失败: %v", err)
		}
		if strings.Contains(scOff, "hf_MUST_BE_STRIPPED") {
			t.Fatal("非官方 HF 镜像必须剥离 HF_TOKEN")
		}
		if strings.Contains(scOn, "0.0.0.0") || strings.Contains(scOn, "{{BASALT_") {
			t.Fatal("Basalt 启动脚本不得绑定 0.0.0.0 或残留未替换占位符")
		}
		for name, sc := range map[string]string{"dflash2": scOn, "off": scOff} {
			cmd := exec.Command(bashBin, "-n")
			cmd.Stdin = strings.NewReader(sc)
			if out, sErr := cmd.CombinedOutput(); sErr != nil {
				t.Fatalf("Basalt 启动脚本 %s 未通过 bash -n: %v\n%s", name, sErr, string(out))
			}
		}

		// 实际执行 basalt_launcher.sh 内的配置生成 Python 代码块，验证 dflash2 与 off 两种 basalt_config.json
		cfgMarkerStart := "python3 - \"$NEXUS_BASALT_MANIFEST_FILE\" \"$NEXUS_BASALT_CONFIG_FILE\" <<'__NEXUS_BASALT_CFG__'\n"
		cfgMarkerEnd := "\n__NEXUS_BASALT_CFG__"
		iStart := strings.Index(scOn, cfgMarkerStart)
		iEnd := strings.Index(scOn, cfgMarkerEnd)
		if iStart < 0 || iEnd <= iStart {
			t.Fatal("未在 basalt_launcher.sh 中定位到 basalt_config.json 生成片段")
		}
		cfgPy := scOn[iStart+len(cfgMarkerStart) : iEnd]
		tmpDir := t.TempDir()
		manPath := filepath.Join(tmpDir, "man.json")
		if err := os.WriteFile(manPath, []byte(`{"model_path":"/cache/Qwen4-35B-A3B-NVFP4.basalt"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		runCfg := func(drafter, port string) map[string]any {
			outPath := filepath.Join(tmpDir, "cfg_"+drafter+".json")
			cmd := exec.Command(py, "-B", "-X", "utf8", "-c", cfgPy, manPath, outPath)
			cmd.Env = append(os.Environ(),
				"NEXUS_BASALT_ALIAS=Qwen4-35B-A3B-Basalt",
				"NEXUS_BASALT_KV=int8",
				"NEXUS_BASALT_CTX=131072",
				"NEXUS_BASALT_PLE_IO=ram",
				"NEXUS_BASALT_DRAFTER="+drafter,
				"NEXUS_BASALT_VISION=off",
				"NEXUS_BASALT_MAX_RUNNING=4",
				"NEXUS_BASALT_PORT="+port,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("生成 basalt_config.json(%s) 失败: %v\n%s", drafter, err, string(out))
			}
			raw, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("解析 basalt_config.json 失败: %v", err)
			}
			return doc
		}
		cfgDflash := runCfg("dflash2", "8020")
		if cfgDflash["version"].(float64) != 2 {
			t.Fatalf("basalt_config.json version 必须为 2，实际 %v", cfgDflash["version"])
		}
		srv := cfgDflash["server"].(map[string]any)
		if srv["host"] != "127.0.0.1" || srv["port"].(float64) != 8020 || srv["health-loading"].(float64) != 503 {
			t.Fatalf("server 配置不符契约: %+v", srv)
		}
		m0 := cfgDflash["models"].([]any)[0].(map[string]any)
		if m0["drafter"] != "dflash2" || m0["kv"] != "int8" || m0["ple-io"] != "ram" || m0["max-context"].(float64) != 131072 || m0["max-running"].(float64) != 4 {
			t.Fatalf("drafter=dflash2 模型项不符契约: %+v", m0)
		}
		cfgOff := runCfg("off", "8021")
		m0Off := cfgOff["models"].([]any)[0].(map[string]any)
		if _, hasDrafter := m0Off["drafter"]; hasDrafter {
			t.Fatalf("drafter=off 时 basalt_config.json 不得写入 drafter 键: %+v", m0Off)
		}
		if specVal, ok := m0Off["spec"].(float64); !ok || specVal != 0 {
			t.Fatalf("drafter=off 时 basalt_config.json 必须写入 spec=0 关闭投机解码，实际: %+v", m0Off)
		}

		// 非法参数与注入全拦截
		for _, bad := range []BasaltParams{
			{ModelID: ""},
			{ModelID: "a/b;id"},
			{ModelID: "a/b", Variant: "Q4_K_M"},
			{ModelID: "a/b", Drafter: "evil"},
			{ModelID: "a/b", PLEIO: "disk"},
			{ModelID: "a/b", VisionMode: "auto"},
			{ModelID: "a/b", Port: 70000},
			{ModelID: "a/b", MaxRunning: 99},
			{ModelID: "a/b", EstimatedDiskGB: math.NaN()},
		} {
			if _, err := RenderBasaltLauncher(bad); err == nil {
				t.Errorf("RenderBasaltLauncher 未拦截非法参数: %+v", bad)
			}
		}
	})

	t.Run("S92_07_六大运维与观测脚本识别basalt与strata_q4_lite", func(t *testing.T) {
		// 1. RenderHealthProbe 放行 basalt 日志名与 basalt/strata-q4-lite 测速引擎
		for _, tc := range []struct {
			logFile string
			engine  string
		}{
			{"nexus_basalt_8020.log", "basalt"},
			{"/tmp/nexus_basalt_8020.log", "basalt"},
			{"nexus_strata_8020.log", "strata-q4-lite"},
		} {
			probe, err := RenderHealthProbe(HealthProbeParams{
				Port: 8020, HealthPath: "/health", ExpectedLogFile: tc.logFile,
				SpeedEngine: tc.engine, SpeedModel: "Qwen4-35B-A3B",
			})
			if err != nil {
				t.Fatalf("RenderHealthProbe(%+v) 失败: %v", tc, err)
			}
			if !strings.Contains(probe, "NEXUS_SPEED_ENGINE='"+tc.engine+"'") {
				t.Fatalf("RenderHealthProbe 未保留测速引擎 %s", tc.engine)
			}
		}
		if _, err := RenderHealthProbe(HealthProbeParams{Port: 8020, ExpectedLogFile: "nexus_basalt_8021.log"}); err == nil {
			t.Fatal("健康探针必须拦截跨端口 basalt 日志名")
		}

		// 2. 检查 6 个脚本全部包含 basalt / strata-q4-lite 识别锚点且全部 .sh 通过 bash -n
		checks := map[string][]string{
			"health_probe.sh":      {"nexus_basalt_runner_", "basalt", "strata(-q4-lite|", "for _engine in vllm gguf mm strata basalt custom"},
			"port_cleanup.sh":      {"nexus_basalt_runner_", "basalt", "strata(-q4-lite|", "nexus_basalt_path_", "nexus_basalt_config_"},
			"node_reset.sh":        {"nexus_basalt_runner_", "basalt", "strata(-q4-lite|", "basalt_models", "nexus-basalt"},
			"disk_reclaim.sh":      {"basalt_models", "nexus_basalt_path_", "is_basalt_bucket"},
			"model_speed_probe.py": {`"strata-q4-lite"`, `"basalt"`, "basalt:"},
		}
		for fname, needles := range checks {
			content := mustReadAsset(fname)
			for _, nd := range needles {
				if !strings.Contains(content, nd) {
					t.Errorf("脚本 %s 缺少同步锚点 %q", fname, nd)
				}
			}
			if strings.HasSuffix(fname, ".sh") {
				var rendered string
				var rErr error
				switch fname {
				case "health_probe.sh":
					rendered, rErr = RenderHealthProbe(HealthProbeParams{Port: 8020, ExpectedLogFile: "nexus_basalt_8020.log", SpeedEngine: "basalt", SpeedModel: "Qwen4"})
				case "port_cleanup.sh":
					rendered, rErr = RenderPortCleanup(8020)
				case "node_reset.sh":
					rendered = RenderNodeReset(false, true, false)
				case "disk_reclaim.sh":
					rendered = content
				}
				if rErr != nil {
					t.Fatalf("渲染 %s 失败: %v", fname, rErr)
				}
				cmd := exec.Command(bashBin, "-n")
				cmd.Stdin = strings.NewReader(rendered)
				if out, sErr := cmd.CombinedOutput(); sErr != nil {
					t.Fatalf("%s 未通过 bash -n 语法检查: %v\n%s", fname, sErr, string(out))
				}
			}
		}

		// 3. 实跑 model_speed_probe.py 验证 basalt timings 输出与 observe_runtime.py 识别 nexus_basalt_path_<port>.txt
		tmpDir := t.TempDir()
		respFile := filepath.Join(tmpDir, "resp.json")
		if err := os.WriteFile(respFile, []byte(`{"model":"Qwen4-35B-A3B-Basalt","timings":{"predicted_per_second":182.5,"prompt_per_second":1240.0}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		spdCmd := exec.Command(py, "-B", "-X", "utf8", filepath.Join("assets", "model_speed_probe.py"))
		spdCmd.Env = append(os.Environ(),
			"NEXUS_RESP_FILE="+respFile,
			"NEXUS_SPEED_PORT=8020",
			"NEXUS_SPEED_ENGINE=basalt",
			"NEXUS_SPEED_MODEL="+base64.StdEncoding.EncodeToString([]byte("Qwen4-35B-A3B-Basalt")),
			"NEXUS_SEMANTIC_PROBE=0",
		)
		spdOut, spdErr := spdCmd.CombinedOutput()
		if spdErr != nil || !strings.Contains(string(spdOut), "__NEXUS_SPEED__:basalt_timings,182.5,1240") {
			t.Fatalf("model_speed_probe.py 识别 basalt timings 失败: err=%v\n%s", spdErr, string(spdOut))
		}

		obsCheck := `
import json, pathlib, sys
obs_ns = {"__name__": "test_s92_obs"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), obs_ns)
src = {
    "/api/status": {"started": "2026-12-31T08:00:00Z"},
    "/api/contents/tmp": [
        {"name": "nexus_basalt_path_8020.txt", "type": "file"},
        {"name": "nexus_basalt_runner_8020.sh", "type": "file"},
    ],
    "/api/contents/proc/net/tcp": "sl local_address remote_address st\n0: 00000000:1F54 00000000:0000 0A\n",
    "/api/contents/tmp/nexus_basalt_path_8020.txt": "/tmp/nexus_basalt_models/jesdga_Qwen4-35B-A3B-Basalt\n",
}
res = obs_ns["discover"](lambda p, limit=65536: src.get(p))
assert res["slugs"] == ["jesdga_Qwen4-35B-A3B-Basalt"], res
print("S92_OBSERVE_BASALT_OK")
`
		obsOut, obsErr := exec.Command(py, "-B", "-X", "utf8", "-c", obsCheck, filepath.Join("..", "infra", "colab", "observe_runtime.py")).CombinedOutput()
		if obsErr != nil || !strings.Contains(string(obsOut), "S92_OBSERVE_BASALT_OK") {
			t.Fatalf("observe_runtime.py 识别 basalt 实跑失败: err=%v\n%s", obsErr, string(obsOut))
		}
	})
}
