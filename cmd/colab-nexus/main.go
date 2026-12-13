// 星穹算力台二代（colab-nexus-v2）单二进制命令行主入口。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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

可用子命令（共 8 项）：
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

func resolveServeSettings(args []string) (core.Settings, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	hostFlag := fs.String("host", "", "覆盖服务监听主机地址")
	portFlag := fs.Int("port", 0, "覆盖服务监听端口")
	roleFlag := fs.String("role", "", "覆盖进程角色（all/control/gateway/worker）")
	if err := fs.Parse(args); err != nil {
		return core.Settings{}, err
	}

	settings := core.LoadSettings()
	if *hostFlag != "" {
		settings.Host = *hostFlag
	}
	if *portFlag < 0 || *portFlag > 65535 {
		return core.Settings{}, errors.New("端口必须在 1 至 65535 之间")
	}
	if *portFlag > 0 {
		settings.Port = *portFlag
	}
	if *roleFlag != "" {
		switch role := core.ProcessRole(*roleFlag); role {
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
	defer listener.Close()
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	application, err := app.New(ctx, settings)
	if err != nil {
		return fmt.Errorf("应用初始化失败: %w", err)
	}
	defer func() {
		_ = application.Close()
	}()
	application.StartWorkers(ctx)

	srv := &http.Server{
		Addr:              settings.ListenAddr(),
		Handler:           application.Router,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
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

// splitRoleWarnings 检测多角色拆分部署（role != all）时的基础设施防呆缺口并产出醒目中文架构预警。
func splitRoleWarnings(settings core.Settings) []string {
	if settings.Role == "" || settings.Role == core.RoleAll {
		return nil
	}
	var warnings []string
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
	fs := flag.NewFlagSet("migrate-v1", flag.ContinueOnError)
	fromDir := fs.String("from", "", "一代数据目录路径（包含 nexus.db 与 vault/master.key）")
	v1MasterKey := fs.String("v1-master-key", "", "可选显式指定一代主密钥（留空自动读取源目录 vault/master.key）")
	dryRun := fs.Bool("dry-run", false, "仅演练校验解密与行数，绝不在目标目录创建数据库或主密钥")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *fromDir == "" {
		return errors.New("必须通过 --from 指定一代数据目录")
	}

	ctx := context.Background()
	var dstStore *db.Store
	var dstVault *core.Vault
	// 严格零写盘红线：--dry-run 演练绝不调用 app.New，避免在空目录创建 nexus_v2.db 或 vault/master.key。
	if !*dryRun {
		settings := core.LoadSettings()
		application, err := app.New(ctx, settings)
		if err != nil {
			return err
		}
		defer func() {
			_ = application.Close()
		}()
		dstStore = application.Store
		dstVault = application.Vault
	}

	report, err := migratev1.Run(ctx, dstStore, dstVault, migratev1.Options{
		SourceDataDir: *fromDir,
		V1MasterKey:   *v1MasterKey,
		DryRun:        *dryRun,
	})
	if err != nil {
		return err
	}

	pretty, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(pretty))
	if !report.IntegrityOK {
		return errors.New("迁移行数完整性校验未通过")
	}
	return nil
}

func runExportOpenAPI(args []string) error {
	fs := flag.NewFlagSet("openapi", flag.ContinueOnError)
	outPath := fs.String("out", "web/src/shared/api/openapi.json", "导出 OpenAPI 3.1 契约文件路径")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	application := app.NewOpenAPIOnly()
	data, err := application.ExportOpenAPIJSON()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(*outPath, append(data, '\n'), 0o644); err != nil {
		return err
	}
	log.Printf("已导出最新 OpenAPI 3.1 接口契约至 %s（%d 字节）", *outPath, len(data))
	return nil
}

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	fs.Usage = func() {
		fmt.Println("用法：colab-nexus doctor")
		fmt.Println("只读体检当前环境变量、原生代理核编译能力与数据库初始化状态（严禁新建库或写盘）。")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	settings := core.LoadSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	buildInfo := proxycore.CurrentBuildInfo()
	fmt.Printf("版本：%s\n角色：%s\n模式：%s\n数据目录：%s\n原生代理核：%s %s（QUIC/Hy2=%v，uTLS/Reality=%v）\n",
		core.Version, settings.Role, settings.Mode, settings.DataDir,
		buildInfo.EngineName, buildInfo.EngineVersion, buildInfo.QUICEnabled, buildInfo.UTLSEnabled)

	// 严守零写盘只读原则：绝不调用 app.New，不建目录、不建库、不生成主密钥。
	if settings.DatabaseURL != "" {
		store, err := db.OpenExisting(ctx, "", settings.DatabaseURL, true)
		if err != nil {
			fmt.Printf("数据库：PostgreSQL（未初始化或不可连接：%v）\n", err)
			return nil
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

	if info, statErr := os.Stat(settings.DBPath); statErr != nil || !info.Mode().IsRegular() {
		fmt.Printf("数据库：%s（未初始化：文件尚不存在，请先运行 colab-nexus serve 完成首次初始化）\n", settings.DBPath)
		return nil
	}

	store, err := db.OpenExisting(ctx, settings.DBPath, "", true)
	if err != nil {
		fmt.Printf("数据库：%s（未完成二代基线初始化或权限不足：%v）\n", settings.DBPath, err)
		return nil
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
