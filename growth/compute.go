package growth

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Event is one recorded event. Every stored field is exported so adapters can
// keep client ids (EID) and timestamps when they forward events to Track.
type Event struct {
	ID          uint64    `json:"-"`
	At          time.Time `json:"at"`
	EID         string    `json:"eid,omitempty"` // client-generated id; duplicates are stored once
	Scope       string    `json:"scope,omitempty"`
	Name        string    `json:"name"`
	Client      string    `json:"client,omitempty"` // web | app | "" for server events
	AnonID      string    `json:"anon,omitempty"`
	UserID      string    `json:"user,omitempty"`
	Value       int64     `json:"value,omitempty"` // app-defined unit, e.g. cents
	Path        string    `json:"path,omitempty"`
	RefHost     string    `json:"ref_host,omitempty"`
	UtmSource   string    `json:"utm_source,omitempty"`
	UtmMedium   string    `json:"utm_medium,omitempty"`
	UtmCampaign string    `json:"utm_campaign,omitempty"`
	Country     string    `json:"country,omitempty"`
	Device      string    `json:"device,omitempty"`
	OS          string    `json:"os,omitempty"`
	AppVersion  string    `json:"app_version,omitempty"`
	Props       Props     `json:"props,omitempty"`
}

// Props are custom dimensions, usable as "props.<key>" in Where, group and filter.
type Props map[string]any

// Query selects who a report covers: people whose entry step happened in [From, To).
type Query struct {
	From, To time.Time
	Scopes   []string                     // empty = every scope
	Filter   map[string]string            // dimension → value; keeps people whose value matches
	Group    string                       // dimension to break results down by; "" = none
	Links    map[string]string            // extra anon id → user id links (stored links win)
	Users    map[string]map[string]string // user id → attribute → value, for "user.<key>" dimensions; Report fills it from Users(fn)
}

// Result is a funnel report.
type Result struct {
	Steps  []StepResult `json:"steps"`
	Daily  []Day        `json:"daily"`  // every UTC day the range touches, by entry day
	Value  int64        `json:"value"`  // completers' last-step values within the window
	Groups []Group      `json:"groups"` // top 50 by entries, then "(other)"
}

type StepResult struct {
	Label             string  `json:"label"`
	Count             int     `json:"count"`
	RateFromPrev      float64 `json:"rateFromPrev"`      // 1 for the first step; 0 when the previous step is 0
	RateFromFirst     float64 `json:"rateFromFirst"`     // all 0 when nobody entered
	MedianSecFromPrev *int64  `json:"medianSecFromPrev"` // nil for the first step and for empty steps
}

type Day struct {
	Date      string `json:"date"` // YYYY-MM-DD (UTC)
	Entered   int    `json:"entered"`
	Completed int    `json:"completed"`
}

type Group struct {
	Key   string `json:"key"`
	Steps []int  `json:"steps"`
	Value int64  `json:"value"`
}

const (
	maxGroups    = 50
	groupOther   = "(other)"
	groupUnknown = "unknown"
	groupDirect  = "direct"
	dateForm     = "2006-01-02"
)

// dims are the built-in dimensions; "source" and "props.<key>" are accepted too.
var dims = []string{"client", "path", "ref_host", "utm_source", "utm_medium", "utm_campaign", "country", "device", "os", "app_version"}

func validDim(dim string) bool {
	if k, ok := strings.CutPrefix(dim, "props."); ok {
		return k != ""
	}
	if k, ok := strings.CutPrefix(dim, "user."); ok {
		return k != ""
	}
	return dim == "source" || slices.Contains(dims, dim)
}

