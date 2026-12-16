package accounts

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const cliWebStatePrefix = "cliweb-"

type cliWebBinding struct {
	EnvironmentID    string `json:"environment_id"`
	BrowserHash      string `json:"browser_hash"`
	AdminSessionHash string `json:"admin_session_hash"`
	ClientConfigHash string `json:"client_config_hash"`
	EmailAlias       bool   `json:"email_alias"`
}

type CLIWebOAuthStart struct {
	SessionID string `json:"session_id"`
	AuthURL   string `json:"auth_url"`
	ExpiresAt string `json:"expires_at"`
}

type cliWebStartResponse struct {
	Cookie       string `header:"Set-Cookie"`
	CacheControl string `header:"Cache-Control"`
	Body         CLIWebOAuthStart
}

func registerCLIWebOAuth(api huma.API, svc *Service, authSvc *auth.Service) {
	type input struct {
		Authorization string `header:"Authorization"`
		Body          struct {
			Alias string `json:"alias,omitempty" maxLength:"60"`
		}
	}
	huma.Register(api, huma.Operation{OperationID: "start-cli-web-oauth", Method: http.MethodPost, Path: "/api/accounts/cli/oauth/start", Summary: "在网页授权并添加独立 CLI 账号", Tags: []string{"账号保险库"}}, func(ctx context.Context, input *input) (*cliWebStartResponse, error) {
		token, err := auth.MustAuth(ctx, authSvc, input.Authorization)
		if err != nil {
			return nil, err
		}
		out, err := svc.startCLIWebOAuth(ctx, input.Body.Alias, token)
		if err != nil {
			return nil, mapAccountError(err)
		}
		return out, nil
	})
}

func (s *Service) startCLIWebOAuth(ctx context.Context, alias, adminToken string) (*cliWebStartResponse, error) {
	if _, err := cliExecutable(); err != nil {
		return nil, err
	}
	if _, err := cliProfilesRoot(s.settings.DataDir, true); err != nil {
		return nil, err
	}
	nonce, err := core.RandomURLToken(32)
	if err != nil {
		return nil, err
	}
	web := &cliWebBinding{
		EnvironmentID: "cli-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		BrowserHash:   core.HashToken(nonce), AdminSessionHash: core.HashToken(adminToken),
		EmailAlias: strings.TrimSpace(alias) == "",
	}
	if web.EmailAlias {
		alias = "Google Colab"
	}
	pkce, err := s.startOAuthPKCE(ctx, PKCEStartInputBody{Alias: alias, Tier: "free", Role: "compute"}, "admin", web)
	if err != nil {
		return nil, err
	}
	cookie := http.Cookie{Name: "__Host-colab-cli-" + pkce.SessionID, Value: nonce, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 900}
	return &cliWebStartResponse{cookie.String(), "no-store", CLIWebOAuthStart{pkce.SessionID, pkce.AuthURL, pkce.ExpiresAt}}, nil
}

