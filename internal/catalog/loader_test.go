package catalog

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestLoadAll53BuiltinModelsAndInvariants(t *testing.T) {
	cat, err := Load()
	if err != nil {
		t.Fatalf("加载内嵌 %d 款模型清单失败: %v", ExpectedBuiltinCount, err)
	}
	if cat.Len() != ExpectedBuiltinCount {
		t.Fatalf("预期加载 %d 款内置模型，实际为 %d 款", ExpectedBuiltinCount, cat.Len())
	}

	// 验证五大分类精确分布（视频 11 款、音频 30 款含 24 款合成/音乐 + 6 款开源语音转写 ASR）
	wantCounts := map[string]int{
		"llm":        39,
		"uncensored": 36,
		"image":      25,
		"video":      11,
		"audio":      30,
	}
	for catName, want := range wantCounts {
		got := len(cat.ByCategory(catName))
		if got != want {
			t.Errorf("分类 %s 预期 %d 款，实际 %d 款", catName, want, got)
		}
	}

	// 验证全部 54 款均启用全模态调优且有效协议
	for _, m := range cat.All() {
		if !m.SupportsTuning {
			t.Errorf("模型 %s 未启用 supports_tuning=true", m.ID)
		}
		if !SupportsTuningProtocol(m.Protocol()) {
			t.Errorf("模型 %s 协议异常: %s", m.ID, m.Protocol())
		}
	}

	// 验证核心旗舰不变量
	qwen4, ok := cat.Get("model-qwen4-35b-a3b-uncensored")
	if !ok {
		t.Fatal("未找到 model-qwen4-35b-a3b-uncensored")
	}
	if qwen4.DefaultQuant != "bf16" || qwen4.Workflow.Quantization != "bf16" {
		t.Fatalf("Qwen4-35B-A3B-Uncensored 必须默认 bf16，实际 %s / %s", qwen4.DefaultQuant, qwen4.Workflow.Quantization)
	}

	h3, ok := cat.Get("model-minimax-h3")
	if !ok {
		t.Fatal("未找到 model-minimax-h3")
	}
	if h3.MinFrames != 124 || h3.Workflow.Frames != 124 || !h3.HasAudio {
		t.Fatalf("MiniMax-H3 帧数下限与音轨标记异常: min_frames=%d frames=%d has_audio=%v", h3.MinFrames, h3.Workflow.Frames, h3.HasAudio)
	}
	if h3.Protocol() != ProtocolVideo {
		t.Fatalf("MiniMax-H3 协议应为 openai-video，实际 %s", h3.Protocol())
	}

	music3, ok := cat.Get("model-minimax-music3")
	if !ok || music3.Protocol() != ProtocolAudio || music3.Workflow.PipelineKind != "modular_minimax_music3" {
		t.Fatalf("MiniMax-Music3 声明不完整: ok=%v spec=%+v", ok, music3)
	}

	whisperASR, ok := cat.Get("model-whisper-large-v3-turbo")
	if !ok || whisperASR.Protocol() != ProtocolAudioTranscriptions || whisperASR.DefaultGPU != "T4-16GB" {
		t.Fatalf("Whisper Large V3 Turbo 语音转写声明异常: ok=%v proto=%s spec=%+v", ok, whisperASR.Protocol(), whisperASR)
	}
	senseVoice, ok := cat.Get("model-funasr-sensevoice-small")
	if !ok || senseVoice.Protocol() != ProtocolAudioTranscriptions || senseVoice.DefaultGPU != "T4-16GB" {
		t.Fatalf("SenseVoice-Small 语音转写声明异常: ok=%v proto=%s spec=%+v", ok, senseVoice.Protocol(), senseVoice)
	}
	h3Img, ok := cat.Get("model-minimax-h3-image")
	if !ok || h3Img.Protocol() != ProtocolImage || h3Img.Workflow.PipelineKind != "modular_minimax_h3_image" || h3Img.Workflow.GatedAccess {
		t.Fatalf("MiniMax-H3-Image 声明异常: ok=%v spec=%+v", ok, h3Img)
	}
	flux3, ok := cat.Get("model-flux3-image-klein")
	if !ok || flux3.Protocol() != ProtocolImage || flux3.Workflow.PipelineKind != "comfy_flux3_klein" || !flux3.Workflow.GatedAccess {
		t.Fatalf("FLUX.3 Image Klein 声明异常: ok=%v spec=%+v", ok, flux3)
	}
	flux24b, ok := cat.Get("model-flux2-dev-4bit")
	if !ok || flux24b.Protocol() != ProtocolImage || flux24b.Workflow.GatedAccess {
		t.Fatalf("FLUX.2-dev 4-bit 免门禁声明异常: ok=%v spec=%+v", ok, flux24b)
	}
	for _, audID := range []string{
		"model-qwen3-tts-base",
		"model-cosyvoice3-0.5b",
		"model-indextts-2.5",
		"model-moss-tts-v1.5",
		"model-acestep-1.5",
		"model-yue2-3b",
		"model-drama-3-int4",
	} {
		spec, ok := cat.Get(audID)
		if !ok || spec.Protocol() != ProtocolAudio || spec.Category != CategoryAudio {
			t.Fatalf("2026 语音/音乐旗舰 %s 声明异常: ok=%v proto=%s cat=%s", audID, ok, spec.Protocol(), spec.Category)
		}
	}
	for _, asrID := range []string{"model-qwen3-asr-1.7b", "model-qwen3-asr-0.6b"} {
		spec, ok := cat.Get(asrID)
		if !ok || spec.Protocol() != ProtocolAudioTranscriptions || spec.DefaultGPU != "T4-16GB" {
			t.Fatalf("Qwen3-ASR 声明异常: id=%s ok=%v proto=%s gpu=%s", asrID, ok, spec.Protocol(), spec.DefaultGPU)
		}
	}
	if drama, ok := cat.Get("model-drama-3-int4"); !ok || drama.DefaultGPU != "A100-80GB" {
		t.Fatalf("Drama 3 INT4 默认显卡须为 A100-80GB（GPTQ-Marlin 实测约 57.9 GB），实际 %+v", drama)
	}
}

