package colab

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const s54DrivePipeChildEnv = "NEXUS_S54_DRIVE_PIPE_CHILD"

// runS54ColabNetFixture 供本组离线子进程回归测试复用，零侵入共享测试夹具文件。
func runS54ColabNetFixture(dir, mode string, args []string) (int, bool) {
	if len(args) < 3 {
		return 0, false
	}
	verb := args[2]
	switch {
	case strings.HasPrefix(mode, "s53-p2-19-") && verb == "drivemount":
		if os.Getenv(s54DrivePipeChildEnv) == "1" {
			_ = os.WriteFile(filepath.Join(dir, "s54-drive-child-ready"), []byte(strconv.Itoa(os.Getpid())), 0600)
			waitLoginFixtureFile(dir, "s54-release-drive-child", 12*time.Second)
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
			_ = os.WriteFile(filepath.Join(dir, "s54-drive-child-finished"), []byte("1"), 0600)
			return 0, true
		}
		exe, err := os.Executable()
		if err != nil {
			return 2, true
		}
		helper := exec.Command(exe, os.Args[1:]...)
		helper.Dir = dir
		helper.Env = append(os.Environ(), s54DrivePipeChildEnv+"=1")
		helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
		if err := helper.Start(); err != nil {
			return 2, true
		}
		if err := helper.Process.Release(); err != nil {
			return 2, true
		}
		if !waitLoginFixtureFile(dir, "s54-drive-child-ready", 4*time.Second) {
			return 2, true
		}
		switch mode {
		case "s53-p2-19-auth-ok", "s53-p2-19-auth-fail", "s53-p2-19-auth-close":
			fmt.Fprintln(os.Stdout, "Go to: https://accounts.google.com/o/oauth2/v2/auth?client_id=s54-drive&scope=drive&state=s54")
			if mode == "s53-p2-19-auth-close" {
				// 等待外部 Close() 取消上下文。
				_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
				return 0, true
			}
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			if mode == "s53-p2-19-auth-fail" {
				fmt.Fprintln(os.Stderr, "mount failed: invalid token")
				return 1, true
			}
			fmt.Fprintln(os.Stdout, "Mounted at /content/drive")
			return 0, true
		case "s53-p2-19-direct-ok":
			fmt.Fprintln(os.Stdout, "Already mounted at /content/drive")
			return 0, true
		}
	case strings.HasPrefix(mode, "p2-29-") && verb == "whoami":
		// 模拟管道分块输出谷歌官方授权链接：首块已含前 4 个必填参数，但后半段（colaboratory、state、code_challenge）与换行在第二块才送达。
		part1 := "https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=764086051850-fixture.apps.googleusercontent.com&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com%2Fapplicationdefaultauthcode.html&scope=openid"
		part2 := "+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcolaboratory&state=s54-state&access_type=offline&code_challenge=s54_pkce_challenge_0123456789&code_challenge_method=S256"
		target, other := os.Stderr, os.Stdout
		if mode == "p2-29-chunked-stdout" {
			target, other = os.Stdout, os.Stderr
		}
		fmt.Fprintln(target, "Go to the following link in your browser:")
		fmt.Fprint(target, "    "+part1)
		// 另一条流插花输出，验证绝不能靠跨流拼接 "\n" 提前截断。
		fmt.Fprintln(other, "preparing oauth flow...")
		time.Sleep(150 * time.Millisecond)
		fmt.Fprintln(target, part2)
		fmt.Fprint(target, "Enter the authorization code: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && strings.TrimSpace(line) == "" {
			return 1, true
		}
		if strings.TrimSpace(line) != "s54-valid-code" {
			fmt.Fprintln(os.Stderr, "invalid_grant")
			return 1, true
		}
		fmt.Println("\nEmail: chunked@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
		return 0, true
	case strings.HasPrefix(mode, "p1-26-") && verb == "sessions":
		marker := filepath.Join(dir, "s54-p1-26-sessions-count")
		raw, _ := os.ReadFile(marker)
		count := len(strings.TrimSpace(string(raw)))
		_ = os.WriteFile(marker, []byte(strings.Repeat("x", count+1)), 0600)
		// 首次握手前归属查询正常返回目标会话；二次握手后归属复查按场景注入故障或延迟。
		if count == 0 {
			fmt.Println("[qa-owned] owned-runtime | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			return 0, true
		}
		switch mode {
		case "p1-26-auth":
			fmt.Fprintln(os.Stderr, "[colab] Authentication failed (HTTP 401): token expired")
			return 1, true
		case "p1-26-ratelimit":
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 429 Too Many Requests")
			return 1, true
		case "p1-26-proxy":
			fmt.Fprintln(os.Stderr, "requests.exceptions.ProxyError: tunnel connection failed")
			return 1, true
		case "p1-26-timeout":
			fmt.Fprintln(os.Stderr, "requests.exceptions.ReadTimeout: Read timed out.")
			return 1, true
		case "p1-26-cancel":
			_ = os.WriteFile(filepath.Join(dir, "s54-p1-26-second-entered"), []byte("1"), 0600)
			time.Sleep(10 * time.Second)
			return 1, true
		case "p1-26-slow-ok":
			time.Sleep(1200 * time.Millisecond)
			fmt.Println("[qa-owned] owned-runtime | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			return 0, true
		case "p1-26-wrong-owner":
			fmt.Println("[qa-owned] replaced-runtime | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			return 0, true
		}
	}
	return 0, false
}
