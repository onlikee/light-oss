package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestWriteErrorUsesDriverCodesAndPreservesCause(t *testing.T) {
	mysqlDB := &gorm.DB{Config: &gorm.Config{Dialector: gormmysql.Open("")}}
	sqliteDB, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sqliteDB.Exec("PRAGMA foreign_keys=ON").Error; err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE parent (id INTEGER PRIMARY KEY, name TEXT UNIQUE)",
		"CREATE TABLE child (id INTEGER REFERENCES parent(id))",
		"INSERT INTO parent VALUES (1, 'one')",
	} {
		if err := sqliteDB.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name        string
		db          *gorm.DB
		cause, want error
	}{
		{"mysql_duplicate", mysqlDB, &mysql.MySQLError{Number: 1062}, ErrDuplicate},
		{"mysql_parent", mysqlDB, &mysql.MySQLError{Number: 1451}, ErrForeignKey},
		{"mysql_child", mysqlDB, &mysql.MySQLError{Number: 1452}, ErrForeignKey},
		{"mysql_other", mysqlDB, &mysql.MySQLError{Number: 1213, Message: "duplicate"}, nil},
		{"sqlite_primary_key", sqliteDB, sqliteDB.Exec("INSERT INTO parent VALUES (1, 'two')").Error, ErrDuplicate},
		{"sqlite_unique", sqliteDB, sqliteDB.Exec("INSERT INTO parent VALUES (2, 'one')").Error, ErrDuplicate},
		{"sqlite_foreign_key", sqliteDB, sqliteDB.Exec("INSERT INTO child VALUES (3)").Error, ErrForeignKey},
		{"sqlite_other", sqliteDB, sqliteDB.Exec("SELECT * FROM duplicate").Error, nil},
		{"plain_text", mysqlDB, errors.New("duplicate; foreign key constraint fails"), nil},
		{"translated", mysqlDB, gorm.ErrDuplicatedKey, ErrDuplicate},
		{"not_found", sqliteDB, gorm.ErrRecordNotFound, ErrNotFound},
		{"canceled", mysqlDB, context.Canceled, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cause == nil {
				t.Fatal("expected underlying database error")
			}
			wrapped := fmt.Errorf("write metadata: %w", tc.cause)
			got := writeError(tc.db, wrapped)
			if !errors.Is(got, wrapped) {
				t.Fatalf("lost underlying error: %v", got)
			}
			for _, kind := range []error{ErrDuplicate, ErrForeignKey, ErrNotFound} {
				if errors.Is(got, kind) != (tc.want == kind) {
					t.Fatalf("classification of %v: matched %v = %t", got, kind, errors.Is(got, kind))
				}
			}
		})
	}
}
