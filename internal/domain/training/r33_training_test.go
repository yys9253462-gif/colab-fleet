package training

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

type r33Node struct {
	*v27NodeStub
	f func(string) (string, error)
}

func (n r33Node) ExecNodeCommand(ctx context.Context, id, cmd string, timeout time.Duration) (string, string, int, error) {
	out, err := n.f(cmd)
	return out, "", 0, err
}
func TestR33PrepareRecovery(t *testing.T) {
	permit := false
	called := 0
	node := r33Node{newV27NodeStub(), func(cmd string) (string, error) {
		called++
		if !strings.Contains(cmd, `"token":"prep-33"`) || !strings.Contains(cmd, `"stage":"prep"`) {
			t.Error("未携带原始阶段令牌")
		}
		if !permit {
			return "", errors.New("模拟失联")
		}
		return resultMark + `{"ok":true,"stopped":true}`, nil
	}}
	s, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, s, StatusPreparing, "A")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='prep-33'"); err != nil {
		t.Fatal(err)
	}
	s.releaseOwnerLease(ownerLease{"A", "prep-33"}.bind(t.Context()), testClaimID, []string{StatusPreparing})
	s.RecoverStaleJobs(t.Context())
	if busy, err := s.HasActiveTrainingOnNode(t.Context(), "node-v27"); !busy || err != nil {
		t.Error("未确认即释放", err)
	}
	permit = true
	s.RecoverStaleJobs(t.Context())
	if job, err := s.Get(t.Context(), testClaimID); err != nil || job.Status != StatusFailed || called != 2 {
		t.Error(job.Status, called, err)
	}
}
func TestR33ModeOrphan(t *testing.T) {
	s, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, s, StatusReview, "")
	for _, q := range []string{`UPDATE training_jobs SET node_id='gone'`, `INSERT INTO system_settings(key,value_json,updated_at) VALUES ('runtime_mode','"simulation"','')`} {
		if _, err := store.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := s.List(t.Context()); len(list) != 0 || err != nil {
		t.Error("演练可见真实任务", len(list), err)
	}
	if err := s.Delete(t.Context(), testClaimID); !errors.Is(err, ErrNotFound) {
		t.Error("演练可删除真实任务", err)
	}
	if err := s.reserveNode(t.Context(), "node-v27", Models["voxcpm2"], "UPDATE pool_nodes SET name='模拟预约'"); !errors.Is(err, ErrInvalid) {
		t.Error("模式切换后可预约", err)
	}
}
func TestR33StageReceipt(t *testing.T) {
	n := r33Node{newV27NodeStub(), func(cmd string) (string, error) { return "log: " + resultMark + `{"ok":true}`, nil }}
	s, _, store, _ := setupV27TrainingFixture(t, n)
	if _, err := s.runScript(t.Context(), "node-v27", "status", testClaimID, Models["voxcpm2"], nil, time.Second); err == nil {
		t.Error("将正文子串视为回执")
	}
	if _, err := store.SQL.Exec(`CREATE TRIGGER block_review BEFORE UPDATE OF status ON training_jobs WHEN NEW.status='review' BEGIN SELECT RAISE(ABORT,'模拟待审写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	s.nodes = liveTrainingNodes{s, newV27NodeStub()}
	j, err := s.Create(t.Context(), CreateInput{Name: "回执", NodeID: "node-v27", AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000))})
	if err != nil {
		t.Fatal(err)
	}
	s.bg.Wait()
	if got, err := s.Get(t.Context(), j.ID); err != nil || got.Status != StatusFailed {
		t.Error("待审写入失败未处理", got.Status, err)
	}
}
func TestR33DeleteLatency(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	n := r33Node{newV27NodeStub(), func(cmd string) (string, error) { close(entered); <-release; return resultMark + `{"ok":true}`, nil }}
	s, _, _, _ := setupV27TrainingFixture(t, n)
	defer close(release)
	seedClaim(t, s, StatusReview, "")
	done := make(chan error, 1)
	go func() { done <- s.Delete(t.Context(), testClaimID) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("未触发本地替身")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Error("删除阻塞在远端清理")
	}
}
func TestR33WAVLength(t *testing.T) {
	b := makeTestWAV(1, 16000)
	binary.LittleEndian.PutUint32(b[40:44], 0x80000000)
	if _, err := wavSeconds(b); err == nil {
		t.Error("异常数据长度被接受")
	}
	if got := shellQuote("a'b"); got != `'a'\''b'` {
		t.Error(got)
	}
}
