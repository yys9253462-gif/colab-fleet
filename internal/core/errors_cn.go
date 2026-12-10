// 本文件提供全站统一的后端内部错误脱敏人话映射与 Huma 422 参数校验中文化格式化器，杜绝底层英文 SQL/Go 报错直接外泄给用户。
package core

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
)

var (
	installHumaCNOnce sync.Once

	reExpectedLenMax      = regexp.MustCompile(`expected length <= (\d+)`)
	reExpectedLenMin      = regexp.MustCompile(`expected length >= (\d+)`)
	reExpectedNumMin      = regexp.MustCompile(`expected number >= ([0-9.\-]+)`)
	reExpectedNumMax      = regexp.MustCompile(`expected number <= ([0-9.\-]+)`)
	reExpectedMinItems    = regexp.MustCompile(`expected array length >= (\d+)`)
	reExpectedMaxItems    = regexp.MustCompile(`expected array length <= (\d+)`)
	reExpectedRequired    = regexp.MustCompile(`expected required property ([A-Za-z0-9_.\-]+) to be present`)
	reUnexpectedProperty  = regexp.MustCompile(`unexpected property(?:\s+([A-Za-z0-9_.\-]+))?`)
	reExpectedOneOf       = regexp.MustCompile(`expected value to be one of "([^"]+)"`)
	reExpectedMatchPat    = regexp.MustCompile(`expected string to match pattern`)
	reExpectedFormatEmail = regexp.MustCompile(`expected string to be RFC 5322 email|expected.*email`)
)

func init() {
	InstallHumaChineseErrors()
}

// HumanizeInternalError 将未知内部错误或数据库/系统底层错误脱敏并转换为清晰简体中文，绝不向外暴露裸 SQL 或堆栈。
func HumanizeInternalError(fallback string, err error) string {
	cleanFallback := strings.TrimSpace(fallback)
	if cleanFallback == "" {
		cleanFallback = "服务端处理异常，请稍后重试"
	}
	if err == nil {
		return cleanFallback
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case strings.Contains(lower, "unique constraint failed"),
		strings.Contains(lower, "duplicate key value violates unique constraint"):
		return "存在重复记录，请检查名称、邮箱或标识后重试"
	case strings.Contains(lower, "foreign key constraint failed"),
		strings.Contains(lower, "violates foreign key constraint"):
		return "关联资源不存在或仍被其他记录引用，无法执行该操作"
	case strings.Contains(lower, "not null constraint failed"),
		strings.Contains(lower, "null value in column"):
		return "缺少必填字段，请补全信息后重试"
	case strings.Contains(lower, "sqlite_busy"),
		strings.Contains(lower, "database is locked"),
		strings.Contains(lower, "database table is locked"):
		return "数据库当前正忙，请稍候片刻再试"
	case strings.Contains(lower, "sql: no rows"):
		return "未找到目标记录，可能已被删除"
	case strings.Contains(lower, "context deadline exceeded"),
		strings.Contains(lower, "i/o timeout"):
		return "操作等待超时，请检查网络连通性后重试"
	case strings.Contains(lower, "context canceled"):
		return "请求已取消"
	case strings.Contains(lower, "connection refused"):
		return "目标服务拒绝连接，请检查远端服务状态"
	default:
		return cleanFallback
	}
}

