package catalog

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func TestAuditYAMLIndent(t *testing.T) {
	if _, err := parseModelsYAML("\tmodels:\n", "fixture"); err == nil || !strings.Contains(err.Error(), "制表符") {
		t.Errorf("未报告制表符缩进：%v", err)
	}
}

var (
	catalogTrustAssignRe = regexp.MustCompile(`(?i)trust_remote_code\s*=\s*(?:true|1)\b`)
	catalogTrustFlagRe   = regexp.MustCompile(`--trust-remote-code\b`)
	catalogWildcardRe    = regexp.MustCompile(`\b0\.0\.0\.0\b`)
	catalogUnboundedRead = regexp.MustCompile(`await\s+file\.read\(\s*\)`)
)

// scanCatalogSecurityViolations 检查单份内置模型清单是否违反安全基线（全网卡绑定、硬编码远端代码执行、无界内存读取）。
func scanCatalogSecurityViolations(file, text string) []string {
	rules := []struct {
		name string
		re   *regexp.Regexp
	}{
		{name: "残留硬编码 trust_remote_code=True/1", re: catalogTrustAssignRe},
		{name: "残留命令行参数 --trust-remote-code", re: catalogTrustFlagRe},
		{name: "残留全网卡 0.0.0.0 绑定", re: catalogWildcardRe},
		{name: "残留无体积上限 await file.read()", re: catalogUnboundedRead},
	}
	var hits []string
	for _, r := range rules {
		if loc := r.re.FindString(text); loc != "" {
			hits = append(hits, file+" "+r.name+": "+loc)
		}
	}
	return hits
}

// TestAuditAllModelsYAMLSecurityBaseline 全量审计全部 5 份内置模型清单，确保无全网卡 0.0.0.0、无 --trust-remote-code 与无界读取。
func TestAuditAllModelsYAMLSecurityBaseline(t *testing.T) {
	files, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌模型清单失败: %v", err)
	}
	expectedFiles := []string{
		"models/llm.yaml",
		"models/llm_l4.yaml",
		"models/g4_blackwell.yaml",
		"models/strata.yaml",
		"models/basalt.yaml",
		"models/uncensored.yaml",
		"models/uncensored_l4.yaml",
		"models/image.yaml",
		"models/image_l4.yaml",
		"models/image_l4_plus.yaml",
		"models/video.yaml",
		"models/audio.yaml",
		"models/audio_l4.yaml",
		"models/audio_l4_plus.yaml",
	}
	if len(files) != len(expectedFiles) {
		t.Fatalf("预期审计 %d 份模型清单文件，实际仅加载 %d 份", len(expectedFiles), len(files))
	}
	for _, name := range expectedFiles {
		raw, ok := files[name]
		if !ok {
			t.Fatalf("缺少必需的模型清单文件 %s", name)
		}
		for _, hit := range scanCatalogSecurityViolations(name, string(raw)) {
			t.Error(hit)
		}
	}

	// 反向自检：确认审计扫描器面对四类违规样本均可真实报红而非伪绿。
	badSamples := map[string]string{
		"wildcard.yaml":  `start_command: "llama-server --host 0.0.0.0 --port {port}"`,
		"cli_trust.yaml": `start_command: "vllm serve --host 127.0.0.1 --trust-remote-code"`,
		"py_trust.yaml":  `start_command: "AutoModel(model='x', trust_remote_code=True)"`,
		"unbounded.yaml": `start_command: "data = await file.read()"`,
	}
	for name, sample := range badSamples {
		if got := scanCatalogSecurityViolations(name, sample); len(got) == 0 {
			t.Errorf("反向自检失败：扫描器未拦截违规清单样本 %s", name)
		}
	}

	cat := MustLoad()
	whisper, ok := cat.Get("model-whisper-large-v3-turbo")
	if !ok {
		t.Fatal("内置清单缺少 model-whisper-large-v3-turbo")
	}
	if !strings.Contains(whisper.Workflow.StartCommand, "127.0.0.1") || strings.Contains(whisper.Workflow.StartCommand, "file.read()") {
		t.Errorf("Whisper 清单启动命令必须收口至 127.0.0.1 且不含无界读取，实际: %s", whisper.Workflow.StartCommand)
	}

	sv, ok := cat.Get("model-funasr-sensevoice-small")
	if !ok {
		t.Fatal("内置清单缺少 model-funasr-sensevoice-small")
	}
	if !strings.Contains(sv.Workflow.StartCommand, "127.0.0.1") || !strings.Contains(sv.Workflow.StartCommand, "trust_remote_code=False") || strings.Contains(sv.Workflow.StartCommand, "file.read()") {
		t.Errorf("SenseVoice 清单启动命令未对齐 127.0.0.1 与 trust_remote_code=False，实际: %s", sv.Workflow.StartCommand)
	}
	if !slices.Contains(sv.Workflow.Packages, "modelscope") || !slices.Contains(sv.Workflow.Packages, "huggingface_hub") {
		t.Errorf("SenseVoice 依赖列表应包含 modelscope 与 huggingface_hub，实际: %v", sv.Workflow.Packages)
	}
}

