// 包 catalog 的零外部依赖 YAML 1.2 子集解析器，用于解析声明式内嵌模型清单。
package catalog

import (
	"fmt"
	"strconv"
	"strings"
)

// parseModelsYAML 解析包含顶层 models 序列的标准声明式 YAML 文件为模型列表。
func parseModelsYAML(src, filename string) ([]ModelSpec, error) {
	if strings.ContainsRune(src, '\r') {
		return nil, fmt.Errorf("%s 包含非法回车符 CR，请统一使用纯 LF 换行", filename)
	}
	lines := strings.Split(src, "\n")
	var models []ModelSpec
	var cur *ModelSpec
	inModels := false
	section := "" // "", "workflow", "extracted_params"

	flush := func() {
		if cur != nil {
			if cur.Workflow.ServicePort == 0 && cur.Workflow.Port > 0 {
				cur.Workflow.ServicePort = cur.Workflow.Port
			}
			if strings.TrimSpace(cur.Workflow.HealthPath) == "" {
				switch cur.Workflow.Engine {
				case string(EngineVLLM), string(EngineLlamaServer):
					cur.Workflow.HealthPath = "/v1/models"
				case string(EngineStrata), string(EngineBasalt):
					cur.Workflow.HealthPath = "/health"
				}
			}
			models = append(models, *cur)
			cur = nil
		}
	}

	for idx, raw := range lines {
		lineNo := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := countLeadingSpaces(raw)
		if indent < len(raw) && raw[indent] == '\t' {
			return nil, fmt.Errorf("%s:%d 不允许使用制表符缩进", filename, lineNo)
		}

		if indent == 0 {
			if trimmed == "models:" {
				inModels = true
				continue
			}
			return nil, fmt.Errorf("%s:%d 顶层仅允许声明 models 列表，实际为 %q", filename, lineNo, trimmed)
		}
		if !inModels {
			return nil, fmt.Errorf("%s:%d 在 models 声明之前出现缩进内容", filename, lineNo)
		}

		// 模型条目起始行（2 空格缩进的 "- key: val"）
		if indent == 2 && strings.HasPrefix(trimmed, "- ") {
			flush()
			cur = &ModelSpec{}
			section = ""
			rest := strings.TrimSpace(trimmed[2:])
			if rest != "" {
				k, v, err := splitKeyValue(rest, filename, lineNo)
				if err != nil {
					return nil, err
				}
				if err := applyModelField(cur, k, v, filename, lineNo); err != nil {
					return nil, err
				}
			}
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("%s:%d 缺少模型条目起始标记 '- '", filename, lineNo)
		}

		// 模型一级字段（4 空格缩进）
		if indent == 4 {
			if trimmed == "workflow:" {
				section = "workflow"
				continue
			}
			if trimmed == "extracted_params:" {
				section = "extracted_params"
				continue
			}
			section = ""
			k, v, err := splitKeyValue(trimmed, filename, lineNo)
			if err != nil {
				return nil, err
			}
			if err := applyModelField(cur, k, v, filename, lineNo); err != nil {
				return nil, err
			}
			continue
		}

		// 二级字段（6 空格缩进）：workflow 字段或 extracted_params 列表项
		if indent == 6 {
			switch section {
			case "workflow":
				k, v, err := splitKeyValue(trimmed, filename, lineNo)
				if err != nil {
					return nil, err
				}
				if err := applyWorkflowField(&cur.Workflow, k, v, filename, lineNo); err != nil {
					return nil, err
				}
			case "extracted_params":
				if !strings.HasPrefix(trimmed, "- ") {
					return nil, fmt.Errorf("%s:%d extracted_params 条目必须以 '- ' 开头", filename, lineNo)
				}
				itemText := strings.TrimSpace(trimmed[2:])
				p, err := parseInlineParamMap(itemText, filename, lineNo)
				if err != nil {
					return nil, err
				}
				cur.ExtractedParams = append(cur.ExtractedParams, p)
			default:
				return nil, fmt.Errorf("%s:%d 出现未预期的 6 空格缩进字段 %q", filename, lineNo, trimmed)
			}
			continue
		}

		return nil, fmt.Errorf("%s:%d 不支持的缩进层级 %d", filename, lineNo, indent)
	}
	flush()
	return models, nil
}

func countLeadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func splitKeyValue(text, filename string, lineNo int) (string, string, error) {
	colon := strings.IndexByte(text, ':')
	if colon <= 0 {
		return "", "", fmt.Errorf("%s:%d 键值格式非法: %q", filename, lineNo, text)
	}
	key := strings.TrimSpace(text[:colon])
	val := strings.TrimSpace(text[colon+1:])
	return key, val, nil
}

func parseYAMLScalarString(raw, filename string, lineNo int) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		unq, err := strconv.Unquote(s)
		if err != nil {
			return "", fmt.Errorf("%s:%d 双引号字符串转义非法: %w", filename, lineNo, err)
		}
		return unq, nil
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	return s, nil
}

