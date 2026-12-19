// 本文件对 v2.2.27 模型训练与 64 位权重迁移修复项（P1-09、P1-36、P1-37、P1-38）执行全量真实行为回归验证：
// 1. P1-09：优雅停机取消 save()/prepare() 根上下文、迅速收敛并保留 saving 状态供重启断点续传；多控制面归属心跳防跨副本误杀；
// 2. P1-36：训练启动前原子校验节点独占锁与活跃部署冲突，导出 HasActiveTrainingOnNode 跨模块互斥查询；
// 3. P1-37：0029 双库兼容 BIGINT 迁移在 SQLite 升降级幂等、通过 PostgreSQL 方言守卫并无损存取 4~8 GiB 64 位权重字节数；
// 4. P1-38：允许取消卡住的 preparing 任务立即释放节点；finishArchive 写库失败退避重试自愈，已归档后写库失败仅重试回执。
package training

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type v27TestVoiceRegistry struct {
	gw *gateway.Service
}

func (a v27TestVoiceRegistry) ValidateVoiceName(ctx context.Context, name string) (string, error) {
	return a.gw.ValidateVoiceName(ctx, name)
}

func (a v27TestVoiceRegistry) RegisterTrainedVoice(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error) {
	v, err := a.gw.RegisterTrainedVoice(ctx, id, name, note, model, sample)
	return VoiceProfileRef{ID: v.ID, Name: v.Name}, err
}

func (a v27TestVoiceRegistry) VoiceLoraDir(id string) string { return a.gw.VoiceLoraDir(id) }

func makeTestWAV(seconds float64, rate int) []byte {
	data := make([]byte, int(seconds*float64(rate))*2)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(data)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}

type v27NodeStub struct {
	mu           sync.Mutex
	exportCalls  atomic.Int32
	onUpload     func(ctx context.Context, path string) error
	onPrep       func(ctx context.Context) (string, error)
	onExport     func(ctx context.Context) (string, error)
	onDownload   func(ctx context.Context, path string, w io.Writer) error
	weightData   []byte
	configData   []byte
	sampleData   []byte
	drivePathOut string
}

func newV27NodeStub() *v27NodeStub {
	return &v27NodeStub{
		weightData: []byte("LORA-WEIGHTS"),
		configData: []byte(`{"r":32}`),
		sampleData: makeTestWAV(1, 16000),
	}
}

func (n *v27NodeStub) ExecNodeCommand(ctx context.Context, _, cmd string, _ time.Duration) (string, string, int, error) {
	switch {
	case strings.Contains(cmd, "voice_train.py prep "):
		if n.onPrep != nil {
			out, err := n.onPrep(ctx)
			return out, "", 0, err
		}
		parts := make([]string, 12)
		for i := range parts {
			parts[i] = fmt.Sprintf(`{"idx":%d,"start":0,"end":3,"text":"测试第%d句"}`, i, i)
		}
		return resultMark + `{"ok":true,"total_sec":90,"segments":[` + strings.Join(parts, ",") + "]}\n", "", 0, nil
	case strings.Contains(cmd, "voice_train.py train "):
		return resultMark + `{"ok":true,"steps":200,"batch":2}` + "\n", "", 0, nil
	case strings.Contains(cmd, "voice_train.py status "):
		return resultMark + `{"ok":true,"state":"running","step":10,"total":200,"loss":0.5}` + "\n", "", 0, nil
	case strings.Contains(cmd, "voice_train.py export "):
		n.exportCalls.Add(1)
		if n.onExport != nil {
			out, err := n.onExport(ctx)
			return out, "", 0, err
		}
		driveField := ""
		if n.drivePathOut != "" {
			driveField = fmt.Sprintf(`"drive_path":%q,`, n.drivePathOut)
		}
		return fmt.Sprintf(`%s{"ok":true,%s"files":{"lora_weights.safetensors":{"size":%d},"lora_config.json":{"size":%d},"sample.wav":{"size":%d}}}`+"\n",
			resultMark, driveField, len(n.weightData), len(n.configData), len(n.sampleData)), "", 0, nil
	case strings.Contains(cmd, "voice_train.py cancel "), strings.Contains(cmd, "voice_train.py cleanup "):
		return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
	}
	return "", "", 0, errors.New("未知测试命令")
}