// OAuthCallback handles browser-bound CLI authorizations. Existing manual PKCE sessions
// keep their original callback page and cannot be submitted to the CLI exchange.
func (s *Service) OAuthCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !strings.HasPrefix(q.Get("state"), cliWebStatePrefix) {
		OAuthCallback(w, r)
		return
	}
	result, id := s.completeCLIWebOAuth(r, q)
	values := url.Values{"cli_oauth": {result}}
	if id != "" {
		values.Set("cli_session", id)
		// 回调收敛后立即清除本次一次性浏览器绑定 Cookie，防止多次绑定累积撑爆请求头。
		http.SetCookie(w, &http.Cookie{
			Name:     "__Host-colab-cli-" + id,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", "/#/accounts?"+values.Encode())
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Service) completeCLIWebOAuth(r *http.Request, q url.Values) (string, string) {
	if len(q["state"]) != 1 || len(q["code"]) > 1 || len(q["error"]) > 1 {
		return "failed", ""
	}
	var id, payload, expires, result string
	var meta pkceSessionMeta
	err := s.store.SQL.QueryRowContext(r.Context(), "SELECT session_id,payload_json,expires_at,web_result FROM oauth_pkce_sessions WHERE state=?", q.Get("state")).Scan(&id, &payload, &expires, &result)
	if err != nil || json.Unmarshal([]byte(payload), &meta) != nil || meta.CLIWeb == nil {
		return "failed", ""
	}
	web := meta.CLIWeb
	cookies := r.CookiesNamed("__Host-colab-cli-" + id)
	if len(cookies) != 1 || subtle.ConstantTimeCompare([]byte(core.HashToken(cookies[0].Value)), []byte(web.BrowserHash)) != 1 {
		return "failed", ""
	}
	now := formatISOUTC(s.now())
	var active bool
	if s.store.SQL.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM admin_sessions WHERE token_hash=? AND revoked=0 AND expires_at>?)", web.AdminSessionHash, now).Scan(&active) != nil || !active || expires <= now {
		return "expired", id
	}
	if result != "" {
		return s.webOAuthResult(r.Context(), id, result), id
	}
	next := "exchanging"
	if q.Get("error") == "access_denied" {
		next = "denied"
	} else if _, _, err := colab.CallbackCodeAndState(q); err != nil {
		next = "failed"
	}
	// A disconnected browser can reload the callback. Let the winning exchange
	// finish, and return the committed outcome to concurrent or repeated requests.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
	defer cancel()
	claim, err := s.store.SQL.ExecContext(ctx, "UPDATE oauth_pkce_sessions SET web_result=? WHERE session_id=? AND web_result='' AND consumed=0 AND expires_at>?", next, id, now)
	if err != nil {
		return "failed", id
	}
	count, err := claim.RowsAffected()
	if err != nil || count != 1 {
		if err := s.store.SQL.QueryRowContext(ctx, "SELECT web_result FROM oauth_pkce_sessions WHERE session_id=?", id).Scan(&result); err != nil {
			return "failed", id
		}
		return s.webOAuthResult(r.Context(), id, result), id
	}
	if next != "exchanging" {
		return next, id
	}
	root, err := cliProfilesRoot(s.settings.DataDir, false)
	lockPath := ""
	if err == nil {
		lockPath = filepath.Join(root, web.EnvironmentID+".login.lock")
		var lease *os.File
		var acquired bool
		lease, acquired, err = colab.TryCLIEnvironmentLease(lockPath)
		if err == nil && acquired {
			_, err = s.exchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: id, State: q.Get("state"), Code: q.Get("code")}, "admin", web)
			_ = lease.Close()
			_ = os.Remove(lockPath)
		} else if err == nil {
			err = errors.New("CLI 环境正在使用")
		}
	}
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	cleanupFailedArtifacts := func() {
		// 凡异常或未落库成功，必须无条件立即删除可能已写入明文刷新令牌的 web-adc.json 目录，
		// 并标记环境过期，绝不等待 15 分钟过期回收。
		_ = s.removeCLIProfile(web.EnvironmentID)
		if lockPath != "" {
			_ = os.Remove(lockPath)
		}
		_ = db.RunWithRetry(cleanup, 3, func() error {
			_, e := s.store.SQL.ExecContext(cleanup, "UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status<>'registered'", web.EnvironmentID)
			return e
		})
	}
	if err != nil {
		// Never expose provider diagnostics, authorization codes or tokens through the redirect.
		cleanupFailedArtifacts()
		markErr := db.RunWithRetry(cleanup, 3, func() error {
			_, e := s.store.SQL.ExecContext(cleanup, "UPDATE oauth_pkce_sessions SET web_result='failed',consumed=1 WHERE session_id=? AND web_result='exchanging'", id)
			return e
		})
		if markErr != nil {
			return "failed", id
		}
		s.writeAuditLog(cleanup, "admin", "account.cli_web_oauth", id, "error", "网页 CLI 授权未完成，请重新发起授权。", nil)
	}
	if s.store.SQL.QueryRowContext(cleanup, "SELECT web_result FROM oauth_pkce_sessions WHERE session_id=?", id).Scan(&result) != nil {
		// 复查结果失败时同样必须清理未确认提交的目录，杜绝明文凭据残留。
		var registered bool
		if qErr := s.store.SQL.QueryRowContext(cleanup, "SELECT EXISTS(SELECT 1 FROM cli_account_environments WHERE id=? AND result_status='registered')", web.EnvironmentID).Scan(&registered); qErr != nil || !registered {
			cleanupFailedArtifacts()
		}
		return "failed", id
	}
	if result != "registered" {
		_ = s.removeCLIProfile(web.EnvironmentID)
		if lockPath != "" {
			_ = os.Remove(lockPath)
		}
	}
	return s.webOAuthResult(r.Context(), id, result), id
}

