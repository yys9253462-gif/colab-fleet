// 包 recipes 的四大推理引擎部署适配器（vLLM / GGUF / Diffusers / Audio）与三模态客户端接入模板生成器。
package recipes

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// DeployAdapter 定义各推理引擎将模型配方与用户参数渲染为远端启动脚本的标准接口。
type DeployAdapter interface {
	EngineKind() string
	RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error)
}

// VLLMAdapter 负责 vLLM 大语言推理引擎脚本渲染。
type VLLMAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (VLLMAdapter) EngineKind() string { return string(catalog.EngineVLLM) }

// RenderScript 生成 vLLM 高速安装、架构预检、PTX 自愈与动态解析器启动脚本。
func (VLLMAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (VLLMAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (VLLMAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	modelID := resolveModelName(recipe, mergedParams)
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	maxLen := extractIntParam(mergedParams, recipe.WorkflowJSON, "max_model_len", 16384)
	quant := extractStringParam(mergedParams, recipe.WorkflowJSON, "quantization", recipe.DefaultQuant)
	pkgs := extractStringSlice(recipe.WorkflowJSON, "packages")
	return runtimes.RenderVLLMLauncher(runtimes.VLLMParams{
		CardStart:       started,
		ModelID:         modelID,
		Port:            port,
		MaxModelLen:     maxLen,
		SelectedQuant:   quant,
		Packages:        pkgs,
		HFEndpoint:      hfEndpoint,
		HFToken:         hfToken,
		TrustRemoteCode: extractBoolParam(recipe.WorkflowJSON, "trust_remote_code"),
	})
}

// GGUFAdapter 负责 llama-server GGUF 量化推理引擎脚本渲染。
type GGUFAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (GGUFAdapter) EngineKind() string { return string(catalog.EngineLlamaServer) }

// RenderScript 生成原生 CUDA llama-server 自动安装、智能选片与 --reasoning-format 自动识别启动脚本。
func (GGUFAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (GGUFAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (GGUFAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	modelID := resolveModelName(recipe, mergedParams)
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	quantTag := extractStringParam(mergedParams, recipe.WorkflowJSON, "quant_tag", "Q4_K_M")
	ctxSize := extractIntParam(mergedParams, recipe.WorkflowJSON, "ctx_size", 16384)
	// BUG-V2-10：同时兼容 ngl 与内置清单中使用的 gpu_layers 参数名
	ngl := extractIntParamAny(mergedParams, recipe.WorkflowJSON, []string{"ngl", "gpu_layers"}, 99)
	return runtimes.RenderLlamaLauncher(runtimes.LlamaParams{
		CardStart:  started,
		ModelID:    modelID,
		QuantTag:   quantTag,
		CtxSize:    ctxSize,
		NGL:        ngl,
		Port:       port,
		HFEndpoint: hfEndpoint,
		HFToken:    hfToken,
	})
}

// DiffusersAdapter 负责图像与视频（含 MiniMax-H3 音画同生）Diffusers 引擎脚本渲染。
type DiffusersAdapter struct {
	Modality string // "image" | "video"
}

// EngineKind 返回适配器对应的引擎标识。
func (d DiffusersAdapter) EngineKind() string {
	if d.Modality == "video" {
		return string(catalog.EngineDiffusersVideo)
	}
	return string(catalog.EngineDiffusersImage)
}

// RenderScript 生成隔离虚拟环境、防毒视觉/音频扩展补装与多模态 HTTP 推理服务端启动脚本。
func (d DiffusersAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return d.renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (d DiffusersAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	defaultPort := 8188
	defaultRes := "1024x1024"
	if d.Modality == "video" {
		defaultPort = 8200
		defaultRes = ""
	}
	modelID := resolveModelName(recipe, mergedParams)
	steps := extractIntParam(mergedParams, recipe.WorkflowJSON, "steps", 8)
	if err := catalog.ValidateInferenceSteps(modelID, steps); err != nil {
		return "", err
	}
	return runtimes.RenderMultimodalLauncher(runtimes.MultimodalParams{
		Modality:        d.Modality,
		CardStart:       started,
		ModelID:         modelID,
		PipelineKind:    extractStringParam(mergedParams, recipe.WorkflowJSON, "pipeline_kind", ""),
		Port:            extractPort(mergedParams, recipe.WorkflowJSON, defaultPort),
		Steps:           steps,
		Frames:          extractIntParam(mergedParams, recipe.WorkflowJSON, "frames", 49),
		FPS:             extractIntParam(mergedParams, recipe.WorkflowJSON, "fps", 24),
		Resolution:      extractStringParam(mergedParams, recipe.WorkflowJSON, "resolution", defaultRes),
		Packages:        extractStringSlice(recipe.WorkflowJSON, "packages"),
		IgnorePatterns:  extractStringSlice(recipe.WorkflowJSON, "ignore_patterns"),
		HFEndpoint:      hfEndpoint,
		HFToken:         hfToken,
		TrustRemoteCode: recipe.Builtin || extractBoolParam(recipe.WorkflowJSON, "trust_remote_code"),
	})
}

// AudioAdapter 负责语音合成、语音克隆与全曲 AI 音乐（含 MiniMax-Music3）引擎脚本渲染。
type AudioAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (AudioAdapter) EngineKind() string { return string(catalog.EngineTTSServer) }

// RenderScript 生成隔离虚拟环境音频与音乐推理服务启动脚本。
func (AudioAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (AudioAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (AudioAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	return runtimes.RenderMultimodalLauncher(runtimes.MultimodalParams{
		Modality:        "audio",
		CardStart:       started,
		ModelID:         resolveModelName(recipe, mergedParams),
		PipelineKind:    extractStringParam(mergedParams, recipe.WorkflowJSON, "pipeline_kind", ""),
		Port:            extractPort(mergedParams, recipe.WorkflowJSON, 8090),
		Steps:           extractIntParam(mergedParams, recipe.WorkflowJSON, "steps", 8),
		Packages:        extractStringSlice(recipe.WorkflowJSON, "packages"),
		IgnorePatterns:  extractStringSlice(recipe.WorkflowJSON, "ignore_patterns"),
		HFEndpoint:      hfEndpoint,
		HFToken:         hfToken,
		TrustRemoteCode: recipe.Builtin || extractBoolParam(recipe.WorkflowJSON, "trust_remote_code"),
	})
}

// CustomAdapter 负责将自定义配方的 workflow_json["start_command"] 安全包装为后台拉起脚本。
type CustomAdapter struct{}

// EngineKind 返回自定义命令适配器标识。
func (CustomAdapter) EngineKind() string { return "custom" }

// RenderScript 安全渲染自定义配方的启动命令脚本（默认不注入 HuggingFace 令牌）。
func (CustomAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (CustomAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

// resolveManagedASREngine 识别应注入平台内置语音转写服务端（transcription_server.py）的配方。
// 明确声明的流水线和内置来源沿用托管服务。仅在没有自定义命令时按协议与引擎兼容旧配方。
func resolveManagedASREngine(recipe RecipeOut) (engine, deps string, managed bool) {
	if !recipe.Builtin && extractBoolParam(recipe.WorkflowJSON, "use_custom_start_command") {
		return "", "", false
	}
	pk := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "pipeline_kind", "")))
	switch pk {
	case "whisper_asr":
		return "whisper", "huggingface_hub transformers accelerate", true
	case "sensevoice_asr":
		return "sensevoice", "funasr modelscope huggingface_hub", true
	}
	sourceID := strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "source_recipe_id", ""))
	for _, id := range []string{recipe.ID, sourceID} {
		switch id {
		case "model-whisper-large-v3-turbo":
			return "whisper", "huggingface_hub transformers accelerate", true
		case "model-funasr-sensevoice-small":
			return "sensevoice", "funasr modelscope huggingface_hub", true
		}
	}
	if !recipe.Builtin && strings.TrimSpace(toString(recipe.WorkflowJSON["start_command"])) != "" {
		return "", "", false
	}
	proto := declaredGatewayProtocol(recipe.WorkflowJSON)
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "engine", "")))
	if (proto == catalog.ProtocolAudioTranscriptions || proto == catalog.ProtocolAudio) && eng == "transformers-audio" {
		modelLow := strings.ToLower(resolveModelName(recipe, nil))
		if strings.Contains(modelLow, "sensevoice") || strings.Contains(modelLow, "funasr") {
			return "sensevoice", "funasr modelscope huggingface_hub", true
		}
		return "whisper", "huggingface_hub transformers accelerate", true
	}
	return "", "", false
}

func (CustomAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	asrEngine, asrDeps, managedASR := resolveManagedASREngine(recipe)
	rawCmd := strings.TrimSpace(toString(recipe.WorkflowJSON["start_command"]))
	if !managedASR {
		if rawCmd == "" {
			return "", fmt.Errorf("自定义配方缺少非空的 workflow_json.start_command")
		}
		if hasDisallowedControl(rawCmd, true) {
			return "", fmt.Errorf("自定义 start_command 包含非法控制字符，已拦截")
		}
	}
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	modelID, err := runtimes.SanitizeShellValue(resolveModelName(recipe, mergedParams), "model_id")
	if err != nil {
		return "", err
	}
	safeEndpoint, err := runtimes.SanitizeHTTPSURL(hfEndpoint)
	if err != nil {
		return "", err
	}
	safeToken, err := runtimes.SanitizeShellValue(hfToken, "hf_token")
	if err != nil {
		return "", err
	}
	portGuard, err := runtimes.RenderLaunchPortGuard(port, modelID, started)
	if err != nil {
		return "", err
	}

	var renderedCmd string
	if managedASR {
		// 托管语音转写服务端直接从环境变量读取端口、模型仓库与镜像配置，严禁对嵌入 Python 源码执行盲目 {key} 模板替换以免破坏字典与格式化字符串字面量。
		// 在独立隔离虚拟环境中按需补装依赖（保护宿主机 CUDA torch），并将服务端落盘为具名脚本 nexus_asr_server_<port>.py 杜绝孤儿 python3 - 逃逸。
		pySrc := strings.ReplaceAll(strings.ReplaceAll(runtimes.TranscriptionServer(), "\r\n", "\n"), "\r", "\n")
		if hasDisallowedControl(pySrc, true) {
			return "", fmt.Errorf("内置语音转写服务端脚本包含非法控制字符，已拦截")
		}
		asrDelim := randomHeredocDelimiter("NEXUS_ASR_CODE_", pySrc)
		verifyMods := "fastapi, uvicorn, numpy, soundfile, transformers, accelerate"
		if asrEngine == "sensevoice" {
			verifyMods = "fastapi, uvicorn, numpy, soundfile, funasr, modelscope, huggingface_hub"
		}
		renderedCmd = "command -v ffmpeg >/dev/null || { echo '转写需要 FFmpeg，请先安装'; exit 1; }\n" +
			"NEXUS_ASR_ENV_ROOT=\"/opt/nexus-envs/asr-" + asrEngine + "\"\n" +
			"mkdir -p \"/opt/nexus-envs\" 2>/dev/null || NEXUS_ASR_ENV_ROOT=\"$HOME/.local/opt/nexus-envs/asr-" + asrEngine + "\"\n" +
			"mkdir -p \"$(dirname \"$NEXUS_ASR_ENV_ROOT\")\" 2>/dev/null || true\n" +
			"NEXUS_ASR_PY=\"python3\"\n" +
			"if [ ! -x \"$NEXUS_ASR_ENV_ROOT/bin/python\" ]; then\n" +
			"  python3 -m venv --system-site-packages \"$NEXUS_ASR_ENV_ROOT\" 2>/dev/null || true\n" +
			"fi\n" +
			"if [ -x \"$NEXUS_ASR_ENV_ROOT/bin/python\" ]; then\n" +
			"  NEXUS_ASR_PY=\"$NEXUS_ASR_ENV_ROOT/bin/python\"\n" +
			"  export VIRTUAL_ENV=\"$NEXUS_ASR_ENV_ROOT\"\n" +
			"  export PATH=\"$NEXUS_ASR_ENV_ROOT/bin:$PATH\"\n" +
			"fi\n" +
			"NEXUS_ASR_CUDA_BEFORE=$(\"$NEXUS_ASR_PY\" -c \"import torch; print(1 if torch.cuda.is_available() else 0)\" 2>/dev/null || echo 0)\n" +
			"if ! \"$NEXUS_ASR_PY\" -c \"import " + verifyMods + "\" >/dev/null 2>&1; then\n" +
			"  \"$NEXUS_ASR_PY\" -m pip install --disable-pip-version-check --no-input -q --upgrade-strategy only-if-needed fastapi uvicorn python-multipart numpy soundfile " + asrDeps + "\n" +
			"fi\n" +
			"if [ \"$NEXUS_ASR_CUDA_BEFORE\" = \"1\" ]; then\n" +
			"  \"$NEXUS_ASR_PY\" -c \"import torch; assert torch.cuda.is_available()\" || { echo '[语音转写] 严重拦截：依赖安装后 torch CUDA 异常' >&2; exit 1; }\n" +
			"fi\n" +
			"ASR_SERVER_SCRIPT=\"${NEXUS_RUN_DIR}/nexus_asr_server_${PORT}.py\"\n" +
			"rm -f \"$ASR_SERVER_SCRIPT\"\n" +
			"cat <<'" + asrDelim + "' > \"$ASR_SERVER_SCRIPT\"\n" +
			strings.TrimRight(pySrc, "\n") + "\n" + asrDelim + "\n" +
			"chmod 700 \"$ASR_SERVER_SCRIPT\"\n" +
			"NEXUS_ASR=" + asrEngine + " exec \"$NEXUS_ASR_PY\" \"$ASR_SERVER_SCRIPT\""
	} else {
		var rErr error
		renderedCmd, rErr = renderCustomStartCommand(rawCmd, modelID, port, mergedParams, recipe.ExtractedParams)
		if rErr != nil {
			return "", rErr
		}
	}

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# 星穹算力台二代：自定义配方工作流后台安全启动脚本\n")
	b.WriteString("set -e\n")
	b.WriteString("set -f\nset +B\n")
	b.WriteString("umask 077\n")
	b.WriteString(fmt.Sprintf("export PORT=%d\n", port))
	b.WriteString(fmt.Sprintf("export NEXUS_CUSTOM_PORT=%d\n", port))
	b.WriteString(fmt.Sprintf("export MODEL_ID=\"%s\"\n", modelID))
	b.WriteString(fmt.Sprintf("NEXUS_HF_ENDPOINT=\"%s\"\n", safeEndpoint))
	b.WriteString(fmt.Sprintf("NEXUS_HF_TOKEN=\"%s\"\n", safeToken))
	b.WriteString("if [ -n \"${NEXUS_HF_ENDPOINT:-}\" ]; then export HF_ENDPOINT=\"$NEXUS_HF_ENDPOINT\"; fi\n")
	b.WriteString("if [ -n \"${NEXUS_HF_TOKEN:-}\" ]; then export HF_TOKEN=\"$NEXUS_HF_TOKEN\"; export HUGGING_FACE_HUB_TOKEN=\"$NEXUS_HF_TOKEN\"; fi\n")
	b.WriteString("_nh=\"${HOME:-}\"; while [ \"$_nh\" != \"/\" ] && [ \"${_nh%/}\" != \"$_nh\" ]; do _nh=\"${_nh%/}\"; done\n")
	b.WriteString("if [ -n \"${NEXUS_RUN_DIR:-}\" ]; then\n")
	b.WriteString("  _nr=\"$NEXUS_RUN_DIR\"; while [ \"$_nr\" != \"/\" ] && [ \"${_nr%/}\" != \"$_nr\" ]; do _nr=\"${_nr%/}\"; done\n")
	b.WriteString("  case \"$_nr\" in \"\"|/|/tmp) echo \"[安全拦截] 私有运行目录路径非法\" >&2; exit 1 ;; esac\n")
	b.WriteString("  [ ! -L \"$NEXUS_RUN_DIR\" ] || { echo \"[安全拦截] 私有运行目录存在符号链接\" >&2; exit 1; }\n")
	b.WriteString("  mkdir -p \"$NEXUS_RUN_DIR\" && [ -d \"$NEXUS_RUN_DIR\" ] && [ ! -L \"$NEXUS_RUN_DIR\" ] && [ -O \"$NEXUS_RUN_DIR\" ] && chmod 700 \"$NEXUS_RUN_DIR\" || { echo \"[安全拦截] 私有运行目录属主异常\" >&2; exit 1; }\n")
	b.WriteString("elif [ -n \"$_nh\" ] && [ \"$_nh\" != \"/\" ] && [ \"$_nh\" != \"/tmp\" ] && [ ! -L \"$_nh\" ] && [ -d \"$_nh\" ]; then\n")
	b.WriteString("  NEXUS_RUN_DIR=\"$_nh/.cache/colab-nexus/run\"\n")
	b.WriteString("  for _nd in \"$_nh/.cache\" \"$_nh/.cache/colab-nexus\" \"$NEXUS_RUN_DIR\"; do\n")
	b.WriteString("    [ ! -L \"$_nd\" ] || { echo \"[安全拦截] 私有运行目录存在符号链接\" >&2; exit 1; }\n")
	b.WriteString("    [ -e \"$_nd\" ] || mkdir -m 700 \"$_nd\" 2>/dev/null || true\n")
	b.WriteString("    [ -d \"$_nd\" ] && [ ! -L \"$_nd\" ] && [ -O \"$_nd\" ] || { echo \"[安全拦截] 私有运行目录属主异常\" >&2; exit 1; }\n")
	b.WriteString("  done\n")
	b.WriteString("  chmod 700 \"$_nh/.cache/colab-nexus\" \"$NEXUS_RUN_DIR\"\n")
	b.WriteString("else\n")
	b.WriteString("  NEXUS_RUN_DIR=\"/tmp/colab-nexus-run-$(id -u)\"\n")
	b.WriteString("  [ ! -L \"$NEXUS_RUN_DIR\" ] || { echo \"[安全拦截] 私有运行目录存在符号链接\" >&2; exit 1; }\n")
	b.WriteString("  [ -e \"$NEXUS_RUN_DIR\" ] || mkdir -m 700 \"$NEXUS_RUN_DIR\" 2>/dev/null || true\n")
	b.WriteString("  [ -d \"$NEXUS_RUN_DIR\" ] && [ ! -L \"$NEXUS_RUN_DIR\" ] && [ -O \"$NEXUS_RUN_DIR\" ] && chmod 700 \"$NEXUS_RUN_DIR\" || { echo \"[安全拦截] 私有运行目录属主异常\" >&2; exit 1; }\n")
	b.WriteString("fi\n")
	b.WriteString("export NEXUS_RUN_DIR\n")
	b.WriteString(fmt.Sprintf("RUNNER_SCRIPT=\"${NEXUS_RUN_DIR}/nexus_custom_runner_%d.sh\"\n", port))
	b.WriteString(fmt.Sprintf("LOG_FILE=\"${NEXUS_RUN_DIR}/nexus_custom_%d.log\"\n", port))
	heredocDelim := randomHeredocDelimiter("__NEXUS_CUSTOM_RUNNER_", renderedCmd)
	b.WriteString("rm -f \"$RUNNER_SCRIPT\"\n")
	b.WriteString(fmt.Sprintf("cat <<'%s' > \"$RUNNER_SCRIPT\"\n", heredocDelim))
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -e\n")
	b.WriteString("set -f\nset +B\n")
	b.WriteString("umask 077\n")
	b.WriteString(fmt.Sprintf("echo \"$$\" > \"${NEXUS_RUN_DIR}/nexus_port_%d.pid\" 2>/dev/null || true\n", port))
	b.WriteString(strings.TrimRight(renderedCmd, "\n") + "\n")
	b.WriteString(heredocDelim + "\n")
	b.WriteString("chmod 700 \"$RUNNER_SCRIPT\"\n")
	b.WriteString(strings.TrimRight(portGuard, "\n") + "\n")
	b.WriteString("[ -L \"$LOG_FILE\" ] && rm -f \"$LOG_FILE\"\n")
	b.WriteString("nohup bash \"$RUNNER_SCRIPT\" > \"$LOG_FILE\" 2>&1 &\n")
	b.WriteString("sleep 2\n")
	b.WriteString("tail -n 25 \"$LOG_FILE\" 2>/dev/null || true\n")
	return b.String(), nil
}

// customUnquotedForbiddenChars 定义未加引号自定义占位符禁止携带的空白、通配符与分组元字符，防止命令行参数注入与通配符展开。
const customUnquotedForbiddenChars = " \t*?[](){}~#"

// placeholderAppearsUnquoted 检测模板中是否存在未紧邻成对引号包裹的占位符实例。
func placeholderAppearsUnquoted(tpl, placeholder string) bool {
	offset := 0
	for {
		idx := strings.Index(tpl[offset:], placeholder)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		end := abs + len(placeholder)
		quoted := abs > 0 && end < len(tpl) && ((tpl[abs-1] == '"' && tpl[end] == '"') || (tpl[abs-1] == '\'' && tpl[end] == '\''))
		if !quoted {
			return true
		}
		offset = end
	}
}

// renderCustomStartCommand 对自定义启动命令执行单遍确定性占位符替换（strings.NewReplacer），
// 杜绝映射无序遍历导致的二次替换，并对数值参数及未加引号占位符拦截空格、通配符与括号注入。
func renderCustomStartCommand(rawCmd, modelID string, port int, mergedParams map[string]any, extractedParams []map[string]any) (string, error) {
	renderedCmd := strings.ReplaceAll(strings.ReplaceAll(rawCmd, "\r\n", "\n"), "\r", "\n")
	numericKeys := make(map[string]bool)
	for _, item := range extractedParams {
		if k := strings.TrimSpace(toString(item["key"])); k != "" && strings.EqualFold(strings.TrimSpace(toString(item["type"])), "number") {
			numericKeys[k] = true
		}
	}
	if strings.ContainsAny(modelID, customUnquotedForbiddenChars) && placeholderAppearsUnquoted(renderedCmd, "{model_id}") {
		return "", fmt.Errorf("参数 model_id 含非法空白或通配符字符，已安全拦截")
	}

	keys := make([]string, 0, len(mergedParams))
	for k := range mergedParams {
		ck := strings.TrimSpace(k)
		if ck == "" || ck == "port" || ck == "model_id" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]string, 0, 4+len(keys)*2)
	pairs = append(pairs, "{port}", strconv.Itoa(port), "{model_id}", modelID)
	seenPlaceholders := map[string]bool{"{port}": true, "{model_id}": true}
	for _, k := range keys {
		ck := strings.TrimSpace(k)
		placeholder := "{" + ck + "}"
		if seenPlaceholders[placeholder] || !strings.Contains(renderedCmd, placeholder) {
			continue
		}
		seenPlaceholders[placeholder] = true
		v := mergedParams[k]
		safeVal, sErr := runtimes.SanitizeShellValue(toString(v), ck)
		if sErr != nil {
			return "", sErr
		}
		_, isNumVal := v.(float64)
		_, isIntVal := v.(int)
		_, isInt64Val := v.(int64)
		isNumeric := numericKeys[ck] || isNumVal || isIntVal || isInt64Val
		if isNumeric {
			if n, err := strconv.ParseFloat(safeVal, 64); err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
				return "", fmt.Errorf("参数 %s 必须是有限数字", ck)
			}
		}
		if isNumeric || placeholderAppearsUnquoted(renderedCmd, placeholder) {
			if strings.ContainsAny(safeVal, customUnquotedForbiddenChars) {
				return "", fmt.Errorf("参数 %s 含空白、通配符或括号元字符，已拦截命令行参数注入", ck)
			}
		}
		pairs = append(pairs, placeholder, safeVal)
	}
	return strings.NewReplacer(pairs...).Replace(renderedCmd), nil
}