// dimValue is one event's value for a dimension ("" when absent).
func dimValue(e *Event, dim string) string {
	switch dim {
	case "client":
		return e.Client
	case "path":
		return e.Path
	case "ref_host":
		return e.RefHost
	case "utm_source":
		return e.UtmSource
	case "utm_medium":
		return e.UtmMedium
	case "utm_campaign":
		return e.UtmCampaign
	case "country":
		return e.Country
	case "device":
		return e.Device
	case "os":
		return e.OS
	case "app_version":
		return e.AppVersion
	case "source":
		if e.UtmSource != "" {
			return e.UtmSource
		}
		return e.RefHost
	}
	if k, ok := strings.CutPrefix(dim, "props."); ok {
		if v, ok := e.Props[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
	}
	return ""
}

func (s *StepDef) matches(e *Event) bool {
	if !slices.Contains(s.Events, e.Name) {
		return false
	}
	for _, f := range s.Filters {
		v := dimValue(e, f.Dim)
		if p, ok := strings.CutSuffix(f.Value, "*"); ok {
			if !strings.HasPrefix(v, p) {
				return false
			}
		} else if v != f.Value {
			return false
		}
	}
	return true
}

// personKey: the user id, else the anon id's linked user, else the anon id.
func personKey(e *Event, links map[string]string) (string, bool) {
	if e.UserID != "" {
		return "u:" + e.UserID, true
	}
	if e.AnonID == "" {
		return "", false
	}
	if uid := links[e.AnonID]; uid != "" {
		return "u:" + uid, true
	}
	return "a:" + e.AnonID, true
}

// personDim is the first non-empty value along the reached steps, from the entry on.
// "user.<k>" is the attribute k of the person's user id (key "u:<id>"), else unknown.
func personDim(dim, key string, mine []*Event, reached []int, users map[string]map[string]string) string {
	if k, ok := strings.CutPrefix(dim, "user."); ok {
		if uid, isUser := strings.CutPrefix(key, "u:"); isUser && users[uid][k] != "" {
			return users[uid][k]
		}
		return groupUnknown
	}
	for _, i := range reached {
		if v := dimValue(mine[i], dim); v != "" {
			return v
		}
	}
	if dim == "source" {
		return groupDirect
	}
	return groupUnknown
}

// walk returns the indexes of the events used for each reached step (empty = never entered).
// mine is sorted by time (stable). Every step-1 event in [from, to) is a candidate entry;
// each later step takes the earliest match at or after the previous step and no later than
// entry + window. The deepest walk wins; ties go to the earliest candidate.
func walk(f *FunnelDef, mine []*Event, from, to time.Time) []int {
	n := len(f.Steps)
	hits := make([][]int, n)
	for i, e := range mine {
		for s := range f.Steps {
			if f.Steps[s].matches(e) {
				hits[s] = append(hits[s], i)
			}
		}
	}
	var best []int
	cur := make([]int, 0, n)
	for _, c := range hits[0] {
		at := mine[c].At
		if at.Before(from) {
			continue
		}
		if !at.Before(to) {
			break
		}
		cur = append(cur[:0], c)
		deadline, prevAt := at.Add(f.Window), at
		for s := 1; s < n; s++ {
			h := hits[s]
			// By time, not index: an equal-time event listed before the previous step's also qualifies.
			k := sort.Search(len(h), func(j int) bool { return !mine[h[j]].At.Before(prevAt) })
			if k == len(h) || mine[h[k]].At.After(deadline) {
				break
			}
			cur = append(cur, h[k])
			prevAt = mine[h[k]].At
		}
		if len(cur) > len(best) {
			best = slices.Clone(cur)
			if len(best) == n {
				break
			}
		}
	}
	return best
}

// Compute reports who entered funnel f in [q.From, q.To) and how far they got.
// links maps anon ids to user ids. Pure: no database, no clock, input untouched,
// and the result does not depend on input order beyond ties at equal timestamps.
func Compute(f *FunnelDef, events []Event, links map[string]string, q Query) Result {
	n := len(f.Steps)
	group := q.Group
	if !validDim(group) {
		group = ""
	}

	byPerson := map[string][]*Event{}
	var order []string
	for i := range events {
		key, ok := personKey(&events[i], links)
		if !ok {
			continue
		}
		if _, seen := byPerson[key]; !seen {
			order = append(order, key)
		}
		byPerson[key] = append(byPerson[key], &events[i])
	}

	counts := make([]int, n)
	gaps := make([][]int64, n)
	entered, completed := map[string]int{}, map[string]int{}
	groups := map[string]*Group{}
	var total int64
	last := f.Steps[n-1].Events

people:
	for _, key := range order {
		mine := byPerson[key]
		sort.SliceStable(mine, func(i, j int) bool { return mine[i].At.Before(mine[j].At) })
		reached := walk(f, mine, q.From, q.To)
		if len(reached) == 0 {
			continue
		}
		for dim, want := range q.Filter {
			if personDim(dim, key, mine, reached, q.Users) != want {
				continue people
			}
		}
		for i, idx := range reached {
			counts[i]++
			if i > 0 {
				gaps[i] = append(gaps[i], int64(mine[idx].At.Sub(mine[reached[i-1]].At)/time.Second))
			}
		}
		entry := mine[reached[0]]
		day := entry.At.UTC().Format(dateForm)
		entered[day]++
		var value int64
		if len(reached) == n {
			completed[day]++
			end := entry.At.Add(f.Window)
			for _, e := range mine {
				if slices.Contains(last, e.Name) && !e.At.Before(entry.At) && !e.At.After(end) {
					value += e.Value
				}
			}
			total += value
		}
		if group != "" {
			gk := personDim(group, key, mine, reached, q.Users)
			g := groups[gk]
			if g == nil {
				g = &Group{Key: gk, Steps: make([]int, n)}
				groups[gk] = g
			}
			for i := range reached {
				g.Steps[i]++
			}
			g.Value += value
		}
	}

	res := Result{Steps: make([]StepResult, n), Daily: []Day{}, Groups: []Group{}, Value: total}
	for i, s := range f.Steps {
		sr := StepResult{Label: s.Label, Count: counts[i], RateFromFirst: rate(counts[i], counts[0])}
		if i == 0 {
			sr.RateFromPrev = 1
		} else {
			sr.RateFromPrev = rate(counts[i], counts[i-1])
			sr.MedianSecFromPrev = lowerMedian(gaps[i])
		}
		res.Steps[i] = sr
	}
	if q.From.Before(q.To) {
		lastDay := utcDay(q.To.Add(-time.Nanosecond))
		for d := utcDay(q.From); !d.After(lastDay); d = d.AddDate(0, 0, 1) {
			date := d.Format(dateForm)
			res.Daily = append(res.Daily, Day{Date: date, Entered: entered[date], Completed: completed[date]})
		}
	}
	res.Groups = foldGroups(groups, n)
	return res
}

// foldGroups sorts groups by entries (desc) then key, keeps the top 50 and folds the
// rest, including a real "(other)" value, into a final "(other)" group.
func foldGroups(groups map[string]*Group, n int) []Group {
	out := make([]Group, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Steps[0] != out[j].Steps[0] {
			return out[i].Steps[0] > out[j].Steps[0]
		}
		return out[i].Key < out[j].Key
	})
	if len(out) <= maxGroups {
		return out
	}
	other := Group{Key: groupOther, Steps: make([]int, n)}
	kept := make([]Group, 0, maxGroups+1)
	for _, g := range out {
		if g.Key == groupOther || len(kept) == maxGroups {
			for i, c := range g.Steps {
				other.Steps[i] += c
			}
			other.Value += g.Value
			continue
		}
		kept = append(kept, g)
	}
	return append(kept, other)
}

func rate(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}

func lowerMedian(xs []int64) *int64 {
	if len(xs) == 0 {
		return nil
	}
	slices.Sort(xs)
	m := xs[(len(xs)-1)/2]
	return &m
}

func utcDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
