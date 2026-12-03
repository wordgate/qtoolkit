package growth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/db"
)

func TestSweep_DeletesOldOnly(t *testing.T) {
	useDB(t)
	now := time.Now()
	for i, age := range []time.Duration{100 * 24 * time.Hour, 91 * 24 * time.Hour, 89 * 24 * time.Hour, time.Hour} {
		r := toRow(&Event{Name: "x", AnonID: "a", At: now.Add(-age)}, now.Add(-age))
		r.Path = string(rune('a' + i))
		require.True(t, enqueue(r))
	}
	flush()
	n, err := Sweep(context.Background(), 90*24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)
	var left []string
	require.NoError(t, db.Get().Model(&eventRow{}).Order("path").Pluck("path", &left).Error)
	assert.Equal(t, []string{"c", "d"}, left)
}
