package runtimes

import (
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestS85StrataRenderAndSecurityGuards 验证 RenderStrataLauncher 正常渲染、安全环境变量硬锁、
// 防命令注入拦截、非法枚举拦截、safeLogFileRe 扩展与真实 bash -n 语法校验。
func TestS85StrataRenderAndSecurityGuards(t *testing.T) {
	nemoScript, err := RenderStrataLauncher(StrataParams{
		ModelID:         "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GGUF",
		ModelAlias:      "NemoChonk-Nano-95B",
		Family:          "nemochonk",
		Variant:         "IQ2_S",
		CompanionRepo:   "strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata",
		Port:            8000,
		CtxSize:         65536,
		KVCacheType:     "int8",
		LowRAMMode:      "auto",
		SpecMode:        "dmtp5",
		VisionMode:      "off",
		MinRAMGB:        48.0,
		LowRAMMinGB:     24.0,
		EstimatedDiskGB: 45.0,
		HFEndpoint:      "https://huggingface.co",
		HFToken:         "hf_FAKE_TEST_ONLY_0000",
	})
	if err != nil {
		t.Fatalf("渲染 nemochonk 启动脚本失败: %v", err)
	}
	if strings.ContainsRune(nemoScript, '\r') {
		t.Fatal("渲染出的 Strata 启动脚本不得包含 CR 字符")
	}
	required := []string{
		`export STRATA_NO_AUTO_UPDATE="1"`,
		`export STRATA_UPDATE_CHECK="0"`,
		`export STRATA_NO_ACQUIRE="1"`,
		`export STRATA_BIND="127.0.0.1"`,
		`export STRATA_RESIDENT_PIN="0"`,
		`export NEXUS_STRATA_PARALLEL="1"`,
		`--host 127.0.0.1 --port "$NEXUS_STRATA_PORT" --parallel "$NEXUS_STRATA_PARALLEL" --offline --plan --output json`,
		`"$STRATA_BIN" serve --profile "$NEXUS_STRATA_PROFILE_FILE" --host 127.0.0.1 --port "$NEXUS_STRATA_PORT" --parallel "$NEXUS_STRATA_PARALLEL" --offline --ready-file "$READY_FILE"`,
		`_nexus_record_strata_exit`,
		`unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH`,
		`[阶段 1/4]`, `[阶段 2/4]`, `[阶段 3/4]`, `[阶段 4/4]`,
		`nexus_strata_runner_`, `nexus_port_${NEXUS_STRATA_PORT}.pid`,
		`nexus_strata_path_${NEXUS_STRATA_PORT}.txt`,
		`nexus_strata_profile_${NEXUS_STRATA_PORT}.json`,
		`export NEXUS_STRATA_FAMILY="nemochonk"`,
		`export NEXUS_STRATA_COMPANION_REPO="strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata"`,
	}
	for _, needle := range required {
		if !strings.Contains(nemoScript, needle) {
			t.Errorf("Strata 启动脚本缺少关键安全或托管锚点: %q", needle)
		}
	}
	if strings.Contains(nemoScript, "0.0.0.0") || strings.Contains(nemoScript, "--trust-remote-code") {
		t.Fatal("Strata 启动脚本不得包含 0.0.0.0 或 --trust-remote-code")
	}

	qwenScript, err := RenderStrataLauncher(StrataParams{
		ModelID:     "ISTA-DASLab/Qwen3.8-Flash-Next-GGUF",
		Family:      "qwen38",
		Variant:     "IQ2_XS",
		Port:        8002,
		CtxSize:     131072,
		KVCacheType: "q4_0",
		LowRAMMode:  "on",
		SpecMode:    "mtp",
		HFEndpoint:  "https://hf-mirror.com",
		HFToken:     "hf_SHOULD_BE_STRIPPED",
	})
	if err != nil {
		t.Fatalf("渲染 qwen38 启动脚本失败: %v", err)
	}
	if strings.Contains(qwenScript, "hf_SHOULD_BE_STRIPPED") {
		t.Fatal("非官方 HF 镜像必须剥离 HF_TOKEN，防止凭据外泄")
	}
	if !strings.Contains(qwenScript, `export NEXUS_STRATA_FAMILY="qwen38"`) || !strings.Contains(qwenScript, `export NEXUS_STRATA_LOW_RAM="on"`) {
		t.Fatal("qwen38 渲染结果缺少家族或低内存参数")
	}

	// safeLogFileRe 扩展校验
	for _, okLog := range []string{"nexus_strata_8000.log", "/tmp/nexus_strata_8000.log"} {
		if _, pErr := RenderHealthProbe(HealthProbeParams{Port: 8000, ExpectedLogFile: okLog, SpeedEngine: "strata", SpeedModel: "NemoChonk-Nano-95B"}); pErr != nil {
			t.Errorf("健康探针应接受合法 Strata 日志名 %q，实际报错: %v", okLog, pErr)
		}
	}
	if _, pErr := RenderHealthProbe(HealthProbeParams{Port: 8000, ExpectedLogFile: "nexus_strata_8001.log"}); pErr == nil {
		t.Error("健康探针必须拦截跨端口 Strata 日志名")
	}

	// 真实 bash -n 语法检查
	bashBin := findBashForR29Test(t)
	for name, sc := range map[string]string{"nemo": nemoScript, "qwen38": qwenScript} {
		cmd := exec.Command(bashBin, "-n")
		cmd.Stdin = strings.NewReader(sc)
		if out, sErr := cmd.CombinedOutput(); sErr != nil {
			t.Fatalf("Strata 启动脚本 %s 未通过 bash -n 语法检查: %v\n%s", name, sErr, string(out))
		}
	}

	// 注入与非法参数全拦截矩阵
	badCases := []struct {
		name string
		p    StrataParams
	}{
		{"空模型", StrataParams{Family: "nemochonk"}},
		{"模型命令注入分号", StrataParams{ModelID: "org/m; id", Family: "nemochonk"}},
		{"模型命令替换注入", StrataParams{ModelID: "org/m$(whoami)", Family: "nemochonk"}},
		{"模型前导短横线", StrataParams{ModelID: "-evil/model", Family: "nemochonk"}},
		{"别名含逗号", StrataParams{ModelID: "org/m", ModelAlias: "a,b", Family: "nemochonk"}},
		{"别名注入", StrataParams{ModelID: "org/m", ModelAlias: "a`id`", Family: "nemochonk"}},
		{"未知家族", StrataParams{ModelID: "org/m", Family: "deepseek"}},
		{"家族命令注入", StrataParams{ModelID: "org/m", Family: "nemochonk;id"}},
		{"变体路径穿越", StrataParams{ModelID: "org/m", Family: "nemochonk", Variant: "../evil"}},
		{"变体命令注入", StrataParams{ModelID: "org/m", Family: "nemochonk", Variant: "IQ2_S;rm"}},
		{"伴生仓非法格式", StrataParams{ModelID: "org/m", Family: "nemochonk", CompanionRepo: "single-word"}},
		{"伴生仓注入", StrataParams{ModelID: "org/m", Family: "nemochonk", CompanionRepo: "a/b$(id)"}},
		{"越界端口", StrataParams{ModelID: "org/m", Family: "nemochonk", Port: 70000}},
		{"负端口", StrataParams{ModelID: "org/m", Family: "nemochonk", Port: -1}},
		{"上下文过小", StrataParams{ModelID: "org/m", Family: "nemochonk", CtxSize: 64}},
		{"上下文过大", StrataParams{ModelID: "org/m", Family: "nemochonk", CtxSize: 2000000}},
		{"非法KV类型", StrataParams{ModelID: "org/m", Family: "nemochonk", KVCacheType: "int2;id"}},
		{"非法低内存模式", StrataParams{ModelID: "org/m", Family: "nemochonk", LowRAMMode: "force"}},
		{"非法投机模式", StrataParams{ModelID: "org/m", Family: "nemochonk", SpecMode: "evil"}},
		{"非法视觉模式", StrataParams{ModelID: "org/m", Family: "nemochonk", VisionMode: "auto"}},
		{"负内存阈值", StrataParams{ModelID: "org/m", Family: "nemochonk", MinRAMGB: -1}},
		{"NaN磁盘估值", StrataParams{ModelID: "org/m", Family: "nemochonk", EstimatedDiskGB: math.NaN()}},
		{"非HTTPS镜像", StrataParams{ModelID: "org/m", Family: "nemochonk", HFEndpoint: "http://mirror.local"}},
		{"令牌含换行注入", StrataParams{ModelID: "org/m", Family: "nemochonk", HFToken: "hf_abc\nid"}},
	}
	for _, tc := range badCases {
		if _, err := RenderStrataLauncher(tc.p); err == nil {
			t.Errorf("安全防线未拦截非法用例 %q: %+v", tc.name, tc.p)
		}
	}
}

// TestS85StrataInstallerSecurityAndDriverGate 实跑 strata_installer.py 验证：
// 1）全部锁定 SHA-256 与官方 v0.2.47 清单（含 q4_lite 六大家族）格式一致；
// 2）坏 SHA-256 拒装且清除落地文件；
// 3）tar 路径穿越、绝对路径与越界软链拒装；
// 4）非白名单 HTTP 重定向拒装；
// 5）NVIDIA 驱动 < 575.51 或无驱动时以退出码 21 拒装，>=575.51 选 cuda12，>=580.65 选 cuda13；
// 6）合法归档通过 SHA-256 校验与 --version 预检后原子切换安装。
func TestS85StrataInstallerSecurityAndDriverGate(t *testing.T) {
	py := requirePythonForTest(t)
	installerPath := filepath.Join("assets", "strata_installer.py")

	check := `
import hashlib, io, json, os, pathlib, re, subprocess, sys, tarfile, tempfile, urllib.request
from unittest.mock import patch

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
ns = {"__name__": "test_strata_installer"}
exec(compile(src, sys.argv[1], "exec"), ns)

# 1. 全部锁定清单 SHA-256 与 URL 白名单强校验
want_hashes = {
    "control": ("504921c9c8ca5d14fdffc2a4e6e9547a57ae09312ceca32c1c6e05c40e5c2fd5", 97434847),
    ("q4_lite", "cuda13"): ("b7141c8439532224cd0f1c1dbe1dd41a70b18a5da0decda66354841aa716f656", 844527965),
    ("q4_lite", "cuda12"): ("ea3c0ed545b952d575aa20bc95902a8c4086c39e03cd7c25038748454e3f6e85", 1305443370),
    ("nemochonk", "cuda13"): ("1f803d7db458cf28c5a812305ad8b76c20f5fe88fbbe25b36e9776a463ef6306", 619417716),
    ("nemochonk", "cuda12"): ("e0baa37d8c233568350f50250a60e3013e72d04aa8959ba441c76c5e59d806ba", 913301294),
    ("qwen38", "cuda13"): ("691f44f108405abf2a4bfeec713cb62475ba2f7abbc8d8a4c4ddabcacb98bdc7", 814583192),
    ("qwen38", "cuda12"): ("db2293bc8f3d3b54836bd363c68785a51d570a369d0455f85843b19967772c65", 1262408973),
    ("hy4", "cuda13"): ("b2cb5a167f8465a22eb70b49d595828ad1b9d8b240d31817282c061cd7ebed8d", 805939175),
    ("hy4", "cuda12"): ("df6d84aca64b4f8260b4552c9707bcf72cf8e384e8ef7c6f5b31034ccffd97e3", 1263551630),
    ("ling32", "cuda13"): ("787e11a27cebd9de250cc52313da00e4ad05e4a7e6a74a8fc7f098d2fae1fb34", 57077115),
    ("ling32", "cuda12"): ("0dd7e399587bb642ecf3b2b00b6956d42bc0ed64de4b710c90d3ad271ca21b33", 97728255),
    ("dsv41", "cuda13"): ("372a81ff5d70dd5441332de5b1b5fa837db8d62072d5f73e478f0de49671fa16", 487063243),
    ("dsv41", "cuda12"): ("756197f617b84388300c24e0595b9af966ff938adf01ff17da474d1c50dbf278", 703526376),
}
ctrl = ns["CONTROL_SPEC"]
assert (ctrl["sha256"], ctrl["bytes"]) == want_hashes["control"]
assert ns["is_safe_url"](ctrl["url"]) and re.fullmatch(r"[0-9a-f]{64}", ctrl["sha256"])
assert "install.sh" not in src.lower() or "严禁下载执行远端 install.sh" in src
for fam, fspec in ns["ENGINE_SPECS"].items():
    for cuda in ("cuda13", "cuda12"):
        pkg = fspec[cuda]
        assert (pkg["sha256"], pkg["bytes"]) == want_hashes[(fam, cuda)], f"清单不符: {fam}/{cuda}"
        assert ns["is_safe_url"](pkg["url"]) and re.fullmatch(r"[0-9a-f]{64}", pkg["sha256"])

# 2. 驱动门槛：>=580.65 -> cuda13；575.51..580.64 -> cuda12；<575.51 / None -> DriverIncompatibleError
assert ns["select_cuda_variant"]((580, 82)) == "cuda13"
assert ns["select_cuda_variant"]((580, 65)) == "cuda13"
assert ns["select_cuda_variant"]((580, 64)) == "cuda12"
assert ns["select_cuda_variant"]((575, 51)) == "cuda12"
for bad_drv in ((575, 50), (550, 90), None):
    try:
        ns["select_cuda_variant"](bad_drv)
        raise AssertionError(f"旧驱动 {bad_drv} 未被拒绝")
    except ns["DriverIncompatibleError"] as exc:
        assert "too old for Strata" in str(exc)

# 3. 子进程真跑：模拟驱动 550.90，必须返回退出码 21
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    runner = td_p / "run_drv21.py"
    runner.write_text(
        "import os, sys, runpy\n"
        "from unittest.mock import patch\n"
        "import subprocess\n"
        "orig = subprocess.run\n"
        "def fake_run(cmd, *a, **kw):\n"
        "    if cmd and cmd[0] == 'nvidia-smi':\n"
        "        return subprocess.CompletedProcess(cmd, 0, '550.90.07\\n', '')\n"
        "    return orig(cmd, *a, **kw)\n"
        "os.environ['NEXUS_STRATA_FAMILY'] = 'nemochonk'\n"
        "with patch.object(subprocess, 'run', fake_run):\n"
        "    runpy.run_path(sys.argv[1], run_name='__main__')\n",
        encoding="utf-8",
    )
    r21 = subprocess.run([sys.executable, "-I", "-X", "utf8", str(runner), sys.argv[1]], capture_output=True, text=True, encoding="utf-8")
    assert r21.returncode == 21, f"旧驱动应返回退出码 21，实际 {r21.returncode}\nstderr={r21.stderr}"
    assert "too old for Strata" in r21.stderr and "硬件不兼容" in r21.stderr

    # 4. 坏 SHA-256 拒装且删坏包
    class FakeResp(io.BytesIO):
        def __init__(self, data, url):
            super().__init__(data)
            self._url = url
        def geturl(self): return self._url
        def __enter__(self): return self
        def __exit__(self, *a): self.close()

    good_url = "https://github.com/Niko1221/Strata/releases/download/v0.2.47/test.tar.gz"
    bad_dst = td_p / "bad_sha.tar.gz"
    try:
        ns["download_stream"](good_url, bad_dst, "0" * 64, opener=lambda req, timeout=180: FakeResp(b"tampered", good_url))
        raise AssertionError("坏 SHA-256 未被拒装")
    except ValueError as exc:
        assert "checksum mismatch" in str(exc)
    assert not bad_dst.exists(), "坏 SHA-256 落地文件未及时删除"

    # 5. 非白名单跳转拒装（直接验证 _SafeRedirectHandler 与终跳校验）
    handler = ns["_SafeRedirectHandler"]()
    req = urllib.request.Request(good_url)
    for evil_url in ("https://evil.example/a.tar.gz", "http://github.com/Niko1221/Strata/a.tar.gz", "https://user:pass@github.com/a.tar.gz"):
        try:
            handler.redirect_request(req, None, 302, "Found", {}, evil_url)
            raise AssertionError(f"非白名单跳转未被拦截: {evil_url}")
        except ValueError:
            pass
    try:
        ns["download_stream"](good_url, td_p / "redir.tar.gz", hashlib.sha256(b"ok").hexdigest(), opener=lambda r, timeout=180: FakeResp(b"ok", "https://evil.example/x.tar.gz"))
        raise AssertionError("终跳非白名单地址未被拦截")
    except ValueError:
        pass

    # 6. 越界 tar 穿越与越界软链拒装
    def make_tar(path, build_fn):
        with tarfile.open(path, "w:gz") as tf:
            build_fn(tf)
    def add_bytes(tf, name, data=b"x"):
        ti = tarfile.TarInfo(name); ti.size = len(data)
        tf.addfile(ti, io.BytesIO(data))

    t_trav = td_p / "trav.tar.gz"
    make_tar(t_trav, lambda tf: add_bytes(tf, "../escape.txt", b"boom"))
    t_abs = td_p / "abs.tar.gz"
    make_tar(t_abs, lambda tf: add_bytes(tf, "/etc/evil.txt", b"boom"))
    t_sym = td_p / "sym.tar.gz"
    def build_sym(tf):
        ti = tarfile.TarInfo("bin/evil_link"); ti.type = tarfile.SYMTYPE; ti.linkname = "../../../../etc/passwd"
        tf.addfile(ti)
    make_tar(t_sym, build_sym)

    for bad_tar in (t_trav, t_abs, t_sym):
        out_dir = td_p / ("ext_" + bad_tar.stem)
        try:
            ns["safe_extract"](bad_tar, out_dir)
            raise AssertionError(f"恶意归档未被拦截: {bad_tar.name}")
        except ValueError:
            pass

    # 7. 正常安全归档通过 SHA-256 校验、解包并原子切换安装
    t_ok = td_p / "ok.tar.gz"
    def build_ok(tf):
        add_bytes(tf, "pkg/bin/strata", b"#!/bin/sh\necho strata 0.1.96\n")
        add_bytes(tf, "pkg/python/bin/python3", b"#!/bin/sh\necho py312\n")
    make_tar(t_ok, build_ok)
    ok_raw = t_ok.read_bytes()
    ok_sha = hashlib.sha256(ok_raw).hexdigest()
    dl_ok = td_p / "dl_ok.tar.gz"
    ns["download_stream"](good_url, dl_ok, ok_sha, expected_bytes=len(ok_raw), opener=lambda r, timeout=180: FakeResp(ok_raw, good_url))
    ext_ok = td_p / "ext_ok"
    ns["safe_extract"](dl_ok, ext_ok)
    assert (ext_ok / "pkg" / "bin" / "strata").is_file()

print("STRATA_INSTALLER_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", check, installerPath)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "STRATA_INSTALLER_OK") {
		t.Fatalf("strata_installer.py 安全与行为实测失败: err=%v\n%s", err, string(out))
	}
}

// TestS85StrataResolverDownloadLockAndDualFamilyProfile 实跑 strata_resolver.py 验证：
// 1）变体通配筛选 + 共享分片 00002 自动拉齐；
// 2）伴生仓归拢同目录、持排他锁、落盘 nexus_strata_path_${PORT}.txt 与 [权重下载进度] bytes 格式；
// 3）nemochonk 家族调用原厂 nemochonk_family + nemochonk_fit.launch_plan 生成 profile.json（含 DMTP5）；
// 4）qwen38 家族按可用内存（含 cgroup v2 钳位）自动切 --mmap-experts / --resident-experts。
func TestS85StrataResolverDownloadLockAndDualFamilyProfile(t *testing.T) {
	py := requirePythonForTest(t)
	resolverPath := filepath.Join("assets", "strata_resolver.py")
	profilerPath := filepath.Join("assets", "strata_profiler.py")

	check := `
import json, os, pathlib, sys, tempfile, types
from unittest.mock import patch

src = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
ns = {"__name__": "test_strata_resolver"}
exec(compile(src, sys.argv[1], "exec"), ns)

psrc = pathlib.Path(sys.argv[2]).read_text(encoding="utf-8")
pns = {"__name__": "test_strata_profiler"}
exec(compile(psrc, sys.argv[2], "exec"), pns)

# 1. Qwen3.8 变体 + 共享 00002 分片拉齐
qwen_files = [
    "Qwen3.8-Flash-Next-IQ2_XS-00001-of-00002.gguf",
    "Qwen3.8-Flash-Next-IQ3_S-00001-of-00002.gguf",
    "Qwen3.8-Flash-Next-00002-of-00002.gguf",
    "Qwen3.8-Flash-Next-MTP.gguf",
    "tokenizer.json",
    "tokenizer_config.json",
    "mmproj-F16.gguf",
]
entry, sel, drafts, visions, _ = ns["select_strata_files"](qwen_files, variant="IQ2_XS", spec_mode="mtp", vision_mode="off")
assert entry == "Qwen3.8-Flash-Next-IQ2_XS-00001-of-00002.gguf", entry
assert "Qwen3.8-Flash-Next-00002-of-00002.gguf" in sel, f"未自动拉齐共享 00002 分片: {sel}"
assert "Qwen3.8-Flash-Next-IQ3_S-00001-of-00002.gguf" not in sel
assert "Qwen3.8-Flash-Next-MTP.gguf" in sel and "mmproj-F16.gguf" not in sel

# 2. 伴生仓筛选（tokenizer/* + DMTP5.strata）
comp_sel = ns["select_companion_files"](["tokenizer/tekken.json", "tokenizer/tokenizer_config.json", "DMTP5.strata", "README.md", "other.gguf"], spec_mode="dmtp5", vision_mode="off")
assert set(comp_sel) == {"tokenizer/tekken.json", "tokenizer/tokenizer_config.json", "DMTP5.strata"}, comp_sel

# 3. 进度格式严格命中 startup_progress.go 的 [权重下载进度] bytes
prog = ns["format_byte_progress"](10 * 1024**3, 40 * 1024**3, 128 * 1024**2)
assert prog.startswith("[权重下载进度] bytes ") and "25.0%" in prog and "128.0 MB/s" in prog, prog

# 4. cgroup v2 内存钳位 + low_ram_mode 裁决
with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    meminfo = td_p / "meminfo"
    meminfo.write_text("MemTotal:       134217728 kB\nMemAvailable:   104857600 kB\n", encoding="ascii")
    cg2 = td_p / "cg2"; cg2.mkdir()
    (cg2 / "memory.max").write_text(str(32 * 1024**3), encoding="ascii")
    (cg2 / "memory.current").write_text(str(8 * 1024**3), encoding="ascii")
    avail = ns["detect_available_ram_gb"](proc_meminfo=str(meminfo), cgroup_v2_dir=str(cg2), cgroup_v1_dir=str(td_p / "none"))
    assert 23.9 <= avail <= 24.1, f"cgroup v2 钳位结果异常: {avail}"
    assert ns["decide_low_ram"]("auto", avail, min_ram_gb=48.0, low_ram_min_gb=20.0) is True
    assert ns["decide_low_ram"]("auto", 64.0, min_ram_gb=48.0, low_ram_min_gb=20.0) is False
    assert ns["decide_low_ram"]("on", 128.0, min_ram_gb=48.0) is True
    assert ns["decide_low_ram"]("off", 16.0, min_ram_gb=48.0) is False

    # 5. cmd_resolve 全流程：主仓 + 伴生仓统一归拢至 strata_models/<slug> 并写 path/manifest
    cache_root = td_p / "strata_models"
    run_dir = td_p / "run"; run_dir.mkdir()
    path_file = run_dir / "nexus_strata_path_8000.txt"
    manifest_file = run_dir / "nexus_strata_manifest_8000.json"

    class FakeHfApi:
        def __init__(self, **kw): pass
        def repo_info(self, repo_id, files_metadata=True):
            if "Preview-Strata" in repo_id:
                names = ["tokenizer/tekken.json", "DMTP5.strata"]
            else:
                names = ["NemoChonk-IQ2_S.gguf", "NemoChonk-IQ3_S.gguf"]
            return types.SimpleNamespace(siblings=[types.SimpleNamespace(rfilename=n, size=1024, lfs=None) for n in names])

    def fake_snapshot(repo_id, allow_patterns, local_dir, max_workers=4, **kw):
        for pat in allow_patterns:
            dst = pathlib.Path(local_dir) / pat
            dst.parent.mkdir(parents=True, exist_ok=True)
            payload = b"DATA:" + pat.encode()
            dst.write_bytes(payload.ljust(1024, b"0"))

    fake_hub = types.SimpleNamespace(HfApi=FakeHfApi, snapshot_download=fake_snapshot)
    env = {
        "NEXUS_STRATA_REPO": "ISTA-DASLab/NemoChonk-Nano-95B-GGUF",
        "NEXUS_STRATA_VARIANT": "IQ2_S",
        "NEXUS_STRATA_COMPANION_REPO": "strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata",
        "NEXUS_STRATA_SPEC_MODE": "dmtp5",
        "NEXUS_STRATA_VISION_MODE": "off",
        "NEXUS_STRATA_CACHE_DIR": str(cache_root),
        "NEXUS_STRATA_PATH_FILE": str(path_file),
        "NEXUS_STRATA_MANIFEST_FILE": str(manifest_file),
    }
    with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env):
        ns["cmd_resolve"]()

    slug_dir = pathlib.Path(path_file.read_text(encoding="utf-8").strip())
    assert slug_dir.parent.resolve() == cache_root.resolve()
    assert (slug_dir / "NemoChonk-IQ2_S.gguf").is_file()
    assert (slug_dir / "tokenizer" / "tekken.json").is_file()
    assert (slug_dir / "DMTP5.strata").is_file()
    assert not (slug_dir / "NemoChonk-IQ3_S.gguf").exists()
    manifest = json.loads(manifest_file.read_text(encoding="utf-8"))
    assert manifest["dmtp5_file"].endswith("DMTP5.strata")

    # 6. nemochonk 家族 build-profile 原厂 strata-control 0.1.96 真实签名与 serve_tokenizer_dir 校验
    sc_pkg = types.ModuleType("strata_control")
    nf_mod = types.ModuleType("strata_control.nemochonk_family")
    nf_mod.FAMILY, nf_mod.ARCH, nf_mod.TOKENIZER_DIR = "nemochonk", "nemochonk", "tokenizer"
    nf_mod.DMTP5_CONFIG_KEY = "nemochonk_dmtp5"
    nf_mod.KV_FORMATS, nf_mod.DEFAULT_KV, nf_mod.DEFAULT_BUILD = ("bf16", "q8_0", "q4_0"), "bf16", "Compact"
    nf_mod.build_of_file = lambda p: "GSQ-RCO-IQ2_S" if "iq2_s" in str(p).lower() else None
    nf_mod.is_ncx_model_path = lambda p: True
    nf_mod.serve_tokenizer_dir = lambda tp, data_dir=None: pathlib.Path(tp).parent / "tokenizer-serve"
    nfit_mod = types.ModuleType("strata_control.nemochonk_fit")
    recorded_nc = {}
    def strict_launch_plan(build, gpus, ram_gib, *, backend="cuda", ctx=131072, kv="bf16", vision=True, dmtp5=None, dmtp5_path=None, vision_path=None, profile=None, ram_available_gib=None):
        recorded_nc.update({"build": build, "gpus": gpus, "ram_gib": ram_gib, "backend": backend, "ctx": ctx, "kv": kv, "dmtp5": dmtp5, "dmtp5_path": dmtp5_path, "profile": profile, "ram_available_gib": ram_available_gib})
        a = ["--ctx", str(ctx)]
        if dmtp5 == "on" and dmtp5_path:
            a += ["--dmtp5", str(dmtp5_path)]
        return {"args": a, "dmtp5": dmtp5 == "on" and bool(dmtp5_path)}
    nfit_mod.launch_plan = strict_launch_plan
    install_meta = {"engine_bin": "/opt/nexus-strata/engine/strata-nemochonk", "engine_dir": "/opt/nexus-strata/engine", "ctrl_dir": str(run_dir / "ctrl"), "family": "nemochonk"}
    meta_file = run_dir / "install.json"; meta_file.write_text(json.dumps(install_meta), encoding="utf-8")
    prof_file = run_dir / "nexus_strata_profile_8000.json"
    with patch.dict(pns, {"detect_gpu_vram_gb": lambda: 22.49, "detect_available_ram_gb": lambda: 51.4}), \
         patch.dict(sys.modules, {"strata_control": sc_pkg, "strata_control.nemochonk_family": nf_mod, "strata_control.nemochonk_fit": nfit_mod}), \
         patch.dict(os.environ, {
             "NEXUS_STRATA_INSTALL_META": str(meta_file),
             "NEXUS_STRATA_MANIFEST_FILE": str(manifest_file),
             "NEXUS_STRATA_PROFILE_FILE": str(prof_file),
             "NEXUS_STRATA_FAMILY": "nemochonk",
             "NEXUS_STRATA_VARIANT": "GSQ-RCO-IQ2_S",
             "NEXUS_STRATA_ALIAS": "NemoChonk-Nano-95B",
             "NEXUS_STRATA_PORT": "8000",
             "NEXUS_STRATA_CTX": "65536",
             "NEXUS_STRATA_KV": "q8_0",
             "NEXUS_STRATA_SPEC_MODE": "dmtp5",
             "NEXUS_STRATA_ENGINE_LOG": str(run_dir / "engine.log"),
         }):
        pns["cmd_build_profile"]()
    prof = json.loads(prof_file.read_text(encoding="utf-8"))
    assert recorded_nc["build"] == "GSQ-RCO-IQ2_S" and recorded_nc["gpus"] == [{"index": 0, "vram_gb": 22.49}], recorded_nc
    assert recorded_nc["ctx"] == 65536 and recorded_nc["kv"] == "q8_0" and recorded_nc["dmtp5"] == "on" and recorded_nc["dmtp5_path"] == manifest["dmtp5_file"], recorded_nc
    assert prof["exe"] == "/opt/nexus-strata/engine/strata-nemochonk"
    assert prof["args"][:2] == ["--model", manifest["main_file"]] and "--ctx" in prof["args"] and "--dmtp5" in prof["args"], prof["args"]
    assert prof["tokenizer"].endswith("tokenizer-serve"), f"未按原厂 serve_tokenizer_dir 转换分词器路径: {prof['tokenizer']}"
    assert prof["arch"] == "nemochonk" and prof["family"] == "nemochonk" and prof["backend"] == "cuda"
    assert prof["port"] == 8000 and prof["drafting"] == "off" and prof["nemochonk_dmtp5"] == manifest["dmtp5_file"], prof

    # 7. qwen38 家族 build-profile：iq_pack.py 索引包 + --pack/--native/--ple-gguf/--expert-profile + 低内存 --experts-bin 切换
    fake_ctrl = run_dir / "fake_ctrl"
    (fake_ctrl / "tools").mkdir(parents=True, exist_ok=True)
    (fake_ctrl / "data").mkdir(parents=True, exist_ok=True)
    (fake_ctrl / "data" / "expert-profile.bin").write_bytes(b"STRP" + b"\x00" * 20)
    (fake_ctrl / "tools" / "iq_pack.py").write_text(
        "import pathlib, sys\n"
        "out = pathlib.Path(sys.argv[sys.argv.index('--out') + 1])\n"
        "(out / 'tokenizer').mkdir(parents=True, exist_ok=True)\n"
        "(out / 'native_experts.txt').write_text('ok', encoding='ascii')\n"
        "(out / 'tokenizer' / 'vocab.json').write_text('{}', encoding='ascii')\n"
        "if '--experts-bin' in sys.argv: (out / 'experts.bin').write_bytes(b'EXPERTS')\n",
        encoding="utf-8",
    )
    q_dir = td_p / "qwen_model"; q_dir.mkdir()
    q_s1 = q_dir / "Qwen3.8-IQ2_XS-00001-of-00002.gguf"; q_s1.write_bytes(b"GGUF1")
    q_s2 = q_dir / "Qwen3.8-00002-of-00002.gguf"; q_s2.write_bytes(b"GGUF2")
    q_manifest_file = run_dir / "qwen_manifest.json"
    q_manifest_file.write_text(json.dumps({
        "model_dir": str(q_dir.resolve()), "main_file": str(q_s1.resolve()),
        "tokenizer": str(q_dir.resolve()), "dmtp5_file": "", "draft_file": "", "mmproj_file": "",
        "files": [q_s1.name, q_s2.name],
    }), encoding="utf-8")
    q_meta = {"engine_bin": "/opt/nexus-strata/engine/strata-engine", "engine_dir": "/opt/nexus-strata/engine", "ctrl_dir": str(fake_ctrl), "family": "qwen38"}
    meta_file.write_text(json.dumps(q_meta), encoding="utf-8")
    q_prof_file = run_dir / "nexus_strata_profile_8002.json"
    with patch.dict(pns, {"detect_available_ram_gb": lambda: 30.0}), patch.dict(os.environ, {
        "NEXUS_STRATA_INSTALL_META": str(meta_file),
        "NEXUS_STRATA_MANIFEST_FILE": str(q_manifest_file),
        "NEXUS_STRATA_PROFILE_FILE": str(q_prof_file),
        "NEXUS_STRATA_FAMILY": "qwen38",
        "NEXUS_STRATA_VARIANT": "IQ2_XS",
        "NEXUS_STRATA_ALIAS": "Qwen3.8-Flash-Next",
        "NEXUS_STRATA_PORT": "8002",
        "NEXUS_STRATA_CTX": "131072",
        "NEXUS_STRATA_KV": "q4_0",
        "NEXUS_STRATA_LOW_RAM": "auto",
        "NEXUS_STRATA_MIN_RAM_GB": "64",
        "NEXUS_STRATA_LOW_RAM_MIN_GB": "24",
        "NEXUS_STRATA_SPEC_MODE": "auto",
        "NEXUS_STRATA_ENGINE_LOG": str(run_dir / "qwen_engine.log"),
    }):
        pns["cmd_build_profile"]()
    qprof = json.loads(q_prof_file.read_text(encoding="utf-8"))
    assert "--pack" in qprof["args"] and "--native" in qprof["args"] and str(q_s1.resolve()) in qprof["args"], qprof["args"]
    assert "--ple-gguf" in qprof["args"] and str(q_s2.resolve()) in qprof["args"], qprof["args"]
    assert "--expert-profile" in qprof["args"] and "--spec" in qprof["args"] and "--prefill" in qprof["args"] and "--mmap-experts" in qprof["args"] and "--resident-experts" not in qprof["args"], qprof["args"]
    assert "--kv" in qprof["args"] and "int8" in qprof["args"] and "q4_0" not in qprof["args"], qprof
    assert (q_dir / ".strata_pack_iq2_xs" / "experts.bin").is_file() and qprof["tokenizer"].endswith("tokenizer"), qprof

print("STRATA_RESOLVER_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", check, resolverPath, profilerPath)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "STRATA_RESOLVER_OK") {
		t.Fatalf("strata_resolver.py 下载与双家族 profile 实测失败: err=%v\n%s", err, string(out))
	}
}