// randomHeredocDelimiter 生成带 24 位密码学随机十六进制后缀的多行文本分隔符，彻底杜绝自定义脚本正文提前闭合注入。
func randomHeredocDelimiter(prefix, body string) string {
	for i := 0; i < 8; i++ {
		var buf [12]byte
		if _, err := rand.Read(buf[:]); err == nil {
			cand := prefix + hex.EncodeToString(buf[:]) + "__"
			if !strings.Contains(body, cand) {
				return cand
			}
		}
	}
	return prefix + "FALLBACK_SAFE_END__"
}

func shouldUseCustomStartCommand(recipe RecipeOut) bool {
	if recipe.Builtin || recipe.WorkflowJSON == nil {
		return false
	}
	cmd := strings.TrimSpace(toString(recipe.WorkflowJSON["start_command"]))
	if cmd == "" {
		return false
	}
	if v, ok := recipe.WorkflowJSON["use_custom_start_command"].(bool); ok && v {
		return true
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "engine", "")))
	switch eng {
	case string(catalog.EngineVLLM), string(catalog.EngineLlamaServer), "gguf", "llama.cpp",
		string(catalog.EngineDiffusersImage), "image",
		string(catalog.EngineDiffusersVideo), "video-diffusers", "video",
		string(catalog.EngineTTSServer), "audio":
		return false
	case string(catalog.EngineAudioServer):
		// 旧版转写配方使用通用音频协议。保留已有命令，避免回落到语音合成适配器。
		return declaredGatewayProtocol(recipe.WorkflowJSON) == catalog.ProtocolAudio
	default:
		return true
	}
}

