package racer

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS59ReviewP1ClaimForRoundResetBindingClearsEndpointAndOperation 验证审查项 P1（racer 侧）：
//  1. 普通增量补写（ResetBinding=false）传入空 Endpoint/Operation 时，继续保留既有持久化值；
//  2. 显式重置绑定（ResetBinding=true）时，必须真正清空内存与 SQLite review_json 检查点中的
//     Endpoint 与 Operation，且 ResetBinding 自身不写入持久化 JSON。
func TestS59ReviewP1ClaimForRoundResetBindingClearsEndpointAndOperation(t *testing.T) {
	ctx := t.Context()
	env := newRacerTestEnv(t, &scriptedAllocator{}, nil)

	const taskID = "race-s59-p1-reset"
	now := env.svc.nowUTC().Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (id, name, status, mode, max_attempts, owner_id, created_at)
		VALUES (?, 'P1线索重置测试', 'running', 'live', 0, '', ?)`,
		taskID, now,
	); err != nil {
		t.Fatalf("插入测试抢卡任务失败：%v", err)
	}

	c := newContinuousRun(ctx, env.svc, taskID, "live", "")
	defer c.close()

	// 1. 异步通道先写入临时 Endpoint 与后台 Operation。
	firstClaim := ReviewClaim{
		Kind:        "cli",
		Name:        "nexus-p1-01",
		Endpoint:    "nexus-p1-01",
		Operation:   "operations/op-p1-01",
		Accelerator: "G4",
		ObservedAt:  time.Now().UTC(),
	}
	if err := c.claimForRound("acc-r1", firstClaim, false); err != nil {
		t.Fatalf("首次写入异步线索失败：%v", err)
	}

	// 2. 普通增量补写（ResetBinding=false）传空 Endpoint/Operation 时必须继续保留旧值。
	if err := c.claimForRound("acc-r1", ReviewClaim{
		Kind:        "cli",
		Name:        "nexus-p1-01",
		Accelerator: "G4",
	}, false); err != nil {
		t.Fatalf("普通增量补写失败：%v", err)
	}
	gotBefore := c.record("acc-r1").Claims
	if len(gotBefore) != 1 || gotBefore[0].Endpoint != "nexus-p1-01" || gotBefore[0].Operation != "operations/op-p1-01" {
		t.Fatalf("普通增量补写不应误清空已有绑定：%+v", gotBefore)
	}

	// 3. 异步降级同步前触发显式重置（ResetBinding=true）：必须彻底清空内存与持久化 review_json 的 Endpoint 与 Operation。
	if err := c.claimForRound("acc-r1", ReviewClaim{
		Kind:         "cli",
		Name:         "nexus-p1-01",
		Endpoint:     "",
		Operation:    "",
		Accelerator:  "G4",
		ResetBinding: true,
	}, false); err != nil {
		t.Fatalf("重置异步绑定失败：%v", err)
	}

	gotAfter := c.record("acc-r1").Claims
	if len(gotAfter) != 1 || gotAfter[0].Endpoint != "" || gotAfter[0].Operation != "" || gotAfter[0].ResetBinding {
		t.Fatalf("P1 复现：内存线索未真正清空 Endpoint/Operation 或残留 ResetBinding：%+v", gotAfter)
	}

	var rawReview string
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE id = ?`, taskID).Scan(&rawReview); err != nil {
		t.Fatalf("读取持久化 review_json 失败：%v", err)
	}
	if strings.Contains(rawReview, "ResetBinding") || strings.Contains(rawReview, "reset_binding") {
		t.Fatalf("ResetBinding 不应落盘到持久化 JSON：%s", rawReview)
	}
	var persisted reviewCheckpoint
	if err := json.Unmarshal([]byte(rawReview), &persisted); err != nil {
		t.Fatalf("解析持久化 review_json 失败：%v raw=%s", err, rawReview)
	}
	accState, ok := persisted.Accounts["acc-r1"]
	if !ok || len(accState.Claims) != 1 {
		t.Fatalf("持久化检查点缺少目标线索：%+v", persisted.Accounts)
	}
	if accState.Claims[0].Endpoint != "" || accState.Claims[0].Operation != "" {
		t.Fatalf("P1 复现：持久化 review_json 仍残留旧异步 Endpoint/Operation：%+v", accState.Claims[0])
	}
}

