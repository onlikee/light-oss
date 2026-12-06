package integration_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Exercise startup's lineage check through the storage reconciliation command.
// The bare migrator used by the other integration tests has no startup guard.
func TestMySQLServerMigrationLineage(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	start := newMigrationTestServer(t)

	root := t.TempDir()
	if output, err := start(dsn, root, "-reconcile-storage-only"); err != nil {
		t.Fatalf("start on empty database: %v\n%s", err, output)
	}
	migrator := newMigrator(t, dsn)
	if err := migrator.Migrate(1); err != nil {
		t.Fatalf("prepare squashed v1: %v", err)
	}
	if output, err := start(dsn, root, "-reconcile-storage-only"); err != nil {
		t.Fatalf("start on squashed v1: %v\n%s", err, output)
	}
	version, dirty, err := migrator.Version()
	if err != nil || version != latestMigrationVersion || dirty {
		t.Fatalf("version after startup = %d, dirty=%t, err=%v", version, dirty, err)
	}

	legacyDSN := newIsolatedMySQLDatabase(t)
	legacy := newMigrator(t, legacyDSN)
	for version := 1; version <= 12; version++ {
		// Only the version marker is needed here. Historical v1 had no blob ledger.
		if err := legacy.Force(version); err != nil {
			t.Fatalf("seed historical version %d: %v", version, err)
		}
		output, err := start(legacyDSN, root, "-reconcile-storage-only")
		if err == nil || !strings.Contains(output, fmt.Sprintf("unsupported historical migration version %d:", version)) {
			t.Fatalf("expected startup to reject historical v%d: err=%v\n%s", version, err, output)
		}
		current, dirty, err := legacy.Version()
		if err != nil || current != uint(version) || dirty {
			t.Fatalf("startup changed historical v%d to %d, dirty=%t, err=%v", version, current, dirty, err)
		}
	}
}

func newMigrationTestServer(t *testing.T) func(string, string, ...string) (string, error) {
	t.Helper()
	server := filepath.Join(t.TempDir(), "server.exe")
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", server, "./cmd/server")
	build.Dir = ".."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build server: %v\n%s", err, output)
	}

	return func(dsn, storageRoot string, args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, server, args...)
		cmd.Dir = ".."
		cmd.Env = append(os.Environ(), "DB_DSN="+dsn, "APP_STORAGE_MODE=local", "APP_STORAGE_ROOT="+storageRoot)
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
}
