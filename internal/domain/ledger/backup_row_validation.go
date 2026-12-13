package ledger

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strings"
)

const (
	// maxBackupRecipeSourceURLLen 自定义配方来源链接最大允许字节长度。
	maxBackupRecipeSourceURLLen = 2048
	// maxBackupRecipeWorkflowBytes 自定义配方工作流 JSON 最大允许体积（与配方更新接口保持 256 KiB 一致）。
	maxBackupRecipeWorkflowBytes = 256 * 1024
)

// 导出与恢复使用相同的单行规则。原因仅描述字段和限制，不插入名称、命令或工作流内容。
func (p BackupPresetItem) restoreIssue() string {
	switch {
	case strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.Name) == "":
		return "缺少编号或名称"
	case len(p.GPUTiers) == 0:
		return "缺少显卡档位"
	case len(p.GPUTiers) > 12:
		return "显卡档位超过 12 个"
	case p.MinVRAMGB < 0 || p.MinVRAMGB > 128:
		return "最低显存超出 0~128 GB 范围"
	case p.MaxRounds < 0 || p.MaxRounds > 10000:
		return "最大轮数超出 0~10000 范围"
	case p.PollIntervalSeconds != 0 && (p.PollIntervalSeconds < 0.5 || p.PollIntervalSeconds > 600):
		return "轮询间隔应为 0（使用默认值）或 0.5~600 秒"
	case len(p.AccountIDs) > 500:
		return "账号数量超过 500 个"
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
	}
	return ""
}

func (r BackupCustomRecipeItem) restoreIssue() string {
	id := strings.TrimSpace(r.ID)
	if id == "" || strings.TrimSpace(r.Name) == "" {
		return "缺少编号或名称"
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
	if r.EstimatedVRAMGB <= 0 || r.EstimatedDiskGB <= 0 || r.ParamsB < 0 {
		return "显存和磁盘用量必须为正数，参数量不能为负数"
	}
	if issue := validateBackupRecipeSourceURL(r.SourceURL); issue != "" {
		return issue
	}
	if issue := validateBackupRecipeWorkflow(r.Workflow); issue != "" {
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
	if err != nil || u.Host == "" {
		return "来源链接仅允许合法 http 或 https 地址"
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
		if strings.EqualFold(strings.TrimSpace(protoStr), "audio-transcriptions") && startCmd == "" {
			return "语音转写自定义配方缺少非空启动命令"
		}
	}
	return ""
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
