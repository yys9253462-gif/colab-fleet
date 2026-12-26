// 星穹算力台二代（colab-nexus-v2）单二进制命令行主入口。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/app"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/ipcert"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/migratev1"
)

const rootCLIUsage = `星穹算力台二代（colab-nexus-v2）命令行用法：
  colab-nexus <子命令> [参数]

可用子命令：
  serve                 启动算力台控制面/推理网关/后台任务服务（默认子命令，支持 --host/--port/--role）
  migrate-v1            从一代数据目录只读无损迁移至二代（支持 --from/--v1-master-key/--dry-run）
  openapi               导出完整 OpenAPI 3.1 接口契约文件（支持 --out）
  doctor                只读检查运行配置、原生代理核能力与数据库状态（绝不新建库或写盘）
  cli-login             交互终端执行官方 Colab CLI 账号登录（支持 --environment）
  ip-certificate        为已有公网 IP 入口申请证书（建议在 VPS 安装菜单选 9）
  reset-admin-password  本机紧急重设管理员登录口令（支持 --check/--password-stdin/--db-path）
  version               输出程序版本号与构建时间
  help / --help / -h    输出本帮助信息
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[星穹二代] ")

	if handled, err := handleDesktopLaunch(os.Args[1:]); handled {
		if err != nil {
			log.Fatalf("桌面版启动失败：%v", err)
		}
		return
	}

	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Print(rootCLIUsage, desktopCLIUsage)
			return
		default:
			if len(args[0]) > 0 && args[0][0] != '-' {
				cmd = args[0]
				args = args[1:]
			}
		}
	}

	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "migrate-v1":
		err = runMigrateV1(args)
	case "openapi":
		err = runExportOpenAPI(args)
	case "doctor":
		err = runDoctor(args)
	case "cli-login":
		err = runCLILogin(args)
	case "ip-certificate":
		err = runIPCertificate(args, os.Stdout, ipcert.IssueWithOptions)
	case "reset-admin-password":
		err = runResetAdmin(args, os.Stdin, os.Stdout)
	case "version":
		fmt.Printf("星穹算力台二代 %s（构建时间：%s）\n", core.Version, core.BuildTime)
	default:
		fmt.Fprintf(os.Stderr, "未知子命令：%s\n\n%s", cmd, rootCLIUsage)
		os.Exit(2)
	}

	if err != nil {
		log.Fatalf("执行失败: %v", err)
	}
}

const (
	// httpShutdownDrainTimeout HTTP 入口排水上限：配合 Application.Close 5 秒并行业务收敛、
	// 1.5 秒日志刷盘及底层资源关闭余量，整条停机链总耗时严格收敛在 12 秒以内（低于系统服务管理器 15 秒强杀红线）。
	httpShutdownDrainTimeout = 4 * time.Second
)

func validateListenHost(host string) (string, error) {
	clean := strings.TrimSpace(host)
	if clean == "" {
		return "", errors.New("监听主机地址不能为空")
	}
	if strings.IndexFunc(clean, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fmt.Errorf("监听主机地址包含非法空白或控制字符：%q", host)
	}
	if strings.HasPrefix(clean, "[") && strings.HasSuffix(clean, "]") {
		inner := clean[1 : len(clean)-1]
		if ip := net.ParseIP(inner); ip != nil && ip.To4() == nil {
			return ip.String(), nil
		}
		return "", fmt.Errorf("监听主机地址方括号内必须为合法 IPv6 地址：%q", host)
	}
	if strings.ContainsAny(clean, "[]") {
		return "", fmt.Errorf("监听主机地址包含不成对或非法方括号：%q", host)
	}
	if ip := net.ParseIP(clean); ip != nil {
		return ip.String(), nil
	}
	if strings.ContainsAny(clean, ":/\\@?#") {
		return "", fmt.Errorf("监听主机地址格式不合法：%q", host)
	}
	return clean, nil
}

func resolveServeSettings(args []string) (core.Settings, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	hostFlag := fs.String("host", "", "覆盖服务监听主机地址")
	portFlag := fs.Int("port", 0, "覆盖服务监听端口")
	roleFlag := fs.String("role", "", "覆盖进程角色（all/control/gateway/worker）")
	if err := fs.Parse(args); err != nil {
		return core.Settings{}, err
	}
	if fs.NArg() != 0 {
		return core.Settings{}, fmt.Errorf("serve 不支持多余的位置参数：%s", strings.Join(fs.Args(), " "))
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	settings := core.LoadSettings()
	if visited["host"] {
		cleanHost, err := validateListenHost(*hostFlag)
		if err != nil {
			return core.Settings{}, err
		}
		settings.Host = cleanHost
	}
	if visited["port"] {
		if *portFlag < 1 || *portFlag > 65535 {
			return core.Settings{}, errors.New("端口必须在 1 至 65535 之间")
		}
		settings.Port = *portFlag
	}
	if visited["role"] {
		cleanRole := strings.ToLower(strings.TrimSpace(*roleFlag))
		switch role := core.ProcessRole(cleanRole); role {
		case core.RoleAll, core.RoleControl, core.RoleGateway, core.RoleWorker:
			settings.Role = role
		default:
			return core.Settings{}, fmt.Errorf("未知进程角色 %q，可选择 all、control、gateway 或 worker", *roleFlag)
		}
	}
	// 在完成全部命令行参数覆盖之后再统一执行运行时配置校验，确保命令行参数可覆盖损坏的环境变量且最终生效配置均受校验。
	if err := settings.ValidateRuntime(); err != nil {
		return core.Settings{}, err
	}
	return settings, nil
}

func runServe(args []string) error {
	settings, err := resolveServeSettings(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println("用法：colab-nexus serve [--host 地址] [--port 端口] [--role all|control|gateway|worker]")
			return nil
		}
		return err
	}

	for _, warn := range splitRoleWarnings(settings) {
		log.Println(warn)
	}

	listener, err := net.Listen("tcp", settings.ListenAddr())
	if err != nil {
		return fmt.Errorf("监听 %s 失败: %w", settings.ListenAddr(), err)
	}
	return serveOnListener(context.Background(), settings, listener, nil)
}

func serveOnListener(parent context.Context, settings core.Settings, listener net.Listener, onReady func()) error {
	return serveOnListenerWithOptions(parent, settings, listener, onReady, true)
}

func serveOnListenerWithOptions(parent context.Context, settings core.Settings, listener net.Listener, onReady func(), handleSignals bool) error {
	defer listener.Close()
	if parent == nil {
		parent = context.Background()
	}
	ctx := parent
	if handleSignals {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}

	if err := validateManagedVPSStartup(settings); err != nil {
		return err
	}
	application, err := app.New(ctx, settings)
	if err != nil {
		return fmt.Errorf("应用初始化失败: %w", err)
	}
	defer func() {
		if closeErr := application.Close(); closeErr != nil {
			log.Printf("应用关闭清理出现告警：%v", closeErr)
		}
	}()
	application.StartWorkers(ctx)

	srv := &http.Server{
		Addr:              settings.ListenAddr(),
		Handler:           application.Router,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10, // 显式收紧单请求头上限至 64 KiB，防范直连场景大头内存放大（SE3-05）
	}
	srv.RegisterOnShutdown(func() {
		application.MarkShuttingDown()
	})
	defer srv.Close()

	if ip, err := openIPHTTPS(ctx, settings, application.Auth); err != nil {
		log.Printf("IP 公网入口未开启，保留本机面板：%v", err)
	} else if ip != nil {
		srv.Handler = ip.handler(application.Router)
		go func() {
			if err := srv.Serve(ip); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("IP 公网入口已停止，保留本机面板：%v", err)
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		log.Print(formatServeStartupLog(settings))
		if serveErr := srv.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	if onReady != nil {
		onReady()
	}

	select {
	case serveErr := <-errCh:
		application.MarkShuttingDown()
		return serveErr
	case <-ctx.Done():
		log.Println("收到停机信号，正在进入排水阶段并优雅关闭...")
		application.MarkShuttingDown()
		// 系统服务管理器默认 15 秒强杀上限：HTTP 排水最多 4 秒，随后在 Close 中 5 秒内并行收敛训练/抢卡/后台协程，
		// 再执行 1.5 秒计量日志刷盘与隧道/数据库有序关闭，总耗时严格控制在 12 秒以内。
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownDrainTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				// 长连接（流式推理、实时事件）未在排水期内结束属于预期情况：强制断开后按正常停机退出，
				// 否则进程以非零状态退出，系统服务管理器会把每次计划内重启记为失败。
				log.Println("排水期内仍有长连接未结束，已强制断开剩余连接")
				_ = srv.Close()
				return nil
			}
			return err
		}
		return nil
	}
}

// formatServeStartupLog 构造启动摘要日志：连接外部 PostgreSQL 时脱敏打印目标地址，避免误报本地 SQLite 路径。
func formatServeStartupLog(settings core.Settings) string {
	dbLabel := settings.DBPath
	if strings.TrimSpace(settings.DatabaseURL) != "" {
		dbLabel = "PostgreSQL(" + db.MaskDSN(settings.DatabaseURL) + ")"
	}
	return fmt.Sprintf("服务已启动：http://%s（角色=%s，模式=%s，数据库=%s）",
		settings.ListenAddr(), settings.Role, settings.Mode, dbLabel)
}

// splitRoleWarnings 检测多角色拆分部署及外部 PostgreSQL 缺失 Redis 时的基础设施防呆缺口并产出醒目中文架构预警。
func splitRoleWarnings(settings core.Settings) []string {
	var warnings []string
	if settings.Role == "" || settings.Role == core.RoleAll {
		if db.IsPostgresURL(settings.DatabaseURL) && strings.TrimSpace(settings.RedisURL) == "" {
			warnings = append(warnings,
				"[架构预警] 当前已配置外部 PostgreSQL（COLAB_NEXUS_DATABASE_URL）但未配置 Redis（COLAB_NEXUS_REDIS_URL）；系统已自动按集群模式保护抢卡与训练多副本互斥，但配置缓存失效、熔断复位、隧道失效及跨副本实时取消仅限本进程生效，多实例共享 PostgreSQL 请同时配置 Redis",
			)
		}
		return warnings
	}
	if !db.IsPostgresURL(settings.DatabaseURL) {
		warnings = append(warnings, fmt.Sprintf(
			"[架构预警] 当前以拆分角色（%s）运行但未配置 PostgreSQL（COLAB_NEXUS_DATABASE_URL），SQLite 单文件库不支持多进程/跨主机共享写，生产拆分部署请改用外部 PostgreSQL",
			settings.Role,
		))
	}
	if strings.TrimSpace(settings.RedisURL) == "" {
		warnings = append(warnings, fmt.Sprintf(
			"[架构预警] 当前以拆分角色（%s）运行但未配置 Redis（COLAB_NEXUS_REDIS_URL），进程内事件总线与互斥锁无法跨进程同步（配置缓存失效、熔断复位、隧道失效、后台巡检锁与抢卡取消将仅限本进程生效）",
			settings.Role,
		))
	}
	return warnings
}

func runMigrateV1(args []string) error {
	return runMigrateV1WithStdin(args, os.Stdin)
}

func runMigrateV1WithStdin(args []string, stdin io.Reader) error {
	fs := flag.NewFlagSet("migrate-v1", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fromDir := fs.String("from", "", "一代数据目录路径（包含 nexus.db 与 vault/master.key）")
	v1MasterKey := fs.String("v1-master-key", "", "可选显式指定一代主密钥（留空自动读取源目录 vault/master.key）")
	v1MasterKeyStdin := fs.Bool("v1-master-key-stdin", false, "从标准输入读取一代主密钥（避免命令行参数暴露于进程表）")
	dryRun := fs.Bool("dry-run", false, "仅演练校验解密与行数，绝不在目标目录创建数据库或主密钥")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println("用法：colab-nexus migrate-v1 --from <一代数据目录> [--v1-master-key-stdin | --v1-master-key <密钥>] [--dry-run]")
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("migrate-v1 不支持多余的位置参数：%s", strings.Join(fs.Args(), " "))
	}
	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	cleanFrom := strings.TrimSpace(*fromDir)
	if cleanFrom == "" {
		return errors.New("必须通过 --from 指定一代数据目录")
	}
	masterKey := strings.TrimSpace(*v1MasterKey)
	if *v1MasterKeyStdin {
		if visited["v1-master-key"] {
			return errors.New("不能同时指定 --v1-master-key 与 --v1-master-key-stdin")
		}
		const maxMasterKeyStdinBytes = 4096
		rawKey, readErr := io.ReadAll(io.LimitReader(stdin, maxMasterKeyStdinBytes+1))
		if readErr != nil {
			return fmt.Errorf("从标准输入读取一代主密钥失败: %w", readErr)
		}
		defer clear(rawKey)
		if len(rawKey) > maxMasterKeyStdinBytes {
			return fmt.Errorf("标准输入的一代主密钥长度超过 %d 字节上限，请检查输入重定向", maxMasterKeyStdinBytes)
		}
		masterKey = strings.TrimSpace(string(rawKey))
		if masterKey == "" {
			return errors.New("标准输入未提供有效的一代主密钥")
		}
	} else if masterKey != "" {
		log.Println("提示：通过 --v1-master-key 命令行参数传入主密钥可能在进程表中可见，生产环境建议改用 --v1-master-key-stdin")
	}

	ctx := context.Background()
	// 无论是否传入 --dry-run，若一代源库存在未合并 WAL 或活跃 -shm（无法以 immutable=1 零落盘打开），
	// 在类 Unix 环境下必须先过跨用户属主护栏，严防以 root 演练/迁移在非特权源目录新建 root:root 属主的 -shm 文件。
	if srcAbs, absErr := filepath.Abs(cleanFrom); absErr == nil {
		srcDB := filepath.Join(srcAbs, "nexus.db")
		if _, statErr := os.Lstat(srcDB); statErr == nil && !db.CanOpenSQLiteReadOnlyImmutable(srcDB) {
			guardCmd := "migrate-v1"
			if *dryRun {
				guardCmd = "migrate-v1 --dry-run"
			}
			if err := guardCrossUserWriteOwnership(guardCmd, srcDB, srcDB+"-wal", srcDB+"-shm", srcAbs); err != nil {
				return err
			}
		}
	}
	var dstStore *db.Store
	var dstVault *core.Vault
	// 严格零写盘红线：--dry-run 演练绝不初始化目标库或主密钥；
	// 真实迁移先过属主护栏与零写盘源目录预检，确认源库与主密钥可解后再初始化目标库与保险箱，杜绝参数有误时污染目标目录。
	if !*dryRun {
		settings := core.LoadSettings()
		if err := settings.ValidateRuntime(); err != nil {
			return err
		}
		// 类 Unix 跨用户写盘属主护栏：阻断以 root 直接写入非特权服务账号的数据目录、保险箱或数据库文件。
		ownerTargets := []string{
			settings.DataDir,
			settings.VaultDir,
			filepath.Join(settings.VaultDir, "master.key"),
		}
		if strings.TrimSpace(settings.DatabaseURL) == "" {
			cleanDB := filepath.Clean(settings.DBPath)
			ownerTargets = append(ownerTargets, cleanDB, cleanDB+"-wal", cleanDB+"-shm", filepath.Dir(cleanDB))
		}
		if err := guardCrossUserWriteOwnership("migrate-v1", ownerTargets...); err != nil {
			return err
		}
		if preReport, preErr := migratev1.Run(ctx, nil, nil, migratev1.Options{
			SourceDataDir: cleanFrom,
			V1MasterKey:   masterKey,
			DryRun:        true,
		}); preErr != nil {
			if preReport != nil {
				pretty, _ := json.MarshalIndent(preReport, "", "  ")
				fmt.Println(string(pretty))
			}
			return preErr
		}
		store, err := db.OpenAuto(ctx, settings.DBPath, settings.DatabaseURL)
		if err != nil {
			return err
		}
		defer func() {
			_ = store.Close()
		}()
		vault, err := core.OpenVault(settings.VaultDir, settings.MasterKeyEnv)
		if err != nil {
			return err
		}
		dstStore = store
		dstVault = vault
	}

	report, err := migratev1.Run(ctx, dstStore, dstVault, migratev1.Options{
		SourceDataDir: cleanFrom,
		V1MasterKey:   masterKey,
		DryRun:        *dryRun,
	})
	if report != nil {
		pretty, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(pretty))
	}
	if err != nil {
		return err
	}
	if !report.IntegrityOK {
		return errors.New("迁移行数完整性校验未通过")
	}
	return nil
}

// writeFileAtomic 将内容经同目录临时文件落盘、同步并原子重命名，避免中断留下半截文件。
func writeFileAtomic(targetPath string, content []byte, perm os.FileMode) error {
	if info, err := os.Lstat(targetPath); err == nil && info.IsDir() {
		return fmt.Errorf("原子写入目标 %s 已存在且为目录", targetPath)
	}
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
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
	if _, err := tmp.Write(content); err != nil {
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
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		if dirFile, openErr := os.Open(dir); openErr == nil {
			_ = dirFile.Sync()
			_ = dirFile.Close()
		}
	}
	return nil
}

func runExportOpenAPI(args []string) error {
	fs := flag.NewFlagSet("openapi", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	outPath := fs.String("out", "web/src/shared/api/openapi.json", "导出 OpenAPI 3.1 契约文件路径")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println("用法：colab-nexus openapi [--out web/src/shared/api/openapi.json]")
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("openapi 不支持多余的位置参数：%s", strings.Join(fs.Args(), " "))
	}
	cleanOut := strings.TrimSpace(*outPath)
	if cleanOut == "" {
		return errors.New("必须通过 --out 指定有效的导出文件路径")
	}

	application := app.NewOpenAPIOnly()
	data, err := application.ExportOpenAPIJSON()
	if err != nil {
		return err
	}
	payload := append(data, '\n')
	if err := writeFileAtomic(cleanOut, payload, 0o644); err != nil {
		return err
	}
	log.Printf("已导出最新 OpenAPI 3.1 接口契约至 %s（%d 字节）", cleanOut, len(payload))
	return nil
}

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	usage := func() {
		fmt.Println("用法：colab-nexus doctor")
		fmt.Println("只读体检当前环境变量、原生代理核编译能力与数据库初始化状态（严禁新建库或写盘）。")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage()
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("doctor 不支持多余的位置参数：%s", strings.Join(fs.Args(), " "))
	}

	settings := core.LoadSettings()
	if err := settings.ValidateRuntime(); err != nil {
		return fmt.Errorf("运行配置校验未通过: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	buildInfo := proxycore.CurrentBuildInfo()
	fmt.Printf("版本：%s\n角色：%s\n模式：%s\n数据目录：%s\n原生代理核：%s %s（QUIC/Hy2=%v，uTLS/Reality=%v）\n",
		core.Version, settings.Role, settings.Mode, settings.DataDir,
		buildInfo.EngineName, buildInfo.EngineVersion, buildInfo.QUICEnabled, buildInfo.UTLSEnabled)

	// 只读检查主密钥文件状态与权限（绝不新建目录或文件）。
	masterKeyPath := filepath.Join(settings.VaultDir, "master.key")
	if strings.TrimSpace(settings.MasterKeyEnv) != "" {
		fmt.Println("保险箱主密钥：已通过环境变量提供")
	} else if mkInfo, mkErr := os.Lstat(masterKeyPath); mkErr == nil {
		if mkInfo.Mode()&os.ModeSymlink != 0 {
			fmt.Printf("保险箱主密钥：%s（告警：为符号链接，建议改为常规只读文件 0600）\n", masterKeyPath)
		} else if runtime.GOOS != "windows" && mkInfo.Mode().Perm()&0o077 != 0 {
			fmt.Printf("保险箱主密钥：%s（告警：权限 %04o 过宽，建议执行 chmod 600）\n", masterKeyPath, mkInfo.Mode().Perm())
		} else {
			fmt.Printf("保险箱主密钥：%s（存在且权限合规）\n", masterKeyPath)
		}
	} else if os.IsNotExist(mkErr) {
		fmt.Printf("保险箱主密钥：%s（尚未生成，首次运行 serve 时自动初始化）\n", masterKeyPath)
	} else {
		fmt.Printf("保险箱主密钥：%s（无法只读检查：%v）\n", masterKeyPath, mkErr)
	}

	// 严守零写盘只读原则：绝不调用 app.New，不建目录、不建库、不生成主密钥。
	if strings.TrimSpace(settings.DatabaseURL) != "" {
		store, err := db.OpenExisting(ctx, "", settings.DatabaseURL, true)
		if err != nil {
			fmt.Printf("数据库：PostgreSQL（未初始化或不可连接：%v）\n", err)
			return fmt.Errorf("PostgreSQL 连通性或初始化检查失败: %w", err)
		}
		defer store.Close()
		initialized, activeSessions, chkErr := auth.CheckAdminRecovery(ctx, store)
		if chkErr != nil {
			return fmt.Errorf("只读检查 PostgreSQL 状态失败: %w", chkErr)
		}
		fmt.Printf("数据库：PostgreSQL（方言：%s，只读探针正常）\n管理员初始化：%v（活跃会话：%d）\n",
			store.Dialect, initialized, activeSessions)
		return nil
	}

	info, statErr := os.Stat(settings.DBPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			// 保留既定零写盘契约：全新空数据目录尚未建库时提示未初始化并返回退出码 0。
			fmt.Printf("数据库：%s（未初始化：文件尚不存在，请先运行 colab-nexus serve 完成首次初始化）\n", settings.DBPath)
			return nil
		}
		fmt.Printf("数据库：%s（无法访问：%v）\n", settings.DBPath, statErr)
		return fmt.Errorf("无法访问数据库文件 %s: %w", settings.DBPath, statErr)
	}
	if !info.Mode().IsRegular() {
		fmt.Printf("数据库：%s（目标不是常规文件）\n", settings.DBPath)
		return fmt.Errorf("数据库路径 %s 不是常规文件", settings.DBPath)
	}

	if db.SQLiteHasUnmergedWALWithoutSHM(settings.DBPath) {
		cleanDB := filepath.Clean(settings.DBPath)
		if err := guardCrossUserWriteOwnership("doctor", cleanDB, cleanDB+"-wal", filepath.Dir(cleanDB)); err != nil {
			return err
		}
	}

	store, err := db.OpenExisting(ctx, settings.DBPath, "", true)
	if err != nil {
		fmt.Printf("数据库：%s（未完成二代基线初始化或权限不足：%v）\n", settings.DBPath, err)
		return fmt.Errorf("检查已有数据库失败: %w", err)
	}
	defer store.Close()

	initialized, activeSessions, err := auth.CheckAdminRecovery(ctx, store)
	if err != nil {
		return fmt.Errorf("只读检查数据库初始化状态失败: %w", err)
	}
	fmt.Printf("数据库：%s（方言：%s，只读探针正常）\n管理员初始化：%v（活跃会话：%d）\n",
		settings.DBPath, store.Dialect, initialized, activeSessions)
	return nil
}
