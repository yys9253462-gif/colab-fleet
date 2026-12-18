package colab

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func fixtureCLIProfile(t *testing.T) *CLIProfile {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "profile")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p, err := NewCLIProfile(bin, dir)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "sessions", "")
	return p
}

func writeCLIState(t *testing.T, p *CLIProfile, label, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.home, "fixture-"+label), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

// Executed only in a child copy of the Go test executable. Fixture files contain no credentials.
func runProfileCLIFixture(args []string) int {
	if len(args) < 3 || args[0] != "--config" {
		return 2
	}
	dir := filepath.Dir(args[1])
	if filepath.Base(args[1]) != "sessions.json" || os.Getenv("HOME") != dir || os.Getenv("XDG_CONFIG_HOME") != filepath.Join(dir, ".config") || os.Getenv("XDG_DATA_HOME") != filepath.Join(dir, ".local", "share") {
		return 2
	}
	if args[2] == "--auth" {
		if len(args) != 6 || !slices.Equal(args[2:5], []string{"--auth", "adc", "--public-api"}) ||
			os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != filepath.Join(dir, cliWebADCFile) ||
			(args[5] != "whoami" && args[5] != "sessions") {
			return 2
		}
		args = append(args[:2], args[5])
	} else if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != "" {
		return 2
	}
	path := filepath.Join(dir, "fixture-sessions")
	body, err := os.ReadFile(path)
	if err != nil {
		return 2
	}
	sessions := strings.TrimSpace(string(body))
	if email, err := os.ReadFile(filepath.Join(dir, "fixture-sync-email")); err == nil {
		if lease, ok, err := TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock")); err != nil || ok {
			if lease != nil {
				lease.Close()
			}
			return 2
		}
		f, err := os.OpenFile(filepath.Join(dir, "fixture-sync-commands"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 2
		}
		fmt.Fprintln(f, args[2])
		f.Close()
		if args[2] == "whoami" {
			fmt.Printf("Email: %s\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory\n", email)
			return 0
		}
	}
	if mode, err := os.ReadFile(filepath.Join(dir, "fixture-s53")); err == nil {
		if rc, handled := runS53CLIFixture(dir, strings.TrimSpace(string(mode)), args); handled {
			return rc
		}
	}
	if mode, err := os.ReadFile(filepath.Join(dir, "fixture-a45")); err == nil {
		if rc, handled := runA45CLIFixture(dir, path, strings.TrimSpace(string(mode)), args); handled {
			return rc
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "fixture-late-guard")); err == nil {
		switch args[2] {
		case "usage":
			n := 0
			if sessions != "" {
				n = len(strings.Split(sessions, "\n"))
			}
			fmt.Printf("Current balance: 20.00 compute units\nUsage rate: %.2f/hr\nActive assignments: %d\n", float64(n)*1.96, n)
			return 0
		case "stop":
			if len(args) != 5 {
				return 2
			}
			if err := os.WriteFile(filepath.Join(dir, "late-stopped"), []byte(args[4]), 0600); err != nil {
				return 2
			}
			if strings.HasPrefix(sessions, "[?] "+args[4]+" |") {
				_, rest, _ := strings.Cut(sessions, "\n")
				if os.WriteFile(path, []byte(rest+"\n"), 0600) != nil {
					return 2
				}
				return 0
			}
		}
	}
	if command, err := os.ReadFile(filepath.Join(dir, "fixture-read-timeout")); err == nil && string(command) == args[2] {
		fmt.Fprintln(os.Stderr, "requests.exceptions.ReadTimeout: Read timed out.")
		return 1
	}
	if mode, err := os.ReadFile(filepath.Join(dir, "fixture-recheck")); err == nil {
		if strings.HasPrefix(string(mode), "six") && args[2] == "new" {
			return runSixWayRecheck(dir, path, args[4], args[6])
		}
		if rc, handled := runRecheckTestCommand(dir, string(mode), args[2]); handled {
			return rc
		}
	}
	switch args[2] {
	case "whoami":
		if modeBytes, modeErr := os.ReadFile(filepath.Join(dir, "fixture-web-login")); modeErr == nil {
			return runProfileCLIWebLoginFixture(dir, strings.TrimSpace(string(modeBytes)))
		}
		fmt.Println("Email:  fixture@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
	case "usage":
		n := 0
		if sessions != "" {
			n = len(strings.Split(sessions, "\n"))
		}
		fmt.Printf("Current balance: 15.2 compute units\nUsage rate: 1.96/hr\nActive assignments: %d\n", n)
	case "sessions":
		if _, err := os.Stat(filepath.Join(dir, "fixture-check-route")); err == nil {
			if !strings.Contains(os.Getenv("HTTPS_PROXY"), "127.0.0.1:") {
				return 3
			}
		}
		if sessions == "" {
			fmt.Println("[colab] No active sessions found on server.")
		} else {
			fmt.Println(sessions)
		}
	case "new":
		if len(args) < 7 || args[3] != "-s" || args[5] != "--gpu" {
			return 2
		}
		if strings.HasPrefix(args[4], "parallel-") {
			return runParallelCLIFixture(dir, path, args[4], args[6])
		}
		if report, readErr := os.ReadFile(filepath.Join(dir, "fixture-assign-stderr")); readErr == nil {
			fmt.Fprintln(os.Stderr, string(report))
			if args[4] == "late-exit" {
				time.Sleep(10 * time.Second)
			}
			return 1
		}
		if strings.HasPrefix(args[4], "gateway-") {
			parts := strings.Split(args[4], "-")
			if len(parts) != 3 {
				return 2
			}
			if parts[2] == "owned" {
				line := fmt.Sprintf("[%s] endpoint-%s | Hardware: %s | Shape: STANDARD | Variant: GPU", args[4], args[4], args[6])
				if err := os.WriteFile(path, []byte(line), 0600); err != nil {
					return 2
				}
			}
			fmt.Fprintf(os.Stderr, "[colab] Backend returned HTTP %s while allocating %s. capacity for this runtime may be temporarily unavailable.\n", parts[1], args[6])
			return 1
		}
		switch args[4] {
		case "update-and-reject":
			// 上游 CLI 在 new 之前会检查非 Google 更新地址；分配回执来自单独的请求。
			runProfileCLIR5ProxyFixture("blocked-host", args[6])
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
			return 1
		case "unrelated-503":
			fmt.Fprintln(os.Stderr, "Could not check notices: HTTP 503 Service Unavailable")
			return 1
		case "capacity":
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
			return 1
		case "capacity081":
			if os.Getenv("COLAB_CLI_ASSIGN_RETRIES") != "0" || os.Getenv("COLAB_CLI_RETRY_BACKOFF") != "0" {
				fmt.Fprintln(os.Stderr, "missing fast-fail retry env")
				return 2
			}
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. capacity for this runtime may be temporarily unavailable; wait and retry.")
			return 1
		case "precondition081":
			fmt.Fprintln(os.Stderr, "[colab] Allocation refused (precondition failed). This can mean too many active sessions.")
			return 1
		case "rejected081":
			fmt.Fprintln(os.Stderr, "[colab] Backend rejected accelerator 'G4'. You may not have quota or entitlement.")
			return 1
		case "proxy-ok", "proxy-fail":
			return runProfileCLIProxyNewFixture(path, args[4], args[6])
		case "alloc-timeout", "lazy-handshake-fail", "blocked-host":
			return runProfileCLIR5ProxyFixture(args[4], args[6])
		case "lost":
			fmt.Fprintln(os.Stderr, "fixture network interrupted")
			return 1
		case "won-local":
			// 与官方 CLI 一致：分配成功后把会话写入本地 sessions.json，远端 sessions 列表暂不返回它。
			state := `{"won-local":{"name":"won-local","endpoint":"gpu-g4-s-fixture-won","accelerator":"G4"}}`
			if err := os.WriteFile(args[1], []byte(state), 0600); err != nil {
				return 2
			}
			fmt.Println("[colab] Session READY.")
			return 0
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 2
		}
		fmt.Fprintf(f, "[%s] endpoint-%s | Hardware: %s | Shape: STANDARD | Variant: GPU\n", args[4], args[4], args[6])
		f.Close()
	case "stop":
		if len(args) != 5 || args[3] != "-s" || args[4] == "?" {
			return 2
		}
		var keep []string
		for _, line := range strings.Split(sessions, "\n") {
			if !strings.HasPrefix(line, "["+args[4]+"]") {
				keep = append(keep, line)
			}
		}
		err := os.WriteFile(path, []byte(strings.Join(keep, "\n")+"\n"), 0600)
		if err != nil {
			return 2
		}
	case "ssh":
		if len(args) != 8 || !slices.Equal(args[2:7], []string{"ssh", "--proxy-mode", "-s", "qa-owned", "-i"}) {
			return 2
		}
		addr, err := os.ReadFile(filepath.Join(dir, "fixture-tls-url"))
		if err != nil {
			return 2
		}
		u, err := url.Parse(string(addr))
		if err != nil || u.Hostname() != "127.0.0.1" {
			return 2
		}
		key, err := os.ReadFile(args[7])
		if err != nil {
			return 2
		}
		ca, err := os.ReadFile(os.Getenv("WEBSOCKET_CLIENT_CA_BUNDLE"))
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(ca) {
			return 2
		}
		ws, _, err := websocket.Dial(context.Background(), "wss://"+u.Host+"/colab/ssh?colab-runtime-proxy-token=synthetic-local-session", &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}},
			HTTPHeader: http.Header{"X-Colab-Ssh-Pubkey": []string{strings.TrimSpace(string(key))}},
		})
		if err != nil {
			return 1
		}
		conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
		defer conn.Close()
		go func() { _, _ = io.Copy(conn, os.Stdin); _ = conn.Close() }()
		_, _ = io.Copy(os.Stdout, conn)
	default:
		return 2
	}
	return 0
}

