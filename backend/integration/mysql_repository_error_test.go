package integration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-sql-driver/mysql"

	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
)

func TestMySQLRepositoryErrors(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	if err := newMigrator(t, dsn).Up(); err != nil {
		t.Fatal(err)
	}
	db := openGorm(t, dsn)
	ctx := context.Background()
	buckets := repository.NewBucketRepository(db)
	objects := repository.NewObjectRepository(db)
	if err := buckets.Create(ctx, &model.Bucket{Name: "existing"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		err, want error
		number    uint16
	}{
		{buckets.Create(ctx, &model.Bucket{Name: "existing"}), repository.ErrDuplicate, 1062},
		{objects.CreateBatch(ctx, []model.Object{{BucketName: "absent", ObjectKey: "file"}}, 1), repository.ErrForeignKey, 1452},
	} {
		var native *mysql.MySQLError
		if !errors.Is(tc.err, tc.want) || !errors.As(tc.err, &native) || native.Number != tc.number {
			t.Errorf("got %v, want %v and MySQL error %d", tc.err, tc.want, tc.number)
		}
	}
	if _, err := objects.FindActive(ctx, "existing", "missing"); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("missing object: %v", err)
	}
}
