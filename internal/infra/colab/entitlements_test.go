package colab

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type rightsTransport func(*http.Request) *http.Response

func (f rightsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }
func rightsResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestTunnelHardwareEntitlements(t *testing.T) {
	client, err := NewClient(ClientOptions{HTTPClient: &http.Client{Transport: rightsTransport(func(r *http.Request) *http.Response {
		if r.Method != "GET" || r.URL.Path != "/tun/m/ccu-info" {
			t.Fatal("未要求探测时不应追加请求")
		}
		return rightsResponse(200, `{"currentBalance":31.2534,"consumptionRateHourly":1.96,"assignmentsCount":1,"eligibleGpus":["G4","A100","L4","T4"],"ineligibleGpus":["H100"],"eligibleTpus":["V6E1","V5E1"],"ineligibleTpus":[]}`)
	})}})
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.GetCCUInfo(t.Context(), "fixture")
	if err != nil || info.CurrentBalance != 31.2534 || info.AssignmentsCount != 1 {
		t.Fatal("已有余额及用量不可受影响")
	}
	want := &HardwareEligibility{
		EligibleGPUs: []string{"G4", "A100", "L4", "T4"}, IneligibleGPUs: []string{"H100"},
		EligibleTPUs: []string{"V6E1", "V5E1"}, IneligibleTPUs: []string{},
	}
	if !reflect.DeepEqual(info.Hardware, want) || info.SubscriptionStatus != "" {
		t.Fatal("隧道丢弃了官方可用和不可用硬件清单")
	}
}

func TestSubscriptionEntitlements(t *testing.T) {
	client, err := NewClient(ClientOptions{PublicV1Beta: true, HTTPClient: &http.Client{Transport: rightsTransport(func(r *http.Request) *http.Response {
		if r.Method != "GET" || r.URL.Path != "/v1beta/subscription" {
			t.Fatal("只能读取订阅")
		}
		return rightsResponse(200, `{"tier":"SUBSCRIPTION_TIER_PRO_PLUS"}`)
	})}})
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.GetCCUInfo(WithSubscriptionProbe(t.Context()), "fixture")
	if err != nil || !info.BalanceUnavailable {
		t.Fatal("权益查询不能将未公开的余额当作零")
	}
	if info.SubscriptionStatus != "ok" || info.SubscriptionTier != "pro_plus" {
		t.Fatal("已查询到 Pro+，返回的账单仍没有官方档位")
	}
}

func TestCLIUsageEntitlements(t *testing.T) {
	p := fixtureCLIProfile(t)
	info, err := p.UsageWithEntitlements(t.Context())
	if err != nil || info.CurrentBalance != 15.2 || info.ConsumptionRateHourly != 1.96 || info.AssignmentsCount != 0 {
		t.Fatal("没有同目录 Python 时，应兼容原生命令行用量输出")
	}
}

func TestEntitlementsAllowEmptyAndInvalidOptionalFields(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         *HardwareEligibility
	}{
		{"未返回", `"ineligibleGpus":null`, nil},
		{"明确空清单", `"eligibleGpus":[]`, &HardwareEligibility{EligibleGPUs: []string{}}},
		{"仅有不可用", `"ineligibleGpus":["h100"," H100 "]`, &HardwareEligibility{IneligibleGPUs: []string{"H100"}}},
		{"字段类型错", `"eligibleGpus":{"other":1},"eligibleTpus":["V6E1"]`, &HardwareEligibility{EligibleTPUs: []string{"V6E1"}}},
		{"不完整清单不能当成限制", `"eligibleGpus":["T4",null],"ineligibleTpus":[false]`, nil},
		{"不会回传其他内容", `"eligibleGpus":["untrusted text"],"ineligibleGpus":["G4"]`, &HardwareEligibility{IneligibleGPUs: []string{"G4"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, err := parseCCUInfo([]byte(`{"currentBalance":2,"consumptionRateHourly":0,"assignmentsCount":0,` + tc.fields + "}"))
			if err != nil || info.CurrentBalance != 2 || !reflect.DeepEqual(info.Hardware, tc.want) {
				t.Fatal("硬件清单缺失、明确为空或字段异常处理错误")
			}
		})
	}
}

