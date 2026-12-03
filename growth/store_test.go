package growth

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/db"
)

// useDB points qtoolkit/db at GROWTH_TEST_DSN (a real MySQL), migrates, and
// empties both tables. The k2ci suite fails on any skip.
func useDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("GROWTH_TEST_DSN")
	if dsn == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("GROWTH_TEST_DSN must be set in CI")
		}
		t.Skip("GROWTH_TEST_DSN not set")
	}
	if viper.GetString("database.dsn") != dsn {
		viper.Set("database.dsn", dsn)
		db.Reset()
	}
	require.NoError(t, Migrate())
	flush()
	require.NoError(t, db.Get().Exec("TRUNCATE TABLE growth_events").Error)
	require.NoError(t, db.Get().Exec("TRUNCATE TABLE growth_links").Error)
	resetSeen()
}

func storedEvents(t *testing.T) []eventRow {
	t.Helper()
	flush()
	var rows []eventRow
	require.NoError(t, db.Get().Order("id").Find(&rows).Error)
	return rows
}

func TestTrack_WritesRow(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("signup")
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	ok := Track(context.Background(), Event{Name: "signup", Scope: "shop1", UserID: "42", AnonID: "anon1", Client: "web",
		At: at, Value: 990, Path: "/pricing", Country: "JP", Props: Props{"plan": "pro"}})
	require.True(t, ok)
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	r := rows[0]
	assert.Equal(t, "signup", r.Name)
	assert.Equal(t, "shop1", r.Scope)
	assert.Equal(t, "42", r.UserID)
	assert.Equal(t, int64(990), r.Value)
	assert.True(t, at.Equal(r.At), "at %v vs %v", at, r.At)
	assert.WithinDuration(t, time.Now(), r.ReceivedAt, time.Minute)
	require.NotNil(t, r.Props)
	assert.JSONEq(t, `{"plan":"pro"}`, *r.Props)
	assert.Nil(t, r.EID)
}

func TestTrack_UnknownEventRejected(t *testing.T) {
	useDB(t)
	resetRegistry()
	assert.False(t, Track(context.Background(), Event{Name: "nope", UserID: "1"}))
	assert.Empty(t, storedEvents(t))
}

func TestTrack_BackfillAtNotClamped(t *testing.T) {
	useDB(t)
	resetRegistry()
	ServerOnly("paid")
	old := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	require.True(t, Track(context.Background(), Event{Name: "paid", UserID: "1", At: old}))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.True(t, old.Equal(rows[0].At))
}

func TestWriter_DuplicateEidStoredOnce(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("click")
	e := Event{Name: "click", AnonID: "a1", EID: "6f1c1f0e-8a59-4b5e-9a39-3c7a5d1f2b10"}
	require.True(t, Track(context.Background(), e))
	flush()
	require.True(t, Track(context.Background(), e)) // a retrying client resends
	assert.Len(t, storedEvents(t), 1)
}

func TestWriter_OversizedFieldStillLands(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("view")
	long := "/" + strings.Repeat("é", 300) // 601 bytes, multi-byte runes
	ctx := context.Background()
	require.True(t, Track(ctx, Event{Name: "view", AnonID: "a1"}))
	require.True(t, Track(ctx, Event{Name: "view", AnonID: "a2", Path: long, Country: "JPN", UtmSource: "bad\xffutf8"}))
	require.True(t, Track(ctx, Event{Name: "view", AnonID: "a3"}))
	rows := storedEvents(t)
	require.Len(t, rows, 3)
	assert.LessOrEqual(t, len(rows[1].Path), 255)
	assert.True(t, strings.HasPrefix(long, rows[1].Path))
	assert.Equal(t, "JP", rows[1].Country)
	assert.Equal(t, "badutf8", rows[1].UtmSource)
}

func TestWriter_PropsOver1KBDropped(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("view")
	require.True(t, Track(context.Background(), Event{Name: "view", AnonID: "a1", Props: Props{"x": strings.Repeat("y", 1100)}}))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Props)
}

func TestTrack_LinksAnonAndUser(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("login")
	ctx := context.Background()
	require.True(t, Track(ctx, Event{Name: "login", Scope: "s", AnonID: "a1", UserID: "7"}))
	require.True(t, Track(ctx, Event{Name: "login", Scope: "s", AnonID: "a1", UserID: "7"}))
	require.True(t, Track(ctx, Event{Name: "login", Scope: "s", AnonID: "a1"}))
	flush()
	var links []linkRow
	require.NoError(t, db.Get().Find(&links).Error)
	require.Len(t, links, 1)
	assert.Equal(t, "a1", links[0].AnonID)
	assert.Equal(t, "7", links[0].UserID)
	assert.Equal(t, "s", links[0].Scope)
}

// A client can backdate "at" by up to 7 days; the earliest link must not be winnable that way.
func TestTrack_LinkTimeIsReceiveTime(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("login")
	require.True(t, Track(context.Background(), Event{Name: "login", AnonID: "a1", UserID: "7", At: time.Now().Add(-6 * 24 * time.Hour)}))
	flush()
	var links []linkRow
	require.NoError(t, db.Get().Find(&links).Error)
	require.Len(t, links, 1)
	assert.WithinDuration(t, time.Now(), links[0].CreatedAt, time.Minute)
}

// flush writes everything queued so far (tests).
func flush() { _ = Close(context.Background()) }

func TestClose_WritesQueued(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("page_view")
	for i := 0; i < 3; i++ {
		require.True(t, Track(context.Background(), Event{Name: "page_view", AnonID: "a"}))
	}
	require.NoError(t, Close(context.Background()))
	var n int64
	require.NoError(t, db.Get().Model(&eventRow{}).Count(&n).Error)
	assert.EqualValues(t, 3, n)
}

func TestClose_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, Close(ctx), context.Canceled)
}

func TestTrack_EIDMakesRetriesIdempotent(t *testing.T) {
	useDB(t)
	resetRegistry()
	Events("paid")
	e := Event{Name: "paid", EID: EID("paid", "order-1"), UserID: "7", Value: 990}
	Track(context.Background(), e)
	Track(context.Background(), e)
	assert.Len(t, storedEvents(t), 1)
}
