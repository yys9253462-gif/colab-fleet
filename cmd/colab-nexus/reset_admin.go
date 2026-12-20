package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const resetUsage = "用法：reset-admin-password (--check | --password-stdin) [--db-path /绝对路径/nexus_v2.db]"

// 以下系统探测函数可由同包单元测试替换，用于离线验证类 Unix 下 root 跨用户写盘属主护栏行为。
var (
	currentEUIDFunc   = os.Geteuid
	pathOwnerUIDFunc  = lookupPathOwnerUID
	lookupUserNameFn  = lookupUnixUsername
	enforceOwnerGuard = runtime.GOOS != "windows"
)

func extractFileInfoUID(info os.FileInfo) int {
	sys := info.Sys()
	if sys == nil {
		return -1
	}
	v := reflect.ValueOf(sys)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return -1
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return -1
	}
	uidField := v.FieldByName("Uid")
	if !uidField.IsValid() {
		return -1
	}
	switch uidField.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int(uidField.Uint())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int(uidField.Int())
	default:
		return -1
	}
}

func lookupPathOwnerUID(path string) (int, bool, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	luid := extractFileInfoUID(linfo)
	if luid > 0 {
		return luid, true, nil
	}
	// 遇符号链接必须进一步解析最终目标属主，防止 root 属主软链指向非 root 服务账号目录/数据库绕过跨用户护栏。
	if linfo.Mode()&os.ModeSymlink != 0 {
		tinfo, statErr := os.Stat(path)
		if statErr == nil {
			return extractFileInfoUID(tinfo), true, nil
		}
		if !os.IsNotExist(statErr) {
			return 0, false, statErr
		}
		// 悬空软链：顺查解析目标所在父目录属主。
		if target, readErr := os.Readlink(path); readErr == nil && strings.TrimSpace(target) != "" {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(path), target)
			}
			if pinfo, pErr := os.Stat(filepath.Dir(target)); pErr == nil {
				return extractFileInfoUID(pinfo), true, nil
			}
		}
	}
	return luid, true, nil
}

func lookupUnixUsername(uid int) string {
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil && strings.TrimSpace(u.Username) != "" {
		return strings.TrimSpace(u.Username)
	}
	return fmt.Sprintf("uid:%d", uid)
}

// guardCrossUserWriteOwnership 在类 Unix 环境下拦截以 root 身份直接写入非 root 属主数据库或凭据目录的高危误操作，
// 防止新生成的 -wal/-shm 或 CLI 凭据/锁文件变为 root:root 导致低权限托管服务彻底失写。
func guardCrossUserWriteOwnership(cmdName string, paths ...string) error {
	if !enforceOwnerGuard {
		return nil
	}
	if currentEUIDFunc() != 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		clean = filepath.Clean(clean)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		uid, exists, err := pathOwnerUIDFunc(clean)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("安全拦截：无法确认 %s 目标路径 %q 的文件属主（已按 fail-closed 策略中止）: %w", cmdName, clean, err)
		}
		if !exists || uid <= 0 {
			continue
		}
		owner := lookupUserNameFn(uid)
		return fmt.Errorf(
			"安全拦截：当前以 root 身份执行 %s，但目标路径 %q 属于非特权服务账号 %s；直接写入会将数据库日志或凭据属主改为 root 导致服务失写。请改用服务账号执行（例如：sudo -u %s ...）",
			cmdName, clean, owner, owner,
		)
	}
	return nil
}

