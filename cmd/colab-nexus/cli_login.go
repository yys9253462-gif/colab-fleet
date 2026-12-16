package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const cliLoginUsage = "用法：colab-nexus cli-login --environment <网页创建的 Colab CLI 环境编号>"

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

// openCLILoginVaultReadOnly 仅以只读方式加载已有主密钥用于解密默认代理，绝不自动建目录或生成新 master.key。
func openCLILoginVaultReadOnly(settings core.Settings) (*core.Vault, error) {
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

// resolveCLILoginDefaultProxy 读取并解密系统默认出口代理，供 cli-login 注入子进程；
// 若已配置非空系统默认代理但读取、解析、解密或格式校验任一环节失败，必须显式报错阻断直连谷歌。
func resolveCLILoginDefaultProxy(ctx context.Context, store *db.Store, settings core.Settings) (string, error) {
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
	vault, err := openCLILoginVaultReadOnly(settings)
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
	validated, err := colab.ValidateCLIProxy(clean)
	if err != nil {
		return "", errors.New("系统默认出口代理不合法，已拒绝直连谷歌")
	}
	return validated, nil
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
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("请在服务器的交互终端或 ssh -t 会话中运行 CLI 登录")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	settings := core.LoadSettings()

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
		return errors.New("无法读取控制台数据库，请从服务的安装目录运行本命令")
	}
	defer store.Close()

	sysProxy, err := resolveCLILoginDefaultProxy(ctx, store, settings)
	if err != nil {
		return err
	}

	dir, finish, err := accounts.BeginCLIProfileLogin(ctx, store, settings.DataDir, envID)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, finish()) }()
	cli, err := colab.NewCLIProfile(binPath, dir)
	if err != nil {
		return err
	}
	if sysProxy != "" {
		if e := cli.SetDefaultProxy(sysProxy); e != nil {
			return e
		}
	}
	if err := cli.InteractiveWhoAmI(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil {
		return err
	}
	fmt.Println("已完成官方 Colab CLI 登录。请回到算力台确认添加账号。")
	return nil
}
