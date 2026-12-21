// 包 catalog 提供内嵌声明式 YAML 模型清单加载、启动期强校验与幂等入库同步。
package catalog

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"math"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

//go:embed models/*.yaml
var embeddedModelsFS embed.FS

// ExpectedBuiltinCount 为 2026-12 精选全模态内置模型强制预期数量（llm=18、uncensored=13、image=17、video=8、audio=18）。
const ExpectedBuiltinCount = 74

const (
	// builtinVRAMHardLimitRatio 为内置模型在默认云卡真机物理可用显存上的通用安全红线比例（92%）。
	builtinVRAMHardLimitRatio = 0.92
	// builtinVLLMPoolLimitRatio 为 vLLM 引擎在默认云卡真机物理可用显存上的预留池上限比例（90%）。
	builtinVLLMPoolLimitRatio = 0.90
)

var manifestOrder = []string{
	"models/llm.yaml",
	"models/uncensored.yaml",
	"models/image.yaml",
	"models/video.yaml",
	"models/audio.yaml",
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
	EngineDiffusersImage: true,
	EngineDiffusersVideo: true,
	EngineTTSServer:      true,
	EngineAudioServer:    true,
}

// Load 加载并强校验编译期内嵌的全部 74 款内置模型清单。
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
	return nil
}

// validateBuiltinInvariants 强校验 74 款模型全量与核心旗舰不变量。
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
		"model-muse-glimmer-15-30b-uncensored-gguf",
	} {
		if _, ok := cat.Get(museID); !ok {
			return fmt.Errorf("缺少核心 2026-12 智能体旗舰 %s", museID)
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
	for _, asrID := range []string{"model-qwen3-asr-1.7b", "model-qwen3-asr-0.6b", "model-funasr-sensevoice-small"} {
		spec, ok := cat.Get(asrID)
		if !ok || spec.Protocol() != ProtocolAudioTranscriptions {
			return fmt.Errorf("缺少核心 2026 语音转写旗舰 %s 或协议异常", asrID)
		}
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

// EmbeddedFiles 返回全部内嵌模型清单路径与字节内容（供静态与行尾检查单测使用）。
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
