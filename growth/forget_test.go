package growth

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/db"
)

func TestForget_SharedBrowserKeepsOtherUser(t *testing.T) {
	bg := context.Background()
	useDB(t)
	resetRegistry()
	Events("e")
	for _, e := range []Event{
		{Name: "e", AnonID: "A"}, {Name: "e", AnonID: "A"}, // anonymous, browser A
		{Name: "e", AnonID: "A", UserID: "7"}, // links A->7
		{Name: "e", AnonID: "A", UserID: "9"}, // links A->9 (shared browser)
		{Name: "e", UserID: "9"}, {Name: "e", AnonID: "B"},
		{Name: "e", AnonID: "C"},              // anonymous, browser C
		{Name: "e", AnonID: "C", UserID: "7"}, // links C->7 only (7's own browser)
	} {
		Track(bg, e)
	}
	n, err := Forget(bg, "7")
	require.NoError(t, err)
	// 7's two identified events and browser C's anonymous event. Browser A is shared with 9,
	// so its anonymous events cannot be attributed to 7 and stay.
	assert.EqualValues(t, 3, n)
	var left []eventRow
	require.NoError(t, db.Get().Order("id").Find(&left).Error)
	got := [][2]string{}
	for _, r := range left {
		got = append(got, [2]string{r.AnonID, r.UserID})
	}
	assert.Equal(t, [][2]string{{"A", ""}, {"A", ""}, {"A", "9"}, {"", "9"}, {"B", ""}}, got)
	var links []linkRow
	require.NoError(t, db.Get().Find(&links).Error)
	require.Len(t, links, 1)
	assert.Equal(t, "9", links[0].UserID)
}

func TestForget_EmptyUserIDDeletesNothing(t *testing.T) {
	bg := context.Background()
	useDB(t)
	resetRegistry()
	Events("e")
	Track(bg, Event{Name: "e", AnonID: "A"})
	Track(bg, Event{Name: "e", AnonID: "B"})
	flush()
	_, err := Forget(bg, "")
	assert.ErrorIs(t, err, ErrNoUserID)
	assert.Len(t, storedEvents(t), 2)
}

func TestForget_FlushesQueueFirst(t *testing.T) {
	bg := context.Background()
	useDB(t)
	resetRegistry()
	Events("e")
	Track(bg, Event{Name: "e", UserID: "7"}) // still queued
	n, err := Forget(bg, "7")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Empty(t, storedEvents(t))
}

func TestForget_RelinkAfterForget(t *testing.T) {
	bg := context.Background()
	useDB(t)
	resetRegistry()
	Events("e")
	Track(bg, Event{Name: "e", AnonID: "A", UserID: "7"})
	flush()
	_, err := Forget(bg, "7")
	require.NoError(t, err)
	require.True(t, enqueue(rowAt(time.Now().Add(2*time.Second), Event{AnonID: "A", UserID: "7"})))
	flush()
	var links []linkRow
	require.NoError(t, db.Get().Find(&links).Error)
	assert.Len(t, links, 1)
}

// A batch that another replica received before Forget and writes after it.
func TestForget_OtherReplicaWritesLater(t *testing.T) {
	useWriter(t)
	trackE(t, Event{AnonID: "A", UserID: "7"})
	trackE(t, Event{AnonID: "A"})
	trackE(t, Event{AnonID: "B", UserID: "9"})
	received := time.Now()
	n, err := Forget(context.Background(), "7")
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)

	writeBatch([]eventRow{
		rowAt(received, Event{UserID: "7", Scope: "other"}),
		rowAt(received, Event{AnonID: "A", UserID: "7"}),
		rowAt(received, Event{AnonID: "A"}),
		rowAt(received, Event{AnonID: "B"}),
		rowAt(received, Event{AnonID: "C", UserID: "9"}),
		rowAt(received, Event{}),
	})
	assert.Equal(t, []string{"B/9", "B/", "C/9", "/"}, ids(t), "only what is not the user's")
	assert.Equal(t, []string{"B/9", "C/9"}, linkIDs(t))
}

// Another replica ran Forget; this process linked the user before and must do it again.
func TestForget_InAnotherReplicaRelinks(t *testing.T) {
	useWriter(t)
	trackE(t, Event{AnonID: "A", UserID: "7"})
	flush()
	require.NoError(t, db.Get().Where("user_id = ?", "7").Delete(&linkRow{}).Error)
	trackE(t, Event{AnonID: "A", UserID: "7"})
	flush()
	assert.Equal(t, []string{"A/7"}, linkIDs(t))
}

// An id longer than the column is nobody's: cut, it would erase someone else.
func TestForget_TooLongUserID(t *testing.T) {
	useWriter(t)
	trackE(t, Event{UserID: strings.Repeat("7", 64)})
	_, err := Forget(context.Background(), strings.Repeat("7", 65))
	assert.Error(t, err)
	assert.Len(t, ids(t), 1)
}

