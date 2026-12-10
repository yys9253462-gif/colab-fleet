// 本文件验证第 2 轮统一错误脱敏人话映射与 Huma 422 简体中文校验格式化器。
package core

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

func TestHumanizeInternalErrorNeverLeaksRawSQL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"UNIQUE constraint failed: accounts.email", "重复"},
		{"FOREIGN KEY constraint failed", "关联资源"},
		{"NOT NULL constraint failed: pool_nodes.name", "必填"},
		{"SQLITE_BUSY: database is locked", "正忙"},
		{"sql: no rows in result set", "未找到"},
		{"context deadline exceeded", "超时"},
		{"dial tcp 127.0.0.1:9999: connect: connection refused", "拒绝连接"},
		{"panic: secret_internal_table_xyz failed at line 88", "默认兜底提示"},
	}
	for _, tc := range cases {
		got := HumanizeInternalError("默认兜底提示", errors.New(tc.raw))
		if !strings.Contains(got, tc.want) {
			t.Fatalf("原始错 %q 映射结果 %q 未包含 %q", tc.raw, got, tc.want)
		}
		if strings.Contains(got, "secret_internal_table") || strings.Contains(got, "SQLITE_BUSY") || strings.Contains(got, "UNIQUE constraint") {
			t.Fatalf("映射结果仍泄露了底层英文原文: %q", got)
		}
	}
}

func TestInstallHumaChineseErrorsFormats422ToChinese(t *testing.T) {
	InstallHumaChineseErrors()
	se := huma.NewError(
		http.StatusUnprocessableEntity,
		"validation failed",
		&huma.ErrorDetail{Location: "body.alias", Message: "expected length <= 60"},
		&huma.ErrorDetail{Location: "body.email", Message: "expected required property email to be present"},
		&huma.ErrorDetail{Location: "query.offset", Message: "expected number <= 100000"},
	)
	em, ok := se.(*huma.ErrorModel)
	if !ok {
		t.Fatalf("预期 *huma.ErrorModel，实际 %T", se)
	}
	if strings.Contains(strings.ToLower(em.Detail), "validation failed") {
		t.Fatalf("422 Detail 仍泄露英文 validation failed: %q", em.Detail)
	}
	if len(em.Errors) != 3 {
		t.Fatalf("预期 3 条校验详情，实际 %d", len(em.Errors))
	}
	if !strings.Contains(em.Errors[0].Message, "不能超过 60 个字符") {
		t.Fatalf("长度校验未中文化: %q", em.Errors[0].Message)
	}
	if !strings.Contains(em.Errors[1].Message, "缺少必填字段 email") {
		t.Fatalf("必填校验未中文化: %q", em.Errors[1].Message)
	}
	if !strings.Contains(em.Errors[2].Message, "不能大于 100000") {
		t.Fatalf("上限校验未中文化: %q", em.Errors[2].Message)
	}
}
