package announcement

import (
	"context"
	"time"

	"github.com/wordgate/qtoolkit/api"
	"gorm.io/gorm"
)

func activate(_ context.Context, _ *gorm.DB, a *Announcement) error {
	if a.ExpiresAt > 0 && time.Now().Unix() > a.ExpiresAt {
		return api.NewError(409, "cannot activate an expired announcement")
	}
	a.IsActive = true
	return nil
}

func deactivate(_ context.Context, _ *gorm.DB, a *Announcement) error {
	a.IsActive = false
	return nil
}
