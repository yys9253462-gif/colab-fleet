package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

var cliEnvironmentID = regexp.MustCompile(`^cli-[a-f0-9]{32}$`)

const ManagedCLIAccountSQL = `EXISTS (SELECT 1 FROM cli_account_environments e WHERE e.result_status='registered' AND e.id=accounts.cli_profile_dir AND e.account_id=accounts.id)`
const publicAccountBindingSQL = `EXISTS (SELECT 1 FROM google_account_bindings b WHERE b.account_id=accounts.id AND b.mode='live')`
const BalanceReportedSQL = core.AccountBalanceReportedSQL

type CLIEnvironmentStart struct {
	EnvironmentID   string `json:"environment_id"`
	TerminalCommand string `json:"terminal_command"`
	ExpiresAt       string `json:"expires_at"`
}

type CLIEnvironmentCompletion struct {
	Status    string `json:"status" enum:"login_required,registered,already_registered"`
	Message   string `json:"message"`
	AccountID string `json:"account_id,omitempty"`
}

type CLIEnvironmentStatus struct {
	Status        string `json:"status" enum:"pending,authenticating,registered,already_registered,expired"`
	LoginRevision int    `json:"login_revision"`
	ExpiresAt     string `json:"expires_at"`
}

func cliProfilesRoot(dataDir string, create bool) (string, error) {
	root, err := filepath.Abs(filepath.Join(dataDir, "cli_profiles"))
	if err != nil {
		return "", err
	}
	if create {
		if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0022 != 0 {
		return "", errors.New("CLI 环境根目录权限不正确")
	}
	return root, nil
}

func checkedCLIProfile(dataDir, id string) (string, error) {
	if !cliEnvironmentID.MatchString(id) {
		return "", ErrNotFound
	}
	root, err := cliProfilesRoot(dataDir, false)
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, id)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", errors.New("CLI 环境目录或权限不正确")
	}
	return path, nil
}

func cliExecutable() (string, error) {
	bin := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_BIN"))
	if bin == "" {
		bin = "colab"
	}
	path, err := exec.LookPath(bin)
	if err != nil || !filepath.IsAbs(path) {
		hint := "请安装官方 Colab CLI，并将 COLAB_NEXUS_CLI_BIN 指向服务用户可执行的绝对路径。"
		switch runtime.GOOS {
		case "windows":
			hint = "请双击 Windows 统一启动器，它会自动打开 WSL2 云卡面板并补齐官方 Colab CLI。窗口显示就绪后，在云卡面板的「账号」页面完成 Google 授权。"
		case "linux":
			hint = "使用 VPS 安装菜单的用户可运行 sudo colab-fleet --install-cli 后重试。手工部署请安装官方 CLI，并核对 COLAB_NEXUS_CLI_BIN 指向的可执行文件。"
		}
		return "", fmt.Errorf("%w：找不到可执行的官方 Colab CLI。%s", ErrInvalidInput, hint)
	}
	return path, nil
}

// testBeforeCompleteCLILease 仅在单测中注入，用于在 completeCLIEnvironment 校验目录后、获取租约锁前确定性复现并发状态变化。
var testBeforeCompleteCLILease func(id string)