// ResolveAdapter 根据模型工作流引擎、自定义启动命令与分类精准匹配部署适配器。
func ResolveAdapter(recipe RecipeOut) DeployAdapter {
	if declaredGatewayProtocol(recipe.WorkflowJSON) == catalog.ProtocolAudioTranscriptions {
		// 内置与自定义语音转写（ASR）均执行其声明的 OpenAI 兼容 /v1/audio/transcriptions 启动命令。
		return CustomAdapter{}
	}
	if _, _, managed := resolveManagedASREngine(recipe); managed {
		return CustomAdapter{}
	}
	if shouldUseCustomStartCommand(recipe) {
		return CustomAdapter{}
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "engine", "")))
	switch eng {
	case string(catalog.EngineVLLM):
		return VLLMAdapter{}
	case string(catalog.EngineLlamaServer), "gguf", "llama.cpp":
		return GGUFAdapter{}
	case string(catalog.EngineDiffusersImage), "image":
		return DiffusersAdapter{Modality: "image"}
	case string(catalog.EngineDiffusersVideo), "video-diffusers", "video":
		return DiffusersAdapter{Modality: "video"}
	case string(catalog.EngineTTSServer), string(catalog.EngineAudioServer), "audio":
		return AudioAdapter{}
	}
	switch strings.ToLower(strings.TrimSpace(recipe.Category)) {
	case "image":
		return DiffusersAdapter{Modality: "image"}
	case "video":
		return DiffusersAdapter{Modality: "video"}
	case "audio":
		return AudioAdapter{}
	default:
		if strings.Contains(strings.ToLower(recipe.ModelRepo), "gguf") {
			return GGUFAdapter{}
		}
		return VLLMAdapter{}
	}
}

