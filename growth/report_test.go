package growth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useReport resets the registry and Facts, and points at a clean database.
func useReport(t *testing.T) {
	t.Helper()
	useDB(t)
	resetRegistry()
	Facts(nil)
	t.Cleanup(func() { Facts(nil) })
}

func track(t *testing.T, e Event) {
	t.Helper()
	require.True(t, Track(context.Background(), e), "track %s", e.Name)
}

func day(n int) Query { return Query{From: t0, To: t0.Add(time.Duration(n) * 24 * time.Hour)} }

func TestReport_EndToEnd(t *testing.T) {
	useReport(t)
	Funnel("t", "T", Step("A", "a"), Step("B", "b").Where("client", "web"))
	track(t, Event{Name: "a", AnonID: "x", At: t0.Add(time.Hour)})
	track(t, Event{Name: "b", AnonID: "x", Client: "web", At: t0.Add(2 * time.Hour), Props: Props{"plan": "p1"}})
	track(t, Event{Name: "a", AnonID: "y", At: t0.Add(time.Hour)})
	track(t, Event{Name: "a", AnonID: "z", At: t0.Add(-time.Hour)}) // before the range
	flush()
	q := day(1)
	q.Group = "props.plan"
	res, err := Report(context.Background(), "t", q)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1}, counts(res))
	assert.Equal(t, []Group{{Key: "p1", Steps: []int{1, 1}}, {Key: "unknown", Steps: []int{1, 0}}}, res.Groups)
}

func TestReport_StepAfterRangeEndStillCounts(t *testing.T) {
	useReport(t)
	Funnel("t", "T", Step("A", "a"), Step("B", "b")).Within(48 * time.Hour)
	track(t, Event{Name: "a", AnonID: "x", At: t0.Add(23 * time.Hour)})
	track(t, Event{Name: "b", AnonID: "x", At: t0.Add(40 * time.Hour)})
	flush()
	res, err := Report(context.Background(), "t", day(1))
	require.NoError(t, err)
	assert.Equal(t, []int{1, 1}, counts(res))
}

func TestReport_UnknownFunnel(t *testing.T) {
	useReport(t)
	_, err := Report(context.Background(), "nope", day(1))
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestReport_ScopeFilter(t *testing.T) {
	useReport(t)
	Funnel("t", "T", Step("A", "a"))
	track(t, Event{Name: "a", AnonID: "x", Scope: "s1", At: t0})
	track(t, Event{Name: "a", AnonID: "y", Scope: "s2", At: t0})
	track(t, Event{Name: "a", AnonID: "z", Scope: "s3", At: t0})
	flush()
	q := day(1)
	q.Scopes = []string{"s1", "s3"}
	res, err := Report(context.Background(), "t", q)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Steps[0].Count)
	res, err = Report(context.Background(), "t", day(1))
	require.NoError(t, err)
	assert.Equal(t, 3, res.Steps[0].Count)
}

func TestReport_FactsFuncSuppliesServerEvents(t *testing.T) {
	useReport(t)
	ServerOnly("paid")
	Funnel("t", "T", Step("A", "a"), Step("Paid", "paid"))
	track(t, Event{Name: "a", UserID: "1", At: t0})
	track(t, Event{Name: "a", UserID: "2", At: t0})
	track(t, Event{Name: "paid", UserID: "2", At: t0.Add(time.Hour), Value: 500}) // ignored: Facts replaces Track
	flush()
	var gotNames, gotScopes []string
	var gotFrom, gotTo time.Time
	Facts(func(ctx context.Context, scopes []string, from, to time.Time, names []string) ([]Event, error) {
		gotNames, gotScopes, gotFrom, gotTo = names, scopes, from, to
		return []Event{{Name: "paid", UserID: "1", At: t0.Add(time.Hour), Value: 990}}, nil
	})
	q := day(1)
	q.Scopes = []string{"s"}
	track(t, Event{Name: "a", UserID: "1", Scope: "s", At: t0})
	flush()
	res, err := Report(context.Background(), "t", q)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 1}, counts(res))
	assert.Equal(t, int64(990), res.Value)
	assert.Equal(t, []string{"paid"}, gotNames)
	assert.Equal(t, []string{"s"}, gotScopes)
	assert.True(t, gotFrom.Equal(t0))
	assert.True(t, gotTo.Equal(t0.Add(24*time.Hour+defaultWindow)))

	res, err = Report(context.Background(), "t", day(1))
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1}, counts(res), "user 2's tracked paid event is not used")
}

func TestReport_QueryLinksDoNotOverrideStored(t *testing.T) {
	useReport(t)
	Events("login")
	Funnel("t", "T", Step("A", "a"), Step("B", "b"))
	track(t, Event{Name: "login", AnonID: "A", UserID: "7", At: t0})
	track(t, Event{Name: "a", AnonID: "A", At: t0.Add(time.Minute)})
	track(t, Event{Name: "a", AnonID: "B", At: t0.Add(time.Minute)})
	track(t, Event{Name: "b", UserID: "7", At: t0.Add(2 * time.Minute)})
	track(t, Event{Name: "b", UserID: "9", At: t0.Add(2 * time.Minute)})
	flush()
	q := day(1)
	q.Links = map[string]string{"A": "9", "B": "9"}
	res, err := Report(context.Background(), "t", q)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 2}, counts(res))

	res, err = Report(context.Background(), "t", day(1))
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1}, counts(res))
}

