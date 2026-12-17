package colab

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const s55SlowExitChildEnv = "NEXUS_S55_SLOW_EXIT_CHILD"

// runS55CLIFixture 仅在 CLI 子进程替身中运行，集中承接 S55 colab 组回归测试场景。
func runS55CLIFixture(dir, mode string, args []string) (int, bool) {
	if len(args) < 3 {
		return 0, false
	}
	verb := args[2]
	switch mode {
	case "s55-m1501-slow-close":
		if verb != "whoami" {
			return 0, false
		}
		if os.Getenv(s55SlowExitChildEnv) == "1" {
			_ = os.WriteFile(filepath.Join(dir, "s55-child-ready"), []byte("1"), 0600)
			waitLoginFixtureFile(dir, "s55-release-child", 10*time.Second)
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
			_ = os.WriteFile(filepath.Join(dir, "s55-child-done"), []byte("1"), 0600)
			return 0, true
		}
		exe, err := os.Executable()
		if err != nil {
			return 2, true
		}
		helper := exec.Command(exe, os.Args[1:]...)
		helper.Dir = dir
		helper.Env = append(os.Environ(), s55SlowExitChildEnv+"=1")
		helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
		if err := helper.Start(); err != nil {
			return 2, true
		}
		if err := helper.Process.Release(); err != nil {
			return 2, true
		}
		if !waitLoginFixtureFile(dir, "s55-child-ready", 4*time.Second) {
			return 2, true
		}
		fmt.Fprintln(os.Stderr, fixtureOfficialAuthURL)
		fmt.Fprint(os.Stderr, "Enter the authorization code: ")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		_ = os.WriteFile(filepath.Join(dir, "s55-code-received"), []byte("1"), 0600)
		waitLoginFixtureFile(dir, "s55-release-parent", 10*time.Second)
		return 1, true
	case "s55-m0904-http403", "s55-m0904-http502":
		if verb != "sessions" {
			return 0, false
		}
		rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
		if rawProxy == "" {
			fmt.Fprintln(os.Stderr, "missing proxy")
			return 1, true
		}
		pu, err := url.Parse(rawProxy)
		if err != nil || pu.User == nil {
			fmt.Fprintln(os.Stderr, "bad proxy")
			return 1, true
		}
		conn, err := net.DialTimeout("tcp", pu.Host, 3*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, "HTTP 502 Bad Gateway")
			return 1, true
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		pw, _ := pu.User.Password()
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
		target := "colab.research.google.com:443"
		if mode == "s55-m0904-http403" {
			target = "blocked.example.invalid:443"
		}
		_, _ = io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\nProxy-Authorization: "+auth+"\r\n\r\n")
		line, _ := bufio.NewReader(conn).ReadString('\n')
		// 模拟明文代理或截断报错输出：不含 ProxyError/Tunnel connection failed 关键字，仅暴露 HTTP 403/502。
		if strings.Contains(line, "403") {
			fmt.Fprintln(os.Stderr, "HTTP 403 Forbidden")
			return 1, true
		}
		if strings.Contains(line, "502") {
			fmt.Fprintln(os.Stderr, "HTTP 502 Bad Gateway")
			return 1, true
		}
		fmt.Println("[colab] No active sessions found on server.")
		return 0, true
	case "s55-m0905-bridge-isolation":
		// 模拟 stopOnRouteLocked 场景：
		// 1) 首次 sessions 返回待停目标会话；
		// 2) stop 命令经 HTTPS_PROXY 先触发一次上游拨号瞬断（往该桥写入 lastDialErr），模拟子进程内部重试后成功退出并移除会话；
		// 3) 随后 verifyStoppedOnRouteLocked 的 sessions 正常返回空清单，而 usage 遇非代理内部解析错误退出码 1（不触达失败代理）。
		// 记录每条子进程收到的 HTTPS_PROXY，验证 stop 与 usage 各自启停独立短命代理桥。
		if rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY")); rawProxy != "" {
			if f, err := os.OpenFile(filepath.Join(dir, "s55-m0905-proxies"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
				fmt.Fprintf(f, "%s=%s\n", verb, rawProxy)
				_ = f.Close()
			}
		}
		switch verb {
		case "sessions":
			if _, err := os.Stat(filepath.Join(dir, "s55-m0905-stopped")); err == nil {
				fmt.Println("[colab] No active sessions found on server.")
			} else {
				fmt.Println("[late-m0905] ep-late-m0905 | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			}
			return 0, true
		case "stop":
			rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
			if pu, err := url.Parse(rawProxy); err == nil && pu.User != nil {
				if conn, dErr := net.DialTimeout("tcp", pu.Host, 3*time.Second); dErr == nil {
					_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
					pw, _ := pu.User.Password()
					auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
					_, _ = io.WriteString(conn, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
					_, _ = bufio.NewReader(conn).ReadString('\n')
					_ = conn.Close()
				}
			}
			_ = os.WriteFile(filepath.Join(dir, "s55-m0905-stopped"), []byte("1"), 0600)
			return 0, true
		case "usage":
			// 模拟非代理失败（不经代理故障，纯 CLI 输出异常）。
			fmt.Fprintln(os.Stderr, "ValueError: unexpected usage payload format")
			return 1, true
		}
	case "s55-m0801-late-stop-proxy-fail":
		// 模拟迟到卡清理阶段：whoami/sessions/usage 均正常，但 stop -s 走代理遇懒握手非典型报错（不命中 ProxyError 关键字）。
		// 若存在 s55-m0801-wait-peers 标记，则在 stop 前等同伴加入批组后再失败。
		switch verb {
		case "whoami":
			fmt.Println("Email: fixture@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
			return 0, true
		case "sessions":
			fmt.Println("[late-m0801] ep-late-m0801 | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			return 0, true
		case "usage":
			fmt.Println("Current balance: 20.00 compute units\nUsage rate: 1.96/hr\nActive assignments: 1")
			return 0, true
		case "stop":
			if _, err := os.Stat(filepath.Join(dir, "s55-m0801-wait-peers")); err == nil {
				end := time.Now().Add(8 * time.Second)
				for time.Now().Before(end) {
					if _, err := os.Stat(filepath.Join(dir, "s55-m0801-peers-joined")); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
			if pu, err := url.Parse(rawProxy); err == nil && pu.User != nil {
				if conn, dErr := net.DialTimeout("tcp", pu.Host, 3*time.Second); dErr == nil {
					_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
					pw, _ := pu.User.Password()
					auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
					_, _ = io.WriteString(conn, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
					br := bufio.NewReader(conn)
					status, _ := br.ReadString('\n')
					if strings.Contains(status, "200") {
						for {
							l, e := br.ReadString('\n')
							if e != nil || l == "\r\n" || l == "\n" {
								break
							}
						}
						_, _ = io.WriteString(conn, "STOP_REQ\n")
						_, _ = br.ReadString('\n')
					}
					_ = conn.Close()
				}
			}
			// 故意输出非典型报错，依赖代理桥关桥回读 wrapCLIProxyBridgeError 识别为 ErrCLIProxyFailed。
			fmt.Fprintln(os.Stderr, "RuntimeError: opaque stop stream failure")
			return 1, true
		}
	case "s55-m0701-claimed-collision":
		switch verb {
		case "sessions":
			if _, err := os.Stat(filepath.Join(dir, "s55-m0701-win-done")); err == nil {
				fmt.Println("[s55-win] ep-s55-win | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			} else {
				fmt.Println("[colab] No active sessions found on server.")
			}
			return 0, true
		case "usage":
			if _, err := os.Stat(filepath.Join(dir, "s55-m0701-win-done")); err == nil {
				fmt.Println("Current balance: 15.20 compute units\nUsage rate: 12.35/hr\nActive assignments: 1")
			} else {
				fmt.Println("Current balance: 15.20 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			}
			return 0, true
		case "new":
			name := args[4]
			_ = os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600)
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			switch name {
			case "s55-win":
				body := `{"s55-win":{"name":"s55-win","endpoint":"ep-s55-win","accelerator":"G4"}}`
				if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0600); err != nil {
					return 2, true
				}
				_ = os.WriteFile(filepath.Join(dir, "s55-m0701-win-done"), []byte("1"), 0600)
				return 0, true
			case "s55-nocap":
				fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
				return 1, true
			case "s55-conflict":
				fmt.Fprintln(os.Stderr, "RuntimeError: transient conflict exit")
				return 1, true
			}
		}
	}
	return 0, false
}