// 同名重建时回收已无登录进程的临期环境，外部终端仍持租约时不得删除目录。
func (s *Service) expireShortCLIEnvironment(ctx context.Context, alias string) error {
	var id, expires string
	var revision int64
	err := s.store.SQL.QueryRowContext(ctx, `SELECT id,expires_at,login_revision FROM cli_account_environments WHERE alias=? AND result_status IN ('pending','authenticating')`, alias).Scan(&id, &expires, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	expiry, ok := parseISOUTC(expires)
	rem := expiry.Sub(s.now())
	// 仅处理 0 < 剩余时长 < 1 分钟的真正临期行；已过期行交由 cleanupCLIEnvironments 释放别名，避免残留锁阻断重建。
	if !ok || rem <= 0 || rem >= time.Minute {
		return nil
	}
	if !cliEnvironmentID.MatchString(id) {
		return ErrInvalidInput
	}
	root, err := cliProfilesRoot(s.settings.DataDir, false)
	if err != nil {
		return err
	}
	lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(root, id+".login.lock"))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w：临期登录环境仍在使用，请先完成或取消原登录", ErrConflict)
	}
	res, err := s.store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status IN ('pending','authenticating') AND login_revision=? AND expires_at=?`, id, revision, expires)
	_ = lease.Close()
	if err != nil {
		return err
	}
	if affected, aErr := res.RowsAffected(); aErr == nil && affected > 0 {
		// 临期环境标记过期并释放租约后，顺手回收其空置目录与记录。
		if cleanErr := s.cleanupExpiredCLIEnvironment(ctx, id); cleanErr != nil {
			slog.Warn("回收临期 CLI 环境目录失败，已跳过并等待后续清理", "environment_id", id, "error", colab.RedactSecrets(cleanErr.Error()))
		}
	}
	return nil
}

func (s *Service) startCLIEnvironment(ctx context.Context, alias string) (CLIEnvironmentStart, error) {
	return s.startCLIEnvironmentForAccount(ctx, alias, "")
}

func (s *Service) startCLIEnvironmentForAccount(ctx context.Context, alias, reauthorizeAccountID string) (CLIEnvironmentStart, error) {
	var out CLIEnvironmentStart
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return out, fmt.Errorf("%w：请切换到真实云端模式", ErrConflict)
	}
	targetID := strings.TrimSpace(reauthorizeAccountID)
	if targetID != "" {
		var targetAlias string
		var cliManaged, publicBinding bool
		err := s.store.Reader().QueryRowContext(
			ctx,
			`SELECT alias, `+ManagedCLIAccountSQL+`, `+publicAccountBindingSQL+` FROM accounts WHERE id=?`,
			targetID,
		).Scan(&targetAlias, &cliManaged, &publicBinding)
		if errors.Is(err, sql.ErrNoRows) {
			return out, ErrNotFound
		}
		if err != nil {
			return out, err
		}
		if !cliManaged || publicBinding {
			return out, fmt.Errorf("%w：目标账号不是原生命令行授权账号，请使用对应的授权方式重新授权", ErrConflict)
		}
		if strings.TrimSpace(alias) == "" {
			alias = targetAlias
		}
	}
	alias, err := sanitizeAlias(alias)
	if err != nil {
		return out, err
	}
	cliBin, err := cliExecutable()
	if err != nil {
		return out, err
	}
	root, err := cliProfilesRoot(s.settings.DataDir, true)
	if err != nil {
		return out, err
	}
	// 先回收失效或已过期的内存网页托管登录会话并清理已过期环境以释放同名别名，
	// 再处理真正临期（0 < 剩余 < 1 分钟）环境，避免已过期环境的残留租约锁阻断重建。
	s.pruneDeadCLIWebLogins()
	if err := s.cleanupCLIEnvironments(ctx); err != nil {
		slog.Warn("创建新 CLI 环境前清理过期目录部分失败，已跳过故障项并继续创建新环境", "error", colab.RedactSecrets(err.Error()))
	}
	if err := s.expireShortCLIEnvironment(ctx, alias); err != nil {
		return out, err
	}
	id := "cli-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	path := filepath.Join(root, id)
	if err := os.Mkdir(path, 0700); err != nil {
		return out, err
	}
	expires := formatISOUTC(s.now().Add(30 * time.Minute))
	var saved, savedAccountID string
	err = s.store.SQL.QueryRowContext(ctx, `INSERT INTO cli_account_environments(id,alias,expires_at,account_id) VALUES(?,?,?,NULLIF(?,''))
		ON CONFLICT (alias) WHERE result_status IN ('pending','authenticating') DO UPDATE SET alias=excluded.alias
		RETURNING id,expires_at,COALESCE(account_id,'')`, id, alias, expires, targetID).Scan(&saved, &expires, &savedAccountID)
	if err != nil || saved != id {
		_ = os.Remove(path)
	}
	if err != nil {
		return out, err
	}
	if savedAccountID != targetID {
		// 若冲突的同名待完成环境当前处于闲置（pending、无活跃网页托管会话且未持有终端登录租约锁），
		// 自动废除并回收该闲置旧环境以放行「新建 ↔ 定向重授权」同别名切换，避免 30 分钟 409 阻塞。
		replaced := false
		if s.tryExpireIdleCLIEnvironment(ctx, saved) {
			id2 := "cli-" + strings.ReplaceAll(uuid.NewString(), "-", "")
			path2 := filepath.Join(root, id2)
			if mkErr := os.Mkdir(path2, 0700); mkErr != nil {
				return out, mkErr
			}
			expires2 := formatISOUTC(s.now().Add(30 * time.Minute))
			var saved2, savedAcc2 string
			insErr := s.store.SQL.QueryRowContext(ctx, `INSERT INTO cli_account_environments(id,alias,expires_at,account_id) VALUES(?,?,?,NULLIF(?,''))
				ON CONFLICT (alias) WHERE result_status IN ('pending','authenticating') DO UPDATE SET alias=excluded.alias
				RETURNING id,expires_at,COALESCE(account_id,'')`, id2, alias, expires2, targetID).Scan(&saved2, &expires2, &savedAcc2)
			if insErr != nil || saved2 != id2 {
				_ = os.Remove(path2)
			}
			if insErr != nil {
				return out, insErr
			}
			if savedAcc2 == targetID {
				id, path, saved, expires, savedAccountID = id2, path2, saved2, expires2, savedAcc2
				replaced = true
			}
		}
		if !replaced {
			return out, fmt.Errorf("%w：已有同名待完成登录环境，请先取消原环境或更换别名后再重试", ErrConflict)
		}
	}
	if saved == id {
		// 新建官方 CLI 环境时预置禁用同步更新/公告联网检查，防止首次与后续命令行调用阻塞或撞代理桥白名单。
		_ = colab.EnsureCLIUpdateCheckDisabled(path)
	}
	host := cliCommandHost{GOOS: runtime.GOOS, CLIBin: cliBin, Home: os.Getenv("HOME")}
	host.WorkDir, _ = os.Getwd()
	host.DataDir, _ = filepath.Abs(s.settings.DataDir)
	if current, err := user.Current(); err == nil {
		host.User = current.Username
	}
	return CLIEnvironmentStart{saved, cliTerminalCommand(saved, host), expires}, nil
}

// cliCommandHost 是生成终端备用登录命令所需的服务进程信息。
type cliCommandHost struct {
	GOOS, WorkDir, User, DataDir, CLIBin, Home string
}

// 托管安装（install.sh）布局下，服务以专用系统用户运行，数据目录与官方 CLI 路径只由 systemd 单元注入。
// 管理员从 root 终端执行时要切到同一用户并显式带上这些变量，否则 cli-login 会回退到相对 ./data、
// 找不到 CLI，或被跨用户写盘护栏拦下。值不满足安全字符集时不拼接，退回通用命令。
var (
	cliCommandUser = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	cliCommandPath = regexp.MustCompile(`^/[A-Za-z0-9._/+-]{1,255}$`)
)

func cliTerminalCommand(id string, host cliCommandHost) string {
	command := "colab-nexus cli-login --environment " + id
	if host.GOOS != "linux" || host.WorkDir != "/opt/colab-nexus-v2" {
		return command
	}
	home := host.Home
	if home == "" {
		home = host.DataDir
	}
	if !cliCommandUser.MatchString(host.User) {
		return command
	}
	for _, p := range []string{host.DataDir, host.CLIBin, home} {
		if !cliCommandPath.MatchString(p) || strings.Contains(p, "..") {
			return command
		}
	}
	return "cd /opt/colab-nexus-v2 && sudo -u " + host.User +
		" env COLAB_NEXUS_DATA_DIR=" + host.DataDir + " COLAB_NEXUS_CLI_BIN=" + host.CLIBin + " HOME=" + home +
		" ./colab-nexus cli-login --environment " + id
}

// BeginCLIProfileLogin leases a pending environment exclusively to the interactive terminal.
func BeginCLIProfileLogin(ctx context.Context, store *db.Store, dataDir, id string) (string, func() error, error) {
	return beginCLIProfileLoginAt(ctx, store, dataDir, id, time.Now().UTC())
}

func beginCLIProfileLoginAt(ctx context.Context, store *db.Store, dataDir, id string, now time.Time) (string, func() error, error) {
	dir, err := checkedCLIProfile(dataDir, id)
	if err != nil {
		return "", nil, err
	}
	lease, ok, err := colab.TryCLIEnvironmentLease(dir + ".login.lock")
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return "", nil, fmt.Errorf("%w：登录环境正在使用", ErrConflict)
	}
	res, err := store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='authenticating',login_revision=login_revision+1
		WHERE id=? AND result_status IN ('pending','authenticating') AND expires_at>?`, id, formatISOUTC(now))
	if err != nil {
		lease.Close()
		return "", nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		lease.Close()
		return "", nil, err
	}
	if n == 1 {
		finish := func() error {
			defer lease.Close()
			finishCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return db.RunWithRetry(finishCtx, 5, func() error {
				_, execErr := store.SQL.ExecContext(finishCtx, "UPDATE cli_account_environments SET result_status='pending' WHERE id=? AND result_status='authenticating'", id)
				return execErr
			})
		}
		return dir, finish, nil
	}

	// 已注册的原生 CLI 环境允许通过终端原地刷新登录态：保持 result_status='registered' 不中断持卡与纳管，
	// 通过 .login.lock 阻止并发终端登录，具体 CLI 命令执行仍由 InteractiveWhoAmI 持 .nexus-operation.lock 串行化。
	res, err = store.SQL.ExecContext(ctx, `UPDATE cli_account_environments
		SET login_revision = login_revision + 1
		WHERE id = ? AND result_status = 'registered'
		  AND EXISTS (
		      SELECT 1 FROM accounts
		      WHERE accounts.id = cli_account_environments.account_id
		        AND accounts.cli_profile_dir = cli_account_environments.id
		        AND NOT `+publicAccountBindingSQL+`
		  )`, id)
	if err != nil {
		lease.Close()
		return "", nil, err
	}
	n, err = res.RowsAffected()
	if err != nil {
		lease.Close()
		return "", nil, err
	}
	if n != 1 {
		lease.Close()
		return "", nil, fmt.Errorf("%w：登录环境已过期、已完成或正在登录", ErrConflict)
	}
	return dir, lease.Close, nil
}

// CLIRegisteredEnvInfo 描述终端 cli-login 目标是否为已注册的原生 CLI 环境及其归属账号信息。
type CLIRegisteredEnvInfo struct {
	Registered bool
	AccountID  string
	Alias      string
	Email      string
}

// InspectCLIProfileLoginTarget 查询指定 CLI 环境编号是否对应已注册的原生 CLI 账号，
// 供终端 cli-login 区分「新号/定向重授权临时环境」与「已注册原生环境原地刷新」。
func InspectCLIProfileLoginTarget(ctx context.Context, store *db.Store, envID string) (CLIRegisteredEnvInfo, error) {
	var out CLIRegisteredEnvInfo
	if store == nil || store.SQL == nil {
		return out, nil
	}
	cleanEnv := strings.TrimSpace(envID)
	if !cliEnvironmentID.MatchString(cleanEnv) {
		return out, fmt.Errorf("%w：CLI 登录环境编号无效", ErrInvalidInput)
	}
	var status, accID, alias, email string
	var isPublic bool
	err := store.SQL.QueryRowContext(ctx, `
		SELECT e.result_status, COALESCE(accounts.id, ''), COALESCE(accounts.alias, ''), COALESCE(accounts.email, ''),
		       (accounts.id IS NOT NULL AND `+publicAccountBindingSQL+`)
		FROM cli_account_environments e
		LEFT JOIN accounts ON accounts.id = e.account_id AND accounts.cli_profile_dir = e.id
		WHERE e.id = ?`, cleanEnv,
	).Scan(&status, &accID, &alias, &email, &isPublic)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("%w：未找到指定的 CLI 登录环境", ErrNotFound)
	}
	if err != nil {
		return out, err
	}
	if status == "registered" && strings.TrimSpace(accID) != "" && !isPublic {
		out.Registered = true
		out.AccountID = accID
		out.Alias = alias
		out.Email = email
	}
	return out, nil
}

