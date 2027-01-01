// 包 catalog 提供内嵌声明式 YAML 模型清单加载、启动期强校验与幂等入库同步。
package catalog

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

//go:embed models/*.yaml guidance/*.yaml
var embeddedModelsFS embed.FS

// ExpectedBuiltinCount 为 2026-12 精选全模态内置模型强制预期数量（llm=40、uncensored=38、image=25、video=11、audio=30）。
const ExpectedBuiltinCount = 144

const (
	// builtinVRAMHardLimitRatio 为内置模型在默认云卡真机物理可用显存上的通用安全红线比例（92%）。
	builtinVRAMHardLimitRatio = 0.92
	// builtinVLLMPoolLimitRatio 为 vLLM 引擎在默认云卡真机物理可用显存上的预留池上限比例（90%）。
	builtinVLLMPoolLimitRatio = 0.90
	// builtinStrataRAMLimitRatio 为 Strata 引擎在默认云卡真机可用系统内存上的安全红线比例（90%）。
	builtinStrataRAMLimitRatio = 0.90
)

var manifestOrder = []string{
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

var validCategories = map[Category]bool{
	CategoryLLM:        true,
	CategoryUncensored: true,
	CategoryImage:      true,
	CategoryVideo:      true,
	CategoryAudio:      true,
}

var validEngines = map[Engine]bool{
	EngineVLLM:           true,
	EngineLlamaServer:    true,
	EngineStrata:         true,
	EngineBasalt:         true,
	EngineDiffusersImage: true,
	EngineDiffusersVideo: true,
	EngineTTSServer:      true,
	EngineAudioServer:    true,
}

// Load 加载并强校验编译期内嵌的全部 144 款内置模型清单。
func Load() (*Catalog, error) {
	return LoadFromFS(embeddedModelsFS, true)
}

// MustLoad 加载内置模型目录，若校验失败则立即终止启动（暴露清单异常）。
func MustLoad() *Catalog {
	cat, err := Load()
	if err != nil {
		panic(fmt.Sprintf("内置模型清单启动期校验失败: %v", err))
	}
	return cat
}

// LoadFromFS 从给定文件系统加载并强校验模型清单（支持单测注入异常清单做反向拦截验证）。
func LoadFromFS(fsys fs.FS, enforceBuiltinRules bool) (*Catalog, error) {
	all := make([]ModelSpec, 0, ExpectedBuiltinCount)
	byID := make(map[string]int, ExpectedBuiltinCount)

	for _, relPath := range manifestOrder {
		raw, err := fs.ReadFile(fsys, relPath)
		if err != nil {
			return nil, fmt.Errorf("读取模型清单 %s 失败: %w", relPath, err)
		}
		items, err := parseModelsYAML(string(raw), relPath)
		if err != nil {
			return nil, err
		}
		for _, m := range items {
			if err := validateModelSpec(m, relPath); err != nil {
				return nil, err
			}
			if _, exists := byID[m.ID]; exists {
				return nil, fmt.Errorf("清单 %s 出现重复模型编号: %s", relPath, m.ID)
			}
			byID[m.ID] = len(all)
			all = append(all, m)
		}
	}

	cat := &Catalog{models: all, byID: byID}
	if enforceBuiltinRules {
		if err := validateBuiltinInvariants(cat); err != nil {
			return nil, err
		}
		if err := loadAndValidateGuidance(cat, fsys, true); err != nil {
			return nil, err
		}
	} else {
		if err := loadAndValidateGuidance(cat, fsys, false); err != nil {
			return nil, err
		}
	}
	return cat, nil
}

func validateModelSpec(m ModelSpec, sourceFile string) error {
	if strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("%s 存在缺少 id 的模型条目", sourceFile)
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("%s 模型 %s 缺少名称", sourceFile, m.ID)
	}
	if !validCategories[m.Category] {
		return fmt.Errorf("%s 模型 %s 分类非法: %q", sourceFile, m.ID, m.Category)
	}
	if strings.TrimSpace(m.ModelRepo) == "" || !strings.Contains(m.ModelRepo, "/") {
		return fmt.Errorf("%s 模型 %s 仓库标识非法: %q", sourceFile, m.ID, m.ModelRepo)
	}
	if math.IsNaN(m.EstimatedVRAMGB) || math.IsInf(m.EstimatedVRAMGB, 0) ||
		math.IsNaN(m.EstimatedDiskGB) || math.IsInf(m.EstimatedDiskGB, 0) ||
		m.EstimatedVRAMGB <= 0 || m.EstimatedDiskGB <= 0 {
		return fmt.Errorf("%s 模型 %s 显存与磁盘预估必须为大于 0 的有限数值", sourceFile, m.ID)
	}
	if math.IsNaN(m.ParamsB) || math.IsInf(m.ParamsB, 0) || m.ParamsB < 0 {
		return fmt.Errorf("%s 模型 %s 参数量 params_b 必须为非负有限数值", sourceFile, m.ID)
	}
	if !validEngines[Engine(m.Workflow.Engine)] {
		return fmt.Errorf("%s 模型 %s 引擎标识非法: %q", sourceFile, m.ID, m.Workflow.Engine)
	}
	if m.Workflow.Port > 0 && m.Workflow.ServicePort > 0 && m.Workflow.Port != m.Workflow.ServicePort {
		return fmt.Errorf("%s 模型 %s 监听端口冲突: port=%d service_port=%d", sourceFile, m.ID, m.Workflow.Port, m.Workflow.ServicePort)
	}
	port := m.Workflow.EffectivePort()
	if port < 1 || port > 65535 {
		return fmt.Errorf("%s 模型 %s 监听端口越界: %d", sourceFile, m.ID, port)
	}
	if !m.SupportsTuning {
		return fmt.Errorf("%s 模型 %s 必须开启全模态调优 supports_tuning=true", sourceFile, m.ID)
	}
	if !SupportsTuningProtocol(m.Protocol()) {
		return fmt.Errorf("%s 模型 %s 推导协议不受支持: %s", sourceFile, m.ID, m.Protocol())
	}
	if m.Workflow.Engine == string(EngineStrata) {
		if err := validateStrataWorkflowFields(m, sourceFile); err != nil {
			return err
		}
	}
	if m.Workflow.Engine == string(EngineBasalt) {
		if err := validateBasaltWorkflowFields(m, sourceFile); err != nil {
			return err
		}
	}
	if err := validateOptionalWorkflowExtFields(m, sourceFile); err != nil {
		return err
	}
	return nil
}

