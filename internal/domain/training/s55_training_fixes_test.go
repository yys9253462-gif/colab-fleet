package training

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// s55IsolatedLoraDirRegistry 模拟多控制面集群中另一副本使用各自独立本地音色权重目录（无共享本地盘）。
type s55IsolatedLoraDirRegistry struct {
	VoiceRegistry
	localRoot string
}

func (r s55IsolatedLoraDirRegistry) VoiceLoraDir(id string) string {
	return filepath.Join(r.localRoot, id)
}

// TestS55M2401RecoverStaleJobsStoppedNodeUsesAtomicGuardForRawExportToken 验证 S55-P1-36（M24-01）：
// 多控制面集群中，副本 A 持有正常 UUID 裸租约令牌（isRawExportToken=true）正在执行 saving 归档并已完成音色登记，
// 节点确认停机或被删除后，无共享本地权重目录的副本 B 执行真实 RecoverStaleJobs 时，
// 绝不得落入无护栏两步认领/失败更新分支误杀任务，必须统一收口走单步原子的 reclaimStoppedNodeJob 护栏保护。
func TestS55M2401RecoverStaleJobsStoppedNodeUsesAtomicGuardForRawExportToken(t *testing.T) {
	for _, deleteNode := range []bool{false, true} {
		name := "停机节点_真实RecoverStaleJobs不误杀已登记音色任务"
		if deleteNode {
			name = "删卡节点_真实RecoverStaleJobs不误杀已登记音色任务"
		}
		t.Run(name, func(t *testing.T) {
			nodeA := newV27NodeStub()
			svcA, gw, store, _ := setupV27TrainingFixture(t, nodeA)
			svcA.SetClusterOwnership(true)
			svcA.SetInstanceID("ctrl-replica-a")
			now := core.UTCNowISO()
			jobID := "train-552401000001"
			if deleteNode {
				jobID = "train-552401000002"
			}
			voiceID := gateway.NewVoiceID()
			if _, err := store.SQL.Exec(`INSERT INTO training_jobs
				(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, owner_token, created_at, updated_at)
				VALUES (?, 'voice', 'voxcpm2', 'zh', 'S55跨副本保护音色', 'node-v27', 'saving', 1, 0, ?, 'released', ?, ?)`,
				jobID, voiceID, now, now); err != nil {
				t.Fatal(err)
			}

			registeredCh := make(chan struct{})
			allowFinishCh := make(chan struct{})
			origVoices := svcA.voices
			svcA.voices = s54HookVoiceRegistry{
				VoiceRegistry: origVoices,
				onRegister: func(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error) {
					ref, err := origVoices.RegisterTrainedVoice(ctx, id, name, note, model, sample)
					if err == nil {
						close(registeredCh)
						<-allowFinishCh
					}
					return ref, err
				},
			}

			// 副本 A 接管归档，持有正常 UUID 裸租约令牌并完成 RegisterTrainedVoice，暂停在 finishArchive 之前。
			svcA.RecoverStaleJobs(t.Context())
			select {
			case <-registeredCh:
			case <-time.After(3 * time.Second):
				close(allowFinishCh)
				t.Fatal("副本 A 未完成 RegisterTrainedVoice")
			}

			// 节点确认停机或被删除。
			if deleteNode {
				if _, err := store.SQL.Exec(`DELETE FROM pool_nodes WHERE id='node-v27'`); err != nil {
					close(allowFinishCh)
					t.Fatal(err)
				}
			} else {
				s53StopNode(t, svcA)
			}

			// 副本 B 使用独立空本地目录与独立音色目录（模拟多控制面无共享盘，localArchiveSize 返回 0 -> archiveReady=false），
			// 通过真实巡检入口 RecoverStaleJobs 执行停机回收：必须被单步原子护栏拦下且不抢夺副本 A 的租约。
			isoDir := t.TempDir()
			svcB := NewService(store, &deadNode{v27NodeStub: newV27NodeStub()}, nil, s55IsolatedLoraDirRegistry{
				VoiceRegistry: v27TestVoiceRegistry{gw: gw},
				localRoot:     filepath.Join(isoDir, "voices"),
			}, isoDir, core.ModeLive)
			t.Cleanup(svcB.Shutdown)
			svcB.SetClusterOwnership(true)
			svcB.SetInstanceID("ctrl-replica-b")

			svcB.RecoverStaleJobs(t.Context())

			mid, err := svcB.Get(t.Context(), jobID)
			if err != nil {
				close(allowFinishCh)
				t.Fatal(err)
			}
			if mid.Status != StatusSaving || mid.FinishedAt != "" {
				close(allowFinishCh)
				t.Fatalf("副本 B 真实 RecoverStaleJobs 突破护栏误杀了已登记音色的 saving 任务：status=%s finished_at=%q error=%q", mid.Status, mid.FinishedAt, mid.Error)
			}

			// 放行副本 A 完成 finishArchive，验证副本 A 租约未被抢夺、最终无分裂收尾为 done。
			close(allowFinishCh)
			done := s53WaitStatus(svcA, jobID, StatusDone, 3*time.Second)
			if done.Status != StatusDone || done.VoiceID != voiceID || done.Error != "" {
				t.Fatalf("副本 A 放行后未完整收尾为 done（疑似租约被副本 B 抢夺）：status=%s voice_id=%q error=%q", done.Status, done.VoiceID, done.Error)
			}
		})
	}

	t.Run("在线节点待确认导出任务在并发已登记音色后认领与终结护栏均拦截误杀", func(t *testing.T) {
		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		svc.SetClusterOwnership(true)
		svc.SetInstanceID("ctrl-online-guard")
		now := core.UTCNowISO()
		jobID := "train-552401000003"
		voiceID := gateway.NewVoiceID()

		// 构造在线节点上持有 pending-export-fail: 令牌的 saving 任务，同时已在 voice_profiles 登记了该 lora 音色，
		// 但本机无本地权重文件使 hasCompletedArchive 返回 false（模拟共享库已登记、他副本无本地盘快照）。
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '在线纵深护栏音色', 'node-v27', 'saving', 1, 0, ?, '', ?, '', ?, ?)`,
			jobID, voiceID, pendingExportFailPrefix+"tok-old-1", now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := (v27TestVoiceRegistry{gw: gw}).RegisterTrainedVoice(t.Context(), voiceID, "在线纵深护栏音色", "", "voxcpm2", []byte("RIFF\x00\x00\x00\x00WAVE")); err != nil {
			t.Fatal(err)
		}

		svc.RecoverStaleJobs(t.Context())
		got, err := svc.Get(t.Context(), jobID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusSaving || got.FinishedAt != "" {
			t.Fatalf("在线节点导出待确认分支未带三条原子护栏，误杀了已登记音色的任务：status=%s finished_at=%q error=%q", got.Status, got.FinishedAt, got.Error)
		}
	})
}

// TestS55M2402RecoverStaleJobsReleasesRecoveryLeaseOnHandoffOrFinalizeFailure 验证 S55-P2-58（M24-02）：
// RecoverStaleJobs 两步认领（写入 myID+"-recovery" 与新鲜心跳）后，若续传交接或终结更新失败/未生效（changed==0），
// 必须立即调用 releaseOwnerLease 释放临时恢复租约，避免新鲜心跳保护冻结任务长达 3 分钟。
func TestS55M2402RecoverStaleJobsReleasesRecoveryLeaseOnHandoffOrFinalizeFailure(t *testing.T) {
	t.Run("导出续传交接写库失败立即释放临时恢复租约不冻结3分钟", func(t *testing.T) {
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		svc.SetInstanceID("ctrl-m2402-a")
		now := core.UTCNowISO()
		jobID := "train-552402000001"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '续传交接失败测试', 'node-v27', 'saving', 1, 0, '', ?, '', ?, ?)`,
			jobID, pendingExportResumePrefix+"tok-r1", now, now); err != nil {
			t.Fatal(err)
		}
		// 仅阻断从 -recovery 交接为正式 owner_id 的 UPDATE，放行首步 -recovery 认领与 releaseOwnerLease 清空 owner_id=''。
		if _, err := store.SQL.Exec(`CREATE TRIGGER block_handoff_update BEFORE UPDATE ON training_jobs
			WHEN OLD.owner_id LIKE '%-recovery' AND NEW.owner_id <> '' AND NEW.owner_id NOT LIKE '%-recovery'
			BEGIN SELECT RAISE(ABORT, 'simulated handoff write failure'); END`); err != nil {
			t.Fatal(err)
		}

		svc.RecoverStaleJobs(t.Context())

		var ownerID, hb, token string
		if err := store.SQL.QueryRow(`SELECT COALESCE(owner_id,''), COALESCE(owner_heartbeat_at,''), COALESCE(owner_token,'') FROM training_jobs WHERE id=?`, jobID).Scan(&ownerID, &hb, &token); err != nil {
			t.Fatal(err)
		}
		if ownerID != "" || hb != "" {
			t.Fatalf("续传交接写库失败后遗留悬空恢复租约（将触发新鲜心跳冻结 3 分钟）：owner_id=%q heartbeat=%q token=%q", ownerID, hb, token)
		}
		if token != pendingExportResumePrefix+"tok-r1" {
			t.Fatalf("释放临时恢复租约时应保留待确认前缀令牌，实际 token=%q", token)
		}
	})

	t.Run("导出终结被原子护栏拦截或写库失败立即释放临时恢复租约", func(t *testing.T) {
		for _, mode := range []string{"guard_zero_rows", "write_error"} {
			t.Run(mode, func(t *testing.T) {
				base := newV27NodeStub()
				var gwRef *gateway.Service
				voiceID := gateway.NewVoiceID()
				var onConfirmStop func()
				node := &r45ScriptNode{
					v27NodeStub: base,
					execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
						out, stderr, code, err := base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
						if onConfirmStop != nil {
							onConfirmStop()
						}
						return out, stderr, code, err
					},
				}
				svc, gw, store, _ := setupV27TrainingFixture(t, node)
				gwRef = gw
				svc.SetInstanceID("ctrl-m2402-b")
				now := core.UTCNowISO()
				jobID := "train-552402000002"
				if mode == "write_error" {
					jobID = "train-552402000003"
				}
				if _, err := store.SQL.Exec(`INSERT INTO training_jobs
					(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
					VALUES (?, 'voice', 'voxcpm2', 'zh', '终结失败释放租约测试', 'node-v27', 'saving', 1, 0, ?, '', ?, '', ?, ?)`,
					jobID, voiceID, pendingExportFailPrefix+"tok-f1", now, now); err != nil {
					t.Fatal(err)
				}
				if mode == "guard_zero_rows" {
					// 模拟两步间隙中其他副本完成了 RegisterTrainedVoice，令终结 UPDATE 因三条原子护栏返回 changed==0。
					onConfirmStop = func() {
						_, _ = (v27TestVoiceRegistry{gw: gwRef}).RegisterTrainedVoice(context.Background(), voiceID, "终结失败释放租约测试", "", "voxcpm2", []byte("RIFF\x00\x00\x00\x00WAVE"))
					}
				} else {
					if _, err := store.SQL.Exec(`CREATE TRIGGER block_finalize_saving BEFORE UPDATE ON training_jobs
						WHEN OLD.owner_id LIKE '%-recovery' AND NEW.status = 'failed'
						BEGIN SELECT RAISE(ABORT, 'simulated finalize write failure'); END`); err != nil {
						t.Fatal(err)
					}
				}

				svc.RecoverStaleJobs(t.Context())

				var ownerID, hb, token, status string
				if err := store.SQL.QueryRow(`SELECT COALESCE(owner_id,''), COALESCE(owner_heartbeat_at,''), COALESCE(owner_token,''), status FROM training_jobs WHERE id=?`, jobID).Scan(&ownerID, &hb, &token, &status); err != nil {
					t.Fatal(err)
				}
				if status != StatusSaving {
					t.Fatalf("应保持 saving 未被误终结，实际 status=%q", status)
				}
				if ownerID != "" || hb != "" {
					t.Fatalf("终结未生效（%s）后遗留悬空恢复租约：owner_id=%q heartbeat=%q token=%q", mode, ownerID, hb, token)
				}
				if token != pendingExportFailPrefix+"tok-f1" {
					t.Fatalf("释放恢复租约时应保留待确认失败前缀令牌，实际 token=%q", token)
				}
			})
		}
	})

	t.Run("相邻路径preparing终结写库失败同样立即释放临时恢复租约", func(t *testing.T) {
		node := newV27NodeStub()
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		svc.SetInstanceID("ctrl-m2402-prep")
		now := core.UTCNowISO()
		jobID := "train-552402000004"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '准备终结失败测试', 'node-v27', 'preparing', '', 'prep-tok-1', '', ?, ?)`,
			jobID, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`CREATE TRIGGER block_finalize_prep BEFORE UPDATE ON training_jobs
			WHEN OLD.owner_id LIKE '%-recovery' AND NEW.status = 'failed'
			BEGIN SELECT RAISE(ABORT, 'simulated prep finalize failure'); END`); err != nil {
			t.Fatal(err)
		}

		svc.RecoverStaleJobs(t.Context())

		var ownerID, hb, token string
		if err := store.SQL.QueryRow(`SELECT COALESCE(owner_id,''), COALESCE(owner_heartbeat_at,''), COALESCE(owner_token,'') FROM training_jobs WHERE id=?`, jobID).Scan(&ownerID, &hb, &token); err != nil {
			t.Fatal(err)
		}
		if ownerID != "" || hb != "" {
			t.Fatalf("preparing 终结写库失败后遗留悬空恢复租约：owner_id=%q heartbeat=%q token=%q", ownerID, hb, token)
		}
		if token != "prep-tok-1" {
			t.Fatalf("preparing 释放恢复租约时应保留原阶段令牌，实际 token=%q", token)
		}
	})
}

// TestS55M2403ClusterTrainingTestsRealCoverage 验证 S55-P2-59（M24-03）：
//  1. s54_training_fixes_test.go 中两处多控制面回归测试必须真实开启 SetClusterOwnership(true)、
//     断言 pendingLaunchIdleMessage，且跨副本停机竞态用例必须经由真实 svcB.RecoverStaleJobs 验收；
//  2. 反向核验多控制面下未切至 lostTransportMessage/pendingLaunchIdleMessage 时 Cancel 确实返回 ErrConflict。
func TestS55M2403ClusterTrainingTestsRealCoverage(t *testing.T) {
	raw, err := os.ReadFile("s54_training_fixes_test.go")
	if err != nil {
		t.Fatalf("读取 s54_training_fixes_test.go 失败: %v", err)
	}
	src := string(raw)

	// 检查用例 1：多控制面恢复 idle 允许取消。
	m1Start := strings.Index(src, `t.Run("多控制面下恢复连接收到idle清提示后仍允许手动取消"`)
	m1End := strings.Index(src, `func TestS54P154ClusterFreshHeartbeatExemptsStoppedNode`)
	if m1Start < 0 || m1End <= m1Start {
		t.Fatalf("未定位 s54_training_fixes_test.go 多控制面 idle 取消用例")
	}
	sub1 := src[m1Start:m1End]
	if !strings.Contains(sub1, "svc.SetClusterOwnership(true)") {
		t.Errorf("多控制面 idle 取消用例漏调 svc.SetClusterOwnership(true)，未能覆盖 service.go:1049 集群放行条件")
	}
	if !strings.Contains(sub1, "pendingLaunchIdleMessage") {
		t.Errorf("多控制面 idle 取消用例未断言消息切至 pendingLaunchIdleMessage")
	}

	// 检查用例 2：跨副本并发停机巡检恰在 RegisterTrainedVoice 完成后落库前。
	m2Start := strings.Index(src, `t.Run("跨副本并发停机巡检恰在RegisterTrainedVoice完成后落库前不分裂状态且最终完成为done"`)
	m2End := strings.Index(src, `func TestS54REV402ClusterFastRecoveryIdleAllowsCancelWithoutUpdatedAtDrift`)
	if m2Start < 0 || m2End <= m2Start {
		t.Fatalf("未定位 s54_training_fixes_test.go 跨副本停机巡检用例")
	}
	sub2 := src[m2Start:m2End]
	if !strings.Contains(sub2, "svcB.RecoverStaleJobs(") {
		t.Errorf("跨副本并发停机巡检用例绕过了真实巡检入口 svcB.RecoverStaleJobs")
	}
	if strings.Contains(sub2, "svcB.reclaimStoppedNodeJob(") {
		t.Errorf("跨副本并发停机巡检用例不应绕过 RecoverStaleJobs 手工直调 svcB.reclaimStoppedNodeJob")
	}

	// 反向验证：开启集群归属后，started_at 为空且 message 非 lostTransportMessage/pendingLaunchIdleMessage 时 Cancel 必须拒绝返 ErrConflict。
	t.Run("集群模式下普通启动中文案必须阻断Cancel防止假绿", func(t *testing.T) {
		node := newV27NodeStub()
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		svc.SetClusterOwnership(true)
		seedClaim(t, svc, StatusTraining, "")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET started_at='', message='正在启动训练' WHERE id=?`, testClaimID); err != nil {
			t.Fatal(err)
		}
		if err := svc.Cancel(t.Context(), testClaimID); !errors.Is(err, ErrConflict) {
			t.Fatalf("多控制面下未切至待核/idle 文案时 Cancel 应返 ErrConflict，实际 err=%v", err)
		}
	})
}