func TestReport_TooManyEvents(t *testing.T) {
	useReport(t)
	old := maxLoad
	maxLoad = 3
	t.Cleanup(func() { maxLoad = old })
	Funnel("t", "T", Step("A", "a"))
	for _, a := range []string{"w", "x", "y", "z"} {
		track(t, Event{Name: "a", AnonID: a, At: t0})
	}
	flush()
	_, err := Report(context.Background(), "t", day(1))
	assert.ErrorIs(t, err, ErrRangeTooLarge)
}

func TestReport_BadRange(t *testing.T) {
	useReport(t)
	Funnel("t", "T", Step("A", "a"))
	for _, q := range []Query{{From: t0, To: t0}, {From: t0, To: t0.Add(-time.Hour)}, {From: t0, To: t0.Add(91 * 24 * time.Hour)}} {
		_, err := Report(context.Background(), "t", q)
		assert.ErrorIs(t, err, ErrBadRange)
	}
}

func TestParseRange(t *testing.T) {
	now := time.Date(2026, 9, 30, 15, 0, 0, 0, time.UTC)
	d := func(s string) time.Time { v, _ := time.Parse(dateForm, s); return v }
	for _, c := range []struct {
		from, to         string
		wantFrom, wantTo string
	}{
		{"", "", "2026-09-01", "2026-10-01"},
		{"2026-09-10", "", "2026-09-10", "2026-10-01"},
		{"2026-08-01", "", "2026-08-01", "2026-08-31"},
		{"", "2026-09-05", "2026-08-07", "2026-09-06"},
		{"2026-09-05", "2026-09-05", "2026-09-05", "2026-09-06"},
		{"2026-07-03", "2026-09-30", "2026-07-03", "2026-10-01"},
	} {
		from, to, err := parseRange(c.from, c.to, now)
		require.NoError(t, err, "%q..%q", c.from, c.to)
		assert.Equal(t, d(c.wantFrom), from, "%q..%q", c.from, c.to)
		assert.Equal(t, d(c.wantTo), to, "%q..%q", c.from, c.to)
	}
	for _, c := range [][2]string{{"2026-07-02", "2026-09-30"}, {"2026-09-06", "2026-09-05"}, {"x", ""}, {"", "2026-9-5"}} {
		_, _, err := parseRange(c[0], c[1], now)
		assert.ErrorIs(t, err, ErrBadRange, "%q..%q", c[0], c[1])
	}
}

// usersFixture: user 7 does a; anon p does a and is linked to user 8 by a stored link; anon q does a (query link q to 9).
func usersFixture(t *testing.T) {
	t.Helper()
	useReport(t)
	t.Cleanup(func() { Users(nil) })
	Funnel("t", "T", Step("A", "a"), Step("B", "b"))
	track(t, Event{Name: "a", UserID: "7", At: t0.Add(time.Hour)})
	track(t, Event{Name: "a", AnonID: "p", At: t0.Add(time.Hour)})
	track(t, Event{Name: "a", AnonID: "p", UserID: "8", At: t0.Add(time.Hour)})
	track(t, Event{Name: "a", AnonID: "q", At: t0.Add(time.Hour)})
	flush()
}

func TestReport_UsersFunc(t *testing.T) {
	usersFixture(t)
	old := usersChunk
	usersChunk = 2
	t.Cleanup(func() { usersChunk = old })
	var calls [][]string
	Users(func(_ context.Context, ids []string) (map[string]map[string]string, error) {
		calls = append(calls, slices.Clone(ids))
		return map[string]map[string]string{"7": {"tier": "t1"}, "8": {"tier": "t2"}}, nil
	})
	q := day(1)
	q.Group = "user.tier"
	q.Links = map[string]string{"q": "9"}
	q.Users = map[string]map[string]string{"7": {"tier": "ignored"}}
	res, err := Report(context.Background(), "t", q)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"7", "8"}, {"9"}}, calls)
	got := map[string]int{}
	for _, g := range res.Groups {
		got[g.Key] = g.Steps[0]
	}
	assert.Equal(t, map[string]int{"t1": 1, "t2": 1, "unknown": 1}, got)

	q.Group = "source"
	_, err = Report(context.Background(), "t", q)
	require.NoError(t, err)
	assert.Len(t, calls, 2, "no user dimension, no call")
}

func TestReport_NoUsersFunc(t *testing.T) {
	usersFixture(t)
	q := day(1)
	q.Group = "user.tier"
	_, err := Report(context.Background(), "t", q)
	assert.ErrorIs(t, err, ErrNoUsers)
	q = day(1)
	q.Filter = map[string]string{"user.tier": "t1"}
	_, err = Report(context.Background(), "t", q)
	assert.ErrorIs(t, err, ErrNoUsers)
}

func TestReport_UsersFuncError(t *testing.T) {
	usersFixture(t)
	Users(func(context.Context, []string) (map[string]map[string]string, error) {
		return nil, errors.New("boom")
	})
	q := day(1)
	q.Group = "user.tier"
	_, err := Report(context.Background(), "t", q)
	assert.ErrorContains(t, err, "boom")
	assert.NotErrorIs(t, err, ErrNoUsers)
}
