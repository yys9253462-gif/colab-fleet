package app

import (
	"os"
	"path/filepath"
	"testing"

	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestPublicRuntimeIdentityPersistsWithoutWritableSidecar(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	ctx := t.Context()
	const endpoint = "gpu-fixture-no-sidecar"
	const runtimeID = "nexus-fixture-no-sidecar"
	// Fixture only: a directory where the sidecar file normally lives forces
	// sidecar I/O failure. The database remains the durable source.
	target := filepath.Join(dir, cliPublicRuntimesSidecarName)
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := app.bridge.rememberPublicRuntimeID(ctx, "acc-cli-rt", endpoint, runtimeID); err != nil {
		t.Fatal(err)
	}
	b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	got, err := b.lookupPublicRuntimeIDChecked(ctx, "acc-cli-rt", endpoint)
	if got != runtimeID || err != nil {
		t.Fatalf("durable identity got=%q err=%v", got, err)
	}
	if err := b.rememberPublicRuntimeID(ctx, "acc-cli-rt", endpoint, "nexus-other"); !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("overwrote unresolved identity: %v", err)
	}
	if err := b.forgetPublicRuntimeIDIfMatch(ctx, "acc-cli-rt", endpoint, "nexus-other"); err != nil {
		t.Fatal(err)
	}
	if got := b.lookupPublicRuntimeID(ctx, "acc-cli-rt", endpoint); got != runtimeID {
		t.Fatalf("stale deletion removed active mapping %q", got)
	}
	if err := b.forgetPublicRuntimeIDIfMatch(ctx, "acc-cli-rt", endpoint, runtimeID); err != nil {
		t.Fatal(err)
	}
	got, err = b.lookupPublicRuntimeIDChecked(ctx, "acc-cli-rt", endpoint)
	if got != "" || err != nil {
		t.Fatalf("released tombstone fell back to broken sidecar got=%q err=%v", got, err)
	}
}

func TestPublicCreateIntentIsExclusiveAndProtectsAccountDeletion(t *testing.T) {
	app, _ := cliRuntimeFixture(t)
	ctx := t.Context()
	const acc = "acc-cli-rt"
	if err := app.bridge.setPublicCreateIntent(ctx, acc, "nexus-fixture-first", true); err != nil {
		t.Fatal(err)
	}
	if err := app.bridge.setPublicCreateIntent(ctx, acc, "nexus-fixture-second", true); !errors.Is(err, colab.ErrAllocationClaimBusy) {
		t.Fatalf("overlapping async create should fail pre-send: %v", err)
	}
	if err := app.Accounts.DeleteAccount(ctx, acc, "test"); err == nil {
		t.Fatal("pending creation lost by account deletion")
	}
	// Definitive rejection/confirmation closes precisely the original ID.
	if err := app.bridge.setPublicCreateIntent(ctx, acc, "nexus-fixture-first", false); err != nil {
		t.Fatal(err)
	}
	if err := app.bridge.setPublicCreateIntent(ctx, acc, "nexus-fixture-second", true); err != nil {
		t.Fatalf("cleared intent blocked next create: %v", err)
	}
}