// s55PGAdvisorySim 模拟 PostgreSQL 驱动行为（支持多连接读已提交并发、FOR UPDATE 剥离、clock_timestamp 及真实事务级咨询锁互斥），
// 用于在单元测试中真实验证跨节点并发同名音色启动的原子串行化。
type s55PGAdvisorySim struct {
	baseDrv driver.Driver
	dsn     string

	mu       sync.Mutex
	queries  []string
	lockKeys []string
	keyLocks map[string]*sync.Mutex
	onVoiceQ func()
}

func (s *s55PGAdvisorySim) Connect(context.Context) (driver.Conn, error) {
	raw, err := s.baseDrv.Open(s.dsn)
	if err != nil {
		return nil, err
	}
	return &s55PGSimConn{Conn: raw, sim: s}, nil
}

func (s *s55PGAdvisorySim) Driver() driver.Driver { return s.baseDrv }

func (s *s55PGAdvisorySim) keyMutex(k string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keyLocks == nil {
		s.keyLocks = make(map[string]*sync.Mutex)
	}
	m, ok := s.keyLocks[k]
	if !ok {
		m = &sync.Mutex{}
		s.keyLocks[k] = m
	}
	return m
}

type s55PGSimConn struct {
	driver.Conn
	sim       *s55PGAdvisorySim
	heldLocks []*sync.Mutex
}

