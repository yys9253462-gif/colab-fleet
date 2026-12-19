package colab

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const loginPipeChildEnv = "NEXUS_TEST_LOGIN_PIPE_CHILD"

func waitLoginFixtureFile(dir, name string, limit time.Duration) bool {
	end := time.Now().Add(limit)
	for time.Now().Before(end) {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// 由测试程序以 whoami 夹具模式调用，所有路径都在独立的测试 profile 中。
func runInheritedLoginFixture(dir, mode string) int {
	if os.Getenv(loginPipeChildEnv) == "1" {
		if err := os.WriteFile(filepath.Join(dir, "pipe-child-ready"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			return 2
		}
		waitLoginFixtureFile(dir, "release-pipe-child", 12*time.Second)
		_ = os.Stdout.Close()
		_ = os.Stderr.Close()
		if err := os.WriteFile(filepath.Join(dir, "pipe-child-finished"), nil, 0600); err != nil {
			return 2
		}
		return 0
	}
	exe, err := os.Executable()
	if err != nil {
		return 2
	}
	helper := exec.Command(exe, os.Args[1:]...)
	helper.Dir = dir
	helper.Env = append(os.Environ(), loginPipeChildEnv+"=1")
	helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
	if err := helper.Start(); err != nil {
		return 2
	}
	if err := helper.Process.Release(); err != nil {
		return 2
	}
	if !waitLoginFixtureFile(dir, "pipe-child-ready", 3*time.Second) {
		return 2
	}

	if mode != "pipe-cached" {
		fmt.Fprintln(os.Stderr, fixtureOfficialAuthURL)
		fmt.Fprint(os.Stderr, "Enter the authorization code: ")
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			return 3
		}
	}
	if mode == "pipe-cancel" {
		if err := os.WriteFile(filepath.Join(dir, "pipe-parent-result"), nil, 0600); err != nil {
			return 2
		}
		waitLoginFixtureFile(dir, "release-pipe-child", 12*time.Second)
		return 3
	}
	// 身份在多个管道块的末尾；等待父进程退出时不能丢掉已写入的最后一段输出。
	fmt.Fprint(os.Stdout, strings.Repeat("fixture status\n", 2048))
	fmt.Fprintln(os.Stdout, "Email: fixture-result@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email "+GoogleColabScope)
	if mode == "pipe-rejected" {
		fmt.Fprintln(os.Stderr, "invalid_grant")
	}
	if err := os.WriteFile(filepath.Join(dir, "pipe-parent-result"), nil, 0600); err != nil {
		return 2
	}
	if mode == "pipe-rejected" {
		return 1
	}
	return 0
}

func TestCLILoginReceiptWithInheritedOutput(t *testing.T) {
	for _, kind := range []string{"cached", "success", "rejected", "cancel", "close"} {
		t.Run(kind, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			writeCLIState(t, p, "web-login", "pipe-"+kind)
			release := func() {
				if err := os.WriteFile(filepath.Join(p.home, "release-pipe-child"), nil, 0600); err != nil {
					t.Error("无法通知合成助手退出")
				}
			}
			t.Cleanup(func() {
				release()
				raw, err := os.ReadFile(filepath.Join(p.home, "pipe-child-ready"))
				if err != nil {
					return
				}
				// Windows Job Object 与 Linux Setpgid 会在父进程结束时主动回收孙进程树；
				// 若孙进程已被进程树回收终止则无需再等待其主动落盘 pipe-child-finished。
				if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
					end := time.Now().Add(time.Second)
					for time.Now().Before(end) {
						if !isTestPIDAlive(pid) {
							return
						}
						if _, fErr := os.Stat(filepath.Join(p.home, "pipe-child-finished")); fErr == nil {
							return
						}
						time.Sleep(20 * time.Millisecond)
					}
				}
				if !waitLoginFixtureFile(p.home, "pipe-child-finished", 4*time.Second) {
					t.Error("合成助手未确认关闭继承的输出并退出")
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
			defer cancel()
			submitCtx, stopSubmit := context.WithCancel(ctx)
			defer stopSubmit()
			type result struct {
				id     CLIIdentity
				err    error
				closed bool
			}
			done := make(chan result, 1)
			var session *CLILoginSession
			if kind == "cached" {
				go func() {
					s, err := p.StartWebLogin(ctx, 15*time.Second)
					if err != nil {
						done <- result{err: err}
						return
					}
					id, cached := s.AlreadyAuthorized()
					_ = s.Close()
					done <- result{id: id, closed: cached}
				}()
			} else {
				s, err := p.StartWebLogin(ctx, 15*time.Second)
				if err != nil {
					t.Fatal("合成登录没有进入交互阶段")
				}
				session = s
				defer s.Close()
				go func() {
					if kind == "close" {
						done <- result{err: s.Close()}
						return
					}
					id, err := s.SubmitCode(submitCtx, "fixture-input-only")
					done <- result{id: id, err: err}
				}()
			}
			if kind != "close" && !waitLoginFixtureFile(p.home, "pipe-parent-result", 4*time.Second) {
				release()
				t.Fatal("合成父进程未准备回执")
			}
			if kind == "cancel" {
				stopSubmit()
			}
			var r result
			select {
			case r = <-done:
			case <-time.After(3500 * time.Millisecond):
				t.Errorf("父进程回执或关闭被继承的输出管道阻塞超过 3.5 秒")
				release()
				select {
				case r = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("释放合成助手后登录仍未结束")
				}
			}
			switch kind {
			case "cached", "success":
				if r.err != nil || r.id.Email != "fixture-result@example.invalid" || (kind == "cached" && !r.closed) {
					t.Error("未保留合成父进程的完整成功身份")
				}
			case "rejected":
				if !errors.Is(r.err, ErrCLILoginInvalidCode) || r.id.Email != "" {
					t.Error("非零退出的父进程不能被标准输出中的身份误判为成功")
				}
			case "cancel":
				if !errors.Is(r.err, context.Canceled) {
					t.Error("取消请求未保留原取消原因")
				}
			case "close":
				if r.err != nil {
					t.Error("主动关闭失败")
				}
			}
			if session != nil {
				select {
				case <-session.Done():
				default:
					t.Error("操作已返回但会话退出通知未送达")
				}
				if session.Alive() {
					t.Error("合成登录已经结束却仍报告活跃")
				}
			}
			// lock 操作与同一 profile 的普通命令使用同一把环境文件锁。
			lockCtx, stopLock := context.WithTimeout(ctx, time.Second)
			defer stopLock()
			unlock, err := p.lock(lockCtx)
			if err != nil {
				t.Fatal("父进程结束后不能再次使用隔离环境")
			}
			unlock()
		})
	}
}