func runResetAdmin(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("reset-admin-password", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Never echo an argument accidentally supplied as a password.
	check := fs.Bool("check", false, "")
	passwordStdin := fs.Bool("password-stdin", false, "")
	explicitPath := fs.String("db-path", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(out, resetUsage)
			return nil
		}
		return errors.New(resetUsage)
	}
	if fs.NArg() != 0 || *check == *passwordStdin {
		return errors.New(resetUsage)
	}
	databaseURL := strings.TrimSpace(os.Getenv("COLAB_NEXUS_DATABASE_URL"))
	path := strings.TrimSpace(*explicitPath)
	envDBPath := strings.TrimSpace(os.Getenv("COLAB_NEXUS_DB_PATH"))
	if (path != "" || envDBPath != "") && databaseURL != "" {
		return errors.New("同时指定了 SQLite 文件和 PostgreSQL 配置，请只选一个目标数据库")
	}
	if databaseURL == "" {
		if path == "" {
			path = envDBPath
		}
		if path == "" {
			if dataDir := strings.TrimSpace(os.Getenv("COLAB_NEXUS_DATA_DIR")); dataDir != "" {
				path = filepath.Join(dataDir, "nexus_v2.db")
			}
		}
		if !filepath.IsAbs(path) {
			return errors.New("请明确指定已部署二代数据库的绝对路径，或提供服务使用的 COLAB_NEXUS_DATABASE_URL")
		}
	}
	if *passwordStdin {
		if file, ok := in.(*os.File); ok {
			info, err := file.Stat()
			if err != nil || info.Mode()&os.ModeCharDevice != 0 {
				return errors.New("请通过专用管道或受保护的输入文件传入新口令，不能直接在此终端输入")
			}
		}
		if databaseURL == "" {
			cleanDB := filepath.Clean(path)
			if err := guardCrossUserWriteOwnership(
				"reset-admin-password",
				cleanDB, cleanDB+"-wal", cleanDB+"-shm", filepath.Dir(cleanDB),
			); err != nil {
				return err
			}
		}
	}
	if *check && databaseURL == "" && db.SQLiteHasUnmergedWALWithoutSHM(path) {
		cleanDB := filepath.Clean(path)
		if err := guardCrossUserWriteOwnership(
			"reset-admin-password --check",
			cleanDB, cleanDB+"-wal", filepath.Dir(cleanDB),
		); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	store, err := db.OpenExisting(ctx, path, databaseURL, *check)
	if err != nil {
		return errors.New("无法打开已有的二代数据库，请核对目标、应用架构和数据库访问权限")
	}
	defer store.Close()

	kind := "PostgreSQL"
	if databaseURL == "" {
		kind = "SQLite " + filepath.Clean(path)
	} else {
		var databaseName string
		if err := store.SQL.QueryRowContext(ctx, "SELECT current_database()").Scan(&databaseName); err != nil {
			return errors.New("无法确认 PostgreSQL 目标数据库")
		}
		kind = fmt.Sprintf("PostgreSQL %q", databaseName)
	}
	if *check {
		initialized, sessions, err := auth.CheckAdminRecovery(ctx, store)
		if err != nil {
			return errors.New("读取管理员恢复状态失败，请核对目标数据库与表权限")
		}
		_, err = fmt.Fprintf(out, "数据库：%s\n管理员已初始化：%t\n待撤销的有效会话：%d\n", kind, initialized, sessions)
		return err
	}
	// A 128-codepoint UTF-8 password can use at most 512 bytes, plus CRLF.
	raw, err := io.ReadAll(io.LimitReader(in, 515))
	if err != nil {
		return errors.New("无法读取专用输入")
	}
	defer clear(raw)
	if len(raw) > 514 {
		return auth.ErrRecoveryPassword
	}
	password := string(raw)
	if strings.HasSuffix(password, "\n") {
		password = strings.TrimSuffix(strings.TrimSuffix(password, "\n"), "\r")
	}
	sessions, err := auth.RecoverAdminPassword(ctx, store, password)
	if errors.Is(err, auth.ErrNotInitialized) || errors.Is(err, auth.ErrRecoveryPassword) {
		return err
	}
	if err != nil {
		return errors.New("恢复事务执行失败，请核对数据库连接、写权限和审计表状态")
	}
	if databaseURL == "" {
		_, err = fmt.Fprintf(out, "数据库：%s\n管理员口令已更新，已撤销 %d 个有效会话。单机模式如先前触发防爆破锁定，后台检测到口令变更将自动解除（或重启服务后立即可用），请通过网页登录。\n", kind, sessions)
		return err
	}
	_, err = fmt.Fprintf(out, "数据库：%s\n管理员口令已更新，已撤销 %d 个有效会话。请通过网页登录。\n", kind, sessions)
	return err
}