// validateOptionalWorkflowExtFields 校验 guidance_scale、base_repo 与 aux_repos 三个扩展工作流字段格式。
func validateOptionalWorkflowExtFields(m ModelSpec, sourceFile string) error {
	if rawGS := strings.TrimSpace(m.Workflow.GuidanceScale); rawGS != "" {
		gv, err := strconv.ParseFloat(rawGS, 64)
		if err != nil || math.IsNaN(gv) || math.IsInf(gv, 0) || gv < 0 || gv > 30 {
			return fmt.Errorf("%s 模型 %s 的 guidance_scale 必须为 [0, 30] 范围内的有限数值字符串，实际: %q", sourceFile, m.ID, m.Workflow.GuidanceScale)
		}
	}
	if base := strings.TrimSpace(m.Workflow.BaseRepo); base != "" {
		parts := strings.Split(base, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" || strings.ContainsAny(base, " \t\r\n") || strings.Contains(base, "..") {
			return fmt.Errorf("%s 模型 %s 的 base_repo 仓名非法: %q", sourceFile, m.ID, m.Workflow.BaseRepo)
		}
	}
	for _, entry := range m.Workflow.AuxRepos {
		trimmed := strings.TrimSpace(entry)
		segs := strings.Split(trimmed, "::")
		if len(segs) != 2 {
			return fmt.Errorf("%s 模型 %s 的 aux_repos 条目必须满足 repo_id::relative_path 格式，实际: %q", sourceFile, m.ID, entry)
		}
		repoID := strings.TrimSpace(segs[0])
		relPath := strings.TrimSpace(segs[1])
		repoParts := strings.Split(repoID, "/")
		if len(repoParts) != 2 || strings.TrimSpace(repoParts[0]) == "" || strings.TrimSpace(repoParts[1]) == "" || strings.ContainsAny(repoID, " \t\r\n") || strings.Contains(repoID, "..") {
			return fmt.Errorf("%s 模型 %s 的 aux_repos 仓库标识非法: %q", sourceFile, m.ID, entry)
		}
		if relPath == "" || strings.HasPrefix(relPath, "/") || strings.HasPrefix(relPath, "\\") || strings.Contains(relPath, "\\") || strings.ContainsAny(relPath, " \t\r\n") {
			return fmt.Errorf("%s 模型 %s 的 aux_repos 相对路径非法: %q", sourceFile, m.ID, entry)
		}
		for _, pSeg := range strings.Split(relPath, "/") {
			if pSeg == "" || pSeg == "." || pSeg == ".." {
				return fmt.Errorf("%s 模型 %s 的 aux_repos 相对路径含非法段: %q", sourceFile, m.ID, entry)
			}
		}
	}
	return nil
}

// validateStrataWorkflowFields 严格校验 Strata 引擎配方的家族、档位、伴生仓及系统内存与磁盘分项元数据。
func validateStrataWorkflowFields(m ModelSpec, sourceFile string) error {
	fam := strings.ToLower(strings.TrimSpace(m.Workflow.StrataFamily))
	switch fam {
	case "nemochonk", "qwen38", "hy4", "ling32", "dsv41", "q4_lite":
	default:
		return fmt.Errorf("%s 模型 %s 的 strata_family 仅支持 nemochonk/qwen38/hy4/ling32/dsv41/q4_lite，实际: %q", sourceFile, m.ID, m.Workflow.StrataFamily)
	}
	if strings.TrimSpace(m.Workflow.StrataVariant) == "" {
		return fmt.Errorf("%s 模型 %s 缺少必填 strata_variant 权重档位标识", sourceFile, m.ID)
	}
	if comp := strings.TrimSpace(m.Workflow.CompanionRepo); comp != "" && !strings.Contains(comp, "/") {
		return fmt.Errorf("%s 模型 %s 的 companion_repo 仓名非法: %q", sourceFile, m.ID, comp)
	}
	lowMode := strings.ToLower(strings.TrimSpace(m.Workflow.LowRAMMode))
	if lowMode != "" && lowMode != "auto" && lowMode != "on" && lowMode != "off" {
		return fmt.Errorf("%s 模型 %s 的 low_ram_mode 仅支持 auto/on/off，实际: %q", sourceFile, m.ID, m.Workflow.LowRAMMode)
	}
	if fam == "q4_lite" || fam == "qwen38" {
		if strings.EqualFold(strings.TrimSpace(m.Workflow.SpecMode), "off") {
			return fmt.Errorf("%s 模型 %s 属于 Strata native 索引包家族（%s），引擎强制要求 --spec >= 2，禁止默认声明 spec_mode=off", sourceFile, m.ID, fam)
		}
		for _, ep := range m.ExtractedParams {
			if strings.EqualFold(strings.TrimSpace(ep.Key), "spec_mode") {
				for _, opt := range ep.Options {
					if strings.EqualFold(strings.TrimSpace(opt), "off") {
						return fmt.Errorf("%s 模型 %s 属于 Strata native 索引包家族（%s），extracted_params.spec_mode 禁止暴露不支持的 off 选项", sourceFile, m.ID, fam)
					}
				}
			}
		}
	}
	for name, val := range map[string]float64{
		"min_ram_gb":        m.Workflow.MinRAMGB,
		"low_ram_min_gb":    m.Workflow.LowRAMMinGB,
		"companion_disk_gb": m.Workflow.CompanionDiskGB,
		"table_disk_gb":     m.Workflow.TableDiskGB,
	} {
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return fmt.Errorf("%s 模型 %s 字段 %s 必须为有限数值", sourceFile, m.ID, name)
		}
	}
	if m.Workflow.MinRAMGB <= 0 {
		return fmt.Errorf("%s 模型 %s 的 min_ram_gb 必须大于 0，实际: %.2f", sourceFile, m.ID, m.Workflow.MinRAMGB)
	}
	if m.Workflow.LowRAMMinGB < 0 || m.Workflow.LowRAMMinGB > m.Workflow.MinRAMGB {
		return fmt.Errorf("%s 模型 %s 的 low_ram_min_gb（%.2f）必须满足 0 <= low_ram_min_gb <= min_ram_gb（%.2f）",
			sourceFile, m.ID, m.Workflow.LowRAMMinGB, m.Workflow.MinRAMGB)
	}
	if m.Workflow.CompanionDiskGB < 0 || m.Workflow.TableDiskGB < 0 {
		return fmt.Errorf("%s 模型 %s 的 companion_disk_gb 与 table_disk_gb 不得为负数", sourceFile, m.ID)
	}
	if m.Workflow.CompanionDiskGB+m.Workflow.TableDiskGB > m.EstimatedDiskGB {
		return fmt.Errorf("%s 模型 %s 的伴生与查表磁盘之和（%.2f GB）超出 estimated_disk_gb（%.2f GB）",
			sourceFile, m.ID, m.Workflow.CompanionDiskGB+m.Workflow.TableDiskGB, m.EstimatedDiskGB)
	}
	return nil
}

