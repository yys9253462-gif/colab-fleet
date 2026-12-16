package accounts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func rightsOf(t *testing.T, a AccountOut) map[string]any {
	t.Helper()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal("账号序列化失败")
	}
	var wrapper struct {
		Rights map[string]any `json:"entitlements"`
	}
	if json.Unmarshal(raw, &wrapper) != nil {
		t.Fatal("账号反序列化失败")
	}
	return wrapper.Rights
}
func TestEntitlementLegacyAccountUsesRealEligibility(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			fmt.Fprint(w, `{"currentBalance":384.39,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","A100","L4","T4"],"ineligibleGpus":["H100"],"eligibleTpus":["V6E1","V5E1"]}`)
		case "/tun/m/assignments":
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/v1beta/subscription":
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":{"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(_ string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	}))
	a, err := s.CreateAccount(t.Context(), AccountCreateInput{Alias: "测试", Email: "eligibility@example.invalid", Tier: "pro_plus", Role: "compute", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncAccount(t.Context(), a.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	list, err := s.ListAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	single, err := s.GetAccount(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []AccountOut{res.Account, list.Items[0], *single} {
		e := rightsOf(t, got)
		if fmt.Sprint(e["ineligible_gpus"]) != "[H100]" || e["hardware_fresh"] != true || got.RecommendedGPU == nil || *got.RecommendedGPU == "H100-80GB" || got.CUBalance != 384.39 {
			t.Error("实测硬件名单缺失、推荐了不可用的 H100 或余额异常")
		}
		if e["google_ai_source"] != "unknown" || e["google_ai_plan"] != nil {
			t.Error("本地档位不能当作 Google AI 套餐")
		}
	}
}
func TestAccountPlanManualAndClear(t *testing.T) {
	s, _, _, _ := newTestEnv(t, core.ModeSimulation)
	a, err := s.CreateAccount(t.Context(), AccountCreateInput{Alias: "测试", Email: "plan@example.invalid", Tier: "free", CUBalance: 2500}, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"ultra_20x", "auto", "pro", "plus", "ultra_5x", "none", "bad"} {
		var input AccountUpdateInput
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"google_ai_plan":%q}`, v)), &input); err != nil {
			t.Fatal(err)
		}
		_, err := s.UpdateAccount(t.Context(), a.ID, input, "admin")
		if v == "bad" {
			if err == nil {
				t.Error("不应接受无效套餐")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.GetAccount(t.Context(), a.ID)
		if err != nil {
			t.Fatal(err)
		}
		e := rightsOf(t, *got)
		if v == "auto" {
			if e["google_ai_source"] != "unknown" || e["google_ai_plan"] != nil {
				t.Error("清除手工标记后没有恢复未确认状态")
			}
		} else if e["google_ai_source"] != "manual" || e["google_ai_plan"] != v {
			t.Errorf("未保存套餐 %s", v)
		}
		if got.Tier != "free" || got.CUBalance != 2500 {
			t.Error("手动套餐影响了本地档位或余额")
		}
	}
}

func TestAccountPlanTransferKeepsLabelButNotHardware(t *testing.T) {
	s, st, _, _ := newTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	a, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "迁移", Email: "move@example.invalid", Tier: "pro", Role: "compute"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	plan := "ultra_20x"
	if _, err = s.UpdateAccount(ctx, a.ID, AccountUpdateInput{GoogleAIPlan: &plan}, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec(`UPDATE accounts SET colab_entitlements='{"hardware_status":"ok","eligible_gpus":["H100"]}' WHERE id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	data, err := s.ExportCredentials(ctx, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	dst, store, _, _ := newTestEnv(t, core.ModeSimulation)
	_, err = dst.ImportCredentials(ctx, CredentialImportInput{Bundle: data.Bundle}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var restored, official string
	if err = store.Reader().QueryRow("SELECT google_ai_plan,colab_entitlements FROM accounts WHERE alias='迁移'").Scan(&restored, &official); err != nil || restored != plan || official != "{}" {
		t.Fatalf("手动标注未跨面板保留或错误复制官方清单，%v", err)
	}
}
