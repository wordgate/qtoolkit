package growth

import (
	"context"
	"errors"
	"fmt"

	"github.com/wordgate/qtoolkit/db"
	"gorm.io/gorm"
)

// ErrNoUserID is returned by Forget for an empty user id, which would match
// every anonymous row.
var ErrNoUserID = errors.New("growth: empty user id")

// Forget erases a user's events, the anonymous events of browsers linked only to
// them, and their links. A browser shared with another user keeps its anonymous
// events and that user's events. It
// returns the number of events deleted.
func Forget(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, ErrNoUserID
	}
	if err := Close(ctx); err != nil {
		return 0, err
	}
	g := db.Get()
	if g == nil {
		return 0, fmt.Errorf("growth: database unavailable: %w", db.GetError())
	}
	var deleted int64
	err := g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var anons []string
		// Browsers linked to this user and to no one else: their anonymous events are the
		// user's. A browser shared with another user keeps its anonymous events.
		own := tx.Model(&linkRow{}).Select("anon_id").Where("user_id = ?", userID)
		shared := tx.Model(&linkRow{}).Select("anon_id").Where("user_id <> ?", userID)
		if err := tx.Model(&linkRow{}).Distinct("anon_id").
			Where("anon_id IN (?) AND anon_id NOT IN (?)", own, shared).Pluck("anon_id", &anons).Error; err != nil {
			return err
		}
		res := tx.Where("user_id = ?", userID).Delete(&eventRow{})
		if res.Error != nil {
			return res.Error
		}
		deleted = res.RowsAffected
		if len(anons) > 0 {
			res = tx.Where("anon_id IN ? AND user_id = ''", anons).Delete(&eventRow{})
			if res.Error != nil {
				return res.Error
			}
			deleted += res.RowsAffected
		}
		return tx.Where("user_id = ?", userID).Delete(&linkRow{}).Error
	})
	if err != nil {
		return 0, err
	}
	seenMu.Lock()
	for k := range seen {
		if k[1] == userID {
			delete(seen, k)
		}
	}
	seenMu.Unlock()
	return deleted, nil
}