func (n *v27NodeStub) UploadToNode(ctx context.Context, _, path string, r io.Reader) error {
	if n.onUpload != nil {
		return n.onUpload(ctx, path)
	}
	_, err := io.Copy(io.Discard, r)
	return err
}

func (n *v27NodeStub) DownloadFromNode(ctx context.Context, _, path string, w io.Writer) error {
	if n.onDownload != nil {
		return n.onDownload(ctx, path, w)
	}
	switch {
	case strings.HasSuffix(path, "lora_weights.safetensors"):
		_, err := w.Write(n.weightData)
		return err
	case strings.HasSuffix(path, "lora_config.json"):
		_, err := w.Write(n.configData)
		return err
	case strings.HasSuffix(path, "sample.wav"):
		_, err := w.Write(n.sampleData)
		return err
	}
	return errors.New("未找到测试文件")
}

func setupV27TrainingFixture(t *testing.T, node NodeOps) (*Service, *gateway.Service, *db.Store, string) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dir, "v27_train.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	for _, stmt := range []string{
		`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at)
		 VALUES ('acc-v27', '测试账号', 'v27@example.test', 'pro_plus', 'compute', 'active', 100, 100, 1, '` + now + `', '` + now + `')`,
		`INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, gpu_util_percent,
		 cu_per_hour, status, endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-v27', '测试训练卡', 'colab', 'acc-v27', 'G4', 96, 0, 200, 0, 0, 12, 'running', '', 'live', 0, '` + now + `', '` + now + `', '` + now + `')`,
		`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, params_json, model_name, mode, created_at)
		 VALUES ('dep-vox', 'model-voxcpm2', 'VoxCPM2', 'node-v27', 'running', '{"port":8091}', 'openbmb/VoxCPM2', 'live', '` + now + `')`,
	} {
		if _, err := store.SQL.Exec(stmt); err != nil {
			t.Fatalf("初始化测试数据失败: %v", err)
		}
	}
	gw := gateway.NewService(store, gateway.WithVoiceLoras(filepath.Join(dir, "voice_loras"), nil))
	svc := NewService(store, node, nil, v27TestVoiceRegistry{gw: gw}, dir, core.ModeLive)
	t.Cleanup(svc.Shutdown)
	return svc, gw, store, dir
}