// PrepareRegisteredCLIRefreshStaging 在与在用凭据目录同级的 cli_profiles 下创建隔离临时目录，
// 让终端交互登录先在临时目录完成并核对邮箱，避免操作员误登他号时直接覆写污染原凭据目录。
func PrepareRegisteredCLIRefreshStaging(dir string) (string, func(), error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || !filepath.IsAbs(cleanDir) {
		return "", nil, fmt.Errorf("%w：无效的 CLI 凭据目录路径", ErrInvalidInput)
	}
	parent := filepath.Dir(cleanDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", nil, err
	}
	stagingDir, err := os.MkdirTemp(parent, "."+filepath.Base(cleanDir)+".refresh-*")
	if err != nil {
		return "", nil, err
	}
	_ = os.Chmod(stagingDir, 0o700)
	cleanup := func() {
		colab.PurgeCLIProfileRuntimeState(stagingDir)
		_ = os.RemoveAll(stagingDir)
	}
	return stagingDir, cleanup, nil
}

func isCLIProfileLockFile(name string) bool {
	return name == ".nexus-operation.lock" || strings.HasSuffix(name, ".lock")
}

func isCLIRuntimeStateFile(name string) bool {
	return name == "sessions.json" || name == ".nexus-public-runtimes.json" || name == ".nexus-cli-history.json"
}

func atomicWriteCLIPrivateFile(dstPath string, data []byte) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dstPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readRegularCLIFile(path, displayName string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%w：CLI 文件不允许为符号链接 %s", ErrInvalidInput, displayName)
	}
	if !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func withCLIRuntimeFileLock(dir, name string, fn func() error) error {
	switch name {
	case ".nexus-public-runtimes.json":
		return colab.WithPublicRuntimeSidecarLock(dir, fn)
	case "sessions.json":
		return colab.WithCLISessionsLock(dir, fn)
	default:
		return fn()
	}
}

func copyCLIProfileTree(srcDir, dstDir string) error {
	return copyCLIProfileTreeRel(srcDir, dstDir, "", false)
}

func copyCLIProfileTreeSkipExistingRuntime(srcDir, dstDir string) error {
	return copyCLIProfileTreeRel(srcDir, dstDir, "", true)
}

func copyCLIProfileTreeRel(srcDir, dstDir, relPrefix string, skipExistingRuntime bool) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if isCLIProfileLockFile(name) {
			continue
		}
		if skipExistingRuntime {
			if relPrefix == "" && isCLIRuntimeStateFile(name) {
				if _, stErr := os.Lstat(filepath.Join(dstDir, name)); stErr == nil {
					continue
				}
			}
			if relPrefix == ".config/colab-cli" && name == "history" {
				if _, stErr := os.Lstat(filepath.Join(dstDir, name)); stErr == nil {
					continue
				}
			}
		}
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w：CLI 凭据目录不允许包含符号链接 %s", ErrInvalidInput, name)
		}
		if info.IsDir() {
			if err := os.MkdirAll(dstPath, 0o700); err != nil {
				return err
			}
			nextRel := name
			if relPrefix != "" {
				nextRel = relPrefix + "/" + name
			}
			if err := copyCLIProfileTreeRel(srcPath, dstPath, nextRel, skipExistingRuntime); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		var data []byte
		var exists bool
		if relPrefix == "" && (name == ".nexus-public-runtimes.json" || name == "sessions.json") {
			if lErr := withCLIRuntimeFileLock(srcDir, name, func() error {
				var rErr error
				data, exists, rErr = readRegularCLIFile(srcPath, name)
				return rErr
			}); lErr != nil {
				return lErr
			}
			if !exists {
				continue
			}
			if lErr := withCLIRuntimeFileLock(dstDir, name, func() error {
				return atomicWriteCLIPrivateFile(dstPath, data)
			}); lErr != nil {
				return lErr
			}
			continue
		}
		data, err = os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		if err := atomicWriteCLIPrivateFile(dstPath, data); err != nil {
			return err
		}
	}
	return nil
}

// copyCLIRuntimeStateFiles 将原生 CLI 凭据目录中与在线云卡强绑定的运行态文件
// （sessions.json、.nexus-public-runtimes.json、.nexus-cli-history.json 及 .config/colab-cli/history/）
// 在各自单锁保护（旁路锁与会话锁绝不嵌套）下原子迁移或恢复至目标目录，
// 杜绝原地刷新或定向重授权销毁运行态三件套导致在线显卡失联停机瘫痪。
func copyCLIRuntimeStateFiles(srcDir, dstDir string) error {
	return copyCLIRuntimeStateFilesMode(srcDir, dstDir, false)
}

func copyCLIRuntimeStateFilesIfMissing(srcDir, dstDir string) error {
	return copyCLIRuntimeStateFilesMode(srcDir, dstDir, true)
}

func copyCLIRuntimeStateFilesMode(srcDir, dstDir string, onlyIfMissing bool) error {
	for _, name := range []string{".nexus-public-runtimes.json", "sessions.json", ".nexus-cli-history.json"} {
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		var data []byte
		var exists bool
		if err := withCLIRuntimeFileLock(srcDir, name, func() error {
			var rErr error
			data, exists, rErr = readRegularCLIFile(srcPath, name)
			return rErr
		}); err != nil {
			return err
		}
		if !exists {
			continue
		}
		if err := withCLIRuntimeFileLock(dstDir, name, func() error {
			if onlyIfMissing {
				if _, stErr := os.Lstat(dstPath); stErr == nil {
					return nil
				} else if !os.IsNotExist(stErr) {
					return stErr
				}
			}
			return atomicWriteCLIPrivateFile(dstPath, data)
		}); err != nil {
			return err
		}
	}
	srcHist := filepath.Join(srcDir, ".config", "colab-cli", "history")
	info, err := os.Lstat(srcHist)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w：CLI 会话历史目录不允许为符号链接", ErrInvalidInput)
	}
	if !info.IsDir() {
		return nil
	}
	dstHist := filepath.Join(dstDir, ".config", "colab-cli", "history")
	if onlyIfMissing {
		if _, stErr := os.Lstat(dstHist); stErr == nil {
			return nil
		} else if !os.IsNotExist(stErr) {
			return stErr
		}
	}
	if err := os.MkdirAll(dstHist, 0o700); err != nil {
		return err
	}
	return copyCLIProfileTree(srcHist, dstHist)
}

func clearCLIProfileTreeExceptLocks(dir string) error {
	return clearCLIProfileTreePreservingRuntime(dir, "")
}

// clearCLIProfileTreePreservingRuntime 仅清理认证凭据文件，始终原地保留锁文件与在线运行态文件
// （sessions.json、.nexus-public-runtimes.json、.nexus-cli-history.json 及 .config/colab-cli/history/），
// 彻底消除原地刷新期间并发读盘扑空的物理文件消失空窗。
func clearCLIProfileTreePreservingRuntime(dir, relPrefix string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if isCLIProfileLockFile(name) {
			continue
		}
		if relPrefix == "" && isCLIRuntimeStateFile(name) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if relPrefix == "" && name == ".config" {
			if info, stErr := os.Lstat(fullPath); stErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				if err := clearCLIProfileTreePreservingRuntime(fullPath, ".config"); err != nil {
					return err
				}
				continue
			}
		}
		if relPrefix == ".config" && name == "colab-cli" {
			if info, stErr := os.Lstat(fullPath); stErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				if err := clearCLIProfileTreePreservingRuntime(fullPath, ".config/colab-cli"); err != nil {
					return err
				}
				continue
			}
		}
		if relPrefix == ".config/colab-cli" && name == "history" {
			continue
		}
		if err := os.RemoveAll(fullPath); err != nil {
			return err
		}
	}
	return nil
}

var cliOperationLeaseWait = 5 * time.Second

func acquireCLIOperationLease(ctx context.Context, dir string) (*os.File, error) {
	return acquireCLIOperationLeaseWithTimeout(ctx, dir, cliOperationLeaseWait)
}