func declaredGatewayProtocol(workflow map[string]any) catalog.Protocol {
	return catalog.NormalizeDeclaredProtocol(extractStringParam(nil, workflow, "gateway_protocol", ""))
}

func validateAudioStartCommand(workflow map[string]any) error {
	if declaredGatewayProtocol(workflow) == catalog.ProtocolAudioTranscriptions {
		if _, _, managed := resolveManagedASREngine(RecipeOut{WorkflowJSON: workflow}); managed {
			return nil
		}
		if strings.TrimSpace(toString(workflow["start_command"])) == "" {
			return fmt.Errorf("%w: 自定义语音转写配方需要在 start_command 中填写启动转写服务的命令", ErrBadRequest)
		}
	}
	return nil
}

type envAwareAdapter interface {
	renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error)
}

// RenderDeployScript 通过对应引擎适配器为任意配方生成完整可执行的远端部署脚本。
func RenderDeployScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return RenderDeployScriptWithEnv(recipe, mergedParams, hfEndpoint, "")
}

// RenderDeployScriptWithEnv 在渲染远端部署脚本时同步透传安全校验后的 HF_ENDPOINT 与 HF_TOKEN。
func RenderDeployScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, runtimeStart ...time.Time) (string, error) {
	adapter := ResolveAdapter(recipe)
	if usesQwen4NativeKV(recipe, mergedParams) && adapter.EngineKind() != string(catalog.EngineVLLM) {
		return "", fmt.Errorf("BF16 权重与 NVFP4 缓存组合需要 vLLM 引擎")
	}
	if aware, ok := adapter.(envAwareAdapter); ok {
		var started time.Time
		if len(runtimeStart) == 1 {
			started = runtimeStart[0]
		}
		return aware.renderScriptWithEnv(recipe, mergedParams, hfEndpoint, hfToken, started)
	}
	return adapter.RenderScript(recipe, mergedParams, hfEndpoint)
}

