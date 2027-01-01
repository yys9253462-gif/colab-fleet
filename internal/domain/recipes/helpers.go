// 包 recipes 的数据库行扫描、工作流参数抽取、导出脱敏与输入安全校验辅助函数。
package recipes

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRecipeRow(sc rowScanner) (RecipeOut, error) {
	var (
		out     RecipeOut
		builtin int
		wfRaw   string
		epRaw   string
	)
	err := sc.Scan(
		&out.ID, &out.Name, &out.Category, &out.Description, &builtin, &out.DefaultGPU,
		&out.EstimatedVRAMGB, &out.EstimatedDiskGB, &out.ModelRepo, &out.LicenseName,
		&out.ParamsB, &out.DefaultQuant, &out.ReleaseLabel, &out.SourceURL,
		&wfRaw, &epRaw, &out.CreatedAt, &out.UpdatedAt,
	)
	if err != nil {
		return RecipeOut{}, err
	}
	out.Builtin = builtin == 1
	out.WorkflowJSON = map[string]any{}
	_ = json.Unmarshal([]byte(wfRaw), &out.WorkflowJSON)
	if out.WorkflowJSON == nil {
		out.WorkflowJSON = map[string]any{}
	}
	out.RequiresHFToken = extractBoolParam(out.WorkflowJSON, "gated_access")
	populateStrataRecipeDerivedFields(&out)
	out.ExtractedParams = []map[string]any{}
	_ = json.Unmarshal([]byte(epRaw), &out.ExtractedParams)
	if out.ExtractedParams == nil {
		out.ExtractedParams = []map[string]any{}
	}
	out.DefaultVRAMGB = EstimateDynamicVRAMGB(out, nil)
	return out, nil
}

var nonFormWorkflowKeys = map[string]bool{
	"install_script": true, "start_command": true, "health_path": true,
	"service_port": true, "packages": true, "pipeline_kind": true,
	"ignore_patterns": true, "engine": true, "gateway_protocol": true,
	"gated_access":   true,
	"l4_speed_label": true, "l4_speed_source": true, "l4_ttft_label": true, "vram_ledger": true,
	"l4_tier_status": true, "license_warning": true, "fixed_sigmas": true, "co_resident_group": true,
	"lora_repo": true, "lora_weight_name": true, "batch_size": true,
	"allow_patterns": true, "base_repo": true, "aux_repos": true, "guidance_scale": true,
	"strata_family": true, "strata_variant": true, "companion_repo": true,
	"min_ram_gb": true, "low_ram_min_gb": true, "companion_disk_gb": true, "table_disk_gb": true,
}

var paramLabelMap = map[string]string{
	"model_id": "开源模型仓库标识", "quantization": "动态量化方式", "quant_tag": "GGUF 量化档位",
	"max_model_len": "最大上下文长度", "ctx_size": "上下文窗口大小", "ngl": "显卡卸载层数", "gpu_layers": "显卡卸载层数",
	"parallel_slots": "并发推理槽位", "flash_attn": "闪存注意力开关",
	"kv_cache_type": "KV 缓存量化精度", "kv_cache_dtype": "vLLM 键值缓存精度",
	"moe_backend": "MoE 专家计算后端",
	"low_ram_mode": "低内存专家映射模式", "strata_variant": "Strata 权重档位",
	"strata_family": "Strata 引擎家族", "companion_repo": "伴生组件仓库",
	"basalt_variant": "Basalt 权重档位", "basalt_drafter": "Basalt 内置投机解码器",
	"basalt_ple_io": "PLE 词表读取模式", "max_running": "最大并发推理路数",
	"spec_dflash": "DFlash 投机加速", "flashinfer_autotune": "核函数自调优模式",
	"spec_mode": "投机解码模式", "spec_draft_n_max": "投机单步最大词元",
	"n_cpu_moe": "MoE 专家内存卸载层", "mmproj": "视觉投影开关", "uncensored_lora": "无审查 LoRA 开关", "vision_mode": "多模态视觉看图",
	"reasoning_format": "思考解析格式", "reasoning_effort": "默认思考强度", "reasoning_budget": "思考词元预算",
	"port": "服务监听端口", "steps": "推理步数", "frames": "生成帧数", "fps": "视频帧率",
	"resolution": "输出分辨率", "voice": "默认音色或曲风",
	"sage_attention": "SageAttention 注意力加速", "fast_fp8_matmul": "FP8 矩阵乘加速（--fast）",
	"torch_compile": "torch.compile 图编译（可选）", "teacache": "TeaCache 跨步缓存（可选）",
	"vae_tiling": "VAE 分块解码防爆显存", "vae_slicing": "VAE 切片解码省显存", "encoder_offload": "文本编码器分时卸载",
	"prompt_upsampler": "提示词扩写器模式", "audio_backend": "音频推理引擎后端",
	"max_num_seqs": "最大流式并发路数", "stream_chunked": "流式分块首包加速",
	"compute_type": "计算精度（CTranslate2）", "vad_filter": "语音活动检测（VAD）",
	"beam_size": "解码束宽", "batch_size": "批处理大小", "max_concurrent": "最大并发转写数",
	"co_resident": "同卡共驻降池护栏",
}

