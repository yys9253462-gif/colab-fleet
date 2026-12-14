package ledger

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

const (
	// maxBackupRecipeSourceURLLen 自定义配方来源链接最大允许字节长度。
	maxBackupRecipeSourceURLLen = 2048
	// maxBackupRecipeWorkflowBytes 自定义配方工作流 JSON 最大允许体积（与配方更新接口保持 256 KiB 一致）。
	maxBackupRecipeWorkflowBytes = 256 * 1024
	// maxBackupRecipeParamsBytes 自定义配方提取参数数组最大允许体积。
	maxBackupRecipeParamsBytes = 64 * 1024
	// maxBackupRecipeVRAMGB / maxBackupRecipeDiskGB 与配方接口（recipes/service.go）保持完全一致。
	maxBackupRecipeVRAMGB = 512.0
	maxBackupRecipeDiskGB = 2000.0
	// maxBackupPresetNameRunes 与抢卡预设接口（racer/presets.go）保持 60 字上限一致。
	maxBackupPresetNameRunes = 60
)

var (
	backupSecretTokenRe        = regexp.MustCompile(`(?i)(sk-[A-Za-z0-9_-]{8,}|hf_[A-Za-z0-9]{8,}|gh[pous]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{8,}|ya29\.[A-Za-z0-9._-]{8,}|1//[A-Za-z0-9._-]{8,}|nxs_[A-Za-z0-9._-]{8,}|nxt_[A-Za-z0-9._-]{8,}|Bearer\s+[A-Za-z0-9._-]{8,})`)
	backupURLCredRe            = regexp.MustCompile(`(?i)(https?|socks5h?)://[^/\s@]+:[^/\s@]+@`)
	backupInlineSecretAssignRe = regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:token|secret|password|passwd|api_key|apikey|credential|authorization))\s*=\s*(['"]?)([^'"\s;|&$` + "`" + `{}\[\]]{4,})(['"]?)`)
)

// 导出与恢复使用相同的单行规则。原因仅描述字段和限制，不插入名称、命令或工作流内容。
func (p BackupPresetItem) restoreIssue() string {
	cleanID := strings.TrimSpace(p.ID)
	cleanName := strings.TrimSpace(p.Name)
	switch {
	case cleanID == "" || cleanName == "":
		return "缺少编号或名称"
	case hasDisallowedBackupControl(p.ID, false) || hasDisallowedBackupControl(p.Name, false) || hasDisallowedBackupControl(p.Description, true):
		return "编号、名称或说明包含非法控制字符"
	case utf8.RuneCountInString(cleanName) > maxBackupPresetNameRunes:
		return "名称不能超过 60 个字符"
	case len(p.GPUTiers) == 0:
		return "缺少显卡档位"
	case len(p.GPUTiers) > 12:
		return "显卡档位超过 12 个"
	case math.IsNaN(p.MinVRAMGB) || math.IsInf(p.MinVRAMGB, 0) || p.MinVRAMGB < 0 || p.MinVRAMGB > 128:
		return "最低显存超出 0~128 GB 范围"
	case p.MaxRounds < 0 || p.MaxRounds > 10000:
		return "最大轮数超出 0~10000 范围"
	case math.IsNaN(p.PollIntervalSeconds) || math.IsInf(p.PollIntervalSeconds, 0) ||
		(p.PollIntervalSeconds != 0 && (p.PollIntervalSeconds < 0.5 || p.PollIntervalSeconds > 600)):
		return "轮询间隔应为 0（使用默认值）或 0.5~600 秒"
	case len(p.AccountIDs) > 500:
		return "账号数量超过 500 个"
	}
	validTiers := 0
	for _, tier := range p.GPUTiers {
		if hasDisallowedBackupControl(tier, false) {
			return "显卡档位包含非法控制字符"
		}
		if strings.TrimSpace(tier) != "" {
			validTiers++
		}
	}
	if validTiers == 0 {
		return "缺少有效的显卡档位"
	}
	for _, accID := range p.AccountIDs {
		if hasDisallowedBackupControl(accID, false) {
			return "账号列表包含非法控制字符"
		}
	}
	return ""
}

func (sn BackupSnippetItem) restoreIssue() string {
	switch {
	case strings.TrimSpace(sn.ID) == "":
		return "缺少编号"
	case strings.TrimSpace(sn.Title) == "":
		return "缺少标题"
	case strings.TrimSpace(sn.Command) == "":
		return "缺少命令内容"
	case hasDisallowedBackupControl(sn.ID, false) ||
		hasDisallowedBackupControl(sn.Title, false) ||
		hasDisallowedBackupControl(sn.Category, false) ||
		hasDisallowedBackupControl(sn.Command, true) ||
		hasDisallowedBackupControl(sn.Description, true):
		return "包含非法控制字符"
	}
	return ""
}

func (r BackupCustomRecipeItem) restoreIssue() string {
	id := strings.TrimSpace(r.ID)
	if id == "" || strings.TrimSpace(r.Name) == "" {
		return "缺少编号或名称"
	}
	for _, field := range []string{r.ID, r.Name, r.Category, r.DefaultGPU, r.ModelRepo, r.LicenseName, r.DefaultQuant, r.ReleaseLabel} {
		if hasDisallowedBackupControl(field, false) {
			return "文本字段包含非法控制字符"
		}
	}
	if hasDisallowedBackupControl(r.Description, true) {
		return "说明包含非法控制字符"
	}
	// 自定义配方占用官方编号后，同编号的内置模型会被目录同步跳过。
	if strings.HasPrefix(strings.ToLower(id), "model-") {
		return "不能使用内置配方保留前缀 model-"
	}
	switch strings.ToLower(strings.TrimSpace(r.Category)) {
	case "", "custom", "llm", "uncensored", "image", "video", "audio", "notebook":
	default:
		return "分类不合法"
	}
	if math.IsNaN(r.EstimatedVRAMGB) || math.IsInf(r.EstimatedVRAMGB, 0) ||
		math.IsNaN(r.EstimatedDiskGB) || math.IsInf(r.EstimatedDiskGB, 0) ||
		math.IsNaN(r.ParamsB) || math.IsInf(r.ParamsB, 0) ||
		r.EstimatedVRAMGB <= 0 || r.EstimatedDiskGB <= 0 || r.ParamsB < 0 {
		return "显存和磁盘用量必须为正数，参数量不能为负数"
	}
	if r.EstimatedVRAMGB > maxBackupRecipeVRAMGB || r.EstimatedDiskGB > maxBackupRecipeDiskGB {
		return "显存或磁盘用量超出合法上限"
	}
	if issue := validateBackupRecipeSourceURL(r.SourceURL); issue != "" {
		return issue
	}
	if issue := validateBackupRecipeWorkflow(r.Workflow); issue != "" {
		return issue
	}
	if issue := validateBackupRecipeExtractedParams(r.ExtractedParams); issue != "" {
		return issue
	}
	return ""
}

func validateBackupRecipeSourceURL(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	if len(clean) > maxBackupRecipeSourceURLLen || hasDisallowedBackupControl(clean, false) {
		return "来源链接长度超限或包含非法控制字符"
	}
	u, err := url.Parse(clean)
	if err != nil || u.Host == "" || strings.Trim(strings.TrimSpace(u.Hostname()), "[]") == "" {
		return "来源链接仅允许合法 http 或 https 地址"
	}
	if strings.HasSuffix(u.Host, ":") {
		return "来源链接端口不能为空"
	}
	if port := u.Port(); port != "" {
		n, pErr := strconv.ParseUint(port, 10, 16)
		if pErr != nil || n == 0 {
			return "来源链接端口不合法"
		}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "来源链接仅允许合法 http 或 https 地址"
	}
	if u.User != nil {
		return "来源链接严禁内嵌账号密码凭据"
	}
	return ""
}

func validateBackupRecipeWorkflow(wf map[string]any) string {
	if len(wf) == 0 {
		return ""
	}
	if containsNULAny(wf) {
		return "工作流配置包含非法空字节字符"
	}
	raw, err := json.Marshal(wf)
	if err != nil {
		return "工作流配置无法序列化为合法 JSON 对象"
	}
	if len(raw) > maxBackupRecipeWorkflowBytes {
		return "工作流配置超过 256 KiB 大小限制"
	}
	var startCmd string
	if rawCmd, exists := wf["start_command"]; exists && rawCmd != nil {
		cmdStr, ok := rawCmd.(string)
		if !ok {
			return "工作流中的启动命令必须为字符串"
		}
		cleanCmd := normalizeBackupLineEndings(cmdStr)
		if hasDisallowedBackupControl(cleanCmd, true) {
			return "工作流中的启动命令包含非法控制字符"
		}
		startCmd = strings.TrimSpace(cleanCmd)
	}
	if rawInstall, exists := wf["install_script"]; exists && rawInstall != nil {
		scriptStr, ok := rawInstall.(string)
		if !ok {
			return "工作流中的安装脚本必须为字符串"
		}
		if hasDisallowedBackupControl(normalizeBackupLineEndings(scriptStr), true) {
			return "工作流中的安装脚本包含非法控制字符"
		}
	}
	if rawHealth, exists := wf["health_path"]; exists && rawHealth != nil {
		pathStr, ok := rawHealth.(string)
		if !ok || hasDisallowedBackupControl(pathStr, false) {
			return "工作流中的健康检查路径格式不合法"
		}
		if pathStr != "" && (!strings.HasPrefix(pathStr, "/") || strings.IndexFunc(pathStr, unicode.IsSpace) >= 0) {
			return "工作流中的健康检查路径必须以斜杠开头且不得包含空白字符"
		}
	}
	for _, pk := range []string{"port", "service_port"} {
		if rawPort, exists := wf[pk]; exists && rawPort != nil {
			if !isValidBackupPort(rawPort) {
				return "工作流中的服务端口必须为 1~65535 的整数"
			}
		}
	}
	if rawProto, exists := wf["gateway_protocol"]; exists && rawProto != nil {
		protoStr, ok := rawProto.(string)
		if !ok {
			return "工作流中的网关协议必须为字符串"
		}
		if catalog.NormalizeDeclaredProtocol(protoStr) == catalog.ProtocolAudioTranscriptions &&
			!isManagedBackupASRWorkflow(wf, startCmd) && startCmd == "" {
			return "语音转写自定义配方缺少非空启动命令"
		}
	}
	return ""
}

func validateBackupRecipeExtractedParams(params []any) string {
	if len(params) == 0 {
		return ""
	}
	for _, item := range params {
		if _, ok := item.(map[string]any); !ok {
			return "提取参数列表中每一项都必须为 JSON 对象"
		}
	}
	if containsNULAny(params) {
		return "提取参数包含非法空字节字符"
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "提取参数无法序列化为合法 JSON 数组"
	}
	if len(raw) > maxBackupRecipeParamsBytes {
		return "提取参数超过 64 KiB 大小限制"
	}
	return ""
}

// isManagedBackupASRWorkflow 与 recipes/adapters.go 中的 resolveManagedASREngine 保持完全一致，
// 允许平台托管语音转写配方（whisper_asr / sensevoice_asr / 内置转写派生 / transformers-audio）留空 start_command。
func isManagedBackupASRWorkflow(wf map[string]any, startCmd string) bool {
	if extractBackupBoolParam(wf, "use_custom_start_command") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(extractBackupStringParam(wf, "pipeline_kind"))) {
	case "whisper_asr", "sensevoice_asr":
		return true
	}
	switch strings.TrimSpace(extractBackupStringParam(wf, "source_recipe_id")) {
	case "model-whisper-large-v3-turbo", "model-funasr-sensevoice-small":
		return true
	}
	if startCmd != "" {
		return false
	}
	proto := catalog.NormalizeDeclaredProtocol(extractBackupStringParam(wf, "gateway_protocol"))
	eng := strings.ToLower(strings.TrimSpace(extractBackupStringParam(wf, "engine")))
	return (proto == catalog.ProtocolAudioTranscriptions || proto == catalog.ProtocolAudio) &&
		eng == string(catalog.EngineAudioServer)
}