// validateBasaltWorkflowFields 严格校验 Basalt 引擎配方的权重档位、投机解码器、PLE 读取模式及 Blackwell G4 专属硬拦截。
func validateBasaltWorkflowFields(m ModelSpec, sourceFile string) error {
	if strings.TrimSpace(m.DefaultGPU) != "G4-Blackwell-96GB" {
		return fmt.Errorf("%s Basalt 引擎模型 %s 仅支持 Blackwell G4（G4-Blackwell-96GB），禁止声明其他默认显卡 %q",
			sourceFile, m.ID, m.DefaultGPU)
	}
	switch strings.ToUpper(strings.TrimSpace(m.Workflow.BasaltVariant)) {
	case "NVFP4", "MXFP8", "STQ-3.50BPW", "STQ-3.00BPW", "STQ-2.50BPW", "STQ-2.00BPW":
	default:
		return fmt.Errorf("%s Basalt 模型 %s 的 basalt_variant 仅支持 NVFP4/MXFP8/STQ-*BPW，实际: %q",
			sourceFile, m.ID, m.Workflow.BasaltVariant)
	}
	isGlimmer := strings.Contains(strings.ToLower(m.ModelRepo), "muse-glimmer") || strings.Contains(strings.ToLower(m.ModelRepo), "museglimmer")
	switch strings.TrimSpace(m.Workflow.BasaltDrafter) {
	case "dflash2", "off":
	case "dmtp", "mtp":
		if isGlimmer {
			return fmt.Errorf("%s Basalt Muse Glimmer 模型 %s 仅支持 dflash2/off，实际: %q",
				sourceFile, m.ID, m.Workflow.BasaltDrafter)
		}
	default:
		return fmt.Errorf("%s Basalt 模型 %s 的 basalt_drafter 仅支持 dflash2/dmtp/mtp/off，实际: %q",
			sourceFile, m.ID, m.Workflow.BasaltDrafter)
	}
	pleIO := strings.ToLower(strings.TrimSpace(m.Workflow.BasaltPleIO))
	if isGlimmer {
		if pleIO != "" && pleIO != "none" {
			return fmt.Errorf("%s Basalt Muse Glimmer 稠密模型 %s 不含 PLE 词表，basalt_ple_io 必须留空或 none，实际: %q",
				sourceFile, m.ID, m.Workflow.BasaltPleIO)
		}
	} else {
		switch pleIO {
		case "ram", "direct":
		default:
			return fmt.Errorf("%s Basalt 模型 %s 的 basalt_ple_io 仅支持 ram/direct，实际: %q",
				sourceFile, m.ID, m.Workflow.BasaltPleIO)
		}
	}
	return nil
}