func TestCLIProfileQueryReadTimeout(t *testing.T) {
	p := fixtureCLIProfile(t)
	ctx := context.Background()
	for _, tc := range []struct {
		command string
		query   func() error
	}{
		{"usage", func() error { _, err := p.Usage(ctx); return err }},
		{"sessions", func() error { _, err := p.Sessions(ctx); return err }},
		{"whoami", func() error { _, err := p.WhoAmI(ctx); return err }},
	} {
		t.Run(tc.command, func(t *testing.T) {
			writeCLIState(t, p, "read-timeout", tc.command)
			err := tc.query()
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCLIAllocationTimeout) {
				t.Fatalf("查询应返回请求超时，实际为 %v", err)
			}
		})
	}
}

func TestCLIProfileWebADC(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "ambient-credentials-must-be-ignored")
	template := fixtureCLIProfile(t)
	if template.UsesWebADC() {
		t.Fatal("unexpected ADC authentication in native CLI profile")
	}
	if err := WriteCLIWebADC(template.home, "fixture-site-id", "fixture-site-secret", "fixture-user-grant"); err != nil {
		t.Fatal(err)
	}
	if err := WriteCLIWebADC(template.home, "second-id", "second-secret", "second-grant"); err == nil {
		t.Fatal("replaced an existing grant")
	}
	installed, err := os.ReadFile(filepath.Join(template.home, cliWebADCFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Type         string   `json:"type"`
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		RefreshToken string   `json:"refresh_token"`
		Scopes       []string `json:"scopes"`
	}
	if err := json.Unmarshal(installed, &doc); err != nil || doc.Type != "authorized_user" ||
		doc.ClientID != "fixture-site-id" || doc.ClientSecret != "fixture-site-secret" || doc.RefreshToken != "fixture-user-grant" ||
		!slices.Equal(doc.Scopes, strings.Fields(DefaultGoogleScopes)) {
		t.Fatal("unexpected ADC credential format")
	}
	p, err := NewCLIProfile(template.bin, template.home)
	if err != nil || !p.UsesWebADC() {
		t.Fatalf("web profile not recognized: %v", err)
	}
	ctx := context.Background()
	id, err := p.WhoAmI(ctx)
	if err != nil || id.Email != "fixture@example.invalid" {
		t.Fatalf("isolated ADC whoami: %v", err)
	}
	list, err := p.Sessions(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("public API sessions: %v", err)
	}
	info, err := p.Usage(ctx)
	if err != nil || !info.BalanceUnavailable {
		t.Fatal("web profile reported a compute balance")
	}
	if _, err := p.Allocate(ctx, "owned", "T4", false); !errors.Is(err, errCLIWebCommand) {
		t.Fatalf("web profile used upstream new: %v", err)
	}
	if err := p.Stop(ctx, "owned", "endpoint"); !errors.Is(err, errCLIWebCommand) {
		t.Fatalf("web profile used upstream stop: %v", err)
	}
	if err := p.InteractiveWhoAmI(ctx, nil, nil, nil); !errors.Is(err, errCLIWebCommand) {
		t.Fatalf("interactive terminal attached to web profile: %v", err)
	}
	if _, err := openPublicCLITunnel(ctx, TunnelConnectOptions{CLIProfile: p}); !errors.Is(err, errCLIWebCommand) {
		t.Fatalf("web profile used a native session tunnel: %v", err)
	}
	if runtime.GOOS != "windows" {
		path := filepath.Join(template.home, cliWebADCFile)
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("expected a 0600 ADC file")
		}
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewCLIProfile(template.bin, template.home); err == nil {
			t.Fatal("unsafe file treated as usable profile")
		}
	}
}