// TestAudioControlsCustomVoiceValidation 验证自定义克隆与训练音色校验矩阵及边界行为。
func TestAudioControlsCustomVoiceValidation(t *testing.T) {
	// 1. SupportsCustomVoice 能力声明核验
	wantCustom := map[string]bool{
		"openbmb/VoxCPM2":                      true,
		"ResembleAI/chatterbox":                true,
		"Qwen/Qwen3-TTS-12Hz-1.7B-Base":        true,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice": true,
		"Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign": true,
		"FunAudioLLM/Fun-CosyVoice3-0.5B-2512": true,
		"IndexTeam/IndexTTS-2.5":               true,
		"OpenMOSS-Team/MOSS-TTS-v1.5":          true,
		"fishaudio/drama-3-int4":               true,
		"ACE-Music/Ace-Step1.5":                  false,
		"ACE-Step/Ace-Step1.5":                   false,
		"ACE-Music/acestep-v15-xl-turbo-diffusers": false,
		"m-a-p/YuE2-3B":                          false,
		"dots-studio/dots.tts-mf":                true,
		"Qwen/Qwen3-TTS-12Hz-0.6B-Base":          true,
		"k2-fsa/OmniVoice":                     true,
		"hexgrad/Kokoro-82M":                   false,
		"MiniMaxAI/MiniMax-Music3":             false,
		"SWivid/F5-TTS":                        false,
		"unknown/custom-model":                 false,
	}
	for model, want := range wantCustom {
		if got := BuiltinAudioControls(model).SupportsCustomVoice(); got != want {
			t.Errorf("模型 %s SupportsCustomVoice()=%v，预期 %v", model, got, want)
		}
	}

	profiles := map[string]CustomVoiceSpec{
		"我的克隆声":  {Name: "我的克隆声", Kind: "clone"},
		"专属Vox":  {Name: "专属Vox", Kind: "lora", TrainModel: "voxcpm2"},
		"专属Qwen": {Name: "专属Qwen", Kind: "lora", TrainModel: "qwen3tts"},
		"专属Omni": {Name: "专属Omni", Kind: "lora", TrainModel: "omnivoice"},
	}
	resolver := func(voice string) (CustomVoiceSpec, bool, error) {
		spec, ok := profiles[strings.TrimSpace(voice)]
		return spec, ok, nil
	}

	// 2. VoxCPM2：放行克隆与 voxcpm2 训练音色；拒绝其他系列训练音色与未知名称
	vox := BuiltinAudioControls("openbmb/VoxCPM2")
	if err := vox.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, true, false, resolver); err != nil {
		t.Fatalf("VoxCPM2 应放行克隆音色，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("专属Vox", "wav", 1.0, true, false, resolver); err != nil {
		t.Fatalf("VoxCPM2 应放行 voxcpm2 训练音色，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("专属Qwen", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "Qwen3-TTS") {
		t.Fatalf("VoxCPM2 必须拒绝 qwen3tts 训练音色并说明归属系列，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("不存在的音色", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持此音色") {
		t.Fatalf("VoxCPM2 必须拒绝未登记的未知音色，实际 err=%v", err)
	}

	// 3. Chatterbox：仅放行克隆音色，拒绝训练音色与未知名称
	chatterbox := BuiltinAudioControls("ResembleAI/chatterbox")
	if err := chatterbox.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Chatterbox 应放行克隆音色，实际 err=%v", err)
	}
	if chatterbox.AcceptsCustomVoice(profiles["专属Vox"]) {
		t.Fatal("Chatterbox 不应放行 LoRA 训练音色")
	}
	if err := chatterbox.ValidateWithCustomVoice("专属Vox", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "VoxCPM2") {
		t.Fatalf("Chatterbox 必须拒绝训练音色，实际 err=%v", err)
	}

	// 4. Qwen3-TTS CustomVoice：放行内置说话人及 qwen3tts 训练音色；拒绝克隆音色与其他系列训练音色
	qwenCV := BuiltinAudioControls("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice")
	if err := qwenCV.ValidateWithCustomVoice("vivian", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Qwen3-TTS CustomVoice 应继续放行内置说话人 vivian，实际 err=%v", err)
	}
	if err := qwenCV.ValidateWithCustomVoice("专属Qwen", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Qwen3-TTS CustomVoice 应放行 qwen3tts 训练音色，实际 err=%v", err)
	}
	if err := qwenCV.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持克隆音色") {
		t.Fatalf("Qwen3-TTS CustomVoice 必须拒绝克隆音色，实际 err=%v", err)
	}
	if err := qwenCV.ValidateWithCustomVoice("专属Vox", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "VoxCPM2") {
		t.Fatalf("Qwen3-TTS CustomVoice 必须拒绝跨系列训练音色，实际 err=%v", err)
	}

	// 5. OmniVoice / Qwen3-TTS VoiceDesign：自由描述仍放行，但若命中不匹配的训练音色必须拦截
	omni := BuiltinAudioControls("k2-fsa/OmniVoice")
	if err := omni.ValidateWithCustomVoice("清脆的播音腔", "wav", 1.2, false, false, resolver); err != nil {
		t.Fatalf("OmniVoice 应放行自由描述，实际 err=%v", err)
	}
	if err := omni.ValidateWithCustomVoice("专属Omni", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("OmniVoice 应放行 omnivoice 训练音色，实际 err=%v", err)
	}
	if err := omni.ValidateWithCustomVoice("专属Vox", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "VoxCPM2") {
		t.Fatalf("OmniVoice 必须拦截错绑的 voxcpm2 训练音色，实际 err=%v", err)
	}

	// 6. Kokoro 不支持自定义音色，即便命中 voice_profiles 也必须拒绝；但默认别名直接放行不查库
	kokoro := BuiltinAudioControls("hexgrad/Kokoro-82M")
	if err := kokoro.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持克隆音色") {
		t.Fatalf("Kokoro 必须拒绝克隆音色，实际 err=%v", err)
	}
	called := 0
	countingResolver := func(voice string) (CustomVoiceSpec, bool, error) {
		called++
		return resolver(voice)
	}
	for _, alias := range []string{"", "default", "alloy"} {
		if err := vox.ValidateWithCustomVoice(alias, "wav", 1.0, false, false, countingResolver); err != nil {
			t.Fatalf("默认音色别名 %q 应直接放行，实际 err=%v", alias, err)
		}
	}
	if called != 0 {
		t.Fatalf("默认音色别名不应触发自定义音色查询，实际调用 %d 次", called)
	}

	// 7. 查库错误原样透传；其他参数校验（如非 WAV、超界语速）在有效自定义音色下仍生效
	dbErr := errors.New("模拟查询 voice_profiles 失败")
	if err := vox.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, func(string) (CustomVoiceSpec, bool, error) {
		return CustomVoiceSpec{}, false, dbErr
	}); !errors.Is(err, dbErr) {
		t.Fatalf("自定义音色查询错误必须原样透传，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("我的克隆声", "mp3", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "WAV") {
		t.Fatalf("有效自定义音色搭配非 WAV 格式仍应拦截，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("我的克隆声", "wav", 1.5, false, false, resolver); err == nil || !strings.Contains(err.Error(), "语速") {
		t.Fatalf("VoxCPM2 有效自定义音色搭配不支持语速仍应拦截，实际 err=%v", err)
	}
}

// TestAuditCatalogWorkflowParamConsistencyAndQuantOptions 验证全部 54 款内置模型的 workflow 字段与 extracted_params 默认值一致，
// 且非预量化 AWQ 的 vLLM 仓库绝不暴露必崩的 awq 量化选项。
func TestAuditCatalogWorkflowParamConsistencyAndQuantOptions(t *testing.T) {
	cat := MustLoad()
	for _, m := range cat.All() {
		wfMap := m.Workflow.ToMap()
		lowRepo := strings.ToLower(strings.TrimSpace(m.ModelRepo))
		isPrequantAWQ := strings.Contains(lowRepo, "-awq") || strings.Contains(lowRepo, "_awq")
		for _, p := range m.ExtractedParams {
			defStr := strings.TrimSpace(fmt.Sprint(p.Default))
			if wfVal, exists := wfMap[p.Key]; exists {
				wfStr := strings.TrimSpace(fmt.Sprint(wfVal))
				if wfStr != defStr {
					t.Errorf("模型 %s 参数 %s 的 workflow 值（%q）与 extracted_params 默认值（%q）不一致", m.ID, p.Key, wfStr, defStr)
				}
			}
			if len(p.Options) > 0 && !slices.Contains(p.Options, defStr) {
				t.Errorf("模型 %s 参数 %s 的默认值 %q 不在 options %v 之中", m.ID, p.Key, defStr, p.Options)
			}
			if m.Workflow.Engine == string(EngineVLLM) && p.Key == "quantization" && !isPrequantAWQ {
				if strings.EqualFold(defStr, "awq") || slices.ContainsFunc(p.Options, func(opt string) bool {
					return strings.EqualFold(strings.TrimSpace(opt), "awq")
				}) {
					t.Errorf("非预量化 AWQ 仓库 %s（模型 %s）不得暴露 awq 量化选项，当前 options=%v", m.ModelRepo, m.ID, p.Options)
				}
			}
		}
	}
}

// TestAuditOPT6UncensoredLoRAAndMeasuredVRAMAndVideoL4Parity 固化三项跨层一致性守门：
// 1）凡 runtimes.LookupUncensoredLoRA 覆盖的内置 GGUF 配方均同时在 workflow 与 extracted_params 声明 uncensored_lora；
// 2）凡 l4_speed_label 标注实测显存数值的内置配方，实测值不得高出标称 estimated_vram_gb 逾 2.5 GiB；
// 3）video.yaml 全部 L4 视频模型补齐 l4_speed_source/l4_speed_label/vram_ledger，Gemma 4 31B 历史编号注明原生 FP8。
func TestAuditOPT6UncensoredLoRAAndMeasuredVRAMAndVideoL4Parity(t *testing.T) {
	cat := MustLoad()
	if cat.Len() != ExpectedBuiltinCount {
		t.Fatalf("内置配方总数必须维持 %d，实际 %d", ExpectedBuiltinCount, cat.Len())
	}

	// 1. 无审查 LoRA 白名单覆盖的全部内置 GGUF 配方必须同步暴露前端开关控件
	matchedLoRA := 0
	for _, m := range cat.All() {
		if m.Workflow.Engine != string(EngineLlamaServer) {
			continue
		}
		if _, supported := runtimes.LookupUncensoredLoRA(m.ModelRepo); !supported {
			continue
		}
		matchedLoRA++
		wfMap := m.Workflow.ToMap()
		if _, ok := wfMap["uncensored_lora"]; !ok {
			t.Errorf("内置 GGUF 配方 %s（仓库 %s）在 LookupUncensoredLoRA 白名单内，但 workflow 漏配 uncensored_lora", m.ID, m.ModelRepo)
		}
		foundParam := false
		for _, p := range m.ExtractedParams {
			if p.Key == "uncensored_lora" {
				foundParam = true
				if !slices.Contains(p.Options, "off") || !slices.Contains(p.Options, "on") {
					t.Errorf("配方 %s 的 uncensored_lora 控件 options 必须包含 off 与 on，实际 %v", m.ID, p.Options)
				}
			}
		}
		if !foundParam {
			t.Errorf("内置 GGUF 配方 %s（仓库 %s）具备已核验无审查 LoRA，但 extracted_params 漏暴露 uncensored_lora 控件", m.ID, m.ModelRepo)
		}
	}
	if matchedLoRA < 7 {
		t.Fatalf("预期至少核验 7 款支持无审查 LoRA 的内置 GGUF 配方，实际仅命中 %d 款", matchedLoRA)
	}

	// 2. 实测显存口径守门：l4_speed_label 中标注的显存实测数值不得超出 estimated_vram_gb 逾 2.5 GiB
	measuredVRAMRe := regexp.MustCompile(`(?:显存|峰值)\s*([0-9]+(?:\.[0-9]+)?)\s*(GiB|GB)`)
	checkedMeasured := 0
	for _, m := range cat.All() {
		label := strings.TrimSpace(m.Workflow.L4SpeedLabel)
		if label == "" {
			continue
		}
		match := measuredVRAMRe.FindStringSubmatch(label)
		if match == nil {
			continue
		}
		val, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			continue
		}
		measuredGiB := val
		if strings.EqualFold(match[2], "GB") {
			// 十进制 GB 换算为二进制 GiB（1 GB ≈ 0.93132 GiB）
			measuredGiB = val * 1e9 / (1024 * 1024 * 1024)
		}
		checkedMeasured++
		if measuredGiB-m.EstimatedVRAMGB > 2.5 {
			t.Errorf("配方 %s 实测显存（%.2f GiB，来自 %q）超出标称 estimated_vram_gb（%.2f GiB）逾 2.5 GiB",
				m.ID, measuredGiB, label, m.EstimatedVRAMGB)
		}
	}
	if checkedMeasured < 4 {
		t.Fatalf("预期至少命中 4 款含显存实测标注的配方，实际仅 %d 款", checkedMeasured)
	}

	// 3. OPT-2：video.yaml 四款 L4 视频模型必须齐备 L4 速度与显存账本元数据；g4_blackwell Gemma4 31B 须注明历史编号与原生 FP8
	for _, vid := range []string{"model-wan22-ti2v-5b", "model-kandinsky5-t2v-lite", "model-ltx-video-2b", "model-wan21-t2v-13b"} {
		m, ok := cat.Get(vid)
		if !ok {
			t.Fatalf("内置目录缺少 L4 视频模型 %s", vid)
		}
		if strings.TrimSpace(m.Workflow.L4SpeedSource) == "" || strings.TrimSpace(m.Workflow.L4SpeedLabel) == "" || strings.TrimSpace(m.Workflow.VRAMLedger) == "" {
			t.Errorf("L4 视频模型 %s 缺失 l4_speed_source/l4_speed_label/vram_ledger 元数据", vid)
		}
	}
	if gm, ok := cat.Get("model-gemma4-31b-heretic-nvfp4"); !ok || !strings.Contains(gm.Description, "保留历史编号") || !strings.Contains(gm.Description, "原生 FP8") {
		t.Errorf("model-gemma4-31b-heretic-nvfp4 描述应显式注明保留历史编号与原生 FP8")
	}
}
