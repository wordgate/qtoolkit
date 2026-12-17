package course

import (
	"context"

	"gorm.io/gorm"
)

// beforeSave holds the rules the binding tags cannot express. old is nil on
// create. Return an *api.Error for anything the client should read.
func beforeSave(ctx context.Context, tx *gorm.DB, old, row *Course) error {
	return nil
}
