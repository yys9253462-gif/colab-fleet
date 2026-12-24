package racer

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestPendingPublicIntentBlocksRacerDispatch(t *testing.T) {
	alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		t.Fatal("must not issue allocation")
		return nil, nil
	}}
	env := newRacerTestEnv(t, alloc, nil)
	ctx := t.Context()
	if !env.svc.isAccountEligibleForStaggerWave(ctx, "live", "acc-r1", false, true) {
		t.Fatal("fixture must be eligible at baseline")
	}
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links(account_id,endpoint,runtime_id,owner_hash,pending_create,released,updated_at)
        VALUES('acc-r1','nexus-fixture','nexus-fixture','fake-owner',1,0,?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if env.svc.isAccountEligibleForStaggerWave(ctx, "live", "acc-r1", false, true) {
		t.Fatal("stagger allowed a new create despite pending runtime")
	}
	eligible, _, err := env.svc.loadEligibleAccountsWithReader(ctx, env.store.Reader(), "live", StartRacerRequest{AccountIDs: []string{"acc-r1"}}, new(int), func(string, string, string, string, string, int) {}, 0, nil)
	if err != nil || len(eligible) != 0 {
		t.Fatalf("pending runtime did not block new dispatch: %v err=%v", eligible, err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, "UPDATE colab_public_runtime_links SET pending_create=0 WHERE account_id='acc-r1'"); err != nil {
		t.Fatal(err)
	}
	if !env.svc.isAccountEligibleForStaggerWave(ctx, "live", "acc-r1", false, true) {
		t.Fatal("confirmed intent remained blocked")
	}
}
