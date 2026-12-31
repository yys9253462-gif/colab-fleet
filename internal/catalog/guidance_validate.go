// 包 catalog 的选型导购启动期 8 条强门禁校验器，确保 141 款模型导购数据真实、合规、零漂移。
package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const (
	// GuideTierFlagship 表示首推王者分级。
	GuideTierFlagship = "flagship"
	// GuideTierRecommended 表示强力推荐分级。
	GuideTierRecommended = "recommended"
	// GuideTierSpecialized 表示场景专精分级。
	GuideTierSpecialized = "specialized"
	// GuideTierLegacy 表示兼容兜底分级。
	GuideTierLegacy = "legacy"

	// CommercialFriendly 表示无门槛商用分级。
	CommercialFriendly = "friendly"
	// CommercialConditional 表示有条件商用分级。
	CommercialConditional = "conditional"
	// CommercialNonCommercial 表示仅限非商用分级。
	CommercialNonCommercial = "non_commercial"

	maxGuidanceFileLines = 500
)

// guidanceManifestOrder 定义 5 份独立导购清单的固定路径及其对应赛道分类。
var guidanceManifestOrder = []struct {
	Path     string
	Category Category
}{
	{Path: "guidance/llm.yaml", Category: CategoryLLM},
	{Path: "guidance/uncensored.yaml", Category: CategoryUncensored},
	{Path: "guidance/image.yaml", Category: CategoryImage},
	{Path: "guidance/video.yaml", Category: CategoryVideo},
	{Path: "guidance/audio.yaml", Category: CategoryAudio},
}

var validGuideTiers = map[string]bool{
	GuideTierFlagship:    true,
	GuideTierRecommended: true,
	GuideTierSpecialized: true,
	GuideTierLegacy:      true,
}

var validCommercialPolicies = map[string]bool{
	CommercialFriendly:      true,
	CommercialConditional:   true,
	CommercialNonCommercial: true,
}

// guideSearchPollutionTokens 为既有浏览器端到端精确搜索断言使用的模型标识，严禁在非本款导购文案中误写。
var guideSearchPollutionTokens = []string{
	"gpt-oss-120b",
	"Kokoro-82M",
	"OrbitFixture",
}

func countGuidanceLines(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	n := bytes.Count(raw, []byte("\n"))
	if raw[len(raw)-1] != '\n' {
		n++
	}
	return n
}

// isTrueNVFP4Model 判断模型权重是否真实采用 Blackwell 原生 NVFP4 量化格式。
// 严禁按历史模型编号子串判定，避免误伤编号保留历史名但实际为原生 FP8 的 model-gemma4-31b-heretic-nvfp4。
func isTrueNVFP4Model(m ModelSpec) bool {
	for _, field := range []string{m.DefaultQuant, m.Workflow.Quantization, m.Workflow.QuantTag} {
		low := strings.ToLower(strings.TrimSpace(field))
		if low == "" || low == "bf16_nvfp4_kv" {
			continue
		}
		if low == "nvfp4" || strings.Contains(low, "nvfp4") {
			return true
		}
	}
	return false
}