func TestEntitlementsOptionalSubscription(t *testing.T) {
	for _, tc := range []struct {
		name               string
		code               int
		body, status, tier string
	}{
		{"免费", 200, `{"tier":"SUBSCRIPTION_TIER_FREE"}`, "ok", "free"},
		{"专业", 200, `{"tier":"SUBSCRIPTION_TIER_PRO"}`, "ok", "pro"},
		{"未确认", 200, `{"tier":"SUBSCRIPTION_TIER_UNSPECIFIED"}`, "unknown", ""},
		{"未识别", 200, `{"tier":"ULTRA_20X"}`, "unknown", ""},
		{"未开启", 403, `{"error":{"details":[{"reason":"SERVICE_DISABLED"}]}}`, "api_disabled", ""},
		{"权限不足", 403, `{"error":{"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`, "permission_denied", ""},
		{"重定向", 302, "", "unavailable", ""},
		{"格式错误", 200, "{", "unavailable", ""},
		{"上游异常", 500, "", "unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			hc := &http.Client{Transport: rightsTransport(func(r *http.Request) *http.Response {
				calls++
				if r.Method != "GET" {
					t.Fatal("出现写请求")
				}
				if calls == 1 && r.URL.Host == "colab.research.google.com" && r.URL.Path == "/tun/m/ccu-info" {
					return rightsResponse(200, `{"currentBalance":15.5,"consumptionRateHourly":2,"assignmentsCount":1,"eligibleGpus":["A100"]}`)
				}
				if calls != 2 || r.URL.String() != "https://colaboratory.googleapis.com/v1beta/subscription" {
					t.Fatal("请求地址或次数不符")
				}
				if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 3*time.Second {
					t.Fatal("额外请求缺少独立超时")
				}
				res := rightsResponse(tc.code, tc.body)
				if tc.code == 302 {
					res.Header.Set("Location", "https://other.invalid/")
				}
				return res
			})}
			c, err := NewClient(ClientOptions{HTTPClient: hc})
			if err != nil {
				t.Fatal(err)
			}
			info, err := c.GetCCUInfo(WithSubscriptionProbe(t.Context()), "fixture")
			if err != nil || info.CurrentBalance != 15.5 || info.AssignmentsCount != 1 || info.Hardware == nil || calls != 2 || info.SubscriptionStatus != tc.status || info.SubscriptionTier != tc.tier || hc.CheckRedirect != nil {
				t.Fatal("探测失败不应影响余额、运行清单或原 HTTP 客户端")
			}
		})
	}
}