func extractTunableParams(wf map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(wf))
	for k, v := range wf {
		if nonFormWorkflowKeys[k] || isSensitiveKey(k) {
			continue
		}
		typ := "string"
		switch v.(type) {
		case int, int64, float64:
			typ = "number"
		case bool:
			typ = "boolean"
		case string:
			typ = "string"
		default:
			continue
		}
		label := paramLabelMap[k]
		if label == "" {
			label = k
		}
		out = append(out, map[string]any{
			"key":     k,
			"label":   label,
			"type":    typ,
			"default": v,
		})
	}
	return out
}

// boundarySecretKVRe 补齐等号或冒号紧邻词边界形式的敏感键值对脱敏（如嵌套日志中的 xxx=client_secret=... 或 hf_token=...）。
var boundarySecretKVRe = regexp.MustCompile(`(?i)(\b(?:x-api-key|client_secret|access_token|refresh_token|hf_token|huggingface_hub_token)[ \t]*[:=][ \t]*)(?:\[已脱敏\]|[^\s&,'";]+)`)

// redactSecrets 复用全局统一的 core.RedactSecrets 对远端报错、日志及配方导出文本中的全类凭据执行脱敏，并清理空字节与非法 UTF-8。
func redactSecrets(raw string) string {
	if raw == "" {
		return ""
	}
	clean := strings.ReplaceAll(strings.ToValidUTF8(raw, ""), "\x00", "")
	clean = core.RedactSecrets(clean)
	return boundarySecretKVRe.ReplaceAllString(clean, "${1}[已脱敏]")
}

func isSensitiveKey(keyHint string) bool {
	lk := strings.ToLower(keyHint)
	for _, kw := range []string{"token", "secret", "password", "api_key", "apikey", "credential", "cookie", "authorization"} {
		if strings.Contains(lk, kw) {
			return true
		}
	}
	return false
}

func sanitizeExportParams(items []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		cp := make(map[string]any, len(item))
		keyName := toString(item["key"])
		sensitive := isSensitiveKey(keyName)
		for k, val := range item {
			if sensitive && k == "default" {
				cp[k] = "[已脱敏]"
			} else {
				cp[k] = sanitizeExportAny(val, k)
			}
		}
		out = append(out, cp)
	}
	return out
}

func sanitizeExportAny(v any, keyHint string) any {
	if isSensitiveKey(keyHint) {
		return "[已脱敏]"
	}
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = sanitizeExportAny(val, k)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, val := range x {
			cp[i] = sanitizeExportAny(val, keyHint)
		}
		return cp
	case string:
		return redactSecrets(x)
	default:
		return v
	}
}

func hasDisallowedControl(s string, allowNewline bool) bool {
	for _, r := range s {
		if r == 0x7F {
			return true
		}
		if r < 0x20 {
			if allowNewline && (r == '\n' || r == '\r' || r == '\t') {
				continue
			}
			return true
		}
	}
	return false
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("来源链接仅允许合法 http 或 https 地址")
	}
	if u.User != nil {
		return fmt.Errorf("来源链接严禁内嵌账号密码凭据")
	}
	return nil
}

