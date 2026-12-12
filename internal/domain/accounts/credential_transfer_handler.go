package accounts

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func registerCredentialTransfer(api huma.API, svc *Service, authSvc *auth.Service) {
	tags := []string{"账号保险库"}
	type exportInput struct {
		Authorization string                `header:"Authorization"`
		Body          CredentialExportInput `json:"body"`
	}
	type exportOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         CredentialExportOutput
	}
	huma.Register(api, huma.Operation{OperationID: "export-account-credentials", Method: http.MethodPost, Path: "/api/accounts/credentials/export",
		Summary: "导出全部账号的迁移文件（含授权令牌与官方 CLI 环境；默认明文）", Tags: tags},
		func(ctx context.Context, in *exportInput) (*exportOutput, error) {
			if _, err := auth.MustAuth(ctx, authSvc, in.Authorization); err != nil {
				return nil, err
			}
			out, err := svc.ExportCredentials(ctx, in.Body.Passphrase, "admin")
			if err != nil {
				return nil, mapAccountError(err)
			}
			return &exportOutput{CacheControl: "no-store", Body: out}, nil
		})

	type importInput struct {
		Authorization string                `header:"Authorization"`
		Body          CredentialImportInput `json:"body"`
	}
	huma.Register(api, huma.Operation{OperationID: "import-account-credentials", Method: http.MethodPost, Path: "/api/accounts/credentials/import",
		// 文件作为 JSON 字符串传输，预留转义和外层字段空间。解包后仍严格限制 60 MiB。
		MaxBodyBytes: 2*transferMaxBytes + 4096, Summary: "从明文或加密迁移文件导入账号；邮箱已存在的账号跳过", Tags: tags},
		func(ctx context.Context, in *importInput) (*struct{ Body CredentialImportOutput }, error) {
			if _, err := auth.MustAuth(ctx, authSvc, in.Authorization); err != nil {
				return nil, err
			}
			out, err := svc.ImportCredentials(ctx, in.Body, "admin")
			if err != nil {
				return nil, mapAccountError(err)
			}
			return &struct{ Body CredentialImportOutput }{out}, nil
		})
}
