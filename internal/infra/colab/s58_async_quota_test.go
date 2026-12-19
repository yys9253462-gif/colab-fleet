package colab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func overrideGCPQuotaEndpointsForTest(t *testing.T, crmBase, suBase, pubBase string) {
	t.Helper()
	origCRM := gcpCRMBaseURL
	origSU := gcpServiceUsageBaseURL
	origPub := gcpColabPublicBaseURL
	origPoll := gcpQuotaOpPollInterval
	origRetry := gcpQuotaVerifyRetryDelay
	origOpMax := gcpQuotaOpMaxWait
	gcpCRMBaseURL = crmBase
	gcpServiceUsageBaseURL = suBase
	gcpColabPublicBaseURL = pubBase
	gcpQuotaOpPollInterval = 5 * time.Millisecond
	gcpQuotaVerifyRetryDelay = 5 * time.Millisecond
	gcpQuotaOpMaxWait = 5 * time.Second
	t.Cleanup(func() {
		gcpCRMBaseURL = origCRM
		gcpServiceUsageBaseURL = origSU
		gcpColabPublicBaseURL = origPub
		gcpQuotaOpPollInterval = origPoll
		gcpQuotaVerifyRetryDelay = origRetry
		gcpQuotaOpMaxWait = origOpMax
	})
}

func TestS58ValidateQuotaProjectIDAndHeaderInjectionGuard(t *testing.T) {
	valid := []string{
		"abc123",
		"colab-nexus-ab12cd34",
		"a12345678901234567890123456789", // 恰好 30 位
		"my-gcp-proj-01",
	}
	for _, raw := range valid {
		got, err := ValidateQuotaProjectID(raw)
		if err != nil || got != raw {
			t.Fatalf("合法项目编号 %q 被误拒：got=%q err=%v", raw, got, err)
		}
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"空串", ""},
		{"纯空格", "      "},
		{"首尾空格", " colab-nexus-1234 "},
		{"回车换行头注入", "colab-nexus-1234\r\nX-Injected: evil"},
		{"尾部换行注入", "colab-nexus-1234\n"},
		{"制表符注入", "colab-nexus\t1234"},
		{"空字节注入", "colab-nexus-1234\x00"},
		{"大写字母", "Colab-Nexus-1234"},
		{"数字开头", "1colab-nexus-1234"},
		{"连字符开头", "-colab-nexus-1234"},
		{"连字符结尾", "colab-nexus-1234-"},
		{"长度不足6位", "abc12"},
		{"超过30位", "a123456789012345678901234567890"},
		{"包含下划线", "colab_nexus_1234"},
		{"路径穿越字符", "colab/../other"},
		{"包含冒号", "colab:project1"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ValidateQuotaProjectID(tc.raw); err == nil || got != "" {
				t.Fatalf("非法项目编号 %q 应被拦截，实际 got=%q err=%v", tc.raw, got, err)
			}
			if _, err := NewClient(ClientOptions{QuotaProject: tc.raw}); tc.raw != "" && err == nil {
				t.Fatalf("NewClient 传入非法 QuotaProject %q 必须返回错误", tc.raw)
			}
		})
	}

	// 验证 CLIProfile.SetQuotaProject 线程安全且拒绝非法值写入。
	p := &CLIProfile{}
	p.SetQuotaProject("colab-nexus-1234abcd")
	if got := p.QuotaProject(); got != "colab-nexus-1234abcd" {
		t.Fatalf("SetQuotaProject 读取不符：%q", got)
	}
	p.SetQuotaProject("bad\r\nX-Evil: 1")
	if got := p.QuotaProject(); got != "" {
		t.Fatalf("非法项目编号不得写入 CLIProfile，实际：%q", got)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if (idx+j)%2 == 0 {
					p.SetQuotaProject("colab-nexus-race0001")
				} else {
					p.SetQuotaProject("")
				}
				_ = p.QuotaProject()
			}
		}(i)
	}
	wg.Wait()
}