// validateBuiltinModelGPUAndVRAM 强校验单条内置模型的默认显卡规范档位、真机物理显存安全上限与悬崖死锁防线。
func validateBuiltinModelGPUAndVRAM(m ModelSpec) error {
	spec, ok := colab.LookupGPUSpec(m.DefaultGPU)
	if !ok || spec.AcceleratorKind != colab.AcceleratorKindGPU {
		return fmt.Errorf("模型 %s 默认显卡 %q 不是包 A 注册表中的合法云端 GPU 档位", m.ID, m.DefaultGPU)
	}
	if m.DefaultGPU != spec.CanonicalTier {
		return fmt.Errorf("模型 %s 默认显卡 %q 未使用规范档位名 %q（禁止简写混用）", m.ID, m.DefaultGPU, spec.CanonicalTier)
	}
	usable := colab.UsableVRAMForGPU(m.DefaultGPU)
	if usable <= 0 {
		return fmt.Errorf("模型 %s 默认显卡 %q 真机物理可用显存无效: %.2f", m.ID, m.DefaultGPU, usable)
	}

	const eps = 1e-9
	limitRatio := builtinVRAMHardLimitRatio
	if m.Workflow.Engine == string(EngineVLLM) {
		limitRatio = builtinVLLMPoolLimitRatio
	}
	if maxAllowed := usable * limitRatio; m.EstimatedVRAMGB > maxAllowed+eps {
		return fmt.Errorf("模型 %s（引擎 %s）预计显存 %.2f GiB 超出默认卡 %s 真机安全上限 %.2f GiB",
			m.ID, m.Workflow.Engine, m.EstimatedVRAMGB, m.DefaultGPU, maxAllowed)
	}
	for _, tier := range colab.AllCanonicalSpecs() {
		if tier.AcceleratorKind != colab.AcceleratorKindGPU {
			continue
		}
		realLimit := tier.UsableVRAMGB * limitRatio
		nominalLimit := tier.VRAMGB * builtinVRAMHardLimitRatio
		if m.EstimatedVRAMGB > realLimit+eps && m.EstimatedVRAMGB <= nominalLimit+eps {
			return fmt.Errorf("模型 %s（引擎 %s，显存 %.2f GiB）落入 %s 悬崖死锁区间 (%.2f, %.2f] GiB",
				m.ID, m.Workflow.Engine, m.EstimatedVRAMGB, tier.CanonicalTier, realLimit, nominalLimit)
		}
	}
	if m.Workflow.Engine == string(EngineStrata) {
		if m.DefaultGPU == "T4-16GB" {
			return fmt.Errorf("Strata 模型 %s 禁止将默认显卡设为 T4-16GB（算力不足且系统内存仅 12 GiB）", m.ID)
		}
		if m.Workflow.MinRAMGB <= 0 || m.Workflow.LowRAMMinGB < 0 || m.Workflow.LowRAMMinGB > m.Workflow.MinRAMGB {
			return fmt.Errorf("Strata 模型 %s 内存红线字段非法: min_ram_gb=%.2f low_ram_min_gb=%.2f",
				m.ID, m.Workflow.MinRAMGB, m.Workflow.LowRAMMinGB)
		}
		usableRAM := colab.UsableRAMForGPU(m.DefaultGPU)
		if usableRAM <= 0 {
			return fmt.Errorf("Strata 模型 %s 默认显卡 %s 缺少有效系统内存基线", m.ID, m.DefaultGPU)
		}
		requiredRAM := m.Workflow.MinRAMGB
		if strings.EqualFold(strings.TrimSpace(m.Workflow.LowRAMMode), "on") && m.Workflow.LowRAMMinGB > 0 {
			requiredRAM = m.Workflow.LowRAMMinGB
		}
		if maxRAM := usableRAM * builtinStrataRAMLimitRatio; requiredRAM > maxRAM+eps {
			return fmt.Errorf("Strata 模型 %s 所需系统内存 %.2f GiB 超出默认卡 %s 安全上限 %.2f GiB（基线 %.2f GiB × 90%%）",
				m.ID, requiredRAM, m.DefaultGPU, maxRAM, usableRAM)
		}
		usableDisk := colab.UsableDiskForGPU(m.DefaultGPU)
		if usableDisk <= 0 || m.EstimatedDiskGB > usableDisk+eps {
			return fmt.Errorf("Strata 模型 %s 预计磁盘 %.2f GB 超出默认卡 %s 可用磁盘上限 %.2f GB",
				m.ID, m.EstimatedDiskGB, m.DefaultGPU, usableDisk)
		}
	}
	if m.Workflow.Engine == string(EngineBasalt) && m.DefaultGPU != "G4-Blackwell-96GB" {
		return fmt.Errorf("Basalt 引擎模型 %s 仅支持 Blackwell G4（G4-Blackwell-96GB），禁止声明默认显卡 %q",
			m.ID, m.DefaultGPU)
	}
	return nil
}

