package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// proxyTokenProactiveRefreshMargin 在运行时代理令牌剩余不足 6 分钟时提前主动刷新，
// 严格高于官方 CLI 5 分钟续期线与默认 20~30 秒握手超时，消除 20 秒真空窗。
const proxyTokenProactiveRefreshMargin = 6 * time.Minute

// invalidateNodeTunnelAndRoute 按「先清路由缓存、后关持久隧道」顺序失效节点，杜绝并发请求用旧缓存参数复活隧道。
func (b *colabRuntimeBridge) invalidateNodeTunnelAndRoute(nodeID string) {
	if b == nil || strings.TrimSpace(nodeID) == "" {
		return
	}
	b.routeCache.dropNode(nodeID)
	if b.tunnels != nil {
		b.tunnels.InvalidateNode(nodeID)
	}
}

func (b *colabRuntimeBridge) isSSHNode(ctx context.Context, nodeID string) bool {
	if b.store == nil || b.store.SQL == nil || nodeID == "" {
		return false
	}
	var src sql.NullString
	if err := b.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(source_type, 'colab') FROM pool_nodes WHERE id = ?`, nodeID).Scan(&src); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(src.String), "ssh")
}

func (b *colabRuntimeBridge) loadSSHDirectOpts(ctx context.Context, nodeID string) (colab.SSHDirectOptions, error) {
	var host, user, authType, credEnc sql.NullString
	var port int
	err := b.store.Reader().QueryRowContext(
		ctx,
		`SELECT ssh_host, COALESCE(ssh_port, 22), ssh_user, COALESCE(ssh_auth_type, 'password'), COALESCE(ssh_credential_encrypted, '')
		 FROM pool_nodes WHERE id = ?`,
		nodeID,
	).Scan(&host, &port, &user, &authType, &credEnc)
	if err != nil {
		return colab.SSHDirectOptions{}, fmt.Errorf("未找到自有 SSH 节点 %s 连接配置: %w", nodeID, err)
	}
	credPlain := ""
	if strings.TrimSpace(credEnc.String) != "" {
		if b.vault == nil {
			return colab.SSHDirectOptions{}, errors.New("未初始化加密保险箱，无法解密自有 SSH 节点凭据")
		}
		dec, decErr := b.vault.Decrypt(credEnc.String)
		if decErr != nil {
			return colab.SSHDirectOptions{}, fmt.Errorf("解密自有 SSH 节点凭据失败: %w", decErr)
		}
		credPlain = dec
	}
	return colab.SSHDirectOptions{
		NodeID: nodeID, Host: strings.TrimSpace(host.String), Port: port,
		User: strings.TrimSpace(user.String), AuthType: strings.TrimSpace(authType.String), Credential: credPlain,
	}, nil
}

func (b *colabRuntimeBridge) loadTunnelOpts(ctx context.Context, nodeID string, forceRefresh bool) (colab.TunnelConnectOptions, string, error) {
	var sourceType, proxyURL, tokenEnc, tokenExp, accountID, colabEndpoint, cliName sql.NullString
	var publicV1Beta bool
	err := b.store.Reader().QueryRowContext(
		ctx,
		`SELECT COALESCE(source_type, 'colab'), proxy_url, proxy_token_encrypted, proxy_token_expires_at, account_id, colab_endpoint, cli_session_name,
		EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=pool_nodes.account_id AND gb.mode='live')
		 FROM pool_nodes WHERE id = ?`,
		nodeID,
	).Scan(&sourceType, &proxyURL, &tokenEnc, &tokenExp, &accountID, &colabEndpoint, &cliName, &publicV1Beta)
	if err != nil {
		return colab.TunnelConnectOptions{}, "", fmt.Errorf("未找到算力节点 %s 隧道参数: %w", nodeID, err)
	}
	src := strings.ToLower(strings.TrimSpace(sourceType.String))
	if src == "ssh" {
		return colab.TunnelConnectOptions{NodeID: nodeID}, src, nil
	}
	// 已有存活复用隧道且非强制刷新时，免拉起外部 colab whoami 核验直接复构 CLIProfile 命中复用隧道。
	var profile *colab.CLIProfile
	if !forceRefresh && b.tunnels != nil && b.tunnels.HasAliveTunnel(nodeID) && strings.TrimSpace(cliName.String) != "" {
		profile, err = b.accountCLIUnverifiedFast(ctx, accountID.String)
		if err != nil {
			profile, err = b.accountCLI(ctx, accountID.String)
		}
	} else {
		profile, err = b.accountCLI(ctx, accountID.String)
	}
	if err != nil {
		return colab.TunnelConnectOptions{}, src, err
	} else if profile != nil {
		name := strings.TrimSpace(cliName.String)
		if name != "" {
			// 库中已保存有效会话名且仅因 forceRefresh=true 重建隧道时，先保留已知会话名：
			// 若存在公开异步运行时旁路映射且配额项目有效，经公开接口核验在线态，避免旧清单滞后误报无会话。
			if forceRefresh {
				if pubID := b.lookupPublicRuntimeID(ctx, accountID.String, colabEndpoint.String); pubID != "" && profile.QuotaProject() != "" {
					absent, checkErr := profile.ConfirmPublicRuntimeAbsent(ctx, pubID)
					if checkErr != nil {
						return colab.TunnelConnectOptions{}, src, checkErr
					}
					if absent {
						return colab.TunnelConnectOptions{}, src, errors.New("此实例没有可连接的官方 CLI 会话")
					}
				}
			}
			return colab.TunnelConnectOptions{NodeID: nodeID, CLIProfile: profile, CLISessionName: name, RuntimeID: colabEndpoint.String}, src, nil
		}
		email, mailErr := b.registeredCLIEmail(ctx, accountID.String)
		if mailErr != nil {
			return colab.TunnelConnectOptions{}, src, mailErr
		}
		session, err := profile.FindSessionVerified(ctx, colabEndpoint.String, email)
		if err != nil {
			if errors.Is(err, colab.ErrCLIIdentityMismatch) {
				b.EvictAccountCLICache(accountID.String)
			}
			return colab.TunnelConnectOptions{}, src, err
		}
		if session == nil || strings.TrimSpace(session.Name) == "" {
			return colab.TunnelConnectOptions{}, src, errors.New("此实例没有可连接的官方 CLI 会话")
		}
		name = strings.TrimSpace(session.Name)
		return colab.TunnelConnectOptions{NodeID: nodeID, CLIProfile: profile, CLISessionName: name, RuntimeID: colabEndpoint.String}, src, nil
	}
	pURL, tokenPlain := strings.TrimSpace(proxyURL.String), ""
	if tokenEnc.Valid && strings.TrimSpace(tokenEnc.String) != "" && b.vault != nil {
		if dec, decErr := b.vault.Decrypt(tokenEnc.String); decErr == nil {
			tokenPlain = strings.TrimSpace(dec)
		}
	}
	needRefresh := forceRefresh || tokenPlain == "" || pURL == ""
	if !needRefresh {
		if tokenExp.Valid && strings.TrimSpace(tokenExp.String) != "" {
			if expTime, ok := parseRFC3339Flexible(tokenExp.String); ok {
				if !expTime.After(time.Now().UTC().Add(proxyTokenProactiveRefreshMargin)) {
					needRefresh = true
				}
			} else if publicV1Beta {
				needRefresh = true
			}
		} else if publicV1Beta {
			needRefresh = true
		}
	}
	if needRefresh && src == "colab" && strings.TrimSpace(accountID.String) != "" && strings.TrimSpace(colabEndpoint.String) != "" {
		rURL, rTok, expiry, refErr := b.refreshNodeProxyToken(ctx, nodeID, accountID.String, colabEndpoint.String)
		if refErr != nil {
			// 无论公开接口还是传统隧道模式，令牌刷新失败均直接透出真实故障，严禁静默吞错导致网关回退直连或隐藏根因。
			return colab.TunnelConnectOptions{}, src, refErr
		}
		pURL, tokenPlain = rURL, rTok
		tokenExp = sql.NullString{String: expiry, Valid: true}
	}
	outboundProxy, pErr := b.resolveDefaultProxyForAccount(ctx, accountID.String)
	if pErr != nil {
		return colab.TunnelConnectOptions{}, src, pErr
	}
	expires, _ := parseRFC3339Flexible(tokenExp.String)
	return colab.TunnelConnectOptions{
		NodeID:              nodeID,
		ProxyURL:            pURL,
		ProxyToken:          tokenPlain,
		SSHUser:             "root",
		OutboundProxyURL:    outboundProxy,
		PublicV1Beta:        publicV1Beta,
		RuntimeID:           colabEndpoint.String,
		ProxyTokenExpiresAt: expires,
	}, src, nil
}

func (b *colabRuntimeBridge) refreshNodeProxyToken(ctx context.Context, nodeID, accountID, colabEndpoint string) (string, string, string, error) {
	if b.accounts == nil {
		return "", "", "", errors.New("未初始化账号服务，无法刷新运行时代理令牌")
	}
	cli, tok, err := b.newColabClientForAccount(ctx, accountID, nil)
	if err != nil {
		return "", "", "", err
	}
	item, err := cli.GetAssignment(ctx, tok, colabEndpoint)
	if err != nil {
		return "", "", "", err
	}
	if item != nil {
		pURL, pTok := strings.TrimSpace(item.RuntimeProxyInfo.URL), strings.TrimSpace(item.RuntimeProxyInfo.Token)
		if pURL == "" || pTok == "" {
			return "", "", "", errors.New("谷歌返回的运行时代理令牌为空")
		}
		expAt := item.RuntimeProxyInfo.ExpiresAt(time.Now().UTC()).Format("2006-01-02T15:04:05Z")
		if b.vault == nil {
			log.Printf("[星穹二代] 刷新节点 %s 运行时代理令牌后因未初始化加密保险箱跳过落盘", nodeID)
		} else if encTok, encErr := b.vault.Encrypt(pTok); encErr != nil {
			log.Printf("[星穹二代] 加密节点 %s 刷新后的运行时代理令牌失败：%v", nodeID, encErr)
		} else if saveErr := db.RunWithRetry(ctx, 3, func() error {
			// 仅允许更新未停机节点，严禁在途令牌刷新覆写已停机留痕卡或推进其 updated_at 击穿 72 小时护账窗。
			_, uErr := b.store.SQL.ExecContext(ctx,
				`UPDATE pool_nodes SET proxy_url = ?, proxy_token_encrypted = ?, proxy_token_expires_at = ?, updated_at = ? WHERE id = ? AND status != 'stopped'`,
				pURL, encTok, expAt, core.UTCNowISO(), nodeID)
			return uErr
		}); saveErr != nil {
			log.Printf("[星穹二代] 回写节点 %s 刷新后的运行时代理令牌失败：%v", nodeID, saveErr)
		}
		return pURL, pTok, expAt, nil
	}
	return "", "", "", fmt.Errorf("谷歌云端未找到活跃运行时 %s", colabEndpoint)
}

func parseRFC3339Flexible(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ExecNodeCommand 满足 recipes.RemoteExecutor：支持 Colab 持久隧道与自有 SSH 显卡服务器双通道命令执行。
func (b *colabRuntimeBridge) ExecNodeCommand(ctx context.Context, nodeID, command string, timeout time.Duration) (string, string, int, error) {
	return b.execNodeIO(ctx, nodeID, command, timeout, nil, nil)
}

// UploadToNode 把本地数据流式写到节点上的受控目录文件（umask 077、逐级拒绝符号链接与属主校验、独占临时文件原子改名）。
func (b *colabRuntimeBridge) UploadToNode(ctx context.Context, nodeID, remotePath string, r io.Reader) error {
	cmd, err := buildSafeRemoteUploadCommand(remotePath)
	if err != nil {
		return err
	}
	_, stderr, code, err := b.execNodeIO(ctx, nodeID, cmd, 0, r, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("写入远端文件失败（%d）：%s", code, strings.TrimSpace(stderr))
	}
	return nil
}

// DownloadFromNode 把节点上的受控目录文件流式读到 w（逐级拒绝符号链接并核验普通文件）。
func (b *colabRuntimeBridge) DownloadFromNode(ctx context.Context, nodeID, remotePath string, w io.Writer) error {
	cmd, err := buildSafeRemoteDownloadCommand(remotePath)
	if err != nil {
		return err
	}
	_, stderr, code, err := b.execNodeIO(ctx, nodeID, cmd, 0, nil, w)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("读取远端文件失败（%d）：%s", code, strings.TrimSpace(stderr))
	}
	return nil
}

func (b *colabRuntimeBridge) execNodeIO(ctx context.Context, nodeID, command string, timeout time.Duration, stdin io.Reader, stdout io.Writer) (string, string, int, error) {
	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	opts, src, err := b.loadTunnelOpts(execCtx, nodeID, false)
	if err != nil {
		return "", err.Error(), 1, err
	}

	var res *colab.ExecResult
	if src == "ssh" {
		sshOpts, sshErr := b.loadSSHDirectOpts(execCtx, nodeID)
		if sshErr != nil {
			return "", sshErr.Error(), 1, sshErr
		}
		res, err = b.tunnels.ExecCommandSSHIO(execCtx, sshOpts, command, stdin, stdout)
	} else {
		if !canOpenColabTunnel(opts) {
			return "", "节点缺少实时隧道连接令牌", 1, errors.New("节点缺少实时隧道连接令牌")
		}
		var outCounter *countingWriter
		execStdout := stdout
		if stdout != nil {
			outCounter = &countingWriter{dst: stdout}
			execStdout = outCounter
		}
		res, err = b.tunnels.ExecCommandIO(execCtx, opts, command, stdin, execStdout)
		canRetryStdout := stdout == nil || (outCounter != nil && outCounter.written == 0)
		if err != nil && errors.Is(err, colab.ErrTunnelAuth) && stdin == nil && canRetryStdout {
			b.invalidateNodeTunnelAndRoute(nodeID)
			freshOpts, _, rErr := b.loadTunnelOpts(execCtx, nodeID, true)
			if rErr != nil {
				err = fmt.Errorf("%w（刷新运行时代理令牌失败: %w）", err, rErr)
			} else if canOpenColabTunnel(freshOpts) {
				res, err = b.tunnels.ExecCommandIO(execCtx, freshOpts, command, nil, stdout)
			}
		}
	}
	if err != nil {
		return "", err.Error(), 1, err
	}
	return res.Stdout, res.Stderr, res.ExitCode, nil
}

// countingWriter 记录流式下载已写入下游的字节数，仅在尚未吐出任何数据时允许鉴权刷新重试，避免输出重复错乱。
type countingWriter struct {
	dst     io.Writer
	written int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	w.written += int64(n)
	return n, err
}

const (
	remoteTrainDirPrefix     = "/content/nexus_train"
	remoteVoiceLoraDirPrefix = "$HOME/.cache/colab-nexus/voice_loras"
)

// safeRemoteFileRe 限定可传输的远端文件路径：仅允许训练工作目录与当前用户私有 0700 音色目录，严禁公用 /tmp/nexus_voice_loras。
var safeRemoteFileRe = regexp.MustCompile(`^(/content/nexus_train|\$HOME/\.cache/colab-nexus/voice_loras)/[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*){0,5}$`)

func parseSafeRemoteFilePath(remotePath string) (isPrivateVoiceDir bool, relParts []string, err error) {
	if strings.Contains(remotePath, "..") || !safeRemoteFileRe.MatchString(remotePath) {
		return false, nil, fmt.Errorf("远端路径不合法: %s", remotePath)
	}
	var rel string
	switch {
	case strings.HasPrefix(remotePath, remoteVoiceLoraDirPrefix+"/"):
		isPrivateVoiceDir = true
		rel = strings.TrimPrefix(remotePath, remoteVoiceLoraDirPrefix+"/")
	case strings.HasPrefix(remotePath, remoteTrainDirPrefix+"/"):
		rel = strings.TrimPrefix(remotePath, remoteTrainDirPrefix+"/")
	default:
		return false, nil, fmt.Errorf("远端路径不合法: %s", remotePath)
	}
	parts := strings.Split(rel, "/")
	if len(parts) == 0 {
		return false, nil, fmt.Errorf("远端路径不合法: %s", remotePath)
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return false, nil, fmt.Errorf("远端路径不合法: %s", remotePath)
		}
	}
	return isPrivateVoiceDir, parts, nil
}

func buildSafeRemoteDirPrelude(isPrivateVoiceDir bool, dirParts []string, createMissing bool) string {
	var b strings.Builder
	b.WriteString("set -e; umask 077; ")
	if isPrivateVoiceDir {
		b.WriteString(`H="${HOME:-}"; `)
		b.WriteString(`if [ -n "$H" ] && [ "$H" != "/" ] && [ "$H" != "/tmp" ] && [ ! -L "$H" ] && [ -d "$H" ]; then `)
		b.WriteString(`BASE="$H/.cache/colab-nexus/voice_loras"; `)
		b.WriteString(`for d in "$H/.cache" "$H/.cache/colab-nexus" "$BASE"; do `)
		b.WriteString(`if [ -L "$d" ]; then echo "refuse symlink dir" >&2; exit 1; fi; `)
		if createMissing {
			b.WriteString(`if [ ! -e "$d" ]; then mkdir -m 0700 "$d" 2>/dev/null || { [ -d "$d" ] || mkdir -m 0700 "$d"; }; fi; `)
			b.WriteString(`if [ -L "$d" ]; then echo "refuse symlink dir" >&2; exit 1; fi; `)
		}
		b.WriteString(`if [ ! -d "$d" ] || [ ! -O "$d" ]; then echo "unsafe dir owner" >&2; exit 1; fi; `)
		b.WriteString(`done; `)
		b.WriteString(`else `)
		b.WriteString(`BASE="/tmp/colab-nexus-voice-loras-$(id -u)"; `)
		b.WriteString(`if [ -L "$BASE" ]; then echo "refuse symlink dir" >&2; exit 1; fi; `)
		if createMissing {
			b.WriteString(`if [ ! -e "$BASE" ]; then mkdir -m 0700 "$BASE" 2>/dev/null || { [ -d "$BASE" ] || mkdir -m 0700 "$BASE"; }; fi; `)
			b.WriteString(`if [ -L "$BASE" ]; then echo "refuse symlink dir" >&2; exit 1; fi; `)
		}
		b.WriteString(`if [ ! -d "$BASE" ] || [ ! -O "$BASE" ]; then echo "unsafe dir owner" >&2; exit 1; fi; `)
		b.WriteString(`fi; `)
		if createMissing {
			b.WriteString(`chmod 0700 "$BASE"; `)
		}
	} else {
		b.WriteString(`BASE='/content/nexus_train'; `)
		b.WriteString(`if [ -L "$BASE" ]; then echo "refuse symlink dir" >&2; exit 1; fi; `)
		if createMissing {
			b.WriteString(`if [ ! -e "$BASE" ]; then mkdir -p -m 0700 "$BASE" 2>/dev/null || { [ -d "$BASE" ] || mkdir -p -m 0700 "$BASE"; }; fi; `)
			b.WriteString(`if [ -L "$BASE" ]; then echo "refuse symlink dir" >&2; exit 1; fi; `)
		}
		b.WriteString(`if [ ! -d "$BASE" ] || [ ! -O "$BASE" ]; then echo "unsafe train dir" >&2; exit 1; fi; `)
	}
	b.WriteString(`CUR="$BASE"; `)
	for _, seg := range dirParts {
		b.WriteString(`CUR="$CUR/`)
		b.WriteString(seg)
		b.WriteString(`"; if [ -L "$CUR" ]; then echo "refuse symlink subdir" >&2; exit 1; fi; `)
		if createMissing {
			b.WriteString(`if [ ! -e "$CUR" ]; then mkdir -m 0700 "$CUR" 2>/dev/null || { [ -d "$CUR" ] || mkdir -m 0700 "$CUR"; }; fi; `)
			b.WriteString(`if [ -L "$CUR" ]; then echo "refuse symlink subdir" >&2; exit 1; fi; `)
		}
		b.WriteString(`if [ ! -d "$CUR" ] || [ ! -O "$CUR" ]; then echo "unsafe subdir owner" >&2; exit 1; fi; `)
	}
	return b.String()
}