// TranslateValidationMessageCN 将 Huma 默认英文参数校验详情翻译为可读简体中文提示。
func TranslateValidationMessageCN(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "请求参数格式不合法"
	}
	if m := reExpectedLenMax.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("长度不能超过 %s 个字符", m[1])
	}
	if m := reExpectedLenMin.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("长度不能少于 %s 个字符", m[1])
	}
	if m := reExpectedNumMin.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("数值不能小于 %s", m[1])
	}
	if m := reExpectedNumMax.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("数值不能大于 %s", m[1])
	}
	if m := reExpectedMinItems.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("列表至少需要包含 %s 项", m[1])
	}
	if m := reExpectedMaxItems.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("列表最多只能包含 %s 项", m[1])
	}
	if m := reExpectedRequired.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("缺少必填字段 %s", m[1])
	}
	if m := reExpectedOneOf.FindStringSubmatch(trimmed); len(m) == 2 {
		return fmt.Sprintf("取值必须是以下允许项之一：%s", m[1])
	}
	if reExpectedFormatEmail.MatchString(trimmed) {
		return "邮箱地址格式不正确"
	}
	if reExpectedMatchPat.MatchString(trimmed) {
		return "文本格式不符合规范要求"
	}
	if m := reUnexpectedProperty.FindStringSubmatch(trimmed); len(m) >= 1 {
		if len(m) == 2 && m[1] != "" {
			return fmt.Sprintf("包含不支持的字段 %s", m[1])
		}
		return "包含不支持的冗余字段"
	}

	lower := strings.ToLower(trimmed)
	switch {
	case strings.Contains(lower, "expected integer"):
		return "必须为整数"
	case strings.Contains(lower, "expected number"):
		return "必须为数字"
	case strings.Contains(lower, "expected string"):
		return "必须为文本字符串"
	case strings.Contains(lower, "expected boolean"):
		return "必须为布尔值（true/false）"
	case strings.Contains(lower, "expected array"):
		return "必须为数组列表"
	case strings.Contains(lower, "expected object"):
		return "必须为对象结构"
	case strings.Contains(lower, "error parsing json"),
		strings.Contains(lower, "invalid character"),
		strings.Contains(lower, "unexpected end of json"):
		return "请求体 JSON 格式有误，请检查语法后重试"
	case strings.Contains(lower, "validation failed"):
		return "请求参数校验未通过，请检查输入格式与范围"
	default:
		return trimmed
	}
}

// InstallHumaChineseErrors 安装全局 Huma 简体中文错误模型构造器，拦截默认英文 validation failed 与 422/400 校验短语。
func InstallHumaChineseErrors() {
	installHumaCNOnce.Do(func() {
		huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
			details := make([]*huma.ErrorDetail, 0, len(errs))
			for _, e := range errs {
				if e == nil {
					continue
				}
				if converted, ok := e.(huma.ErrorDetailer); ok {
					d := converted.ErrorDetail()
					if d != nil {
						cp := *d
						cp.Message = TranslateValidationMessageCN(cp.Message)
						details = append(details, &cp)
					}
				} else {
					details = append(details, &huma.ErrorDetail{
						Message: TranslateValidationMessageCN(e.Error()),
					})
				}
			}

			detailMsg := strings.TrimSpace(msg)
			lowerMsg := strings.ToLower(detailMsg)
			switch {
			case status == http.StatusUnprocessableEntity && (detailMsg == "" || lowerMsg == "validation failed"):
				detailMsg = "请求参数校验未通过，请检查输入格式与范围"
			case lowerMsg == "error unmarshaling json" || strings.HasPrefix(lowerMsg, "error parsing json"):
				detailMsg = "请求体 JSON 解析失败，请检查请求格式"
			case detailMsg == "":
				detailMsg = http.StatusText(status)
			default:
				if status == http.StatusUnprocessableEntity || status == http.StatusBadRequest {
					detailMsg = TranslateValidationMessageCN(detailMsg)
				}
			}

			title := http.StatusText(status)
			switch status {
			case http.StatusBadRequest:
				title = "请求参数无效"
			case http.StatusUnauthorized:
				title = "未授权访问"
			case http.StatusForbidden:
				title = "无权访问"
			case http.StatusNotFound:
				title = "资源不存在"
			case http.StatusConflict:
				title = "资源状态冲突"
			case http.StatusUnprocessableEntity:
				title = "参数校验未通过"
			case http.StatusTooManyRequests:
				title = "请求过于频繁"
			case http.StatusInternalServerError:
				title = "服务端内部异常"
			case http.StatusServiceUnavailable:
				title = "服务暂不可用"
			}

			return &huma.ErrorModel{
				Status: status,
				Title:  title,
				Detail: detailMsg,
				Errors: details,
			}
		}
	})
}
