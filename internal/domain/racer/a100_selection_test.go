package racer

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestUnmeasurableA100StopsAfterVerifiedCleanup(t *testing.T) {
	alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		return &AllocateResult{AccountID: req.AccountID, RuntimeID: "owned", ColabEndpoint: "owned-endpoint", ManagedCLI: true, CLISessionName: "owner-session", Mode: "live", GPUType: "A100"}, nil
	}}
	env := newRacerTestEnv(t, alloc, nil)
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"A100-80GB"}, MaxAttempts: 3, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != "failed" || len(alloc.releasedSnapshot()) != 1 || len(task.Logs) == 0 || !strings.Contains(task.Logs[len(task.Logs)-1].Message, "显存") {
		t.Fatalf("遥测未知：状态 %s，已创后释放 %d 次", task.Status, len(alloc.releasedSnapshot()))
	}
}

func TestA100WinnerCorrectsScannedReferenceCapacity(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,vram_total_gb,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
	    VALUES('seen','seen','acc-r1','A100-40GB',40,'running','allocated','live',?,?,?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,owner_id,created_at) VALUES('task','test','running',?,?)", env.svc.eventSource, now); err != nil {
		t.Fatal(err)
	}
	res := &AllocateResult{PublicV1Beta: true, Mode: "live", GPUType: "A100-80GB", VerifiedVRAMGB: 79.16, VRAMTotalGB: 79.16, ColabEndpoint: "allocated"}
	winner := &winnerEntry{account: candidateAccount{id: "acc-r1", alias: "test"}, res: res}
	id, err := env.svc.persistWinnerNode(t.Context(), "task", winner, StartRacerRequest{}, false, 300, now)
	if err != nil || id != "seen" {
		t.Fatalf("采用已有实例 %q：%v", id, err)
	}
	var device string
	var gb float64
	if err := env.store.Reader().QueryRow("SELECT gpu_type,vram_total_gb FROM pool_nodes WHERE id=?", id).Scan(&device, &gb); err != nil {
		t.Fatal(err)
	}
	if device != res.GPUType || gb != res.VerifiedVRAMGB {
		t.Fatalf("辛苦抢到的 80G 被已有参考规格覆盖：%s %.2f", device, gb)
	}
}

func TestRaceChecksSelectedA100SizeBeforeRegisteringWinner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		priority []string
		hardware string
		gb       float64
		win      bool
	}{
		{"80 不接受 40", []string{"A100-80GB"}, "A100-40GB", 39.55, false},
		{"40 不接受 80", []string{"A100-40GB"}, "A100-80GB", 79.16, false},
		{"缺少实测显存", []string{"A100-40GB", "A100-80GB"}, "A100", 0, false},
		{"两档均选接受 40", []string{"A100-80GB", "A100-40GB"}, "A100-40GB", 39.55, true},
		{"历史混合 80 档", []string{"A100/H100-80GB"}, "A100-80GB", 79.16, true},
		{"历史混合拒绝 40", []string{"A100/H100-80GB"}, "A100-40GB", 39.55, false},
		{"历史无容量限制", []string{"A100/H100"}, "A100-40GB", 39.55, true},
		{"没选 A100", []string{"H100"}, "A100-80GB", 79.16, false},
		{"只选 A100 收到其他卡型", []string{"A100-80GB"}, "H100-80GB", 80, false},
		{"只选 G4 收到 T4", []string{"G4-Blackwell-96GB"}, "T4-16GB", 16, false},
		{"空设备名不能认作 T4", []string{"T4"}, "", 16, false},
		{"多卡优先级有 H100 保底", []string{"G4", "A100/H100"}, "H100-80GB", 80, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				return &AllocateResult{AccountID: req.AccountID, RuntimeID: "owned", ColabEndpoint: "owned-endpoint", CLISessionName: "owned-session", Mode: "live", GPUType: tc.hardware, VerifiedVRAMGB: tc.gb, VRAMTotalGB: tc.gb}, nil
			}}
			env := newRacerTestEnv(t, alloc, nil)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: tc.priority, MaxAttempts: 1, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			rel := alloc.releasedSnapshot()
			if tc.win {
				if task.Status != "succeeded" || len(rel) != 0 || task.WinnerVRAMGB == nil || *task.WinnerVRAMGB != tc.gb {
					t.Fatalf("有效显卡：状态 %s，释放 %d", task.Status, len(rel))
				}
			} else if task.Status != "failed" || task.DowngradeRejections != 1 || len(rel) != 1 || rel[0].AccountID != "acc-r1" || rel[0].ColabEndpoint != "owned-endpoint" || rel[0].CLISessionName != "owned-session" || !rel[0].EnforceDoubleCheck {
				t.Fatalf("不合所选规格：状态 %s，拦截 %d，释放 %d", task.Status, task.DowngradeRejections, len(rel))
			}
		})
	}
}

func TestA100MinVRAMUsesMeasuredTier(t *testing.T) {
	for _, tc := range []struct {
		label       string
		gb, minimum float64
	}{
		{"A100-80GB", 79.16, 80}, {"A100-40GB", 39.55, 40},
	} {
		t.Run(tc.label, func(t *testing.T) {
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				return &AllocateResult{AccountID: req.AccountID, RuntimeID: "owned", ColabEndpoint: "owned-endpoint", Mode: "live", GPUType: tc.label, VerifiedVRAMGB: tc.gb, VRAMTotalGB: tc.gb}, nil
			}}
			env := newRacerTestEnv(t, alloc, nil)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{tc.label}, MinVRAMGB: tc.minimum, MaxAttempts: 1, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" || task.WinnerVRAMGB == nil || *task.WinnerVRAMGB != tc.gb || len(alloc.releasedSnapshot()) != 0 {
				t.Fatalf("实测 %.2f 下限 %.0f，状态 %s，错误退卡 %d 次", tc.gb, tc.minimum, task.Status, len(alloc.releasedSnapshot()))
			}
			if allocationRejection([]string{tc.label}, tc.minimum+1, &AllocateResult{GPUType: tc.label, VerifiedVRAMGB: tc.gb}) == "" {
				t.Error("超过标称容量仍应拒绝")
			}
		})
	}
}
