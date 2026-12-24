// 包 accounts 注册多账号保险库、三步 PKCE 开放授权、官方账单同步与 90 天算力批次全部 OpenAPI 3.1 强类型路由。
package accounts

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const copyCallbackScript = `const button = document.getElementById("copy");
const status = document.getElementById("copy-status");
if (window.isSecureContext && navigator.clipboard?.writeText) {
  button.hidden = false;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(window.location.href);
      status.textContent = "已复制。请返回原绑定窗口，粘贴并提交。";
    } catch {
      status.textContent = "浏览器未允许复制。请手动复制地址栏中的完整链接。";
    }
  });
}`

// OAuthCallback 引导用户将当前地址交回已登录的原绑定窗口。复制需用户主动点击。
func OAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	policy := "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	message := "请复制浏览器地址栏中的完整链接，切换回刚才打开 Google 授权页的星穹算力台标签，粘贴并提交。"
	status := http.StatusOK
	actions := ""
	if _, _, err := colab.CallbackCodeAndState(r.URL.Query()); err != nil {
		status = http.StatusBadRequest
		message = err.Error()
	} else {
		digest := sha256.Sum256([]byte(copyCallbackScript))
		policy += "; script-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
		actions = `<button id="copy" type="button" hidden>复制完整回调链接</button><p id="copy-status" role="status"></p><script>` + copyCallbackScript + `</script>`
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Google 账号绑定 · 星穹算力台</title><main><h1>Google 账号绑定</h1><p>%s</p>%s</main></html>`, html.EscapeString(message), actions)
}

type authOnlyInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
}

type accountIDInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	ID            string `path:"id" minLength:"1" doc:"目标账号唯一标识"`
}

// RegisterRoutes 向 Huma 注册多账号保险库全部 10 条强类型控制面接口。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	registerCLIWebOAuth(api, svc, authSvc)
	registerCredentialTransfer(api, svc, authSvc)
	type cliStartInput struct {
		Authorization string `header:"Authorization"`
		Body          struct {
			Alias                string `json:"alias" minLength:"1" maxLength:"60"`
			ReauthorizeAccountID string `json:"reauthorize_account_id,omitempty" maxLength:"128" doc:"可选：定向重新授权的原原生命令行账号标识，验证邮箱一致后原地切换凭据目录"`
		}
	}
	huma.Register(api, huma.Operation{OperationID: "create-cli-environment", Method: http.MethodPost, Path: "/api/accounts/cli/environments", Summary: "创建独立官方 CLI 登录环境", Tags: []string{"账号保险库"}}, func(ctx context.Context, input *cliStartInput) (*struct{ Body CLIEnvironmentStart }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		out, err := svc.startCLIEnvironmentForAccount(ctx, input.Body.Alias, input.Body.ReauthorizeAccountID)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body CLIEnvironmentStart }{out}, nil
	})
	type cliStatusResponse struct {
		CacheControl string `header:"Cache-Control"`
		Body         CLIEnvironmentStatus
	}
	huma.Register(api, huma.Operation{OperationID: "get-cli-environment-status", Method: http.MethodGet, Path: "/api/accounts/cli/environments/{id}/status", Summary: "查询独立 CLI 环境的登录进度", Tags: []string{"账号保险库"}}, func(ctx context.Context, input *accountIDInput) (*cliStatusResponse, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		status, err := svc.cliEnvironmentStatus(ctx, input.ID)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &cliStatusResponse{CacheControl: "no-store", Body: status}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "complete-cli-environment", Method: http.MethodPost, Path: "/api/accounts/cli/environments/{id}/complete", Summary: "验证官方 CLI 身份并登记账号", Tags: []string{"账号保险库"}}, func(ctx context.Context, input *accountIDInput) (*struct{ Body CLIEnvironmentCompletion }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		out, err := svc.completeCLIEnvironment(ctx, input.ID)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body CLIEnvironmentCompletion }{out}, nil
	})
	type cliWebLoginStartInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"目标独立 CLI 环境标识"`
		Body          struct {
			ForceRestart bool `json:"force_restart,omitempty" doc:"是否终止现有托管进程并重新生成新的谷歌授权链接"`
		}
	}
	type cliWebLoginStartResponse struct {
		CacheControl string `header:"Cache-Control"`
		Body         CLIWebLoginStart
	}
	huma.Register(api, huma.Operation{
		OperationID: "start-cli-web-login",
		Method:      http.MethodPost,
		Path:        "/api/accounts/cli/environments/{id}/login/start",
		Summary:     "在网页内启动官方 Colab 命令行登录并获取谷歌授权链接",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *cliWebLoginStartInput) (*cliWebLoginStartResponse, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		out, err := svc.StartCLIWebLogin(ctx, input.ID, input.Body.ForceRestart)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &cliWebLoginStartResponse{CacheControl: "no-store", Body: out}, nil
	})
	type cliWebLoginCodeInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"目标独立 CLI 环境标识"`
		Body          struct {
			Code string `json:"code" minLength:"1" maxLength:"4096" doc:"谷歌授权页显示的一次性授权码或完整回调链接"`
		}
	}
	type cliWebLoginCodeResponse struct {
		CacheControl string `header:"Cache-Control"`
		Body         CLIEnvironmentCompletion
	}
	huma.Register(api, huma.Operation{
		OperationID: "submit-cli-web-login-code",
		Method:      http.MethodPost,
		Path:        "/api/accounts/cli/environments/{id}/login/code",
		Summary:     "向等待中的官方命令行提交一次性授权码并自动登记账号",
		Description: "授权码格式错误或被拒绝时返回 400。官方 CLI 连接上游换证失败时返回 502，可重新生成授权链接。",
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusBadGateway},
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *cliWebLoginCodeInput) (*cliWebLoginCodeResponse, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		out, err := svc.SubmitCLIWebLoginCode(ctx, input.ID, input.Body.Code)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &cliWebLoginCodeResponse{CacheControl: "no-store", Body: out}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "cancel-cli-web-login",
		Method:      http.MethodDelete,
		Path:        "/api/accounts/cli/environments/{id}/login",
		Summary:     "取消并回收正在等待授权码的官方命令行进程",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*struct{ Body CLIWebLoginCancelResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		out, err := svc.CancelCLIWebLogin(ctx, input.ID)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body CLIWebLoginCancelResult }{out}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "cancel-cli-environment",
		Method:      http.MethodDelete,
		Path:        "/api/accounts/cli/environments/{id}",
		Summary:     "取消并废除待完成的官方 CLI 登录环境",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*struct{ Body CLIWebLoginCancelResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.CancelCLIEnvironment(ctx, input.ID); err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body CLIWebLoginCancelResult }{Body: CLIWebLoginCancelResult{OK: true, Message: "已取消并回收待完成 CLI 登录环境"}}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "verify-official-colab-cli-profile", Method: http.MethodPost,
		Path: "/api/accounts/cli/verify", Summary: "验证指定的官方 Colab CLI 已授权环境", Tags: []string{"账号保险库"},
	}, func(ctx context.Context, input *authOnlyInput) (*struct{ Body CLIProfileStatus }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		return &struct{ Body CLIProfileStatus }{Body: svc.VerifyCLIProfile(ctx)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-accounts",
		Method:      http.MethodGet,
		Path:        "/api/accounts",
		Summary:     "查询全部多账号列表与全池实时燃速预测",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *authOnlyInput) (*struct{ Body AccountListSummary }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ListAccounts(ctx)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body AccountListSummary }{Body: *res}, nil
	})

	type createAccountReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          AccountCreateInput
	}
	huma.Register(api, huma.Operation{
		OperationID: "create-account",
		Method:      http.MethodPost,
		Path:        "/api/accounts",
		Summary:     "新建谷歌算力或存储账号",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *createAccountReq) (*struct{ Body AccountOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.CreateAccount(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body AccountOut }{Body: *res}, nil
	})

	type patchAccountReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"目标账号唯一标识"`
		Body          AccountUpdateInput
	}
	huma.Register(api, huma.Operation{
		OperationID: "update-account",
		Method:      http.MethodPatch,
		Path:        "/api/accounts/{id}",
		Summary:     "局部更新账号配置、状态、代理或凭据",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *patchAccountReq) (*struct{ Body AccountOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.UpdateAccount(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body AccountOut }{Body: *res}, nil
	})

	type deleteAccountOut struct {
		Body struct {
			OK      bool   `json:"ok" doc:"删除是否成功"`
			ID      string `json:"id" doc:"已删除的账号标识"`
			Message string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-account",
		Method:      http.MethodDelete,
		Path:        "/api/accounts/{id}",
		Summary:     "删除指定账号及其算力批次",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*deleteAccountOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeleteAccount(ctx, input.ID, "admin"); err != nil {
			return nil, mapAccountError(err)
		}
		out := &deleteAccountOut{}
		out.Body.OK = true
		out.Body.ID = input.ID
		out.Body.Message = "已安全删除该账号及关联算力批次"
		return out, nil
	})

	type oauthStartReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          PKCEStartInputBody
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-account-oauth-config-status", Method: http.MethodGet,
		Path: "/api/accounts/oauth/status", Summary: "检查本站 Google OAuth 配置", Tags: []string{"账号保险库"},
	}, func(ctx context.Context, input *authOnlyInput) (*struct{ Body OAuthConfigStatus }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		return &struct{ Body OAuthConfigStatus }{Body: svc.OAuthConfigStatus(ctx)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "start-account-oauth-pkce",
		Method:      http.MethodPost,
		Path:        "/api/accounts/oauth/start",
		Summary:     "启动三步 OAuth2 PKCE 授权并生成授权链接",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *oauthStartReq) (*struct{ Body PKCEStartOutputBody }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.StartOAuthPKCE(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body PKCEStartOutputBody }{Body: *res}, nil
	})

	type oauthExchangeReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          PKCEExchangeInputBody
	}
	huma.Register(api, huma.Operation{
		OperationID: "exchange-account-oauth-pkce",
		Method:      http.MethodPost,
		Path:        "/api/accounts/oauth/exchange",
		Summary:     "提交授权码或回调链接完成 PKCE 换证入库",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *oauthExchangeReq) (*struct{ Body PKCEExchangeOutputBody }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ExchangeOAuthPKCE(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body PKCEExchangeOutputBody }{Body: *res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "sync-account",
		Method:      http.MethodPost,
		Path:        "/api/accounts/{id}/sync",
		Summary:     "同步单个账号的官方余额、实时燃速与云端实例",
		Description: "同一账号每 30 秒可手动同步一次。冷却期间返回 429，Retry-After 响应头为剩余秒数。",
		Errors:      []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusGatewayTimeout},
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*struct{ Body SyncAccountResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.syncAccount(ctx, input.ID, "admin", true)
		if err != nil {
			if wait, ok := err.(manualSyncCooldown); ok {
				return nil, huma.ErrorWithHeaders(huma.NewError(http.StatusTooManyRequests, wait.Error()),
					http.Header{"Retry-After": []string{strconv.Itoa(int(wait))}})
			}
			if wait := svc.manualSyncs.remaining(input.ID, svc.now()); wait > 0 && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrAccountFrozen) {
				return nil, huma.ErrorWithHeaders(mapAccountError(err), http.Header{"Retry-After": []string{strconv.Itoa(wait)}})
			}
			return nil, mapAccountError(err)
		}
		return &struct{ Body SyncAccountResult }{Body: *res}, nil
	})

	type setupAsyncQuotaReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"目标账号唯一标识"`
		Body          AsyncQuotaSetupInputBody
	}
	huma.Register(api, huma.Operation{
		OperationID: "setup-account-async-quota",
		Method:      http.MethodPost,
		Path:        "/api/accounts/{id}/async-quota",
		Summary:     "检测、自动启用或手动配置官方命令行账号的异步抢卡配额项目",
		Description: "支持 action=auto（自动探测并启用）、set（手动指定配额项目并校验启用）、clear（清除手动覆盖并恢复自动）。非法项目编号返回 400。",
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusBadGateway},
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *setupAsyncQuotaReq) (*struct{ Body AsyncQuotaSetupOutputBody }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.SetupAccountAsyncQuota(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body AsyncQuotaSetupOutputBody }{Body: *res}, nil
	})

	type syncAllReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          SyncAllInputBody
	}
	huma.Register(api, huma.Operation{
		OperationID: "sync-all-accounts",
		Method:      http.MethodPost,
		Path:        "/api/accounts/sync-all",
		Summary:     "并发限流一键批量同步多个账号官方账单",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *syncAllReq) (*struct{ Body SyncAllResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.syncAllAccounts(ctx, input.Body, "admin", true)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body SyncAllResult }{Body: *res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-account-batches",
		Method:      http.MethodGet,
		Path:        "/api/accounts/{id}/batches",
		Summary:     "查询指定账号全部 90 天计算单元批次",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*struct{ Body AccountBatchesSummary }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ListBatches(ctx, input.ID)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body AccountBatchesSummary }{Body: *res}, nil
	})

	type addBatchReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"目标账号唯一标识"`
		Body          AddBatchInput
	}
	huma.Register(api, huma.Operation{
		OperationID: "add-account-batch",
		Method:      http.MethodPost,
		Path:        "/api/accounts/{id}/batches",
		Summary:     "为指定账号追加一笔 90 天计算单元批次",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *addBatchReq) (*struct{ Body CUBatchOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.AddBatch(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		return &struct{ Body CUBatchOut }{Body: *res}, nil
	})

	type confirmBatchExpiryReq struct {
		Authorization string `header:"Authorization"`
		ID            string `path:"id" minLength:"1"`
		BatchID       string `path:"batch_id" minLength:"1"`
		Body          struct {
			ExpiresAt string `json:"expires_at" minLength:"1" maxLength:"64" doc:"已核实的真实到期时间（RFC3339，含时区）"`
		}
	}
	type confirmBatchExpiryOutput struct {
		Body struct {
			OK            bool    `json:"ok"`
			ActiveBalance float64 `json:"active_balance"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "confirm-account-batch-expiry",
		Method:      http.MethodPost,
		Path:        "/api/accounts/{id}/batches/{batch_id}/confirm-expiry",
		Summary:     "人工确认算力批次真实到期时间",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *confirmBatchExpiryReq) (*confirmBatchExpiryOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		balance, err := svc.ConfirmBatchExpiry(ctx, input.ID, input.BatchID, input.Body.ExpiresAt, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		out := &confirmBatchExpiryOutput{}
		out.Body.OK, out.Body.ActiveBalance = true, balance
		return out, nil
	})

	type deleteExpiredBatchesOutput struct {
		Body struct {
			Deleted   int    `json:"deleted" doc:"本次清理的已过期或已耗尽批次数量"`
			AccountID string `json:"account_id" doc:"目标账号唯一标识"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-account-expired-batches",
		Method:      http.MethodDelete,
		Path:        "/api/accounts/{id}/batches/expired",
		Summary:     "一键安全清理指定账号下已过期或已耗尽的历史计算单元批次",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*deleteExpiredBatchesOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		deleted, err := svc.DeleteExpiredBatches(ctx, input.ID, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		out := &deleteExpiredBatchesOutput{}
		out.Body.Deleted = deleted
		out.Body.AccountID = input.ID
		return out, nil
	})

	type deleteBatchInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"目标账号唯一标识"`
		BatchID       string `path:"batch_id" minLength:"1" doc:"待删除算力批次编号"`
	}
	type deleteBatchOutput struct {
		Body struct {
			OK            bool    `json:"ok" doc:"是否删除成功"`
			ID            string  `json:"id" doc:"已删除批次编号"`
			AccountID     string  `json:"account_id" doc:"所属账号编号"`
			ActiveBalance float64 `json:"active_balance" doc:"删除后账号最新有效计算单元余额"`
			Message       string  `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-account-batch",
		Method:      http.MethodDelete,
		Path:        "/api/accounts/{id}/batches/{batch_id}",
		Summary:     "删除指定账号下错误补录的计算单元批次并重算余额",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *deleteBatchInput) (*deleteBatchOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		bal, err := svc.DeleteBatch(ctx, input.ID, input.BatchID, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		out := &deleteBatchOutput{}
		out.Body.OK = true
		out.Body.ID = input.BatchID
		out.Body.AccountID = input.ID
		out.Body.ActiveBalance = bal
		out.Body.Message = fmt.Sprintf("已删除算力批次，当前有效余额已重算为 %.2f CU", bal)
		return out, nil
	})

	type clearCooldownOutput struct {
		Body struct {
			OK        bool   `json:"ok" doc:"是否成功"`
			AccountID string `json:"account_id" doc:"目标账号编号"`
			Message   string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-account-clear-cooldown",
		Method:      http.MethodPost,
		Path:        "/api/accounts/{id}/clear-cooldown",
		Summary:     "立即解除指定账号的限流冷却状态",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *accountIDInput) (*clearCooldownOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.ClearCooldown(ctx, input.ID, "admin"); err != nil {
			return nil, mapAccountError(err)
		}
		out := &clearCooldownOutput{}
		out.Body.OK = true
		out.Body.AccountID = input.ID
		out.Body.Message = "已立即解除该账号限流冷却状态"
		return out, nil
	})

	type clearAllCooldownsOutput struct {
		Body struct {
			OK           bool   `json:"ok" doc:"是否成功"`
			ClearedCount int64  `json:"cleared_count" doc:"解除冷却的账号数量"`
			Message      string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-accounts-clear-all-cooldowns",
		Method:      http.MethodPost,
		Path:        "/api/accounts/clear-all-cooldowns",
		Summary:     "一键解除全池全部账号的限流冷却状态",
		Tags:        []string{"账号保险库"},
	}, func(ctx context.Context, input *authOnlyInput) (*clearAllCooldownsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		n, err := svc.ClearAllCooldowns(ctx, "admin")
		if err != nil {
			return nil, mapAccountError(err)
		}
		out := &clearAllCooldownsOutput{}
		out.Body.OK = true
		out.Body.ClearedCount = n
		if n > 0 {
			out.Body.Message = fmt.Sprintf("已一键解除 %d 个账号的限流冷却状态", n)
		} else {
			out.Body.Message = "当前没有处于限流冷却状态的账号"
		}
		return out, nil
	})
}

func isIncompleteInventoryConflict(message string) bool {
	return strings.Contains(message, "无法自动定位，请人工终止不需要的会话") ||
		strings.Contains(message, "暂时无法确认实例已释放") ||
		strings.Contains(message, "无法核实实例清单")
}

const inventoryRecordErrPrefix = "记录实例复核结果失败:"

// stripInventoryRecordErr 统一剥离同步复核阶段拼接的底层写库失败尾注（无论是否带前导换行或位于首行），
// 防止单号错误响应、批量同步明细与持久化 last_error 向前端泄露数据库原始报错细节。
func stripInventoryRecordErr(message string) string {
	if idx := strings.Index(message, inventoryRecordErrPrefix); idx >= 0 {
		return strings.TrimSpace(message[:idx])
	}
	return strings.TrimSpace(message)
}

// formatAccountSyncError 将单号/批量同步及持久化 last_error 的对外报错统一清洗与脱敏：
// 已知业务与上游可诊断错误先剥离写库尾注并脱敏凭据后保留；纯内部数据库或未知错误统一经 core.HumanizeInternalError 收口。
func formatAccountSyncError(err error) string {
	if err == nil {
		return ""
	}
	message := stripInventoryRecordErr(colab.RedactSecrets(err.Error()))
	var apiErr *colab.APIError
	var cool manualSyncCooldown
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "同步账号超时，请稍后重试"
	case errors.Is(err, colab.ErrOAuthExchangeFailed):
		return "谷歌授权刷新失败，请重新授权"
	case errors.As(err, &cool):
		if message != "" {
			return message
		}
	case errors.Is(err, colab.ErrCLILoginNetwork),
		errors.Is(err, ErrNotFound),
		errors.Is(err, ErrInvalidInput),
		errors.Is(err, ErrPKCEInvalid),
		errors.Is(err, ErrOAuthConfigMissing),
		errors.Is(err, colab.ErrInvalidTokenURI),
		errors.Is(err, ErrAccountFrozen),
		errors.Is(err, colab.ErrGeoRestricted),
		errors.Is(err, colab.ErrBillingRestricted),
		errors.Is(err, ErrConflict),
		errors.Is(err, colab.ErrUnlocatedCount),
		errors.Is(err, colab.ErrUnlocatedRate),
		errors.Is(err, colab.ErrAuth),
		errors.Is(err, colab.ErrRateLimit),
		errors.Is(err, colab.ErrTooManyAssignments),
		errors.Is(err, colab.ErrCLIUsageRead),
		errors.Is(err, colab.ErrNoCapacity),
		errors.Is(err, colab.ErrInvalidAllocationReply),
		isIncompleteInventoryConflict(message):
		if message != "" {
			return message
		}
	case errors.As(err, &apiErr):
		if message != "" {
			return message
		}
		if fallback := stripInventoryRecordErr(colab.RedactSecrets(apiErr.Error())); fallback != "" {
			return fallback
		}
	}
	return core.HumanizeInternalError("同步账号时发生内部异常，请稍后重试", err)
}