func TestEntitlementsNoExternalProbeForCustomUpstream(t *testing.T) {
	hc := &http.Client{Transport: rightsTransport(func(r *http.Request) *http.Response {
		if r.URL.Host != "fixture.invalid" {
			t.Fatal("向当前测试上游之外的主机发送了请求")
		}
		return rightsResponse(200, `{"currentBalance":15,"consumptionRateHourly":0,"assignmentsCount":0}`)
	})}
	c, err := NewClient(ClientOptions{HTTPClient: hc, BaseURL: "https://fixture.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.GetCCUInfo(WithSubscriptionProbe(t.Context()), "fixture")
	if err != nil || info.SubscriptionStatus != "unavailable" || info.Hardware != nil {
		t.Fatal("自定义上游调用出错")
	}
}

func TestEntitlementsCLISDKIsolation(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil || strings.Contains(python, "WindowsApps") {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未安装 Python 3")
	}
	const fixtures = `
import os,sys,io,json,types
calls=[]
case=sys.argv[3]
class Provider:
    OAUTH2="native"
    ADC="adc"
if sys.argv[1]=="adc":
    os.environ["GOOGLE_APPLICATION_CREDENTIALS"]="unused-fixture"
else:
    os.environ.pop("GOOGLE_APPLICATION_CREDENTIALS",None)
class Response:
    def __init__(self):
        payload = b'{"error":{"details":[{"reason":"SERVICE_DISABLED"}]}}' if case=="denied" else b'{"tier":"SUBSCRIPTION_TIER_PRO_PLUS","ignored":"must-not-be-forwarded"}'
        self._buf = io.BytesIO(payload)
    def __enter__(self):return self
    def __exit__(self,*args):pass
    status_code=403 if case=="denied" else 200
    @property
    def raw(self):return self
    def read(self,n,**kwargs):
        return self._buf.read(n)
class Session:
    def get(self,url,**kwargs):
        calls.append("subscription")
        assert url=="https://colaboratory.googleapis.com/v1beta/subscription" and not kwargs["allow_redirects"]
        if case=="timeout":raise TimeoutError()
        return Response()
def credentials(provider):
    assert provider==sys.argv[1]
    return Session()
class Client:
    def __init__(self,prod,session):
        assert type(session) is Session
    def _issue_request(self,url,**kwargs):
        calls.append("usage")
        assert url=="https://colab.research.google.com/tun/m/ccu-info" and not kwargs["allow_redirects"]
        return {"currentBalance":0.006,"assignmentsCount":1,"consumptionRateHourly":1.96,"eligibleGpus":["G4","H100"],"ineligibleGpus":[],"eligibleTpus":["V6E1"],"ineligibleTpus":["must-not-be-forwarded"],"ignored":"must-not-be-forwarded"}
ns=types.SimpleNamespace
sys.modules["colab_cli"]=ns()
sys.modules["colab_cli.auth"]=ns(AuthProvider=Provider,get_credentials=credentials)
sys.modules["colab_cli.client"]=ns(Client=Client,Prod=ns)
`
	for _, tc := range []struct{ auth, action, mode, want string }{
		{"native", "probe", "ok", "SUBSCRIPTION_TIER_PRO_PLUS"},
		{"native", "usage", "ok", ""},
		{"native", "probe", "timeout", "unavailable"},
		{"native", "probe", "denied", "api_disabled"},
		{"adc", "probe", "ok", "SUBSCRIPTION_TIER_PRO_PLUS"},
	} {
		t.Run(tc.auth+"-"+tc.action+"-"+tc.mode, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), python, "-I", "-B", "-", tc.auth, tc.action, tc.mode)
			cmd.Stdin = strings.NewReader(fixtures + cliEntitlementsScript + `
assert calls==((["usage"] if sys.argv[1]=="native" else [])+(["subscription"] if sys.argv[2]=="probe" else []))
`)
			raw, err := cmd.Output()
			if err != nil || strings.Contains(string(raw), "must-not-be-forwarded") {
				t.Fatal("SDK 查询次数、字段白名单或认证环境异常", err)
			}
			result := strings.TrimSpace(string(raw))
			base := &CCUInfo{BalanceUnavailable: tc.auth == "adc"}
			got, err := parseCLIEntitlements(base, result, tc.action == "probe", nil)
			if err != nil || got.BalanceUnavailable != (tc.auth == "adc") || got.SubscriptionTier != "pro_plus" && tc.mode == "ok" && tc.action == "probe" || tc.mode != "ok" && got.SubscriptionStatus != tc.want {
				t.Fatal("SDK 子进程结果没有传回正确的账号订阅或用量状态")
			}
			if tc.auth == "native" {
				line, rest, _ := strings.Cut(result, "\n")
				info, err := parseCCUInfo([]byte(line))
				if err != nil || info.CurrentBalance != 0.006 || info.AssignmentsCount != 1 || info.ConsumptionRateHourly != 1.96 || !reflect.DeepEqual(info.Hardware, &HardwareEligibility{EligibleGPUs: []string{"G4", "H100"}, IneligibleGPUs: []string{}, EligibleTPUs: []string{"V6E1"}}) {
					t.Fatal("未保留 CLI 用量语义（4 位精度）和硬件清单")
				}
				result = strings.TrimSpace(rest)
			}
			if strings.Trim(result, `"`) != tc.want {
				t.Fatal("订阅查询失败或缺失时改变了档位")
			}
		})
	}
}
func TestEntitlementsCLICancellationAndMissingADC(t *testing.T) {
	p := fixtureCLIProfile(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.UsageWithEntitlements(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("取消后仍查询用量")
	}
	p.webADC = "missing"
	for _, ctx := range []context.Context{t.Context(), WithSubscriptionProbe(t.Context())} {
		info, err := p.UsageWithEntitlements(ctx)
		if err != nil || !info.BalanceUnavailable || info.SubscriptionTier != "" || info.Hardware != nil {
			t.Fatal("缺少网页授权时使用了其他环境的用量")
		}
	}
}

func TestEntitlementsTimeoutKeepsConfirmedUsage(t *testing.T) {
	info, err := parseCLIEntitlements(&CCUInfo{SubscriptionStatus: "unavailable"}, `{"currentBalance":10,"consumptionRateHourly":1.96,"assignmentsCount":1,"eligibleGpus":["L4"]}`, true, context.DeadlineExceeded)
	if err != nil || info.CurrentBalance != 10 || info.SubscriptionStatus != "unavailable" || info.Hardware == nil || info.Hardware.EligibleGPUs[0] != "L4" {
		t.Fatal("订阅超时导致已确认的用量丢失")
	}
	if _, err = parseCLIEntitlements(&CCUInfo{}, `{"http":401}`, true, nil); !errors.Is(err, ErrAuth) {
		t.Fatal("不能把认证失效当作未知档位成功")
	}
	if _, err = parseCLIEntitlements(&CCUInfo{}, `{"http":429}`, true, nil); !errors.Is(err, ErrRateLimit) {
		t.Fatal("不能吞掉真实用量的限流")
	}
}

func TestEntitlementsRejectReboundCLI(t *testing.T) {
	p := fixtureCLIProfile(t)
	previous := "prior@example.invalid"
	p.initialIdentity.Store(&previous)
	info, err := p.UsageWithEntitlements(t.Context())
	if !errors.Is(err, ErrCLIIdentityMismatch) || info != nil {
		t.Fatal("账号登记后身份改变，仍返回了另一账号的用量")
	}
}

func TestEntitlementsAccountReaderUsesSingleLease(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "sync-email", "first@example.invalid")
	writeCLIState(t, p, "sessions", "[first] node-first | Hardware: T4 | Shape: STANDARD | Variant: GPU")
	r := p.AccountReader("FIRST@example.invalid")
	info, err := r.UsageWithEntitlements(WithSyncInventory(t.Context()))
	if err != nil || info.AssignmentsCount != 1 {
		t.Fatalf("同步账户用量失败 %v", err)
	}
	writeCLIState(t, p, "sync-email", "second@example.invalid")
	writeCLIState(t, p, "sessions", "[second] node-other | Hardware: G4 | Shape: STANDARD | Variant: GPU")
	items, err := r.Sessions(t.Context())
	if err != nil || len(items) != 1 || items[0].Endpoint != "node-first" {
		t.Fatal("余额和清单不是同一账号快照")
	}
	if items, err = r.Sessions(t.Context()); !errors.Is(err, ErrCLIIdentityMismatch) || items != nil {
		t.Fatal("二次核对消失端点时没有再次核实登记邮箱")
	}
	if info, err = r.UsageWithEntitlements(t.Context()); !errors.Is(err, ErrCLIIdentityMismatch) || info != nil {
		t.Fatal("换绑后继承了错误账号的权限")
	}
	log, err := os.ReadFile(filepath.Join(p.home, "fixture-sync-commands"))
	if err != nil || strings.Join(strings.Fields(string(log)), " ") != "whoami usage sessions whoami whoami" {
		t.Fatal("应复用首次清单，不复用第二次核验")
	}
}

func TestEntitlementsIdleReaderDoesNotListSessions(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "sync-email", "first@example.invalid")
	r := p.AccountReader("first@example.invalid")
	info, err := r.UsageWithEntitlements(WithSubscriptionProbe(t.Context()))
	if err != nil || info.CurrentBalance != 15.2 {
		t.Fatal("授权或原有用量读取失败")
	}
	log, err := os.ReadFile(filepath.Join(p.home, "fixture-sync-commands"))
	if err != nil || strings.Join(strings.Fields(string(log)), " ") != "whoami usage" {
		t.Fatal("权益刷新重复核验或额外扫描了清单")
	}
}