// loadAndValidateGuidance 从文件系统加载导购清单、绑定到目录并执行全部 8 条启动期强门禁校验。
// 当 enforceBuiltinRules 为 false 且文件系统不含任何导购文件时直接跳过，保障旧版极简内存桩单测兼容。
func loadAndValidateGuidance(cat *Catalog, fsys fs.FS, enforceBuiltinRules bool) error {
	if !enforceBuiltinRules {
		hasAny := false
		for _, spec := range guidanceManifestOrder {
			if _, err := fs.Stat(fsys, spec.Path); err == nil {
				hasAny = true
				break
			}
		}
		if !hasAny {
			return nil
		}
	}

	seenID := make(map[string]string, cat.Len())
	loadedCount := 0
	flagshipTotal := 0
	flagshipByCat := make(map[Category]int, len(guidanceManifestOrder))
	modelsByCat := make(map[Category]int, len(guidanceManifestOrder))
	for _, m := range cat.models {
		modelsByCat[m.Category]++
	}

	for _, spec := range guidanceManifestOrder {
		raw, err := fs.ReadFile(fsys, spec.Path)
		if err != nil {
			if !enforceBuiltinRules && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("读取选型导购清单 %s 失败: %w", spec.Path, err)
		}

		// 门禁 1：纯 LF、零 BOM、无未知键、行数 <= 500
		if lines := countGuidanceLines(raw); lines > maxGuidanceFileLines {
			return fmt.Errorf("导购清单 %s 行数 %d 超出上限 %d 行", spec.Path, lines, maxGuidanceFileLines)
		}
		records, err := parseGuidanceYAML(raw, spec.Path)
		if err != nil {
			return err
		}

		for _, rec := range records {
			id := strings.TrimSpace(rec.ID)
			if id == "" {
				return fmt.Errorf("%s:%d 存在缺少 id 的导购条目", rec.SourceFile, rec.LineNo)
			}
			if prevFile, dup := seenID[id]; dup {
				return fmt.Errorf("%s:%d 导购清单出现重复模型编号 %s（已在 %s 声明）", rec.SourceFile, rec.LineNo, id, prevFile)
			}
			seenID[id] = rec.SourceFile

			// 门禁 2：零孤儿 ID 且文件赛道名与模型分类严格一致
			idx, exists := cat.byID[id]
			if !exists {
				return fmt.Errorf("%s:%d 发现孤儿导购编号 %s：内置模型目录中不存在该模型", rec.SourceFile, rec.LineNo, id)
			}
			model := cat.models[idx]
			if model.Category != spec.Category {
				return fmt.Errorf("%s:%d 模型 %s 归属赛道不一致：文件赛道为 %s，模型实际分类为 %s",
					rec.SourceFile, rec.LineNo, id, spec.Category, model.Category)
			}

			// 门禁 3~5、7、8：单条导购规范、推荐显卡、商用合规、实测口径与防搜索词污染
			if err := validateSingleSelectionGuide(model, rec.Guide, rec.SourceFile, rec.LineNo); err != nil {
				return err
			}

			cat.models[idx].Guide = rec.Guide.Clone()
			loadedCount++
			if rec.Guide.Tier == GuideTierFlagship {
				flagshipTotal++
				flagshipByCat[model.Category]++
			}
		}
	}

	// 门禁 2（后半）：强制内置校验时必须实现全量双向覆盖
	if enforceBuiltinRules {
		var missing []string
		for _, m := range cat.models {
			if m.Guide == nil {
				missing = append(missing, m.ID)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("选型导购覆盖不完整：共缺少 %d 款内置模型导购条目（如 %s）", len(missing), strings.Join(missing[:min(5, len(missing))], ", "))
		}
		if loadedCount != cat.Len() {
			return fmt.Errorf("选型导购条目总数异常：预期 %d 条，实际加载 %d 条", cat.Len(), loadedCount)
		}
	}

	// 门禁 6：flagship 比例上限（全站 <= 25% 且单赛道 <= max(3, floor(N * 0.25))）
	if err := validateFlagshipQuotas(cat.Len(), flagshipTotal, modelsByCat, flagshipByCat, enforceBuiltinRules); err != nil {
		return err
	}

	return nil
}

// validateSingleSelectionGuide 校验单条导购记录的门禁 3、4、5、7、8。
func validateSingleSelectionGuide(m ModelSpec, g SelectionGuide, sourceFile string, lineNo int) error {
	loc := fmt.Sprintf("%s:%d", sourceFile, lineNo)

	// 门禁 3：枚举、字数、去重与非空校验
	if !validGuideTiers[g.Tier] {
		return fmt.Errorf("%s 模型 %s 的 tier 枚举非法: %q", loc, m.ID, g.Tier)
	}
	if !validCommercialPolicies[g.CommercialUse] {
		return fmt.Errorf("%s 模型 %s 的 commercial_use 枚举非法: %q", loc, m.ID, g.CommercialUse)
	}
	badge := strings.TrimSpace(g.Badge)
	if badge == "" || badge != g.Badge {
		return fmt.Errorf("%s 模型 %s 的 badge 不能为空或含首尾空白", loc, m.ID)
	}
	if n := utf8.RuneCountInString(badge); n < 1 || n > 12 {
		return fmt.Errorf("%s 模型 %s 的 badge 长度必须为 1~12 字，实际 %d 字（%q）", loc, m.ID, n, badge)
	}
	if len(g.BestFor) < 1 || len(g.BestFor) > 3 {
		return fmt.Errorf("%s 模型 %s 的 best_for 必须包含 1~3 项，实际 %d 项", loc, m.ID, len(g.BestFor))
	}
	seenBestFor := make(map[string]bool, len(g.BestFor))
	for _, rawTag := range g.BestFor {
		tag := strings.TrimSpace(rawTag)
		if tag == "" || tag != rawTag {
			return fmt.Errorf("%s 模型 %s 的 best_for 含空标签或首尾空白: %q", loc, m.ID, rawTag)
		}
		if n := utf8.RuneCountInString(tag); n > 12 {
			return fmt.Errorf("%s 模型 %s 的 best_for 单项长度不得超过 12 字，实际 %d 字（%q）", loc, m.ID, n, tag)
		}
		norm := strings.ToLower(tag)
		if seenBestFor[norm] {
			return fmt.Errorf("%s 模型 %s 的 best_for 存在重复项: %q", loc, m.ID, tag)
		}
		seenBestFor[norm] = true
	}
	why := strings.TrimSpace(g.WhyChoose)
	if why == "" || why != g.WhyChoose {
		return fmt.Errorf("%s 模型 %s 的 why_choose 不能为空或含首尾空白", loc, m.ID)
	}
	if n := utf8.RuneCountInString(why); n > 80 {
		return fmt.Errorf("%s 模型 %s 的 why_choose 长度不得超过 80 字，实际 %d 字", loc, m.ID, n)
	}
	avoid := strings.TrimSpace(g.AvoidWhen)
	if avoid == "" || avoid != g.AvoidWhen {
		return fmt.Errorf("%s 模型 %s 的 avoid_when 不能为空或含首尾空白", loc, m.ID)
	}
	if n := utf8.RuneCountInString(avoid); n > 80 {
		return fmt.Errorf("%s 模型 %s 的 avoid_when 长度不得超过 80 字，实际 %d 字", loc, m.ID, n)
	}

	// 门禁 4：recommended_gpus 规范显卡、默认卡必含、Strata 禁 T4、真 NVFP4 仅允许 G4-Blackwell-96GB
	if err := validateGuideRecommendedGPUs(m, g, loc); err != nil {
		return err
	}

	// 门禁 5：commercial_use 与全部 28 种实盘许可证与警示强一致
	if err := validateGuideCommercialUse(m, g, loc); err != nil {
		return err
	}

	// 门禁 7：speed_verified 与实测摘要一致性
	if err := validateGuideSpeedConsistency(m, g, loc); err != nil {
		return err
	}

	// 门禁 8：端到端精确搜索词防污染
	if err := validateGuideSearchPollution(m, g, loc); err != nil {
		return err
	}

	return nil
}

func validateGuideRecommendedGPUs(m ModelSpec, g SelectionGuide, loc string) error {
	if len(g.RecommendedGPUs) == 0 {
		return fmt.Errorf("%s 模型 %s 的 recommended_gpus 至少需要 1 项规范显卡档位", loc, m.ID)
	}
	seenGPU := make(map[string]bool, len(g.RecommendedGPUs))
	for _, gpu := range g.RecommendedGPUs {
		if seenGPU[gpu] {
			return fmt.Errorf("%s 模型 %s 的 recommended_gpus 存在重复显卡档位 %q", loc, m.ID, gpu)
		}
		seenGPU[gpu] = true

		spec, ok := colab.LookupGPUSpec(gpu)
		if !ok || spec.AcceleratorKind != colab.AcceleratorKindGPU {
			return fmt.Errorf("%s 模型 %s 的 recommended_gpus 含非法云端显卡档位 %q", loc, m.ID, gpu)
		}
		if gpu != spec.CanonicalTier {
			return fmt.Errorf("%s 模型 %s 的 recommended_gpus 未使用规范档位名：实际 %q，应为 %q", loc, m.ID, gpu, spec.CanonicalTier)
		}
		if m.Workflow.Engine == string(EngineStrata) && gpu == "T4-16GB" {
			return fmt.Errorf("%s Strata 模型 %s 的 recommended_gpus 禁止包含 T4-16GB", loc, m.ID)
		}
		if m.Workflow.Engine == string(EngineBasalt) && gpu != "G4-Blackwell-96GB" {
			return fmt.Errorf("%s Basalt 引擎模型 %s 的 recommended_gpus 仅允许 G4-Blackwell-96GB，禁止混入 %q", loc, m.ID, gpu)
		}
		if isTrueNVFP4Model(m) && gpu != "G4-Blackwell-96GB" {
			return fmt.Errorf("%s 原生 NVFP4 模型 %s 的 recommended_gpus 仅允许 G4-Blackwell-96GB，禁止混入 %q", loc, m.ID, gpu)
		}
	}
	if !slices.Contains(g.RecommendedGPUs, m.DefaultGPU) {
		return fmt.Errorf("%s 模型 %s 的 recommended_gpus（%v）必须包含默认显卡 %q", loc, m.ID, g.RecommendedGPUs, m.DefaultGPU)
	}
	return nil
}

func validateGuideCommercialUse(m ModelSpec, g SelectionGuide, loc string) error {
	licLow := strings.ToLower(strings.TrimSpace(m.LicenseName))
	warnRaw := strings.TrimSpace(m.Workflow.LicenseWarning)
	warnLow := strings.ToLower(warnRaw)

	isNonCommercial := strings.Contains(licLow, "non-commercial") ||
		strings.Contains(licLow, "research") ||
		strings.HasSuffix(licLow, "-nc") ||
		strings.Contains(licLow, "-nc-") ||
		strings.Contains(licLow, "cc-by-nc") ||
		strings.Contains(licLow, "flux-kommunity") ||
		strings.Contains(licLow, "krea-2-community-license") ||
		strings.Contains(warnLow, "非商用")

	if isNonCommercial {
		if g.CommercialUse != CommercialNonCommercial {
			return fmt.Errorf("%s 模型 %s 属于非商用许可（license=%q, warning=%q），commercial_use 必须为 %q，实际为 %q",
				loc, m.ID, m.LicenseName, warnRaw, CommercialNonCommercial, g.CommercialUse)
		}
		return nil
	}

	isConditional := strings.Contains(licLow, "community") ||
		strings.Contains(licLow, "funasr") ||
		strings.Contains(licLow, "bilibili") ||
		strings.Contains(licLow, "lfm-1.0") ||
		strings.Contains(licLow, "mistral 5 ecosystem") ||
		strings.Contains(licLow, "nvidia-nemotron-open") ||
		strings.Contains(licLow, "hunyuan") ||
		strings.Contains(licLow, "ltx-") ||
		strings.Contains(licLow, "minimax-") ||
		strings.Contains(licLow, "qwen community") ||
		strings.Contains(warnRaw, "营收") ||
		strings.Contains(warnRaw, "月活") ||
		strings.Contains(warnRaw, "商用前") ||
		strings.Contains(warnRaw, "商业授权") ||
		strings.Contains(warnRaw, "有条件商用") ||
		strings.Contains(warnRaw, "商用需核对") ||
		strings.Contains(warnRaw, "严禁托管")

	if isConditional {
		if g.CommercialUse == CommercialFriendly {
			return fmt.Errorf("%s 模型 %s 附带商用限制条款（license=%q, warning=%q），commercial_use 禁止标为 %q",
				loc, m.ID, m.LicenseName, warnRaw, CommercialFriendly)
		}
		return nil
	}

	isPermissive := strings.Contains(licLow, "apache-2.0") ||
		licLow == "mit" ||
		strings.HasPrefix(licLow, "mit ") ||
		strings.HasPrefix(licLow, "mit(") ||
		strings.HasPrefix(licLow, "mit（") ||
		strings.Contains(licLow, "openmdw-1.1") ||
		licLow == "nvidia-open"

	if isPermissive && g.CommercialUse == CommercialNonCommercial {
		return fmt.Errorf("%s 模型 %s 为可商用开放协议（license=%q），commercial_use 禁止误标为 %q",
			loc, m.ID, m.LicenseName, CommercialNonCommercial)
	}
	return nil
}

func validateGuideSpeedConsistency(m ModelSpec, g SelectionGuide, loc string) error {
	l4Measured := strings.EqualFold(strings.TrimSpace(m.Workflow.L4SpeedSource), "measured")
	if l4Measured && !g.SpeedVerified {
		return fmt.Errorf("%s 模型 %s 清单标注 l4_speed_source=measured，导购 speed_verified 必须为 true", loc, m.ID)
	}
	summary := strings.TrimSpace(g.MeasuredSummary)
	if !g.SpeedVerified {
		if summary != "" {
			return fmt.Errorf("%s 模型 %s 的 speed_verified 为 false，禁止填写 measured_summary（实际 %q）", loc, m.ID, g.MeasuredSummary)
		}
		return nil
	}

	if summary == "" || summary != g.MeasuredSummary {
		return fmt.Errorf("%s 模型 %s 的 speed_verified 为 true，必须填写非空且无首尾空白的 measured_summary", loc, m.ID)
	}
	if n := utf8.RuneCountInString(summary); n > 60 {
		return fmt.Errorf("%s 模型 %s 的 measured_summary 长度不得超过 60 字，实际 %d 字", loc, m.ID, n)
	}
	for _, banned := range []string{"估算", "预计"} {
		if strings.Contains(summary, banned) {
			return fmt.Errorf("%s 模型 %s 的 speed_verified 为 true，但 measured_summary 包含未实测措辞 %q（%q）", loc, m.ID, banned, summary)
		}
	}

	if !l4Measured {
		upper := strings.ToUpper(summary)
		hasCardHint := false
		for _, card := range []string{"G4", "A100", "H100", "T4"} {
			if strings.Contains(upper, card) {
				hasCardHint = true
				break
			}
		}
		if !hasCardHint {
			return fmt.Errorf("%s 模型 %s 非 L4 实测来源（l4_speed_source=%q）却标 speed_verified=true，measured_summary 必须显式标明实际卡型（如 G4/A100/H100/T4），实际 %q",
				loc, m.ID, m.Workflow.L4SpeedSource, summary)
		}
		compact := strings.ReplaceAll(upper, " ", "")
		for _, fakeL4 := range []string{"L4实测", "L4真机实测", "L4单卡实测", "L4-24GB实测"} {
			if strings.Contains(compact, fakeL4) {
				return fmt.Errorf("%s 模型 %s 的 l4_speed_source=%q，禁止在 measured_summary 中宣称 %q（%q）",
					loc, m.ID, m.Workflow.L4SpeedSource, fakeL4, summary)
			}
		}
	}
	return nil
}

func validateGuideSearchPollution(m ModelSpec, g SelectionGuide, loc string) error {
	selfIdentity := strings.ToLower(m.ID + " " + m.Name + " " + m.ModelRepo)
	texts := make([]string, 0, 4+len(g.BestFor))
	texts = append(texts, g.Badge, g.WhyChoose, g.AvoidWhen, g.MeasuredSummary)
	texts = append(texts, g.BestFor...)

	for _, tok := range guideSearchPollutionTokens {
		lowTok := strings.ToLower(tok)
		if strings.Contains(selfIdentity, lowTok) {
			continue
		}
		for _, text := range texts {
			if strings.Contains(strings.ToLower(text), lowTok) {
				return fmt.Errorf("%s 模型 %s 的导购文案禁止提及非本款端到端精确搜索词 %q（命中文本 %q）", loc, m.ID, tok, text)
			}
		}
	}
	return nil
}

func validateFlagshipQuotas(totalModels, flagshipTotal int, modelsByCat, flagshipByCat map[Category]int, enforceTotalRatio bool) error {
	if enforceTotalRatio && totalModels > 0 {
		globalLimit := totalModels / 4
		if flagshipTotal > globalLimit {
			return fmt.Errorf("全站 flagship 首推数量 %d 超出 25%% 上限（最多 %d 款 / 总计 %d 款）",
				flagshipTotal, globalLimit, totalModels)
		}
	}
	for _, spec := range guidanceManifestOrder {
		cat := spec.Category
		catTotal := modelsByCat[cat]
		if catTotal == 0 {
			continue
		}
		catLimit := max(3, catTotal/4)
		if got := flagshipByCat[cat]; got > catLimit {
			return fmt.Errorf("赛道 %s 的 flagship 首推数量 %d 超出上限 %d（赛道共 %d 款，规则 max(3, floor(N*0.25))）",
				cat, got, catLimit, catTotal)
		}
	}
	return nil
}
