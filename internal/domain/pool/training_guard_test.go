package pool

import (
	"errors"
	"testing"
	"time"
)

func TestOrdinaryDeleteProtectsExclusiveNode(t *testing.T) {
	env := newPoolTestEnv(t)
	seedAccountAndColabNode(t, env.store, "acc-exclusive", "node-exclusive", 10, 1, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET lock_holder='busy',source_type='ssh' WHERE id='node-exclusive'"); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.DeleteNode(t.Context(), "node-exclusive", "test"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("普通删除绕过独占锁：%v", err)
	}
	if err := env.svc.ForceDeleteNode(t.Context(), "node-exclusive", "test"); err != nil {
		t.Fatal(err)
	}
}