func resolveModelName(recipe RecipeOut, params map[string]any) string {
	for _, k := range []string{"model_id", "model_name"} {
		if v := strings.TrimSpace(toString(params[k])); v != "" {
			return v
		}
	}
	if recipe.WorkflowJSON != nil {
		if v := strings.TrimSpace(toString(recipe.WorkflowJSON["model_id"])); v != "" {
			return v
		}
	}
	if strings.TrimSpace(recipe.ModelRepo) != "" {
		return strings.TrimSpace(recipe.ModelRepo)
	}
	return recipe.ID
}

func resolveProtocolAndScopes(recipe RecipeOut) (protocol string, scopes []string) {
	if declared := declaredGatewayProtocol(recipe.WorkflowJSON); declared == catalog.ProtocolAudioTranscriptions {
		return string(declared), scopesForProtocol(string(declared))
	}
	if _, _, managed := resolveManagedASREngine(recipe); managed {
		return string(catalog.ProtocolAudioTranscriptions), scopesForProtocol(string(catalog.ProtocolAudioTranscriptions))
	}
	eng := extractStringParam(nil, recipe.WorkflowJSON, "engine", "")
	proto := catalog.ResolveProtocol(recipe.Category, eng)
	if recipe.Builtin && proto == catalog.ProtocolAudio {
		proto = catalog.ProtocolAudioSpeech
	} else if !recipe.Builtin {
		switch declared := declaredGatewayProtocol(recipe.WorkflowJSON); declared {
		case catalog.ProtocolAudio, catalog.ProtocolAudioSpeech, catalog.ProtocolAudioTranscriptions:
			proto = declared
		}
	}
	return string(proto), scopesForProtocol(string(proto))
}