func (s *Service) webOAuthResult(ctx context.Context, id, result string) string {
	if result == "exchanging" {
		wait, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for result == "exchanging" {
			select {
			case <-wait.Done():
				return "failed"
			case <-tick.C:
				if s.store.SQL.QueryRowContext(wait, "SELECT web_result FROM oauth_pkce_sessions WHERE session_id=?", id).Scan(&result) != nil {
					return "failed"
				}
			}
		}
	}
	switch result {
	case "registered", "already_registered", "denied":
		return result
	default:
		return "failed"
	}
}

func webCLIIdentityScopesGranted(granted string) bool {
	scopes := strings.Fields(granted)
	// Google may omit scope when it granted exactly the requested permissions.
	return len(scopes) == 0 || slices.Contains(scopes, "openid") &&
		(slices.Contains(scopes, "email") || slices.Contains(scopes, "https://www.googleapis.com/auth/userinfo.email"))
}

// Check the original admin session again at commit, including revocation while Google
// or the CLI was being contacted. The environment and PKCE outcome share this transaction.
func (s *Service) claimWebRegistration(ctx context.Context, tx *sql.Tx, b *oauthBinding, now string) error {
	query := "SELECT token_hash FROM admin_sessions WHERE token_hash=? AND revoked=0 AND expires_at>?"
	if s.store.Dialect == db.DialectPostgres {
		query += " FOR SHARE"
	}
	var owner string
	if err := tx.QueryRowContext(ctx, query, b.web.AdminSessionHash, now).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w：原管理员会话已失效", ErrPKCEInvalid)
		}
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE oauth_pkce_sessions SET web_result='registered'
		WHERE session_id=? AND web_result='exchanging' AND consumed=0 AND expires_at>?`, b.sessionID, now)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return fmt.Errorf("%w：原管理员会话已失效或授权已过期", ErrPKCEInvalid)
	}
	_, err = tx.ExecContext(ctx, "UPDATE cli_account_environments SET result_status='pending' WHERE id=? AND result_status='authenticating'", b.web.EnvironmentID)
	return err
}

func (s *Service) installWebCLIProfile(ctx context.Context, id, email string, cfg colab.OAuthConfig, refresh string) error {
	root, err := cliProfilesRoot(s.settings.DataDir, false)
	if err != nil || !cliEnvironmentID.MatchString(id) {
		return errors.New("CLI 环境根目录不可用")
	}
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := colab.WriteCLIWebADC(dir, cfg.ClientID, cfg.ClientSecret, refresh); err != nil {
		return err
	}
	sysProxy, err := s.resolveSystemDefaultProxy(ctx)
	if err != nil {
		return err
	}
	_, err = s.cliSyncProvider(ctx, dir, email, sysProxy)
	return err
}

func (s *Service) checkWebReauthorization(ctx context.Context, id string, cfg colab.OAuthConfig) error {
	if id == "" || (!strings.EqualFold(strings.TrimSpace(cfg.ClientType), "desktop") && strings.TrimSpace(cfg.ClientSecret) != "") {
		return nil
	}
	var managed bool
	if err := s.store.SQL.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM accounts WHERE id=? AND "+ManagedCLIAccountSQL+" AND "+publicAccountBindingSQL+")", id).Scan(&managed); err != nil {
		return err
	}
	if managed {
		return fmt.Errorf("%w：网页登录账号需要带密钥的本站 Web 客户端", ErrOAuthConfigMissing)
	}
	return nil
}

// webADCPrivateMode 检查网页命令行凭据文件在类 Unix 系统上是否满足仅属主可读写（0600，无组/其他位权限）。
func webADCPrivateMode(goos string, mode os.FileMode) bool {
	return goos == "windows" || mode.Perm()&0077 == 0
}

func webADCMatches(dir string, cfg colab.OAuthConfig, refresh string) bool {
	path := filepath.Join(dir, "web-adc.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 || !webADCPrivateMode(runtime.GOOS, info.Mode()) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false
	}
	var grant struct {
		Type    string `json:"type"`
		ID      string `json:"client_id"`
		Secret  string `json:"client_secret"`
		Refresh string `json:"refresh_token"`
	}
	return json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&grant) == nil && grant.Type == "authorized_user" && grant.ID == cfg.ClientID && grant.Secret == cfg.ClientSecret && grant.Refresh == refresh
}

// lockWebADCSync 进程内按账号串行化 web-adc.json 同步写盘，防止密钥或刷新令牌轮换后并发争抢非阻塞操作锁误报 409。
func (s *Service) lockWebADCSync(ctx context.Context, accountID string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active, loaded := s.webADCSyncs.LoadOrStore(accountID, done)
		if !loaded {
			return func() {
				s.webADCSyncs.Delete(accountID)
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

// 仅同步已登记、已绑定站点网页授权的 CLI 环境。持有原生命令行操作锁后重读授权，
// 较早返回的刷新结果不能覆盖管理员刚完成的定向重授权。
func (s *Service) syncWebADC(ctx context.Context, id string, cfg colab.OAuthConfig) error {
	id = strings.TrimSpace(id)
	var profile, enc string
	err := s.store.SQL.QueryRowContext(ctx, "SELECT cli_profile_dir,credentials_encrypted FROM accounts WHERE id=? AND "+ManagedCLIAccountSQL+" AND "+publicAccountBindingSQL, id).Scan(&profile, &enc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err := checkedCLIProfile(s.settings.DataDir, profile)
	if err != nil {
		return err
	}
	if enc == "" {
		return nil
	}
	creds, _, err := s.decodeAccountCredentials(ctx, enc)
	if err != nil {
		return err
	}
	// 旧导入包只有现存 ADC 和账号来源元数据，不能凭空重建或覆盖文件。
	if creds.ClientID == "" && creds.RefreshToken == "" {
		return nil
	}
	if creds.ClientID == "" || creds.ClientID != cfg.ClientID || cfg.ClientSecret == "" || creds.RefreshToken == "" {
		return fmt.Errorf("%w：网页授权客户端已变更，请重新授权", ErrConflict)
	}
	if webADCMatches(dir, cfg, creds.RefreshToken) {
		return nil
	}
	unlockADC, err := s.lockWebADCSync(ctx, id)
	if err != nil {
		return err
	}
	defer unlockADC()
	// 拿到进程内账号锁后复查磁盘凭据是否已由前序并发请求写好，避免无谓争抢非阻塞文件锁。
	if webADCMatches(dir, cfg, creds.RefreshToken) {
		return nil
	}
	op, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w：命令行环境正在使用，请稍后重试", ErrConflict)
	}
	defer op.Close()
	var latest string
	if err := s.store.SQL.QueryRowContext(ctx, "SELECT credentials_encrypted FROM accounts WHERE id=? AND cli_profile_dir=? AND "+ManagedCLIAccountSQL+" AND "+publicAccountBindingSQL, id, profile).Scan(&latest); err != nil {
		return err
	}
	if enc != latest {
		return fmt.Errorf("%w：授权已更新，请重新读取", ErrConflict)
	}
	current := s.resolveOAuthConfig(ctx)
	if current.ClientID != cfg.ClientID || current.ClientSecret != cfg.ClientSecret {
		return fmt.Errorf("%w：站点授权配置已变更，请重新读取", ErrConflict)
	}
	stage, err := os.MkdirTemp(dir, ".adc-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := colab.WriteCLIWebADC(stage, cfg.ClientID, cfg.ClientSecret, creds.RefreshToken); err != nil {
		return err
	}
	return os.Rename(filepath.Join(stage, "web-adc.json"), filepath.Join(dir, "web-adc.json"))
}
