package catalog

import (
	"math"
	"strings"
	"testing"
	"testing/fstest"
)

// TestS85StrataBuiltinCatalogFourFlagships 验证首批 4 款免门禁 Strata 王牌配方的全部元数据、
// 协议推导、默认健康路径、实测/估算速度口径以及 ToMap 透传一致性。
func TestS85StrataBuiltinCatalogFourFlagships(t *testing.T) {
	if ExpectedBuiltinCount != 144 {
		t.Fatalf("ExpectedBuiltinCount 应升级为 144，实际=%d", ExpectedBuiltinCount)
	}
	if got := ResolveProtocol(string(CategoryLLM), string(EngineStrata)); got != ProtocolChat {
		t.Fatalf("EngineStrata 协议推导应为 %s，实际=%s", ProtocolChat, got)
	}
	cat := MustLoad()
	if cat.Len() != 144 {
		t.Fatalf("内置目录总数应为 144，实际=%d", cat.Len())
	}

	type wantStrata struct {
		cat        Category
		gpu        string
		paramsB    float64
		vram       float64
		disk       float64
		family     string
		variant    string
		repo       string
		companion  string
		minRAM     float64
		lowRAM     float64
		compDisk   float64
		tableDisk  float64
		ctxSize    int
		kvType     string
		lowMode    string
		specMode   string
		speedSrc   string
		licenseSub string
	}
	wants := map[string]wantStrata{
		"model-nemochonk-nano-95b-strata": {
			cat: CategoryLLM, gpu: "L4-24GB", paramsB: 95.2, vram: 20.4, disk: 39,
			family: "nemochonk", variant: "GSQ-RCO-IQ2_S",
			repo: "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF", companion: "strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata",
			minRAM: 34, lowRAM: 28, compDisk: 1.5, tableDisk: 0,
			ctxSize: 32768, kvType: "q8_0", lowMode: "auto", specMode: "off",
			speedSrc: "measured", licenseSub: "Mistral 5 Ecosystem Open-Weight License",
		},
		"model-nemochonk-nano-95b-uncensored-strata": {
			cat: CategoryUncensored, gpu: "L4-24GB", paramsB: 95.2, vram: 20.4, disk: 43,
			family: "nemochonk", variant: "Compact",
			repo: "Kujirachan/NemoChonk-Nano-95B-A7B-Preview-CHiPS-Abliterated-Strata", companion: "",
			minRAM: 38, lowRAM: 31, compDisk: 0, tableDisk: 0,
			ctxSize: 32768, kvType: "q8_0", lowMode: "auto", specMode: "off",
			speedSrc: "estimated", licenseSub: "Mistral 5 Ecosystem Open-Weight License",
		},
		"model-qwen38-flash-next-125b-strata": {
			cat: CategoryLLM, gpu: "A100-40GB", paramsB: 125.0, vram: 34.0, disk: 78,
			family: "qwen38", variant: "IQ2_XS",
			repo: "ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF", companion: "",
			minRAM: 46, lowRAM: 28, compDisk: 7.5, tableDisk: 28.8,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "measured", licenseSub: "Qwen Community License 1.0",
		},
		"model-qwen38-flash-next-125b-uncensored-strata": {
			cat: CategoryUncensored, gpu: "A100-40GB", paramsB: 125.0, vram: 34.0, disk: 78,
			family: "qwen38", variant: "IQ2_XS",
			repo: "SC117/Qwen3.8-Flash-Next-GSQ-RCO-abliterated-GGUF", companion: "",
			minRAM: 46, lowRAM: 28, compDisk: 0.8, tableDisk: 28.8,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "estimated", licenseSub: "Qwen Community License 1.0",
		},
		"model-hy41-flash-155b-strata": {
			cat: CategoryLLM, gpu: "A100-40GB", paramsB: 155.5, vram: 35.0, disk: 128,
			family: "hy4", variant: "IQ2_CH",
			repo: "AngelSlim/Hy4.1-flash-GGUF", companion: "strata-engine/Hy4.1-Flash-Strata",
			minRAM: 64, lowRAM: 34, compDisk: 1.0, tableDisk: 63.4,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "measured", licenseSub: "Tencent Hunyuan Community License",
		},
		"model-hy41-flash-155b-uncensored-strata": {
			cat: CategoryUncensored, gpu: "A100-40GB", paramsB: 155.5, vram: 35.0, disk: 128,
			family: "hy4", variant: "IQ2_CH",
			repo: "Kujirachan/Hy4.1-flash-CHiPS-Abliterated-GGUF", companion: "strata-engine/Hy4.1-Flash-Strata",
			minRAM: 64, lowRAM: 34, compDisk: 1.0, tableDisk: 63.4,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "estimated", licenseSub: "Tencent Hunyuan Community License",
		},
		"model-ling-32-air-104b-strata": {
			cat: CategoryLLM, gpu: "A100-40GB", paramsB: 104.0, vram: 34.5, disk: 125,
			family: "ling32", variant: "SQ-96",
			repo: "strata-engine/Ling-3.2-Air-Strata", companion: "",
			minRAM: 56, lowRAM: 34, compDisk: 1.0, tableDisk: 0,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "measured", licenseSub: "MIT",
		},
		"model-deepseek-v41-flash-763b-strata": {
			cat: CategoryLLM, gpu: "G4-Blackwell-96GB", paramsB: 763.2, vram: 86.0, disk: 158,
			family: "dsv41", variant: "GSQ-RCO-IQ1_S",
			repo: "ISTA-DASLab/DeepSeek-V4.1-Flash-1214-GSQ-RCO-GGUF", companion: "",
			minRAM: 145, lowRAM: 135, compDisk: 8.5, tableDisk: 103.0,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "measured", licenseSub: "MIT",
		},
		"model-deepseek-v41-flash-763b-uncensored-strata": {
			cat: CategoryUncensored, gpu: "G4-Blackwell-96GB", paramsB: 763.2, vram: 86.0, disk: 158,
			family: "dsv41", variant: "GSQ-RCO-IQ1_M",
			repo: "AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF", companion: "",
			minRAM: 150, lowRAM: 140, compDisk: 0, tableDisk: 103.0,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "dspark",
			speedSrc: "measured", licenseSub: "MIT",
		},
		"model-qwen4-35b-a3b-strata": {
			cat: CategoryLLM, gpu: "L4-24GB", paramsB: 35.0, vram: 20.4, disk: 54,
			family: "q4_lite", variant: "UD-Q6_K",
			repo: "unsloth/Qwen4-35B-A3B-GGUF", companion: "",
			minRAM: 34, lowRAM: 24, compDisk: 0, tableDisk: 0,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "estimated", licenseSub: "Apache-2.0",
		},
		"model-qwen4-35b-a3b-uncensored-strata": {
			cat: CategoryUncensored, gpu: "L4-24GB", paramsB: 35.0, vram: 20.4, disk: 54,
			family: "q4_lite", variant: "UD-Q6_K",
			repo: "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF", companion: "",
			minRAM: 34, lowRAM: 24, compDisk: 0, tableDisk: 0,
			ctxSize: 32768, kvType: "int8", lowMode: "auto", specMode: "auto",
			speedSrc: "measured", licenseSub: "Apache-2.0",
		},
	}

	for id, want := range wants {
		m, ok := cat.Get(id)
		if !ok {
			t.Fatalf("内置目录缺少 Strata 模型 %s", id)
		}
		if m.Category != want.cat || m.DefaultGPU != want.gpu || m.ModelRepo != want.repo || m.Workflow.Engine != string(EngineStrata) {
			t.Errorf("%s 基础元数据异常: cat=%q gpu=%q repo=%q engine=%q", id, m.Category, m.DefaultGPU, m.ModelRepo, m.Workflow.Engine)
		}
		if math.Abs(m.ParamsB-want.paramsB) > 1e-6 || math.Abs(m.EstimatedVRAMGB-want.vram) > 1e-6 || math.Abs(m.EstimatedDiskGB-want.disk) > 1e-6 {
			t.Errorf("%s 资源标称异常: params=%.1f vram=%.1f disk=%.1f", id, m.ParamsB, m.EstimatedVRAMGB, m.EstimatedDiskGB)
		}
		wf := m.Workflow
		if wf.StrataFamily != want.family || wf.StrataVariant != want.variant || wf.CompanionRepo != want.companion ||
			math.Abs(wf.MinRAMGB-want.minRAM) > 1e-6 || math.Abs(wf.LowRAMMinGB-want.lowRAM) > 1e-6 ||
			math.Abs(wf.CompanionDiskGB-want.compDisk) > 1e-6 || math.Abs(wf.TableDiskGB-want.tableDisk) > 1e-6 ||
			wf.CtxSize != want.ctxSize || wf.KVCacheType != want.kvType || wf.LowRAMMode != want.lowMode || wf.SpecMode != want.specMode {
			t.Errorf("%s 工作流字段不符预期: %+v", id, wf)
		}
		if wf.HealthPath != "/health" || wf.L4SpeedSource != want.speedSrc || !strings.Contains(m.LicenseName, want.licenseSub) {
			t.Errorf("%s 健康路径/速度口径/许可证不符: health=%q src=%q lic=%q", id, wf.HealthPath, wf.L4SpeedSource, m.LicenseName)
		}
		if wf.GatedAccess {
			t.Errorf("%s 首批四款均为免门禁模型，不应标 gated_access=true", id)
		}
		if want.speedSrc == "measured" {
			if !strings.Contains(wf.L4SpeedLabel, "真机实测") {
				t.Errorf("%s 标注 measured 应在速度标签注明真机实测与显卡，实际=%q", id, wf.L4SpeedLabel)
			}
		} else if strings.Contains(wf.L4SpeedLabel, "实测") {
			t.Errorf("非真机实测模型 %s 严禁在速度标签虚标实测: %q", id, wf.L4SpeedLabel)
		}
		wfMap := wf.ToMap()
		for _, k := range []string{"strata_family", "strata_variant", "min_ram_gb", "low_ram_min_gb", "low_ram_mode"} {
			if _, exists := wfMap[k]; !exists {
				t.Errorf("%s WorkflowSpec.ToMap 缺少键 %q", id, k)
			}
		}
	}
}