func waitJobStatus(t *testing.T, svc *Service, id, want string) Job {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		j, err := svc.Get(t.Context(), id)
		if err == nil && j.Status == want {
			return j
		}
		if err == nil && j.Status == StatusFailed && want != StatusFailed {
			t.Fatalf("任务意外失败: %s", j.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}
	j, _ := svc.Get(t.Context(), id)
	t.Fatalf("等待任务进入 %s 超时，当前 %s (error=%q)", want, j.Status, j.Error)
	return j
}

// TestV27TrainingGracefulShutdownPreservesSavingAndResumes 验证 P1-09：
// 在导出与下载权重中途触发优雅停机，服务迅速收敛且保留 saving 状态与释放租约，重启后完整断点续传至 done。
func TestV27TrainingGracefulShutdownPreservesSavingAndResumes(t *testing.T) {
	for _, stage := range []string{"导出中停机", "下载权重中停机"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			node := newV27NodeStub()
			svc, gw, store, dir := setupV27TrainingFixture(t, node)
			now := core.UTCNowISO()
			jobID := "train-a1b2c3d4e5f6"
			if _, err := store.SQL.Exec(
				`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
				 VALUES (?, 'voice', 'voxcpm2', 'zh', '停机续传音色', 'node-v27', 'saving', 1, 0, ?, ?)`,
				jobID, now, now,
			); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(svc.jobDir(jobID), 0o700); err != nil {
				t.Fatal(err)
			}

			entered := make(chan struct{})
			if stage == "导出中停机" {
				node.onExport = func(execCtx context.Context) (string, error) {
					close(entered)
					<-execCtx.Done()
					// 即使底层返回模拟的隧道已断错误，只要处于优雅停机，也绝不能覆写为 failed。
					return "", errors.New("tunnel closed during shutdown")
				}
			} else {
				node.onDownload = func(dlCtx context.Context, path string, w io.Writer) error {
					if strings.HasSuffix(path, "lora_weights.safetensors") {
						close(entered)
						<-dlCtx.Done()
						return dlCtx.Err()
					}
					_, err := w.Write(node.sampleData)
					return err
				}
			}

			svc.Start(ctx)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatalf("归档流程未进入阶段: %s", stage)
			}

			// 模拟应用层先发非阻塞 BeginShutdown，再限期收敛 ShutdownWithTimeout。
			startStop := time.Now()
			svc.BeginShutdown()
			if !svc.ShutdownWithTimeout(2 * time.Second) {
				t.Fatal("训练服务在优雅停机时未能按时收敛退出")
			}
			if elapsed := time.Since(startStop); elapsed > time.Second {
				t.Fatalf("优雅停机收敛过慢，耗时 %v", elapsed)
			}

			// 核心断言：数据库仍严格保持 saving 状态，绝未被覆写为 failed，且已清空 owner_id 供重启立即续传。
			paused, err := svc.Get(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if paused.Status != StatusSaving {
				t.Fatalf("优雅停机破坏了断点续传：期望保留 %s，实际变为 %s (error=%q)", StatusSaving, paused.Status, paused.Error)
			}
			var ownerID string
			if err := store.SQL.QueryRow(`SELECT COALESCE(owner_id, '') FROM training_jobs WHERE id = ?`, jobID).Scan(&ownerID); err != nil {
				t.Fatal(err)
			}
			if ownerID != "" {
				t.Fatalf("优雅停机退出后应主动释放 owner_id 租约，实际残留 %q", ownerID)
			}

			// 解除阻塞并模拟新进程重启恢复，应完整收尾为 done。
			node.onExport = nil
			node.onDownload = nil
			restarted := NewService(store, node, nil, v27TestVoiceRegistry{gw: gw}, dir, core.ModeLive)
			t.Cleanup(restarted.Shutdown)
			restarted.Start(ctx)
			done := waitJobStatus(t, restarted, jobID, StatusDone)
			if done.VoiceID == "" || done.LoraBytes != int64(len(node.weightData)) {
				t.Fatalf("重启断点续传后的归档信息不完整: %+v", done)
			}
		})
	}
}

// TestV27TrainingMultiControlOwnershipPreventsCrossKill 验证 P1-09 多控制面并发防误杀与失联回收。
func TestV27TrainingMultiControlOwnershipPreventsCrossKill(t *testing.T) {
	ctx := t.Context()
	nodeA := newV27NodeStub()
	svcA, gw, store, dir := setupV27TrainingFixture(t, nodeA)
	svcA.SetInstanceID("ctrl-replica-a")
	svcA.SetClusterOwnership(true)

	// 让副本 A 的 preparing 卡在切句阶段，保持活跃租约。
	prepStarted := make(chan struct{})
	prepRelease := make(chan struct{})
	nodeA.onPrep = func(prepCtx context.Context) (string, error) {
		close(prepStarted)
		select {
		case <-prepCtx.Done():
			return "", prepCtx.Err()
		case <-prepRelease:
			parts := make([]string, 12)
			for i := range parts {
				parts[i] = fmt.Sprintf(`{"idx":%d,"start":0,"end":3,"text":"多副本句%d"}`, i, i)
			}
			return resultMark + `{"ok":true,"total_sec":90,"segments":[` + strings.Join(parts, ",") + "]}\n", nil
		}
	}

	jobPrep, err := svcA.Create(ctx, CreateInput{
		Name:     "多副本准备音色",
		NodeID:   "node-v27",
		AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000)),
	})
	if err != nil {
		t.Fatalf("副本 A 创建准备任务失败: %v", err)
	}
	select {
	case <-prepStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("副本 A 未进入切句准备阶段")
	}

	// 同时写入一条归属副本 A 且心跳新鲜的 saving 任务（位于另一节点）。
	now := core.UTCNowISO()
	savingID := "train-b1b2b3b4b5b6"
	if _, err := store.SQL.Exec(
		`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, owner_id, owner_heartbeat_at, created_at, updated_at)
		 VALUES (?, 'voice', 'voxcpm2', 'zh', '副本A归档中', 'node-v27', 'saving', 1, 'ctrl-replica-a', ?, ?, ?)`,
		savingID, now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	// 副本 B 启动恢复：必须严格跳过副本 A 仍持有新鲜心跳的 preparing 与 saving 任务！
	nodeB := newV27NodeStub()
	svcB := NewService(store, nodeB, nil, v27TestVoiceRegistry{gw: gw}, dir, core.ModeLive)
	t.Cleanup(svcB.Shutdown)
	svcB.SetInstanceID("ctrl-replica-b")
	svcB.SetClusterOwnership(true)
	svcB.Start(ctx)

	gotPrep, err := svcB.Get(ctx, jobPrep.ID)
	if err != nil || gotPrep.Status != StatusPreparing {
		t.Fatalf("副本 B 重启误杀了副本 A 进行中的 preparing 任务: status=%s err=%v", gotPrep.Status, err)
	}
	if nodeB.exportCalls.Load() != 0 {
		t.Fatalf("副本 B 不应重复接管副本 A 活跃的 saving 任务，实际导出 %d 次", nodeB.exportCalls.Load())
	}

	// 释放副本 A 准备任务顺利进入 review。
	close(prepRelease)
	waitJobStatus(t, svcA, jobPrep.ID, StatusReview)

	// 模拟另一失联副本 C 的过期 preparing 任务（心跳超时 10 分钟），副本 B 触发 RecoverStaleJobs 应精准回收。
	staleID := "train-c1c2c3c4c5c6"
	staleTime := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	if _, err := store.SQL.Exec(
		`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, owner_id, owner_heartbeat_at, created_at, updated_at,owner_token)
		 VALUES (?, 'voice', 'voxcpm2', 'zh', '失联副本任务', 'node-v27', 'preparing', 'ctrl-dead-c', ?, ?, ?, 'prep-dead-c')`,
		staleID, staleTime, staleTime, staleTime,
	); err != nil {
		t.Fatal(err)
	}
	svcB.RecoverStaleJobs(ctx)
	staleGot, err := svcB.Get(ctx, staleID)
	if err != nil || staleGot.Status != StatusFailed || !strings.Contains(staleGot.Error, "失联") {
		t.Fatalf("心跳超时的失联 preparing 任务未被安全回收: %+v err=%v", staleGot, err)
	}
}

