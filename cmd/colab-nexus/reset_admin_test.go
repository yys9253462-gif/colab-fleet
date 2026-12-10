package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestResetAdminCLITargetAndInput(t *testing.T) {
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_DB_PATH", "")
	t.Setenv("COLAB_NEXUS_DATA_DIR", "")
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "nexus_v2.db")
	var out bytes.Buffer
	const password = "  synthetic secret for CLI recovery  "
	for _, args := range [][]string{
		{"--check"}, {"--check", "--db-path", "relative.db"},
		{"--password=" + password, "--db-path", p}, {"--password-stdin", password, "--db-path", p},
		{"--check", "--password-stdin", "--db-path", p}, {"--check", "--db-path", p},
	} {
		err := runResetAdmin(args, strings.NewReader(""), &out)
		if err == nil || strings.Contains(err.Error(), password) || strings.Contains(out.String(), password) {
			t.Fatal("invalid input/target accepted or echoed")
		}
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("CLI created a missing database")
	}
	store, err := db.Open(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service := auth.NewService(store, 24)
	const original = "synthetic before recovery"
	orig, _, err := service.SetupAdmin(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--password-stdin", "--db-path", p}
	if err = runResetAdmin([]string{"--check", "--db-path", p}, strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), "有效会话：1") {
		t.Fatal("wrong preflight count", err)
	}
	for _, bad := range []string{"weak", "contains\nmultiple\nlines", strings.Repeat("a", 129), string([]byte{0xff}) + password} {
		if err = runResetAdmin(args, strings.NewReader(bad), &out); !errors.Is(err, auth.ErrRecoveryPassword) {
			t.Fatal("invalid input was accepted", err)
		}
	}
	if ok, err := service.VerifySession(ctx, orig); err != nil || !ok {
		t.Fatal("rejected input mutated active session")
	}
	if err = runResetAdmin(args, strings.NewReader(password+"\r\n"), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), password) {
		t.Fatal("recovery printed password")
	}
	if _, _, _, err = service.Login(ctx, password, "normal"); err != nil {
		t.Fatal("new password failed normal login", err)
	}
}