func (c *s55PGSimConn) releaseLocks() {
	for i := len(c.heldLocks) - 1; i >= 0; i-- {
		c.heldLocks[i].Unlock()
	}
	c.heldLocks = nil
}

func (c *s55PGSimConn) record(query string) {
	c.sim.mu.Lock()
	c.sim.queries = append(c.sim.queries, query)
	c.sim.mu.Unlock()
}

func (c *s55PGSimConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	var tx driver.Tx
	var err error
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err = bt.BeginTx(ctx, opts)
	} else {
		tx, err = c.Conn.Begin()
	}
	if err != nil {
		return nil, err
	}
	return &s55PGSimTx{Tx: tx, conn: c}, nil
}

type s55PGSimTx struct {
	driver.Tx
	conn *s55PGSimConn
}

func (t *s55PGSimTx) Commit() error {
	err := t.Tx.Commit()
	t.conn.releaseLocks()
	return err
}

func (t *s55PGSimTx) Rollback() error {
	err := t.Tx.Rollback()
	t.conn.releaseLocks()
	return err
}

func (c *s55PGSimConn) handleAdvisory(query string, args []driver.NamedValue) (bool, error) {
	if !strings.Contains(query, "pg_advisory_xact_lock") {
		return false, nil
	}
	key := query
	if len(args) > 0 {
		key = fmt.Sprint(args[0].Value)
	}
	c.sim.mu.Lock()
	c.sim.lockKeys = append(c.sim.lockKeys, key)
	c.sim.mu.Unlock()
	m := c.sim.keyMutex(key)
	m.Lock()
	c.heldLocks = append(c.heldLocks, m)
	return true, nil
}