// TestS85DiskReclaimProtectsActiveStrataAndReclaimsIdle 实跑 disk_reclaim.sh 的 Python 主体：
// 1）活跃 nexus_strata_path_8000.txt 对应的 strata_models 目录绝不被误删；
// 2）已停服/空闲的百 GB 级 strata_models 目录在低盘时被回收；
// 3）NEXUS_STRATA_REPO 触发 is_strata_bucket，跳过多档位全仓累加避免误报缺盘。
func TestS85DiskReclaimProtectsActiveStrataAndReclaimsIdle(t *testing.T) {
	py := requirePythonForTest(t)
	drRaw := mustReadAsset("disk_reclaim.sh")
	startMark := "cat <<'__NEXUS_DISK_RECLAIM__' > \"$_dr_py\"\n"
	endMark := "\n__NEXUS_DISK_RECLAIM__"
	sIdx := strings.Index(drRaw, startMark)
	if sIdx < 0 {
		t.Fatal("disk_reclaim.sh 未找到起始锚点")
	}
	eIdx := strings.Index(drRaw[sIdx+len(startMark):], endMark)
	if eIdx < 0 {
		t.Fatal("disk_reclaim.sh 未找到结束锚点")
	}
	pyBody := drRaw[sIdx+len(startMark) : sIdx+len(startMark)+eIdx]

	driver := `
import os, pathlib, shutil, sys, tempfile, types
from collections import namedtuple
from unittest.mock import patch

dr_src = sys.stdin.read()
Usage = namedtuple("Usage", "total used free")

with tempfile.TemporaryDirectory() as td:
    td_p = pathlib.Path(td)
    home = td_p / "home"
    run_dir = home / ".cache" / "colab-nexus" / "run"
    strata_root = home / ".cache" / "colab-nexus" / "strata_models"
    hf_hub = home / ".cache" / "huggingface" / "hub"
    for d in (run_dir, strata_root, hf_hub):
        d.mkdir(parents=True, exist_ok=True)
        if os.name == "posix": os.chmod(d, 0o700)

    active_dir = strata_root / "active_nemochonk"
    idle_dir = strata_root / "idle_huge_qwen38"
    active_dir.mkdir(); idle_dir.mkdir()
    (active_dir / "model.gguf").write_bytes(b"A" * 1024)
    (idle_dir / "huge.gguf").write_bytes(b"B" * 2048)
    os.utime(active_dir, (1000, 1000))
    os.utime(idle_dir, (2000, 2000))
    (run_dir / "nexus_strata_path_8000.txt").write_text(str(active_dir) + "\n", encoding="utf-8")

    # 桩掉 HfApi：如果 is_strata_bucket 未跳过全仓查询，这里直接抛错报红！
    class PoisonHfApi:
        def repo_info(self, *a, **kw):
            raise AssertionError("is_strata_bucket 失效：不得对多档位 Strata 仓库做全仓体积累加")
    fake_hub = types.SimpleNamespace(HfApi=PoisonHfApi)

    # 模拟初始剩盘 10 GB（不足需求 20 GB），删掉 idle_dir 后剩盘跃升至 120 GB 满足条件。
    def fake_disk_usage(p):
        free_gb = 120 if not idle_dir.exists() else 10
        return Usage(200 * 1024**3, (200 - free_gb) * 1024**3, free_gb * 1024**3)

    # 模拟端口 8000 处于活跃监听态（仅在 Linux 有 /proc 时替换读表，其他平台 _listen_ports 为 None 默认保守活跃）
    env = {
        "HOME": str(home),
        "NEXUS_RUN_DIR": str(run_dir),
        "NEXUS_REQUIRED_DISK_GB": "20",
        "NEXUS_CURRENT_REPO": "ISTA-DASLab/New-Strata-Model",
        "NEXUS_STRATA_REPO": "ISTA-DASLab/New-Strata-Model",
        "NEXUS_STRATA_VARIANT": "IQ2_S",
        "HF_HUB_CACHE": str(hf_hub),
    }
    # 构造仅 8000 监听的假 /proc/net/tcp（端口 8000 = 0x1F40），保证 Linux 环境下 8000 精准判活、其他死端口不拦
    fake_proc = td_p / "proc"
    (fake_proc / "net").mkdir(parents=True)
    (fake_proc / "net" / "tcp").write_text("  sl  local_address rem_address   st\n   0: 0100007F:1F40 00000000:0000 0A 0\n", encoding="ascii")
    patched_src = dr_src.replace('proc_root="/proc"', f'proc_root={str(fake_proc)!r}')

    with patch.dict(sys.modules, {"huggingface_hub": fake_hub}), patch.dict(os.environ, env), \
         patch.object(shutil, "disk_usage", fake_disk_usage), patch.object(pathlib.Path, "home", staticmethod(lambda: home)):
        try:
            exec(compile(patched_src, "disk_reclaim.py", "exec"), {"__name__": "__main__"})
        except SystemExit as ex:
            assert ex.code in (None, 0), f"清盘应成功退出 0，实际退出码 {ex.code}"

    assert active_dir.exists() and (active_dir / "model.gguf").exists(), "活跃 Strata 缓存被误删！"
    assert not idle_dir.exists(), "空闲 Strata 缓存未被清盘回收！"
print("DISK_RECLAIM_STRATA_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(pyBody)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "DISK_RECLAIM_STRATA_OK") {
		t.Fatalf("disk_reclaim.sh Strata 活跃保护与清盘实测失败: err=%v\n%s", err, string(out))
	}
}

// TestS85PortCleanupNodeResetHealthProbeAndSpeedForStrata 实跑 port_cleanup.sh、node_reset.sh、
// health_probe.sh（含 Linux dash 兼容）与 model_speed_probe.py，全面验证 Strata 纳管与探测。
func TestS85PortCleanupNodeResetHealthProbeAndSpeedForStrata(t *testing.T) {
	bashBin := findBashForR29Test(t)
	py := requirePythonForTest(t)

	t.Run("port_cleanup精准清杀strata端口进程树并删登记文件", func(t *testing.T) {
		script, err := RenderPortCleanup(8000)
		if err != nil {
			t.Fatal(err)
		}
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, fn := range []string{
			"nexus_strata_path_8000.txt", "nexus_strata_profile_8000.json",
			"nexus_strata_path_8001.txt", "nexus_strata_profile_8001.json",
		} {
			if err := os.WriteFile(filepath.Join(runDir, fn), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG="` + toPOSIXPathForBash(killLog) + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  case "$*" in
    *"uid="*)
      echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
      echo "${TEST_UID} 71001 1 /opt/nexus-strata/bin/strata serve --profile /tmp/nexus_strata_profile_8000.json --host 127.0.0.1 --port 8000"
      echo "${TEST_UID} 71002 71001 /opt/nexus-strata/engine/strata-nemochonk --model /cache/m.gguf"
      echo "${TEST_UID} 72001 1 /opt/nexus-strata/bin/strata serve --port 8001"
      echo "${TEST_UID} 73001 1 sshd: root@notty"
      return 0 ;;
  esac
  return 0
}
kill() { if [ "$1" = "-0" ]; then return 1; fi; printf '%s\n' "$*" >> "$TEST_KILL_LOG"; return 0; }
fuser() { return 0; }
ss() { return 0; }
sleep() { return 0; }
` + strings.ReplaceAll(script, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil || !strings.Contains(string(out), PortGuardDoneMarker) {
			t.Fatalf("port_cleanup.sh 执行失败: %v\n%s", rErr, string(out))
		}
		klogBytes, _ := os.ReadFile(killLog)
		klog := " " + strings.ReplaceAll(string(klogBytes), "\n", " ") + " "
		for _, want := range []string{"71001", "71002"} {
			if !strings.Contains(klog, " "+want+" ") {
				t.Errorf("未清杀目标端口 Strata 进程及子进程 %s，记录:\n%s", want, string(klogBytes))
			}
		}
		for _, keep := range []string{"72001", "73001"} {
			if strings.Contains(klog, " "+keep+" ") {
				t.Errorf("误杀他口 Strata 或守护进程 %s，记录:\n%s", keep, string(klogBytes))
			}
		}
		for _, gone := range []string{"nexus_strata_path_8000.txt", "nexus_strata_profile_8000.json"} {
			if _, stErr := os.Stat(filepath.Join(runDir, gone)); stErr == nil {
				t.Errorf("未删除目标端口登记文件 %s", gone)
			}
		}
		for _, keep := range []string{"nexus_strata_path_8001.txt", "nexus_strata_profile_8001.json"} {
			if _, stErr := os.Stat(filepath.Join(runDir, keep)); stErr != nil {
				t.Errorf("误删其他端口登记文件 %s", keep)
			}
		}
	})

	t.Run("node_reset纳管strata进程与缓存清理且零awk告警", func(t *testing.T) {
		script := RenderNodeReset(false, true, false)
		tmpDir := t.TempDir()
		homeDir := filepath.Join(tmpDir, "home")
		runDir := filepath.Join(homeDir, ".cache", "colab-nexus", "run")
		strataModels := filepath.Join(homeDir, ".cache", "colab-nexus", "strata_models", "demo")
		dlTmp := filepath.Join(homeDir, ".local", "opt", "nexus-strata", "nexus-strata-dl-abc")
		for _, d := range []string{runDir, strataModels, dlTmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_strata_profile_8000.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := `set -e