func buildSafeRemoteUploadCommand(remotePath string) (string, error) {
	isPrivateVoiceDir, parts, err := parseSafeRemoteFilePath(remotePath)
	if err != nil {
		return "", err
	}
	dirParts := parts[:len(parts)-1]
	fileName := parts[len(parts)-1]
	var b strings.Builder
	b.WriteString(buildSafeRemoteDirPrelude(isPrivateVoiceDir, dirParts, true))
	b.WriteString(`TARGET="$CUR/`)
	b.WriteString(fileName)
	b.WriteString(`"; if [ -L "$TARGET" ]; then echo "refuse symlink target" >&2; exit 1; fi; `)
	b.WriteString(`TMP=$(mktemp "$CUR/.nexus_part.XXXXXX"); trap 'rm -f "$TMP"' EXIT; `)
	b.WriteString(`chmod 0600 "$TMP"; cat > "$TMP"; `)
	b.WriteString(`if [ -L "$TARGET" ]; then echo "refuse symlink target" >&2; exit 1; fi; `)
	b.WriteString(`mv -f "$TMP" "$TARGET"; trap - EXIT`)
	return b.String(), nil
}

func buildSafeRemoteDownloadCommand(remotePath string) (string, error) {
	isPrivateVoiceDir, parts, err := parseSafeRemoteFilePath(remotePath)
	if err != nil {
		return "", err
	}
	dirParts := parts[:len(parts)-1]
	fileName := parts[len(parts)-1]
	var b strings.Builder
	b.WriteString(buildSafeRemoteDirPrelude(isPrivateVoiceDir, dirParts, false))
	b.WriteString(`TARGET="$CUR/`)
	b.WriteString(fileName)
	b.WriteString(`"; if [ -L "$TARGET" ] || [ ! -f "$TARGET" ]; then echo "refuse symlink or non-regular file" >&2; exit 1; fi; `)
	b.WriteString(`cat -- "$TARGET"`)
	return b.String(), nil
}

