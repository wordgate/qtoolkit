package growth

import (
	"context"
	"fmt"
	"time"

	"github.com/wordgate/qtoolkit/db"
)

const sweepBatch = 50_000

// Sweep deletes events received more than olderThan ago, in batches, and
// returns how many it deleted. Links are kept. The app schedules it.
func Sweep(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	var total int64
	for {
		res := db.MustGet().WithContext(ctx).Where("received_at < ?", cutoff).Limit(sweepBatch).Delete(&eventRow{})
		if res.Error != nil {
			return total, fmt.Errorf("growth: sweep: %w", res.Error)
		}
		total += res.RowsAffected
		if res.RowsAffected < sweepBatch {
			return total, nil
		}
	}
}