func extractBackupBoolParam(wf map[string]any, key string) bool {
	if wf == nil {
		return false
	}
	switch v := wf[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	}
	return false
}

func extractBackupStringParam(wf map[string]any, key string) string {
	if wf == nil {
		return ""
	}
	s, _ := wf[key].(string)
	return s
}

func cleanBackupStringList(items []string) []string {
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func containsNULAny(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.IndexByte(x, 0) >= 0
	case map[string]any:
		for k, val := range x {
			if strings.IndexByte(k, 0) >= 0 || containsNULAny(val) {
				return true
			}
		}
	case []any:
		for _, val := range x {
			if containsNULAny(val) {
				return true
			}
		}
	}
	return false
}

func isSensitiveBackupKey(keyHint string) bool {
	lk := strings.ToLower(strings.TrimSpace(keyHint))
	for _, kw := range []string{
		"token", "secret", "password", "passwd",
		"api_key", "apikey", "credential", "cookie",
		"authorization", "private_key", "access_key",
	} {
		if strings.Contains(lk, kw) {
			return true
		}
	}
	return false
}

func sanitizeBackupString(raw string) (string, bool) {
	out := backupSecretTokenRe.ReplaceAllString(raw, "[已脱敏]")
	out = backupURLCredRe.ReplaceAllString(out, "${1}://***@")
	out = backupInlineSecretAssignRe.ReplaceAllString(out, "${1}=${2}[已脱敏]${4}")
	return out, out != raw
}