func TestSDXLTurboCatalogKeepsFP16Components(t *testing.T) {
	m, ok := MustLoad().Get("model-sdxl-turbo")
	if !ok || m.DefaultQuant != "fp16" || slices.Contains(m.Workflow.IgnorePatterns, "*.fp16.safetensors") {
		t.Fatalf("SDXL-Turbo 的默认精度与组件下载规则应保留 FP16 权重，实际精度 %q，过滤规则 %v", m.DefaultQuant, m.Workflow.IgnorePatterns)
	}
}

func TestEmbeddedYAMLFilesPureLFAndUnder500Lines(t *testing.T) {
	files, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌 YAML 清单失败: %v", err)
	}
	if len(files) != 14 {
		t.Fatalf("预期 14 份分类 YAML 文件，实际 %d", len(files))
	}
	for name, raw := range files {
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("清单 %s 含有非法 CR 字节（禁止 CRLF）", name)
		}
		lines := bytes.Count(raw, []byte("\n"))
		if lines > 500 {
			t.Errorf("清单 %s 行数 %d 超出 500 行限制", name, lines)
		}
	}
}

func TestSyncToDBIdempotentAndPreservesCustomRecipes(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "catalog_test.db")
	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("打开临时库失败: %v", err)
	}
	defer store.Close()

	cat := MustLoad()
	if err := cat.SyncToDB(ctx, store); err != nil {
		t.Fatalf("首次同步内置模型至数据库失败: %v", err)
	}

	// 插入一条用户自定义配方，验证二次同步不会覆盖或删除
	_, err = store.SQL.ExecContext(ctx, `
INSERT INTO recipes (
	id, name, category, description, builtin, default_gpu,
	estimated_vram_gb, estimated_disk_gb, model_repo, workflow_json,
	extracted_params_json, created_at, updated_at
) VALUES ('custom-test-01', '用户自建配方', 'custom', '测试', 0, 'L4', 12, 20, 'org/custom', '{}', '[]', '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z')`)
	if err != nil {
		t.Fatalf("插入自定义配方失败: %v", err)
	}

	if err := cat.SyncToDB(ctx, store); err != nil {
		t.Fatalf("二次幂等同步内置模型失败: %v", err)
	}

	var builtinCnt, customCnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipes WHERE builtin = 1`).Scan(&builtinCnt); err != nil {
		t.Fatalf("查询内置配方总数失败: %v", err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipes WHERE builtin = 0`).Scan(&customCnt); err != nil {
		t.Fatalf("查询自定义配方总数失败: %v", err)
	}
	if builtinCnt != ExpectedBuiltinCount || customCnt != 1 {
		t.Fatalf("预期内置 %d 条、自定义 1 条，实际内置 %d、自定义 %d", ExpectedBuiltinCount, builtinCnt, customCnt)
	}
}

