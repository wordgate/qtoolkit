package growth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wordgate/qtoolkit/db"
	"gorm.io/gorm"
)

var (
	ErrNotFound      = errors.New("growth: funnel not found")
	ErrBadRange      = errors.New("growth: invalid date range (YYYY-MM-DD, from <= to, at most 90 days)")
	ErrNoUsers       = errors.New("growth: no Users function set for a user.<key> dimension")
	ErrRangeTooLarge = errors.New("growth: too many events in range; narrow the range or scope")
)

const (
	maxRange         = 90 * 24 * time.Hour
	defaultRangeDays = 30
	linkChunk        = 1000
)

// usersChunk is the most user ids passed to one UsersFunc call (a variable so tests can lower it).
var usersChunk = 1000

// maxLoad caps the events one report may load (a variable so tests can lower it).
var maxLoad int64 = 500_000

// FactsFunc returns ServerOnly events projected from the app's own tables, so
// reports use the authoritative records (payments, signups) instead of Track.
type FactsFunc func(ctx context.Context, scopes []string, from, to time.Time, names []string) ([]Event, error)

var (
	factsMu sync.RWMutex
	factsFn FactsFunc
)

// Facts sets where ServerOnly events come from at query time. When set, stored
// ServerOnly events are not loaded: use Facts or Track for them, never both.
func Facts(fn FactsFunc) {
	factsMu.Lock()
	factsFn = fn
	factsMu.Unlock()
}

// UsersFunc returns the app's own attributes (key → value) for the given user ids.
type UsersFunc func(ctx context.Context, userIDs []string) (map[string]map[string]string, error)

var (
	usersMu sync.RWMutex
	usersFn UsersFunc
)

// Users sets where "user.<key>" attributes come from: the app's own tables, looked up
// at query time for the user.<key> group and filter, never copied into growth tables.
func Users(fn UsersFunc) {
	usersMu.Lock()
	usersFn = fn
	usersMu.Unlock()
}

// Report loads the events funnel key needs and computes it for q.
func Report(ctx context.Context, key string, q Query) (Result, error) {
	f, ok := funnelByKey(key)
	if !ok {
		return Result{}, ErrNotFound
	}
	if !q.From.Before(q.To) || q.To.Sub(q.From) > maxRange {
		return Result{}, ErrBadRange
	}
	factsMu.RLock()
	facts := factsFn
	factsMu.RUnlock()
	usersMu.RLock()
	users := usersFn
	usersMu.RUnlock()
	need := strings.HasPrefix(q.Group, "user.")
	for dim := range q.Filter {
		need = need || strings.HasPrefix(dim, "user.")
	}
	if need && users == nil {
		return Result{}, ErrNoUsers
	}

	var stored, projected []string
	for _, s := range f.Steps {
		for _, name := range s.Events {
			switch {
			case slices.Contains(stored, name) || slices.Contains(projected, name):
			case facts != nil && isServerOnly(name):
				projected = append(projected, name)
			default:
				stored = append(stored, name)
			}
		}
	}
	end := q.To.Add(f.Window)

	events, err := loadEvents(ctx, stored, q.Scopes, q.From, end)
	if err != nil {
		return Result{}, err
	}
	if len(projected) > 0 {
		more, err := facts(ctx, q.Scopes, q.From, end, projected)
		if err != nil {
			return Result{}, fmt.Errorf("growth: facts: %w", err)
		}
		if int64(len(events)+len(more)) > maxLoad {
			return Result{}, ErrRangeTooLarge
		}
		events = append(events, more...)
	}
	links, err := loadLinks(ctx, events)
	if err != nil {
		return Result{}, err
	}
	for anon, uid := range q.Links {
		if _, ok := links[anon]; !ok {
			links[anon] = uid
		}
	}
	if need {
		var ids []string
		for i := range events {
			ids = append(ids, events[i].UserID)
		}
		for _, uid := range links {
			ids = append(ids, uid)
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
		q.Users = map[string]map[string]string{}
		for chunk := range slices.Chunk(ids, usersChunk) {
			m, err := users(ctx, chunk)
			if err != nil {
				return Result{}, fmt.Errorf("growth: users: %w", err)
			}
			for uid, attrs := range m {
				q.Users[uid] = attrs
			}
		}
	}
	return Compute(f, events, links, q), nil
}

func loadEvents(ctx context.Context, names, scopes []string, from, to time.Time) ([]Event, error) {
	if len(names) == 0 {
		return nil, nil
	}
	g := db.Get()
	if g == nil {
		return nil, fmt.Errorf("growth: database unavailable: %w", db.GetError())
	}
	query := func() *gorm.DB {
		tx := g.WithContext(ctx).Model(&eventRow{}).Where("name IN ? AND at >= ? AND at < ?", names, from, to)
		if len(scopes) > 0 {
			tx = tx.Where("scope IN ?", scopes)
		}
		return tx
	}
	var n int64
	if err := query().Count(&n).Error; err != nil {
		return nil, fmt.Errorf("growth: count events: %w", err)
	}
	if n > maxLoad {
		return nil, ErrRangeTooLarge
	}
	var rows []eventRow
	if err := query().Order("at, id").Limit(int(maxLoad) + 1).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("growth: load events: %w", err)
	}
	if int64(len(rows)) > maxLoad {
		return nil, ErrRangeTooLarge
	}
	events := make([]Event, len(rows))
	for i := range rows {
		events[i] = rows[i].toEvent()
	}
	return events, nil
}

// loadLinks returns the stored user for each anon id in events; the earliest link wins.
func loadLinks(ctx context.Context, events []Event) (map[string]string, error) {
	links := map[string]string{}
	var anons []string
	seen := map[string]bool{}
	for i := range events {
		if a := events[i].AnonID; a != "" && events[i].UserID == "" && !seen[a] {
			seen[a] = true
			anons = append(anons, a)
		}
	}
	for chunk := range slices.Chunk(anons, linkChunk) {
		var rows []linkRow
		err := db.Get().WithContext(ctx).Where("anon_id IN ?", chunk).Order("created_at, id").Find(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("growth: load links: %w", err)
		}
		for _, r := range rows {
			if _, ok := links[r.AnonID]; !ok {
				links[r.AnonID] = r.UserID
			}
		}
	}
	return links, nil
}

// parseRange reads from/to as UTC days (to inclusive) into the entry range [from, to).
// Defaults: the 30 days up to today; with only from, 30 days from it (not past today);
// with only to, the 30 days up to it. At most 90 days.
func parseRange(rawFrom, rawTo string, now time.Time) (time.Time, time.Time, error) {
	parse := func(s string) (time.Time, error) { return time.ParseInLocation(dateForm, s, time.UTC) }
	lastDay := utcDay(now)
	if rawTo != "" {
		t, err := parse(rawTo)
		if err != nil {
			return time.Time{}, time.Time{}, ErrBadRange
		}
		lastDay = t
	}
	var from time.Time
	if rawFrom == "" {
		from = lastDay.AddDate(0, 0, -(defaultRangeDays - 1))
	} else {
		t, err := parse(rawFrom)
		if err != nil {
			return time.Time{}, time.Time{}, ErrBadRange
		}
		from = t
		if rawTo == "" {
			lastDay = minTime(lastDay, from.AddDate(0, 0, defaultRangeDays-1))
		}
	}
	to := lastDay.AddDate(0, 0, 1)
	if from.After(lastDay) || to.Sub(from) > maxRange {
		return time.Time{}, time.Time{}, ErrBadRange
	}
	return from, to, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
