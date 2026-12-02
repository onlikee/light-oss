package repository

import (
	"errors"

	"gorm.io/gorm"
)

// Repository callers can use errors.Is independently of the database driver.
var (
	ErrDuplicate  = gorm.ErrDuplicatedKey
	ErrForeignKey = gorm.ErrForeignKeyViolated
	ErrNotFound   = gorm.ErrRecordNotFound
)

// Each supported dialect translates its own concrete driver's constraint
// codes. Preserve the original error for logging and errors.As.
func writeError(db *gorm.DB, err error) error {
	if err == nil {
		return nil
	}
	translator, ok := db.Dialector.(gorm.ErrorTranslator)
	if !ok {
		return err
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		switch kind := translator.Translate(cause); kind {
		case ErrDuplicate, ErrForeignKey:
			if errors.Is(err, kind) {
				return err
			}
			return errors.Join(kind, err)
		}
	}
	return err
}