func TestLoadFromFSNegativeRejections(t *testing.T) {
	baseEmpty := func(overrideFile, content string) fstest.MapFS {
		m := fstest.MapFS{
			"models/llm.yaml":           {Data: []byte("models:\n")},
			"models/llm_l4.yaml":        {Data: []byte("models:\n")},
			"models/g4_blackwell.yaml":  {Data: []byte("models:\n")},
			"models/strata.yaml":        {Data: []byte("models:\n")},
			"models/basalt.yaml":        {Data: []byte("models:\n")},
			"models/uncensored.yaml":    {Data: []byte("models:\n")},
			"models/uncensored_l4.yaml": {Data: []byte("models:\n")},
			"models/image.yaml":         {Data: []byte("models:\n")},
			"models/image_l4.yaml":      {Data: []byte("models:\n")},
			"models/image_l4_plus.yaml": {Data: []byte("models:\n")},
			"models/video.yaml":         {Data: []byte("models:\n")},
			"models/audio.yaml":         {Data: []byte("models:\n")},
			"models/audio_l4.yaml":      {Data: []byte("models:\n")},
			"models/audio_l4_plus.yaml": {Data: []byte("models:\n")},
		}
		m[overrideFile] = &fstest.MapFile{Data: []byte(content)}
		return m
	}

	// 反向用例 1：含 CRLF 立即拦截
	if _, err := LoadFromFS(baseEmpty("models/llm.yaml", "models:\r\n"), false); err == nil || !strings.Contains(err.Error(), "CR") {
		t.Fatalf("预期拦截 CRLF，实际 err=%v", err)
	}

	// 反向用例 2：重复模型编号立即拦截
	dupYAML := `models:
  - id: "dup-1"
    name: "模型甲"
    category: "llm"
    description: "测试"
    default_gpu: "L4"
    estimated_vram_gb: 12
    estimated_disk_gb: 20
    model_repo: "org/a"
    supports_tuning: true
    workflow:
      engine: "vllm"
      model_id: "org/a"
      port: 8000
      health_path: "/v1/models"
  - id: "dup-1"
    name: "模型乙"
    category: "llm"
    description: "测试"
    default_gpu: "L4"
    estimated_vram_gb: 12
    estimated_disk_gb: 20
    model_repo: "org/b"
    supports_tuning: true
    workflow:
      engine: "vllm"
      model_id: "org/b"
      port: 8000
      health_path: "/v1/models"
`
	if _, err := LoadFromFS(baseEmpty("models/llm.yaml", dupYAML), false); err == nil || !strings.Contains(err.Error(), "重复模型编号") {
		t.Fatalf("预期拦截重复模型编号，实际 err=%v", err)
	}

	// 反向用例 3：未开启 supports_tuning 立即拦截
	noTuneYAML := strings.Replace(dupYAML[:strings.Index(dupYAML, "  - id: \"dup-1\"\n    name: \"模型乙\"")], "supports_tuning: true", "supports_tuning: false", 1)
	if _, err := LoadFromFS(baseEmpty("models/llm.yaml", noTuneYAML), false); err == nil || !strings.Contains(err.Error(), "supports_tuning") {
		t.Fatalf("预期拦截未开启调优模型，实际 err=%v", err)
	}

	// 反向用例 4：全量内置校验拦截数量不足
	wantCountStr := strconv.Itoa(ExpectedBuiltinCount)
	if _, err := LoadFromFS(baseEmpty("models/llm.yaml", "models:\n"), true); err == nil || !strings.Contains(err.Error(), wantCountStr) {
		t.Fatalf("预期拦截内置模型总数不足 %d 款，实际 err=%v", ExpectedBuiltinCount, err)
	}
}
