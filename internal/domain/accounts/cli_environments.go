package accounts

import (
	"context"
	"database/sql"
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
	var out CLIEnvironmentStart
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return out, fmt.Errorf("%w：请切换到真实云端模式", ErrConflict)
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
	var saved string
	err = s.store.SQL.QueryRowContext(ctx, `INSERT INTO cli_account_environments(id,alias,expires_at) VALUES(?,?,?)
		ON CONFLICT (alias) WHERE result_status IN ('pending','authenticating') DO UPDATE SET alias=excluded.alias
		RETURNING id,expires_at`, id, alias, expires).Scan(&saved, &expires)
	if err != nil || saved != id {
		_ = os.Remove(path)
	}
	if err != nil {
		return out, err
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
	if n != 1 {
		lease.Close()
		return "", nil, fmt.Errorf("%w：登录环境已过期、已完成或正在登录", ErrConflict)
	}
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
		if current, e := readCLIEnvironment(ctx, s.store.SQL, id); e == nil && current.accountID != "" {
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
	// 登记核验身份时尚未形成账号独立代理，统一回退注入系统默认出口代理以打通受限网络；默认代理异常时严阻直连。
	sysProxy, proxyErr := s.resolveSystemDefaultProxy(ctx)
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

func (s *Service) removeCLIProfile(id string) error {
	if !cliEnvironmentID.MatchString(id) {
		return ErrInvalidInput
	}
	root, err := cliProfilesRoot(s.settings.DataDir, false)
	if err != nil {
		return err
	}
	handle, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.RemoveAll(id)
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