func acquireCLIOperationLeaseWithTimeout(ctx context.Context, dir string, wait time.Duration) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if wait <= 0 {
		wait = 5 * time.Second
	}
	lockPath := filepath.Join(dir, ".nexus-operation.lock")
	deadline := time.Now().Add(wait)
	for {
		lease, ok, err := colab.TryCLIEnvironmentLease(lockPath)
		if err != nil {
			return nil, err
		}
		if ok {
			return lease, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w：该 CLI 凭据目录正被后台任务占用，请稍后重试", ErrConflict)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

var (
	// 包内目录替换与清理钩子，默认指向真实文件系统实现，供跨平台单元测试确定性覆写验证回滚容错。
	clearCLIProfileTreeExceptLocksFn = clearCLIProfileTreeExceptLocks
	copyCLIProfileTreeFn             = copyCLIProfileTree
)

// FinalizeRegisteredCLIRefresh 在已注册原生 CLI 环境终端登录完成后执行邮箱核验、
// 凭据目录安全替换（带操作锁与失败回滚）、账号状态与同步版本号恢复以及 account.reauthorize 审计落盘。
func FinalizeRegisteredCLIRefresh(ctx context.Context, store *db.Store, dir, stagingDir, envID, identityEmail string) (string, error) {
	return finalizeRegisteredCLIRefreshAt(ctx, store, dir, stagingDir, envID, identityEmail, time.Now().UTC())
}

func finalizeRegisteredCLIRefreshAt(ctx context.Context, store *db.Store, dir, stagingDir, envID, identityEmail string, now time.Time) (string, error) {
	cleanEnv := strings.TrimSpace(envID)
	cleanIdentity := strings.TrimSpace(identityEmail)
	if !cliEnvironmentID.MatchString(cleanEnv) {
		return "", fmt.Errorf("%w：CLI 登录环境编号无效", ErrInvalidInput)
	}
	if cleanIdentity == "" {
		return "", fmt.Errorf("%w：无法核实登录后的谷歌账号邮箱，已保留原凭据目录不受影响", ErrConflict)
	}
	target, err := InspectCLIProfileLoginTarget(ctx, store, cleanEnv)
	if err != nil {
		return "", err
	}
	if !target.Registered {
		return "", fmt.Errorf("%w：目标 CLI 环境已非已注册原生命令行账号，无法执行原地刷新", ErrConflict)
	}
	if !strings.EqualFold(strings.TrimSpace(target.Email), cleanIdentity) {
		return "", fmt.Errorf("%w：终端刷新登录的谷歌账号邮箱（%s）与原账号登记邮箱不一致，已保留原凭据目录不受影响", ErrConflict, MaskEmail(cleanIdentity))
	}

	opLease, err := acquireCLIOperationLease(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = opLease.Close() }()

	// 备份原凭据目录（跳过锁文件），若后续目录替换或数据库事务失败立即完整回滚；
	// 回滚本身失败时保留 backupDir 不删除并在日志与错误中给出路径，避免静默销毁原凭据。
	backupDir, err := os.MkdirTemp(filepath.Dir(dir), "."+filepath.Base(dir)+".refresh-bak-*")
	if err != nil {
		return "", err
	}
	_ = os.Chmod(backupDir, 0o700)
	keepBackup := false
	defer func() {
		if !keepBackup {
			_ = os.RemoveAll(backupDir)
		}
	}()

	if err := copyCLIProfileTreeFn(dir, backupDir); err != nil {
		return "", fmt.Errorf("备份原 CLI 凭据目录失败: %w", err)
	}
	restoreBackup := func() error {
		clearErr := clearCLIProfileTreeExceptLocksFn(dir)
		copyErr := copyCLIProfileTreeFn(backupDir, dir)
		if clearErr != nil || copyErr != nil {
			keepBackup = true
			rbErr := errors.Join(clearErr, copyErr)
			slog.Error("终端原地刷新回滚原 CLI 凭据目录失败，已保留备份目录供人工恢复",
				"environment_id", cleanEnv,
				"backup_dir", backupDir,
				"error", colab.RedactSecrets(rbErr.Error()),
			)
			return rbErr
		}
		return nil
	}
	if err := clearCLIProfileTreeExceptLocksFn(dir); err != nil {
		if rbErr := restoreBackup(); rbErr != nil {
			return "", fmt.Errorf("清理旧 CLI 凭据文件失败（且回滚失败，原备份已保留于 %s：%v）: %w", backupDir, colab.RedactSecrets(rbErr.Error()), err)
		}
		return "", fmt.Errorf("清理旧 CLI 凭据文件失败: %w", err)
	}
	// 先移除临时登录目录可能残留的空白运行态文件，再把新凭据拷贝进原目录，
	// 结合 clearCLIProfileTreeExceptLocks 原地保留运行态三件套与历史目录，彻底消除物理文件消失空窗与旧备份反向覆盖。
	for _, rtName := range []string{"sessions.json", ".nexus-public-runtimes.json", ".nexus-cli-history.json"} {
		if _, stErr := os.Lstat(filepath.Join(dir, rtName)); stErr == nil {
			_ = os.Remove(filepath.Join(stagingDir, rtName))
		}
	}
	if _, stErr := os.Lstat(filepath.Join(dir, ".config", "colab-cli", "history")); stErr == nil {
		_ = os.RemoveAll(filepath.Join(stagingDir, ".config", "colab-cli", "history"))
	}
	if err := copyCLIProfileTreeFn(stagingDir, dir); err != nil {
		if rbErr := restoreBackup(); rbErr != nil {
			return "", fmt.Errorf("写入新 CLI 凭据文件失败（且回滚失败，原备份已保留于 %s：%v）: %w", backupDir, colab.RedactSecrets(rbErr.Error()), err)
		}
		return "", fmt.Errorf("写入新 CLI 凭据文件失败，已自动回滚原凭据: %w", err)
	}
	// 若运行态文件因自定义替换钩子或异常意外缺失，在单锁保护下仅按缺补齐，绝不以旧备份覆盖并发新写入的旁路映射。
	if err := copyCLIRuntimeStateFilesIfMissing(backupDir, dir); err != nil {
		if rbErr := restoreBackup(); rbErr != nil {
			return "", fmt.Errorf("恢复原 CLI 运行态文件失败（且回滚失败，原备份已保留于 %s：%v）: %w", backupDir, colab.RedactSecrets(rbErr.Error()), err)
		}
		return "", fmt.Errorf("恢复原 CLI 运行态文件失败，已自动回滚原凭据: %w", err)
	}

	nowISO := formatISOUTC(now)
	auditStamp := now.UTC().Format("2006-01-02T15:04:05.000000000Z")
	var accAlias string
	txErr := db.RunWithRetry(ctx, 5, func() error {
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		var accID, alias, email, curRights string
		var cliManaged, publicBinding bool
		lockClause := ""
		if store.Dialect == db.DialectPostgres {
			lockClause = " FOR UPDATE"
		}
		scanErr := tx.QueryRowContext(ctx, `
			SELECT accounts.id, accounts.alias, accounts.email, accounts.colab_entitlements, `+ManagedCLIAccountSQL+`, `+publicAccountBindingSQL+`
			FROM accounts
			JOIN cli_account_environments e ON e.account_id = accounts.id AND e.id = accounts.cli_profile_dir
			WHERE e.id = ? AND e.result_status = 'registered'`+lockClause, cleanEnv,
		).Scan(&accID, &alias, &email, &curRights, &cliManaged, &publicBinding)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w：目标原生 CLI 账号已不存在或环境状态已变更", ErrNotFound)
		}
		if scanErr != nil {
			return scanErr
		}
		if !cliManaged || publicBinding {
			return fmt.Errorf("%w：目标账号已非原生命令行授权账号", ErrConflict)
		}
		if !strings.EqualFold(strings.TrimSpace(email), cleanIdentity) {
			return fmt.Errorf("%w：终端刷新登录的谷歌账号邮箱（%s）与原账号登记邮箱不一致，已保留原凭据目录不受影响", ErrConflict, MaskEmail(cleanIdentity))
		}
		retainedRights := preserveAsyncQuotaOnReauthorize(curRights)
		if _, err := tx.ExecContext(ctx, `
			UPDATE accounts
			SET colab_entitlements = ?,
			    sync_revision = sync_revision + 1,
			    sync_applied_revision = sync_revision + 1,
			    last_error = NULL,
			    status = CASE WHEN status = 'expired' THEN 'active' ELSE status END,
			    updated_at = ?
			WHERE id = ?`, retainedRights, nowISO, accID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'admin', 'account.reauthorize', ?, 'ok', ?, '{}', ?)`,
			"aud-"+uuid.NewString(), accID,
			fmt.Sprintf("原生命令行账号「%s」终端原地重新授权", alias),
			auditStamp,
		); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		accAlias = alias
		return nil
	})
	if txErr != nil {
		if rbErr := restoreBackup(); rbErr != nil {
			return "", fmt.Errorf("终端刷新提交失败且回滚原凭据失败，原备份已保留于 %s（回滚原因：%v）: %w", backupDir, colab.RedactSecrets(rbErr.Error()), txErr)
		}
		return "", txErr
	}
	return accAlias, nil
}

func (s *Service) ManagedCLIProfile(ctx context.Context, accountID string) (string, error) {
	dir, err := s.managedCLIProfile(ctx, accountID, false)
	if err != nil || dir == "" {
		return dir, err
	}
	if err := s.syncWebADC(ctx, accountID, s.resolveOAuthConfig(ctx)); err != nil {
		return "", err
	}
	return dir, nil
}

// NativeCLIProfile selects only profiles with native CLI authorization for legacy CLI operations.
func (s *Service) NativeCLIProfile(ctx context.Context, accountID string) (string, error) {
	return s.managedCLIProfile(ctx, accountID, true)
}

func (s *Service) managedCLIProfile(ctx context.Context, accountID string, nativeOnly bool) (string, error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return "", nil
	}
	var id string
	query := `SELECT cli_profile_dir FROM accounts WHERE id=? AND ` + ManagedCLIAccountSQL
	if nativeOnly {
		query += " AND NOT " + publicAccountBindingSQL
	}
	err := s.store.SQL.QueryRowContext(ctx, query, accountID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return checkedCLIProfile(s.settings.DataDir, id)
}

type cliSyncAPI struct{ profile *colab.CLIAccountReader }

func (s *Service) cliSyncProvider(ctx context.Context, dir, email, egressProxy string) (ColabAPI, error) {
	return s.cliSyncProviderWithQuota(ctx, dir, email, egressProxy, "")
}

func (s *Service) cliSyncProviderWithQuota(ctx context.Context, dir, email, egressProxy, quotaProject string) (ColabAPI, error) {
	bin, err := cliExecutable()
	if err != nil {
		return nil, err
	}
	profile, err := colab.NewCLIProfile(bin, dir)
	if err != nil {
		return nil, err
	}
	// 身份核验与后续用量/会话同步都走账号的有效出口，与运行期调用一致。
	if e := profile.SetDefaultProxy(egressProxy); e != nil {
		return nil, e
	}
	// 同步官方命令行账号时透传已就绪的配额项目编号，使 /v1beta/subscription 订阅档位探测一并恢复正常。
	if cleanQP := strings.TrimSpace(quotaProject); cleanQP != "" {
		profile.SetQuotaProject(cleanQP)
	}
	// 安装站点网页授权时只构造客户端，不读取用量，必须立即验证。
	// 原生账号在实际读取用量和清单的同一把锁里核对一次身份。
	if profile.UsesWebADC() {
		identity, err := profile.WhoAmI(ctx)
		if err != nil {
			return nil, errors.New("官方 Colab CLI 身份验证失败，请检查该账号的终端授权")
		}
		if !strings.EqualFold(identity.Email, email) {
			return nil, fmt.Errorf("%w：CLI 环境当前身份与登记邮箱不同", ErrConflict)
		}
	}
	return cliSyncAPI{profile.AccountReader(email)}, nil
}
func (p cliSyncAPI) GetCCUInfo(ctx context.Context, _ string) (*colab.CCUInfo, error) {
	info, err := p.profile.UsageWithEntitlements(ctx)
	if errors.Is(err, colab.ErrCLIIdentityMismatch) {
		return nil, fmt.Errorf("%w：CLI 环境当前身份与登记邮箱不同", ErrConflict)
	}
	return info, err
}
func (p cliSyncAPI) ListAssignments(ctx context.Context, _ string) ([]colab.ListedAssignment, error) {
	list, err := p.profile.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	return colab.CLIAssignments(list), nil
}

// 只核对当前账号、仍在官方清单中的本地会话。历史可能很大，在写事务外读取，已补证的卡不再扫描。
func (p cliSyncAPI) runtimeStarts(ctx context.Context, assignments []colab.ListedAssignment, nodes []reconcileNode, now time.Time) map[string]time.Time {
	known := make(map[string]bool)
	for _, n := range nodes {
		if n.startKnown {
			known[n.ep] = true
		}
	}
	starts := make(map[string]time.Time)
	for _, rt := range assignments {
		if rt.CLISessionName == "" || known[rt.Endpoint] {
			continue
		}
		start, ok := p.profile.SessionCreatedAt(ctx, rt.CLISessionName, rt.Endpoint)
		if ok && start.Unix() > 0 && !start.After(now) {
			starts[rt.Endpoint] = start
		}
	}
	return starts
}

type cliEnvironmentRecord struct {
	alias, status, accountID, expires string
	revision                          int
}
type cliRegistration struct {
	id       string
	revision int
}

func (s *Service) lockEmailRegistration(ctx context.Context, tx *sql.Tx, email string) error {
	if s.store.Dialect != db.DialectPostgres {
		return nil
	}
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(LOWER(TRIM(?)),0))", email)
	return err
}

func (r cliRegistration) claim(ctx context.Context, tx *sql.Tx, email, now string) (string, error) {
	res, err := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='pending'
		WHERE id=? AND result_status='pending' AND login_revision=? AND expires_at>?`, r.id, r.revision, now)
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n != 1 {
		record, err := readCLIEnvironment(ctx, tx, r.id)
		if err != nil {
			return "", err
		}
		if record.accountID != "" && (record.status == "registered" || record.status == "already_registered") {
			return record.accountID, nil
		}
		return "", fmt.Errorf("%w：登录环境已更新或过期，请重新验证", ErrConflict)
	}
	var count int
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(id),'') FROM accounts WHERE LOWER(TRIM(email))=LOWER(TRIM(?))
		OR id IN (SELECT account_id FROM google_account_bindings WHERE email_key=LOWER(TRIM(?)))`, email, email).Scan(&count, &existing); err != nil {
		return "", err
	}
	if count > 1 {
		return "", fmt.Errorf("%w：此邮箱有多条历史账号记录，请核实账号身份", ErrConflict)
	}
	if count == 1 {
		_, err := tx.ExecContext(ctx, "UPDATE cli_account_environments SET account_id=?,result_status='already_registered' WHERE id=?", existing, r.id)
		return existing, err
	}
	return "", nil
}
func readCLIEnvironment(ctx context.Context, exec sqlExecutor, id string) (cliEnvironmentRecord, error) {
	var r cliEnvironmentRecord
	if !cliEnvironmentID.MatchString(id) {
		return r, ErrNotFound
	}
	err := exec.QueryRowContext(ctx, "SELECT alias,result_status,COALESCE(account_id,''),expires_at,login_revision FROM cli_account_environments WHERE id=?", id).Scan(&r.alias, &r.status, &r.accountID, &r.expires, &r.revision)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return r, err
}

func (r cliEnvironmentRecord) completion() CLIEnvironmentCompletion {
	switch r.status {
	case "registered":
		return CLIEnvironmentCompletion{r.status, "官方 CLI 身份已验证，账号已添加。", r.accountID}
	case "already_registered":
		return CLIEnvironmentCompletion{r.status, "此 Google 账号已在账号池中。", r.accountID}
	default:
		return CLIEnvironmentCompletion{"login_required", "请先完成官方 Colab CLI 授权，再核验登记账号。", ""}
	}
}

// Polling for the terminal to finish must not launch a second CLI process.
func (s *Service) cliEnvironmentStatus(ctx context.Context, id string) (CLIEnvironmentStatus, error) {
	record, err := readCLIEnvironment(ctx, s.store.SQL, id)
	if err != nil {
		return CLIEnvironmentStatus{}, err
	}
	if (record.status == "pending" || record.status == "authenticating") && record.expires <= formatISOUTC(s.now()) {
		record.status = "expired"
	}
	return CLIEnvironmentStatus{Status: record.status, LoginRevision: record.revision, ExpiresAt: record.expires}, nil
}

func (s *Service) completeCLIEnvironment(ctx context.Context, id string) (CLIEnvironmentCompletion, error) {
	var out CLIEnvironmentCompletion
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return out, fmt.Errorf("%w：请切换到真实云端模式", ErrConflict)
	}
	record, err := readCLIEnvironment(ctx, s.store.SQL, id)
	if err != nil {
		return out, err
	}
	if record.status == "registered" || record.status == "already_registered" {
		if record.accountID == "" {
			return out, ErrNotFound
		}
		return record.completion(), nil
	}
	if record.status == "expired" || record.expires <= formatISOUTC(s.now()) {
		if err := s.cleanupCLIEnvironments(ctx); err != nil {
			slog.Warn("核验已过期 CLI 环境时清理过期目录部分失败", "environment_id", id, "error", colab.RedactSecrets(err.Error()))
		}
		return out, fmt.Errorf("%w：CLI 登录环境已过期，请重新创建", ErrConflict)
	}
	dir, err := checkedCLIProfile(s.settings.DataDir, id)
	if err != nil {
		if current, e := readCLIEnvironment(ctx, s.store.SQL, id); e == nil && current.accountID != "" && (current.status == "registered" || current.status == "already_registered") {
			return current.completion(), nil
		}
		return out, err
	}
	if testBeforeCompleteCLILease != nil {
		testBeforeCompleteCLILease(id)
	}
	lockPath := dir + ".login.lock"
	lease, ok, err := colab.TryCLIEnvironmentLease(lockPath)
	if err != nil {
		return out, err
	}
	if !ok {
		current, e := readCLIEnvironment(ctx, s.store.SQL, id)
		if e != nil {
			return out, e
		}
		return current.completion(), nil
	}
	leaseClosed := false
	closeLease := func() {
		if !leaseClosed {
			leaseClosed = true
			_ = lease.Close()
		}
	}
	defer closeLease()

	// 拿到租约锁后立即重读数据库记录并复核目录与完成/过期状态，避免抢锁间隙状态变化引起竞态误报或残留孤立锁文件。
	record, err = readCLIEnvironment(ctx, s.store.SQL, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// 若抢锁间隙环境已被过期清理删库删目录，必须先释放锁句柄再删除刚创建的孤立 .login.lock 文件。
			closeLease()
			_ = os.Remove(lockPath)
		}
		return out, err
	}
	if record.status == "registered" || record.status == "already_registered" {
		if record.accountID == "" {
			return out, ErrNotFound
		}
		return record.completion(), nil
	}
	if record.status == "expired" || record.expires <= formatISOUTC(s.now()) {
		closeLease()
		if cleanErr := s.cleanupCLIEnvironments(ctx); cleanErr != nil {
			slog.Warn("核验已过期 CLI 环境时清理过期目录部分失败", "environment_id", id, "error", colab.RedactSecrets(cleanErr.Error()))
		}
		return out, fmt.Errorf("%w：CLI 登录环境已过期，请重新创建", ErrConflict)
	}
	dir, err = checkedCLIProfile(s.settings.DataDir, id)
	if err != nil {
		return out, err
	}

	// 若数据库停留在 authenticating 但已成功取得非阻塞文件租约锁，说明原登录进程已异常退出或归位遇锁忙，
	// 立即自动归位为 pending，避免账号别名被无主 authenticating 僵尸态卡死 30 分钟。
	if record.status == "authenticating" {
		if recoverErr := db.RunWithRetry(ctx, 5, func() error {
			_, execErr := s.store.SQL.ExecContext(ctx, "UPDATE cli_account_environments SET result_status='pending' WHERE id=? AND result_status='authenticating' AND login_revision=?", id, record.revision)
			return execErr
		}); recoverErr != nil {
			return out, recoverErr
		}
		record.status = "pending"
	}
	bin, err := cliExecutable()
	if err != nil {
		return out, err
	}
	profile, err := colab.NewCLIProfile(bin, dir)
	if err != nil {
		return out, err
	}
	// 定向重授权优先沿用目标账号专属出口代理，新号登记回退系统默认出口代理；代理异常时严阻直连。
	sysProxy, proxyErr := s.resolveCLIEnvironmentProxy(ctx, record.accountID)
	if proxyErr != nil {
		return out, proxyErr
	}
	if e := profile.SetDefaultProxy(sysProxy); e != nil {
		return out, e
	}
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	identity, err := profile.WhoAmI(check)
	if errors.Is(err, colab.ErrAuth) {
		return record.completion(), nil
	}
	if err != nil {
		return out, errors.New("官方 Colab CLI 身份查询失败，请检查服务器连接后重试")
	}
	if targetID := strings.TrimSpace(record.accountID); targetID != "" {
		return s.completeCLIReauthorization(ctx, id, record.revision, targetID, identity.Email, lockPath, closeLease)
	}
	_, err = s.createAccount(ctx, AccountCreateInput{Alias: record.alias, Email: identity.Email, Role: "compute", Tier: "free"}, "admin", nil, &cliRegistration{id, record.revision})
	if err != nil {
		return out, err
	}
	record, err = readCLIEnvironment(ctx, s.store.SQL, id)
	if err != nil {
		return out, err
	}
	if record.status == "already_registered" {
		closeLease()
		_ = os.Remove(lockPath)
		if err := s.removeCLIProfile(id); err != nil {
			return out, err
		}
	} else if record.status == "registered" {
		closeLease()
		_ = os.Remove(lockPath)
		out = record.completion()
		if _, err := s.SyncAccount(ctx, record.accountID, "admin"); err != nil {
			out.Message = "CLI 账号已添加。余额与实例尚未同步，请在账号卡片重试同步。"
		} else {
			out.Message = "CLI 账号已添加，官方余额与实例已同步。"
		}
		return out, nil
	}
	return record.completion(), nil
}

func (s *Service) resolveCLIEnvironmentProxy(ctx context.Context, targetAccountID string) (string, error) {
	if cleanID := strings.TrimSpace(targetAccountID); cleanID != "" {
		proxy, err := s.accountEgressProxy(ctx, cleanID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", ErrNotFound
			}
			return "", err
		}
		return proxy, nil
	}
	return s.resolveSystemDefaultProxy(ctx)
}

// openCLIVaultReadOnly 仅以只读方式加载已有主密钥用于解密出口代理，绝不自动建目录或生成新 master.key。
func openCLIVaultReadOnly(settings core.Settings) (*core.Vault, error) {
	if secret := strings.TrimSpace(settings.MasterKeyEnv); secret != "" {
		return core.NewVaultWithSecret(settings.VaultDir, secret), nil
	}
	vaultDir := strings.TrimSpace(settings.VaultDir)
	if vaultDir == "" {
		return nil, errors.New("未配置环境变量主密钥且保险箱目录为空")
	}
	keyFile := filepath.Join(vaultDir, "master.key")
	info, err := os.Lstat(keyFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("未找到主密钥文件 %s，请核对保险箱目录配置（只读模式绝不自动生成新密钥）", keyFile)
		}
		return nil, fmt.Errorf("检查主密钥文件状态失败: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("主密钥路径 %s 不是常规文件，拒绝读取", keyFile)
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("只读读取主密钥文件失败: %w", err)
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" {
		return nil, fmt.Errorf("主密钥文件 %s 内容为空，请从原始备份恢复", keyFile)
	}
	return core.NewVaultWithSecret(vaultDir, secret), nil
}

// ResolveSystemDefaultProxyReadOnly 以只读方式读取并校验系统默认出口代理，供终端命令安全复用。
func ResolveSystemDefaultProxyReadOnly(ctx context.Context, store *db.Store, settings core.Settings) (string, error) {
	if store == nil || store.SQL == nil {
		return "", nil
	}
	var raw string
	err := store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'default_proxy_encrypted'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读取系统默认出口代理配置失败，已拒绝直连谷歌: %w", err)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == `""` || trimmed == "null" {
		return "", nil
	}
	var enc string
	if err := json.Unmarshal([]byte(trimmed), &enc); err != nil {
		return "", fmt.Errorf("系统默认出口代理配置已损坏（无法解析），已拒绝直连谷歌: %w", err)
	}
	enc = strings.TrimSpace(enc)
	if enc == "" {
		return "", nil
	}
	vault, err := openCLIVaultReadOnly(settings)
	if err != nil {
		return "", fmt.Errorf("只读打开主密钥保险箱解密系统默认出口代理失败，已拒绝直连谷歌: %w", err)
	}
	plain, err := vault.Decrypt(enc)
	if err != nil {
		return "", fmt.Errorf("系统默认出口代理解密失败，已拒绝直连谷歌: %w", err)
	}
	clean := strings.TrimSpace(plain)
	if clean == "" {
		return "", nil
	}
	if _, err := validateProxyURL(clean); err != nil {
		return "", errors.New("系统默认出口代理不合法，已拒绝直连谷歌")
	}
	validated, err := colab.ValidateCLIProxy(clean)
	if err != nil {
		return "", errors.New("系统默认出口代理不合法，已拒绝直连谷歌")
	}
	return validated, nil
}

// ResolveCLIEnvironmentProxyReadOnly 按 CLI 环境编号解析有效出口代理（与网页侧一致：账号专属优先，其次系统默认，异常严阻直连）。
func ResolveCLIEnvironmentProxyReadOnly(ctx context.Context, store *db.Store, settings core.Settings, envID string) (string, error) {
	if store == nil || store.SQL == nil {
		return "", nil
	}
	cleanEnv := strings.TrimSpace(envID)
	if !cliEnvironmentID.MatchString(cleanEnv) {
		return "", fmt.Errorf("%w：CLI 登录环境编号无效", ErrInvalidInput)
	}
	var targetAccountID string
	err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(account_id, '') FROM cli_account_environments WHERE id = ?`, cleanEnv).Scan(&targetAccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w：未找到指定的 CLI 登录环境", ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("读取 CLI 登录环境关联账号失败，已拒绝直连谷歌: %w", err)
	}
	if cleanAccID := strings.TrimSpace(targetAccountID); cleanAccID != "" {
		var proxyEnc string
		accErr := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(proxy_encrypted, '') FROM accounts WHERE id = ?`, cleanAccID).Scan(&proxyEnc)
		if errors.Is(accErr, sql.ErrNoRows) {
			return "", fmt.Errorf("%w：登录环境关联的目标账号已不存在，已拒绝直连谷歌", ErrNotFound)
		}
		if accErr != nil {
			return "", fmt.Errorf("读取目标账号 %s 专属出口代理失败，已拒绝直连谷歌: %w", cleanAccID, accErr)
		}
		if strings.TrimSpace(proxyEnc) != "" {
			vault, vaultErr := openCLIVaultReadOnly(settings)
			if vaultErr != nil {
				return "", fmt.Errorf("只读打开主密钥保险箱解密账号 %s 专属出口代理失败，已拒绝直连谷歌: %w", cleanAccID, vaultErr)
			}
			plain, decErr := vault.Decrypt(proxyEnc)
			if decErr != nil {
				return "", fmt.Errorf("账号 %s 专属出口代理解密失败，已拒绝直连谷歌: %w", cleanAccID, decErr)
			}
			if clean := strings.TrimSpace(plain); clean != "" {
				if _, valErr := validateProxyURL(clean); valErr != nil {
					return "", fmt.Errorf("账号 %s 专属出口代理未通过安全校验，已拒绝直连谷歌: %w", cleanAccID, valErr)
				}
				validated, cliErr := colab.ValidateCLIProxy(clean)
				if cliErr != nil {
					return "", fmt.Errorf("账号 %s 专属出口代理未通过安全校验，已拒绝直连谷歌: %w", cleanAccID, cliErr)
				}
				return validated, nil
			}
		}
	}
	return ResolveSystemDefaultProxyReadOnly(ctx, store, settings)
}

// completeCLIReauthorization 核验新环境谷歌身份与目标原生 CLI 账号邮箱一致后，
// 在同一写事务内原子切换 accounts.cli_profile_dir、标记旧环境过期并写入 account.reauthorize 审计，随后安全回收旧目录。
func (s *Service) completeCLIReauthorization(ctx context.Context, id string, revision int, targetAccountID, identityEmail, lockPath string, closeLease func()) (CLIEnvironmentCompletion, error) {
	var out CLIEnvironmentCompletion
	var alreadyDone, emailMismatch, notNative, targetGone bool
	var oldProfileToCleanup string

	// 在切换 accounts.cli_profile_dir 之前先通过有界等待独占获取旧目录操作锁，再在旁路锁/会话锁保护下迁移运行态文件；
	// 若旧目录操作锁繁忙则直接返回 ErrConflict 提示稍后重试，严禁锁忙静默强切导致运行态分裂或丢失。
	var preOldProfile string
	_ = s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(cli_profile_dir, '') FROM accounts WHERE id = ?`, targetAccountID).Scan(&preOldProfile)
	var oldOpLease *os.File
	var oldOpLeaseProfile string
	releaseOldOpLease := func() {
		if oldOpLease != nil {
			_ = oldOpLease.Close()
			oldOpLease = nil
			oldOpLeaseProfile = ""
		}
	}
	defer releaseOldOpLease()
	migrateOldRuntimeState := func(oldProf string, wait time.Duration) error {
		if oldProf == "" || oldProf == id || !cliEnvironmentID.MatchString(oldProf) {
			return nil
		}
		oldDir, oErr := checkedCLIProfile(s.settings.DataDir, oldProf)
		if oErr != nil {
			return nil
		}
		info, sErr := os.Stat(oldDir)
		if sErr != nil || !info.IsDir() {
			return nil
		}
		newDir, nErr := checkedCLIProfile(s.settings.DataDir, id)
		if nErr != nil {
			return nErr
		}
		if oldOpLease == nil || oldOpLeaseProfile != oldProf {
			releaseOldOpLease()
			lease, lErr := acquireCLIOperationLeaseWithTimeout(ctx, oldDir, wait)
			if lErr != nil {
				return lErr
			}
			oldOpLease = lease
			oldOpLeaseProfile = oldProf
		}
		return copyCLIRuntimeStateFiles(oldDir, newDir)
	}
	migratedFrom := ""
	if preOldProfile != "" {
		if mErr := migrateOldRuntimeState(preOldProfile, cliOperationLeaseWait); mErr != nil {
			return out, fmt.Errorf("迁移原 CLI 运行态文件失败: %w", mErr)
		}
		migratedFrom = preOldProfile
	}

	now := s.now()
	nowISO := formatISOUTC(now)
	err := db.RunWithRetry(ctx, 5, func() error {
		alreadyDone, emailMismatch, notNative, targetGone = false, false, false, false
		oldProfileToCleanup = ""

		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		if err := s.lockEmailRegistration(ctx, tx, identityEmail); err != nil {
			return err
		}
		if core.ResolveRuntimeMode(ctx, tx, s.settings.Mode) != core.ModeLive {
			return fmt.Errorf("%w：运行模式已改变", ErrConflict)
		}
		res, err := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='pending'
			WHERE id=? AND result_status='pending' AND login_revision=? AND expires_at>? AND account_id=?`,
			id, revision, formatISOUTC(s.now()), targetAccountID)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			cur, rErr := readCLIEnvironment(ctx, tx, id)
			if rErr != nil {
				return rErr
			}
			if cur.status == "registered" && cur.accountID == targetAccountID {
				alreadyDone = true
				return nil
			}
			return fmt.Errorf("%w：登录环境已更新或过期，请重新创建", ErrConflict)
		}

		var accAlias, accEmail, oldProfile, curRights string
		var cliManaged, publicBinding bool
		scanErr := tx.QueryRowContext(
			ctx,
			`SELECT alias, email, COALESCE(cli_profile_dir,''), colab_entitlements, `+ManagedCLIAccountSQL+`, `+publicAccountBindingSQL+`
			 FROM accounts WHERE id=?`+s.accountWriteLock(),
			targetAccountID,
		).Scan(&accAlias, &accEmail, &oldProfile, &curRights, &cliManaged, &publicBinding)
		if errors.Is(scanErr, sql.ErrNoRows) {
			if _, e := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status='pending'`, id); e != nil {
				return e
			}
			if e := tx.Commit(); e != nil {
				return e
			}
			targetGone = true
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		if !cliManaged || publicBinding {
			if _, e := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status='pending'`, id); e != nil {
				return e
			}
			if e := tx.Commit(); e != nil {
				return e
			}
			notNative = true
			return nil
		}
		if !strings.EqualFold(strings.TrimSpace(accEmail), strings.TrimSpace(identityEmail)) {
			if _, e := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status='pending'`, id); e != nil {
				return e
			}
			if e := tx.Commit(); e != nil {
				return e
			}
			emailMismatch = true
			return nil
		}

		var oldBalanceSynced int
		if oldProfile != "" {
			if bErr := tx.QueryRowContext(ctx, `SELECT COALESCE(balance_synced, 0) FROM cli_account_environments WHERE id=? AND account_id=? AND result_status='registered'`, oldProfile, targetAccountID).Scan(&oldBalanceSynced); bErr != nil && !errors.Is(bErr, sql.ErrNoRows) {
				return bErr
			}
		}
		if oldProfile != "" && oldProfile != migratedFrom {
			txWait := min(cliOperationLeaseWait, 1500*time.Millisecond)
			if mErr := migrateOldRuntimeState(oldProfile, txWait); mErr != nil {
				return fmt.Errorf("迁移原 CLI 运行态文件失败: %w", mErr)
			}
			migratedFrom = oldProfile
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='registered', account_id=?, balance_synced=? WHERE id=?`, targetAccountID, oldBalanceSynced, id); err != nil {
			return err
		}
		retainedRights := preserveAsyncQuotaOnReauthorize(curRights)
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE accounts
			 SET cli_profile_dir=?,
			     colab_entitlements=?,
			     sync_revision=sync_revision+1,
			     sync_applied_revision=sync_revision+1,
			     last_error=NULL,
			     status=CASE WHEN status='expired' THEN 'active' ELSE status END,
			     updated_at=?
			 WHERE id=?`,
			id, retainedRights, nowISO, targetAccountID,
		); err != nil {
			return err
		}
		if oldProfile != "" && oldProfile != id && cliEnvironmentID.MatchString(oldProfile) {
			expRes, expErr := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired'
				WHERE id=? AND account_id=? AND NOT EXISTS(SELECT 1 FROM accounts WHERE cli_profile_dir=? AND id<>?)`,
				oldProfile, targetAccountID, oldProfile, targetAccountID)
			if expErr != nil {
				return expErr
			}
			if n, nErr := expRes.RowsAffected(); nErr != nil {
				return nErr
			} else if n > 0 {
				oldProfileToCleanup = oldProfile
			}
		}
		// 事务内原子写入 account.reauthorize 截断审计（固定 9 位小数 UTC 时间戳保序）。
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, 'admin', 'account.reauthorize', ?, 'ok', ?, '{}', ?)`,
			"aud-"+uuid.NewString(), targetAccountID,
			fmt.Sprintf("原生命令行账号「%s」原地重新授权", accAlias),
			s.now().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return out, err
	}
	if targetGone || notNative || emailMismatch {
		closeLease()
		_ = os.Remove(lockPath)
		if cleanErr := s.cleanupExpiredCLIEnvironment(context.WithoutCancel(ctx), id); cleanErr != nil {
			slog.Warn("清理无效重授权临时 CLI 环境失败，将等待后续清理", "environment_id", id, "error", colab.RedactSecrets(cleanErr.Error()))
		}
		switch {
		case targetGone:
			return out, ErrNotFound
		case notNative:
			return out, fmt.Errorf("%w：目标账号已非原生命令行授权账号，请重新创建授权环境", ErrConflict)
		default:
			return out, fmt.Errorf("%w：重新授权使用的谷歌账号邮箱（%s）与目标账号登记邮箱不一致，请重新创建授权环境并使用原邮箱登录", ErrConflict, MaskEmail(identityEmail))
		}
	}
	if alreadyDone {
		closeLease()
		return CLIEnvironmentCompletion{Status: "registered", Message: "CLI 账号已完成重新授权。", AccountID: targetAccountID}, nil
	}

	releaseOldOpLease()
	closeLease()
	_ = os.Remove(lockPath)
	s.notifyAccountMutated(targetAccountID)
	if oldProfileToCleanup != "" {
		if cleanErr := s.cleanupExpiredCLIEnvironment(context.WithoutCancel(ctx), oldProfileToCleanup); cleanErr != nil {
			slog.Warn("原生 CLI 重授权后回收旧凭据目录暂未完成，将等待下一次清理", "environment_id", oldProfileToCleanup, "error", colab.RedactSecrets(cleanErr.Error()))
		}
	}
	out = CLIEnvironmentCompletion{Status: "registered", AccountID: targetAccountID}
	if _, syncErr := s.SyncAccount(ctx, targetAccountID, "admin"); syncErr != nil {
		out.Message = "CLI 账号已原地重新授权。余额与实例尚未同步，请在账号卡片重试同步。"
	} else {
		out.Message = "CLI 账号已原地重新授权，官方余额与实例已同步。"
	}
	return out, nil
}

