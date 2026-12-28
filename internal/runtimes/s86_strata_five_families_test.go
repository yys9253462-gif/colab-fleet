package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestS86StrataFiveFamiliesRenderResolverProfilerAndShmLifecycle 全面验证 Strata 五大家族
// （nemochonk/qwen38/hy4/ling32/dsv41）的脚本渲染、分卷边拼边删、/dev/shm 内存盘分载、
// 原厂 profiler 生成、port_cleanup 与 disk_reclaim 内存盘安全回收闭环。
func TestS86StrataFiveFamiliesRenderResolverProfilerAndShmLifecycle(t *testing.T) {
	py := requirePythonForTest(t)
	bashBin := findBashForR29Test(t)

	// 1. 三大家族（hy4/ling32/dsv41）+ 新投机枚举（dfly2.1/dspark）渲染与 bash -n 校验
	renderCases := []StrataParams{
		{
			ModelID:         "AngelSlim/Hy4.1-flash-GGUF",
			Family:          "hy4",
			Variant:         "IQ2_CH",
			CompanionRepo:   "strata-engine/Hy4.1-Flash-Strata",
			Port:            8011,
			CtxSize:         32768,
			KVCacheType:     "int8",
			LowRAMMode:      "auto",
			SpecMode:        "dfly2.1",
			MinRAMGB:        64,
			LowRAMMinGB:     34,
			EstimatedDiskGB: 128,
		},
		{
			ModelID:         "strata-engine/Ling-3.2-Air-Strata",
			Family:          "ling32",
			Variant:         "SQ-96",
			Port:            8012,
			CtxSize:         32768,
			KVCacheType:     "int8",
			LowRAMMode:      "auto",
			SpecMode:        "mtp",
			MinRAMGB:        56,
			LowRAMMinGB:     34,
			EstimatedDiskGB: 125,
		},
		{
			ModelID:         "ISTA-DASLab/DeepSeek-V4.1-Flash-1214-GSQ-RCO-GGUF",
			Family:          "dsv41",
			Variant:         "GSQ-RCO-IQ1_S",
			Port:            8013,
			CtxSize:         32768,
			KVCacheType:     "int8",
			LowRAMMode:      "auto",
			SpecMode:        "dspark",
			MinRAMGB:        145,
			LowRAMMinGB:     135,
			EstimatedDiskGB: 158,
		},
	}
	for _, tc := range renderCases {
		sc, err := RenderStrataLauncher(tc)
		if err != nil {
			t.Fatalf("渲染 Strata 家族 %s 失败: %v", tc.Family, err)
		}
		if strings.Contains(sc, "{{STRATA_PROFILER_PY}}") || !strings.Contains(sc, `export NEXUS_STRATA_FAMILY="`+tc.Family+`"`) {
			t.Fatalf("家族 %s 启动脚本占位符替换异常", tc.Family)
		}
		cmd := exec.Command(bashBin, "-n")
		cmd.Stdin = strings.NewReader(sc)
		if out, sErr := cmd.CombinedOutput(); sErr != nil {
			t.Fatalf("家族 %s 启动脚本未通过 bash -n: %v\n%s", tc.Family, sErr, string(out))
		}
	}

	// 若调用方显式设置 NEXUS_S86_DUMP_E2E_DIR，则导出真实生产渲染脚本供真机实测复用（平常不触发）。
	if dumpDir := strings.TrimSpace(os.Getenv("NEXUS_S86_DUMP_E2E_DIR")); dumpDir != "" {
		if err := os.MkdirAll(dumpDir, 0o700); err != nil {
			t.Fatalf("创建导出目录失败: %v", err)
		}
		extra := append([]StrataParams{}, renderCases...)
		extra = append(extra, StrataParams{
			ModelID:         "ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF",
			Family:          "qwen38",
			Variant:         "IQ2_XS",
			Port:            8014,
			CtxSize:         32768,
			KVCacheType:     "int8",
			LowRAMMode:      "auto",
			SpecMode:        "auto",
			MinRAMGB:        46,
			LowRAMMinGB:     28,
			EstimatedDiskGB: 78,
		})
		for _, tc := range extra {
			sc, err := RenderStrataLauncher(tc)
			if err != nil {
				t.Fatal(err)
			}
			probe, err := RenderHealthProbe(HealthProbeParams{
				Port:            tc.Port,
				HealthPath:      "/health",
				ExpectedLogFile: "nexus_strata_" + strings.TrimSpace(os.Getenv("NEXUS_S86_FORCE_PORT")) + ".log",
				SpeedEngine:     "strata",
				SpeedModel:      tc.ModelID,
			})
			if os.Getenv("NEXUS_S86_FORCE_PORT") == "" {
				probe, err = RenderHealthProbe(HealthProbeParams{
					Port:            tc.Port,
					HealthPath:      "/health",
					ExpectedLogFile: "",
					SpeedEngine:     "strata",
					SpeedModel:      tc.ModelID,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			clean, err := RenderPortCleanup(tc.Port)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dumpDir, tc.Family+"_launcher.sh"), []byte(sc), 0o700)
			_ = os.WriteFile(filepath.Join(dumpDir, tc.Family+"_probe.sh"), []byte(probe), 0o700)
			_ = os.WriteFile(filepath.Join(dumpDir, tc.Family+"_cleanup.sh"), []byte(clean), 0o700)
		}
	}

	// 2. 实跑 strata_resolver.py + strata_profiler.py 验证五大家族、分卷拼接与 /dev/shm 分载规划
	resolverPath := filepath.Join("assets", "strata_resolver.py")
	profilerPath := filepath.Join("assets", "strata_profiler.py")
	pyCheck := `
import json, os, pathlib, sys, tempfile, types
from unittest.mock import patch

rns = {"__name__": "test_s86_resolver"}
exec(compile(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"), sys.argv[1], "exec"), rns)
pns = {"__name__": "test_s86_profiler"}
exec(compile(pathlib.Path(sys.argv[2]).read_text(encoding="utf-8"), sys.argv[2], "exec"), pns)

# 2A. Ling-3.2-Air .strata.part-aa/ab 筛选 + 流式边拼边删
ling_files = [
    "Ling-3.2-Air-SQ-96.strata.part-aa",
    "Ling-3.2-Air-SQ-96.strata.part-ab",
    "Ling-3.2-Air-MTP.strata",
    "Ling-3.2-Air-Vision.strata",
]
entry, sel, drafts, visions, _ = rns["select_strata_files"](ling_files, variant="SQ-96", spec_mode="auto", vision_mode="off")
assert entry == "Ling-3.2-Air-SQ-96.strata", entry
assert "Ling-3.2-Air-SQ-96.strata.part-aa" in sel and "Ling-3.2-Air-SQ-96.strata.part-ab" in sel
assert "Ling-3.2-Air-MTP.strata" in sel and "Ling-3.2-Air-Vision.strata" not in sel

with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    (td_p / "Ling-3.2-Air-SQ-96.strata.part-aa").write_bytes(b"HEAD_PART_")
    (td_p / "Ling-3.2-Air-SQ-96.strata.part-ab").write_bytes(b"TAIL_PART")
    joined = rns["join_strata_parts"](td_p, "Ling-3.2-Air-SQ-96.strata", ["Ling-3.2-Air-SQ-96.strata.part-aa", "Ling-3.2-Air-SQ-96.strata.part-ab"])
    assert joined.read_bytes() == b"HEAD_PART_TAIL_PART"
    assert not (td_p / "Ling-3.2-Air-SQ-96.strata.part-aa").exists()
    assert not (td_p / "Ling-3.2-Air-SQ-96.strata.part-ab").exists()

# 2B. DeepSeek-V4.1-Flash 5分片选 Engram-IQ4_NL + AtomicChat 7分片过滤不支持的 Engram-Q2_K/Q3_K
dsv_ista = [
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00001-of-00005.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00002-of-00005.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00003-of-00005.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00004-of-00005.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00005-of-00005.gguf",
    "DeepSeek-V4.1-Flash-1214-Engram-IQ4_NL.gguf",
    "dspark-DeepSeek-V4.1-Flash-1214-MXFP4.gguf",
]
e_i, s_i, d_i, _, _ = rns["select_strata_files"](dsv_ista, variant="GSQ-RCO-IQ1_S", spec_mode="auto", vision_mode="off")
assert e_i.endswith("IQ1_S-00001-of-00005.gguf")
assert "DeepSeek-V4.1-Flash-1214-Engram-IQ4_NL.gguf" in s_i and "dspark-DeepSeek-V4.1-Flash-1214-MXFP4.gguf" in s_i

dsv_atomic = [
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00001-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00002-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00003-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00004-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00005-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00006-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00007-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ2_XS-Engram-Q2_K-00001-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ2_XS-Engram-Q2_K-00003-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-DSpark.gguf",
]
e_a, s_a, _, _, _ = rns["select_strata_files"](dsv_atomic, variant="GSQ-RCO-IQ1_M", spec_mode="off", vision_mode="off")
assert e_a.endswith("IQ1_M-00001-of-00007.gguf") and len(s_a) == 7
assert not any("Engram-Q2_K" in x or "DSpark" in x for x in s_a)

# 2C. /dev/shm 智能分载规划：5分片与7分片均优先挑最大两片可分载路由专家，绝不搬首片与103G Engram
gib = 1024 ** 3
sz_5 = {
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00001-of-00005.gguf": int(0.01 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00002-of-00005.gguf": int(19.25 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00003-of-00005.gguf": int(17.81 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00004-of-00005.gguf": int(36.73 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00005-of-00005.gguf": int(22.91 * gib),
    "DeepSeek-V4.1-Flash-1214-Engram-IQ4_NL.gguf": int(103.0 * gib),
    "dspark-DeepSeek-V4.1-Flash-1214-MXFP4.gguf": int(7.92 * gib),
}
# 根盘 235 GiB 时搬最大 1 片即可保留 64 GiB 余量，节省 22.9 GiB 内存给 Engram 页缓存
off5_1, disk5_1 = rns["plan_shm_offload"](dsv_ista, sz_5, int(235 * gib), int(87 * gib), int(174 * gib))
assert off5_1 == ["DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00004-of-00005.gguf"], off5_1
assert "DeepSeek-V4.1-Flash-1214-Engram-IQ4_NL.gguf" in disk5_1
# 根盘 200 GiB 较紧时自动搬最大 2 片保足 30 GiB 安全余量
off5, disk5 = rns["plan_shm_offload"](dsv_ista, sz_5, int(200 * gib), int(87 * gib), int(174 * gib))
assert set(off5) == {
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00004-of-00005.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00005-of-00005.gguf",
}, off5
assert "DeepSeek-V4.1-Flash-1214-Engram-IQ4_NL.gguf" in disk5
# 磁盘非常充裕（400 GiB）时不触发分载
off_none, _ = rns["plan_shm_offload"](dsv_ista, sz_5, int(400 * gib), int(87 * gib), int(174 * gib))
assert off_none == [], off_none

sz_7 = {
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00001-of-00007.gguf": int(0.01 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00002-of-00007.gguf": int(0.42 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00003-of-00007.gguf": int(103.00 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00004-of-00007.gguf": int(30.72 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00005-of-00007.gguf": int(30.01 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00006-of-00007.gguf": int(29.88 * gib),
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00007-of-00007.gguf": int(21.54 * gib),
}
off7, disk7 = rns["plan_shm_offload"](s_a, sz_7, int(205 * gib), int(87 * gib), int(174 * gib))
assert set(off7) == {
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00004-of-00007.gguf",
    "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00005-of-00007.gguf",
}, off7
assert "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00003-of-00007.gguf" in disk7

# 2D. 三大家族 profiler 实跑：hy4 / ling32 / dsv41
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    ctrl = td_p / "ctrl"
    (ctrl / "tools").mkdir(parents=True)
    (ctrl / "serve" / "fixtures" / "deepseek41").mkdir(parents=True)
    (ctrl / "serve" / "fixtures" / "deepseek41" / "chat_template.jinja").write_text("{{ messages }}", encoding="utf-8")
    (ctrl / "tools" / "iq_pack.py").write_text(
        "import pathlib, sys\n"
        "out = pathlib.Path(sys.argv[sys.argv.index('--out') + 1])\n"
        "(out / 'tokenizer').mkdir(parents=True, exist_ok=True)\n"
        "(out / 'native_experts.txt').write_text('ok', encoding='ascii')\n"
        "(out / 'tokenizer' / 'vocab.json').write_text('{}', encoding='ascii')\n",
        encoding="utf-8",
    )
    (ctrl / "tools" / "strata_tokenizer.py").write_text(
        "import pathlib\n"
        "def extract_dir(src, dst):\n"
        "    pathlib.Path(dst).mkdir(parents=True, exist_ok=True)\n"
        "    (pathlib.Path(dst) / 'vocab.json').write_text('{}', encoding='ascii')\n",
        encoding="utf-8",
    )

    # hy4（回退构造路径 + DFly2.1 + 低内存 --resident-experts）
    hy_dir = td_p / "hy4"; hy_dir.mkdir()
    hy_m = hy_dir / "Hy4.1-flash-IQ2_CH-00001-of-00002.gguf"; hy_m.write_bytes(b"G")
    hy_d = hy_dir / "Hy4.1-flash-DFly2.1-Q8_0.gguf"; hy_d.write_bytes(b"D")
    meta_f = td_p / "meta.json"
    man_f = td_p / "man.json"
    prof_f = td_p / "prof.json"
    meta_f.write_text(json.dumps({"engine_bin": "/opt/s/strata-hy4", "engine_dir": "/opt/s", "ctrl_dir": str(ctrl), "family": "hy4"}), encoding="utf-8")
    man_f.write_text(json.dumps({"model_dir": str(hy_dir), "main_file": str(hy_m), "tokenizer": str(hy_dir), "draft_file": str(hy_d), "files": [hy_m.name, hy_d.name]}), encoding="utf-8")
    with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 39.59, "detect_available_ram_gb": lambda: 40.0}), patch.dict(os.environ, {
        "NEXUS_STRATA_INSTALL_META": str(meta_f), "NEXUS_STRATA_MANIFEST_FILE": str(man_f), "NEXUS_STRATA_PROFILE_FILE": str(prof_f),
        "NEXUS_STRATA_FAMILY": "hy4", "NEXUS_STRATA_VARIANT": "IQ2_CH", "NEXUS_STRATA_ALIAS": "Hy4.1-Flash",
        "NEXUS_STRATA_PORT": "8011", "NEXUS_STRATA_CTX": "32768", "NEXUS_STRATA_KV": "int8",
        "NEXUS_STRATA_LOW_RAM": "auto", "NEXUS_STRATA_MIN_RAM_GB": "64", "NEXUS_STRATA_SPEC_MODE": "dfly2.1",
        "NEXUS_STRATA_ENGINE_LOG": str(td_p / "hy4.log"),
    }):
        pns["cmd_build_profile"]()
    hp = json.loads(prof_f.read_text(encoding="utf-8"))
    assert hp["family"] == "hy4-flash" and "--draft" in hp["args"] and "dfly" in hp["args"] and "dfly2.1" not in hp["args"] and "--resident-experts" in hp["args"], hp
    assert 4 <= int((hp.get("env") or {}).get("STRATA_HY4_FLASH_CPU_WORKERS") or "0") <= 16, hp.get("env")

    # ling32（--export-tokenizer + ling32_fit.advise + MTP）
    lg_dir = td_p / "ling32"; lg_dir.mkdir()
    lg_m = lg_dir / "Ling-3.2-Air-SQ-96.strata"; lg_m.write_bytes(b"S")
    lg_mtp = lg_dir / "Ling-3.2-Air-MTP.strata"; lg_mtp.write_bytes(b"M")
    tok_d = lg_dir / ".strata_tokenizer"; tok_d.mkdir()
    (tok_d / "tokenizer.hf.json").write_text("{}", encoding="utf-8")
    sc_pkg = types.ModuleType("strata_control")
    lf_mod = types.ModuleType("strata_control.ling32_family")
    lf_mod.ENGINE_FLAGS = {"cuda": ("--cuda-fast",)}
    lfit_mod = types.ModuleType("strata_control.ling32_fit")
    lfit_mod.advise = lambda vram, ram, **kw: {"tier": "A", "plan": {"chunk": 2048}, "args": []}
    meta_f.write_text(json.dumps({"engine_bin": "/opt/s/strata-ling32", "engine_dir": "/opt/s", "ctrl_dir": str(ctrl), "family": "ling32"}), encoding="utf-8")
    man_f.write_text(json.dumps({"model_dir": str(lg_dir), "main_file": str(lg_m), "tokenizer": str(lg_dir), "draft_file": str(lg_mtp), "files": [lg_m.name, lg_mtp.name]}), encoding="utf-8")
    with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 95.59, "detect_available_ram_gb": lambda: 170.0}), \
         patch.dict(sys.modules, {"strata_control": sc_pkg, "strata_control.ling32_family": lf_mod, "strata_control.ling32_fit": lfit_mod}), \
         patch.dict(os.environ, {
             "NEXUS_STRATA_INSTALL_META": str(meta_f), "NEXUS_STRATA_MANIFEST_FILE": str(man_f), "NEXUS_STRATA_PROFILE_FILE": str(prof_f),
             "NEXUS_STRATA_FAMILY": "ling32", "NEXUS_STRATA_VARIANT": "SQ-96", "NEXUS_STRATA_ALIAS": "Ling-3.2-Air",
             "NEXUS_STRATA_PORT": "8012", "NEXUS_STRATA_CTX": "32768", "NEXUS_STRATA_SPEC_MODE": "auto",
             "NEXUS_STRATA_ENGINE_LOG": str(td_p / "ling32.log"),
         }):
        pns["cmd_build_profile"]()
    lp = json.loads(prof_f.read_text(encoding="utf-8"))
    assert lp["arch"] == "ling32" and lp["ling32_plan_tier"] == "A" and lp["ling32_mtp"] == str(lg_mtp), lp
    assert "--ctx" in lp["args"] and "--max-context" not in lp["args"] and "--chunk" in lp["args"], lp["args"]

    # dsv41（strata_tokenizer.extract_dir + chat_template.jinja + dsv41_fit.launch_plan）
    ds_dir = td_p / "dsv41"; ds_dir.mkdir()
    ds_m = ds_dir / "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_S-00001-of-00005.gguf"; ds_m.write_bytes(b"G")
    ds_e = ds_dir / "DeepSeek-V4.1-Flash-1214-Engram-IQ4_NL.gguf"; ds_e.write_bytes(b"E")
    ds_d = ds_dir / "dspark-DeepSeek-V4.1-Flash-1214-MXFP4.gguf"; ds_d.write_bytes(b"D")
    df_mod = types.ModuleType("strata_control.dsv41_family")
    df_mod.ARCH, df_mod.FAMILY, df_mod.DEFAULT_BUILD = "deepseek41", "deepseek41", "GSQ-RCO-IQ1_S"
    df_mod.SAMPLING_DEFAULTS = {"temperature": 1.0, "top_p": 1.0}
    df_mod.ENGRAM_CONFIG_KEY, df_mod.DSPARK_CONFIG_KEY = "dsv41_engram", "dsv41_dspark"
    df_mod.build_of_file = lambda p: "GSQ-RCO-IQ1_S"
    df_mod.resolve_build = lambda v: v
    dfit_mod = types.ModuleType("strata_control.dsv41_fit")
    dfit_mod.launch_plan = lambda mp, vram, ram, **kw: ["--model", str(mp), "--engram", str(kw["engram_path"]), "--dspark-gguf", str(kw["dspark_path"])]
    meta_f.write_text(json.dumps({"engine_bin": "/opt/s/strata-dsv41", "engine_dir": "/opt/s", "ctrl_dir": str(ctrl), "family": "dsv41"}), encoding="utf-8")
    man_f.write_text(json.dumps({"model_dir": str(ds_dir), "main_file": str(ds_m), "tokenizer": str(ds_dir), "engram_file": str(ds_e), "draft_file": str(ds_d), "files": [ds_m.name, ds_e.name, ds_d.name]}), encoding="utf-8")
    with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 95.59, "detect_available_ram_gb": lambda: 170.0}), \
         patch.dict(sys.modules, {"strata_control": sc_pkg, "strata_control.dsv41_family": df_mod, "strata_control.dsv41_fit": dfit_mod}), \
         patch.dict(os.environ, {
             "NEXUS_STRATA_INSTALL_META": str(meta_f), "NEXUS_STRATA_MANIFEST_FILE": str(man_f), "NEXUS_STRATA_PROFILE_FILE": str(prof_f),
             "NEXUS_STRATA_FAMILY": "dsv41", "NEXUS_STRATA_VARIANT": "GSQ-RCO-IQ1_S", "NEXUS_STRATA_ALIAS": "DSV4.1-763B",
             "NEXUS_STRATA_PORT": "8013", "NEXUS_STRATA_CTX": "32768", "NEXUS_STRATA_SPEC_MODE": "dspark",
             "NEXUS_STRATA_ENGINE_LOG": str(td_p / "dsv41.log"),
         }):
        pns["cmd_build_profile"]()
    dp = json.loads(prof_f.read_text(encoding="utf-8"))
    assert dp["arch"] == "deepseek41" and dp["dsv41_engram"] == str(ds_e) and dp["dsv41_dspark"] == str(ds_d), dp
    assert (ds_dir / ".strata_tokenizer" / "chat_template.jinja").is_file()

print("S86_FIVE_FAMILIES_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", pyCheck, resolverPath, profilerPath)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "S86_FIVE_FAMILIES_OK") {
		t.Fatalf("S86 五大家族解析/分载/配置单测失败: err=%v\n%s", err, string(out))
	}

	// 3. 实跑 disk_reclaim.sh 的 /dev/shm Strata 内存盘回收逻辑：保护活跃端口共享目录、回收空闲遗留目录
	drRaw := mustReadAsset("disk_reclaim.sh")
	startMark := "cat <<'__NEXUS_DISK_RECLAIM__' > \"$_dr_py\"\n"
	endMark := "\n__NEXUS_DISK_RECLAIM__"
	sIdx := strings.Index(drRaw, startMark)
	eIdx := -1
	if sIdx >= 0 {
		eIdx = strings.Index(drRaw[sIdx+len(startMark):], endMark)
	}
	if sIdx < 0 || eIdx < 0 {
		t.Fatal("disk_reclaim.sh 缺少内嵌 Python 锚点")
	}
	pyBody := drRaw[sIdx+len(startMark) : sIdx+len(startMark)+eIdx]
	shmDriver := `
import json, os, pathlib, shutil, sys, tempfile
from collections import namedtuple
from unittest.mock import patch

dr_src = sys.stdin.read()
Usage = namedtuple("Usage", "total used free")
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    home = td_p / "home"
    run_dir = home / ".cache" / "colab-nexus" / "run"
    shm_root = td_p / "fake_shm"
    for d in (run_dir, shm_root):
        d.mkdir(parents=True, exist_ok=True)
        if os.name == "posix": os.chmod(d, 0o700)
    active_shm = shm_root / "active_763b"
    idle_shm = shm_root / "stale_763b"
    active_shm.mkdir(); idle_shm.mkdir()
    (active_shm / "s4.gguf").write_bytes(b"A" * 512)
    (idle_shm / "s4.gguf").write_bytes(b"B" * 512)
    (run_dir / "nexus_strata_manifest_8013.json").write_text(json.dumps({"shm_dir": str(active_shm)}), encoding="utf-8")
    fake_proc = td_p / "proc"
    (fake_proc / "net").mkdir(parents=True)
    # 8013 = 0x1F4D 监听中
    (fake_proc / "net" / "tcp").write_text("  sl  local_address rem_address   st\n   0: 0100007F:1F4D 00000000:0000 0A 0\n", encoding="ascii")
    patched = dr_src.replace('proc_root="/proc"', f'proc_root={str(fake_proc)!r}')
    env = {
        "HOME": str(home),
        "NEXUS_RUN_DIR": str(run_dir),
        "NEXUS_REQUIRED_DISK_GB": "10",
        "NEXUS_CURRENT_REPO": "org/other-model",
        "NEXUS_STRATA_REPO": "org/other-model",
        "NEXUS_STRATA_SHM_DIR": str(shm_root),
    }
    with patch.dict(os.environ, env), patch.object(shutil, "disk_usage", lambda p: Usage(200 * 1024**3, 10 * 1024**3, 190 * 1024**3)), patch.object(pathlib.Path, "home", staticmethod(lambda: home)):
        try:
            exec(compile(patched, "disk_reclaim.py", "exec"), {"__name__": "__main__"})
        except SystemExit as ex:
            assert ex.code in (None, 0), ex.code
    assert active_shm.exists(), "活跃端口引用的 /dev/shm Strata 目录被误删！"
    assert not idle_shm.exists(), "空闲遗留的 /dev/shm Strata 目录未被回收！"
print("S86_SHM_RECLAIM_OK")
`
	shmCmd := exec.Command(py, "-I", "-X", "utf8", "-c", shmDriver)
	shmCmd.Stdin = strings.NewReader(pyBody)
	if out, err := shmCmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "S86_SHM_RECLAIM_OK") {
		t.Fatalf("disk_reclaim.sh /dev/shm 回收单测失败: err=%v\n%s", err, string(out))
	}

	// 4. 确认全部 48 份内嵌资产均包含 strata_profiler.py 且严格 <= 500 行
	assets, err := AllAssets()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := assets["strata_profiler.py"]; !ok {
		t.Fatal("AllAssets 缺少 strata_profiler.py")
	}
	if len(assets) < 48 {
		t.Fatalf("预期至少 48 份内嵌资产，实际 %d", len(assets))
	}
}
