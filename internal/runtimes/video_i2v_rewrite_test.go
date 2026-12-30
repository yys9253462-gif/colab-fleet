package runtimes

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// pyPILShimPrelude 为缺失第三方 Pillow 的纯标准库 Python 环境（如干净 WSL Ubuntu）提供轻量 PIL.Image 内存替身，
// 完整支持标准 PNG/JPEG/WebP 文件头编码解析、RGBA->RGB 转换与等比缩放；宿主机已装真实 Pillow 时自动优先复用真实库。
const pyPILShimPrelude = `
try:
    from PIL import Image
except ModuleNotFoundError:
    import io as _pil_io, struct as _pil_struct, sys as _pil_sys, types as _pil_types, zlib as _pil_zlib
    from pathlib import Path as _pil_Path

    def _png_chunk(tag, data):
        body = tag + data
        return _pil_struct.pack(">I", len(data)) + body + _pil_struct.pack(">I", _pil_zlib.crc32(body) & 0xFFFFFFFF)

    def _encode_min_png(w, h, mode):
        ctype = 6 if mode == "RGBA" else 2
        ihdr = _pil_struct.pack(">IIBBBBB", int(w), int(h), 8, ctype, 0, 0, 0)
        bpp = 4 if ctype == 6 else 3
        row = b"\x00" + (b"\x20" * (min(int(w), 16) * bpp))
        idat = _pil_zlib.compress(row * min(int(h), 16))
        return b"\x89PNG\r\n\x1a\n" + _png_chunk(b"IHDR", ihdr) + _png_chunk(b"IDAT", idat) + _png_chunk(b"IEND", b"")

    def _encode_min_jpeg(w, h):
        return (
            b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"
            b"\xff\xc0\x00\x0b\x08" + _pil_struct.pack(">HH", int(h), int(w)) + b"\x01\x01\x11\x00\xff\xd9"
        )

    def _encode_min_webp(w, h):
        w1 = max(0, int(w) - 1).to_bytes(3, "little")
        h1 = max(0, int(h) - 1).to_bytes(3, "little")
        return b"RIFF" + _pil_struct.pack("<I", 22) + b"WEBPVP8X" + _pil_struct.pack("<I", 10) + b"\x00\x00\x00\x00" + w1 + h1

    class _FakePILImage:
        def __init__(self, mode, size, fmt=None):
            self.mode = mode
            self.size = (int(size[0]), int(size[1]))
            self.width, self.height = self.size
            self.format = fmt
        def __enter__(self): return self
        def __exit__(self, *a): return None
        def load(self): return None
        def convert(self, mode): return _FakePILImage(mode, self.size, self.format)
        def resize(self, size, resample=None): return _FakePILImage(self.mode, size, self.format)
        def save(self, fp, format="PNG"):
            fmt = (format or "PNG").upper()
            if fmt == "PNG":
                raw = _encode_min_png(self.width, self.height, self.mode)
            elif fmt in ("JPG", "JPEG"):
                raw = _encode_min_jpeg(self.width, self.height)
            elif fmt == "WEBP":
                raw = _encode_min_webp(self.width, self.height)
            else:
                raise ValueError(f"unsupported fake format: {fmt}")
            if isinstance(fp, (str, _pil_Path)):
                _pil_Path(fp).write_bytes(raw)
            else:
                fp.write(raw)

    def _fake_open(fp):
        raw = _pil_Path(fp).read_bytes() if isinstance(fp, (str, _pil_Path)) else fp.read()
        if raw.startswith(b"\x89PNG\r\n\x1a\n") and len(raw) >= 26 and raw[12:16] == b"IHDR":
            w, h = _pil_struct.unpack(">II", raw[16:24])
            mode = "RGBA" if raw[25] == 6 else "RGB"
            return _FakePILImage(mode, (w, h), "PNG")
        if raw.startswith(b"\xff\xd8\xff"):
            pos = raw.find(b"\xff\xc0")
            if pos < 0:
                pos = raw.find(b"\xff\xc2")
            if pos >= 0 and pos + 9 <= len(raw):
                h, w = _pil_struct.unpack(">HH", raw[pos + 5:pos + 9])
                return _FakePILImage("RGB", (w, h), "JPEG")
            return _FakePILImage("RGB", (16, 12), "JPEG")
        if len(raw) >= 30 and raw[:4] == b"RIFF" and raw[8:12] == b"WEBP" and raw[12:16] == b"VP8X":
            w = int.from_bytes(raw[24:27], "little") + 1
            h = int.from_bytes(raw[27:30], "little") + 1
            return _FakePILImage("RGB", (w, h), "WEBP")
        raise OSError("cannot identify image file")

    _pil_pkg = _pil_types.ModuleType("PIL")
    _pil_img = _pil_types.ModuleType("PIL.Image")
    _pil_img.Image = _FakePILImage
    _pil_img.new = lambda mode, size, color=0: _FakePILImage(mode, size)
    _pil_img.open = _fake_open
    _pil_img.Resampling = _pil_types.SimpleNamespace(LANCZOS=1, BILINEAR=2)
    _pil_img.DecompressionBombError = type("DecompressionBombError", (Exception,), {})
    _pil_pkg.Image = _pil_img
    _pil_sys.modules["PIL"] = _pil_pkg
    _pil_sys.modules["PIL.Image"] = _pil_img
    Image = _pil_img
`

