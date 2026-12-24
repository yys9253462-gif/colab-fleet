package pool

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
)

func TestUnresolvedPublicIntentRemainsVisibleAndManuallyReviewable(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	seedAccountAndColabNode(t, e.store, "acc-public-intent", "node-public-intent", 100, 1.96, core.UTCNowISO(), "")
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links(account_id,endpoint,runtime_id,owner_hash,pending_create,released,updated_at)
         VALUES('acc-public-intent','nexus-fixture-notice','nexus-fixture-notice','fake-owner',1,0,'2020-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	notices, err := e.svc.unlocatedWinners(ctx, nil)
	if err != nil || len(notices) != 1 || notices[0].NoticeID != "pci-nexus-fixture-notice" {
		t.Fatalf("pending intent missing: %+v err=%v", notices, err)
	}
	if err := e.svc.acknowledgeWinner(ctx, notices[0].NoticeID); err != nil {
		t.Fatal(err)
	}
	var pending, released int
	if err := e.store.SQL.QueryRowContext(ctx, "SELECT pending_create,released FROM colab_public_runtime_links WHERE runtime_id='nexus-fixture-notice'").Scan(&pending, &released); err != nil || pending != 0 || released != 0 {
		t.Fatalf("manual review should clear gate without claiming cloud stopped pending=%d released=%d error=%v", pending, released, err)
	}
}