func (s *Service) removeCLIProfile(id string) error {
	if !cliEnvironmentID.MatchString(id) {
		return ErrInvalidInput
	}
	root, err := cliProfilesRoot(s.settings.DataDir, false)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, id)
	handle, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer handle.Close()
	if err := handle.RemoveAll(id); err != nil {
		return err
	}
	colab.PurgeCLIProfileRuntimeState(dir)
	return nil
}

func (s *Service) cleanupCLIEnvironments(ctx context.Context) error {
	now := formatISOUTC(s.now())
	_, err := s.store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired'
		WHERE expires_at<=? AND (result_status IN ('pending','authenticating','already_registered') OR account_id IS NULL AND result_status='registered')`, now)
	if err != nil {
		return err
	}
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT id FROM cli_account_environments WHERE result_status='expired'
		AND NOT EXISTS(SELECT 1 FROM accounts WHERE accounts.cli_profile_dir=cli_account_environments.id)`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := s.cleanupExpiredCLIEnvironment(ctx, id); err != nil {
			slog.Warn("清理过期 CLI 环境目录失败，已跳过并继续清理其余目录", "environment_id", id, "error", colab.RedactSecrets(err.Error()))
			errs = append(errs, fmt.Errorf("清理过期 CLI 环境 %s 失败: %w", id, err))
			continue
		}
	}
	return errors.Join(errs...)
}

