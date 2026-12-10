package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func runCLILogin(args []string) (result error) {
	fs := flag.NewFlagSet("cli-login", flag.ContinueOnError)
	id := fs.String("environment", "", "网页创建的 Colab CLI 环境编号")
	if err := fs.Parse(args); err != nil || *id == "" || fs.NArg() != 0 {
		return errors.New("请复制账号页提供的 cli-login --environment 命令")
	}
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("请在服务器的交互终端或 ssh -t 会话中运行 CLI 登录")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	settings := core.LoadSettings()
	store, err := db.OpenExisting(ctx, settings.DBPath, settings.DatabaseURL, false)
	if err != nil {
		return errors.New("无法读取控制台数据库，请从服务的安装目录运行本命令")
	}
	defer store.Close()
	dir, finish, err := accounts.BeginCLIProfileLogin(ctx, store, settings.DataDir, *id)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, finish()) }()
	cli, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), dir)
	if err != nil {
		return err
	}
	if err := cli.InteractiveWhoAmI(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil {
		return err
	}
	fmt.Println("已完成官方 Colab CLI 登录。请回到算力台确认添加账号。")
	return nil
}