func validateRuntimeTuning(cfg *RuntimeTuningConfig, protocol string) error {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	isChat := proto == "" || proto == "openai-chat"
	if isChat {
		if cfg.ThinkingMode == "" {
			cfg.ThinkingMode = "auto"
		}
		if cfg.ThinkingMode != "auto" && cfg.ThinkingMode != "on" && cfg.ThinkingMode != "off" {
			return fmt.Errorf("%w: thinking_mode 仅支持 auto/on/off", ErrBadRequest)
		}
		if cfg.ReasoningEffort != nil {
			eff := strings.ToLower(strings.TrimSpace(*cfg.ReasoningEffort))
			switch eff {
			case "", "none", "minimal", "low", "medium", "high", "xhigh":
				cfg.ReasoningEffort = &eff
			default:
				return fmt.Errorf("%w: reasoning_effort 仅支持 none/minimal/low/medium/high/xhigh", ErrBadRequest)
			}
		}
		if cfg.ReasoningBudget != nil && (*cfg.ReasoningBudget < -1 || *cfg.ReasoningBudget > 131072) {
			return fmt.Errorf("%w: reasoning_budget 必须在 -1~131072 之间", ErrBadRequest)
		}
	} else {
		// 非对话模态（图像/视频/音频）不携带思考开关及思考扩展字段，避免保存时污染配置
		if cfg.ThinkingMode != "" && cfg.ThinkingMode != "auto" && cfg.ThinkingMode != "on" && cfg.ThinkingMode != "off" {
			return fmt.Errorf("%w: thinking_mode 仅支持 auto/on/off", ErrBadRequest)
		}
		cfg.ThinkingMode = ""
		if cfg.ReasoningEffort != nil {
			eff := strings.ToLower(strings.TrimSpace(*cfg.ReasoningEffort))
			switch eff {
			case "", "none", "minimal", "low", "medium", "high", "xhigh":
				cfg.ReasoningEffort = nil
			default:
				return fmt.Errorf("%w: reasoning_effort 仅支持 none/minimal/low/medium/high/xhigh", ErrBadRequest)
			}
		}
		if cfg.ReasoningBudget != nil {
			if *cfg.ReasoningBudget < -1 || *cfg.ReasoningBudget > 131072 {
				return fmt.Errorf("%w: reasoning_budget 必须在 -1~131072 之间", ErrBadRequest)
			}
			cfg.ReasoningBudget = nil
		}
	}
	if cfg.Preset != nil {
		preset := strings.ToLower(strings.TrimSpace(*cfg.Preset))
		valid := preset == "" || preset == "balanced"
		if isChat {
			valid = valid || preset == "coding" || preset == "creative" || preset == "fast_no_think"
		} else {
			valid = valid || preset == "fast" || preset == "high_quality"
		}
		if !valid {
			return fmt.Errorf("%w: 当前协议不支持该热调预设", ErrBadRequest)
		}
		cfg.Preset = &preset
	}
	if cfg.Resolution != nil && strings.TrimSpace(*cfg.Resolution) != "" {
		// 与网关 parseResolutionWH 一致，避免保存后被静默忽略。
		raw := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(*cfg.Resolution)), "×", "x")
		x, y, ok := strings.Cut(raw, "x")
		w, we := strconv.Atoi(strings.TrimSpace(x))
		h, he := strconv.Atoi(strings.TrimSpace(y))
		if !ok || we != nil || he != nil || w < 256 || h < 256 || w > 2048 || h > 2048 {
			return fmt.Errorf("%w: 分辨率宽高应在 256~2048 之间", ErrBadRequest)
		}
		formatted := fmt.Sprintf("%dx%d", w, h)
		cfg.Resolution = &formatted
	}
	if cfg.TopP != nil && !(*cfg.TopP >= 0 && *cfg.TopP <= 1) || cfg.TopK != nil && *cfg.TopK < -1 || cfg.PresencePenalty != nil && !(*cfg.PresencePenalty >= -2 && *cfg.PresencePenalty <= 2) || cfg.MaxTokens != nil && *cfg.MaxTokens < 1 || cfg.GuidanceScale != nil && !(*cfg.GuidanceScale >= 0 && *cfg.GuidanceScale <= 30) {
		return fmt.Errorf("%w: 请检查 top_p（0~1）、top_k（至少 -1）、presence_penalty（-2~2）、max_tokens（正整数）和 guidance_scale（0~30）", ErrBadRequest)
	}
	if cfg.Temperature != nil && (*cfg.Temperature < 0 || *cfg.Temperature > 2.0) {
		return fmt.Errorf("%w: temperature 必须在 0~2 之间", ErrBadRequest)
	}
	if cfg.Steps != nil && (*cfg.Steps < 1 || *cfg.Steps > 200) {
		return fmt.Errorf("%w: steps 必须在 1~200 之间", ErrBadRequest)
	}
	if cfg.Frames != nil && (*cfg.Frames < 9 || *cfg.Frames > 362) {
		return fmt.Errorf("%w: frames 必须在 9~362 之间", ErrBadRequest)
	}
	if cfg.FPS != nil && (*cfg.FPS < 4 || *cfg.FPS > 60) {
		return fmt.Errorf("%w: fps 必须在 4~60 之间", ErrBadRequest)
	}
	if cfg.N != nil && (*cfg.N < 1 || *cfg.N > 4) {
		return fmt.Errorf("%w: n 必须在 1~4 之间", ErrBadRequest)
	}
	if cfg.NegativePrompt != nil {
		neg := strings.TrimSpace(*cfg.NegativePrompt)
		if utf8.RuneCountInString(neg) > 4000 {
			return fmt.Errorf("%w: negative_prompt 反向提示词最长允许 4000 字符", ErrBadRequest)
		}
		cfg.NegativePrompt = &neg
	}
	if cfg.Voice != nil && utf8.RuneCountInString(*cfg.Voice) > 512 {
		return fmt.Errorf("%w: voice 曲风/音色描述最长允许 512 字符", ErrBadRequest)
	}
	if cfg.Instructions != nil {
		ins := strings.TrimSpace(*cfg.Instructions)
		if utf8.RuneCountInString(ins) > 512 {
			return fmt.Errorf("%w: instructions 音色/方言控制指令最长允许 512 字符", ErrBadRequest)
		}
		cfg.Instructions = &ins
	}
	if cfg.Speed != nil && (*cfg.Speed < 0.25 || *cfg.Speed > 4.0) {
		return fmt.Errorf("%w: speed 必须在 0.25~4.0 之间", ErrBadRequest)
	}
	if cfg.ResponseFormat != nil {
		rf := strings.ToLower(strings.TrimSpace(*cfg.ResponseFormat))
		if proto == "audio-transcriptions" {
			if rf != "json" && rf != "verbose_json" && rf != "text" && rf != "srt" && rf != "vtt" {
				return fmt.Errorf("%w: 语音转写 response_format 仅支持 json、verbose_json、text、srt 或 vtt", ErrBadRequest)
			}
		} else if rf != "wav" && rf != "mp3" {
			return fmt.Errorf("%w: response_format 仅支持 wav 或 mp3", ErrBadRequest)
		}
		cfg.ResponseFormat = &rf
	}
	return nil
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// validateNoSensitiveParams 拦截通过开放 params 映射误传的敏感凭据键及平台内部保留键，防止明文落库 params_json 或外部伪造内部渲染信号。
func validateNoSensitiveParams(params map[string]any) error {
	for k := range params {
		clean := strings.TrimSpace(k)
		if strings.HasPrefix(strings.ToLower(clean), "__nexus_") {
			return fmt.Errorf("%w: 参数 %q 属于平台内部保留字段，禁止通过外部请求传入", ErrBadRequest, clean)
		}
		if isSensitiveKey(k) {
			return fmt.Errorf("%w: 参数 %q 属于敏感凭据字段，严禁通过 params 传入；如需配置访问令牌请使用专用安全字段", ErrBadRequest, clean)
		}
	}
	return nil
}