// TestV27TrainingNodeLockActiveDeployMutexAndHasActive 验证 P1-36：
// 独占锁与活跃冲突部署在 reserveNode 事务内拦截，且 HasActiveTrainingOnNode 精确反映活跃训练状态。
func TestV27TrainingNodeLockActiveDeployMutexAndHasActive(t *testing.T) {
	ctx := t.Context()
	node := newV27NodeStub()
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	audio := base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000))

	// 初始无活跃训练。
	active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27")
	if err != nil || active {
		t.Fatalf("初始不应存在活跃训练: active=%v err=%v", active, err)
	}

	// 1. 节点被独占锁定时，新建训练必须在事务内被 ErrConflict 拦截。
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET lock_holder = 'agent-exclusive' WHERE id = 'node-v27'`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, CreateInput{Name: "被锁卡测试", NodeID: "node-v27", AudioB64: audio}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "独占锁定") {
		t.Fatalf("已加独占锁节点应返回 ErrConflict，实际: %v", err)
	}
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET lock_holder = NULL WHERE id = 'node-v27'`); err != nil {
		t.Fatal(err)
	}

	// 2. 同卡存在其他模型的活跃运行部署（如大语言模型），必须拦截防挤爆显存。
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(
		`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, params_json, model_name, mode, created_at)
		 VALUES ('dep-llm', 'model-qwen', 'Qwen2.5-7B', 'node-v27', 'running', '{"port":8000}', 'Qwen/Qwen2.5-7B-Instruct', 'live', ?)`, now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, CreateInput{Name: "跨模型冲突", NodeID: "node-v27", AudioB64: audio}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "其他活跃模型") {
		t.Fatalf("同卡运行其他活跃模型时应返回 ErrConflict，实际: %v", err)
	}

	// 3. 同卡存在正在启动/部署中的过渡态部署，同样必须拦截。
	if _, err := store.SQL.Exec(`UPDATE recipe_deployments SET status = 'starting', model_name = 'openbmb/VoxCPM2' WHERE id = 'dep-llm'`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, CreateInput{Name: "部署中冲突", NodeID: "node-v27", AudioB64: audio}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "部署进行中") {
		t.Fatalf("同卡有模型正在部署中时应返回 ErrConflict，实际: %v", err)
	}
	if _, err := store.SQL.Exec(`DELETE FROM recipe_deployments WHERE id = 'dep-llm'`); err != nil {
		t.Fatal(err)
	}

	// 4. 清除冲突后正常创建进入 review，再用独占锁拦截 StartTraining。
	job, err := svc.Create(ctx, CreateInput{Name: "互斥校验音色", NodeID: "node-v27", AudioB64: audio})
	if err != nil {
		t.Fatalf("无冲突时创建训练失败: %v", err)
	}
	waitJobStatus(t, svc, job.ID, StatusReview)

	// review 阶段不占用显卡。
	if active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || active {
		t.Fatalf("review 阶段不应判定为活跃训练: active=%v err=%v", active, err)
	}

	// 审稿期间被加独占锁 → StartTraining 必须拦截。
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET lock_holder = 'admin-lock' WHERE id = 'node-v27'`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartTraining(ctx, job.ID, StartInput{SaveServer: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("节点被加锁后 StartTraining 应返回 ErrConflict，实际: %v", err)
	}
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET lock_holder = NULL WHERE id = 'node-v27'`); err != nil {
		t.Fatal(err)
	}

	// 启动训练后 HasActiveTrainingOnNode 必须立即返回 true；等待远端启动确认后取消立即返回 false。
	if _, err := svc.StartTraining(ctx, job.ID, StartInput{SaveServer: true}); err != nil {
		t.Fatalf("解锁后 StartTraining 失败: %v", err)
	}
	if active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || !active {
		t.Fatalf("训练中 HasActiveTrainingOnNode 应返回 true，实际 active=%v err=%v", active, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cur, gErr := svc.Get(ctx, job.ID); gErr == nil && cur.StartedAt != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := svc.Cancel(ctx, job.ID); err != nil {
		t.Fatalf("取消训练失败: %v", err)
	}
	if active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || active {
		t.Fatalf("取消后 HasActiveTrainingOnNode 应返回 false，实际 active=%v err=%v", active, err)
	}
}

// TestV27TrainingLoraBytesBigintMigrationAnd64BitRoundTrip 验证 P1-37：
// 0029 迁移将 lora_bytes 升级为 BIGINT，语句全部通过 PostgreSQL 方言校验，且真实存取 4~8 GiB 权重字节数无溢出。
func TestV27TrainingLoraBytesBigintMigrationAnd64BitRoundTrip(t *testing.T) {
	ctx := t.Context()
	node := newV27NodeStub()
	svc, _, store, _ := setupV27TrainingFixture(t, node)

	// 1. 核验 SQLite 建表列声明已变为 BIGINT，且新增归属/心跳列到位。
	rows, err := store.SQL.QueryContext(ctx, `PRAGMA table_info(training_jobs)`)
	if err != nil {
		t.Fatal(err)
	}
	colTypes := map[string]string{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		colTypes[name] = strings.ToUpper(strings.TrimSpace(ctype))
	}
	_ = rows.Close()
	if colTypes["lora_bytes"] != "BIGINT" {
		t.Fatalf("迁移后 training_jobs.lora_bytes 声明类型期望 BIGINT，实际 %q", colTypes["lora_bytes"])
	}
	if colTypes["owner_id"] == "" || colTypes["owner_heartbeat_at"] == "" {
		t.Fatalf("迁移后缺少 owner_id/owner_heartbeat_at 字段: %+v", colTypes)
	}

	// 2. 核验 0029 迁移脚本文本的每一条 SQL 均通过 PostgreSQL 方言兼容守卫，无 SQLite 专有语法。
	migrationRaw, err := os.ReadFile(filepath.Join("..", "..", "infra", "db", "migrations", "0029_training_lora_bytes_bigint.sql"))
	if err != nil {
		t.Fatalf("读取 0029 迁移脚本失败: %v", err)
	}
	for _, stmt := range strings.Split(string(migrationRaw), ";") {
		var lines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "--") {
				continue
			}
			lines = append(lines, trimmed)
		}
		clean := strings.TrimSpace(strings.Join(lines, "\n"))
		if clean == "" {
			continue
		}
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, clean); err != nil {
			t.Fatalf("0029 迁移语句未通过 PostgreSQL 兼容守卫:\nSQL=%s\nerr=%v", clean, err)
		}
	}

	// 3. 真实写入并读取 4 GiB 与 8 GiB（远超 32 位上限 2,147,483,647）权重字节数。
	const size4GiB int64 = 4 << 30 // 4,294,967,296
	const size8GiB int64 = 8 << 30 // 8,589,934,592
	now := core.UTCNowISO()
	for idx, wantBytes := range []int64{size4GiB, size8GiB} {
		id := fmt.Sprintf("train-64000000000%d", idx)
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, lora_bytes, created_at, updated_at)
			 VALUES (?, 'voice', 'qwen3tts', 'zh', '大权重测试', 'node-v27', 'done', ?, ?, ?)`,
			id, wantBytes, now, now,
		); err != nil {
			t.Fatalf("写入 %d 字节大权重失败: %v", wantBytes, err)
		}
		got, err := svc.Get(ctx, id)
		if err != nil {
			t.Fatalf("查询大权重任务失败: %v", err)
		}
		if got.LoraBytes != wantBytes {
			t.Fatalf("64 位权重字节数读写失真：期望 %d，实际 %d", wantBytes, got.LoraBytes)
		}
	}

	// 4. 重复执行 Migrate 保持 100% 幂等且不损 64 位大值。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 应幂等零报错，实际: %v", err)
	}
	got8G, err := svc.Get(ctx, "train-640000000001")
	if err != nil || got8G.LoraBytes != size8GiB {
		t.Fatalf("幂等重跑迁移后 8 GiB 权重值异常: %+v err=%v", got8G, err)
	}
}

// TestV27TrainingCancelStuckPreparingAndFinishArchiveRetry 验证 P1-38：
// 1. 允许随时取消卡在上传或切句阶段的 preparing 任务，立刻打断远端阻塞并释放节点；
// 2. finishArchive 写库瞬时失败通过退避重试自愈为 done；
// 3. finishArchive 重试耗尽后保留已归档结果和待写回信息，释放节点并自动补写。
func TestV27TrainingCancelStuckPreparingAndFinishArchiveRetry(t *testing.T) {
	t.Run("取消卡住的preparing任务立即中断并释放节点", func(t *testing.T) {
		ctx := t.Context()
		node := newV27NodeStub()
		prepEntered := make(chan struct{})
		prepCtxCanceled := make(chan struct{})
		node.onPrep = func(prepCtx context.Context) (string, error) {
			close(prepEntered)
			<-prepCtx.Done()
			close(prepCtxCanceled)
			return "", prepCtx.Err()
		}

		svc, _, _, _ := setupV27TrainingFixture(t, node)
		audio := base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000))
		job, err := svc.Create(ctx, CreateInput{Name: "卡住的准备任务", NodeID: "node-v27", AudioB64: audio})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-prepEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("准备任务未进入远端切句阶段")
		}

		if active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || !active {
			t.Fatalf("准备阶段 HasActiveTrainingOnNode 应为 true: active=%v err=%v", active, err)
		}

		// 发起取消：必须立即打断远端阻塞的 prepCtx 并将状态转为 cancelled。
		if err := svc.Cancel(ctx, job.ID); err != nil {
			t.Fatalf("取消 preparing 任务应成功，实际: %v", err)
		}
		select {
		case <-prepCtxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("Cancel 未取消正在阻塞的 prepare 上下文")
		}
		got, err := svc.Get(ctx, job.ID)
		if err != nil || got.Status != StatusCancelled || got.FinishedAt == "" {
			t.Fatalf("取消 preparing 后状态异常: %+v err=%v", got, err)
		}
		if active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || active {
			t.Fatalf("取消 preparing 后节点仍被视为活跃训练占用: active=%v err=%v", active, err)
		}
		// 取消后可立即删除，不再锁卡 35 分钟。
		if err := svc.Delete(ctx, job.ID); err != nil {
			t.Fatalf("取消 preparing 后应可直接删除释放任务: %v", err)
		}
	})

	t.Run("finishArchive瞬时写库失败自动退避重试自愈为done", func(t *testing.T) {
		origBase := finishArchiveRetryBase
		origMax := finishArchiveMaxRetries
		finishArchiveRetryBase = 30 * time.Millisecond
		finishArchiveMaxRetries = 5
		t.Cleanup(func() {
			finishArchiveRetryBase = origBase
			finishArchiveMaxRetries = origMax
		})

		ctx := t.Context()
		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-d1d2d3d4e5f6"
		if _, err := store.SQL.Exec(
			`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, created_at, updated_at)
			 VALUES (?, 'voice', 'voxcpm2', 'zh', '退避自愈音色', 'node-v27', 'saving', 1, ?, ?)`,
			jobID, now, now,
		); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(svc.jobDir(jobID), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`CREATE TRIGGER transient_done_fail BEFORE UPDATE OF status ON training_jobs
			WHEN NEW.status = 'done'
			BEGIN
				SELECT RAISE(FAIL, '模拟短暂写库故障');
			END`); err != nil {
			t.Fatal(err)
		}

		svc.Start(ctx)
		// 等待音色已登记（说明已进入 finishArchive 阶段并命中触发器开始退避），再解除触发器模拟数据库恢复。
		deadline := time.Now().Add(3 * time.Second)
		for {
			voices, vErr := gw.ListVoices(ctx)
			if vErr == nil && len(voices) == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("归档未按预期到达音色登记与最终落库阶段")
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(45 * time.Millisecond)
		if _, err := store.SQL.Exec(`DROP TRIGGER IF EXISTS transient_done_fail`); err != nil {
			t.Fatal(err)
		}
		done := waitJobStatus(t, svc, jobID, StatusDone)
		if done.VoiceID == "" || done.FinishedAt == "" {
			t.Fatalf("退避重试自愈后的完成记录不完整: %+v", done)
		}
		// 仅执行 1 次远端导出，说明重试发生在 finishArchive 写库环节而非重复导出大模型。
		if node.exportCalls.Load() != 1 {
			t.Fatalf("退避重试不应重复触发远端导出，实际导出 %d 次", node.exportCalls.Load())
		}
	})

	t.Run("finishArchive持续写库失败耗尽重试后妥善收尾绝不永久卡死saving", func(t *testing.T) {
		origBase := finishArchiveRetryBase
		origMax := finishArchiveMaxRetries
		finishArchiveRetryBase = 10 * time.Millisecond
		finishArchiveMaxRetries = 2
		t.Cleanup(func() {
			finishArchiveRetryBase = origBase
			finishArchiveMaxRetries = origMax
		})

		ctx := t.Context()
		node := newV27NodeStub()
		node.drivePathOut = "我的云端硬盘/星穹训练/持续失败留证"
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-e1e2e3e4e5f6"
		if _, err := store.SQL.Exec(
			`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
			 VALUES (?, 'voice', 'voxcpm2', 'zh', '彻底失败收尾', 'node-v27', 'saving', 1, 1, ?, ?)`,
			jobID, now, now,
		); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(svc.jobDir(jobID), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`CREATE TRIGGER permanent_done_fail BEFORE UPDATE OF status ON training_jobs
			WHEN NEW.status = 'done'
			BEGIN
				SELECT RAISE(FAIL, '模拟持续写入失败');
			END`); err != nil {
			t.Fatal(err)
		}

		svc.Start(ctx)
		deadline := time.Now().Add(5 * time.Second)
		for {
			pending, err := svc.Get(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if pending.FinishedAt != "" {
				if pending.Status != StatusSaving || !strings.Contains(pending.Error, "模拟持续写入失败") || pending.DrivePath != node.drivePathOut {
					t.Fatalf("丢失已保存的归档信息：%+v", pending)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("未记录归档待写回状态")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if active, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || active {
			t.Fatalf("已归档后仍锁卡，active=%v err=%v", active, err)
		}
		if _, err := store.SQL.Exec("DROP TRIGGER permanent_done_fail"); err != nil {
			t.Fatal(err)
		}
		for time.Now().Before(deadline) {
			svc.RecoverStaleJobs(ctx)
			j, err := svc.Get(ctx, jobID)
			if err == nil && j.Status == StatusDone {
				if j.Error != "" || j.DrivePath != node.drivePathOut || node.exportCalls.Load() != 1 {
					t.Fatalf("重试回执重复导出或丢失信息：%+v", j)
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("数据库恢复后未能补写归档状态")
	})
}