func sanitizeBackupAny(v any, keyHint string) (any, bool) {
	if isSensitiveBackupKey(keyHint) {
		if s, ok := v.(string); ok && (s == "" || s == "[已脱敏]") {
			return s, false
		}
		if v == nil {
			return nil, false
		}
		return "[已脱敏]", true
	}
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		changed := false
		for k, val := range x {
			sv, c := sanitizeBackupAny(val, k)
			cp[k] = sv
			if c {
				changed = true
			}
		}
		return cp, changed
	case []any:
		cp := make([]any, len(x))
		changed := false
		for i, val := range x {
			sv, c := sanitizeBackupAny(val, keyHint)
			cp[i] = sv
			if c {
				changed = true
			}
		}
		return cp, changed
	case string:
		return sanitizeBackupString(x)
	default:
		return v, false
	}
}

func sanitizeBackupWorkflow(wf map[string]any) (map[string]any, bool) {
	if len(wf) == 0 {
		return wf, false
	}
	out, changed := sanitizeBackupAny(wf, "")
	if m, ok := out.(map[string]any); ok {
		return m, changed
	}
	return wf, changed
}

func sanitizeBackupExtractedParams(items []any) ([]any, bool) {
	if len(items) == 0 {
		return items, false
	}
	out := make([]any, 0, len(items))
	changed := false
	for _, rawItem := range items {
		itemMap, ok := rawItem.(map[string]any)
		if !ok {
			sv, c := sanitizeBackupAny(rawItem, "")
			out = append(out, sv)
			if c {
				changed = true
			}
			continue
		}
		cp := make(map[string]any, len(itemMap))
		keyName, _ := itemMap["key"].(string)
		sensitive := isSensitiveBackupKey(keyName)
		for k, val := range itemMap {
			if sensitive && k == "default" {
				if s, isStr := val.(string); isStr && (s == "" || s == "[已脱敏]") {
					cp[k] = val
				} else if val == nil {
					cp[k] = nil
				} else {
					cp[k] = "[已脱敏]"
					changed = true
				}
				continue
			}
			sv, c := sanitizeBackupAny(val, k)
			cp[k] = sv
			if c {
				changed = true
			}
		}
		out = append(out, cp)
	}
	return out, changed
}

