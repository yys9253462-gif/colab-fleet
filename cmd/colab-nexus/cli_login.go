package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const cliLoginUsage = "用法：colab-nexus cli-login --environment <网页创建的 Colab CLI 环境编号>"

var cliLoginEnvIDPattern = regexp.MustCompile(`^cli-[a-f0-9]{32}$`)

func validateCLILoginEnvID(envID string) error {
	if !cliLoginEnvIDPattern.MatchString(strings.TrimSpace(envID)) {
		return errors.New("CLI 环境编号格式无效，请复制账号页提供的 cli-login --environment 命令")
	}
	return nil
}

// resolveCLILoginExecutable 统一按 exec.LookPath 解析 COLAB_NEXUS_CLI_BIN（留空回退 colab），
// 确保相对命令名（如 COLAB_NEXUS_CLI_BIN=colab）与网页侧口径一致并产出绝对路径。
func resolveCLILoginExecutable() (string, error) {
	bin := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_BIN"))
	if bin == "" {
		bin = "colab"
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		hint := "请安装官方 Colab CLI，并将 COLAB_NEXUS_CLI_BIN 指向服务用户可执行的绝对路径。"
		if runtime.GOOS == "linux" {
			hint = "使用 VPS 安装菜单的用户可运行 sudo colab-fleet --install-cli 后重试，或核对 COLAB_NEXUS_CLI_BIN。"
		}
		return "", fmt.Errorf("找不到可执行的官方 Colab CLI（%s）。%s", bin, hint)
	}
	absPath, absErr := filepath.Abs(resolved)
	if absErr != nil || !filepath.IsAbs(absPath) {
		return "", fmt.Errorf("无法解析官方 Colab CLI 绝对路径：%s", resolved)
	}
	return absPath, nil
}

// resolveCLILoginDefaultProxy 读取并解密系统默认出口代理（统一委托 accounts 只读入口），供兼容单测与新号环境回退使用。
func resolveCLILoginDefaultProxy(ctx context.Context, store *db.Store, settings core.Settings) (string, error) {
	return accounts.ResolveSystemDefaultProxyReadOnly(ctx, store, settings)
}

func runCLILogin(args []string) (result error) {
	fs := flag.NewFlagSet("cli-login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	id := fs.String("environment", "", "网页创建的 Colab CLI 环境编号")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println(cliLoginUsage)
			return nil
		}
		return errors.New("请复制账号页提供的 cli-login --environment 命令")
	}
	envID := strings.TrimSpace(*id)
	if envID == "" || fs.NArg() != 0 {
		return errors.New("请复制账号页提供的 cli-login --environment 命令")
	}
	if err := validateCLILoginEnvID(envID); err != nil {
		return err
	}
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("请在服务器的交互终端或 ssh -t 会话中运行 CLI 登录")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	settings := core.LoadSettings()
	if err := settings.ValidateRuntime(); err != nil {
		return err
	}

	// 类 Unix 跨用户写盘属主护栏：阻断 root 直接操作非 root 拥有的数据库、保险箱或 CLI 凭据目录导致服务失写。
	ownerTargets := []string{
		settings.DataDir,
		settings.VaultDir,
		filepath.Join(settings.VaultDir, "master.key"),
		filepath.Join(settings.DataDir, "cli_profiles"),
		filepath.Join(settings.DataDir, "cli_profiles", envID),
	}
	if strings.TrimSpace(settings.DatabaseURL) == "" {
		cleanDB := filepath.Clean(settings.DBPath)
		ownerTargets = append(ownerTargets, cleanDB, cleanDB+"-wal", cleanDB+"-shm", filepath.Dir(cleanDB))
	}
	if err := guardCrossUserWriteOwnership("cli-login", ownerTargets...); err != nil {
		return err
	}

	binPath, err := resolveCLILoginExecutable()
	if err != nil {
		return err
	}

	store, err := db.OpenExisting(ctx, settings.DBPath, settings.DatabaseURL, false)
	if err != nil {
		return fmt.Errorf("无法读取控制台数据库，请从服务的安装目录运行本命令（原因：%s）", core.RedactSecrets(err.Error()))
	}
	defer store.Close()

	dir, finish, err := accounts.BeginCLIProfileLogin(ctx, store, settings.DataDir, envID)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, finish()) }()
	// 定向重授权与已注册原生环境优先加载目标账号专属出口代理，未配专属代理再回退系统默认代理；任一异常即刻报错严阻直连谷歌。
	egressProxy, err := accounts.ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envID)
	if err != nil {
		return err
	}
	// 识别目标是否为已注册的原生 CLI 环境：若为原地刷新，则先在隔离临时目录完成交互登录与邮箱核验，
	// 严防误登他号覆写污染在用凭据目录；核验通过后再原子替换凭据、恢复过期状态并落盘重授权审计。
	target, err := accounts.InspectCLIProfileLoginTarget(ctx, store, envID)
	if err != nil {
		return err
	}
	if target.Registered {
		stagingDir, cleanupStaging, err := accounts.PrepareRegisteredCLIRefreshStaging(dir)
		if err != nil {
			return err
		}
		defer cleanupStaging()
		stagingCLI, err := colab.NewCLIProfile(binPath, stagingDir)
		if err != nil {
			return err
		}
		if egressProxy != "" {
			if e := stagingCLI.SetDefaultProxy(egressProxy); e != nil {
				return e
			}
		}
		if err := stagingCLI.InteractiveWhoAmI(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil {
			return err
		}
		verifyCtx, cancelVerify := context.WithTimeout(ctx, 30*time.Second)
		identity, whoErr := stagingCLI.WhoAmI(verifyCtx)
		cancelVerify()
		if whoErr != nil {
			return fmt.Errorf("核验刷新后的官方 Colab CLI 账号身份失败，已保留原凭据目录不受影响: %w", whoErr)
		}
		alias, err := accounts.FinalizeRegisteredCLIRefresh(ctx, store, dir, stagingDir, envID, identity.Email)
		if err != nil {
			return err
		}
		fmt.Printf("已完成原账号「%s」官方 Colab CLI 凭据刷新，账号状态与授权记录已更新。\n", alias)
		return nil
	}

	cli, err := colab.NewCLIProfile(binPath, dir)
	if err != nil {
		return err
	}
	if egressProxy != "" {
		if e := cli.SetDefaultProxy(egressProxy); e != nil {
			return e
		}
	}
	if err := cli.InteractiveWhoAmI(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil {
		return err
	}
	fmt.Println("已完成官方 Colab CLI 登录。请回到算力台确认添加账号。")
	return nil
}