// TestS85StrataYAMLDefaultHealthPathAndGuardRejections 反向验证 Strata YAML 解析默认健康路径、
// 非法家族/内存/磁盘红线以及禁止 T4-16GB 默认卡拦截。
func TestS85StrataYAMLDefaultHealthPathAndGuardRejections(t *testing.T) {
	yamlSrc := `models:
  - id: "test-strata-default-health"
    name: "测试 Strata"
    category: "llm"
    description: "测试默认健康路径"
    default_gpu: "L4-24GB"
    estimated_vram_gb: 20.0
    estimated_disk_gb: 40
    model_repo: "org/test-strata"
    supports_tuning: true
    workflow:
      engine: "strata"
      model_id: "org/test-strata"
      port: 8000
      strata_family: "nemochonk"
      strata_variant: "IQ2_S"
      min_ram_gb: 34
      low_ram_min_gb: 28
      low_ram_mode: "auto"
`
	parsed, err := parseModelsYAML(yamlSrc, "test_strata.yaml")
	if err != nil || len(parsed) != 1 {
		t.Fatalf("解析合法 Strata YAML 失败: err=%v parsed=%+v", err, parsed)
	}
	if parsed[0].Workflow.HealthPath != "/health" {
		t.Fatalf("EngineStrata 缺省 health_path 应自动补全为 /health，实际=%q", parsed[0].Workflow.HealthPath)
	}

	// 启动期反向拦截测试集
	badSpecs := []struct {
		name    string
		spec    ModelSpec
		wantErr string
	}{
		{
			name: "禁止T4默认卡",
			spec: ModelSpec{
				ID: "bad-strata-t4", DefaultGPU: "T4-16GB", EstimatedVRAMGB: 12.0, EstimatedDiskGB: 40,
				Workflow: WorkflowSpec{Engine: string(EngineStrata), StrataFamily: "nemochonk", StrataVariant: "IQ2_S", MinRAMGB: 34, LowRAMMinGB: 28},
			},
			wantErr: "T4-16GB",
		},
		{
			name: "常规内存超出默认卡L4安全红线",
			spec: ModelSpec{
				ID: "bad-strata-ram", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 20.0, EstimatedDiskGB: 40,
				Workflow: WorkflowSpec{Engine: string(EngineStrata), StrataFamily: "qwen38", StrataVariant: "IQ2_XS", MinRAMGB: 46, LowRAMMinGB: 28, LowRAMMode: "auto"},
			},
			wantErr: "超出默认卡",
		},
		{
			name: "低内存下限高于常规内存",
			spec: ModelSpec{
				ID: "bad-strata-low-gt-min", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 20.0, EstimatedDiskGB: 40,
				Workflow: WorkflowSpec{Engine: string(EngineStrata), StrataFamily: "nemochonk", StrataVariant: "IQ2_S", MinRAMGB: 30, LowRAMMinGB: 35},
			},
			wantErr: "内存红线字段非法",
		},
		{
			name: "磁盘超出默认卡上限",
			spec: ModelSpec{
				ID: "bad-strata-disk", DefaultGPU: "A100-40GB", EstimatedVRAMGB: 34.0, EstimatedDiskGB: 210,
				Workflow: WorkflowSpec{Engine: string(EngineStrata), StrataFamily: "qwen38", StrataVariant: "IQ2_XS", MinRAMGB: 46, LowRAMMinGB: 28},
			},
			wantErr: "可用磁盘上限",
		},
	}
	for _, tc := range badSpecs {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBuiltinModelGPUAndVRAM(tc.spec)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("预期拦截包含 %q，实际 err=%v", tc.wantErr, err)
			}
		})
	}

	// 非法 strata_family 必须被 LoadFromFS 拒绝
	badFamilyFS := fstest.MapFS{
		"models/llm.yaml":           {Data: []byte("models:\n")},
		"models/llm_l4.yaml":        {Data: []byte("models:\n")},
		"models/g4_blackwell.yaml":  {Data: []byte("models:\n")},
		"models/strata.yaml":        {Data: []byte(strings.Replace(yamlSrc, `strata_family: "nemochonk"`, `strata_family: "deepseek_unknown"`, 1))},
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
	if _, err := LoadFromFS(badFamilyFS, false); err == nil || !strings.Contains(err.Error(), "strata_family") {
		t.Fatalf("非法 strata_family 必须被拒，实际 err=%v", err)
	}
}