func TestCLIProfileRejectsUnsafeADCPath(t *testing.T) {
	p := fixtureCLIProfile(t)
	if err := os.Mkdir(filepath.Join(p.home, cliWebADCFile), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCLIProfile(p.bin, p.home); err == nil {
		t.Fatal("unexpected fallback to native keyring for malformed ADC path")
	}
}

func TestCLIProfileOwnershipAndLifecycle(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "not-for-cli")
	ctx := context.Background()
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "sessions", "[?] orphan-g4 | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
	id, err := p.WhoAmI(ctx)
	if err != nil || id.Email != "fixture@example.invalid" || len(id.Scopes) != 3 {
		t.Fatalf("whoami: %+v %v", id, err)
	}
	usage, err := p.Usage(ctx)
	if err != nil || usage.AssignmentsCount != 1 || usage.CurrentBalance != 15.2 || usage.ConsumptionRateHourly != 1.96 {
		t.Fatalf("usage: %+v %v", usage, err)
	}
	rows, err := p.Sessions(ctx)
	if err != nil || len(rows) != 1 || rows[0].Name != "" {
		t.Fatalf("sessions: %+v %v", rows, err)
	}
	newCard, err := p.Allocate(ctx, "owned", "T4", false)
	if err != nil || *newCard != (CLIListedSession{Name: "owned", Endpoint: "endpoint-owned", Accelerator: "T4"}) {
		t.Fatalf("new: %+v %v", newCard, err)
	}
	if _, err = p.Allocate(ctx, "owned", "T4", false); !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatal(err)
	}
	if _, err = p.Allocate(ctx, "typo", "TT4", false); err == nil {
		t.Fatal("unexpected fallback allocation")
	}
	if _, err = p.Allocate(ctx, "capacity", "T4", false); !errors.Is(err, ErrNoCapacity) {
		t.Fatal(err)
	}
	if _, err = p.Allocate(ctx, "capacity081", "G4", false); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("official 0.8.1 503 capacity error not recognized: %v", err)
	}
	if _, err = p.Allocate(ctx, "precondition081", "G4", false); !errors.Is(err, ErrTooManyAssignments) {
		t.Fatalf("official 0.8.1 precondition error not recognized: %v", err)
	}
	if _, err = p.Allocate(ctx, "rejected081", "G4", false); !errors.Is(err, ErrAcceleratorRejected) {
		t.Fatalf("official 0.8.1 accelerator rejected error not recognized: %v", err)
	}
	if _, err = p.Allocate(ctx, "lost", "T4", false); !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !strings.Contains(err.Error(), "lost") {
		t.Fatal(err)
	}
	for _, target := range [][2]string{{"unknown", "orphan-g4"}, {"owned", "orphan-g4"}, {"other", "endpoint-owned"}} {
		if err = p.Stop(ctx, target[0], target[1]); !errors.Is(err, errCLIWrongSession) {
			t.Fatal(target, err)
		}
	}
	opts := TunnelConnectOptions{NodeID: "wrong", RuntimeID: "orphan-g4", CLIProfile: p, CLISessionName: "owned"}
	if _, err = openNodeTunnel(ctx, opts); !errors.Is(err, errCLIWrongSession) {
		t.Fatal(err)
	}
	if err = p.Stop(ctx, "owned", newCard.Endpoint); err != nil {
		t.Fatal(err)
	}
	if err = p.Stop(ctx, "owned", newCard.Endpoint); err != nil {
		t.Fatal(err)
	}
	rows, err = p.Sessions(ctx)
	if err != nil || len(rows) != 1 || rows[0].Endpoint != "orphan-g4" {
		t.Fatal(rows, err)
	}
}

