// 本文件验证 S89 独立审计 P1-2（红线 2）：
// 桥接层的 ProbePublicCreateIntent、ConfirmPublicIntentAbsent 与 TryConfirmRuntimeAbsent
// 全部走严格非阻塞 .nexus-operation.lock 租约，持锁期间立即返回 colab.ErrCLIProfileBusy 绝不阻塞业务，
// 释放锁后正常完成结构化 404 与离线核验。
package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestS89_BridgeNonBlockingLockForAutoVerify(t *testing.T) {
	ctx := t.Context()
	const (
		accID     = "acc-s89-nblock"
		accEmail  = "s89-nblock@example.invalid"
		envID     = "cli-89018901890189018901890189018901"
		quotaProj = "colab-nexus-s89nb"
		pubRTID   = "nexus-s89-nb-404"
		tunnelEP  = "gpu-g4-s-s89-nb"
	)

	var ccuGap atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tokeninfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": accEmail,
				"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
			})
		case r.URL.Path == "/tun/m/ccu-info":
			if ccuGap.Load() {
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":1.79,"assignmentsCount":1,"eligibleGpus":["G4","T4"]}`))
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","T4"]}`))
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/v1beta/runtimes/"+pubRTID && r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"runtime not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
	seedS58ReadyQuotaProject(t, a, accID, quotaProj)

	dir, err := a.Accounts.NativeCLIProfile(ctx, accID)
	if err != nil || dir == "" {
		t.Fatalf("定位 CLI 目录失败：dir=%q err=%v", dir, err)
	}
	lockPath := filepath.Join(dir, ".nexus-operation.lock")
	lease, ok, err := colab.TryCLIEnvironmentLease(lockPath)
	if err != nil || !ok {
		t.Fatalf("预占 .nexus-operation.lock 失败：ok=%v err=%v", ok, err)
	}

	// 1) 持锁期间三路接口必须立即返回 ErrCLIProfileBusy，严禁阻塞！
	start := time.Now()
	if _, pErr := a.bridge.ProbePublicCreateIntent(ctx, accID, pubRTID); !errors.Is(pErr, colab.ErrCLIProfileBusy) {
		_ = lease.Close()
		t.Fatalf("持锁期 ProbePublicCreateIntent 期望返回 ErrCLIProfileBusy，实得=%v", pErr)
	}
	if _, cErr := a.bridge.ConfirmPublicIntentAbsent(ctx, accID, pubRTID); !errors.Is(cErr, colab.ErrCLIProfileBusy) {
		_ = lease.Close()
		t.Fatalf("持锁期 ConfirmPublicIntentAbsent 期望返回 ErrCLIProfileBusy，实得=%v", cErr)
	}
	if _, tErr := a.bridge.TryConfirmRuntimeAbsent(ctx, accID, tunnelEP); !errors.Is(tErr, colab.ErrCLIProfileBusy) {
		_ = lease.Close()
		t.Fatalf("持锁期 TryConfirmRuntimeAbsent 期望返回 ErrCLIProfileBusy，实得=%v", tErr)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		_ = lease.Close()
		t.Fatalf("非阻塞租约耗时异常过长（疑似走阻塞锁）：%v", elapsed)
	}

	// 2) 释放文件锁后，三路接口正常完成结构化 404 与离线确认。
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	probed, pErr := a.bridge.ProbePublicCreateIntent(ctx, accID, pubRTID)
	if pErr != nil || probed != nil {
		t.Fatalf("释锁后结构化 404 探查应返回 (nil,nil)，实得 probed=%+v err=%v", probed, pErr)
	}
	absentPub, cErr := a.bridge.ConfirmPublicIntentAbsent(ctx, accID, pubRTID)
	if cErr != nil || !absentPub {
		t.Fatalf("释锁后 ConfirmPublicIntentAbsent 应返回 (true,nil)，实得 absent=%v err=%v", absentPub, cErr)
	}
	absentEP, tErr := a.bridge.TryConfirmRuntimeAbsent(ctx, accID, tunnelEP)
	if tErr != nil || !absentEP {
		t.Fatalf("释锁后完整用量背书一致时 TryConfirmRuntimeAbsent 应返回 (true,nil)，实得 absent=%v err=%v", absentEP, tErr)
	}

	// 3) 反向防假安全门禁：传统无 pubID 端点当官方用量存在缺口或无可用背书（UsesWebADC/info==nil/BalanceUnavailable）时，
	// 严禁仅凭空 ListAssignments 误判离线，必须保守返回 (false, nil)。
	ccuGap.Store(true)
	absentWhenGap, gapErr := a.bridge.TryConfirmRuntimeAbsent(ctx, accID, tunnelEP)
	if gapErr != nil || absentWhenGap {
		t.Fatalf("红线 5 违背：传统端点官方用量存在未定位缺口时严禁判离线，实得 absent=%v err=%v", absentWhenGap, gapErr)
	}
	if legacyCLIAbsenceEndorsed("", true, &colab.CCUInfo{AssignmentsCount: 0}, 0) {
		t.Fatal("红线 5 违背：UsesWebADC 传统通道缺少官方用量背书时严禁判离线")
	}
	if legacyCLIAbsenceEndorsed("", false, nil, 0) {
		t.Fatal("红线 5 违背：info==nil 时传统端点严禁判离线")
	}
	if legacyCLIAbsenceEndorsed("", false, &colab.CCUInfo{BalanceUnavailable: true}, 0) {
		t.Fatal("红线 5 违背：BalanceUnavailable==true 时传统端点严禁判离线")
	}
	if legacyCLIAbsenceEndorsed("", false, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 0}, 0) {
		t.Fatal("红线 5 违背：官方计数与可见清单数不等时传统端点严禁判离线")
	}
	if !legacyCLIAbsenceEndorsed("nexus-pub-verified-404", true, nil, 0) {
		t.Fatal("已通过公开接口结构化 404 双确认的 pubID 端点应放行离线判定")
	}
}
