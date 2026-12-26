// 包 accounts 实现三步谷歌 OAuth2 + PKCE 启动与回调换证流程及托管令牌自动刷新。
package accounts

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type pkceSessionMeta struct {
	CLIWeb               *cliWebBinding   `json:"cli_web,omitempty"`
	ReauthorizeAccountID string           `json:"reauthorize_account_id,omitempty"`
	Mode                 core.RuntimeMode `json:"mode,omitempty"`
	Alias                string           `json:"alias"`
	Email                string           `json:"email"`
	Tier                 string           `json:"tier"`
	Role                 string           `json:"role"`
	Note                 string           `json:"note"`
	StorageAccountID     *string          `json:"storage_account_id,omitempty"`
	ProxyEncrypted       string           `json:"proxy_encrypted"`
	ProxyURLMasked       *string          `json:"proxy_url_masked,omitempty"`
}

// resolveOAuthConfig 合并显式覆盖、环境变量与 system_settings 中的谷歌 OAuth 客户端配置。
func (s *Service) resolveOAuthConfig(ctx context.Context) colab.OAuthConfig {
	if s.oauthConfigOverride != nil {
		return *s.oauthConfigOverride
	}
	cfg := colab.LoadOAuthConfigFromEnv()
	if cfg.ClientID == "" && s.store != nil && s.store.SQL != nil {
		var raw string
		if err := s.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'google_oauth_client'`).Scan(&raw); err == nil && raw != "" {
			var stored struct {
				ClientType            string `json:"client_type"`
				ClientID              string `json:"client_id"`
				ClientSecretEncrypted string `json:"client_secret_encrypted"`
				RedirectURI           string `json:"redirect_uri"`
			}
			if json.Unmarshal([]byte(raw), &stored) == nil {
				if strings.TrimSpace(stored.ClientType) != "" {
					cfg.ClientType = strings.TrimSpace(stored.ClientType)
				}
				if strings.TrimSpace(stored.ClientID) != "" {
					cfg.ClientID = strings.TrimSpace(stored.ClientID)
				}
				if strings.TrimSpace(stored.RedirectURI) != "" {
					cfg.RedirectURI = strings.TrimSpace(stored.RedirectURI)
				}
				if strings.TrimSpace(stored.ClientSecretEncrypted) != "" && s.vault != nil {
					if plain, decErr := s.vault.Decrypt(stored.ClientSecretEncrypted); decErr == nil {
						cfg.ClientSecret = strings.TrimSpace(plain)
					}
				}
			}
		}
	}
	return cfg
}

// StartOAuthPKCE 执行三步开放授权第 1 步：生成 PKCE S256 会话、落库加密校验串并构造授权链接。
func (s *Service) StartOAuthPKCE(ctx context.Context, input PKCEStartInputBody, actor string) (*PKCEStartOutputBody, error) {
	return s.startOAuthPKCE(ctx, input, actor, nil)
}

func (s *Service) startOAuthPKCE(ctx context.Context, input PKCEStartInputBody, actor string, web *cliWebBinding) (*PKCEStartOutputBody, error) {
	mode := s.ResolveRuntimeMode(ctx)
	target := strings.TrimSpace(input.ReauthorizeAccountID)
	if target != "" {
		record, err := s.reauthorizationTarget(ctx, s.store.SQL, target, mode, false)
		if err != nil {
			return nil, err
		}
		input.Alias, input.Email, input.Role, input.Tier = record.alias, record.email, record.role, record.tier
		input.StorageAccountID, input.ProxyURL, input.Note = nil, nil, ""
	}
	alias, err := sanitizeAlias(input.Alias)
	if err != nil {
		return nil, err
	}
	tier, err := normalizeTier(input.Tier)
	if err != nil {
		return nil, err
	}
	role, err := normalizeRole(input.Role)
	if err != nil {
		return nil, err
	}
	note, err := sanitizeNote(input.Note)
	if err != nil {
		return nil, err
	}
	cleanEmail := strings.TrimSpace(input.Email)
	if cleanEmail != "" {
		cleanEmail, err = sanitizeEmail(cleanEmail)
		if err != nil {
			return nil, err
		}
	}

	var cleanProxy, proxyEnc string
	var proxyMasked *string
	if input.ProxyURL != nil {
		cleanProxy, err = validateProxyURL(*input.ProxyURL)
		if err != nil {
			return nil, err
		}
		if cleanProxy != "" {
			proxyEnc, err = s.vault.Encrypt(cleanProxy)
			if err != nil {
				return nil, fmt.Errorf("加密开放授权代理失败: %w", err)
			}
			m := MaskProxyURL(cleanProxy)
			proxyMasked = &m
		}
	}

	oauthCfg := s.resolveOAuthConfig(ctx)
	oauthCfg.Scopes = scopesForRole(role)
	if err := s.checkWebReauthorization(ctx, target, oauthCfg); err != nil {
		return nil, err
	}
	if status := assessOAuthConfig(mode, oauthCfg); !status.Ready {
		return nil, fmt.Errorf("%w：%s", ErrOAuthConfigMissing, status.Message)
	}
	if web != nil {
		callback, err := url.Parse(oauthCfg.RedirectURI)
		if mode != core.ModeLive || strings.EqualFold(oauthCfg.ClientType, "desktop") || err != nil || callback.Path != colab.OAuthCallbackPath || callback.RawQuery != "" {
			return nil, fmt.Errorf("%w：网页 CLI 授权需要真实模式和已登记的本站 Web 客户端回调地址", ErrOAuthConfigMissing)
		}
		web.ClientConfigHash = core.HashToken(oauthCfg.ClientID + "\x00" + oauthCfg.RedirectURI)
	}

	pkcePair, err := colab.GeneratePKCE()
	if err != nil {
		return nil, err
	}
	state, err := core.RandomURLToken(24)
	if err != nil {
		return nil, fmt.Errorf("生成开放授权状态码失败: %w", err)
	}
	if web != nil {
		state = cliWebStatePrefix + state
	}
	verifierEnc, err := s.vault.Encrypt(pkcePair.CodeVerifier)
	if err != nil {
		return nil, fmt.Errorf("加密 PKCE 校验原文失败: %w", err)
	}

	now := s.now()
	nowISO := formatISOUTC(now)
	expiresISO := formatISOUTC(now.Add(15 * time.Minute))
	sessionID := "pkce-" + uuid.NewString()[:12]
	if web != nil {
		sessionID = "pkce-" + uuid.NewString()
	}

	// 先在事务外构造授权链接（含 oauthFactory 与 BuildAuthURL），失败时不写库避免产生孤儿会话与环境记录。
	var authURL, instructions string
	if mode == core.ModeSimulation {
		q := url.Values{}
		clientID := oauthCfg.ClientID
		if clientID == "" {
			clientID = "SIMULATION-PKCE-CLIENT"
		}
		q.Set("client_id", clientID)
		q.Set("redirect_uri", oauthCfg.RedirectURI)
		q.Set("response_type", "code")
		q.Set("scope", oauthCfg.Scopes)
		q.Set("state", state)
		q.Set("code_challenge", pkcePair.CodeChallenge)
		q.Set("code_challenge_method", "S256")
		q.Set("nexus_mode", "simulation")
		if cleanEmail != "" {
			q.Set("login_hint", cleanEmail)
		}
		authURL = "https://oauth-sim.colab-nexus.invalid/authorize?" + q.Encode()
		instructions = "【离线演练模式】第 1 步已生成 PKCE 会话；第 2 步可提交任意测试授权码或完整回调链接完成演练换证。"
	} else {
		oauthClient, clientErr := s.oauthFactory(oauthCfg, cleanProxy)
		if clientErr != nil {
			return nil, clientErr
		}
		defer closeIdleIfSupported(oauthClient)
		authURL, err = oauthClient.BuildAuthURL(state, pkcePair.CodeChallenge, cleanEmail)
		if err != nil {
			return nil, err
		}
		instructions = "点「新窗口打开」，在 Google 登录目标账号并确认授权。跳回本站后，复制地址栏的完整链接，再切回当前标签粘贴提交。授权会话有效期为 15 分钟。"
	}

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		boundStorage, bindErr := s.validateStorageBindingTx(ctx, tx, input.StorageAccountID, "")
		if bindErr != nil {
			return bindErr
		}
		metaBytes, _ := json.Marshal(pkceSessionMeta{
			CLIWeb:               web,
			ReauthorizeAccountID: target,
			Mode:                 mode,
			Alias:                alias,
			Email:                cleanEmail,
			Tier:                 tier,
			Role:                 role,
			Note:                 note,
			StorageAccountID:     boundStorage,
			ProxyEncrypted:       proxyEnc,
			ProxyURLMasked:       proxyMasked,
		})
		if _, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO oauth_pkce_sessions (
				session_id, state, code_verifier, code_challenge,
				payload_json, expires_at, consumed, created_at
			) VALUES (?, ?, ?, ?, ?, ?, 0, ?)`,
			sessionID, state, verifierEnc, pkcePair.CodeChallenge, string(metaBytes), expiresISO, nowISO,
		); execErr != nil {
			return execErr
		}
		if web != nil {
			if _, err := tx.ExecContext(ctx, "INSERT INTO cli_account_environments(id,alias,expires_at,result_status) VALUES(?,?,?,'authenticating')", web.EnvironmentID, web.EnvironmentID, expiresISO); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}

	s.writeAuditLog(ctx, actor, "account.oauth_pkce_start", sessionID, "ok", fmt.Sprintf("启动账号「%s」PKCE 开放授权（模式：%s）", alias, mode), nil)
	return &PKCEStartOutputBody{
		SessionID:     sessionID,
		State:         state,
		CodeChallenge: pkcePair.CodeChallenge,
		AuthURL:       authURL,
		Mode:          string(mode),
		ExpiresAt:     expiresISO,
		Instructions:  instructions,
	}, nil
}