// 0.8.1 的 sessions 在清理过期本地别名后，先在标准输出打印清理数量，再打印云端清单。
func TestCLISessionsAfterPruningLocalAliases(t *testing.T) {
	const prune = "[colab] Pruned 1 stale local session(s)."
	const row = "[?] online-endpoint | Hardware: G4 | Shape: Standard | Variant: GPU"
	const empty = "[colab] No active sessions found on server."
	p := fixtureCLIProfile(t)
	for _, tc := range []struct {
		name, output string
		want         []CLIListedSession
	}{
		{"仍有在线实例", prune + "\n" + row, []CLIListedSession{{Name: "", Endpoint: "online-endpoint", Accelerator: "G4"}}},
		{"明确没有实例", "[colab] Pruned 12 stale local session(s).\n" + empty, []CLIListedSession{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeCLIState(t, p, "sessions", tc.output)
			got, err := p.Sessions(context.Background())
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("实例列表 %v，错误 %v", got, err)
			}
		})
	}
}

func TestCLISessionsRejectUnverifiedInventoryWithoutEchoingOutput(t *testing.T) {
	const prune = "[colab] Pruned 1 stale local session(s)."
	const row = "[active] online-endpoint | Hardware: G4 | Shape: Standard | Variant: GPU"
	const empty = "[colab] No active sessions found on server."
	const private = "untrusted-fixture-detail"
	p := fixtureCLIProfile(t)
	for _, tc := range []struct{ name, output string }{
		{"只有清理提示", prune}, {"重复提示", prune + "\n" + prune + "\n" + empty},
		{"清单自相矛盾", prune + "\n" + empty + "\n" + row}, {"重复实例", prune + "\n" + row + "\n" + row},
		{"未知诊断", "[colab] Notice: " + private + "\n" + empty}, {"清理提示中夹带其他文本", prune + private + "\n" + row},
		{"截断输出", row + "\n" + strings.Repeat(private, 20000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeCLIState(t, p, "sessions", tc.output)
			got, err := p.Sessions(context.Background())
			if got != nil || !errors.Is(err, errCLIReply) || !strings.Contains(err.Error(), "会话列表") || strings.Contains(err.Error(), private) {
				t.Fatal("未返回可定位且不回显输出的会话列表校验错误")
			}
		})
	}
}

func TestCLIProfileMalformedEvidence(t *testing.T) {
	if _, err := parseCLIUsage("Current balance: 0 compute units\nUsage rate: 0/hr"); err == nil {
		t.Fatal("missing count accepted")
	}
	if _, err := parseCLIUsage("Current balance: 0 compute units\nUsage rate: 0/hr\nActive assignments: 0\nActive assignments: 2"); err == nil {
		t.Fatal("ambiguous count accepted")
	}
	for _, out := range []string{"", "partial response", "[x] a | Hardware: L4 | Shape: STANDARD | Variant: GPU\n[x] b | Hardware: L4 | Shape: STANDARD | Variant: GPU"} {
		if _, err := parseCLISessions(out); err == nil {
			t.Fatal("malformed sessions accepted")
		}
	}
	if _, err := parseCLIIdentity("Email: x@y.test\nScopes: openid"); !errors.Is(err, ErrAuth) {
		t.Fatal(err)
	}
	p := fixtureCLIProfile(t)
	unlock, err := p.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer cancel()
	if _, err = p.Sessions(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a held profile not to start CLI: %v", err)
	}
}
