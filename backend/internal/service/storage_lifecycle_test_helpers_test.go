package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/storage"
)

type fakeBlobStore struct {
	mu             sync.Mutex
	identity       string
	files          map[string][]byte
	stageErr       error
	commitErr      error
	deleteErr      error
	deleteFailures int
	stageCalls     []string
	commitCalls    [][2]string
	deleteCalls    []string
}

func newFakeBlobStore() *fakeBlobStore {
	return &fakeBlobStore{
		identity: "11111111-1111-4111-8111-111111111111",
		files:    make(map[string][]byte),
	}
}

func (s *fakeBlobStore) Stage(
	ctx context.Context,
	path string,
	reader io.Reader,
	beforeWrite func(int64) error,
) (*storage.StoredFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if len(data) > 0 && beforeWrite != nil {
		if err := beforeWrite(int64(len(data))); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.stageCalls = append(s.stageCalls, path)
	s.files[path] = bytes.Clone(data)
	if s.stageErr != nil {
		return nil, s.stageErr
	}

	return &storage.StoredFile{
		RelativePath: path,
		Size:         int64(len(data)),
		ETag:         fmt.Sprintf("etag-%d", len(data)),
	}, nil
}

func (s *fakeBlobStore) Commit(stagingPath string, finalPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitCalls = append(s.commitCalls, [2]string{stagingPath, finalPath})
	if s.commitErr != nil {
		return s.commitErr
	}

	data, ok := s.files[stagingPath]
	if !ok {
		return &os.PathError{Op: "rename", Path: stagingPath, Err: os.ErrNotExist}
	}
	s.files[finalPath] = bytes.Clone(data)
	delete(s.files, stagingPath)
	return nil
}

func (s *fakeBlobStore) Open(path string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.files[path]
	if !ok {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), nil
}

func (s *fakeBlobStore) Delete(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls = append(s.deleteCalls, path)
	if s.deleteFailures > 0 {
		s.deleteFailures--
		return s.deleteErr
	}
	delete(s.files, path)
	return nil
}

func (s *fakeBlobStore) Inspect(ctx context.Context, path string) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.files[path]
	return int64(len(data)), ok, ctx.Err()
}

func (s *fakeBlobStore) Identity(context.Context) (string, error) {
	return s.identity, nil
}

func (s *fakeBlobStore) VisitManaged(ctx context.Context, pageSize int, visit func([]storage.ManagedObject) error) error {
	s.mu.Lock()
	var files []storage.ManagedObject
	for path, data := range s.files {
		if strings.HasPrefix(path, "objects/") || strings.HasPrefix(path, "staging/") {
			files = append(files, storage.ManagedObject{Key: path, Size: int64(len(data))})
		}
	}
	s.mu.Unlock()
	for len(files) > 0 {
		n := min(len(files), pageSize)
		if err := visit(files[:n]); err != nil {
			return err
		}
		files = files[n:]
	}
	return ctx.Err()
}

func (s *fakeBlobStore) put(path string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = bytes.Clone(data)
}

func (s *fakeBlobStore) has(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.files[path]
	return ok
}

func (s *fakeBlobStore) fileCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.files)
}

func newStorageLifecycleTestDB(t *testing.T, maxBytes uint64) (*gorm.DB, *repository.StorageBlobRepository) {
	t.Helper()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", uuid.NewString())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	if err := db.AutoMigrate(
		&model.SystemStorageQuota{},
		&model.StorageBlob{},
		&model.StorageCleanupJob{},
		&model.Bucket{},
		&model.Object{},
		&model.RecycleBinObject{},
	); err != nil {
		t.Fatalf("migrate sqlite: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&model.SystemStorageQuota{
		ID:        1,
		MaxBytes:  maxBytes,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create storage quota: %v", err)
	}

	return db, repository.NewStorageBlobRepository(db)
}

func loadStorageLifecycleQuota(t *testing.T, db *gorm.DB) model.SystemStorageQuota {
	t.Helper()
	var quota model.SystemStorageQuota
	if err := db.First(&quota, "id = ?", 1).Error; err != nil {
		t.Fatalf("load storage quota: %v", err)
	}
	return quota
}

func countStorageLifecycleRows(t *testing.T, db *gorm.DB, value any) int64 {
	t.Helper()
	var count int64
	if err := db.Model(value).Count(&count).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return count
}
