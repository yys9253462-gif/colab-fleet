package gateway

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestVoiceCacheConfirmsIdentityBeforeSendingAudio(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "voices.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := NewService(store)
	add := func(id string, data []byte, kind string) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO voice_profiles (id,name,name_key,ref_audio,kind,created_at,updated_at)
			VALUES (?, '演练', '演练', ?, ?, '', '')`, id, data, kind); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func() *resolvedVoice {
		t.Helper()
		v, err := svc.lookupVoice(ctx, "演练")
		if err != nil || v == nil {
			t.Fatalf("未识别演练音色：%v", err)
		}
		return v
	}
	old, other := bytes.Repeat([]byte{1}, 128<<10), bytes.Repeat([]byte{2}, 128<<10)
	add("voice-000000000001", old, "clone")
	first := lookup()
	second := lookup()
	if len(first.audio) == 0 || len(second.audio) == 0 || &first.audio[0] != &second.audio[0] {
		t.Error("编号不变时应复用同一份录音")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := svc.lookupVoice(cancelled, "演练"); got != nil || !errors.Is(err, context.Canceled) {
		t.Error("没有确认当前编号时仍提供了旧录音")
	}
	if _, err := store.SQL.ExecContext(ctx, "DELETE FROM voice_profiles WHERE name_key='演练'"); err != nil {
		t.Fatal(err)
	}
	add("voice-000000000002", other, "clone")
	if got := lookup(); got.id != "voice-000000000002" || !bytes.Equal(got.audio, other) {
		t.Error("同名同长度录音替换后仍使用旧内容")
	}
	if _, err := store.SQL.ExecContext(ctx, "DELETE FROM voice_profiles WHERE name_key='演练'"); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.lookupVoice(ctx, "演练"); err != nil || got != nil {
		t.Error("删除后仍可获取旧录音")
	}
	add("voice-000000000003", other, "lora")
	if got := lookup(); got.kind != "lora" || len(got.audio) != 0 {
		t.Error("训练音色推理无需读取试听录音")
	}
	if _, err := store.SQL.ExecContext(ctx, "ALTER TABLE voice_profiles RENAME TO unavailable_voices"); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.lookupVoice(ctx, "演练"); err == nil || got != nil {
		t.Error("无法确定音色存在时不应回退到缓存")
	}
}