// validateBuiltinInvariants 强校验 144 款模型全量与核心旗舰不变量。
func validateBuiltinInvariants(cat *Catalog) error {
	if cat.Len() != ExpectedBuiltinCount {
		return fmt.Errorf("内置模型总数必须为 %d 款，实际加载 %d 款", ExpectedBuiltinCount, cat.Len())
	}
	for _, m := range cat.models {
		if err := validateBuiltinModelGPUAndVRAM(m); err != nil {
			return err
		}
	}
	for _, museID := range []string{
		"model-muse-glimmer-15-30b",
		"model-muse-glimmer-15-30b-gguf",
		"model-muse-glimmer-15-30b-official-gguf",
		"model-muse-glimmer-15-30b-uncensored-gguf",
		"model-muse-glimmer-15-30b-basalt",
		"model-muse-glimmer-15-30b-uncensored-basalt",
		"model-muse-glimmer-15-30b-uncensored-vllm",
	} {
		if _, ok := cat.Get(museID); !ok {
			return fmt.Errorf("缺少核心 2026-12 智能体旗舰 %s", museID)
		}
	}
	for _, l4ID := range []string{
		"model-qwen4-35b-a3b-l4-gguf",
		"model-nemotron-cascade3-30b-a3b-gguf",
		"model-nemotron3-nano-30b-a3b-gguf",
		"model-gemma4-26b-a4b-q5-gguf",
		"model-qwen38-27b-gguf",
		"model-daisyrose-27b-gguf",
		"model-minicpm-v47-35b-a3b-gguf",
		"model-qwen38-27b-hletrd-uncensored-gguf",
	} {
		if _, ok := cat.Get(l4ID); !ok {
			return fmt.Errorf("缺少 L4 极速双轨内置配方 %s", l4ID)
		}
	}
	qwen4Unc, ok := cat.Get("model-qwen4-35b-a3b-uncensored")
	if !ok {
		return fmt.Errorf("缺少核心无审查旗舰 model-qwen4-35b-a3b-uncensored")
	}
	if strings.ToLower(qwen4Unc.DefaultQuant) != "bf16" || strings.ToLower(qwen4Unc.Workflow.Quantization) != "bf16" {
		return fmt.Errorf("model-qwen4-35b-a3b-uncensored 必须默认使用无损 bf16 精度，实际 default_quant=%q workflow.quantization=%q", qwen4Unc.DefaultQuant, qwen4Unc.Workflow.Quantization)
	}

	minimaxH3, ok := cat.Get("model-minimax-h3")
	if !ok {
		return fmt.Errorf("缺少音画同生旗舰 model-minimax-h3")
	}
	if minimaxH3.MinFrames < 124 || minimaxH3.Workflow.Frames < 124 || !minimaxH3.HasAudio {
		return fmt.Errorf("model-minimax-h3 必须声明 min_frames>=124、frames>=124 且 has_audio=true，实际 min_frames=%d frames=%d has_audio=%v", minimaxH3.MinFrames, minimaxH3.Workflow.Frames, minimaxH3.HasAudio)
	}

	if _, ok := cat.Get("model-minimax-music3"); !ok {
		return fmt.Errorf("缺少全曲音乐旗舰 model-minimax-music3")
	}

	whisperASR, ok := cat.Get("model-whisper-large-v3-turbo")
	if !ok {
		return fmt.Errorf("缺少开源语音转写标杆 model-whisper-large-v3-turbo")
	}
	if whisperASR.Protocol() != ProtocolAudioTranscriptions {
		return fmt.Errorf("model-whisper-large-v3-turbo 协议必须为 %s，实际 %s", ProtocolAudioTranscriptions, whisperASR.Protocol())
	}
	for _, imgID := range []string{
		"model-minimax-h3-image",
		"model-flux3-image-klein",
		"model-flux2-dev",
		"model-flux2-dev-4bit",
		"model-krea2-raw",
		"model-ideogram-46-dev",
		"model-ernie-image",
		"model-qwen-image-2512",
	} {
		spec, ok := cat.Get(imgID)
		if !ok || spec.Protocol() != ProtocolImage {
			return fmt.Errorf("缺少核心 2026 生图旗舰 %s 或协议异常", imgID)
		}
	}
	for _, audID := range []string{
		"model-voxcpm2",
		"model-qwen3-tts-customvoice",
		"model-omnivoice",
		"model-qwen3-tts-voicedesign",
		"model-chatterbox-mtl",
		"model-kokoro-82m",
		"model-qwen3-tts-base",
		"model-cosyvoice3-0.5b",
		"model-indextts-2.5",
		"model-moss-tts-v1.5",
		"model-acestep-1.5",
		"model-yue2-3b",
		"model-drama-3-int4",
	} {
		spec, ok := cat.Get(audID)
		if !ok || spec.Protocol() != ProtocolAudio {
			return fmt.Errorf("缺少核心 2026 语音/音乐旗舰 %s 或协议异常", audID)
		}
	}
	for _, asrID := range []string{
		"model-qwen3-asr-1.7b", "model-qwen3-asr-0.6b",
		"model-funasr-sensevoice-small", "model-faster-whisper-large-v3-turbo",
		"model-fun-asr-nano-2512",
	} {
		spec, ok := cat.Get(asrID)
		if !ok || spec.Protocol() != ProtocolAudioTranscriptions {
			return fmt.Errorf("缺少核心 2026 语音转写旗舰 %s 或协议异常", asrID)
		}
	}
	for _, vidL4 := range []struct {
		id       string
		kind     string
		steps    int
		needWarn bool
	}{
		{"model-wan22-t2v-a14b-l4-4step", "comfy_wan22_a14b_4step", 4, false},
		{"model-hunyuan-video-15-l4", "comfy_hunyuan15_4step", 4, true},
		{"model-ltx-video-13b-distilled", "comfy_ltx_video_13b", 8, true},
		{"model-wan22-ti2v-5b", "comfy_wan22_5b", 4, false},
		{"model-kandinsky5-t2v-lite", "comfy_kandinsky5_lite", 16, false},
		{"model-ltx-video-2b", "comfy_ltx_video_2b", 8, true},
		{"model-wan21-t2v-13b", "comfy_wan21_13b", 4, false},
	} {
		spec, ok := cat.Get(vidL4.id)
		if !ok || spec.Protocol() != ProtocolVideo || spec.DefaultGPU != "L4-24GB" {
			return fmt.Errorf("缺少 L4 视频配方 %s 或协议/默认显卡异常", vidL4.id)
		}
		if spec.Workflow.PipelineKind != vidL4.kind || spec.Workflow.Steps != vidL4.steps || spec.Workflow.L4SpeedSource != "measured" {
			return fmt.Errorf("L4 视频配方 %s 管线/步数/速度来源异常: kind=%q steps=%d src=%q",
				vidL4.id, spec.Workflow.PipelineKind, spec.Workflow.Steps, spec.Workflow.L4SpeedSource)
		}
		if vidL4.needWarn && strings.TrimSpace(spec.Workflow.LicenseWarning) == "" {
			return fmt.Errorf("L4 视频配方 %s 必须声明非空 license_warning", vidL4.id)
		}
	}
	if ltx25, ok := cat.Get("model-ltx25-diffusers"); !ok || ltx25.ParamsB != 22 || ltx25.Workflow.Steps != 8 || ltx25.Workflow.L4TierStatus != "large_gpu_only" {
		return fmt.Errorf("model-ltx25-diffusers 必须更正为 22B、8 步且保持 large_gpu_only")
	}
	for _, imgL4ID := range []string{
		"model-flux3-image-klein-bf16",
		"model-ming-image-02-design",
		"model-qwen-image-2512-l4-gguf",
		"model-krea2-turbo",
		"model-ernie-image-turbo",
		"model-flux2-klein-9b-kv",
		"model-p-image-oss",
		"model-moss-image-kromoss",
	} {
		spec, ok := cat.Get(imgL4ID)
		if !ok || spec.Protocol() != ProtocolImage {
			return fmt.Errorf("缺少 L4 生图配方 %s 或协议异常", imgL4ID)
		}
		if spec.DefaultGPU != "L4-24GB" {
			return fmt.Errorf("L4 生图配方 %s 默认显卡必须为 L4-24GB，实际 %q", imgL4ID, spec.DefaultGPU)
		}
	}
	for _, audL4ID := range []string{
		"model-zonos3-mini", "model-ming-30-tts", "model-acestep-1.5-xl-turbo",
		"model-minimax-music3-l4", "model-fish-s2-pro",
		"model-voxcpm2-l4", "model-qwen3-tts-l4", "model-cosyvoice3-l4",
		"model-dots-tts-mf", "model-qwen3-tts-06b-l4",
	} {
		spec, ok := cat.Get(audL4ID)
		if !ok || spec.Protocol() != ProtocolAudio {
			return fmt.Errorf("缺少 L4 语音/音乐配方 %s 或协议异常", audL4ID)
		}
	}
	for _, sglBF16ID := range []string{"model-voxcpm2-l4", "model-qwen3-tts-l4", "model-cosyvoice3-l4"} {
		if spec, ok := cat.Get(sglBF16ID); ok {
			if !strings.EqualFold(spec.DefaultQuant, "bf16") || !strings.EqualFold(spec.Workflow.Quantization, "bf16") {
				return fmt.Errorf("SGLang Omni 配方 %s 必须诚实标注 bf16（禁止虚标 fp8），实际 default_quant=%q workflow.quantization=%q",
					sglBF16ID, spec.DefaultQuant, spec.Workflow.Quantization)
			}
		}
	}
	if idx25, ok := cat.Get("model-indextts-2.5"); ok && idx25.LicenseName != "Bilibili-Model-License" {
		return fmt.Errorf("model-indextts-2.5 许可证必须更正为 Bilibili-Model-License，实际 %q", idx25.LicenseName)
	}
	if funASR, ok := cat.Get("model-fun-asr-nano-2512"); ok {
		if funASR.Workflow.PipelineKind != "fun_asr_nano" || funASR.DefaultGPU != "L4-24GB" || funASR.Workflow.GatedAccess || funASR.LicenseName != "Apache-2.0" {
			return fmt.Errorf("model-fun-asr-nano-2512 必须为免门禁 Apache-2.0 L4 fun_asr_nano 配方")
		}
	}
	if dots, ok := cat.Get("model-dots-tts-mf"); ok {
		if dots.Workflow.PipelineKind != "dots_tts_sglang_omni" || dots.Workflow.AudioBackend != "sglang-omni" || dots.DefaultGPU != "L4-24GB" || dots.Workflow.GatedAccess {
			return fmt.Errorf("model-dots-tts-mf 必须为免门禁 L4 SGLang Omni 配方")
		}
	}
	if q06, ok := cat.Get("model-qwen3-tts-06b-l4"); ok {
		if q06.Workflow.PipelineKind != "qwen3_tts_06b_sglang_omni" || q06.Workflow.AudioBackend != "sglang-omni" || q06.DefaultGPU != "L4-24GB" || q06.Workflow.GatedAccess {
			return fmt.Errorf("model-qwen3-tts-06b-l4 必须为免门禁 L4 SGLang Omni 配方")
		}
	}
	if flux3, ok := cat.Get("model-flux3-image-klein"); ok {
		if flux3.Workflow.Steps != 16 || !flux3.Workflow.GatedAccess || strings.TrimSpace(flux3.Workflow.PromptUpsampler) == "" {
			return fmt.Errorf("model-flux3-image-klein 必须固定 16 步、标记门禁令牌并声明必填扩写器，实际 steps=%d gated=%v upsampler=%q",
				flux3.Workflow.Steps, flux3.Workflow.GatedAccess, flux3.Workflow.PromptUpsampler)
		}
	}
	if ming, ok := cat.Get("model-ming-image-02-design"); ok {
		if ming.Workflow.Steps != 12 || ming.Workflow.L4SpeedSource != "measured" {
			return fmt.Errorf("model-ming-image-02-design 必须为官方 12 步并保留 Colab L4 实测速度口径，实际 steps=%d source=%q",
				ming.Workflow.Steps, ming.Workflow.L4SpeedSource)
		}
	}
	if qwen21t, ok := cat.Get("model-qwen-image-21-turbo"); ok {
		const wantSigmas = "1.0,0.978453,0.95418,0.926626,0.89508,0.845148,0.704534,0.414568"
		if qwen21t.Workflow.FixedSigmas != wantSigmas || !strings.EqualFold(qwen21t.Workflow.SageAttention, "off") || strings.TrimSpace(qwen21t.Workflow.LicenseWarning) == "" {
			return fmt.Errorf("model-qwen-image-21-turbo 必须固化官方 8 步 sigma 表、默认关闭 SageAttention 防黑图并明标非商用许可")
		}
	}
	if pImg, ok := cat.Get("model-p-image-oss"); ok {
		const wantPSigmas = "1.0,0.984753,0.967905,0.951688,0.925372,0.881923,0.810083,0.528718,0.0"
		if pImg.Workflow.Steps != 8 || pImg.Workflow.FixedSigmas != wantPSigmas || pImg.Workflow.GatedAccess || strings.TrimSpace(pImg.Workflow.LicenseWarning) == "" {
			return fmt.Errorf("model-p-image-oss 必须固定 8 步与官方 sigma 表、免门禁并明标社区营收授权警示")
		}
	}
	for _, m := range cat.models {
		if m.Category == CategoryImage && strings.Contains(strings.ToLower(m.ID), "qwen-image") {
			if !strings.EqualFold(strings.TrimSpace(m.Workflow.SageAttention), "off") {
				return fmt.Errorf("Qwen-Image 系列生图配方 %s 必须默认关闭 SageAttention 防黑图，实际 %q", m.ID, m.Workflow.SageAttention)
			}
		}
	}
	if sv, ok := cat.Get("model-funasr-sensevoice-small"); ok {
		if strings.EqualFold(sv.LicenseName, "MIT") || strings.Contains(strings.ToLower(sv.LicenseName), "apache") {
			return fmt.Errorf("model-funasr-sensevoice-small 许可证须标明 FunASR v1.1 有条件商用，不得标 MIT/Apache，实际 %q", sv.LicenseName)
		}
	}
	for _, l4UncID := range []string{
		"model-nemotron-cascade3-30b-a3b-heretic-gguf",
		"model-minicpm5-15b-a25b-abliterated-gguf",
		"model-lfm25-24b-a2b-uncensored-gguf",
		"model-qwen36-35b-a3b-uncensored-gguf",
		"model-minicpm-v47-35b-a3b-uncensored-gguf",
		"model-qwen3-coder-30b-a3b-abliterated-gguf",
		"model-gemma4-31b-ara-heretic-gguf",
		"model-artemis-31b-v12-gguf",
		"model-devstral-small2-24b-abliterated-gguf",
		"model-gemma4-12b-heretic-gguf",
		"model-ornith-15-9b-uncensored-gguf",
	} {
		spec, ok := cat.Get(l4UncID)
		if !ok || spec.Category != CategoryUncensored || spec.DefaultGPU != "L4-24GB" {
			return fmt.Errorf("缺少 L4 无审查专精配方 %s 或分类/默认显卡异常", l4UncID)
		}
		if spec.Workflow.L4SpeedSource != "estimated" {
			return fmt.Errorf("L4 无审查新增配方 %s 未经真机实测必须标注 l4_speed_source=estimated，实际 %q", l4UncID, spec.Workflow.L4SpeedSource)
		}
	}
	for _, warnID := range []string{
		"model-fish-s2-pro", "model-yue2-3b", "model-minimax-music3", "model-minimax-music3-l4",
		"model-funasr-sensevoice-small", "model-drama-3-int4", "model-indextts-2.5",
		"model-minimax-h3", "model-ltx25-diffusers", "model-hunyuan-video-15-l4",
		"model-ltx-video-13b-distilled", "model-ltx-video-2b",
		"model-lfm25-24b-a2b-uncensored-gguf",
		"model-minimax-h3-image", "model-krea2-raw", "model-krea2-turbo",
		"model-ideogram-46-dev", "model-flux2-klein-9b-kv", "model-p-image-oss", "model-qwen-image-21",
	} {
		if spec, ok := cat.Get(warnID); ok && strings.TrimSpace(spec.Workflow.LicenseWarning) == "" {
			return fmt.Errorf("模型 %s 必须声明非空 license_warning 许可证/商用门槛警示", warnID)
		}
	}
	for _, m := range cat.models {
		if m.DefaultGPU == "L4-24GB" {
			qLow := strings.ToLower(strings.Join([]string{
				m.DefaultQuant,
				m.Workflow.Quantization,
				m.Workflow.QuantTag,
				m.ModelRepo,
				strings.Join(m.Workflow.AllowPatterns, " "),
				strings.Join(m.Workflow.AuxRepos, " "),
			}, " "))
			if strings.Contains(qLow, "nvfp4") {
				return fmt.Errorf("L4 默认配方 %s 禁止使用 Blackwell 专有 NVFP4 格式", m.ID)
			}
		}
	}
	for _, st := range []struct {
		id     string
		cat    Category
		family string
		source string
	}{
		{"model-nemochonk-nano-95b-strata", CategoryLLM, "nemochonk", "measured"},
		{"model-nemochonk-nano-95b-uncensored-strata", CategoryUncensored, "nemochonk", "estimated"},
		{"model-qwen38-flash-next-125b-strata", CategoryLLM, "qwen38", "measured"},
		{"model-qwen38-flash-next-125b-uncensored-strata", CategoryUncensored, "qwen38", "estimated"},
		{"model-hy41-flash-155b-strata", CategoryLLM, "hy4", "measured"},
		{"model-hy41-flash-155b-uncensored-strata", CategoryUncensored, "hy4", "estimated"},
		{"model-ling-32-air-104b-strata", CategoryLLM, "ling32", "measured"},
		{"model-deepseek-v41-flash-763b-strata", CategoryLLM, "dsv41", "measured"},
		{"model-deepseek-v41-flash-763b-uncensored-strata", CategoryUncensored, "dsv41", "measured"},
		{"model-qwen4-35b-a3b-strata", CategoryLLM, "q4_lite", "estimated"},
		{"model-qwen4-35b-a3b-uncensored-strata", CategoryUncensored, "q4_lite", "measured"},
	} {
		spec, ok := cat.Get(st.id)
		if !ok || spec.Category != st.cat || spec.Workflow.Engine != string(EngineStrata) || spec.Workflow.StrataFamily != st.family {
			return fmt.Errorf("缺少 Strata 核心王牌配方 %s 或分类/引擎/家族异常", st.id)
		}
		if spec.Workflow.L4SpeedSource != st.source {
			return fmt.Errorf("Strata 配方 %s 速度来源必须为 %q，实际 %q", st.id, st.source, spec.Workflow.L4SpeedSource)
		}
	}
	for _, bs := range []struct {
		id  string
		cat Category
	}{
		{"model-qwen4-35b-a3b-basalt", CategoryLLM},
		{"model-qwen4-35b-a3b-uncensored-basalt", CategoryUncensored},
	} {
		spec, ok := cat.Get(bs.id)
		if !ok || spec.Category != bs.cat || spec.Workflow.Engine != string(EngineBasalt) || spec.DefaultGPU != "G4-Blackwell-96GB" {
			return fmt.Errorf("缺少 Basalt 旗舰配方 %s 或分类/引擎/默认显卡异常", bs.id)
		}
		if spec.Workflow.BasaltVariant != "NVFP4" || spec.Workflow.BasaltDrafter != "dflash2" || spec.Workflow.BasaltPleIO != "ram" || spec.Workflow.HealthPath != "/health" {
			return fmt.Errorf("Basalt 配方 %s 核心工作流参数异常: %+v", bs.id, spec.Workflow)
		}
	}
	if q4UncUD35, ok := cat.Get("model-qwen4-35b-a3b-uncensored-l4-ud35"); !ok || q4UncUD35.Category != CategoryUncensored || q4UncUD35.DefaultGPU != "L4-24GB" || q4UncUD35.DefaultQuant != "UD-Q3_K_XL" || q4UncUD35.Workflow.SpecMode != "mtp" {
		return fmt.Errorf("缺少或异常配置 L4 无审查 Dynamic v3.5 配方 model-qwen4-35b-a3b-uncensored-l4-ud35")
	}
	return nil
}