func mapAccountError(err error) error {
	message := stripInventoryRecordErr(colab.RedactSecrets(err.Error()))
	var apiErr *colab.APIError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return huma.NewError(http.StatusGatewayTimeout, "账号同步或上游请求超时，请稍后重试")
	case errors.Is(err, colab.ErrOAuthExchangeFailed):
		return huma.Error401Unauthorized("谷歌授权刷新失败，请重新授权")
	case errors.Is(err, colab.ErrCLILoginNetwork):
		return huma.Error502BadGateway(message)
	case errors.Is(err, ErrNotFound):
		return huma.Error404NotFound(message)
	case errors.Is(err, ErrInvalidInput), errors.Is(err, ErrPKCEInvalid), errors.Is(err, ErrOAuthConfigMissing), errors.Is(err, colab.ErrInvalidTokenURI):
		return huma.Error400BadRequest(message)
	case errors.Is(err, ErrAccountFrozen), errors.Is(err, colab.ErrGeoRestricted), errors.Is(err, colab.ErrBillingRestricted):
		return huma.Error403Forbidden(message)
	case errors.Is(err, ErrConflict), errors.Is(err, colab.ErrUnlocatedCount), errors.Is(err, colab.ErrUnlocatedRate):
		return huma.Error409Conflict(message)
	case errors.Is(err, colab.ErrAuth):
		return huma.Error401Unauthorized(message)
	case errors.Is(err, colab.ErrRateLimit), errors.Is(err, colab.ErrTooManyAssignments):
		return huma.NewError(http.StatusTooManyRequests, message)
	case isIncompleteInventoryConflict(message):
		return huma.Error409Conflict(message)
	case errors.As(err, &apiErr):
		if message == "" {
			message = stripInventoryRecordErr(colab.RedactSecrets(apiErr.Error()))
		}
		return huma.Error502BadGateway(message)
	case errors.Is(err, colab.ErrCLIUsageRead), errors.Is(err, colab.ErrNoCapacity), errors.Is(err, colab.ErrInvalidAllocationReply):
		return huma.Error502BadGateway(message)
	default:
		return huma.Error500InternalServerError(core.HumanizeInternalError("处理账号业务时发生内部异常，请稍后重试", err))
	}
}