func normalizeBackupWorkflow(wf map[string]any) map[string]any {
	if len(wf) == 0 {
		return map[string]any{}
	}
	cp := make(map[string]any, len(wf))
	for k, v := range wf {
		cp[k] = v
	}
	if rawCmd, exists := cp["start_command"]; exists && rawCmd != nil {
		if cmdStr, ok := rawCmd.(string); ok {
			cp["start_command"] = normalizeBackupLineEndings(cmdStr)
		}
	}
	if rawInstall, exists := cp["install_script"]; exists && rawInstall != nil {
		if scriptStr, ok := rawInstall.(string); ok {
			cp["install_script"] = normalizeBackupLineEndings(scriptStr)
		}
	}
	return cp
}

func normalizeBackupLineEndings(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func hasDisallowedBackupControl(s string, allowNewline bool) bool {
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

func isValidBackupPort(v any) bool {
	var f float64
	switch x := v.(type) {
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case float64:
		f = x
	case json.Number:
		parsed, err := x.Float64()
		if err != nil {
			return false
		}
		f = parsed
	default:
		return false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	return f >= 1 && f <= 65535 && f == math.Trunc(f)
}

func backupRowWarning(section, id, issue string) string {
	if issue == "" {
		return ""
	}
	return fmt.Sprintf("已跳过%s %q，%s。", section, id, issue)
}