func TestS58QuotaProjectHeaderInjectedAcrossPublicSubscriptionAndPythonCLI(t *testing.T) {
	const wantProj = "colab-nexus-hdr12345"

	// 1. 公开异步客户端：所有公开接口与订阅接口均须携带 X-Goog-User-Project。
	var publicHeaderCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(HeaderGoogleUserProject); got != wantProj {
			t.Errorf("%s %s 缺少或错误配额项目头：got=%q want=%q", r.Method, r.URL.Path, got, wantProj)
		} else {
			publicHeaderCount.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/subscription":
			_, _ = w.Write([]byte(`{"tier":"SUBSCRIPTION_TIER_PRO_PLUS"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
			_, _ = w.Write([]byte(`{"runtimes":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pubClient, err := NewClient(ClientOptions{
		PublicV1Beta: true,
		BaseURL:      srv.URL,
		QuotaProject: wantProj,
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("构造公开客户端失败：%v", err)
	}
	info, err := pubClient.GetCCUInfo(WithSubscriptionProbe(t.Context()), "tok-fixture")
	if err != nil || info.SubscriptionStatus != "ok" || info.SubscriptionTier != "pro_plus" {
		t.Fatalf("公开客户端订阅探测异常：info=%+v err=%v", info, err)
	}
	if _, err := pubClient.ListAssignments(t.Context(), "tok-fixture"); err != nil {
		t.Fatalf("公开客户端列表请求失败：%v", err)
	}
	if publicHeaderCount.Load() != 2 {
		t.Fatalf("预期 2 次请求均带配额项目头，实际 %d", publicHeaderCount.Load())
	}

	// 2. 传统隧道客户端：/tun/m/ccu-info 不携带配额项目头，但订阅探测 /v1beta/subscription 必须携带。
	var seenTunnelNoHeader, seenSubWithHeader atomic.Bool
	hc := &http.Client{Transport: rightsTransport(func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			if r.Header.Get(HeaderGoogleUserProject) != "" {
				t.Errorf("/tun/m/ccu-info 不应附带 X-Goog-User-Project 头")
			}
			seenTunnelNoHeader.Store(true)
			return rightsResponse(200, `{"currentBalance":88,"consumptionRateHourly":0,"assignmentsCount":0}`)
		case "/v1beta/subscription":
			if got := r.Header.Get(HeaderGoogleUserProject); got != wantProj {
				t.Errorf("/v1beta/subscription 缺少配额项目头：got=%q want=%q", got, wantProj)
			}
			seenSubWithHeader.Store(true)
			return rightsResponse(200, `{"tier":"SUBSCRIPTION_TIER_PRO"}`)
		default:
			t.Fatalf("未预期路径：%s", r.URL.String())
			return rightsResponse(404, "")
		}
	})}
	tunnelClient, err := NewClient(ClientOptions{QuotaProject: wantProj, HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	tInfo, err := tunnelClient.GetCCUInfo(WithSubscriptionProbe(t.Context()), "tok-fixture")
	if err != nil || tInfo.SubscriptionTier != "pro" || !seenTunnelNoHeader.Load() || !seenSubWithHeader.Load() {
		t.Fatalf("隧道客户端联动订阅探测失败：info=%+v err=%v", tInfo, err)
	}

	// 3. 原生 CLIProfile.UsageWithEntitlements 端到端透传配额项目头并识别 PRO 订阅。
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)
	var cliSubHeader string
	nativeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":50,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case "/v1beta/subscription":
			cliSubHeader = r.Header.Get(HeaderGoogleUserProject)
			_, _ = w.Write([]byte(`{"tier":"SUBSCRIPTION_TIER_PRO"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer nativeSrv.Close()
	overrideNativeEndpointsForTest(t, nativeSrv.URL, nativeSrv.URL+"/tokeninfo", nativeSrv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, nativeSrv.URL, nativeSrv.URL, nativeSrv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.ent-tok",
		"refresh_token": "rt-ent",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})
	prof, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	prof.SetQuotaProject(wantProj)
	entInfo, err := prof.UsageWithEntitlements(WithSubscriptionProbe(t.Context()))
	if err != nil || entInfo.SubscriptionTier != "pro" || cliSubHeader != wantProj {
		t.Fatalf("原生 CLI 订阅探测未携带配额项目头或识别失败：info=%+v hdr=%q err=%v", entInfo, cliSubHeader, err)
	}
	assertPoisonNotCalled(t, marker)

	// 4. cli_entitlements.py 环境变量透传与防注入校验。
	python, pyErr := exec.LookPath("python3")
	if pyErr != nil || strings.Contains(python, "WindowsApps") {
		python, pyErr = exec.LookPath("python")
	}
	if pyErr == nil {
		const pyHarness = `
import io, os, sys, types
captured_headers = []
class Provider:
    OAUTH2 = "native"
    ADC = "adc"
class Response:
    def __init__(self): self._buf = io.BytesIO(b'{"tier":"SUBSCRIPTION_TIER_PRO"}')
    def __enter__(self): return self
    def __exit__(self, *a): pass
    status_code = 200
    @property
    def raw(self): return self
    def read(self, n, **kwargs): return self._buf.read(n)
class Session:
    def get(self, url, **kwargs):
        captured_headers.append(kwargs.get("headers"))
        return Response()
class Client:
    def __init__(self, prod, session): pass
    def _issue_request(self, url, **kwargs):
        return {"currentBalance": 10.0, "consumptionRateHourly": 0.0, "assignmentsCount": 0}
ns = types.SimpleNamespace
sys.modules["colab_cli"] = ns()
sys.modules["colab_cli.auth"] = ns(AuthProvider=Provider, get_credentials=lambda provider: Session())
sys.modules["colab_cli.client"] = ns(Client=Client, Prod=ns)
`
		for _, tc := range []struct {
			name     string
			envVal   string
			wantHead string
		}{
			{"合法项目头注入", wantProj, wantProj},
			{"非法注入拒绝", "bad-proj\nX-Evil: 1", ""},
			{"非法大写拒绝", "BAD_UPPER_PROJ", ""},
		} {
			t.Run("python-"+tc.name, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), python, "-I", "-B", "-", "native", "probe")
				cmd.Env = append(cmd.Environ(), cliQuotaProjectEnv+"="+tc.envVal)
				checkSnippet := "\nwant = " + jsonStringLiteral(tc.wantHead) + "\n" +
					"if want:\n" +
					"    assert captured_headers == [{'X-Goog-User-Project': want}], captured_headers\n" +
					"else:\n" +
					"    assert captured_headers == [None], captured_headers\n"
				cmd.Stdin = strings.NewReader(pyHarness + cliEntitlementsScript + checkSnippet)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("cli_entitlements.py 校验失败：%v\n输出：%s", err, string(out))
				}
			})
		}
	}
}

func jsonStringLiteral(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestS58BootstrapQuotaProjectManualMode(t *testing.T) {
	// 1. 非法项目编号直接报错且零请求。
	var hitCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	if _, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-1", "BAD\r\nID"); err == nil {
		t.Fatal("手动指定非法项目编号应直接报错")
	}
	if hitCount.Load() != 0 {
		t.Fatalf("非法项目编号不应发任何网络请求，实际 %d", hitCount.Load())
	}

	// 2. 手动指定未启用项目：首次 403 -> Service Usage :enable 异步轮询完成 -> runtimespecs 延迟 1 次后 200 就绪。
	const pid = "manual-colab-proj01"
	var enabled atomic.Bool
	var opPolls, specChecks atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
			if r.Header.Get(HeaderGoogleUserProject) != pid {
				http.Error(w, "wrong project", http.StatusBadRequest)
				return
			}
			n := specChecks.Add(1)
			if !enabled.Load() || n == 2 {
				// 首次未启用 + 启用后第 1 次验证模拟 1~2 秒生效延迟
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/"+pid+"/services/colaboratory.googleapis.com:enable":
			_, _ = w.Write([]byte(`{"name":"operations/su.enable-001","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/su.enable-001":
			if opPolls.Add(1) < 2 {
				_, _ = w.Write([]byte(`{"name":"operations/su.enable-001","done":false}`))
				return
			}
			enabled.Store(true)
			_, _ = w.Write([]byte(`{"name":"operations/su.enable-001","done":true}`))
		default:
			t.Errorf("未预期请求：%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()
	overrideGCPQuotaEndpointsForTest(t, srv2.URL, srv2.URL, srv2.URL)

	res, err := BootstrapQuotaProject(t.Context(), srv2.Client(), "tok-manual", pid)
	if err != nil {
		t.Fatalf("手动引导配额项目失败：%v", err)
	}
	if res.Status != QuotaStatusReady || res.Source != "manual" || res.ProjectID != pid || res.CheckedAt == "" {
		t.Fatalf("手动引导结果不符：%+v", res)
	}
	if opPolls.Load() != 2 || specChecks.Load() != 3 {
		t.Fatalf("预期轮询 2 次、验证 3 次（含 1 次生效延迟重试），实际 opPolls=%d specChecks=%d", opPolls.Load(), specChecks.Load())
	}
}

func TestS58BootstrapQuotaProjectAutoExistingProjectsPriority(t *testing.T) {
	// 场景 A：存在 12 个活跃项目，仅检查前 10 个，且第 2 个已启用 -> 优先直接选中第 2 个，0 次调用 :enable。
	t.Run("优先复用已启用项目且最多查前10个", func(t *testing.T) {
		var enableCalls atomic.Int32
		checked := map[string]int{}
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[
					{"projectId":"proj-alpha-01","lifecycleState":"ACTIVE"},
					{"projectId":"proj-beta-02","lifecycleState":"ACTIVE"},
					{"projectId":"proj-gamma-03","lifecycleState":"ACTIVE"},
					{"projectId":"proj-delta-04","lifecycleState":"ACTIVE"},
					{"projectId":"proj-eps-05","lifecycleState":"ACTIVE"},
					{"projectId":"proj-zeta-06","lifecycleState":"ACTIVE"},
					{"projectId":"proj-eta-07","lifecycleState":"ACTIVE"},
					{"projectId":"proj-theta-08","lifecycleState":"ACTIVE"},
					{"projectId":"proj-iota-09","lifecycleState":"ACTIVE"},
					{"projectId":"proj-kappa-10","lifecycleState":"ACTIVE"},
					{"projectId":"proj-lambda-11","lifecycleState":"ACTIVE"},
					{"projectId":"proj-mu-12","lifecycleState":"ACTIVE"}
				]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				pid := r.Header.Get(HeaderGoogleUserProject)
				mu.Lock()
				checked[pid]++
				mu.Unlock()
				if pid == "proj-beta-02" {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"details":[{"reason":"SERVICE_DISABLED"}]}}`))
			case strings.HasSuffix(r.URL.Path, ":enable"):
				enableCalls.Add(1)
				_, _ = w.Write([]byte(`{"done":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-auto", "")
		if err != nil {
			t.Fatalf("自动探测现有项目失败：%v", err)
		}
		if res.Status != QuotaStatusReady || res.Source != "auto" || res.ProjectID != "proj-beta-02" {
			t.Fatalf("未优先选中已启用的第 2 个项目：%+v", res)
		}
		if enableCalls.Load() != 0 {
			t.Fatalf("命中已启用项目不应调用 :enable，实际 %d", enableCalls.Load())
		}
		if checked["proj-lambda-11"] != 0 || checked["proj-mu-12"] != 0 {
			t.Fatalf("超出前 10 个上限的项目不应被探测")
		}
	})

	// 场景 B：前 3 个均未启用，第 1 个无权启用，第 2 个自动启用成功。
	t.Run("跳过无权启用项目自动启用下一个", func(t *testing.T) {
		var enabledBeta atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[
					{"projectId":"proj-readonly-01","lifecycleState":"ACTIVE"},
					{"projectId":"proj-writable-02","lifecycleState":"ACTIVE"}
				]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				pid := r.Header.Get(HeaderGoogleUserProject)
				if pid == "proj-writable-02" && enabledBeta.Load() {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"details":[{"reason":"SERVICE_DISABLED"}]}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/proj-readonly-01/services/colaboratory.googleapis.com:enable":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks serviceusage.services.enable"}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/proj-writable-02/services/colaboratory.googleapis.com:enable":
				enabledBeta.Store(true)
				_, _ = w.Write([]byte(`{"done":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-auto2", "")
		if err != nil {
			t.Fatalf("自动启用现有项目失败：%v", err)
		}
		if res.Status != QuotaStatusReady || res.Source != "auto" || res.ProjectID != "proj-writable-02" {
			t.Fatalf("自动启用结果异常：%+v", res)
		}
	})
}

func TestS58BootstrapQuotaProjectAutoCreateZeroProjectsAndTOSRequired(t *testing.T) {
	// 场景 A：0 个活跃项目 -> 创建 colab-nexus-<8位随机> -> 轮询完成 -> 启用 API -> 验证 200。
	t.Run("零项目自动创建免费隔离项目并启用", func(t *testing.T) {
		var createdID string
		var mu sync.Mutex
		var createdDone, serviceEnabled atomic.Bool
		var createPolls atomic.Int32
		autoIDRe := regexp.MustCompile(`^colab-nexus-[a-z0-9]{8}$`)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
				var payload struct {
					ProjectID string `json:"projectId"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					http.Error(w, "bad body", http.StatusBadRequest)
					return
				}
				if !autoIDRe.MatchString(payload.ProjectID) {
					t.Errorf("自动创建的项目编号不符合规范：%q", payload.ProjectID)
				}
				mu.Lock()
				createdID = payload.ProjectID
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/cp.new-001","done":false}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/cp.new-001":
				if createPolls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"name":"operations/cp.new-001","done":false}`))
					return
				}
				createdDone.Store(true)
				_, _ = w.Write([]byte(`{"name":"operations/cp.new-001","done":true}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com:enable"):
				mu.Lock()
				pid := createdID
				mu.Unlock()
				if !createdDone.Load() || !strings.Contains(r.URL.Path, pid) {
					http.Error(w, "project not ready", http.StatusNotFound)
					return
				}
				serviceEnabled.Store(true)
				_, _ = w.Write([]byte(`{"done":true}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				mu.Lock()
				pid := createdID
				mu.Unlock()
				if r.Header.Get(HeaderGoogleUserProject) != pid || !serviceEnabled.Load() {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"code":403,"details":[{"reason":"SERVICE_DISABLED"}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
			default:
				t.Errorf("未预期请求：%s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-zero", "")
		if err != nil {
			t.Fatalf("自动创建配额项目失败：%v", err)
		}
		if res.Status != QuotaStatusReady || res.Source != "auto" || !autoIDRe.MatchString(res.ProjectID) {
			t.Fatalf("自动创建结果异常：%+v", res)
		}
	})

	// 场景 B：未同意谷歌云服务条款（PreconditionFailure violations[].type=="TOS" 及 message 含 Terms of Service）。
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "PreconditionFailure_TOS违规项",
			body: `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"Precondition check failed.","details":[{"@type":"type.googleapis.com/google.rpc.PreconditionFailure","violations":[{"type":"TOS","subject":"google.com/cloud","description":"Terms of Service not accepted"}]}]}}`,
		},
		{
			name: "错误消息包含TermsOfService",
			body: `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"Caller must accept the Google Cloud Terms of Service first"}}`,
		},
	} {
		t.Run("精准识别TOS条款_"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
					_, _ = w.Write([]byte(`{"projects":[]}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(tc.body))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

			res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-tos", "")
			if err != nil {
				t.Fatalf("TOS 条款未同意应返回结构化结果而非未知错误：%v", err)
			}
			if res == nil || res.Status != QuotaStatusTOSRequired || res.ProjectID != "" || res.Source != "auto" || !strings.Contains(res.Message, "服务条款") {
				t.Fatalf("TOS 识别结果异常：%+v", res)
			}
		})
	}
}

func TestS58CLIProfileBootstrapQuotaProject401AutoRefreshAndClonePreserves(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var listCalls, refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			refreshCalls.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"ya29.fresh-quota-tok","expires_in":3600,"token_type":"Bearer"}`))
		case "/v1/projects":
			listCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer ya29.fresh-quota-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"expired"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"projects":[{"projectId":"colab-nexus-refreshed1","lifecycleState":"ACTIVE"}]}`))
		case "/v1beta/runtimespecs":
			if r.Header.Get(HeaderGoogleUserProject) != "colab-nexus-refreshed1" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.stale-quota-tok",
		"refresh_token": "rt-quota-001",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-quota",
		"expiry":        time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.BootstrapQuotaProject(t.Context(), nil, "")
	if err != nil {
		t.Fatalf("CLIProfile.BootstrapQuotaProject 401 刷新重试失败：%v", err)
	}
	if res.Status != QuotaStatusReady || res.ProjectID != "colab-nexus-refreshed1" {
		t.Fatalf("引导结果异常：%+v", res)
	}
	if refreshCalls.Load() != 1 || listCalls.Load() != 2 {
		t.Fatalf("预期刷新 1 次、查询 2 次，实际 refresh=%d list=%d", refreshCalls.Load(), listCalls.Load())
	}
	if got := p.QuotaProject(); got != "colab-nexus-refreshed1" {
		t.Fatalf("引导就绪后应自动回写 CLIProfile.QuotaProject，实际：%q", got)
	}
	assertPoisonNotCalled(t, marker)

	// 验证 directRunner() 克隆完整保留配额项目，且克隆体失效时联动清理父级。
	var staleNotified string
	p.SetOnQuotaProjectStale(func(projectID, reason string) {
		staleNotified = projectID + "|" + reason
	})
	cloned := p.directRunner()
	if cloned.QuotaProject() != "colab-nexus-refreshed1" {
		t.Fatalf("directRunner 克隆丢失了 quotaProject：%q", cloned.QuotaProject())
	}
	cloned.invalidateQuotaProject("colab-nexus-refreshed1", "测试失效")
	if cloned.QuotaProject() != "" || p.QuotaProject() != "" {
		t.Fatalf("克隆体失效后父子配额缓存均应清空：cloned=%q parent=%q", cloned.QuotaProject(), p.QuotaProject())
	}
	if !strings.HasPrefix(staleNotified, "colab-nexus-refreshed1|") {
		t.Fatalf("未触发配额失效回调：%q", staleNotified)
	}

	// 验证上下文取消不发网络请求。
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.BootstrapQuotaProject(cancelCtx, nil, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消上下文应返回 context.Canceled，实际：%v", err)
	}
}
