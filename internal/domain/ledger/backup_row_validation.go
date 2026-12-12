package ledger

import (
	"fmt"
	"strings"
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
	return ""
}

func backupRowWarning(section, id, issue string) string {
	if issue == "" {
		return ""
	}
	return fmt.Sprintf("已跳过%s %q，%s。", section, id, issue)
}
