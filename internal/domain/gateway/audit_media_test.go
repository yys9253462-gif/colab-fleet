package gateway

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuditConcurrentVoiceUpload(t *testing.T) {
	var calls atomic.Int32
	s := &Service{}
	WithVoiceLoras(t.TempDir(), func(ctx context.Context, node, id, dir string) error {
		calls.Add(1)
		time.Sleep(100 * time.Millisecond)
		return nil
	})(s)
	voice := &resolvedVoice{id: NewVoiceID(), kind: "lora"}
	dir := s.VoiceLoraDir(voice.id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err, ok := s.retryAfterLoraPush(t.Context(), &UpstreamStatusError{StatusCode: 409, Message: "lora_missing"}, voice, RouteTarget{NodeID: "a"}); !ok || err != nil {
				t.Errorf("并发推送错误: %v", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("并发首次请求重复上传了 %d 次", calls.Load())
	}
}
func TestAuditDamagedAllowList(t *testing.T) {
	for _, v := range []string{"[", "null", `[""]`} {
		if keyAllowsModelName(parseAllowedModelsJSON(v), "demo") {
			t.Fatal("损坏的名单不应变为无限制")
		}
	}
	if !keyAllowsModelName(parseAllowedModelsJSON("[]"), "demo") {
		t.Error("合法空名单须保持可用")
	}
}
