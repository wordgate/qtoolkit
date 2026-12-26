package growth

import (
	"context"
	"fmt"
	"time"

	"github.com/wordgate/qtoolkit/db"
)

const sweepBatch = 50_000

// Sweep deletes events received more than olderThan ago, in batches, and
// returns how many it deleted. Links are kept. It also deletes entries of Forget that no
// waiting row can need any more. The app schedules it.
func Sweep(ctx context.Context, olderThan time.Duration) (int64, error) {
	now := time.Now()
	if err := db.Get().WithContext(ctx).Where("at < ?", now.Add(-forgottenKeep)).Delete(&forgottenRow{}).Error; err != nil {
		return 0, fmt.Errorf("growth: sweep: %w", err)
	}
	cutoff := now.Add(-olderThan)
	var total int64
	for {
		res := db.Get().WithContext(ctx).Where("received_at < ?", cutoff).Limit(sweepBatch).Delete(&eventRow{})
		if res.Error != nil {
			return total, fmt.Errorf("growth: sweep: %w", res.Error)
		}
		total += res.RowsAffected
		if res.RowsAffected < sweepBatch {
			return total, nil
		}
	}
}
