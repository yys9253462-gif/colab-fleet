package recipes

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestS54S53P247ReconfigureLaunchFailureReturnsActionableDiagnostic 验证原地重配远端启动脚本下发失败时，
// 保留 stderr 并包装为 *deploymentLaunchError，经路由层 mapServiceError 返回带端口、退出码与
// 磁盘满/权限不足/端口占用等可执行诊断文案，同时不泄露原始敏感 stderr。
func TestS54S53P247ReconfigureLaunchFailureReturnsActionableDiagnostic(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   string
	}{
		{"磁盘空间不足", "secret-token-xyz No space left on device", "磁盘"},
		{"目录权限不足", "secret-token-xyz Permission denied", "权限"},
		{"目标端口被占用", "secret-token-xyz Address already in use", "端口已被占用"},
		{"未知原因带退出码", "secret-token-xyz opaque failure", "退出码 17"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, router, tok, dep := tuningFixture(t)
			svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
				return "out", tc.stderr, 17, nil
			})

			// 1. 直接验证服务层返回包装 *deploymentLaunchError
			_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{
				Params:        map[string]any{"steps": 32},
				ForceOverride: true,
			}, "https://panel.test", "admin")
			if err == nil {
				t.Fatalf("远端原地重载退出码 17 应返回错误")
			}
			var launch *deploymentLaunchError
			if !errors.As(err, &launch) {
				t.Errorf("服务层应包装 *deploymentLaunchError，实际 %T: %v", err, err)
			}
			mapped := mapServiceError(err).Error()
			if !strings.Contains(mapped, tc.want) || !strings.Contains(mapped, "8200") || !strings.Contains(mapped, "退出码 17") {
				t.Errorf("mapServiceError 缺少关键诊断(%s/端口/退出码)，实际: %q", tc.want, mapped)
			}
			if strings.Contains(mapped, "secret-token-xyz") {
				t.Errorf("诊断文案不应泄露原始 stderr 私密信息: %q", mapped)
			}

			// 2. 经真实 HTTP 路由验证返回 500 且响应体包含可执行诊断而非泛化异常
			body, _ := json.Marshal(DeploymentReconfigureRequest{
				Params:        map[string]any{"steps": 33},
				ForceOverride: true,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/recipes/deployments/"+dep.ID+"/reconfigure", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("HTTP 状态码期望 500，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), "服务暂时异常") {
				t.Errorf("HTTP 响应体应包含可执行诊断 %q 而非泛化异常，实际: %s", tc.want, rec.Body.String())
			}
		})
	}
}
