package catalog

import (
	"bytes"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// TestS92Qwen4UD35StrataAndBasaltCatalogFull141 验证方案 3（L4 + G4 双旗舰大满贯）的目录、导购与引擎解析不变量：
// 1. 144 款内置配方精确分类分布、14 份模型清单 <= 495 行纯 LF 无 BOM、5 份导购清单 <= 500 行纯 LF 无 BOM；
// 2. 2 款原地升级（UD v3.5 + MTP）与 5 款新增（L4 无审查 UD v3.5、Strata q4_lite×2、Basalt×2）全字段核验；
// 3. EngineBasalt 协议推导、默认健康路径 /health、ToMap 键透传以及首推配额上限。
func TestS92Qwen4UD35StrataAndBasaltCatalogFull141(t *testing.T) {
	if ExpectedBuiltinCount != 144 {
		t.Fatalf("ExpectedBuiltinCount 应为 144，实际=%d", ExpectedBuiltinCount)
	}
	if got := ResolveProtocol(string(CategoryLLM), string(EngineBasalt)); got != ProtocolChat {
		t.Fatalf("EngineBasalt 协议推导应为 %s，实际=%s", ProtocolChat, got)
	}
	if got := ResolveProtocol(string(CategoryUncensored), string(EngineBasalt)); got != ProtocolChat {
		t.Fatalf("EngineBasalt 无审查分类协议推导应为 %s，实际=%s", ProtocolChat, got)
	}

	cat, err := Load()
	if err != nil {
		t.Fatalf("加载 144 款内置模型清单失败: %v", err)
	}
	if cat.Len() != 144 {
		t.Fatalf("内置模型总数应为 144，实际=%d", cat.Len())
	}

	// 1. 校验五大分类精确计数
	wantCat := map[Category]int{
		CategoryLLM:        40,
		CategoryUncensored: 38,
		CategoryImage:      25,
		CategoryVideo:      11,
		CategoryAudio:      30,
	}
	for c, want := range wantCat {
		if got := len(cat.ByCategory(string(c))); got != want {
			t.Errorf("分类 %s 预期 %d 款，实际 %d 款", c, want, got)
		}
	}

	// 2. 校验 14 份模型清单（纯 LF、零 BOM、<= 495 行）与 5 份导购清单（纯 LF、零 BOM、<= 500 行）
	modelFiles, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌模型清单失败: %v", err)
	}
	if len(modelFiles) != 14 {
		t.Fatalf("预期 14 份内嵌模型清单，实际 %d 份", len(modelFiles))
	}
	for name, raw := range modelFiles {
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("模型清单 %s 含非法 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("模型清单 %s 含非法 CR 回车符", name)
		}
		if lines := countGuidanceLines(raw); lines > 495 {
			t.Errorf("模型清单 %s 行数 %d 超出 495 行硬上限", name, lines)
		}
	}

	guideFiles, err := EmbeddedGuidanceFiles()
	if err != nil {
		t.Fatalf("读取内嵌导购清单失败: %v", err)
	}
	if len(guideFiles) != 5 {
		t.Fatalf("预期 5 份内嵌导购清单，实际 %d 份", len(guideFiles))
	}
	for name, raw := range guideFiles {
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("导购清单 %s 含非法 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("导购清单 %s 含非法 CR 回车符", name)
		}
		if lines := countGuidanceLines(raw); lines > 500 {
			t.Errorf("导购清单 %s 行数 %d 超出 500 行硬上限", name, lines)
		}
	}

	// 校验首推配额红线：全站 <= 35、llm <= 9、uncensored <= 9
	flagshipTotal := 0
	flagshipByCat := map[Category]int{}
	for _, m := range cat.All() {
		if m.Guide == nil {
			t.Fatalf("模型 %s 缺失选型导购", m.ID)
		}
		if m.Guide.Tier == GuideTierFlagship {
			flagshipTotal++
			flagshipByCat[m.Category]++
		}
	}
	if flagshipTotal > 35 || flagshipByCat[CategoryLLM] > 9 || flagshipByCat[CategoryUncensored] > 9 {
		t.Fatalf("导购首推配额越线：全站=%d(上限35) llm=%d(上限9) uncensored=%d(上限9)",
			flagshipTotal, flagshipByCat[CategoryLLM], flagshipByCat[CategoryUncensored])
	}

	// 3. 逐项核验 2 款原地升级 + 1 款 L4 无审查 UD v3.5 配方
	findParam := func(m ModelSpec, key string) (ParamSpec, bool) {
		for _, p := range m.ExtractedParams {
			if p.Key == key {
				return p, true
			}
		}
		return ParamSpec{}, false
	}

	type wantLlamaQwen4 struct {
		cat      Category
		repo     string
		gpu      string
		quant    string
		vram     float64
		disk     float64
		ctx      int
		nCPUMoE  string
		parSlots string
		options  []string
	}
	llamaChecks := map[string]wantLlamaQwen4{
		"model-qwen4-35b-a3b-l4-gguf": {
			cat: CategoryLLM, repo: "unsloth/Qwen4-35B-A3B-GGUF", gpu: "L4-24GB",
			quant: "UD-Q3_K_XL", vram: 19.6, disk: 33, ctx: 32768,
			nCPUMoE: "auto", parSlots: "1",
			options: []string{"UD-Q3_K_XL", "UD-Q4_K_XL", "UD-Q6_K", "UD-Q8_K_XL", "IQ4_XS", "UD-Q2_K_XL"},
		},
		"model-qwen4-35b-a3b-gguf": {
			cat: CategoryLLM, repo: "unsloth/Qwen4-35B-A3B-GGUF", gpu: "A100-40GB",
			quant: "UD-Q4_K_XL", vram: 25.2, disk: 37, ctx: 32768,
			options: []string{"UD-Q4_K_XL", "UD-Q6_K", "UD-Q8_K_XL", "UD-Q3_K_XL", "Q4_K_M", "IQ4_XS"},
		},
		"model-qwen4-35b-a3b-uncensored-l4-ud35": {
			cat: CategoryUncensored, repo: "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF", gpu: "L4-24GB",
			quant: "UD-Q3_K_XL", vram: 19.6, disk: 33, ctx: 32768,
			nCPUMoE: "auto", parSlots: "1",
			options: []string{"UD-Q3_K_XL", "UD-Q4_K_XL", "UD-Q6_K", "UD-Q8_K_XL", "UD-Q2_K_XL"},
		},
	}
	for id, w := range llamaChecks {
		m, ok := cat.Get(id)
		if !ok {
			t.Fatalf("缺少配方 %s", id)
		}
		if m.Category != w.cat || m.ModelRepo != w.repo || m.DefaultGPU != w.gpu ||
			m.DefaultQuant != w.quant || m.Workflow.QuantTag != w.quant ||
			m.Workflow.Engine != string(EngineLlamaServer) || m.LicenseName != "Apache-2.0" ||
			math.Abs(m.EstimatedVRAMGB-w.vram) > 1e-6 || math.Abs(m.EstimatedDiskGB-w.disk) > 1e-6 ||
			m.Workflow.CtxSize != w.ctx || m.Workflow.KVCacheType != "q8_0_q4_0" ||
			m.Workflow.SpecMode != "mtp" || m.Workflow.SpecDraftNMax != 2 {
			t.Errorf("%s 核心字段不符预期: gpu=%q quant=%q/%q vram=%.1f disk=%.1f ctx=%d kv=%q spec=%q/%d",
				id, m.DefaultGPU, m.DefaultQuant, m.Workflow.QuantTag, m.EstimatedVRAMGB, m.EstimatedDiskGB,
				m.Workflow.CtxSize, m.Workflow.KVCacheType, m.Workflow.SpecMode, m.Workflow.SpecDraftNMax)
		}
		if w.nCPUMoE != "" && m.Workflow.NCPUMoE != w.nCPUMoE {
			t.Errorf("%s 预期 n_cpu_moe=%q，实际=%q", id, w.nCPUMoE, m.Workflow.NCPUMoE)
		}
		if w.parSlots != "" && m.Workflow.ParallelSlots != w.parSlots {
			t.Errorf("%s 预期 parallel_slots=%q，实际=%q", id, w.parSlots, m.Workflow.ParallelSlots)
		}
		p, ok := findParam(m, "quant_tag")
		if !ok || !slices.Equal(p.Options, w.options) || p.Default != w.quant {
			t.Errorf("%s quant_tag 选项不符: default=%v options=%v want=%v", id, p.Default, p.Options, w.options)
		}
	}

	// 4. 核验 2 款新增 Strata q4_lite 配方
	strataWantOpts := []string{"UD-Q6_K", "UD-Q8_K_XL", "UD-Q4_K_XL", "UD-Q3_K_XL"}
	for _, sc := range []struct {
		id   string
		cat  Category
		repo string
	}{
		{"model-qwen4-35b-a3b-strata", CategoryLLM, "unsloth/Qwen4-35B-A3B-GGUF"},
		{"model-qwen4-35b-a3b-uncensored-strata", CategoryUncensored, "SC117/Qwen4-35B-A3B-abliterated-UD-GGUF"},
	} {
		m, ok := cat.Get(sc.id)
		if !ok {
			t.Fatalf("缺少 Strata q4_lite 配方 %s", sc.id)
		}
		if m.Category != sc.cat || m.ModelRepo != sc.repo || m.DefaultGPU != "L4-24GB" ||
			m.Workflow.Engine != string(EngineStrata) || m.Workflow.StrataFamily != "q4_lite" ||
			m.Workflow.StrataVariant != "UD-Q6_K" || m.DefaultQuant != "UD-Q6_K" ||
			math.Abs(m.EstimatedVRAMGB-20.4) > 1e-6 || math.Abs(m.EstimatedDiskGB-54) > 1e-6 ||
			m.Workflow.MinRAMGB != 34 || m.Workflow.LowRAMMinGB != 24 || m.Workflow.LowRAMMode != "auto" ||
			m.Workflow.CtxSize != 32768 || m.Workflow.KVCacheType != "int8" || m.Workflow.SpecMode != "auto" ||
			m.Workflow.HealthPath != "/health" || m.LicenseName != "Apache-2.0" {
			t.Errorf("%s Strata q4_lite 配置偏差: %+v", sc.id, m.Workflow)
		}
		p, ok := findParam(m, "strata_variant")
		if !ok || p.Default != "UD-Q6_K" || !slices.Equal(p.Options, strataWantOpts) {
			t.Errorf("%s strata_variant 参数偏差: %+v", sc.id, p)
		}
	}

	// 5. 核验 2 款新增 Basalt 配方与 ToMap 透传
	for _, bc := range []struct {
		id   string
		cat  Category
		repo string
	}{
		{"model-qwen4-35b-a3b-basalt", CategoryLLM, "jesdga/Qwen4-35B-A3B-Basalt"},
		{"model-qwen4-35b-a3b-uncensored-basalt", CategoryUncensored, "SC117/Qwen4-35B-A3B-abliterated-Basalt"},
	} {
		m, ok := cat.Get(bc.id)
		if !ok {
			t.Fatalf("缺少 Basalt 配方 %s", bc.id)
		}
		if m.Category != bc.cat || m.ModelRepo != bc.repo || m.DefaultGPU != "G4-Blackwell-96GB" ||
			m.DefaultQuant != "nvfp4" || m.Workflow.Engine != string(EngineBasalt) ||
			m.Workflow.BasaltVariant != "NVFP4" || m.Workflow.BasaltDrafter != "dflash2" ||
			m.Workflow.BasaltPleIO != "ram" || m.Workflow.CtxSize != 131072 ||
			m.Workflow.KVCacheType != "int8" || m.Workflow.VisionMode != "off" ||
			m.Workflow.ParallelSlots != "4" || m.Workflow.HealthPath != "/health" ||
			math.Abs(m.EstimatedVRAMGB-36.0) > 1e-6 || math.Abs(m.EstimatedDiskGB-36) > 1e-6 ||
			m.Protocol() != ProtocolChat || m.LicenseName != "Apache-2.0" {
			t.Errorf("%s Basalt 配置偏差: default_gpu=%q quant=%q wf=%+v", bc.id, m.DefaultGPU, m.DefaultQuant, m.Workflow)
		}
		p, ok := findParam(m, "basalt_variant")
		if !ok || p.Default != "NVFP4" || !slices.Equal(p.Options, []string{"NVFP4", "MXFP8"}) {
			t.Errorf("%s basalt_variant 参数选项偏差: %+v", bc.id, p)
		}
		wfMap := m.Workflow.ToMap()
		if wfMap["basalt_variant"] != "NVFP4" || wfMap["basalt_drafter"] != "dflash2" || wfMap["basalt_ple_io"] != "ram" {
			t.Errorf("%s ToMap 未正确导出 Basalt 专属键: %+v", bc.id, wfMap)
		}
		if !slices.Equal(m.Guide.RecommendedGPUs, []string{"G4-Blackwell-96GB"}) {
			t.Errorf("%s Basalt 导购 recommended_gpus 必须严格仅含 G4-Blackwell-96GB，实际=%v", bc.id, m.Guide.RecommendedGPUs)
		}
	}
}

