package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestAPIAllocationDoesNotGuessA100VRAM(t *testing.T) {
	for _, protocol := range []string{"公开 API", "旧申请 API"} {
		t.Run(protocol, func(t *testing.T) {
			public := protocol == "公开 API"
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case public && r.URL.Path == "/v1beta/runtimespecs":
					w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"A100","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				case public && r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
					w.Write([]byte(`{"done":true}`))
				case public && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
					json.NewEncoder(w).Encode(map[string]any{"name": strings.TrimPrefix(r.URL.Path, "/v1beta/"), "runtimeSpec": map[string]string{"variant": "VARIANT_GPU", "accelerator": "A100", "shape": "SHAPE_STANDARD"}, "connectionInfo": map[string]string{"url": "https://test.invalid", "token": "fixture", "expireTime": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}})
				case !public && r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
					w.Write([]byte(`{"token":"fixture"}`))
				case !public && r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
					w.Write([]byte(`{"endpoint":"new-a100","accelerator":"A100","runtimeProxyInfo":{"url":"https://test.invalid","token":"fixture"}}`))
				default:
					t.Errorf("意外的模拟云端操作 %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer provider.Close()
			client, err := colab.NewClient(colab.ClientOptions{PublicV1Beta: public, BaseURL: provider.URL, HTTPClient: provider.Client()})
			if err != nil {
				t.Fatal(err)
			}
			res, err := allocateWithColabClient(t.Context(), client, "fixture", racer.AllocateRequest{AccountID: "owner", GPUPriority: []string{"A100-80GB"}})
			if err != nil {
				t.Fatal(err)
			}
			if res == nil || res.ColabEndpoint == "" || res.GPUType != "A100" || res.VerifiedVRAMGB != 0 {
				t.Fatalf("分配回执没有保留未核对状态")
			}
		})
	}
}

func TestCLIAllocationDoesNotGuessA100VRAM(t *testing.T) {
	dir := privateCLITempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := colab.NewCLIProfile(exe, dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := allocateCLI(t.Context(), profile, racer.AllocateRequest{AccountID: "owner", GPUPriority: []string{"A100-80GB"}})
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.CLISessionName == "" || res.ColabEndpoint == "" || res.GPUType != "A100" || res.VerifiedVRAMGB != 0 {
		t.Fatal("未读取设备遥测前应保留实例标识和未分档的 A100")
	}
}

func TestLegacyAllocationRequiresHardwareEvidenceForItsOwnEndpoint(t *testing.T) {
	for _, tc := range []struct{ name, remote, inventory, want string }{
		{"缺失时只采信本实例", "", `{"assignments":[{"accelerator":"G4","endpoint":"other"},{"accelerator":"L4","endpoint":"owned"}]}`, "L4-24GB"},
		{"空回执不能变为 T4", "", `{"assignments":[{"accelerator":"T4","endpoint":"other"}]}`, ""},
		{"同端点清单矛盾", "", `{"assignments":[{"accelerator":"T4","endpoint":"owned"},{"accelerator":"L4","endpoint":"owned"}]}`, ""},
		{"未知型号不能变为 T4", "P100", "", "P100"},
		{"标准回执无需补查", "T4", "", "T4-16GB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
					w.Write([]byte(`{"token":"fixture"}`))
				case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
					json.NewEncoder(w).Encode(map[string]string{"endpoint": "owned", "accelerator": tc.remote})
				case r.URL.Path == "/tun/m/assignments" && tc.inventory != "":
					w.Write([]byte(tc.inventory))
				default:
					t.Errorf("意外的模拟云端操作 %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer provider.Close()
			client, err := colab.NewClient(colab.ClientOptions{BaseURL: provider.URL, HTTPClient: provider.Client()})
			if err != nil {
				t.Fatal(err)
			}
			res, err := allocateWithColabClient(t.Context(), client, "fixture", racer.AllocateRequest{AccountID: "owner", GPUPriority: []string{"T4"}})
			if err != nil || res == nil || res.ColabEndpoint != "owned" {
				t.Fatalf("缺少分配回执: %v", err)
			}
			if res.GPUType != tc.want {
				t.Fatalf("取得型号 %q，期望 %q", res.GPUType, tc.want)
			}
		})
	}
}

func TestA100TierRequiresMatchingDeviceNameAndUsableMemory(t *testing.T) {
	for _, tc := range []struct {
		reading, wantLabel string
		wantGB             float64
	}{
		{"40320, 0, 0, 30, NVIDIA A100-SXM4-40GB", "A100-40GB", 39.38},
		{"81000, 0, 0, 30, NVIDIA A100-SXM4-80GB", "A100-80GB", 79.1},
		{"40320, 0, 0, 30, NVIDIA A100-SXM4-80GB", "A100", 0},
		{"81000, 0, 0, 30, NVIDIA H100 PCIe", "A100", 0},
		{"10000, 0, 0, 30, NVIDIA A100", "A100", 0},
		{"__NEXUS_DISK__\n/dev/sda1 195G 10G 185G 5% /", "A100", 0},
	} {
		res := &racer.AllocateResult{GPUType: "A100", ColabEndpoint: "owned", CLISessionName: "owner-session"}
		applyA100Telemetry(res, colab.ParseTelemetryProbeOutput(tc.reading))
		if res.GPUType != tc.wantLabel || res.VerifiedVRAMGB != tc.wantGB || res.VRAMTotalGB != tc.wantGB || res.ColabEndpoint != "owned" || res.CLISessionName != "owner-session" {
			t.Errorf("观测 %q 返回档位 %s / %.2f GB", tc.reading, res.GPUType, res.VerifiedVRAMGB)
		}
	}
}
