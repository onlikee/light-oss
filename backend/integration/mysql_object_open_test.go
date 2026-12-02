package integration_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/service"
)

type objectOpenFunc func(string) (io.ReadCloser, error)

func (open objectOpenFunc) Open(path string) (io.ReadCloser, error) { return open(path) }

func TestMySQLObjectOpenDuringCrossInstanceChanges(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	if err := newMigrator(t, dsn).Up(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	first := newSharedFilesystemServiceGraph(t, openGorm(t, dsn), root)
	second := newSharedFilesystemServiceGraph(t, openGorm(t, dsn), root)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := first.db.WithContext(ctx).Create(&model.Bucket{Name: "shared"}).Error; err != nil {
		t.Fatal(err)
	}

	write := func(contents, visibility string) *model.Object {
		t.Helper()
		object, err := second.objects.Upload(ctx, service.UploadObjectInput{
			BucketName: "shared", ObjectKey: "read.txt", Body: strings.NewReader(contents),
			Visibility: visibility, AllowOverwrite: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return object
	}
	original := write("first", "public")
	var replacement *model.Object
	opens := 0
	reader := objectOpenFunc(func(path string) (io.ReadCloser, error) {
		opens++
		switch opens {
		case 1:
			if path != original.StoragePath {
				t.Fatalf("unexpected original path %q", path)
			}
			// This is the precise interval between metadata selection and OS open.
			replacement = write("second", "private")
			if err := second.cleanup.RunOnceAtDatabaseTime(ctx); err != nil {
				t.Fatal(err)
			}
		case 2:
			if path != replacement.StoragePath {
				t.Fatalf("unexpected retry path %q", path)
			}
			// NOWAIT distinguishes a held row lock from scheduler delays.
			var id uint64
			err := second.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				return tx.Raw("SELECT id FROM objects WHERE id = ? FOR UPDATE NOWAIT", replacement.ID).Row().Scan(&id)
			})
			var lockErr *mysql.MySQLError
			if !errors.As(err, &lockErr) || lockErr.Number != 3572 {
				t.Fatalf("competing writer acquired a row while its handle was being opened: %v", err)
			}
		default:
			t.Fatalf("unexpected storage open #%d", opens)
		}
		return first.store.Open(path)
	})
	withReader := func(reader service.BlobReader) *service.ObjectService {
		return service.NewObjectService(first.db, repository.NewBucketRepository(first.db), repository.NewObjectRepository(first.db), repository.NewRecycleBinRepository(first.db), reader, first.lifecycle)
	}
	objects := withReader(reader)
	selected, handle, err := objects.Open(ctx, "shared", "read.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	if opens != 2 || selected.StoragePath != replacement.StoragePath || selected.Visibility != model.VisibilityPrivate || selected.ETag != replacement.ETag {
		t.Fatalf("opened metadata = %+v, want private replacement %+v", selected, replacement)
	}
	// The writer must now finish even though the response is still unread.
	last := write("third", "public")
	if runtime.GOOS != "windows" {
		if err := second.cleanup.RunOnceAtDatabaseTime(ctx); err != nil {
			t.Fatal(err)
		}
	}
	body, err := io.ReadAll(handle)
	if err != nil || string(body) != "second" {
		t.Fatalf("held handle = %q, err %v", body, err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}

	// Retire the last version in the same interval, this time without a replacement.
	deletingReader := objectOpenFunc(func(path string) (io.ReadCloser, error) {
		if path != last.StoragePath {
			t.Fatalf("unexpected path before deletion: %q", path)
		}
		if err := second.objects.Delete(ctx, "shared", "read.txt"); err != nil {
			t.Fatal(err)
		}
		var entry model.RecycleBinObject
		if err := second.db.WithContext(ctx).First(&entry, "storage_path = ?", path).Error; err != nil {
			t.Fatal(err)
		}
		result, err := second.recycle.DeleteObjects(ctx, []uint64{entry.ID})
		if err != nil || result.DeletedCount != 1 {
			t.Fatalf("permanent delete = %+v, err %v", result, err)
		}
		if err := second.cleanup.RunOnceAtDatabaseTime(ctx); err != nil {
			t.Fatal(err)
		}
		return first.store.Open(path)
	})
	selected, deletedHandle, err := withReader(deletingReader).Open(ctx, "shared", "read.txt")
	appErr := apperrors.From(err)
	if selected != nil || deletedHandle != nil || appErr == nil || appErr.Status != http.StatusNotFound || appErr.Code != "object_not_found" {
		t.Fatalf("permanently deleted object metadata=%+v handle=%v error=%v", selected, deletedHandle, err)
	}

}