// TestS92BasaltDefaultHealthPathAndNegativeGuards 反向验证：
// 1. EngineBasalt 省略 health_path 时自动补齐 "/health"；
// 2. validateBasaltWorkflowFields 拒绝非 G4 显卡及非法 variant/drafter/ple_io；
// 3. guidance_validate 拒绝 Basalt 模型在导购中混入 L4/T4/A100/H100（即便采用 MXFP8 档位）。
func TestS92BasaltDefaultHealthPathAndNegativeGuards(t *testing.T) {
	baseYAML := `models:
  - id: "test-basalt-sample"
    name: "测试 Basalt 配方"
    category: "llm"
    description: "测试默认健康路径与校验"
    default_gpu: "G4-Blackwell-96GB"
    estimated_vram_gb: 36.0
    estimated_disk_gb: 36
    model_repo: "jesdga/Qwen4-35B-A3B-Basalt"
    license_name: "Apache-2.0"
    default_quant: "mxfp8"
    supports_tuning: true
    workflow:
      engine: "basalt"
      model_id: "jesdga/Qwen4-35B-A3B-Basalt"
      port: 8000
      basalt_variant: "MXFP8"
      basalt_drafter: "dflash2"
      basalt_ple_io: "ram"
`
	parsed, err := parseModelsYAML(baseYAML, "test_basalt.yaml")
	if err != nil || len(parsed) != 1 {
		t.Fatalf("解析合法 Basalt YAML 失败: err=%v parsed=%+v", err, parsed)
	}
	if parsed[0].Workflow.HealthPath != "/health" {
		t.Fatalf("EngineBasalt 缺省 health_path 必须自动补全为 /health，实际=%q", parsed[0].Workflow.HealthPath)
	}

	mkFS := func(basaltYAML string) fstest.MapFS {
		return fstest.MapFS{
			"models/llm.yaml":           {Data: []byte("models:\n")},
			"models/llm_l4.yaml":        {Data: []byte("models:\n")},
			"models/g4_blackwell.yaml":  {Data: []byte("models:\n")},
			"models/strata.yaml":        {Data: []byte("models:\n")},
			"models/basalt.yaml":        {Data: []byte(basaltYAML)},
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
	}

	// 1. 合法 Basalt MXFP8 样本应通过非内置加载
	if _, err := LoadFromFS(mkFS(baseYAML), false); err != nil {
		t.Fatalf("合法 Basalt MXFP8 样本应通过校验，实际 err=%v", err)
	}

	// 2. 反向拦截：非 G4 显卡与非法 Basalt 工作流字段必须拒载
	badModelCases := []struct {
		name    string
		oldStr  string
		newStr  string
		wantErr string
	}{
		{"Basalt拒绝L4显卡", `default_gpu: "G4-Blackwell-96GB"`, `default_gpu: "L4-24GB"`, "G4-Blackwell-96GB"},
		{"Basalt拒绝T4显卡", `default_gpu: "G4-Blackwell-96GB"`, `default_gpu: "T4-16GB"`, "G4-Blackwell-96GB"},
		{"Basalt拒绝A100-40G显卡", `default_gpu: "G4-Blackwell-96GB"`, `default_gpu: "A100-40GB"`, "G4-Blackwell-96GB"},
		{"Basalt拒绝A100-80G显卡", `default_gpu: "G4-Blackwell-96GB"`, `default_gpu: "A100-80GB"`, "G4-Blackwell-96GB"},
		{"Basalt拒绝H100显卡", `default_gpu: "G4-Blackwell-96GB"`, `default_gpu: "H100-80GB"`, "G4-Blackwell-96GB"},
		{"非法basalt_variant", `basalt_variant: "MXFP8"`, `basalt_variant: "Q4_K_M"`, "basalt_variant"},
		{"非法basalt_drafter", `basalt_drafter: "dflash2"`, `basalt_drafter: "eagle3"`, "basalt_drafter"},
		{"非法basalt_ple_io", `basalt_ple_io: "ram"`, `basalt_ple_io: "disk"`, "basalt_ple_io"},
	}
	for _, tc := range badModelCases {
		t.Run(tc.name, func(t *testing.T) {
			badYAML := strings.Replace(baseYAML, tc.oldStr, tc.newStr, 1)
			if _, err := LoadFromFS(mkFS(badYAML), false); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("预期拦截包含 %q，实际 err=%v", tc.wantErr, err)
			}
		})
	}

	// 3. 反向拦截：导购中 Basalt 模型（含 MXFP8 非 NVFP4 与内置 NVFP4）混入非 G4 显卡必报错
	for _, badGPU := range []string{"L4-24GB", "T4-16GB", "A100-40GB", "A100-80GB", "H100-80GB"} {
		t.Run("导购拒绝Basalt_MXFP8混入_"+badGPU, func(t *testing.T) {
			mem := mkFS(baseYAML)
			mem["guidance/llm.yaml"] = &fstest.MapFile{Data: []byte(`guides:
  - id: "test-basalt-sample"
    tier: "recommended"
    badge: "测试Basalt"
    commercial_use: "friendly"
    speed_verified: false
    recommended_gpus: ["G4-Blackwell-96GB", "` + badGPU + `"]
    best_for: ["测试"]
    why_choose: "测试Basalt导购拦截"
    avoid_when: "测试Basalt导购拦截"
`)}
			if _, err := LoadFromFS(mem, false); err == nil || !strings.Contains(err.Error(), "Basalt 引擎模型") {
				t.Fatalf("预期导购校验拦截 Basalt 混入 %s，实际 err=%v", badGPU, err)
			}
		})
	}

	// 内置全量导购反向验证：把 model-qwen4-35b-a3b-basalt 与 uncensored-basalt 混入 L4-24GB 必须报错
	for _, tc := range []struct {
		file string
		id   string
	}{
		{"guidance/llm.yaml", "model-qwen4-35b-a3b-basalt"},
		{"guidance/uncensored.yaml", "model-qwen4-35b-a3b-uncensored-basalt"},
	} {
		t.Run("全量导购拒绝_"+tc.id+"_混入L4", func(t *testing.T) {
			mem := cloneEmbeddedFullFS(t)
			mem[tc.file].Data = []byte(replaceGuideBlockField(
				t, string(mem[tc.file].Data), tc.id, "    recommended_gpus:", `    recommended_gpus: ["G4-Blackwell-96GB", "L4-24GB"]`,
			))
			if _, err := LoadFromFS(mem, true); err == nil || !strings.Contains(err.Error(), "仅允许 G4-Blackwell-96GB") {
				t.Fatalf("预期全量导购校验拦截 %s 混入 L4-24GB，实际 err=%v", tc.id, err)
			}
		})
	}
}
