package growth

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/db"
	"gorm.io/gorm"
)

// useWriter gives a test an empty database, the event "e" and counters at zero.
func useWriter(t *testing.T) {
	t.Helper()
	useDB(t)
	resetRegistry()
	resetCounters()
	Events("e")
}

// rowAt is the row of an event "e" that some process received at the given time.
func rowAt(received time.Time, e Event) eventRow {
	e.Name, e.At = "e", received
	return toRow(&e, received)
}

func trackE(t *testing.T, e Event) {
	t.Helper()
	e.Name = "e"
	require.True(t, Track(context.Background(), e))
}

// closeSoon is Close by a service that does not wait forever.
func closeSoon(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	require.NoError(t, Close(ctx), "Close must be answered")
}

// ids lists what is stored as "anon/user", oldest first.
func ids(t *testing.T) []string {
	t.Helper()
	out := []string{}
	for _, r := range storedEvents(t) {
		out = append(out, r.AnonID+"/"+r.UserID)
	}
	return out
}

func linkIDs(t *testing.T) []string {
	t.Helper()
	var links []linkRow
	require.NoError(t, db.Get().Order("anon_id, user_id").Find(&links).Error)
	out := []string{}
	for _, l := range links {
		out = append(out, l.AnonID+"/"+l.UserID)
	}
	return out
}

// withoutTable takes a table away until the returned function (or the test's end) brings it back.
func withoutTable(t *testing.T, name string) (restore func()) {
	t.Helper()
	require.NoError(t, db.Get().Exec("RENAME TABLE "+name+" TO "+name+"_away").Error)
	away := true
	restore = func() {
		if away {
			require.NoError(t, db.Get().Exec("RENAME TABLE "+name+"_away TO "+name).Error)
			away = false
		}
	}
	t.Cleanup(restore)
	return restore
}

func TestWriter_FailedWriteIsCounted(t *testing.T) {
	useWriter(t)
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	restore := withoutTable(t, "growth_events")

	trackE(t, Event{AnonID: "secret-anon"})
	trackE(t, Event{UserID: "secret-user"})
	closeSoon(t)
	assert.EqualValues(t, 2, droppedCounts()["write_failed"])
	assert.Equal(t, 1, strings.Count(logged.String(), "\n"), logged.String())
	assert.NotContains(t, logged.String(), "secret")

	restore()
	trackE(t, Event{AnonID: "next"})
	closeSoon(t)
	assert.Equal(t, []string{"next/"}, ids(t))
	assert.EqualValues(t, 2, droppedCounts()["write_failed"])
}

func TestWriter_BatchIsAllOrNothing(t *testing.T) {
	useWriter(t)
	restore := withoutTable(t, "growth_links")
	trackE(t, Event{AnonID: "A"})
	trackE(t, Event{AnonID: "A", UserID: "7"})
	closeSoon(t)
	restore()
	assert.Empty(t, ids(t), "no events without their links")
	assert.EqualValues(t, 2, droppedCounts()["write_failed"])
}

// Another connection holds a lock the batch needs, as a dead connection or a stalled server would.
func TestWriter_HangingWriteEnds(t *testing.T) {
	useWriter(t)
	timeout := writeTimeout
	writeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { writeTimeout = timeout })

	held := rowAt(time.Now(), Event{EID: EID("e", "held")})
	blocker := db.Get().Begin()
	require.NoError(t, blocker.Create(&held).Error)
	t.Cleanup(func() { blocker.Rollback() })

	trackE(t, Event{EID: EID("e", "held"), AnonID: "waits"})
	closeSoon(t)
	assert.EqualValues(t, 1, droppedCounts()["write_failed"])
	// First: the server does not notice that the writer has gone. The statement goes on
	// waiting there, and later inserts beside it wait behind it.
	require.NoError(t, blocker.Rollback().Error)
	trackE(t, Event{AnonID: "next"})
	closeSoon(t)
	assert.Equal(t, []string{"next/"}, ids(t))
}

func TestWriter_PanickingWriteEnds(t *testing.T) {
	useWriter(t)
	create := db.Get().Callback().Create()
	require.NoError(t, create.Before("gorm:create").Register("test:panic", func(tx *gorm.DB) {
		if tx.Statement.Table == "growth_links" {
			panic("planted")
		}
	}))
	remove := func() { _ = db.Get().Callback().Create().Remove("test:panic") }
	defer remove()

	trackE(t, Event{AnonID: "A", UserID: "7"})
	closeSoon(t)
	assert.EqualValues(t, 1, droppedCounts()["write_failed"])
	remove()
	trackE(t, Event{AnonID: "next"})
	closeSoon(t)
	assert.Equal(t, []string{"next/"}, ids(t))
}

// db.Get panics while database.dsn is missing. A process keeps its connection for life, so
// this one runs in a process of its own.
func TestWriter_NoDatabase(t *testing.T) {
	const child = "GROWTH_TEST_NO_DATABASE"
	if os.Getenv(child) == "" {
		useWriter(t)
		cmd := exec.Command(os.Args[0], "-test.run=^TestWriter_NoDatabase$")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Equal(t, []string{"next/"}, ids(t))
		return
	}
	Events("e")
	trackE(t, Event{AnonID: "lost"})
	closeSoon(t)
	assert.EqualValues(t, 1, droppedCounts()["write_failed"])
	viper.Set("database.dsn", os.Getenv("GROWTH_TEST_DSN"))
	trackE(t, Event{AnonID: "next"})
	closeSoon(t)
}

// Close waits for what was accepted before it, not for what others go on sending.
func TestClose_ReturnsWhileEventsKeepComing(t *testing.T) {
	useWriter(t)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				Track(context.Background(), Event{Name: "e"})
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped; flush() })
	require.Eventually(t, func() bool { return len(queue) > batchSize }, 5*time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	require.NoError(t, Close(ctx))
}
