package auth

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestAdminRecovery(t *testing.T) {
	verifyAdminRecovery(t, openTestAuthService(t))
}

func TestAdminRecoveryPostgres(t *testing.T) {
	dsn := os.Getenv("NEXUS_TEST_ADMIN_RECOVERY_PG_DSN")
	if dsn == "" {
		t.Skip("empty migrated PostgreSQL test database not configured")
	}
	store, err := db.OpenExisting(context.Background(), "", dsn, false)
	if err != nil {
		t.Fatal("opening isolated PostgreSQL fixture failed")
	}
	t.Cleanup(func() { store.Close() })
	verifyAdminRecovery(t, NewService(store, 24))
}

func verifyAdminRecovery(t *testing.T, service *Service) {
	t.Helper()
	ctx := context.Background()
	store := service.store
	const oldPassword = "old synthetic initial passphrase"
	const recovered = "  a new synthetic recovery passphrase  "
	initialized, active, err := CheckAdminRecovery(ctx, store)
	if err != nil || initialized || active != 0 {
		t.Fatal("expected a fresh initialized schema with no administrator or sessions")
	}
	if _, err := RecoverAdminPassword(ctx, store, recovered); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("uninitialized recovery: %v", err)
	}
	initialized, _, err = CheckAdminRecovery(ctx, store)
	if err != nil || initialized {
		t.Fatal("recovery initialized a blank account")
	}

	first, _, err := service.SetupAdmin(ctx, oldPassword)
	if err != nil {
		t.Fatal(err)
	}
	second, _, _, err := service.Login(ctx, oldPassword, "second")
	if err != nil {
		t.Fatal(err)
	}
	ticket, _, _, err := service.IssueStreamTicket("workbench_ws", first)
	if err != nil {
		t.Fatal(err)
	}
	var verifiedHash, verifiedSalt string
	if err := store.SQL.QueryRowContext(ctx, `SELECT password_hash,password_salt FROM admin_auth WHERE id=1`).Scan(&verifiedHash, &verifiedSalt); err != nil {
		t.Fatal(err)
	}
	revoked, err := RecoverAdminPassword(ctx, store, recovered)
	if err != nil || revoked != 2 {
		t.Fatalf("recover: revoked=%d err=%v", revoked, err)
	}
	if _, _, err := service.createSession(ctx, verifiedHash, verifiedSalt); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("stale in-flight login issued a session: %v", err)
	}
	initialized, active, err = CheckAdminRecovery(ctx, store)
	if err != nil || !initialized || active != 0 {
		t.Fatalf("status after recovery: active=%d err=%v", active, err)
	}
	var count int
	if err := store.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM admin_sessions").Scan(&count); err != nil || count != 2 {
		t.Fatalf("recovery issued a session: %d %v", count, err)
	}
	for _, token := range []string{first, second} {
		if ok, err := service.VerifySession(ctx, token); err != nil || ok {
			t.Fatalf("old session: %t %v", ok, err)
		}
	}
	if service.ConsumeStreamTicket(ctx, ticket, "workbench_ws") {
		t.Fatal("redeemed a pre-recovery stream ticket")
	}
	if _, _, _, err := service.Login(ctx, oldPassword, "old"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("old password: %v", err)
	}
	current, _, _, err := service.Login(ctx, recovered, "after-recovery")
	if err != nil {
		t.Fatal("normal login failed after recovery", err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE actor='cli-ops' AND action='auth.password_reset_cli' AND metadata_json='{"revoked_sessions":2}'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("sanitized audit: %d %v", count, err)
	}

	const final = "a freshly generated synthetic final password"
	start := make(chan struct{})
	webResult := make(chan error, 1)
	go func() {
		<-start
		webResult <- service.ChangePassword(ctx, recovered, "synthetic concurrent web password", current)
	}()
	close(start)
	if _, err := RecoverAdminPassword(ctx, store, final); err != nil {
		t.Fatal(err)
	}
	if err := <-webResult; err != nil && !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if _, _, _, err := service.Login(ctx, final, "after-race"); err != nil {
		t.Fatal("stale web change overwrote recovery", err)
	}
}

func TestAdminRecoveryAuditFailureRollsBack(t *testing.T) {
	s := openTestAuthService(t)
	ctx := context.Background()
	const old = "initial synthetic recovery password"
	token, _, err := s.SetupAdmin(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.store.SQL.ExecContext(ctx, `CREATE TRIGGER block_recovery_audit BEFORE INSERT ON audit_logs
		WHEN NEW.action='auth.password_reset_cli' BEGIN SELECT RAISE(ABORT,'synthetic audit failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := RecoverAdminPassword(ctx, s.store, "a sufficient new test passphrase"); err == nil || n != 0 {
		t.Fatal("recovery committed despite audit failure")
	}
	if ok, err := s.VerifySession(ctx, token); err != nil || !ok {
		t.Fatal("previous session was revoked by a failed recovery")
	}
	if _, _, _, err := s.Login(ctx, old, "after-rollback"); err != nil {
		t.Fatal("previous password did not survive rollback", err)
	}
}