// ExchangeOAuthPKCE 执行三步开放授权第 3 步：校验 state 与单次消费、换取令牌、拉取邮箱并加密入库。
func (s *Service) ExchangeOAuthPKCE(ctx context.Context, input PKCEExchangeInputBody, actor string) (*PKCEExchangeOutputBody, error) {
	return s.exchangeOAuthPKCE(ctx, input, actor, nil)
}

func (s *Service) exchangeOAuthPKCE(ctx context.Context, input PKCEExchangeInputBody, actor string, web *cliWebBinding) (*PKCEExchangeOutputBody, error) {
	code, urlState, err := colab.ExtractCodeAndState(input.Code)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrInvalidInput, err.Error())
	}
	cleanState := strings.TrimSpace(input.State)
	if urlState != "" && subtle.ConstantTimeCompare([]byte(urlState), []byte(cleanState)) != 1 {
		return nil, fmt.Errorf("%w：此链接的会话标识（state）与当前会话不一致。请使用本次授权返回的完整链接。若已关闭对应标签，请返回上一步重新生成链接", ErrPKCEInvalid)
	}

	now := s.now()
	mode := s.ResolveRuntimeMode(ctx)

	var storedState, verifierEnc, payloadJSON, expiresAt string
	var consumed int
	err = s.store.SQL.QueryRowContext(
		ctx,
		`SELECT state, code_verifier, payload_json, expires_at, consumed
		 FROM oauth_pkce_sessions WHERE session_id = ?`,
		strings.TrimSpace(input.SessionID),
	).Scan(&storedState, &verifierEnc, &payloadJSON, &expiresAt, &consumed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：未找到对应的开放授权会话", ErrPKCEInvalid)
	}
	if err != nil {
		return nil, err
	}
	if consumed != 0 {
		return nil, fmt.Errorf("%w：该开放授权会话已被使用，禁止重复提交", ErrPKCEInvalid)
	}
	if subtle.ConstantTimeCompare([]byte(storedState), []byte(cleanState)) != 1 {
		return nil, fmt.Errorf("%w：授权状态校验码（state）不匹配", ErrPKCEInvalid)
	}
	if exp, ok := parseISOUTC(expiresAt); !ok || !exp.After(now) {
		return nil, fmt.Errorf("%w：开放授权会话已超过 15 分钟有效期，请重新发起", ErrPKCEInvalid)
	}

	verifier, err := s.vault.Decrypt(verifierEnc)
	if err != nil {
		return nil, fmt.Errorf("解密 PKCE 校验原文失败: %w", err)
	}
	var meta pkceSessionMeta
	if err := json.Unmarshal([]byte(payloadJSON), &meta); err != nil {
		return nil, fmt.Errorf("解析开放授权会话元数据失败: %w", err)
	}
	if (meta.CLIWeb != nil) != (web != nil) {
		return nil, fmt.Errorf("%w：此授权需要从发起绑定的浏览器返回", ErrPKCEInvalid)
	}
	if meta.Mode == "" {
		// 旧版本把模式保存在启动审计中。已有会话仍可在原模式下完成。
		detail := fmt.Sprintf("启动账号「%s」PKCE 开放授权（模式：%s）", meta.Alias, mode)
		var found int
		if err := s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource=? AND action='account.oauth_pkce_start' AND status='ok' AND detail=?`, strings.TrimSpace(input.SessionID), detail).Scan(&found); err != nil {
			return nil, err
		}
		if found > 0 {
			meta.Mode = mode
		}
	}
	if meta.Mode != mode {
		return nil, fmt.Errorf("%w：运行模式与发起授权时不一致，请重新发起授权", ErrPKCEInvalid)
	}
	var proxyPlain string
	if meta.ProxyEncrypted != "" {
		proxyPlain, err = s.vault.Decrypt(meta.ProxyEncrypted)
		if err != nil {
			return nil, fmt.Errorf("解密会话代理失败: %w", err)
		}
		proxyPlain = strings.TrimSpace(proxyPlain)
	}
	// 换证与用户信息查询的有效出口代理：优先使用会话独立代理；定向重授权时沿用目标账号代理；
	// 均为空时统一回退面板加密存储的系统默认出口代理（解密或校验失败严阻直连谷歌），且绝不写死为新账号独立代理。
	exchangeProxy := proxyPlain
	if mode != core.ModeSimulation {
		if exchangeProxy == "" && meta.ReauthorizeAccountID != "" {
			targetProxy, proxyErr := s.accountEgressProxy(ctx, meta.ReauthorizeAccountID)
			if proxyErr == nil {
				exchangeProxy = targetProxy
			} else if !errors.Is(proxyErr, sql.ErrNoRows) {
				return nil, proxyErr
			}
		}
		if exchangeProxy == "" {
			exchangeProxy, err = s.resolveSystemDefaultProxy(ctx)
			if err != nil {
				return nil, err
			}
		}
	}

	resolvedEmail := strings.TrimSpace(meta.Email)
	subject := ""
	var credentials map[string]any
	initCU := 0.0

	if mode == core.ModeSimulation {
		if resolvedEmail == "" {
			resolvedEmail = fmt.Sprintf("sim-%s@example.invalid", uuid.NewString()[:8])
		}
		sum := sha256.Sum256([]byte(code))
		credentials = map[string]any{
			"type":             "simulation_oauth_pkce",
			"mode":             "simulation",
			"access_token":     "FAKE-SIM-ACCESS-" + uuid.NewString()[:12] + "-TEST-ONLY",
			"refresh_token":    "FAKE-SIM-REFRESH-" + uuid.NewString()[:12] + "-TEST-ONLY",
			"token_uri":        colab.DefaultGoogleTokenURL,
			"auth_code_digest": hex.EncodeToString(sum[:8]),
			"pkce_verified":    true,
			"obtained_at":      formatISOUTC(now),
			"expires_at":       formatISOUTC(now.Add(time.Hour)),
		}
		switch meta.Tier {
		case "free":
			initCU = 0
		case "pro_plus":
			initCU = 500
		case "enterprise":
			initCU = 1000
		default:
			initCU = 100
		}
	} else {
		oauthCfg := s.resolveOAuthConfig(ctx)
		oauthCfg.Scopes = scopesForRole(meta.Role)
		if err := s.checkWebReauthorization(ctx, meta.ReauthorizeAccountID, oauthCfg); err != nil {
			return nil, err
		}
		if web != nil && web.ClientConfigHash != core.HashToken(oauthCfg.ClientID+"\x00"+oauthCfg.RedirectURI) {
			return nil, fmt.Errorf("%w：本站 Google 客户端已改变，请重新发起授权", ErrPKCEInvalid)
		}
		if status := assessOAuthConfig(mode, oauthCfg); !status.Ready {
			return nil, fmt.Errorf("%w：%s", ErrOAuthConfigMissing, status.Message)
		}
		oauthClient, clientErr := s.oauthFactory(oauthCfg, exchangeProxy)
		if clientErr != nil {
			return nil, clientErr
		}
		defer closeIdleIfSupported(oauthClient)
		tok, exErr := oauthClient.ExchangeCode(ctx, code, verifier)
		if exErr != nil {
			return nil, fmt.Errorf("%w：谷歌授权换证失败，请重新发起授权", ErrInvalidInput)
		}
		info, infoErr := oauthClient.FetchUserInfo(ctx, tok.AccessToken)
		if infoErr != nil || info == nil || !info.VerifiedEmail || strings.TrimSpace(info.Email) == "" {
			return nil, fmt.Errorf("%w：谷歌未能确认授权账号的邮箱，请重新发起授权并允许访问邮箱", ErrInvalidInput)
		}
		resolvedEmail, err = sanitizeEmail(info.Email)
		if err != nil {
			return nil, fmt.Errorf("%w：谷歌返回的授权邮箱格式无效，请重新发起授权", ErrInvalidInput)
		}
		if strings.TrimSpace(tok.RefreshToken) == "" {
			return nil, fmt.Errorf("%w：Google 未提供离线刷新授权，请重新发起账号绑定并确认离线访问", ErrInvalidInput)
		}
		if err := validateGrantedRoleScopes(meta.Role, tok.Scope); err != nil {
			return nil, err
		}
		if web != nil && !webCLIIdentityScopesGranted(tok.Scope) {
			return nil, fmt.Errorf("%w：Google 未授予 CLI 所需的身份和邮箱权限", ErrInvalidInput)
		}
		subject = strings.TrimSpace(info.ID)
		if subject == "" {
			return nil, fmt.Errorf("%w：Google 未返回稳定的用户身份标识，请重新发起授权", ErrInvalidInput)
		}
		// 不将站点动态管理的 client_secret 静态冻结在单账号密文中：刷新令牌时按 client_id 动态取站点最新客户端密钥，
		// 避免管理员在 Google Cloud 轮换客户端密钥并更新面板配置后存量账号集体失效。
		credentials = map[string]any{
			"type":          "google_oauth_pkce",
			"mode":          "live",
			"colab_api":     "public_v1beta",
			"client_id":     oauthCfg.ClientID,
			"access_token":  tok.AccessToken,
			"refresh_token": tok.RefreshToken,
			"token_type":    tok.TokenType,
			"scope":         tok.Scope,
			"token_uri":     colab.DefaultGoogleTokenURL,
			"google_email":  resolvedEmail,
			"obtained_at":   formatISOUTC(now),
			"expires_at":    formatISOUTC(tok.ExpiresAt),
		}
		if web != nil {
			if err := s.installWebCLIProfile(ctx, web.EnvironmentID, resolvedEmail, oauthCfg, tok.RefreshToken); err != nil {
				return nil, err
			}
			if web.EmailAlias {
				runes := []rune(MaskEmail(resolvedEmail))
				meta.Alias = string(runes[:min(60, len(runes))])
			}
		}
	}

	var proxyPtr *string
	if proxyPlain != "" {
		proxyPtr = &proxyPlain
	}
	var registration *cliRegistration
	if web != nil {
		registration = &cliRegistration{id: web.EnvironmentID}
	}
	account, err := s.createAccount(ctx, AccountCreateInput{
		Alias:            meta.Alias,
		Email:            resolvedEmail,
		Tier:             meta.Tier,
		Role:             meta.Role,
		StorageAccountID: meta.StorageAccountID,
		Note:             meta.Note,
		ProxyURL:         proxyPtr,
		CUBalance:        initCU,
		CredentialsJSON:  credentials,
	}, actor, &oauthBinding{sessionID: strings.TrimSpace(input.SessionID), targetID: meta.ReauthorizeAccountID, mode: mode, subject: subject, web: web}, registration)
	if err != nil {
		return nil, err
	}

	// 真实模式下尝试执行首次账单与实例同步，失败仅记录 last_error 绝不丢弃已入库账号。
	message := "开放授权换证成功，凭据已加密入库"
	if meta.ReauthorizeAccountID != "" {
		message = "原账号已完成重新授权，凭据已更新，账务和运行状态已保留。"
		if mode == core.ModeLive {
			if err := s.syncWebADC(ctx, account.ID, s.resolveOAuthConfig(ctx)); err != nil {
				message += "命令行凭据尚未同步，下次读取账号或核对实例时自动重试。"
				s.writeAuditLog(ctx, actor, "account.cli_credential_sync", account.ID, "warning", "授权已保存，命令行凭据待同步", nil)
			}
		}
	} else if mode == core.ModeLive && meta.Role != "storage" && web == nil {
		if syncRes, syncErr := s.SyncAccount(ctx, account.ID, actor); syncErr == nil && syncRes != nil {
			account = &syncRes.Account
		} else if syncErr != nil {
			message = "账号授权已保存，首次同步云端余额和实例失败。请在账号页查看原因并重试同步。"
			if reloaded, rErr := s.GetAccount(ctx, account.ID); rErr == nil {
				account = reloaded
			}
		}
	}

	s.writeAuditLog(ctx, actor, "account.oauth_pkce_exchange", account.ID, "ok", fmt.Sprintf("账号「%s」完成开放授权换证并加密入库（模式：%s）", account.Alias, mode), nil)
	return &PKCEExchangeOutputBody{
		OK:      true,
		Mode:    string(mode),
		Account: *account,
		Message: message,
	}, nil
}

func (s *Service) decodeAccountCredentials(ctx context.Context, credsEnc string) (StoredCredentials, map[string]any, error) {
	if strings.TrimSpace(credsEnc) == "" {
		return StoredCredentials{}, nil, fmt.Errorf("%w：账号尚未托管开放授权凭据，请先完成 OAuth 授权", colab.ErrAuth)
	}
	var rawMap map[string]any
	if err := s.vault.DecryptJSON(credsEnc, &rawMap); err != nil {
		return StoredCredentials{}, nil, fmt.Errorf("解密账号凭据失败: %w", err)
	}
	creds, merged := parseStoredCredentialsMap(rawMap)
	if (merged["mode"] == "simulation" || merged["type"] == "simulation_oauth_pkce") && s.ResolveRuntimeMode(ctx) == core.ModeLive {
		return StoredCredentials{}, nil, fmt.Errorf("%w：此账号仅用于离线演练，请绑定真实 Google 账号", colab.ErrAuth)
	}
	return creds, merged, nil
}

// ensureValidAccessToken 解密账号托管凭据，必要时自动调用谷歌刷新令牌端点并回写密文。
func (s *Service) ensureValidAccessToken(ctx context.Context, accountID, credsEnc, proxyPlain string) (string, error) {
	token, _, err := s.resolveValidAccountGrant(ctx, accountID, credsEnc, proxyPlain)
	return token, err
}

// lockTokenRefresh 串行化同一账号的 OAuth 临期刷新，避免并发协程重复打爆谷歌令牌端点或在刷新令牌轮换时竞争。
func (s *Service) lockTokenRefresh(ctx context.Context, accountID string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active, loaded := s.tokenRefreshes.LoadOrStore(accountID, done)
		if !loaded {
			return func() {
				s.tokenRefreshes.Delete(accountID)
				close(done)
			}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-active.(chan struct{}):
		}
	}
}

func (s *Service) resolveValidAccountGrant(ctx context.Context, accountID, credsEnc, proxyPlain string) (string, bool, error) {
	creds, merged, err := s.decodeAccountCredentials(ctx, credsEnc)
	if err != nil {
		return "", false, err
	}
	public := merged["colab_api"] == "public_v1beta"
	tok := creds.EffectiveAccessToken()
	now := s.now()

	exp, hasExpiry := creds.EffectiveExpiresAt()
	if tok != "" && (!hasExpiry || exp.After(now.Add(2*time.Minute))) {
		return tok, public, nil
	}

	refreshTok := strings.TrimSpace(creds.RefreshToken)
	if refreshTok == "" {
		if tok != "" && exp.After(now) {
			return tok, public, nil
		}
		return "", false, fmt.Errorf("%w：账号缺少有效访问令牌与刷新令牌，请重新授权", colab.ErrAuth)
	}

	// 单账号单飞互斥：等待方拿锁后优先重读数据库最新密文，若已被前序协程刷新成功则直接复用。
	unlockRefresh, err := s.lockTokenRefresh(ctx, accountID)
	if err != nil {
		return "", false, err
	}
	defer unlockRefresh()

	if s.store != nil && s.store.SQL != nil {
		var latestEnc string
		if qErr := s.store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, accountID).Scan(&latestEnc); qErr == nil && latestEnc != "" && latestEnc != credsEnc {
			latestCreds, latestMerged, decErr := s.decodeAccountCredentials(ctx, latestEnc)
			if decErr == nil {
				credsEnc = latestEnc
				creds = latestCreds
				merged = latestMerged
				public = merged["colab_api"] == "public_v1beta"
				tok = creds.EffectiveAccessToken()
				now = s.now()
				exp, hasExpiry = creds.EffectiveExpiresAt()
				if tok != "" && (!hasExpiry || exp.After(now.Add(2*time.Minute))) {
					return tok, public, nil
				}
				refreshTok = strings.TrimSpace(creds.RefreshToken)
				if refreshTok == "" {
					if tok != "" && exp.After(now) {
						return tok, public, nil
					}
					return "", false, fmt.Errorf("%w：账号缺少有效访问令牌与刷新令牌，请重新授权", colab.ErrAuth)
				}
			}
		}
	}

	oauthCfg := s.resolveOAuthConfig(ctx)
	effectiveClientID := strings.TrimSpace(creds.ClientID)
	effectiveClientSecret := strings.TrimSpace(creds.ClientSecret)
	matchedSiteClient := false
	if cfgID := strings.TrimSpace(oauthCfg.ClientID); cfgID != "" && (effectiveClientID == "" || effectiveClientID == cfgID) {
		effectiveClientID = cfgID
		matchedSiteClient = true
		if cfgSecret := strings.TrimSpace(oauthCfg.ClientSecret); cfgSecret != "" {
			effectiveClientSecret = cfgSecret
		}
	}
	if !matchedSiteClient {
		oauthCfg.ClientID = ""
		oauthCfg.ClientSecret = ""
	}
	oauthClient, err := s.oauthFactory(oauthCfg, proxyPlain)
	if err != nil {
		return "", false, err
	}
	defer closeIdleIfSupported(oauthClient)
	refreshed, err := oauthClient.RefreshToken(ctx, refreshTok, creds.TokenURI, effectiveClientID, effectiveClientSecret)
	if err != nil {
		return "", false, err
	}

	now = s.now()
	merged["access_token"] = refreshed.AccessToken
	merged["token"] = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		merged["refresh_token"] = refreshed.RefreshToken
	}
	if matchedSiteClient && strings.TrimSpace(oauthCfg.ClientSecret) != "" {
		// 仅在站点已配置有效客户端密钥时解除旧静态密钥冻结，使后续刷新始终跟随站点有效密钥；
		// 站点密钥为空时保留账号密文自带的 client_secret，避免下次自动续期失败。
		delete(merged, "client_secret")
	}
	merged["expires_at"] = formatISOUTC(refreshed.ExpiresAt)
	merged["refreshed_at"] = formatISOUTC(now)

	newEnc, err := s.vault.EncryptJSON(merged)
	if err != nil {
		return "", false, fmt.Errorf("加密已刷新的账号授权失败: %w", err)
	}
	var affected int64
	err = db.RunWithRetry(ctx, 3, func() error {
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE accounts SET credentials_encrypted=?, updated_at=? WHERE id=? AND credentials_encrypted=?`, newEnc, formatISOUTC(now), accountID, credsEnc)
		if err != nil {
			return err
		}
		affected, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return "", false, fmt.Errorf("保存已刷新的账号授权失败: %w", err)
	}
	if affected == 1 {
		return refreshed.AccessToken, public, nil
	}
	// 刷新期间管理员可能已重新授权，或另一次刷新已提交。使用数据库中的当前授权。
	var latest string
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id=?`, accountID).Scan(&latest); err != nil {
		return "", false, err
	}
	current, currentGrant, err := s.decodeAccountCredentials(ctx, latest)
	if err != nil {
		return "", false, err
	}
	if token := current.EffectiveAccessToken(); token != "" {
		if expires, known := current.EffectiveExpiresAt(); !known || expires.After(s.now()) {
			return token, currentGrant["colab_api"] == "public_v1beta", nil
		}
	}
	return "", false, fmt.Errorf("%w：账号授权已更新，请重新调用", colab.ErrAuth)
}

// EnsureAccountAccessToken 供算力池、抢卡与隧道等跨领域模块安全获取账号最新有效访问令牌与专属出口代理。
func (s *Service) EnsureAccountAccessToken(ctx context.Context, accountID string) (accessToken, proxyPlain string, err error) {
	token, proxy, _, err := s.EnsureAccountAccess(ctx, accountID)
	return token, proxy, err
}

// EnsureAccountAccess 同时返回当前凭据的访问令牌与对应 Colab API，避免凭据刷新竞争造成版本错配。
func (s *Service) EnsureAccountAccess(ctx context.Context, accountID string) (accessToken, proxyPlain string, publicV1Beta bool, err error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return "", "", false, errors.New("账号服务尚未初始化")
	}
	accountID = strings.TrimSpace(accountID)
	var credsEnc, proxyEnc string
	var webManaged bool
	if scanErr := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT credentials_encrypted, proxy_encrypted, `+ManagedCLIAccountSQL+" AND "+publicAccountBindingSQL+" FROM accounts WHERE id = ?",
		accountID,
	).Scan(&credsEnc, &proxyEnc, &webManaged); scanErr != nil {
		return "", "", false, fmt.Errorf("未找到账号 %s 凭据记录: %w", accountID, scanErr)
	}
	if strings.TrimSpace(proxyEnc) != "" {
		decProxy, decErr := s.vault.Decrypt(proxyEnc)
		if decErr != nil {
			// 专属代理解密失败时不能静默直连谷歌，否则会暴露服务器真实出口并触发账号风控。
			return "", "", false, fmt.Errorf("账号 %s 专属出口代理解密失败，已拒绝直连谷歌: %w", accountID, decErr)
		}
		if clean := strings.TrimSpace(decProxy); clean != "" {
			validated, valErr := validateProxyURL(clean)
			if valErr != nil {
				return "", "", false, fmt.Errorf("账号 %s 专属出口代理未通过安全校验，已拒绝直连谷歌: %w", accountID, valErr)
			}
			proxyPlain = validated
		}
	}
	if proxyPlain == "" {
		// 与同步、运行时调用保持同一出口：账号未配专属代理时，令牌刷新也走系统默认代理；解析或解密失败严阻直连。
		var sysErr error
		proxyPlain, sysErr = s.resolveSystemDefaultProxy(ctx)
		if sysErr != nil {
			return "", "", false, sysErr
		}
	}
	accessToken, publicV1Beta, err = s.resolveValidAccountGrant(ctx, accountID, credsEnc, proxyPlain)
	if err == nil && webManaged {
		// 数据库中令牌尚未到期也要核对命令行凭据，避免锁忙或站点轮换后一直使用旧文件。
		if syncErr := s.syncWebADC(ctx, accountID, s.resolveOAuthConfig(ctx)); syncErr != nil {
			return "", "", false, syncErr
		}
	}
	return accessToken, proxyPlain, publicV1Beta, err
}