// scopesForProtocol 严格遵循最小权限原则，为各模态专属密钥仅签发对应模态作用域，严禁图像/视频/音频越权附赠 chat。
func scopesForProtocol(protocol string) []string {
	switch protocol {
	case string(catalog.ProtocolImage):
		return []string{"images"}
	case string(catalog.ProtocolVideo):
		return []string{"videos"}
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech), string(catalog.ProtocolAudioTranscriptions):
		return []string{"audio"}
	default:
		return []string{"chat", "messages", "embeddings"}
	}
}

func endpointPathForProtocol(protocol string) string { return EndpointPath(protocol) }

// EndpointPath 返回每种协议用于实际调用的路径。
func EndpointPath(protocol string) string {
	switch protocol {
	case string(catalog.ProtocolImage):
		return "/v1/images/generations"
	case string(catalog.ProtocolVideo):
		return "/v1/videos/generations"
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech):
		return "/v1/audio/speech"
	case string(catalog.ProtocolAudioTranscriptions):
		return "/v1/audio/transcriptions"
	default:
		return "/v1/chat/completions"
	}
}

func buildGatewayExamples(baseURL, endpointURL, protocol, modelName, keyPlaceholder string) (curlEx, pyEx string, presets []map[string]any) {
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	encodedModel, _ := json.Marshal(modelName)
	switch protocol {
	case string(catalog.ProtocolImage):
		curlEx = fmt.Sprintf(`curl -sS %s -H %s -H "Content-Type: application/json" -d %s`, quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(fmt.Sprintf(`{"model":%s,"prompt":"夕阳下的海崖灯塔，超清摄影","size":"1024x1024","response_format":"b64_json"}`, encodedModel)))
		pyEx = fmt.Sprintf("import base64\nfrom openai import OpenAI\n\nclient = OpenAI(base_url=%q, api_key=%q)\nresp = client.images.generate(model=%q, prompt=\"夕阳下的海崖灯塔\", size=\"1024x1024\", response_format=\"b64_json\")\nopen(\"output.png\", \"wb\").write(base64.b64decode(resp.data[0].b64_json))\nprint(\"已保存 output.png\")", baseURL, keyPlaceholder, modelName)
		presets = []map[string]any{
			{"client": "Cherry Studio（绘图栏）", "base_url": baseURL, "model": modelName, "tip": "在绘图设置中填入接口地址、密钥与模型标识即可出图"},
		}
	case string(catalog.ProtocolVideo):
		framesHint := 49
		if strings.Contains(strings.ToLower(modelName), "minimax-h3") {
			framesHint = 124
		}
		curlEx = fmt.Sprintf(`curl -sS --max-time 600 %s -H %s -H "Content-Type: application/json" -d %s`, quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(fmt.Sprintf(`{"model":%s,"prompt":"日落海浪拍打沙滩，海鸥飞过天空","frames":%d,"fps":24}`, encodedModel, framesHint)))
		pyEx = fmt.Sprintf("import base64, httpx\n\nresp = httpx.post(%q, headers={\"Authorization\": \"Bearer %s\"}, json={\"model\": %q, \"prompt\": \"日落海浪拍打沙滩\", \"frames\": %d, \"fps\": 24}, timeout=600.0)\nresp.raise_for_status()\nopen(\"output.mp4\", \"wb\").write(base64.b64decode(resp.json()[\"data\"][0][\"b64_json\"]))\nprint(\"已保存 output.mp4\")", endpointURL, keyPlaceholder, modelName, framesHint)
		presets = []map[string]any{
			{"client": "星穹试验场（视频工坊）", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "在控制台「网关试验场 → 视频生成」选择该模型即可一键出片并归档"},
			{"client": "OpenAI 兼容 HTTP / 脚本", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "POST /v1/videos/generations 并设置至少 600 秒超时，返回 base64 MP4 音画视频"},
		}
	case string(catalog.ProtocolAudioTranscriptions):
		curlEx = fmt.Sprintf("curl --fail-with-body -sS %s -H %s --form-string %s -F 'file=@audio.wav' --form-string 'response_format=json'", quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote("model="+modelName))
		pyEx = fmt.Sprintf("from openai import OpenAI\n\nclient = OpenAI(base_url=%q, api_key=%q)\nwith open(\"audio.wav\", \"rb\") as audio:\n    result = client.audio.transcriptions.create(model=%q, file=audio, response_format=\"json\")\nprint(result.text)", baseURL, keyPlaceholder, modelName)
		presets = []map[string]any{{"client": "OpenAI 兼容转写接口", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "将待转写的录音保存为 audio.wav，再运行示例。"}}
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech):
		payload := map[string]string{"model": modelName, "input": "The audio test is complete.", "response_format": "wav"}
		outFile := "output.wav"
		presetTip := "填写网关地址与密钥，将要朗读的文本放在 input 字段。"
		if strings.EqualFold(modelName, "MiniMaxAI/MiniMax-Music3") || strings.EqualFold(modelName, "MiniMax-Music3") {
			payload["input"] = "[Verse]\n夜风轻拂霓虹海岸线\n[Chorus]\n迎接清晨第一束曙光"
			payload["voice"] = "pop ballad, warm female vocal, acoustic guitar, 95 BPM"
			outFile = "music.wav"
			presetTip = "在 voice 字段填入曲风/乐器/人声描述，在 input 传入分段歌词即可生成整曲 WAV"
		}
		body, _ := json.Marshal(payload)
		curlEx = fmt.Sprintf("curl -fsS %s -H %s -H 'Content-Type: application/json' -d %s --output %s", quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(string(body)), outFile)
		pyEx = fmt.Sprintf("import httpx\n\nresp = httpx.post(%q, headers={\"Authorization\": %q}, json=%s, timeout=300.0)\nresp.raise_for_status()\nopen(%q, \"wb\").write(resp.content)\nprint(\"已保存 %s\")", endpointURL, "Bearer "+keyPlaceholder, body, outFile, outFile)
		presets = []map[string]any{
			{"client": "星穹试验场（音频工坊）", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": presetTip},
			{"client": "OpenAI TTS / Cherry Studio", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "选择 OpenAI 兼容语音接口 POST /v1/audio/speech，填入网关基础地址与专属密钥"},
		}
	default:
		curlEx = fmt.Sprintf(`curl -sS %s -H %s -H "Content-Type: application/json" -d %s`, quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(fmt.Sprintf(`{"model":%s,"messages":[{"role":"user","content":"你好，请简短自我介绍"}]}`, encodedModel)))
		pyEx = fmt.Sprintf("from openai import OpenAI\n\nclient = OpenAI(base_url=%q, api_key=%q)\nresp = client.chat.completions.create(model=%q, messages=[{\"role\": \"user\", \"content\": \"你好，请简短自我介绍\"}])\nprint(resp.choices[0].message.content)", baseURL, keyPlaceholder, modelName)
		presets = []map[string]any{
			{"client": "Cherry Studio", "base_url": baseURL, "model": modelName, "tip": "选择 OpenAI 兼容渠道，填入地址、密钥与模型标识"},
			{"client": "ChatBox", "base_url": baseURL, "model": modelName, "tip": "接口模式选择自定义 OpenAI 兼容服务"},
			{"client": "Cursor / Cline", "base_url": baseURL, "model": modelName, "tip": "开启覆盖基础地址并填入本网关地址与专属密钥"},
		}
	}
	return curlEx, pyEx, presets
}

