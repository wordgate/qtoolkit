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

func TestSweep_DeletesOldEntriesOfForget(t *testing.T) {
	useDB(t)
	now := time.Now()
	require.NoError(t, db.Get().Create(&[]forgottenRow{
		{UserID: "old", At: now.Add(-25 * time.Hour)},
		{UserID: "old", AnonID: "A", At: now.Add(-25 * time.Hour)},
		{UserID: "young", At: now.Add(-23 * time.Hour)},
	}).Error)
	n, err := Sweep(context.Background(), 90*24*time.Hour)
	require.NoError(t, err)
	assert.Zero(t, n, "only events count")
	_, err = Sweep(context.Background(), time.Hour)
	require.NoError(t, err)
	var left []string
	require.NoError(t, db.Get().Model(&forgottenRow{}).Pluck("user_id", &left).Error)
	assert.Equal(t, []string{"young"}, left)
}