func buildPythonHeredocCommand(code string) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		marker := "__NEXUS_PY_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
		return "python3 - <<'" + marker + "'\n" + code + "\n" + marker
	}
	marker := "__NEXUS_PY_" + hex.EncodeToString(raw[:]) + "__"
	return "python3 - <<'" + marker + "'\n" + code + "\n" + marker
}

// ExecPythonInput 将固定长度脚本与文件内容分开，保留 SSH 的标准输入供分块写入。
func (b *colabRuntimeBridge) ExecPythonInput(ctx context.Context, node workbench.NodeTarget, script string, in io.Reader, timeout time.Duration) (workbench.ExecOutput, error) {
	cmd := "python3 -c '" + strings.ReplaceAll(script, "'", `'\''`) + "'"
	stdout, stderr, exitCode, err := b.execNodeIO(ctx, node.ID, cmd, timeout, in, nil)
	return workbench.ExecOutput{ExitCode: exitCode, Stdout: stdout, Stderr: stderr}, err
}

// Exec 满足 workbench.NodeExecutor：复用 Colab 隧道或自有 SSH 通道在远端节点执行 bash/python 脚本。
func (b *colabRuntimeBridge) Exec(ctx context.Context, node workbench.NodeTarget, language, code string, timeout time.Duration) (workbench.ExecOutput, error) {
	cmd := code
	if strings.EqualFold(strings.TrimSpace(language), "python") {
		cmd = buildPythonHeredocCommand(code)
	}
	stdout, stderr, exitCode, err := b.ExecNodeCommand(ctx, node.ID, cmd, timeout)
	return workbench.ExecOutput{ExitCode: exitCode, Stdout: stdout, Stderr: stderr}, err
}