func extractPort(params, wf map[string]any, fallback int) int {
	for _, src := range []map[string]any{params, wf} {
		for _, k := range []string{"port", "service_port"} {
			if n := toInt(src[k]); n >= 1 && n <= 65535 {
				return n
			}
		}
	}
	return fallback
}

// resolveDeploymentPort 统一按 params -> workflow -> access_url(本机回环) -> 协议默认端口 优先级解析部署端口，消除选卡/重配/停服/探针口径分裂。
func resolveDeploymentPort(params, wf map[string]any, accessURL, protocol string) int {
	fallback := defaultPortForProtocol(protocol)
	if u, err := url.Parse(strings.TrimSpace(accessURL)); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
		if n, err := strconv.Atoi(u.Port()); err == nil && n >= 1 && n <= 65535 {
			fallback = n
		}
	}
	return extractPort(params, wf, fallback)
}

func extractIntParam(params, wf map[string]any, key string, fallback int) int {
	return extractIntParamAny(params, wf, []string{key}, fallback)
}

func extractIntParamAny(params, wf map[string]any, keys []string, fallback int) int {
	for _, key := range keys {
		if n := toInt(params[key]); n > 0 {
			return n
		}
	}
	for _, key := range keys {
		if n := toInt(wf[key]); n > 0 {
			return n
		}
	}
	return fallback
}

func extractStringParam(params, wf map[string]any, key, fallback string) string {
	if v := strings.TrimSpace(toString(params[key])); v != "" {
		return v
	}
	if v := strings.TrimSpace(toString(wf[key])); v != "" {
		return v
	}
	return fallback
}

func extractStringSlice(wf map[string]any, key string) []string {
	if wf == nil {
		return nil
	}
	raw, ok := wf[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s := strings.TrimSpace(toString(it)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(v)
	}
}

func toInt(v any) int {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

// extractBoolParam 读取配方工作流中的布尔开关（仅接受 JSON 布尔 true 或字符串 "true"/"1"）。
func extractBoolParam(wf map[string]any, key string) bool {
	switch v := wf[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	}
	return false
}