// TestS59ReviewP2TooManyKeywordsAndCombinedErrorDefenses 验证审查项 P2-1 与 P2-2：
//  1. P2-1：maximum runtime / maximum assignment 与 ErrTooManyAssignments 均精准展示活跃实例数量已达上限；
//  2. P2-2：组合错误同时包含 RuntimeOperationError 与 ErrRuntimeCleanupUnconfirmed / 代理断流时，
//     isUpstreamBusinessResponseErr 绝不返回 true，formatProbeError 绝不被云端无库存文案覆盖。
func TestS59ReviewP2TooManyKeywordsAndCombinedErrorDefenses(t *testing.T) {
	t.Run("P2_1_活跃实例上限关键字与ErrTooManyAssignments同步", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{
				name: "maximum_runtime",
				err:  &colab.RuntimeOperationError{Code: 9, Message: "Reached maximum runtime count for user"},
			},
			{
				name: "maximum_assignment",
				err:  &colab.RuntimeOperationError{Code: 9, Message: "User exceeded maximum assignment quota"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if !errors.Is(tc.err, colab.ErrTooManyAssignments) {
					t.Fatalf("协议层应将 %s 识别为 ErrTooManyAssignments", tc.name)
				}
				gotStruct := formatProbeError(tc.err)
				if !strings.Contains(gotStruct, "活跃实例数量已达上限") || !strings.Contains(gotStruct, "Google RPC 9") {
					t.Fatalf("P2-1 复现：formatProbeError(%s) 未识别为活跃实例上限：%q", tc.name, gotStruct)
				}
				gotText := FormatProbeErrorCN(tc.err.Error())
				if !strings.Contains(gotText, "活跃实例数量已达上限") || !strings.Contains(gotText, "Google RPC 9") {
					t.Fatalf("P2-1 复现：FormatProbeErrorCN(%s) 未识别为活跃实例上限：%q", tc.name, gotText)
				}
			})
		}
	})

	t.Run("P2_2_组合错误中待核对与代理断流不被操作错误覆盖", func(t *testing.T) {
		opNoCap := &colab.RuntimeOperationError{
			Code:    9,
			Message: "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
			Reasons: []string{"NO_RUNTIMES"},
		}

		unconfirmedCombined := errors.Join(opNoCap, colab.ErrRuntimeCleanupUnconfirmed)
		if isUpstreamBusinessResponseErr(unconfirmedCombined, true) {
			t.Fatal("P2-2 复现：包含 ErrRuntimeCleanupUnconfirmed 的组合错误绝不应被判为健康上游业务回执")
		}
		gotUnconfirmed := formatProbeError(unconfirmedCombined)
		if strings.Contains(gotUnconfirmed, "谷歌云端返回无库存") {
			t.Fatalf("P2-2 复现：包含 ErrRuntimeCleanupUnconfirmed 的组合错误不应被覆写为无库存：%q", gotUnconfirmed)
		}

		proxyCombined := errors.Join(opNoCap, colab.ErrCLIProxyFailed)
		if isUpstreamBusinessResponseErr(proxyCombined, true) {
			t.Fatal("P2-2 复现：包含 ErrCLIProxyFailed 的组合错误绝不应被判为健康上游业务回执")
		}
		gotProxy := formatProbeError(proxyCombined)
		if strings.Contains(gotProxy, "谷歌云端返回无库存") {
			t.Fatalf("P2-2 复现：包含 ErrCLIProxyFailed 的组合错误不应被覆写为无库存：%q", gotProxy)
		}
	})
}
