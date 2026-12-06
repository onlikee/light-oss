package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/service"
)

// Physical storage preserves spelling even if an existing ledger has a
// case-insensitive unique path index. Never report such an alias as tracked.
func TestMySQLInventoryRejectsCollatingOrphanAlias(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	if err := newMigrator(t, dsn).Up(); err != nil {
		t.Fatal(err)
	}
	db := openGorm(t, dsn)
	root := t.TempDir()
	graph := newSharedFilesystemServiceGraph(t, db, root)
	r := service.NewStorageReconciler(zap.NewNop(), graph.store, graph.blobs, time.Hour)
	dir := filepath.Join(root, "objects")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Blob"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "blob")); err == nil {
		t.Skip("test volume uses case-insensitive filenames")
	}
	ctx := context.Background()
	if report, err := r.Reconcile(ctx); err != nil || report.RegisteredOrphans != 1 {
		t.Fatalf("initial reconciliation: report=%+v err=%v", report, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blob"), []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx); err == nil || !strings.Contains(err.Error(), "conflicts with ledger path") {
		t.Fatalf("expected a distinct unregistrable path to fail reconciliation, got %v", err)
	}
	var quota model.SystemStorageQuota
	if err := db.First(&quota).Error; err != nil || quota.ReconciledAt != nil || quota.UsedBytes != 3 {
		t.Fatalf("quota=%+v err=%v", quota, err)
	}
}