export HOME="` + toPOSIXPathForBash(homeDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG="` + toPOSIXPathForBash(killLog) + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  case "$*" in
    *"uid="*)
      echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
      echo "${TEST_UID} 81001 1 /opt/nexus-strata/bin/strata serve --port 8000"
      echo "${TEST_UID} 81002 1 /opt/nexus-strata/engine/strata-engine --model a.gguf"
      return 0 ;;
  esac
  return 0
}
kill() { if [ "$1" = "-0" ]; then return 1; fi; printf '%s\n' "$*" >> "$TEST_KILL_LOG"; return 0; }
sleep() { :; }
nvidia-smi() { return 1; }
` + strings.ReplaceAll(script, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		var outBuf, errBuf strings.Builder
		cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
		if rErr := cmd.Run(); rErr != nil {
			t.Fatalf("node_reset.sh 执行失败: %v\nstdout=%s\nstderr=%s", rErr, outBuf.String(), errBuf.String())
		}
		if strings.Contains(errBuf.String(), "warning:") || strings.Contains(errBuf.String(), "escape sequence") {
			t.Fatalf("node_reset.sh 泄露 awk 告警:\n%s", errBuf.String())
		}
		klogBytes, _ := os.ReadFile(killLog)
		klog := " " + strings.ReplaceAll(string(klogBytes), "\n", " ") + " "
		for _, want := range []string{"81001", "81002"} {
			if !strings.Contains(klog, " "+want+" ") {
				t.Errorf("node_reset.sh 未终止 Strata 进程 %s，记录:\n%s", want, string(klogBytes))
			}
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".cache", "colab-nexus", "strata_models")); err == nil {
			t.Error("node_reset.sh 未清理 strata_models 缓存")
		}
		if _, err := os.Stat(dlTmp); err == nil {
			t.Error("node_reset.sh 未清理 nexus-strata-dl-* 临时下载目录")
		}
		if _, err := os.Stat(filepath.Join(runDir, "nexus_strata_profile_8000.json")); err == nil {
			t.Error("node_reset.sh 未清理 nexus_strata_* 临时文件")
		}
	})

	t.Run("health_probe识别strata进程与loaded状态及专属错误", func(t *testing.T) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("缺少 curl")
		}
		loaded := false
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if loaded {
				_, _ = fmt.Fprint(w, `{"status":"ok","model":"NemoChonk-Nano-95B","loaded":true,"service":"strata","timings":{"predicted_per_second":62.5,"prompt_per_second":420.0}}`)
			} else {
				_, _ = fmt.Fprint(w, `{"status":"ok","model":"NemoChonk-Nano-95B","loaded":false,"service":"strata"}`)
			}
		}))
		defer ts.Close()
		port, err := strconv.Atoi(strings.TrimPrefix(ts.URL, "http://127.0.0.1:"))
		if err != nil {
			t.Fatal(err)
		}
		probe, err := RenderHealthProbe(HealthProbeParams{
			Port:            port,
			HealthPath:      "/health",
			ExpectedLogFile: fmt.Sprintf("nexus_strata_%d.log", port),
			SpeedEngine:     "strata",
			SpeedModel:      "NemoChonk-Nano-95B",
		})
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "linux" {
			if dashBin, lErr := exec.LookPath("dash"); lErr == nil {
				chk := exec.Command(dashBin, "-n")
				chk.Stdin = strings.NewReader(probe)
				if out, cErr := chk.CombinedOutput(); cErr != nil {
					t.Fatalf("health_probe.sh 未通过 dash -n 校验: %v\n%s", cErr, string(out))
				}
			}
		}

		runProbe := func(isLoaded bool, fakeLog string) string {
			loaded = isLoaded
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if fakeLog != "" {
				if err := os.WriteFile(filepath.Join(runDir, fmt.Sprintf("nexus_strata_%d.log", port)), []byte(fakeLog), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			aliveLine := ""
			if fakeLog == "" {
				aliveLine = fmt.Sprintf(`echo "${TEST_UID} 91001 1 S /opt/nexus-strata/bin/strata serve --port %d"`, port)
			}
			fakeBin := filepath.Join(tmpDir, "fakebin")
			if err := os.MkdirAll(fakeBin, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			harness := `export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
export PATH="` + toPOSIXPathForBash(fakeBin) + `:$PATH"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 S bash"
  ` + aliveLine + `
  return 0
}
ss() { return 1; }
` + probe
			shBin := bashBin
			if runtime.GOOS == "linux" {
				if dashBin, lErr := exec.LookPath("dash"); lErr == nil {
					shBin = dashBin
				}
			}
			cmd := exec.Command(shBin, "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			out, rErr := cmd.CombinedOutput()
			if rErr != nil {
				t.Fatalf("health_probe.sh 执行失败: %v\n%s", rErr, string(out))
			}
			return string(out)
		}

		// 未加载完成（loaded: false）不得误报 200 就绪，同时能识别 strata 存活进程
		outUnloaded := runProbe(false, "")
		if !strings.Contains(outUnloaded, "__NEXUS_HTTP__:503") || !strings.Contains(outUnloaded, "__NEXUS_ALIVE__:1") {
			t.Fatalf("loaded:false 应降级 503 且识别 strata 存活进程，实际输出:\n%s", outUnloaded)
		}
		// 加载完成（loaded: true）报 200、模型名与 timings 速度
		outLoaded := runProbe(true, "")
		if !strings.Contains(outLoaded, "__NEXUS_HTTP__:200") || !strings.Contains(outLoaded, "__NEXUS_SERVED_MODELS__:NemoChonk-Nano-95B") {
			t.Fatalf("loaded:true 应上报 200 与模型名，实际输出:\n%s", outLoaded)
		}
		if !strings.Contains(outLoaded, "__NEXUS_SPEED__:strata_timings,62.5,420") {
			t.Fatalf("model_speed_probe.py 未识别 Strata timings 速度，实际输出:\n%s", outLoaded)
		}
		// 崩溃日志中专属 Strata 错误模式命中提取
		outErr := runProbe(false, "normal line\nerror: no host memory for experts\nGLIBC_2.39 not found\ntoo old for Strata\nchecksum mismatch\n")
		for _, wantErr := range []string{"no host memory", "GLIBC_2.39", "too old for Strata", "checksum mismatch"} {
			if !strings.Contains(outErr, wantErr) {
				t.Errorf("health_probe.sh 未提取 Strata 专属错误 %q，输出:\n%s", wantErr, outErr)
			}
		}
	})

	t.Run("model_speed_probe独立验证strata_timings与loaded_false拦截", func(t *testing.T) {
		tmp := t.TempDir()
		respFile := filepath.Join(tmp, "resp.json")
		if err := os.WriteFile(respFile, []byte(`{"model":"Qwen3.8","loaded":true,"timings":{"predicted_n":100,"predicted_ms":2000,"prompt_n":500,"prompt_ms":1000}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(py, "-X", "utf8", "-c", mustReadAsset("model_speed_probe.py"))
		cmd.Env = append(os.Environ(),
			"NEXUS_RESP_FILE="+respFile,
			"NEXUS_SPEED_ENGINE=strata",
			"NEXUS_SPEED_MODEL="+base64.StdEncoding.EncodeToString([]byte("Qwen3.8")),
			"NEXUS_SPEED_PORT=1",
		)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "__NEXUS_SPEED__:strata_timings,50,500") {
			t.Fatalf("model_speed_probe.py 计算 Strata timings 失败: err=%v\n%s", err, string(out))
		}
		unloadedFile := filepath.Join(tmp, "unloaded.json")
		if err := os.WriteFile(unloadedFile, []byte(`{"model":"Qwen3.8","loaded":false,"timings":{"predicted_per_second":99}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd2 := exec.Command(py, "-X", "utf8", "-c", mustReadAsset("model_speed_probe.py"))
		cmd2.Env = append(os.Environ(),
			"NEXUS_RESP_FILE="+unloadedFile,
			"NEXUS_SPEED_ENGINE=strata",
			"NEXUS_SPEED_MODEL="+base64.StdEncoding.EncodeToString([]byte("Qwen3.8")),
			"NEXUS_SPEED_PORT=1",
		)
		out2, err2 := cmd2.CombinedOutput()
		if err2 != nil || strings.Contains(string(out2), "__NEXUS_SERVED_MODELS__") || strings.Contains(string(out2), "__NEXUS_SPEED__") {
			t.Fatalf("loaded:false 不得上报模型清单或速度，实际 err=%v out=%s", err2, string(out2))
		}
	})
}
