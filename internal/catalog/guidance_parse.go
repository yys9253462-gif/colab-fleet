// 包 catalog 的零外部依赖导购 YAML 解析器，用于解析内嵌的 5 份模型选型导购清单。
package catalog

import (
	"bytes"
	"fmt"
	"strings"
)

// guidanceRecord 保存单条解析后的导购记录及其源文件定位信息。
type guidanceRecord struct {
	ID         string
	Guide      SelectionGuide
	SourceFile string
	LineNo     int
}

// parseGuidanceYAML 解析包含顶层 guides 序列的声明式选型导购 YAML 文件。
// 严格拒绝 UTF-8 BOM、CR 回车符、制表符缩进、非标准缩进、未知键以及单条目重复键。
func parseGuidanceYAML(raw []byte, filename string) ([]guidanceRecord, error) {
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return nil, fmt.Errorf("%s 包含非法 UTF-8 字节序标记（BOM），请保存为无 BOM 纯 UTF-8", filename)
	}
	if bytes.ContainsRune(raw, '\r') {
		return nil, fmt.Errorf("%s 包含非法回车符 CR，请统一使用纯 LF 换行", filename)
	}

	lines := strings.Split(string(raw), "\n")
	var records []guidanceRecord
	var cur *guidanceRecord
	var seenFields map[string]bool
	inGuides := false

	flush := func() {
		if cur != nil {
			records = append(records, *cur)
			cur = nil
			seenFields = nil
		}
	}

	for idx, line := range lines {
		lineNo := idx + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := countLeadingSpaces(line)
		if indent < len(line) && line[indent] == '\t' {
			return nil, fmt.Errorf("%s:%d 不允许使用制表符缩进", filename, lineNo)
		}

		if indent == 0 {
			if trimmed == "guides:" {
				if inGuides {
					return nil, fmt.Errorf("%s:%d 重复声明顶层 guides 列表", filename, lineNo)
				}
				inGuides = true
				continue
			}
			return nil, fmt.Errorf("%s:%d 顶层仅允许声明 guides 列表，实际为 %q", filename, lineNo, trimmed)
		}
		if !inGuides {
			return nil, fmt.Errorf("%s:%d 在 guides 声明之前出现缩进内容", filename, lineNo)
		}

		// 导购条目起始行（2 空格缩进的 "- key: val"）
		if indent == 2 && strings.HasPrefix(trimmed, "- ") {
			flush()
			cur = &guidanceRecord{
				SourceFile: filename,
				LineNo:     lineNo,
			}
			seenFields = make(map[string]bool, 10)
			rest := strings.TrimSpace(trimmed[2:])
			if rest != "" {
				k, v, err := splitKeyValue(rest, filename, lineNo)
				if err != nil {
					return nil, err
				}
				if err := applyGuidanceField(cur, seenFields, k, v, filename, lineNo); err != nil {
					return nil, err
				}
			}
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("%s:%d 缺少导购条目起始标记 '- '", filename, lineNo)
		}

		// 导购一级字段（4 空格缩进）
		if indent == 4 {
			k, v, err := splitKeyValue(trimmed, filename, lineNo)
			if err != nil {
				return nil, err
			}
			if err := applyGuidanceField(cur, seenFields, k, v, filename, lineNo); err != nil {
				return nil, err
			}
			continue
		}

		return nil, fmt.Errorf("%s:%d 导购清单不支持的缩进层级 %d（仅允许 2 空格条目与 4 空格字段）", filename, lineNo, indent)
	}
	flush()

	if !inGuides {
		return nil, fmt.Errorf("%s 缺少顶层 guides 声明", filename)
	}
	return records, nil
}

func applyGuidanceField(rec *guidanceRecord, seen map[string]bool, key, rawVal, filename string, lineNo int) error {
	if seen[key] {
		return fmt.Errorf("%s:%d 条目内重复声明导购字段 %q", filename, lineNo, key)
	}
	seen[key] = true

	var err error
	switch key {
	case "id":
		rec.ID, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "tier":
		rec.Guide.Tier, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "badge":
		rec.Guide.Badge, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "best_for":
		rec.Guide.BestFor, err = parseYAMLFlowStringList(rawVal, filename, lineNo)
	case "why_choose":
		rec.Guide.WhyChoose, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "avoid_when":
		rec.Guide.AvoidWhen, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "commercial_use":
		rec.Guide.CommercialUse, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "speed_verified":
		switch strings.TrimSpace(rawVal) {
		case "true":
			rec.Guide.SpeedVerified = true
		case "false":
			rec.Guide.SpeedVerified = false
		default:
			return fmt.Errorf("%s:%d 字段 speed_verified 仅支持布尔字面量 true/false，实际为 %q", filename, lineNo, rawVal)
		}
	case "measured_summary":
		rec.Guide.MeasuredSummary, err = parseYAMLScalarString(rawVal, filename, lineNo)
	case "recommended_gpus":
		rec.Guide.RecommendedGPUs, err = parseYAMLFlowStringList(rawVal, filename, lineNo)
	default:
		return fmt.Errorf("%s:%d 未知导购字段 %q", filename, lineNo, key)
	}
	if err != nil {
		return fmt.Errorf("%s:%d 导购字段 %s 解析失败: %w", filename, lineNo, key, err)
	}
	return nil
}