func parseYAMLAny(raw, filename string, lineNo int) (any, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" || s == "~" {
		return nil, nil
	}
	if s == "true" {
		return true, nil
	}
	if s == "false" {
		return false, nil
	}
	if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
		return parseYAMLScalarString(s, filename, lineNo)
	}
	if s[0] == '[' && s[len(s)-1] == ']' {
		return parseYAMLFlowStringList(s, filename, lineNo)
	}
	if iv, err := strconv.Atoi(s); err == nil {
		return iv, nil
	}
	if fv, err := strconv.ParseFloat(s, 64); err == nil {
		return fv, nil
	}
	return s, nil
}

func parseYAMLFlowStringList(raw, filename string, lineNo int) ([]string, error) {
	s := strings.TrimSpace(raw)
	if len(s) < 2 || s[0] != '[' || s[len(s)-1] != ']' {
		return nil, fmt.Errorf("%s:%d 列表格式非法，期望 [...] 实际 %q", filename, lineNo, raw)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []string{}, nil
	}
	parts, err := splitFlowItems(inner, filename, lineNo)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v, err := parseYAMLScalarString(p, filename, lineNo)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func splitFlowItems(inner, filename string, lineNo int) ([]string, error) {
	var parts []string
	var cur strings.Builder
	inDouble := false
	inSingle := false
	escaped := false
	bracketDepth := 0

	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case '[':
			bracketDepth++
			cur.WriteByte(ch)
		case ']':
			bracketDepth--
			if bracketDepth < 0 {
				return nil, fmt.Errorf("%s:%d 方括号不匹配", filename, lineNo)
			}
			cur.WriteByte(ch)
		case ',':
			if bracketDepth == 0 {
				parts = append(parts, strings.TrimSpace(cur.String()))
				cur.Reset()
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	if inDouble || inSingle || bracketDepth != 0 {
		return nil, fmt.Errorf("%s:%d 行内结构未正确闭合", filename, lineNo)
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		parts = append(parts, tail)
	}
	return parts, nil
}

func parseInlineParamMap(raw, filename string, lineNo int) (ParamSpec, error) {
	s := strings.TrimSpace(raw)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return ParamSpec{}, fmt.Errorf("%s:%d 参数条目必须为行内映射 {...}", filename, lineNo)
	}
	pairs, err := splitFlowItems(strings.TrimSpace(s[1:len(s)-1]), filename, lineNo)
	if err != nil {
		return ParamSpec{}, err
	}
	var p ParamSpec
	for _, pair := range pairs {
		k, v, err := splitKeyValue(pair, filename, lineNo)
		if err != nil {
			return ParamSpec{}, err
		}
		switch k {
		case "key":
			p.Key, err = parseYAMLScalarString(v, filename, lineNo)
		case "label":
			p.Label, err = parseYAMLScalarString(v, filename, lineNo)
		case "type":
			p.Type, err = parseYAMLScalarString(v, filename, lineNo)
		case "default":
			p.Default, err = parseYAMLAny(v, filename, lineNo)
		case "options":
			p.Options, err = parseYAMLFlowStringList(v, filename, lineNo)
		default:
			return ParamSpec{}, fmt.Errorf("%s:%d extracted_params 含未知字段 %q", filename, lineNo, k)
		}
		if err != nil {
			return ParamSpec{}, err
		}
	}
	if p.Key == "" {
		return ParamSpec{}, fmt.Errorf("%s:%d extracted_params 条目缺少 key", filename, lineNo)
	}
	return p, nil
}

func applyModelField(m *ModelSpec, key, rawVal, filename string, lineNo int) error {
	var err error
	switch key {
	case "id":
		m.ID, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "name":
		m.Name, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "category":
		var cat string
		cat, err = parseYAMLScalarString(rawVal, filename, lineNo)
		m.Category = Category(cat)
	case "description":
		m.Description, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "default_gpu":
		m.DefaultGPU, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "estimated_vram_gb":
		m.EstimatedVRAMGB, err = strconv.ParseFloat(rawVal, 64)
	case "estimated_disk_gb":
		m.EstimatedDiskGB, err = strconv.ParseFloat(rawVal, 64)
	case "model_repo":
		m.ModelRepo, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "license_name":
		m.LicenseName, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "params_b":
		m.ParamsB, err = strconv.ParseFloat(rawVal, 64)
	case "default_quant":
		m.DefaultQuant, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "release_label":
		m.ReleaseLabel, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "source_url":
		m.SourceURL, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "supports_tuning":
		m.SupportsTuning, err = strconv.ParseBool(rawVal)
	case "min_frames":
		m.MinFrames, err = strconv.Atoi(rawVal)
	case "has_audio":
		m.HasAudio, err = strconv.ParseBool(rawVal)
	default:
		return fmt.Errorf("%s:%d 未知模型字段 %q", filename, lineNo, key)
	}
	if err != nil {
		return fmt.Errorf("%s:%d 字段 %s 解析失败: %w", filename, lineNo, key, err)
	}
	return nil
}

func applyWorkflowField(w *WorkflowSpec, key, rawVal, filename string, lineNo int) error {
	var err error
	switch key {
	case "engine":
		w.Engine, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "model_id":
		w.ModelID, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "port":
		w.Port, err = strconv.Atoi(rawVal)
	case "service_port":
		w.ServicePort, err = strconv.Atoi(rawVal)
	case "health_path":
		w.HealthPath, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "quantization":
		w.Quantization, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "quant_tag":
		w.QuantTag, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "max_model_len":
		w.MaxModelLen, err = strconv.Atoi(rawVal)
	case "ctx_size":
		w.CtxSize, err = strconv.Atoi(rawVal)
	case "gpu_layers":
		w.GPULayers, err = strconv.Atoi(rawVal)
	case "steps":
		w.Steps, err = strconv.Atoi(rawVal)
	case "guidance_scale":
		w.GuidanceScale, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "frames":
		w.Frames, err = strconv.Atoi(rawVal)
	case "fps":
		w.FPS, err = strconv.Atoi(rawVal)
	case "resolution":
		w.Resolution, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "pipeline_kind":
		w.PipelineKind, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "gateway_protocol":
		w.GatewayProtocol, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "tool_call_parser":
		w.ToolCallParser, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "reasoning_parser":
		w.ReasoningParser, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "parallel_slots":
		w.ParallelSlots, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "kv_cache_type":
		w.KVCacheType, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "kv_cache_dtype":
		w.KVCacheDtype, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "spec_mode":
		w.SpecMode, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "spec_draft_n_max":
		w.SpecDraftNMax, err = strconv.Atoi(rawVal)
	case "flashinfer_autotune":
		w.FlashInferAutotune, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "moe_backend":
		w.MoEBackend, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "n_cpu_moe":
		w.NCPUMoE, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "strata_family":
		w.StrataFamily, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "strata_variant":
		w.StrataVariant, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "basalt_variant":
		w.BasaltVariant, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "basalt_drafter":
		w.BasaltDrafter, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "basalt_ple_io":
		w.BasaltPleIO, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "companion_repo":
		w.CompanionRepo, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "min_ram_gb":
		w.MinRAMGB, err = strconv.ParseFloat(rawVal, 64)
	case "low_ram_min_gb":
		w.LowRAMMinGB, err = strconv.ParseFloat(rawVal, 64)
	case "companion_disk_gb":
		w.CompanionDiskGB, err = strconv.ParseFloat(rawVal, 64)
	case "table_disk_gb":
		w.TableDiskGB, err = strconv.ParseFloat(rawVal, 64)
	case "low_ram_mode":
		w.LowRAMMode, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "mmproj":
		w.MMProj, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "uncensored_lora":
		w.UncensoredLoRA, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "reasoning_effort":
		w.ReasoningEffort, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "reasoning_format":
		w.ReasoningFormat, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "l4_speed_source":
		w.L4SpeedSource, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "l4_speed_label":
		w.L4SpeedLabel, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "l4_ttft_label":
		w.L4TTFTLabel, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "vram_ledger":
		w.VRAMLedger, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "l4_tier_status":
		w.L4TierStatus, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "license_warning":
		w.LicenseWarning, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "sage_attention":
		w.SageAttention, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "fast_fp8_matmul":
		w.FastFP8Matmul, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "torch_compile":
		w.TorchCompile, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "teacache":
		w.TeaCache, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "vae_tiling":
		w.VAETiling, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "encoder_offload":
		w.EncoderOffload, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "prompt_upsampler":
		w.PromptUpsampler, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "batch_size":
		w.BatchSize, err = strconv.Atoi(rawVal)
	case "lora_repo":
		w.LoRARepo, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "lora_weight_name":
		w.LoRAWeightName, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "base_repo":
		w.BaseRepo, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "aux_repos":
		w.AuxRepos, err = parseYAMLFlowStringList(rawVal, filename, lineNo)
	case "fixed_sigmas":
		w.FixedSigmas, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "audio_backend":
		w.AudioBackend, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "max_num_seqs":
		w.MaxNumSeqs, err = strconv.Atoi(rawVal)
	case "stream_chunked":
		w.StreamChunked, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "co_resident_group":
		w.CoResidentGroup, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "packages":
		w.Packages, err = parseYAMLFlowStringList(rawVal, filename, lineNo)
	case "allow_patterns":
		w.AllowPatterns, err = parseYAMLFlowStringList(rawVal, filename, lineNo)
	case "ignore_patterns":
		w.IgnorePatterns, err = parseYAMLFlowStringList(rawVal, filename, lineNo)
	case "gated_access":
		w.GatedAccess, err = strconv.ParseBool(rawVal)
	case "trust_remote_code":
		w.TrustRemoteCode, err = strconv.ParseBool(rawVal)
	case "vision_mode":
		w.VisionMode, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "start_command":
		w.StartCommand, err = parseYAMLScalarString(rawVal, filename, lineNo)
	default:
		return fmt.Errorf("%s:%d 未知 workflow 字段 %q", filename, lineNo, key)
	}
	if err != nil {
		return fmt.Errorf("%s:%d workflow 字段 %s 解析失败: %w", filename, lineNo, key, err)
	}
	return nil
}