// validateMediaNumericParams 校验用户显式传入的 steps/frames/fps 数值合法性与上下界，避免非法值被静默回退或截断。
func validateMediaNumericParams(params map[string]any) error {
	checkIntRange := func(key string, minVal, maxVal int) error {
		raw, exists := params[key]
		if !exists || raw == nil {
			return nil
		}
		f, ok := toFloat(raw)
		if !ok || f != float64(int(f)) || int(f) < minVal || int(f) > maxVal {
			return fmt.Errorf("%w: %s 必须是 %d~%d 之间的整数", ErrBadRequest, key, minVal, maxVal)
		}
		return nil
	}
	if err := checkIntRange("steps", 1, 200); err != nil {
		return err
	}
	if err := checkIntRange("frames", 9, 362); err != nil {
		return err
	}
	if err := checkIntRange("fps", 4, 60); err != nil {
		return err
	}
	if _, err := parseLlamaParallelSlots(params, nil); err != nil {
		return err
	}
	if _, err := parseLlamaReasoningBudget(params, nil); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "flash_attn", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "reasoning_format", []string{"auto", "deepseek", "deepseek-legacy", "none"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "reasoning_effort", []string{"low", "medium", "high", "xhigh", "minimal", "none"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "kv_cache_type", []string{"auto", "off", "none", "q8_0", "q8_0_q4_0", "q8_0/q4_0", "auto_128k_q4", "q4_0", "q4_1", "f16", "bf16", "int8", "k8v4", "k8v5", "fp16", "fp8", "fp4", "nvfp4"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "kv_cache_dtype", []string{"auto", "fp8", "nvfp4"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "moe_backend", []string{"auto", "b12x", "flashinfer_trtllm", "flashinfer_cutlass", "flashinfer_cutedsl", "triton", "batched_triton", "marlin"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "flashinfer_autotune", []string{"fast_start", "max_throughput"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "spec_dflash", []string{"auto", "on", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "spec_mode", []string{"auto", "on", "dflash", "dflash2", "dfly2.1", "dspark", "mtp", "dmtp5", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "low_ram_mode", []string{"auto", "on", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "strata_family", []string{"q4_lite", "nemochonk", "qwen38", "hy4", "ling32", "dsv41"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "basalt_variant", []string{"nvfp4", "mxfp8", "stq-3.50bpw", "stq-3.00bpw", "stq-2.50bpw", "stq-2.00bpw"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "basalt_drafter", []string{"dflash2", "dmtp", "mtp", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "basalt_ple_io", []string{"ram", "direct", "none"}); err != nil {
		return err
	}
	if _, err := parseLlamaSpecDraftNMax(params, nil); err != nil {
		return err
	}
	if err := validateLlamaNCPUMoEParam(params); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "mmproj", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "uncensored_lora", []string{"on", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "vision_mode", []string{"off", "on", "dynamic"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "sage_attention", []string{"on", "off", "force", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "fast_fp8_matmul", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "torch_compile", []string{"on", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "teacache", []string{"on", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "vae_tiling", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "vae_slicing", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "encoder_offload", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "prompt_upsampler", []string{"on", "off", "required", "w4a8_required", "w4a8"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "audio_backend", []string{"native", "vllm-omni", "sglang-omni", "faster-whisper"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "stream_chunked", []string{"on", "off"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "compute_type", []string{"float16", "int8_float16", "int8", "bfloat16", "float32"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "vad_filter", []string{"on", "off", "auto"}); err != nil {
		return err
	}
	if err := validateLlamaEnumParam(params, "co_resident", []string{"on", "off", "auto", "true", "false", "1", "0"}); err != nil {
		return err
	}
	if err := checkIntRange("beam_size", 1, 10); err != nil {
		return err
	}
	if err := checkIntRange("batch_size", 1, 64); err != nil {
		return err
	}
	if err := checkIntRange("max_concurrent", 1, 16); err != nil {
		return err
	}
	if err := checkIntRange("max_num_seqs", 1, 1024); err != nil {
		return err
	}
	if err := checkIntRange("max_running", 1, 32); err != nil {
		return err
	}
	return nil
}

// parseLlamaSpecDraftNMax 解析投机解码单步草稿上限（0 或省略表示按模式默认，显式支持 1..32）。
func parseLlamaSpecDraftNMax(params, wf map[string]any) (int, error) {
	var raw any
	var exists bool
	if params != nil {
		raw, exists = params["spec_draft_n_max"]
	}
	if (!exists || raw == nil) && wf != nil {
		raw, exists = wf["spec_draft_n_max"]
	}
	if !exists || raw == nil {
		return 0, nil
	}
	if s, ok := raw.(string); ok {
		clean := strings.TrimSpace(s)
		if clean == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(clean)
		if err != nil || n < 0 || n > 32 {
			return 0, fmt.Errorf("%w: spec_draft_n_max 必须是 0~32 之间的整数", ErrBadRequest)
		}
		return n, nil
	}
	f, ok := toFloat(raw)
	if !ok || f != float64(int(f)) || int(f) < 0 || int(f) > 32 {
		return 0, fmt.Errorf("%w: spec_draft_n_max 必须是 0~32 之间的整数", ErrBadRequest)
	}
	return int(f), nil
}

func validateLlamaNCPUMoEParam(params map[string]any) error {
	if params == nil {
		return nil
	}
	raw, exists := params["n_cpu_moe"]
	if !exists || raw == nil {
		return nil
	}
	val := strings.ToLower(strings.TrimSpace(toString(raw)))
	if val == "" || val == "auto" || val == "off" {
		return nil
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 || n > 128 {
		return fmt.Errorf("%w: n_cpu_moe 仅支持 auto/off 或 0~128 整数", ErrBadRequest)
	}
	return nil
}

// parseLlamaParallelSlots 解析 llama-server 并发槽位数（支持缺省/auto/0 表示自动，或 1..16 正整数）。
func parseLlamaParallelSlots(params, wf map[string]any) (int, error) {
	var raw any
	var exists bool
	if params != nil {
		raw, exists = params["parallel_slots"]
	}
	if (!exists || raw == nil) && wf != nil {
		raw, exists = wf["parallel_slots"]
	}
	if !exists || raw == nil {
		return 0, nil
	}
	if s, ok := raw.(string); ok {
		clean := strings.ToLower(strings.TrimSpace(s))
		if clean == "" || clean == "auto" {
			return 0, nil
		}
		n, err := strconv.Atoi(clean)
		if err != nil || n < 0 || n > 16 {
			return 0, fmt.Errorf("%w: parallel_slots 必须为 auto 或 0~16 之间的整数", ErrBadRequest)
		}
		return n, nil
	}
	f, ok := toFloat(raw)
	if !ok || f != float64(int(f)) || int(f) < 0 || int(f) > 16 {
		return 0, fmt.Errorf("%w: parallel_slots 必须为 auto 或 0~16 之间的整数", ErrBadRequest)
	}
	return int(f), nil
}

// parseLlamaReasoningBudget 解析 llama-server 思考词元预算（缺省返回 nil，支持 -1..131072 整数，含 0 关闭）。
func parseLlamaReasoningBudget(params, wf map[string]any) (*int, error) {
	var raw any
	var exists bool
	if params != nil {
		raw, exists = params["reasoning_budget"]
	}
	if (!exists || raw == nil) && wf != nil {
		raw, exists = wf["reasoning_budget"]
	}
	if !exists || raw == nil {
		return nil, nil
	}
	if s, ok := raw.(string); ok {
		clean := strings.TrimSpace(s)
		if clean == "" {
			return nil, nil
		}
		n, err := strconv.Atoi(clean)
		if err != nil || n < -1 || n > 131072 {
			return nil, fmt.Errorf("%w: reasoning_budget 必须是 -1~131072 之间的整数", ErrBadRequest)
		}
		return &n, nil
	}
	f, ok := toFloat(raw)
	if !ok || f != float64(int(f)) || int(f) < -1 || int(f) > 131072 {
		return nil, fmt.Errorf("%w: reasoning_budget 必须是 -1~131072 之间的整数", ErrBadRequest)
	}
	n := int(f)
	return &n, nil
}

func validateLlamaEnumParam(params map[string]any, key string, allowed []string) error {
	if params == nil {
		return nil
	}
	raw, exists := params[key]
	if !exists || raw == nil {
		return nil
	}
	val := strings.ToLower(strings.TrimSpace(toString(raw)))
	if val == "" {
		return nil
	}
	for _, a := range allowed {
		if val == a {
			return nil
		}
	}
	return fmt.Errorf("%w: %s 仅支持 %s", ErrBadRequest, key, strings.Join(allowed, "/"))
}

// validateStrataNativeSpecMode 在部署与重配前置阶段强拦截 Strata native IQ 索引包（q4_lite/qwen38）关闭投机解码：
// 底层 C++ 引擎对 native IQ 包硬要求 --spec >= 2，严禁静默覆盖用户已关闭的选项，必须明确返回 400 引导改选 auto/mtp。
func validateStrataNativeSpecMode(rec RecipeOut, params map[string]any) error {
	if ResolveAdapter(rec).EngineKind() != "strata" {
		return nil
	}
	fam := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "strata_family", "")))
	if fam != "q4_lite" && fam != "qwen38" {
		return nil
	}
	variant := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "strata_variant", rec.DefaultQuant)))
	if strings.HasSuffix(variant, ".strata") {
		return nil
	}
	specMode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "spec_mode", "auto")))
	if specMode == "off" {
		return fmt.Errorf("%w: Strata native 索引包（%s）受底层引擎硬约束必须启用 --spec >= 2，不支持将投机解码设为 off（不会静默开启）；请改选 auto 或 mtp 后重试", ErrBadRequest, fam)
	}
	return nil
}