// MariaDB's collations ignore trailing spaces, so for them " " is the empty id of every
// event without one.
func TestForget_BlankIDsAreNobody(t *testing.T) {
	useWriter(t)
	trackE(t, Event{AnonID: " ", UserID: "7"})
	trackE(t, Event{Path: "/without-ids"})
	trackE(t, Event{AnonID: "A"})
	_, err := Forget(context.Background(), "7")
	require.NoError(t, err)
	assert.Equal(t, []string{"/", "A/"}, ids(t))
	_, err = Forget(context.Background(), " ")
	require.NoError(t, err)
	assert.Equal(t, []string{"/", "A/"}, ids(t))
}

// A batch of other people that is being written must not hold up Forget.
func TestForget_DoesNotWaitForOthers(t *testing.T) {
	useWriter(t)
	for i := range 50 {
		trackE(t, Event{AnonID: fmt.Sprint("a", i), UserID: fmt.Sprint("u", i)})
	}
	trackE(t, Event{AnonID: "A", UserID: "7"})
	flush()
	other := db.Get().Begin()
	defer other.Rollback()
	e := rowAt(time.Now(), Event{AnonID: "B", UserID: "9"})
	require.NoError(t, other.Create(&e).Error)
	require.NoError(t, other.Create(&linkRow{AnonID: "B", UserID: "9", CreatedAt: time.Now()}).Error)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := Forget(ctx, "7")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
}

// A replica has written rows of the user and not committed them when Forget runs. Forget
// waits for it, and the rows go too.
func TestForget_WaitsForAnOpenWrite(t *testing.T) {
	useWriter(t)
	trackE(t, Event{AnonID: "A", UserID: "7"})
	flush()
	open := db.Get().Begin(readCommitted)
	defer open.Rollback()
	received := time.Now()
	require.NoError(t, writeRows(open, []eventRow{
		rowAt(received, Event{UserID: "7"}),
		rowAt(received, Event{AnonID: "C", UserID: "7"}),
		rowAt(received, Event{AnonID: "A"}),
		rowAt(received, Event{AnonID: "B", UserID: "9"}),
	}))
	done := make(chan error, 1)
	go func() {
		_, err := Forget(context.Background(), "7")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Forget did not wait: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, open.Commit().Error)
	require.NoError(t, <-done)
	assert.Equal(t, []string{"B/9"}, ids(t))
	assert.Equal(t, []string{"B/9"}, linkIDs(t))
}

// The first call failed after its entries were committed, and a writer has removed the links
// since. The repeat still knows the browser, also for what it sent between the two calls.
func TestForget_RepeatAfterFailedDelete(t *testing.T) {
	useWriter(t)
	now := time.Now()
	writeBatch([]eventRow{
		rowAt(now.Add(-20*time.Second), Event{AnonID: "A", UserID: "7"}),
		rowAt(now.Add(-20*time.Second), Event{AnonID: "A"}),
		rowAt(now.Add(-20*time.Second), Event{AnonID: "B"}),
	})
	require.NoError(t, enterForgotten(context.Background(), "7"))
	require.NoError(t, db.Get().Exec("UPDATE growth_forgotten SET at = ?", now.Add(-10*time.Second)).Error)
	writeBatch([]eventRow{rowAt(now.Add(-20*time.Second), Event{UserID: "7"})})
	require.Empty(t, linkIDs(t), "the writer has removed the links")
	writeBatch([]eventRow{rowAt(now.Add(-5*time.Second), Event{AnonID: "A"})})
	require.Equal(t, []string{"B/", "A/"}, ids(t), "that writer deletes only what the entry covers")

	_, err := Forget(context.Background(), "7")
	require.NoError(t, err)
	assert.Equal(t, []string{"B/"}, ids(t))
	n, err := Forget(context.Background(), "7")
	require.NoError(t, err, "nothing is left")
	assert.Zero(t, n)
}

// Somebody else has signed in on the browser between the two calls: what it sent since is
// no longer the user's.
func TestForget_RepeatSparesABrowserSharedSince(t *testing.T) {
	useWriter(t)
	now := time.Now()
	writeBatch([]eventRow{rowAt(now.Add(-20*time.Second), Event{AnonID: "A", UserID: "7"})})
	require.NoError(t, enterForgotten(context.Background(), "7"))
	require.NoError(t, db.Get().Exec("UPDATE growth_forgotten SET at = ?", now.Add(-10*time.Second)).Error)
	writeBatch([]eventRow{
		rowAt(now.Add(-5*time.Second), Event{AnonID: "A", UserID: "9"}),
		rowAt(now.Add(-5*time.Second), Event{AnonID: "A"}),
	})
	_, err := Forget(context.Background(), "7")
	require.NoError(t, err)
	assert.Equal(t, []string{"A/9", "A/"}, ids(t))
}