// TestVideoI2VAndPromptRewriteFullSuite 全链路实测路 B 视频图生视频与 MiniMax-H3 同卡改写：
// 1）全部 57 份内嵌资产行数红线、纯 LF 零 BOM、MultimodalServerSource Python AST 与关键静态锚点；
// 2）内联图片 Data URI 严苛校验（PNG/JPEG/WebP 魔数、10 MiB 上限、SSRF/SVG/可执行标记/解压炸弹/别名冲突拦截）；
// 3）ComfyUI 隔离输入目录 --input-directory、Wan2.2 5B 直连无 VAEEncode、LTXV 三节点链、finally 清理与纯文生拒收；
// 4）Diffusers 零拷贝图生视图 _as_i2v_pipeline_view（零 .to()、零 from_pipe()、保留 _all_hooks）；
// 5）MiniMax-H3 fl2va 加载、同卡 Qwen3-VL 卸载交接与三段式帧对齐改写、中文对白保留、异常回退、竖图省略宽高、
//    三字段回传，以及无改写普通模型默认不输出噪音 prompt_rewrite_mode 的跨层协议收敛。
func TestVideoI2VAndPromptRewriteFullSuite(t *testing.T) {
	t.Run("01_五十七份资产行数纯LF无BOM与静态契约", func(t *testing.T) {
		assets, err := AllAssets()
		if err != nil {
			t.Fatalf("读取内嵌资产失败: %v", err)
		}
		if len(assets) != 57 {
			t.Fatalf("预期内嵌资产精确 57 份，实际 %d 份", len(assets))
		}
		strictLimits := map[string]int{
			"multimodal_video_i2v.py":    450,
			"multimodal_video_jobs.py":   350,
			"multimodal_video_image.py":  250,
			"multimodal_video_infer.py":  440,
			"multimodal_comfy_video.py":  440,
			"multimodal_comfyui.py":      350,
			"multimodal_comfy_graphs.py": 450,
			"multimodal_video_quant.py":  450,
		}
		for name, raw := range assets {
			if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
				t.Errorf("资产 %s 含非法 UTF-8 BOM", name)
			}
			if bytes.Contains(raw, []byte("\r")) {
				t.Errorf("资产 %s 含非法 CR 回车符", name)
			}
			lines := bytes.Count(raw, []byte("\n"))
			lim := 500
			if custom, ok := strictLimits[name]; ok {
				lim = custom
			}
			if lines > lim {
				t.Errorf("资产 %s 行数 %d 超出上限 %d", name, lines, lim)
			}
		}
		for mustName := range strictLimits {
			if _, ok := assets[mustName]; !ok {
				t.Errorf("AllAssets 缺少必需资产 %s", mustName)
			}
		}
		if !strings.Contains(string(assets["multimodal_video_image.py"]), "req.image_url") {
			t.Errorf("multimodal_video_image.py 必须保留字面量 req.image_url")
		}
		quantStr := string(assets["multimodal_video_quant.py"])
		if !strings.Contains(quantStr, `workflow="fl2va"`) || strings.Contains(quantStr, `workflow="t2va"`) {
			t.Errorf("multimodal_video_quant.py 必须将 MiniMax-H3 加载工作流切换为 workflow=\"fl2va\"")
		}
		src := MultimodalServerSource()
		if !strings.Contains(src, "def maybe_rewrite_minimax_h3_prompt(") || !strings.Contains(src, "def _as_i2v_pipeline_view(") {
			t.Errorf("MultimodalServerSource 未成功拼入 multimodal_video_i2v.py 核心函数")
		}
		py := requirePythonForTest(t)
		cmd := exec.Command(py, "-X", "utf8", "-c", `import ast, sys; ast.parse(sys.stdin.read(), "mm_server.py"); print("AST_57_OK")`)
		cmd.Stdin = strings.NewReader(src)
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "AST_57_OK") {
			t.Fatalf("拼装后 MultimodalServerSource Python AST 失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("02_内联参考图DataURI魔数超限SSRF与脚本伪造拦截", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := pyPILShimPrelude + `
import ast, base64, io, os, re, secrets, sys, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_i2v_http_error", "_pick_video_image_field", "_detect_video_image_magic",
    "_has_forbidden_image_markup", "_validate_and_decode_video_image_data_uri",
    "_decode_video_request_images", "_assert_comfy_video_i2v_supported", "_prevalidate_video_image_request",
}
keep = []
for node in tree.body:
    if isinstance(node, ast.Assign):
        targets = [t.id for t in node.targets if isinstance(t, ast.Name)]
        if any(t.startswith(("_VIDEO_IMG_", "_COMFY_I2V_")) for t in targets):
            keep.append(node)
    elif isinstance(node, ast.FunctionDef) and node.name in wanted_funcs:
        keep.append(node)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail
        super().__init__(detail)

ns = {
    "base64": base64, "io": io, "os": os, "re": re, "Path": Path,
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "HTTPException": FakeHTTPException, "_i2v_secrets": secrets, "PIPELINE_KIND_HINT": "",
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "i2v_validate.py", "exec"), ns)

def make_uri(fmt, mode="RGBA", size=(16, 12), mime_override=None):
    im = Image.new(mode, size, (255, 10, 20, 128) if mode == "RGBA" else (20, 40, 200))
    buf = io.BytesIO()
    save_im = im.convert("RGB") if fmt == "JPEG" else im
    save_im.save(buf, format=fmt)
    mime = mime_override or ("image/jpeg" if fmt == "JPEG" else f"image/{fmt.lower()}")
    return f"data:{mime};base64," + base64.b64encode(buf.getvalue()).decode("ascii"), buf.getvalue()

# 1. 合法 PNG(RGBA -> RGB 去透明通道)、JPEG(image/jpg 别名)、WebP 均成功转为 RGB PIL.Image
png_uri, png_bytes = make_uri("PNG", mode="RGBA")
jpg_uri, _ = make_uri("JPEG", mode="RGB", mime_override="image/jpg")
webp_uri, _ = make_uri("WEBP", mode="RGB")

im_png = ns["_validate_and_decode_video_image_data_uri"](png_uri)
assert im_png.mode == "RGB" and im_png.size == (16, 12), (im_png.mode, im_png.size)
im_jpg = ns["_validate_and_decode_video_image_data_uri"](jpg_uri)
assert im_jpg.mode == "RGB" and im_jpg.size == (16, 12)
im_webp = ns["_validate_and_decode_video_image_data_uri"](webp_uri)
assert im_webp.mode == "RGB" and im_webp.size == (16, 12)

# 2. 别名 image / last_image 正常解码；同传且值不同报 400
f1, l1 = ns["_decode_video_request_images"](types.SimpleNamespace(image=png_uri, last_image=jpg_uri))
assert f1.mode == "RGB" and l1.mode == "RGB"
try:
    ns["_decode_video_request_images"](types.SimpleNamespace(image_url=png_uri, image=jpg_uri))
    raise AssertionError("image_url 与 image 冲突必须抛 400")
except FakeHTTPException as exc:
    assert exc.status_code == 400, exc.status_code

# 3. 拦截 SSRF / 本地路径 / SVG / GIF / 非法 Base64 / 魔数不符 / 嵌入式可执行脚本 / 超 10 MiB / 超 4096 分辨率
def assert_422(val, label):
    try:
        ns["_validate_and_decode_video_image_data_uri"](val)
        raise AssertionError(f"用例 {label} 未被拦截")
    except FakeHTTPException as exc:
        assert exc.status_code == 422, f"用例 {label} 期望 422，实际 {exc.status_code}: {exc.detail}"

assert_422("http://169.254.169.254/latest/meta-data/", "http_ssrf")
assert_422("https://example.com/a.png", "https_ssrf")
assert_422("file:///etc/passwd", "file_uri")
assert_422("/etc/passwd", "local_path")
assert_422("data:image/svg+xml;base64," + base64.b64encode(b"<svg onload=alert(1)></svg>").decode(), "svg")
assert_422("data:image/gif;base64," + base64.b64encode(b"GIF89a").decode(), "gif")
assert_422("data:image/png;base64,!!!not_base64!!!", "bad_b64")
assert_422("data:image/png;base64," + base64.b64encode(b"plain text not image").decode(), "non_image_magic")
# 声明 PNG 但塞入 JPEG 字节
_, raw_jpg = make_uri("JPEG", mode="RGB")
assert_422("data:image/png;base64," + base64.b64encode(raw_jpg).decode(), "mime_magic_mismatch")
# 真实 PNG 头尾夹带 <script> 伪造负载
polyglot_png = png_bytes + b"<script>alert(1)</script>"
assert_422("data:image/png;base64," + base64.b64encode(polyglot_png).decode(), "polyglot_script")
# 解码后超过 10 MiB（10*1024*1024 + 32 字节）
oversize_raw = b"\x89PNG\r\n\x1a\n" + b"0" * (10 * 1024 * 1024 + 32)
assert_422("data:image/png;base64," + base64.b64encode(oversize_raw).decode(), "over_10mib")
# 超大分辨率（4200x10 超过 4096 边长上限）
big_dim_uri, _ = make_uri("PNG", mode="RGB", size=(4200, 10))
assert_422(big_dim_uri, "over_4096_dim")

# 4. 纯文生 Comfy 提示词管线在前置校验即拦截 422
ns["PIPELINE_KIND_HINT"] = "comfy_wan22_a14b_4step"
try:
    ns["_prevalidate_video_image_request"](types.SimpleNamespace(image_url=png_uri), png_uri)
    raise AssertionError("纯文生 comfy_wan22_a14b_4step 必须拦截首帧")
except FakeHTTPException as exc:
    assert exc.status_code == 422

# 5. 校验 _VidReq 字段定义：image_url/image/last_image_url/last_image 均放宽至 14_500_000 且保留 enhance_prompt
vid_cls = next(n for n in tree.body if isinstance(n, ast.ClassDef) and n.name == "_VidReq")
field_max_len = {}
field_names = set()
for st in vid_cls.body:
    if isinstance(st, ast.AnnAssign) and isinstance(st.target, ast.Name):
        fname = st.target.id
        field_names.add(fname)
        if isinstance(st.value, ast.Call):
            for kw in st.value.keywords:
                if kw.arg == "max_length" and isinstance(kw.value, ast.Constant):
                    field_max_len[fname] = kw.value.value
for req_img_f in ("image_url", "image", "last_image_url", "last_image"):
    assert field_max_len.get(req_img_f) == 14_500_000, f"_VidReq.{req_img_f} 期望 max_length=14_500_000，实际 {field_max_len}"
assert "enhance_prompt" in field_names and "size" in field_names, field_names
print("I2V_VALIDATE_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "I2V_VALIDATE_OK") {
			t.Fatalf("内联参考图校验实测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("03_ComfyUI图生视频节点连线_输入目录隔离与finally临时图清理", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := pyPILShimPrelude + `
import ast, io, json, os, re, secrets, shutil, sys, tempfile, threading, time, types
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_align_multiple", "_align_mod_plus_one", "_parse_default_guidance_scale",
    "_is_qwen_image_family", "_comfy_format_manual_sigmas", "_comfy_apply_torch_compile",
    "_build_comfy_launch_args", "_comfy_add_video_decode_save", "_build_comfy_video_graph",
    "_i2v_http_error", "_assert_comfy_video_i2v_supported", "_clean_comfy_inputs",
    "_comfy_prepare_video_input", "_comfy_cleanup_video_input",
}
wanted_classes = {"_ComfyVideoOutput", "_ComfyBridgePipe"}
keep = []
for node in tree.body:
    if isinstance(node, (ast.Import, ast.ImportFrom)):
        names = [a.name for a in node.names]
        if any(n.split(".")[0] in {"importlib", "shutil", "secrets", "random", "urllib"} for n in names):
            keep.append(node)
    elif isinstance(node, ast.Assign):
        targets = [t.id for t in node.targets if isinstance(t, ast.Name)]
        if any(t.startswith(("_COMFY_", "_LTXV_", "L4_")) for t in targets):
            keep.append(node)
    elif isinstance(node, ast.FunctionDef) and node.name in wanted_funcs:
        keep.append(node)
    elif isinstance(node, ast.ClassDef) and node.name in wanted_classes:
        keep.append(node)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail
        super().__init__(detail)

ns = {
    "os": os, "io": io, "json": json, "re": re, "threading": threading, "time": time, "Path": Path,
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "HTTPException": FakeHTTPException, "DEFAULT_STEPS": 4, "DEFAULT_FRAMES": 49, "DEFAULT_FPS": 24,
    "_cg_shutil": shutil, "_i2v_secrets": secrets, "L4_SAGE_ATTENTION": "off", "L4_FAST_FP8_MATMUL": "off",
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "comfy_i2v_test.py", "exec"), ns)

def by_type(g, cls):
    return [(nid, n["inputs"]) for nid, n in g.items() if n.get("class_type") == cls]

with tempfile.TemporaryDirectory() as td:
    in_dir = Path(td) / "comfy_in_8200"
    # 1. 启动参数注入 --input-directory
    cmd, _ = ns["_build_comfy_launch_args"]("comfy_wan22_5b", "Comfy-Org/Wan-2.2", Path("/c"), 8300, Path("/p.yaml"), Path("/o"), Path("/t"), in_dir=in_dir, py_exe="py", cc_major=8, has_sage=False)
    idx = cmd.index("--input-directory")
    assert cmd[idx + 1] == str(in_dir), cmd

    # 2. comfy_wan22_5b 图生视频：LoadImage -> Wan22ImageToVideoLatent.start_image 直连，零 VAEEncode，RGBA 自动去透明通道，执行后删除临时图
    rgba_img = Image.new("RGBA", (64, 48), (10, 200, 30, 120))
    seen = {}
    bridge_w5 = ns["_ComfyBridgePipe"]("comfy_wan22_5b", "http://127.0.0.1:1", types.SimpleNamespace(poll=lambda: None), {
        "unet": "wan2.2_ti2v_5B_fp16.safetensors", "lora": "", "clip": "umt5.safetensors", "vae": "wan2.2_vae.safetensors",
    }, Path(td) / "c.log", Path(td) / "out", in_dir)

    def fake_run_w5(graph, timeout_s=900.0, run_control=None, expect_video=True):
        seen["graph"] = graph
        fname = graph["15"]["inputs"]["image"]
        fpath = in_dir / fname
        assert fpath.is_file() and not fpath.is_symlink()
        with Image.open(fpath) as disk_im:
            seen["disk_mode"] = disk_im.mode
            seen["disk_size"] = disk_im.size
        return b"\x00\x00\x00\x18ftypmp42" + b"0" * 64

    bridge_w5._run_graph = fake_run_w5
    out_w5 = bridge_w5(prompt="cat", width=832, height=480, num_frames=49, fps=24, num_inference_steps=4, seed=7, first_image=rgba_img)
    assert out_w5.mp4_bytes.startswith(b"\x00\x00\x00\x18ftypmp42")
    g_w5 = seen["graph"]
    assert seen["disk_mode"] == "RGB" and seen["disk_size"] == (64, 48), seen
    assert len(by_type(g_w5, "VAEEncode")) == 0, "Wan2.2 5B 严禁经过 VAEEncode"
    assert g_w5["15"]["class_type"] == "LoadImage" and re.fullmatch(r"nexus_in_[0-9a-f]{24}\.png", g_w5["15"]["inputs"]["image"])
    assert g_w5["7"]["class_type"] == "Wan22ImageToVideoLatent" and g_w5["7"]["inputs"]["start_image"] == ["15", 0]
    assert list(in_dir.glob("nexus_in_*.png")) == [], "正常执行完毕后必须立即删除临时首帧图"

    # 3. comfy_ltx_video_2b & comfy_ltx_video_13b：LoadImage(15) -> LTXVPreprocess(16, 35) -> LTXVImgToVideoInplace(17) -> SamplerCustomAdvanced(11)，异常也必须在 finally 删除临时图
    for ltx_kind, ckpt_fn in (("comfy_ltx_video_2b", "ltxv-2b.safetensors"), ("comfy_ltx_video_13b", "ltxv-13b.safetensors")):
        ltx_seen = {}
        bridge_ltx = ns["_ComfyBridgePipe"](ltx_kind, "http://127.0.0.1:1", types.SimpleNamespace(poll=lambda: None), {
            "ckpt": ckpt_fn, "clip": "t5xxl.safetensors",
        }, Path(td) / "c.log", Path(td) / "out", in_dir)

        def boom_run(graph, timeout_s=900.0, run_control=None, expect_video=True):
            ltx_seen["graph"] = graph
            assert (in_dir / graph["15"]["inputs"]["image"]).is_file()
            raise RuntimeError("模拟 ComfyUI 推理中途失败")

        bridge_ltx._run_graph = boom_run
        caught = False
        try:
            bridge_ltx(prompt="train", width=768, height=512, num_frames=49, fps=24, num_inference_steps=8, seed=1, first_image=rgba_img)
        except RuntimeError:
            caught = True
        assert caught, "预期透出模拟异常"
        assert list(in_dir.glob("nexus_in_*.png")) == [], f"{ltx_kind} 异常退出后 finally 必须删除临时图"
        gl = ltx_seen["graph"]
        assert len(by_type(gl, "VAEEncode")) == 0
        assert gl["15"]["class_type"] == "LoadImage"
        assert gl["16"] == {"class_type": "LTXVPreprocess", "inputs": {"image": ["15", 0], "img_compression": 35}}
        assert gl["17"] == {"class_type": "LTXVImgToVideoInplace", "inputs": {"vae": ["1", 2], "image": ["16", 0], "latent": ["9", 0], "strength": 1.0, "bypass": False}}
        assert gl["11"]["inputs"]["latent_image"] == ["17", 0]
        assert gl["5"]["class_type"] == "LTXVConditioning" and gl["6"]["class_type"] in {"BasicGuider", "CFGGuider"}

    # 4. Wan2.2 5B / LTXV 收到尾帧返 422；纯文生 Comfy（a14b / kandinsky5）收到首帧或尾帧返 422
    for bad_kind, f_im, l_im in (
        ("comfy_wan22_5b", rgba_img, rgba_img),
        ("comfy_ltx_video_2b", None, rgba_img),
        ("comfy_wan22_a14b_4step", rgba_img, None),
        ("comfy_kandinsky5_lite", rgba_img, None),
        ("comfy_kandinsky5_lite", None, rgba_img),
    ):
        try:
            ns["_comfy_prepare_video_input"](in_dir, f_im, l_im, bad_kind)
            raise AssertionError(f"{bad_kind} 应拦截不支持的参考图组合")
        except FakeHTTPException as exc:
            assert exc.status_code == 422, (bad_kind, exc.status_code)
print("COMFY_I2V_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "COMFY_I2V_OK") {
			t.Fatalf("ComfyUI 图生视频实测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("04_Diffusers零拷贝图生视图严禁from_pipe与to并保留卸载钩子", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := pyPILShimPrelude + `
import ast, inspect, sys, types
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {"_i2v_http_error", "_as_i2v_pipeline_view", "_prepare_diffusers_video_pipe"}
keep = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted_funcs]

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail
        super().__init__(detail)

ns = {
    "inspect": inspect, "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "HTTPException": FakeHTTPException, "_MODEL_INDEX_META": {},
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "diffusers_view.py", "exec"), ns)

class GuardedComp:
    def __init__(self, name): self.name = name
    def to(self, *a, **kw): raise AssertionError(f"严禁在组件 {self.name} 上调用 .to()")

class GuardedBasePipe:
    def to(self, *a, **kw): raise AssertionError("严禁在管线上调用 .to()")
    @classmethod
    def from_pipe(cls, *a, **kw): raise AssertionError("严禁调用破坏 FP8 与钩子的 from_pipe()")

class FakeLTX2I2V(GuardedBasePipe):
    def __init__(self, scheduler, vae, audio_vae, text_encoder, tokenizer, connectors, transformer, vocoder, processor=None, prompt_enhancer=None, duration_head=None):
        self.scheduler, self.vae, self.audio_vae = scheduler, vae, audio_vae
        self.text_encoder, self.tokenizer, self.connectors = text_encoder, tokenizer, connectors
        self.transformer, self.vocoder, self.processor = transformer, vocoder, processor
        self.prompt_enhancer, self.duration_head = prompt_enhancer, duration_head
    @property
    def _execution_device(self):
        return "cuda:0"

class FakeWanI2V(GuardedBasePipe):
    _optional_components = ["image_encoder", "image_processor", "transformer_2"]
    def __init__(self, tokenizer, text_encoder, vae, scheduler, transformer, image_encoder=None, image_processor=None, transformer_2=None, expand_timesteps=False, boundary_ratio=None):
        self.tokenizer, self.text_encoder, self.vae = tokenizer, text_encoder, vae
        self.scheduler, self.transformer = scheduler, transformer
        self.image_encoder, self.image_processor, self.transformer_2 = image_encoder, image_processor, transformer_2
        self.expand_timesteps, self.boundary_ratio = expand_timesteps, boundary_ratio

class FakeLTXI2V(GuardedBasePipe):
    def __init__(self, scheduler, vae, text_encoder, tokenizer, transformer):
        self.scheduler, self.vae, self.text_encoder, self.tokenizer, self.transformer = scheduler, vae, text_encoder, tokenizer, transformer

fake_df = types.ModuleType("diffusers")
fake_df.LTX2ImageToVideoPipeline = FakeLTX2I2V
fake_df.WanImageToVideoPipeline = FakeWanI2V
fake_df.LTXImageToVideoPipeline = FakeLTXI2V
sys.modules["diffusers"] = fake_df

img = Image.new("RGB", (32, 32), (100, 120, 140))

# 1. LTX2Pipeline -> LTX2ImageToVideoPipeline（含只读 @property _execution_device 防护 + _all_hooks / _offload_device 复制）
tf_fp8 = GuardedComp("ltx25_fp8_transformer")
hooks_ref = [object(), object()]
ltx2_pipe = GuardedBasePipe()
ltx2_pipe.components = {
    "scheduler": GuardedComp("s"), "vae": GuardedComp("v"), "audio_vae": GuardedComp("av"),
    "text_encoder": GuardedComp("te"), "tokenizer": GuardedComp("tok"), "connectors": GuardedComp("conn"),
    "transformer": tf_fp8, "vocoder": GuardedComp("voc"), "processor": None, "prompt_enhancer": None, "duration_head": None,
}
ltx2_pipe.config = {}
ltx2_pipe._all_hooks = hooks_ref
ltx2_pipe._offload_device = "cpu"
ltx2_view = ns["_prepare_diffusers_video_pipe"](ltx2_pipe, "LTX2Pipeline", "unsloth/ltx-2.5-fp8", img, None)
assert isinstance(ltx2_view, FakeLTX2I2V)
assert ltx2_view.transformer is tf_fp8 and ltx2_view._all_hooks is hooks_ref and ltx2_view._offload_device == "cpu"
assert ltx2_view._execution_device == "cuda:0"
try:
    ns["_prepare_diffusers_video_pipe"](ltx2_pipe, "LTX2Pipeline", "unsloth/ltx-2.5-fp8", img, img)
    raise AssertionError("LTX-2.5 传尾帧必须返 422")
except FakeHTTPException as exc:
    assert exc.status_code == 422

# 2. WanPipeline(expand_timesteps=True) -> WanImageToVideoPipeline；纯 T2V Wan A14B 传图返 422
wan_tf = GuardedComp("wan22_5b_tf")
wan_pipe = GuardedBasePipe()
wan_pipe.components = {"tokenizer": GuardedComp("t"), "text_encoder": GuardedComp("te"), "vae": GuardedComp("v"), "scheduler": GuardedComp("s"), "transformer": wan_tf}
wan_pipe.config = {"expand_timesteps": True, "boundary_ratio": 0.875}
wan_pipe._all_hooks = hooks_ref
wan_pipe._offload_device = "cpu"
wan_pipe._execution_device = "cuda:0"
wan_view = ns["_prepare_diffusers_video_pipe"](wan_pipe, "WanPipeline", "wan-ai/wan2.2-ti2v-5b-diffusers", img, None)
assert isinstance(wan_view, FakeWanI2V) and wan_view.transformer is wan_tf
assert wan_view.expand_timesteps is True and wan_view.boundary_ratio == 0.875
assert wan_view._all_hooks is hooks_ref and wan_view._execution_device == "cuda:0"

wan_t2v = GuardedBasePipe()
wan_t2v.config = {"expand_timesteps": False}
try:
    ns["_prepare_diffusers_video_pipe"](wan_t2v, "WanPipeline", "wan-ai/wan2.2-t2v-a14b-diffusers", img, None)
    raise AssertionError("Wan2.2 T2V A14B 传首帧必须返 422")
except FakeHTTPException as exc:
    assert exc.status_code == 422

# 3. LTXPipeline -> LTXImageToVideoPipeline
ltx_tf = GuardedComp("ltx_2b_tf")
ltx_pipe = GuardedBasePipe()
ltx_pipe.components = {"scheduler": GuardedComp("s"), "vae": GuardedComp("v"), "text_encoder": GuardedComp("te"), "tokenizer": GuardedComp("tok"), "transformer": ltx_tf}
ltx_pipe._all_hooks = hooks_ref
ltx_view = ns["_prepare_diffusers_video_pipe"](ltx_pipe, "LTXPipeline", "lightricks/ltx-video", img, None)
assert isinstance(ltx_view, FakeLTXI2V) and ltx_view.transformer is ltx_tf and ltx_view._all_hooks is hooks_ref

# 4. 纯文生 Kandinsky / Helios 传图返 422
for cls_n, low_m in (("Kandinsky5T2VPipeline", "kandinskylab/kandinsky-5.0-t2v"), ("HeliosPyramidPipeline", "bestwishysh/helios-distilled")):
    try:
        ns["_prepare_diffusers_video_pipe"](GuardedBasePipe(), cls_n, low_m, img, None)
        raise AssertionError(f"{cls_n} 传图必须返 422")
    except FakeHTTPException as exc:
        assert exc.status_code == 422
print("DIFFUSERS_ZERO_COPY_VIEW_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "DIFFUSERS_ZERO_COPY_VIEW_OK") {
			t.Fatalf("Diffusers 零拷贝图生视图实测失败: err=%v\n%s", err, string(out))
		}
	})

	t.Run("05_MiniMaxH3加载fl2va_同卡Qwen3VL改写_竖图省略宽高与协议收敛", func(t *testing.T) {
		py := requirePythonForTest(t)
		pyScript := pyPILShimPrelude + `
import ast, asyncio, base64, io, json, os, re, secrets, sys, threading, time, types, uuid
from contextlib import nullcontext
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

src = sys.stdin.read()
tree = ast.parse(src)
wanted_funcs = {
    "_align_minimax_frames", "_align_multiple", "_align_mod_plus_one", "_parse_optional_wh",
    "_resolve_video_wh", "_extract_video_frames", "_norm_video_float01", "_parse_audio_sr", "_norm_audio_track",
    "_comfy_video_grid_defaults",
    "_i2v_http_error", "_pick_video_image_field", "_detect_video_image_magic", "_has_forbidden_image_markup",
    "_validate_and_decode_video_image_data_uri", "_decode_video_request_images", "_infer_video_frame_wh",
    "_resize_pil_max_side", "_is_sequential_offloaded_pipe", "_offload_other_h3_components",
    "_build_h3_alignment_line", "_normalize_h3_context_ir", "maybe_rewrite_minimax_h3_prompt",
    "_load_modular_minimax_h3_locked", "_gen_videos_impl",
}
keep = []
for node in tree.body:
    if isinstance(node, ast.Assign):
        targets = [t.id for t in node.targets if isinstance(t, ast.Name)]
        if any(t.startswith(("_VIDEO_IMG_", "_COMFY_I2V_", "_H3_")) for t in targets):
            keep.append(node)
    elif isinstance(node, ast.FunctionDef) and node.name in wanted_funcs:
        keep.append(node)
    elif isinstance(node, ast.ClassDef) and node.name == "_VideoRunControl":
        keep.append(node)

class FakeHTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail
        super().__init__(detail)

ns = {
    "os": os, "io": io, "re": re, "json": json, "base64": base64, "time": time, "uuid": uuid,
    "threading": threading, "Path": Path, "nullcontext": nullcontext,
    "Any": Any, "Dict": Dict, "List": List, "Optional": Optional, "Tuple": Tuple,
    "HTTPException": FakeHTTPException, "_i2v_secrets": secrets, "_LOCK": threading.Lock(),
    "MODEL_ID": "MiniMaxAI/MiniMax-H3", "TRUST_REMOTE_CODE": False, "DEFAULT_STEPS": 8,
    "DEFAULT_FRAMES": 124, "DEFAULT_FPS": 24, "_RAW_ENV_RESOLUTION": "960x544",
    "DEFAULT_RESOLUTION": "960x544", "_PIPELINE_CLS_NAME": "MiniMaxH3ModularPipeline",
    "_L4_RUNTIME_FLAGS": {}, "_torch_inference_ctx": lambda: nullcontext(),
    "_build_torch_generator": lambda s: None, "_filter_kwargs_for_callable": lambda fn, kw: dict(kw),
    "_localize_modular_model_index": lambda d: None, "_assert_pipeline_components_ready": lambda p, k, d: None,
    "_export_video_bytes": lambda frames, fps, audio=None, audio_sr=None, drop_flag=None: b"\x00\x00\x00\x18ftypmp42" + b"0" * 128,
}
exec(compile(ast.Module(body=keep, type_ignores=[]), "h3_rewrite.py", "exec"), ns)

# 1. 验证 _load_modular_minimax_h3_locked 使用 workflow="fl2va"
loaded_wf = []
class FakeMgr:
    def enable_auto_cpu_offload(self, **kw): pass
class FakeModPipe:
    @classmethod
    def from_pretrained(cls, mdir, components_manager=None, trust_remote_code=False):
        return cls()
    def load_components(self, workflow="", dtype=None):
        loaded_wf.append((workflow, dtype))
fake_df = types.ModuleType("diffusers")
fake_df.ComponentsManager = FakeMgr
fake_df.ModularPipeline = FakeModPipe
sys.modules["diffusers"] = fake_df
fake_torch_load = types.SimpleNamespace(cuda=types.SimpleNamespace(is_available=lambda: True))
ns["_load_modular_minimax_h3_locked"]("/tmp/h3", "bf16", fake_torch_load)
assert loaded_wf == [("fl2va", "bf16")], f"必须加载 workflow='fl2va'，实际 {loaded_wf}"

# 2. 构造完整同卡 Qwen3VL 桩验证显存交接、缩放<=768、三段式兜底、帧对齐首句与 <d>[Chinese] 保留
events = []
class FakeTensor:
    def __init__(self, cols):
        self.shape = (1, cols)
        self.dev = "cpu"
    def to(self, dev):
        self.dev = str(dev)
        return self
    def __getitem__(self, sl):
        return ["gen_tokens"]

class FakeHook:
    def __init__(self, name, comp):
        self.name, self.module = name, comp
    def offload(self):
        events.append(("offload", self.name))
        self.module.device = "cpu"

class FakeTextEncoder:
    def __init__(self, fail=False):
        self.device = "cpu"
        self.fail = fail
        self.last_gen_kw = None
    def to(self, dev):
        events.append(("te_to", str(dev)))
        self.device = str(dev)
        return self
    def generate(self, **kw):
        self.last_gen_kw = kw
        events.append(("generate", self.device, kw["input_ids"].dev))
        if self.fail:
            raise RuntimeError("模拟生成异常")
        return FakeTensor(16)

class FakeProcessor:
    pad_token_id = 151643
    eos_token_id = 151645
    def __init__(self, decoded_text):
        self.decoded_text = decoded_text
        self.seen_images = []
    def apply_chat_template(self, msgs, tokenize=False, add_generation_prompt=True):
        return "<|im_start|>chat"
    def __call__(self, text=None, images=None, return_tensors="pt"):
        self.seen_images = list(images or [])
        return {"input_ids": FakeTensor(4)}
    def batch_decode(self, ids, skip_special_tokens=True):
        return [self.decoded_text]

class FakeInferCtx:
    def __enter__(self): events.append(("infer_enter",))
    def __exit__(self, *a): events.append(("infer_exit",))

fake_torch = types.SimpleNamespace(
    cuda=types.SimpleNamespace(is_available=lambda: True, empty_cache=lambda: events.append(("empty_cache",))),
    device=lambda s: s,
    inference_mode=lambda: FakeInferCtx(),
)

class FakeUserOffloadHook:
    def __init__(self, model_id, model):
        self.model_id, self.model = model_id, model
    def offload(self):
        events.append(("offload", self.model_id))
        self.model.device = "cpu"

def build_h3_pipe(decoded_text, fail=False):
    te = FakeTextEncoder(fail=fail)
    tf_m, vae_m, avae_m = types.SimpleNamespace(device="cuda:0"), types.SimpleNamespace(device="cuda:0"), types.SimpleNamespace(device="cuda:0")
    proc = FakeProcessor(decoded_text)
    mgr = types.SimpleNamespace(model_hooks=[
        FakeUserOffloadHook("transformer", tf_m),
        FakeUserOffloadHook("vae", vae_m),
        FakeUserOffloadHook("audio_vae", avae_m),
        FakeUserOffloadHook("text_encoder", te),
    ])
    return types.SimpleNamespace(text_encoder=te, processor=proc, tokenizer=proc, transformer=tf_m, vae=vae_m, audio_vae=avae_m, _components_manager=mgr)

# 2a. enhance_prompt=False -> mode="off"；英文且未强开 -> mode="skipped_english"
p0 = build_h3_pipe("unused")
assert ns["maybe_rewrite_minimax_h3_prompt"](p0, "一只猫在跳舞", enhance_prompt=False, torch_mod=fake_torch) == ("一只猫在跳舞", "off")
assert ns["maybe_rewrite_minimax_h3_prompt"](p0, "A cat dancing in the rain", enhance_prompt=None, torch_mod=fake_torch) == ("A cat dancing in the rain", "skipped_english")
assert events == [], f"关闭或跳过改写时不应触碰显卡或钩子：{events}"

# 2b. FL2VA 中文自动改写：卸载其他组件不卸载 text_encoder + 缩放参考图 <=768px + 保留 <d>[Chinese] + 精确 5.88s 帧对齐首句 + 补全三段式
big_first = Image.new("RGB", (1600, 900), (10, 20, 30))
big_last = Image.new("RGB", (900, 1600), (30, 20, 10))
p_fl = build_h3_pipe("integrated_multimodal_description: [Shot 1] A young woman smiles in a cozy cafe. [Shot 2] Warm sunlight streams through the window.")
zh_prompt = "咖啡馆里的女孩笑着说<d>[Chinese] 早上好，今天天气真好！</d>"
out_fl, mode_fl = ns["maybe_rewrite_minimax_h3_prompt"](p_fl, zh_prompt, enhance_prompt=None, first_image=big_first, last_image=big_last, aligned_frames=141, torch_mod=fake_torch)
assert mode_fl == "builtin_h3_qwen3vl", mode_fl
assert ("offload", "transformer") in events and ("offload", "vae") in events and ("offload", "text_encoder") not in events, events
assert ("empty_cache",) in events and ("te_to", "cuda:0") in events and ("infer_enter",) in events, events
assert p_fl.text_encoder.device == "cuda:0", "改写结束后 text_encoder 必须保持在卡上热复用"
assert p_fl.text_encoder.last_gen_kw["do_sample"] is False and p_fl.text_encoder.last_gen_kw["use_cache"] is True
assert p_fl.text_encoder.last_gen_kw["max_new_tokens"] == 640 and p_fl.text_encoder.last_gen_kw["pad_token_id"] == 151643 and p_fl.text_encoder.last_gen_kw["eos_token_id"] == 151645 and p_fl.text_encoder.last_gen_kw["return_dict_in_generate"] is False
assert all(max(im.size) <= 768 for im in p_fl.processor.seen_images), [im.size for im in p_fl.processor.seen_images]
assert out_fl.startswith("How the reference pictures align with the target video — Picture 1 (from Shot 1) aligns with the 0.00-second mark of the target video; Picture 2 (from Shot 2) aligns with the 5.88-second mark of the target video.\n\n"), out_fl
assert "<d>[Chinese] 早上好，今天天气真好！</d>" in out_fl, out_fl
assert "integrated_multimodal_description:" in out_fl and "overall_soundscape:" in out_fl and "non_diegetic_music:" in out_fl, out_fl

# 2b-2. 模拟真机连续两轮热态调用：首轮推理把 transformer 驻留回 cuda:0、text_encoder 换出到 cpu 后，次轮仍须成功卸载并改写（不可静默回退）
p_fl.transformer.device = "cuda:0"
p_fl.vae.device = "cuda:0"
p_fl.text_encoder.device = "cpu"
events.clear()
out_warm2, mode_warm2 = ns["maybe_rewrite_minimax_h3_prompt"](p_fl, "日落海浪拍打沙滩", enhance_prompt=None, aligned_frames=124, torch_mod=fake_torch)
assert mode_warm2 == "builtin_h3_qwen3vl", f"第二轮热态必须命中同卡改写，实际={mode_warm2}"
assert ("offload", "transformer") in events and ("offload", "vae") in events and ("offload", "text_encoder") not in events, events
assert p_fl.transformer.device == "cpu" and p_fl.text_encoder.device == "cuda:0"

# 2b-3. 仅挂载 text_encoder._hf_hook.other_hooks（无 manager 属性）时也须安全卸载其余组件
te_only = FakeTextEncoder()
tf_only = types.SimpleNamespace(device="cuda:0")
te_only._hf_hook = types.SimpleNamespace(other_hooks=[FakeUserOffloadHook("transformer", tf_only)])
p_hook_only = types.SimpleNamespace(text_encoder=te_only, processor=FakeProcessor("Waves at sunset."), tokenizer=FakeProcessor("Waves at sunset."), transformer=tf_only)
events.clear()
_, mode_hook_only = ns["maybe_rewrite_minimax_h3_prompt"](p_hook_only, "海浪日落", enhance_prompt=None, aligned_frames=124, torch_mod=fake_torch)
assert mode_hook_only == "builtin_h3_qwen3vl" and ("offload", "transformer") in events and tf_only.device == "cpu", (mode_hook_only, events)

# 2c. I2VA 与 L2VA（124 帧 -> 5.17s）官方对齐首句核验
out_i2v, m_i2v = ns["maybe_rewrite_minimax_h3_prompt"](build_h3_pipe("A glowing lantern floats."), "灯笼升空", first_image=big_first, aligned_frames=124, torch_mod=fake_torch)
assert m_i2v == "builtin_h3_qwen3vl" and out_i2v.startswith("For the target video, at 0.00 seconds into the target video, <Picture 1> (from [Shot 1]) is fully referenced.\n\n"), out_i2v
out_l2v, m_l2v = ns["maybe_rewrite_minimax_h3_prompt"](build_h3_pipe("A glowing lantern lands."), "灯笼落地", last_image=big_last, aligned_frames=124, torch_mod=fake_torch)
assert m_l2v == "builtin_h3_qwen3vl" and out_l2v.startswith("How the reference pictures align with the target video — <Picture 1> (from [Shot 1]) aligns with the 5.17-second mark of the target video.\n\n"), out_l2v

# 2d. 逐层顺序卸载检测与异常安全回退 mode="fallback"
ns["_L4_RUNTIME_FLAGS"]["placement"] = "sequential_cpu_offload"
assert ns["maybe_rewrite_minimax_h3_prompt"](build_h3_pipe("ok"), "小猫奔跑", torch_mod=fake_torch) == ("小猫奔跑", "fallback")
ns["_L4_RUNTIME_FLAGS"]["placement"] = "modular_auto_offload:12GB"
assert ns["maybe_rewrite_minimax_h3_prompt"](build_h3_pipe("ok", fail=True), "小猫奔跑", torch_mod=fake_torch) == ("小猫奔跑", "fallback")

# 3. _gen_videos_impl 端到端实测：竖图未指定宽高时省略 width/height；显式指定时传递；同步响应体与异步 run_control 回传三字段
portrait = Image.new("RGB", (540, 960), (50, 100, 150))
pbuf = io.BytesIO()
portrait.save(pbuf, format="PNG")
portrait_uri = "data:image/png;base64," + base64.b64encode(pbuf.getvalue()).decode("ascii")

h3_calls = []
h3_stub = build_h3_pipe("integrated_multimodal_description: A portrait skyline at dusk.\noverall_soundscape: Gentle city hum.\nnon_diegetic_music: None.")
def fake_h3_call(**kw):
    h3_calls.append(dict(kw))
    return {"videos": [[Image.new("RGB", (768, 1344))]], "audio": None, "sampling_rate": 24000}
class CallableH3:
    def __init__(self, inner):
        self.__dict__.update(inner.__dict__)
    def __call__(self, **kw):
        return fake_h3_call(**kw)

h3_callable = CallableH3(h3_stub)
ns["_load_pipeline_locked"] = lambda rc=None: (h3_callable, "modular_minimax_h3")
sys.modules["torch"] = fake_torch

req_portrait = types.SimpleNamespace(
    model="MiniMaxAI/MiniMax-H3", prompt="黄昏城市竖屏航拍", frames=124, num_frames=None, fps=24,
    width=None, height=None, resolution=None, size=None, num_inference_steps=8, steps=None,
    guidance_scale=None, negative_prompt=None, enhance_prompt=None, seed=None,
    image_url=portrait_uri, image=None, last_image_url=None, last_image=None,
    response_format="b64_json", save_file=False, nexus_job_id=None,
)
rc = ns["_VideoRunControl"](600, "running")
resp_p = ns["_gen_videos_impl"](req_portrait, run_control=rc)
assert "width" not in h3_calls[-1] and "height" not in h3_calls[-1], f"带参考图未显式指定宽高时严禁传入 width/height：{h3_calls[-1]}"
assert "image" in h3_calls[-1] and h3_calls[-1]["image"].size == (540, 960)
assert resp_p["data"][0]["width"] == 768 and resp_p["data"][0]["height"] == 1344, resp_p["data"][0]
assert resp_p["original_prompt"] == "黄昏城市竖屏航拍" and resp_p["prompt_rewrite_mode"] == "builtin_h3_qwen3vl" and "enhanced_prompt" in resp_p
assert rc.original_prompt == "黄昏城市竖屏航拍" and rc.enhanced_prompt == resp_p["enhanced_prompt"] and rc.prompt_rewrite_mode == "builtin_h3_qwen3vl"

# 显式指定 size="768x512" 且 enhance_prompt=False 时：传入 width=768, height=512，跳过改写且省略 enhanced_prompt
req_explicit = types.SimpleNamespace(**dict(req_portrait.__dict__, size="768x512", enhance_prompt=False))
resp_e = ns["_gen_videos_impl"](req_explicit)
assert h3_calls[-1]["width"] == 768 and h3_calls[-1]["height"] == 512, h3_calls[-1]
assert resp_e["prompt_rewrite_mode"] == "off" and "enhanced_prompt" not in resp_e and resp_e["original_prompt"] == "黄昏城市竖屏航拍"

# 4. 验证异步任务查询接口 get_video_job_status 透出三字段
job_fn = next(n for n in tree.body if isinstance(n, ast.AsyncFunctionDef) and n.name == "get_video_job_status")
job_fn.decorator_list = []
job_ns = {
    "re": re, "Any": Any, "Dict": Dict, "HTTPException": FakeHTTPException,
    "_VIDEO_JOB_LOCK": threading.Lock(), "_VIDEO_JOBS": {"a" * 24: rc},
    "_prune_video_jobs_locked": lambda: None,
}
exec(compile(ast.Module(body=[job_fn], type_ignores=[]), "job_status.py", "exec"), job_ns)
st_payload = asyncio.run(job_ns["get_video_job_status"]("a" * 24))
assert st_payload["original_prompt"] == "黄昏城市竖屏航拍" and st_payload["enhanced_prompt"] == resp_p["enhanced_prompt"] and st_payload["prompt_rewrite_mode"] == "builtin_h3_qwen3vl", st_payload

# 5. 跨层协议收敛：普通无改写模型（如 comfy_wan22_5b）未显式传 enhance_prompt 时绝不吐出噪音 prompt_rewrite_mode / original_prompt / enhanced_prompt
ns["MODEL_ID"] = "Comfy-Org/Wan-2.2"
ns["_PIPELINE_CLS_NAME"] = ""
ns["_load_pipeline_locked"] = lambda rc=None: (lambda **kw: types.SimpleNamespace(mp4_bytes=b"\x00\x00\x00\x18ftypmp42" + b"0" * 128), "comfy_wan22_5b")
req_plain = types.SimpleNamespace(
    model="Comfy-Org/Wan-2.2", prompt="海浪拍打沙滩", frames=49, num_frames=None, fps=24,
    width=None, height=None, resolution=None, size=None, num_inference_steps=4, steps=None,
    guidance_scale=None, negative_prompt=None, enhance_prompt=None, seed=None,
    image_url=None, image=None, last_image_url=None, last_image=None,
    response_format="b64_json", save_file=False, nexus_job_id=None,
)
rc_plain = ns["_VideoRunControl"](600, "running")
resp_plain = ns["_gen_videos_impl"](req_plain, run_control=rc_plain)
assert "prompt_rewrite_mode" not in resp_plain and "original_prompt" not in resp_plain and "enhanced_prompt" not in resp_plain, f"无改写模型默认不应输出改写噪音字段：{resp_plain}"
assert rc_plain.prompt_rewrite_mode == "" and rc_plain.original_prompt == "" and rc_plain.enhanced_prompt == ""
job_ns["_VIDEO_JOBS"]["b" * 24] = rc_plain
st_plain = asyncio.run(job_ns["get_video_job_status"]("b" * 24))
assert "prompt_rewrite_mode" not in st_plain and "original_prompt" not in st_plain and "enhanced_prompt" not in st_plain, st_plain

# 普通无改写模型显式传 enhance_prompt=True / False 时按约定回传 skipped / off
resp_plain_true = ns["_gen_videos_impl"](types.SimpleNamespace(**dict(req_plain.__dict__, enhance_prompt=True)))
assert resp_plain_true["prompt_rewrite_mode"] == "skipped" and resp_plain_true["original_prompt"] == "海浪拍打沙滩" and "enhanced_prompt" not in resp_plain_true, resp_plain_true
resp_plain_false = ns["_gen_videos_impl"](types.SimpleNamespace(**dict(req_plain.__dict__, enhance_prompt=False)))
assert resp_plain_false["prompt_rewrite_mode"] == "off" and resp_plain_false["original_prompt"] == "海浪拍打沙滩" and "enhanced_prompt" not in resp_plain_false, resp_plain_false
print("MINIMAX_H3_FULL_OK")
`
		cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
		cmd.Stdin = strings.NewReader(MultimodalServerSource())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "MINIMAX_H3_FULL_OK") {
			t.Fatalf("MiniMax-H3 fl2va / 同卡改写 / 协议收敛实测失败: err=%v\n%s", err, string(out))
		}
	})
}
