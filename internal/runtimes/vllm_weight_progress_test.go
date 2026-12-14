package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

// 直接执行启动脚本携带的观察器。使用临时缓存和模拟仓库清单，无需联网和显卡。
func TestVLLMWeightProgress(t *testing.T) {
	s, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/demo", Port: 8000})
	if err != nil {
		t.Fatal(err)
	}
	start, rest, ok := strings.Cut(s, "<<'__NEXUS_WEIGHT_PROGRESS__' 2>/dev/null &\n")
	code, tail, closed := strings.Cut(rest, "\n__NEXUS_WEIGHT_PROGRESS__")
	if !ok || !closed || !strings.HasSuffix(start, `python3 -u - "$$" `) ||
		!strings.Contains(tail, "exec python3 -m vllm.entrypoints.openai.api_server") {
		t.Fatal("没有在 vLLM 启动前异步观察权重下载")
	}
	var python string
	for _, candidate := range []string{"python", "python3"} {
		if path, err := exec.LookPath(candidate); err == nil {
			python = path
			break
		}
	}
	if python == "" {
		t.Skip("需要 Python 3")
	}
	const test = `
import io, sys
from pathlib import Path
from types import SimpleNamespace as Obj
ns = {"__name__":"test"}
exec(sys.stdin.buffer.read().decode("utf-8"), ns)
sha = "a" * 40
repo = Path.cwd()
snapshot = repo / "snapshots" / sha
blobs = repo / "blobs"
snapshot.mkdir(parents=True)
blobs.mkdir()
def shard(i):
    return Obj(rfilename=f"model-{i:05}-of-00003.safetensors", size=1024, lfs=Obj(sha256=str(i)*64))
def manifest(entries):
    return ns['manifest'](Obj(sha=sha, siblings=entries))
shards = [shard(i) for i in range(1, 4)]
all_files = shards + [Obj(rfilename="config.json"), Obj(rfilename="torch/pytorch_model.bin")]
weights = manifest(all_files)
assert len(weights) == 3
# Qwen4 目标仓库同时有 33 个模型分片与额外的 edit.safetensors。
qwen = [Obj(rfilename=f"model-{i:05}-of-00033.safetensors", size=1024) for i in range(1, 34)]
aux = Obj(rfilename="edit.safetensors", size=1234)
selection = manifest([aux, *qwen])
assert len(selection) == 33, f"34 个 safetensors 文件中应有 33 个权重分片，实际 {len(selection)}"
assert {item[0] for item in selection} == {file.rfilename for file in qwen}
assert not manifest([aux, *qwen[:-1]])
assert not manifest([aux, *qwen, Obj(rfilename="model.safetensors", size=10)])
assert not manifest(shards[:2])  # 清单不全
assert not manifest(shards + [Obj(rfilename="model.safetensors", size=100)])
assert not manifest([Obj(rfilename="../outside.bin", size=1)])
assert not manifest([Obj(rfilename="model.safetensors", size=None)])
other = repo / "snapshots" / ("b" * 40)
other.mkdir()
(other / shard(3).rfilename).write_bytes(b"o"*1024)
(blobs / ("9"*64 + ".incomplete")).write_bytes(b"other")
def check():
    return ns['sample'](snapshot, blobs, weights)
assert check() == (0, False)
(snapshot / shard(1).rfilename).write_bytes(b"short")
partial = blobs / ("2"*64 + ".incomplete")
with partial.open("wb") as fh:
    fh.truncate(1024)  # Xet 预分配到完整长度，绝不能算作一个分片
assert check() == (0, True)
(snapshot / shard(1).rfilename).write_bytes(b"1"*1024)
assert check() == (1, True)
partial.unlink()
(snapshot / shard(2).rfilename).write_bytes(b"2"*1024)
assert check() == (2, False)
(snapshot / shard(3).rfilename).write_bytes(b"3"*1024)
assert check() == (3, False)

def replay(sequence, lines=(), live=True):
    changes = iter(sequence)
    output = []
    ns["sample"] = lambda *_: next(changes)
    log = io.BytesIO(("\n".join(lines)).encode())
    ns["observe"](snapshot, blobs, weights, log, lambda: live, lambda: None, output.append)
    return output
assert replay([(3,False)]) == []  # 全部命中缓存
assert replay([], live=False) == []
assert replay([(1,False), (1,True), (2,False), (2,False), (3,False)]) == [
    "[权重下载进度] files 1/3", "[权重下载进度] files 2/3", "[权重下载进度] files 3/3"]
for advanced in ["Loading safetensors checkpoint shards: 18%| 6/33", "Compiling GPU graphs: 15%",
                 "Capturing CUDA graphs", "Application startup complete",
                 "Loading checkpoint shards: 24%", "Compiling: 48%| 12/25",
                 "Compiling a graph for dynamic shape took 1.56 s", "Graph capturing finished"]:
    assert not replay([(1,True)], [advanced])

# 融合回归 1（冲突 1）：私有运行目录 NEXUS_VLLM_LOG_FILE / NEXUS_RUN_DIR 优先于 /tmp，且拒绝端口不匹配文件名。
import os
priv = repo / "priv_run"
priv.mkdir()
priv_log = priv / "nexus_vllm_8000.log"
priv_log.write_bytes(b"ok")
os.environ["NEXUS_VLLM_LOG_FILE"] = str(priv_log)
os.environ["NEXUS_RUN_DIR"] = str(priv)
assert ns["resolve_log_path"](8000) == priv_log
os.environ["NEXUS_VLLM_LOG_FILE"] = str(priv / "nexus_vllm_9999.log")
assert ns["resolve_log_path"](8000) == priv_log
os.environ.pop("NEXUS_VLLM_LOG_FILE", None)
os.environ.pop("NEXUS_RUN_DIR", None)

# 融合回归 2（隐患 A）：配置 HF_TOKEN 时复用给同一模型，未配置时返回 False。
os.environ.pop("HF_TOKEN", None)
os.environ.pop("HUGGING_FACE_HUB_TOKEN", None)
assert ns["resolve_hf_token"]() is False
os.environ["HF_TOKEN"] = "hf_fake_token_test_only"
assert ns["resolve_hf_token"]() == "hf_fake_token_test_only"
os.environ.pop("HF_TOKEN", None)

# 融合回归 3（隐患 C）：非 LFS / 镜像省略 oid 时，指向 blobs 内部的软链正常计入，越界软链仍被拦截。
snap_nolfs = repo / "snapshots" / ("c" * 40)
snap_nolfs.mkdir(parents=True)
blob_ok = blobs / "git-blob-1"
blob_ok.write_bytes(b"x" * 512)
outside = repo / "outside.bin"
outside.write_bytes(b"y" * 512)
try:
    (snap_nolfs / "model-00001-of-00002.safetensors").symlink_to(blob_ok)
    (snap_nolfs / "model-00002-of-00002.safetensors").symlink_to(outside)
    w_nolfs = [("model-00001-of-00002.safetensors", 512, None), ("model-00002-of-00002.safetensors", 512, None)]
    assert ns["sample"](snap_nolfs, blobs, w_nolfs) == (1, False)
except (OSError, NotImplementedError):
    pass
print("Qwen4 的 33 个分片、冷缓存、热缓存、旧修订、稀疏文件、阶段切换、私有日志路径与非LFS软链均通过")
`
	cmd := exec.Command(python, "-I", "-B", "-X", "utf8", "-c", test)
	cmd.Dir = t.TempDir()
	cmd.Stdin = strings.NewReader(code)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("分片下载观测异常 %v: %s", err, output)
	}
}
