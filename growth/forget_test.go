package growth

import (
	"context"
	"testing"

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
	Track(bg, Event{Name: "e", AnonID: "A", UserID: "7"})
	flush()
	var links []linkRow
	require.NoError(t, db.Get().Find(&links).Error)
	assert.Len(t, links, 1)
}