// SyncToDB 将全部内置模型幂等同步至 recipes 表（严格保留用户自定义配方，绝不覆写 builtin=0 记录）。
func (c *Catalog) SyncToDB(ctx context.Context, store *db.Store) error {
	if store == nil || store.SQL == nil {
		return fmt.Errorf("数据库存储未初始化，无法同步内置模型清单")
	}
	now := core.UTCNowISO()
	return db.RunWithRetry(ctx, 5, func() error {
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("开启模型清单同步事务失败: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		const upsertSQL = `
INSERT INTO recipes (
	id, name, category, description, builtin, default_gpu,
	estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
	params_b, default_quant, release_label, source_url,
	workflow_json, extracted_params_json, created_at, updated_at
) VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	name = excluded.name,
	category = excluded.category,
	description = excluded.description,
	default_gpu = excluded.default_gpu,
	estimated_vram_gb = excluded.estimated_vram_gb,
	estimated_disk_gb = excluded.estimated_disk_gb,
	model_repo = excluded.model_repo,
	license_name = excluded.license_name,
	params_b = excluded.params_b,
	default_quant = excluded.default_quant,
	release_label = excluded.release_label,
	source_url = excluded.source_url,
	workflow_json = excluded.workflow_json,
	extracted_params_json = excluded.extracted_params_json,
	updated_at = excluded.updated_at
WHERE recipes.builtin = 1`

		stmt, err := tx.PrepareContext(ctx, upsertSQL)
		if err != nil {
			return fmt.Errorf("预编译模型同步语句失败: %w", err)
		}
		defer stmt.Close()

		for _, m := range c.models {
			wfJSON, err := m.WorkflowJSON()
			if err != nil {
				return fmt.Errorf("序列化模型 %s 工作流失败: %w", m.ID, err)
			}
			epJSON, err := m.ExtractedParamsJSON()
			if err != nil {
				return fmt.Errorf("序列化模型 %s 参数表失败: %w", m.ID, err)
			}
			if _, err := stmt.ExecContext(
				ctx,
				m.ID, m.Name, string(m.Category), m.Description, m.DefaultGPU,
				m.EstimatedVRAMGB, m.EstimatedDiskGB, m.ModelRepo, m.LicenseName,
				m.ParamsB, m.DefaultQuant, m.ReleaseLabel, m.SourceURL,
				wfJSON, epJSON, now, now,
			); err != nil {
				return fmt.Errorf("写入内置模型 %s 失败: %w", m.ID, err)
			}
		}
		// 已从内置清单下架的模型：没有活跃部署时删除库中旧记录，避免页面继续展示已下架模型。
		keep := make([]any, 0, len(c.models))
		marks := make([]string, 0, len(c.models))
		for _, m := range c.models {
			keep = append(keep, m.ID)
			marks = append(marks, "?")
		}
		if len(keep) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM recipes WHERE builtin = 1 AND id NOT IN (`+strings.Join(marks, ",")+`)
				AND NOT EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.recipe_id = recipes.id AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`))`, keep...); err != nil {
				return fmt.Errorf("清理已下架内置模型失败: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("提交模型清单同步事务失败: %w", err)
		}
		return nil
	})
}

// EmbeddedFiles 返回全部内嵌模型清单路径与字节内容（供静态与行尾检查单测使用，恒定返回 14 份模型清单）。
func EmbeddedFiles() (map[string][]byte, error) {
	out := make(map[string][]byte, len(manifestOrder))
	for _, relPath := range manifestOrder {
		raw, err := fs.ReadFile(embeddedModelsFS, relPath)
		if err != nil {
			return nil, err
		}
		out[relPath] = raw
	}
	return out, nil
}

// EmbeddedGuidanceFiles 返回全部内嵌选型导购清单路径与字节内容（供导购单测与审计使用，恒定返回 5 份导购清单）。
func EmbeddedGuidanceFiles() (map[string][]byte, error) {
	out := make(map[string][]byte, len(guidanceManifestOrder))
	for _, spec := range guidanceManifestOrder {
		raw, err := fs.ReadFile(embeddedModelsFS, spec.Path)
		if err != nil {
			return nil, err
		}
		out[spec.Path] = raw
	}
	return out, nil
}
