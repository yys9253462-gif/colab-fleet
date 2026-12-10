package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const resetUsage = "用法：reset-admin-password (--check | --password-stdin) [--db-path /绝对路径/nexus_v2.db]"

func runResetAdmin(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("reset-admin-password", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Never echo an argument accidentally supplied as a password.
	check := fs.Bool("check", false, "")
	passwordStdin := fs.Bool("password-stdin", false, "")
	explicitPath := fs.String("db-path", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *check == *passwordStdin {
		return errors.New(resetUsage)
	}
	databaseURL := strings.TrimSpace(os.Getenv("COLAB_NEXUS_DATABASE_URL"))
	path := *explicitPath
	if path != "" && databaseURL != "" {
		return errors.New("同时指定了 SQLite 文件和 PostgreSQL 配置，请只选一个目标数据库")
	}
	if databaseURL == "" {
		if path == "" {
			path = os.Getenv("COLAB_NEXUS_DB_PATH")
		}
		if path == "" && os.Getenv("COLAB_NEXUS_DATA_DIR") != "" {
			path = filepath.Join(os.Getenv("COLAB_NEXUS_DATA_DIR"), "nexus_v2.db")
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
	_, err = fmt.Fprintf(out, "数据库：%s\n管理员口令已更新，已撤销 %d 个有效会话。请通过网页登录。\n", kind, sessions)
	return err
}