func (s *Service) cleanupExpiredCLIEnvironment(ctx context.Context, id string) error {
	if !cliEnvironmentID.MatchString(id) {
		return ErrInvalidInput
	}
	root, err := cliProfilesRoot(s.settings.DataDir, false)
	if err != nil {
		if os.IsNotExist(err) {
			// CLI 根目录本身不存在，物理凭据目录已无残留，直接回收数据库过期记录。
			_, delErr := s.store.SQL.ExecContext(ctx, "DELETE FROM cli_account_environments WHERE id=? AND result_status='expired'", id)
			return delErr
		}
		return err
	}
	lockPath := filepath.Join(root, id+".login.lock")
	lease, ok, err := colab.TryCLIEnvironmentLease(lockPath)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	defer lease.Close()
	var expired bool
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cli_account_environments e WHERE id=? AND result_status='expired' AND NOT EXISTS(SELECT 1 FROM accounts a WHERE a.cli_profile_dir=e.id))`, id).Scan(&expired); err != nil || !expired {
		return err
	}
	if dir, dirErr := checkedCLIProfile(s.settings.DataDir, id); dirErr == nil {
		op, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
		if err != nil || !ok {
			return err
		}
		defer op.Close()
		if runtime.GOOS == "windows" {
			// Windows 不允许删除已打开的锁文件。持锁清空全部凭据后才关闭句柄和移除空目录。
			handle, err := os.OpenRoot(dir)
			if err != nil {
				return err
			}
			defer handle.Close()
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Name() != ".nexus-operation.lock" {
					if err := handle.RemoveAll(entry.Name()); err != nil {
						return err
					}
				}
			}
			handle.Close()
			op.Close()
		}
	} else if !os.IsNotExist(dirErr) {
		return dirErr
	}
	if err := s.removeCLIProfile(id); err != nil && !os.IsNotExist(err) {
		lease.Close()
		return err
	}
	if _, err := s.store.SQL.ExecContext(ctx, "DELETE FROM cli_account_environments WHERE id=? AND result_status='expired'", id); err != nil {
		lease.Close()
		return err
	}
	lease.Close()
	_ = os.Remove(lockPath)
	return nil
}