func (c *s55PGSimConn) rewrite(query string) string {
	q := strings.ReplaceAll(query, " FOR UPDATE", "")
	if strings.TrimSpace(q) == "SELECT clock_timestamp()" {
		return "SELECT datetime('now')"
	}
	return q
}

func (c *s55PGSimConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.record(query)
	if ok, err := c.handleAdvisory(query, args); ok {
		return driver.RowsAffected(0), err
	}
	q := c.rewrite(query)
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *s55PGSimConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.record(query)
	if ok, err := c.handleAdvisory(query, args); ok {
		if err != nil {
			return nil, err
		}
		if qc, ok := c.Conn.(driver.QueryerContext); ok {
			return qc.QueryContext(ctx, "SELECT 1", nil)
		}
		return nil, driver.ErrSkip
	}
	if strings.Contains(query, "FROM voice_profiles WHERE name_key") && c.sim.onVoiceQ != nil {
		c.sim.onVoiceQ()
	}
	q := c.rewrite(query)
	if strings.TrimSpace(query) == "SELECT clock_timestamp()" {
		return &s55TimeRows{now: time.Now().UTC()}, nil
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

type s55TimeRows struct {
	now  time.Time
	done bool
}

func (r *s55TimeRows) Columns() []string { return []string{"clock_timestamp"} }
func (r *s55TimeRows) Close() error      { return nil }
func (r *s55TimeRows) Next(dest []driver.Value) error {
	if r.done {
		return errors.New("EOF")
	}
	r.done = true
	dest[0] = r.now
	return nil
}

// TestS55M2404PostgresReserveVoiceNameAdvisoryLock 验证 S55-P2-60（M24-04）：
// PostgreSQL 模式下，reserveNodeWithVoiceCheck 对非空服务器音色名必须先申请按归一化小写音色名派生的事务级咨询锁
// pg_advisory_xact_lock，使跨不同显卡节点的同名服务器音色校验原子串行，且不阻塞不同音色并发与非保存服务器任务。
func TestS55M2404PostgresReserveVoiceNameAdvisoryLock(t *testing.T) {
	// 用带 WAL 共享文件 SQLite 作为模拟多连接 PG 后端（支持两个并发连接各自开启事务）。
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pg_sim.db")
	initStore, err := db.Open(t.Context(), dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	now := core.UTCNowISO()
	if _, err := initStore.SQL.Exec(`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at)
		VALUES ('acc-pg', '测试账号', 'pg@example.test', 'pro_plus', 'compute', 'active', 100, 100, 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	for _, nid := range []string{"node-pg-1", "node-pg-2"} {
		if _, err := initStore.SQL.Exec(`INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, gpu_util_percent,
			cu_per_hour, status, endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'colab', 'acc-pg', 'G4', 96, 0, 200, 0, 0, 12, 'running', '', 'live', 0, ?, ?, ?)`, nid, nid, now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := initStore.SQL.Exec(`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, params_json, model_name, mode, created_at)
			VALUES (?, 'model-voxcpm2', 'VoxCPM2', ?, 'running', '{"port":8091}', 'openbmb/VoxCPM2', 'live', ?)`, "dep-"+nid, nid, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, j := range []struct{ id, nid, name string }{
		{"train-552404000001", "node-pg-1", "StarVoice"},
		{"train-552404000002", "node-pg-2", "  starvoice  "},
		{"train-552404000003", "node-pg-1", "AlphaOnly"},
		{"train-552404000004", "node-pg-2", "BetaOnly"},
	} {
		if _, err := initStore.SQL.Exec(`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', ?, ?, 'review', ?, ?)`, j.id, j.name, j.nid, now, now); err != nil {
			t.Fatal(err)
		}
	}
	baseDrv := initStore.SQL.Driver()
	_ = initStore.Close()

	dsn := "file:" + filepath.ToSlash(dbPath) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	sim := &s55PGAdvisorySim{baseDrv: baseDrv, dsn: dsn}
	pgSQL := sql.OpenDB(sim)
	pgSQL.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = pgSQL.Close() })
	pgStore := &db.Store{SQL: pgSQL, Dialect: db.DialectPostgres}
	svc := NewService(pgStore, newV27NodeStub(), nil, nil, dir, core.ModeLive)
	t.Cleanup(svc.Shutdown)

	t.Run("同名不同卡并发申请必须通过归一化咨询锁严格串行仅一方成功", func(t *testing.T) {
		// 两个并发事务同时进入：若无咨询锁，两者都会在写库前同时执行 voice_profiles/training_jobs 查询并读到 0；
		// 有咨询锁时，第一方持锁进入 voice_profiles 查询并提交后，第二方才拿到锁并看到 activeSameName==1 返回 ErrConflict。
		firstInVoice := make(chan struct{})
		releaseFirst := make(chan struct{})
		var once sync.Once
		sim.onVoiceQ = func() {
			once.Do(func() {
				close(firstInVoice)
				select {
				case <-releaseFirst:
				case <-time.After(300 * time.Millisecond):
				}
			})
		}

		errCh := make(chan error, 2)
		go func() {
			errCh <- svc.reserveNodeWithVoiceCheck(t.Context(), "node-pg-1", Models["voxcpm2"],
				"train-552404000001", "StarVoice",
				`UPDATE training_jobs SET status=?, save_server=1, updated_at=? WHERE id=? AND status=?`,
				StatusTraining, core.UTCNowISO(), "train-552404000001", StatusReview)
		}()
		<-firstInVoice
		go func() {
			errCh <- svc.reserveNodeWithVoiceCheck(t.Context(), "node-pg-2", Models["voxcpm2"],
				"train-552404000002", "  starvoice  ",
				`UPDATE training_jobs SET status=?, save_server=1, updated_at=? WHERE id=? AND status=?`,
				StatusTraining, core.UTCNowISO(), "train-552404000002", StatusReview)
		}()
		time.Sleep(60 * time.Millisecond)
		close(releaseFirst)

		e1, e2 := <-errCh, <-errCh
		sim.onVoiceQ = nil

		// 验证咨询锁 SQL 与归一化小写锁键确实在 voice_profiles 查询之前执行。
		sim.mu.Lock()
		queries := append([]string(nil), sim.queries...)
		lockKeys := append([]string(nil), sim.lockKeys...)
		sim.mu.Unlock()

		lockIdx, voiceIdx := -1, -1
		for i, q := range queries {
			if lockIdx < 0 && strings.Contains(q, "pg_advisory_xact_lock") {
				lockIdx = i
			}
			if voiceIdx < 0 && strings.Contains(q, "FROM voice_profiles WHERE name_key") {
				voiceIdx = i
			}
		}
		if lockIdx < 0 {
			t.Fatalf("PostgreSQL 模式下未对服务器音色重名校验申请 pg_advisory_xact_lock 咨询锁，实际 SQL 列表:\n%s", strings.Join(queries, "\n"))
		}
		if voiceIdx >= 0 && lockIdx > voiceIdx {
			t.Fatalf("pg_advisory_xact_lock 必须早于 voice_profiles 重名查询执行，lockIdx=%d voiceIdx=%d", lockIdx, voiceIdx)
		}
		if len(lockKeys) < 2 || lockKeys[0] != lockKeys[1] || !strings.Contains(lockKeys[0], "starvoice") {
			t.Fatalf("同名大小写/空白不同的两路请求应派生相同归一化小写咨询锁键，实际 lockKeys=%v", lockKeys)
		}
		// 恰好 1 成功、1 报 ErrConflict。
		okCount, conflictCount := 0, 0
		for _, e := range []error{e1, e2} {
			if e == nil {
				okCount++
			} else if errors.Is(e, ErrConflict) {
				conflictCount++
			} else {
				t.Fatalf("意外错误：%v", e)
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("跨节点并发同名服务器音色必须仅 1 成功 1 冲突，实际 ok=%d conflict=%d (e1=%v e2=%v)", okCount, conflictCount, e1, e2)
		}
	})

	t.Run("非保存服务器任务不申请音色咨询锁且不同音色跨节点不互斥", func(t *testing.T) {
		// 先重置两条任务状态回 review 以便测试。
		if _, err := pgSQL.Exec(`UPDATE training_jobs SET status='review', save_server=0 WHERE id IN ('train-552404000001','train-552404000002')`); err != nil {
			t.Fatal(err)
		}
		sim.mu.Lock()
		sim.queries = nil
		sim.lockKeys = nil
		sim.mu.Unlock()

		// 空 voiceName（save_server=0）不得触发 pg_advisory_xact_lock。
		if err := svc.reserveNodeWithVoiceCheck(t.Context(), "node-pg-1", Models["voxcpm2"],
			"train-552404000003", "",
			`UPDATE training_jobs SET status=?, save_server=0, updated_at=? WHERE id=? AND status=?`,
			StatusTraining, core.UTCNowISO(), "train-552404000003", StatusReview); err != nil {
			t.Fatalf("非保存服务器任务预留失败：%v", err)
		}
		sim.mu.Lock()
		keysAfterEmpty := append([]string(nil), sim.lockKeys...)
		sim.mu.Unlock()
		if len(keysAfterEmpty) != 0 {
			t.Fatalf("非保存服务器任务不应申请音色咨询锁，实际 lockKeys=%v", keysAfterEmpty)
		}

		// 不同音色名派生不同咨询锁键，互不阻塞。
		if err := svc.reserveNodeWithVoiceCheck(t.Context(), "node-pg-2", Models["voxcpm2"],
			"train-552404000004", "BetaOnly",
			`UPDATE training_jobs SET status=?, save_server=1, updated_at=? WHERE id=? AND status=?`,
			StatusTraining, core.UTCNowISO(), "train-552404000004", StatusReview); err != nil {
			t.Fatalf("不同音色名预留失败：%v", err)
		}
		sim.mu.Lock()
		keysAfterBeta := append([]string(nil), sim.lockKeys...)
		sim.mu.Unlock()
		if len(keysAfterBeta) != 1 || !strings.Contains(keysAfterBeta[0], "betaonly") {
			t.Fatalf("不同音色名应派生各自独立小写咨询锁键，实际 lockKeys=%v", keysAfterBeta)
		}
	})
}
