package growth

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Cases ported from k2app's logic_funnel_compute_test.go, in this module's vocabulary.

var t0 = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

const minPerDay = 24 * 60

var (
	fPurchase = &FunnelDef{Key: "purchase", Window: 14 * 24 * time.Hour, Steps: []StepDef{
		Step("Visit", "page_view", "pricing_view", "checkout_view").Where("client", "web"),
		Step("Pricing", "pricing_view"),
		Step("Checkout", "checkout_start"),
		Step("Paid", "purchase", "renewal"),
	}}
	fWebAuth = &FunnelDef{Key: "web_auth", Window: 24 * time.Hour, Steps: []StepDef{
		Step("Code sent", "auth_code_sent").Where("client", "web"),
		Step("Logged in", "auth_done").Where("client", "web"),
		Step("Checkout", "checkout_start").Where("client", "web"),
	}}
	fGuide = &FunnelDef{Key: "guide", Window: 14 * 24 * time.Hour, Steps: []StepDef{
		Step("Read guide", "page_view").Where("client", "web").Where("path", "/guides/*"),
		Step("Signed up", "signup", "auth_done"),
		Step("Paid", "purchase", "renewal"),
	}}
	fAppToWeb = &FunnelDef{Key: "app_to_web", Window: 14 * 24 * time.Hour, Steps: []StepDef{
		Step("Opened site from app", "page_view", "pricing_view").Where("client", "web").Where("utm_source", "app"),
		Step("Pricing", "pricing_view"),
	}}
	fInstall = &FunnelDef{Key: "install", Window: 7 * 24 * time.Hour, Steps: []StepDef{
		Step("Visit", "page_view").Where("client", "web"),
		Step("Install page", "install_view"),
		Step("Clicked download", "install_click"),
	}}
	sampleFunnels = []*FunnelDef{fPurchase, fWebAuth, fGuide, fAppToWeb, fInstall}
)

// serverEvents never carry a client.
var serverEvents = []string{"purchase", "renewal", "signup"}

type evOpt func(*Event)

func withClient(s string) evOpt   { return func(e *Event) { e.Client = s } }
func withPath(s string) evOpt     { return func(e *Event) { e.Path = s } }
func withUtm(s string) evOpt      { return func(e *Event) { e.UtmSource = s } }
func withRef(s string) evOpt      { return func(e *Event) { e.RefHost = s } }
func withCountry(s string) evOpt  { return func(e *Event) { e.Country = s } }
func withValue(v int64) evOpt     { return func(e *Event) { e.Value = v } }
func withProp(k, v string) evOpt  { return func(e *Event) { e.Props = Props{k: v} } }
func withAt(at time.Time) evOpt   { return func(e *Event) { e.At = at } }
func withCampaign(s string) evOpt { return func(e *Event) { e.UtmCampaign = s } }

// ev builds an event. person: "a:X" (anonymous), "u:7" (logged in), "" (no identity).
// Client defaults to "web", or "" for server events.
func ev(person, name string, offsetMin int, opts ...evOpt) Event {
	e := Event{At: t0.Add(time.Duration(offsetMin) * time.Minute), Name: name, Client: "web"}
	if slices.Contains(serverEvents, name) {
		e.Client = ""
	}
	kind, id, _ := strings.Cut(person, ":")
	switch kind {
	case "u":
		e.UserID = id
	case "a":
		e.AnonID = id
	case "":
	default:
		panic("bad person " + person)
	}
	for _, o := range opts {
		o(&e)
	}
	return e
}

func counts(r Result) []int {
	out := make([]int, len(r.Steps))
	for i, s := range r.Steps {
		out[i] = s.Count
	}
	return out
}

func compute30d(f *FunnelDef, events []Event, links map[string]string, group string) Result {
	return Compute(f, events, links, Query{From: t0, To: t0.Add(30 * 24 * time.Hour), Group: group})
}

func stepSums(r Result) []int {
	sum := make([]int, len(r.Steps))
	for _, g := range r.Groups {
		for i, c := range g.Steps {
			sum[i] += c
		}
	}
	return sum
}

func TestCompute_AnonThenLoggedInIsOnePerson(t *testing.T) {
	events := []Event{ev("a:A", "pricing_view", 0), ev("a:A", "checkout_start", 1), ev("u:7", "purchase", 3)}
	assert.Equal(t, []int{1, 1, 1, 1}, counts(compute30d(fPurchase, events, map[string]string{"A": "7"}, "")))
	// Without the link they are two people: the anon stops at checkout, the user never entered.
	assert.Equal(t, []int{1, 1, 1, 0}, counts(compute30d(fPurchase, events, nil, "")))
}

func TestCompute_UserIDWinsOverLink(t *testing.T) {
	e := ev("a:A", "pricing_view", 0)
	e.UserID = "9"
	events := []Event{e, ev("u:9", "checkout_start", 1), ev("u:7", "checkout_start", 1)}
	assert.Equal(t, []int{1, 1, 1, 0}, counts(compute30d(fPurchase, events, map[string]string{"A": "7"}, "")))
}

func TestCompute_AnonAndUserWithSameIDAreDifferentPeople(t *testing.T) {
	events := []Event{ev("a:7", "auth_code_sent", 0), ev("u:7", "auth_done", 1)}
	assert.Equal(t, []int{1, 0, 0}, counts(compute30d(fWebAuth, events, nil, "")))
}

func TestCompute_LandingOnPricingCountsBothSteps(t *testing.T) {
	res := compute30d(fPurchase, []Event{ev("a:A", "pricing_view", 0)}, nil, "")
	assert.Equal(t, []int{1, 1, 0, 0}, counts(res))
	require.NotNil(t, res.Steps[1].MedianSecFromPrev)
	assert.Equal(t, int64(0), *res.Steps[1].MedianSecFromPrev)
}

func TestCompute_OutOfOrderNotCounted(t *testing.T) {
	events := []Event{ev("a:A", "page_view", 0), ev("a:A", "checkout_start", 1), ev("a:A", "pricing_view", 2)}
	assert.Equal(t, []int{1, 1, 0, 0}, counts(compute30d(fPurchase, events, nil, "")))
}

func TestCompute_OutsideWindowNotCounted(t *testing.T) {
	window := 14 * 24 * time.Hour
	for _, c := range []struct {
		name string
		at   time.Time
		want int
	}{
		{"15 days after entry", t0.Add(15 * 24 * time.Hour), 0},
		{"13 days after entry", t0.Add(13 * 24 * time.Hour), 1},
		{"exactly at entry+window (inclusive)", t0.Add(window), 1},
		{"one second past the window", t0.Add(window + time.Second), 0},
	} {
		events := []Event{ev("u:7", "pricing_view", 0), ev("u:7", "checkout_start", 2), ev("u:7", "purchase", 0, withAt(c.at))}
		assert.Equal(t, []int{1, 1, 1, c.want}, counts(compute30d(fPurchase, events, nil, "")), c.name)
	}
}

func TestCompute_WindowAnchoredAtEntry(t *testing.T) {
	events := []Event{ev("a:A", "auth_code_sent", 0), ev("a:A", "auth_done", 23*60), ev("a:A", "checkout_start", 25*60)}
	assert.Equal(t, []int{1, 1, 0}, counts(compute30d(fWebAuth, events, nil, "")))
}

func TestCompute_EntryMustBeInRange(t *testing.T) {
	events := []Event{ev("a:A", "page_view", -10), ev("a:A", "pricing_view", 5, withClient("app"))}
	assert.Equal(t, []int{0, 0, 0, 0}, counts(compute30d(fPurchase, events, nil, "")))

	to := t0.Add(30 * 24 * time.Hour)
	assert.Equal(t, 0, compute30d(fPurchase, []Event{ev("a:A", "page_view", 0, withAt(to))}, nil, "").Steps[0].Count)
	assert.Equal(t, 1, compute30d(fPurchase, []Event{ev("a:A", "page_view", 0)}, nil, "").Steps[0].Count)

	events = []Event{ev("a:A", "page_view", -10), ev("a:A", "page_view", 10), ev("a:A", "pricing_view", 20)}
	res := compute30d(fPurchase, events, nil, "")
	assert.Equal(t, []int{1, 1, 0, 0}, counts(res))
	assert.Equal(t, int64(600), *res.Steps[1].MedianSecFromPrev)
}

func TestCompute_ReturningVisitorConvertsFromLaterEntry(t *testing.T) {
	d20 := 20 * minPerDay
	events := []Event{
		ev("u:7", "page_view", 0, withUtm("early")),
		ev("u:7", "page_view", d20, withUtm("late")),
		ev("u:7", "pricing_view", d20+1),
		ev("u:7", "checkout_start", d20+6),
		ev("u:7", "purchase", d20+10),
	}
	res := compute30d(fPurchase, events, nil, "source")
	require.Equal(t, []int{1, 1, 1, 1}, counts(res))
	for _, d := range res.Daily {
		if d.Date == "2026-09-21" {
			assert.Equal(t, Day{Date: "2026-09-21", Entered: 1, Completed: 1}, d)
		} else {
			assert.Equal(t, Day{Date: d.Date}, d)
		}
	}
	for i, want := range []int64{60, 300, 240} {
		assert.Equal(t, want, *res.Steps[i+1].MedianSecFromPrev, "step %d", i+1)
	}
	assert.Equal(t, []Group{{Key: "late", Steps: []int{1, 1, 1, 1}}}, res.Groups)
}

func TestCompute_DeepestEntryWinsTiesGoToEarliest(t *testing.T) {
	d20 := 20 * minPerDay
	entryDays := func(r Result) (out []string) {
		for _, d := range r.Daily {
			if d.Entered > 0 {
				out = append(out, d.Date)
			}
		}
		return out
	}
	res := compute30d(fPurchase, []Event{
		ev("a:A", "page_view", 0, withUtm("early")), ev("a:A", "pricing_view", 1), ev("a:A", "checkout_start", 2),
		ev("a:A", "page_view", d20, withUtm("late")), ev("a:A", "pricing_view", d20+5),
	}, nil, "source")
	assert.Equal(t, []Group{{Key: "early", Steps: []int{1, 1, 1, 0}}}, res.Groups)
	assert.Equal(t, []string{"2026-09-01"}, entryDays(res))

	res = compute30d(fPurchase, []Event{
		ev("a:A", "page_view", 0, withUtm("early")), ev("a:A", "pricing_view", 1),
		ev("a:A", "page_view", d20, withUtm("late")), ev("a:A", "pricing_view", d20+5),
	}, nil, "source")
	assert.Equal(t, []Group{{Key: "early", Steps: []int{1, 1, 0, 0}}}, res.Groups)
	assert.Equal(t, int64(60), *res.Steps[1].MedianSecFromPrev)

	res = compute30d(fPurchase, []Event{
		ev("a:A", "page_view", 0, withUtm("early")), ev("a:A", "pricing_view", 1),
		ev("a:A", "page_view", d20, withUtm("late")), ev("a:A", "pricing_view", d20+5), ev("a:A", "checkout_start", d20+6),
	}, nil, "source")
	assert.Equal(t, []Group{{Key: "late", Steps: []int{1, 1, 1, 0}}}, res.Groups)
	assert.Equal(t, []string{"2026-09-21"}, entryDays(res))
	assert.Equal(t, int64(300), *res.Steps[1].MedianSecFromPrev)

	res = compute30d(fPurchase, []Event{
		ev("a:A", "page_view", -5), ev("a:A", "pricing_view", -4), ev("a:A", "checkout_start", -3), ev("a:A", "page_view", 10),
	}, nil, "")
	assert.Equal(t, []int{1, 0, 0, 0}, counts(res))
}

func TestCompute_EventsBeforeEntryNotCounted(t *testing.T) {
	events := []Event{ev("a:A", "auth_done", -5), ev("a:A", "auth_code_sent", 0)}
	assert.Equal(t, []int{1, 0, 0}, counts(compute30d(fWebAuth, events, nil, "")))
}

func TestCompute_RepeatEventsCountOnce(t *testing.T) {
	var events []Event
	for i := 0; i < 5; i++ {
		events = append(events, ev("a:A", "page_view", i))
	}
	res := compute30d(fPurchase, events, nil, "")
	assert.Equal(t, []int{1, 0, 0, 0}, counts(res))
	entered := 0
	for _, d := range res.Daily {
		entered += d.Entered
	}
	assert.Equal(t, 1, entered)
}

func TestCompute_ClientFilter(t *testing.T) {
	app := withClient("app")
	res := compute30d(fWebAuth, []Event{ev("a:D", "auth_code_sent", 0, app), ev("a:D", "auth_done", 1, app), ev("a:D", "checkout_start", 2, app)}, nil, "")
	assert.Equal(t, []int{0, 0, 0}, counts(res))

	res = compute30d(fWebAuth, []Event{
		ev("u:7", "auth_code_sent", 0), ev("u:7", "auth_done", 1, app), ev("u:7", "auth_done", 2), ev("u:7", "checkout_start", 3),
	}, nil, "")
	assert.Equal(t, []int{1, 1, 1}, counts(res))
	assert.Equal(t, int64(120), *res.Steps[1].MedianSecFromPrev)

	// An unfiltered step accepts any client: seen on the web, paid in the app.
	res = compute30d(fPurchase, []Event{ev("u:7", "pricing_view", 0), ev("u:7", "checkout_start", 2, app)}, nil, "")
	assert.Equal(t, []int{1, 1, 1, 0}, counts(res))
}

func TestCompute_ClientFilterNeverMatchesServerEvents(t *testing.T) {
	f := &FunnelDef{Key: "t", Window: time.Hour, Steps: []StepDef{Step("a", "purchase").Where("client", "web"), Step("b", "connect_ok")}}
	events := []Event{ev("u:7", "purchase", 0), ev("u:7", "connect_ok", 1, withClient("app"))}
	assert.Equal(t, []int{0, 0}, counts(Compute(f, events, nil, Query{From: t0, To: t0.Add(time.Hour)})))
	f = &FunnelDef{Key: "t", Window: time.Hour, Steps: []StepDef{Step("a", "purchase"), Step("b", "connect_ok")}}
	assert.Equal(t, []int{1, 1}, counts(Compute(f, events, nil, Query{From: t0, To: t0.Add(time.Hour)})))
}

func TestCompute_EqualityAndPrefixFilters(t *testing.T) {
	events := []Event{
		ev("a:A", "page_view", 0, withUtm("app")), ev("a:A", "pricing_view", 1),
		ev("a:B", "page_view", 0, withUtm("fb")), ev("a:B", "pricing_view", 1),
		ev("a:C", "page_view", 0),
	}
	assert.Equal(t, []int{1, 1}, counts(compute30d(fAppToWeb, events, nil, "")))

	events = []Event{
		ev("a:A", "page_view", 0, withPath("/guides/vpn")),
		ev("a:B", "page_view", 0, withPath("/guides")),
		ev("a:C", "page_view", 0, withPath("/pricing")),
	}
	assert.Equal(t, 1, compute30d(fGuide, events, nil, "").Steps[0].Count)
}

func TestCompute_NoIdentitySkipped(t *testing.T) {
	events := []Event{ev("", "page_view", 0), ev("", "pricing_view", 1)}
	res := compute30d(fPurchase, events, map[string]string{"": "7"}, "source")
	assert.Equal(t, []int{0, 0, 0, 0}, counts(res))
	assert.Empty(t, res.Groups)
}

func TestCompute_RatesAndMedian(t *testing.T) {
	events := []Event{
		ev("a:A", "page_view", 0), ev("a:A", "pricing_view", 1),
		ev("a:B", "page_view", 0), ev("a:B", "pricing_view", 3),
		ev("a:C", "page_view", 0),
		ev("a:A", "checkout_start", 5),
	}
	res := compute30d(fPurchase, events, nil, "")
	require.Equal(t, []int{3, 2, 1, 0}, counts(res))
	assert.Equal(t, 1.0, res.Steps[0].RateFromPrev)
	assert.Equal(t, 1.0, res.Steps[0].RateFromFirst)
	assert.Nil(t, res.Steps[0].MedianSecFromPrev)
	assert.InDelta(t, 0.6667, res.Steps[1].RateFromPrev, 1e-4)
	assert.Equal(t, int64(60), *res.Steps[1].MedianSecFromPrev) // lower median of an even count
	assert.InDelta(t, 0.5, res.Steps[2].RateFromPrev, 1e-9)
	assert.InDelta(t, 0.3333, res.Steps[2].RateFromFirst, 1e-4)
	assert.Equal(t, int64(240), *res.Steps[2].MedianSecFromPrev)
	assert.Equal(t, 0.0, res.Steps[3].RateFromPrev)
	assert.Nil(t, res.Steps[3].MedianSecFromPrev)
}

func TestCompute_MedianOddAndEven(t *testing.T) {
	build := func(mins ...int) (out []Event) {
		for i, m := range mins {
			p := fmt.Sprintf("a:P%d", i)
			out = append(out, ev(p, "auth_code_sent", 0), ev(p, "auth_done", m))
		}
		return out
	}
	assert.Equal(t, int64(300), *compute30d(fWebAuth, build(9, 1, 5), nil, "").Steps[1].MedianSecFromPrev)
	assert.Equal(t, int64(300), *compute30d(fWebAuth, build(9, 1, 5, 7), nil, "").Steps[1].MedianSecFromPrev)
	assert.Equal(t, int64(240), *compute30d(fWebAuth, build(4), nil, "").Steps[1].MedianSecFromPrev)
}

func TestCompute_SourceFallback(t *testing.T) {
	events := []Event{
		ev("a:A", "page_view", 0, withUtm("tw"), withRef("t.co")),
		ev("a:A", "pricing_view", 1, withUtm("other")), // the entry's value wins
		ev("a:B", "page_view", 0, withUtm("tw")),
		ev("a:C", "page_view", 0, withRef("google.com")),
		ev("a:D", "page_view", 0),
	}
	res := compute30d(fPurchase, events, nil, "source")
	assert.Equal(t, []Group{
		{Key: "tw", Steps: []int{2, 1, 0, 0}},
		{Key: "direct", Steps: []int{1, 0, 0, 0}},
		{Key: "google.com", Steps: []int{1, 0, 0, 0}},
	}, res.Groups)
}

// A person's value is the first non-empty one along their reached steps, from the entry on.
func TestCompute_DimFirstNonEmptyAlongWalk(t *testing.T) {
	events := []Event{
		ev("a:A", "pricing_view", 0),
		ev("a:A", "checkout_start", 1, withProp("plan", "p1")),
		ev("a:B", "pricing_view", 0),
		ev("a:C", "pricing_view", 0, withCountry("JP")),
		ev("a:C", "checkout_start", 1, withCountry("US")),
	}
	assert.Equal(t, []Group{
		{Key: "unknown", Steps: []int{2, 2, 1, 0}},
		{Key: "p1", Steps: []int{1, 1, 1, 0}},
	}, compute30d(fPurchase, events, nil, "props.plan").Groups)
	assert.Equal(t, []Group{
		{Key: "unknown", Steps: []int{2, 2, 1, 0}},
		{Key: "JP", Steps: []int{1, 1, 1, 0}},
	}, compute30d(fPurchase, events, nil, "country").Groups)
	// Values on events outside the walk do not count.
	events = append(events, ev("a:B", "page_view", 60, withProp("plan", "late")))
	g := compute30d(fPurchase, events, nil, "props.plan").Groups
	assert.Equal(t, "unknown", g[0].Key)
}

func TestCompute_EveryDimGroups(t *testing.T) {
	entry := ev("a:D", "pricing_view", 0, withCampaign("c1"), withCountry("JP"), withPath("/guides/x"), withProp("k", "v"))
	entry.OS, entry.Device, entry.AppVersion, entry.UtmMedium, entry.Client = "ios", "mobile", "0.4.10", "cpc", "web"
	for _, dim := range append(slices.Clone(dims), "props.k", "source") {
		res := compute30d(fPurchase, []Event{entry, ev("a:E", "pricing_view", 0, withClient("web"))}, nil, dim)
		assert.NotEmpty(t, res.Groups, dim)
	}
}

func TestCompute_UnknownGroupIsNoGrouping(t *testing.T) {
	for _, g := range []string{"", "nope", "Source", "props.", "props"} {
		res := compute30d(fPurchase, []Event{ev("a:A", "page_view", 0)}, nil, g)
		assert.NotNil(t, res.Groups, g)
		assert.Empty(t, res.Groups, g)
		assert.Equal(t, 1, res.Steps[0].Count, g)
	}
}

func TestCompute_FilterEqualsOneGroup(t *testing.T) {
	events := []Event{
		ev("a:A", "pricing_view", 0, withCountry("JP")), ev("a:A", "checkout_start", 1),
		ev("a:B", "pricing_view", 0, withCountry("US")),
		ev("a:C", "pricing_view", 0),
	}
	q := Query{From: t0, To: t0.Add(30 * 24 * time.Hour)}
	q.Filter = map[string]string{"country": "JP"}
	res := Compute(fPurchase, events, nil, q)
	assert.Equal(t, []int{1, 1, 1, 0}, counts(res))
	q.Filter = map[string]string{"country": "unknown"}
	assert.Equal(t, []int{1, 1, 0, 0}, counts(Compute(fPurchase, events, nil, q)))
	q.Filter = map[string]string{"country": "JP", "props.plan": "x"}
	assert.Equal(t, []int{0, 0, 0, 0}, counts(Compute(fPurchase, events, nil, q)))
	// Daily follows the filter too.
	q.Filter = map[string]string{"country": "US"}
	assert.Equal(t, 1, Compute(fPurchase, events, nil, q).Daily[0].Entered)
}

func TestCompute_GroupsBeyond50FoldIntoOther(t *testing.T) {
	var events []Event
	for i := 0; i < 53; i++ {
		src := withUtm(fmt.Sprintf("s%02d", i))
		a := fmt.Sprintf("a:S%dA", i)
		events = append(events, ev(a, "page_view", 0, src), ev(a, "pricing_view", 1))
		if i < 50 {
			events = append(events, ev(fmt.Sprintf("a:S%dB", i), "page_view", 0, src))
		}
		if i == 51 {
			events = append(events, ev(a, "checkout_start", 2))
		}
	}
	res := compute30d(fPurchase, events, nil, "utm_source")
	require.Equal(t, []int{103, 53, 1, 0}, counts(res))
	require.Len(t, res.Groups, 51)
	assert.Equal(t, Group{Key: "s00", Steps: []int{2, 1, 0, 0}}, res.Groups[0])
	assert.Equal(t, Group{Key: "(other)", Steps: []int{3, 3, 1, 0}}, res.Groups[50])
	assert.Equal(t, counts(res), stepSums(res))
}

func TestCompute_RealOtherValueMergesIntoFoldBucket(t *testing.T) {
	build := func(nKeys int) (out []Event) {
		for j := 0; j < 3; j++ {
			out = append(out, ev(fmt.Sprintf("a:O%d", j), "page_view", 0, withUtm("(other)")))
		}
		out = append(out, ev("a:O0", "pricing_view", 1))
		for i := 0; i < nKeys-1; i++ {
			out = append(out, ev(fmt.Sprintf("a:P%d", i), "page_view", 0, withUtm(fmt.Sprintf("s%02d", i))))
		}
		return out
	}
	res := compute30d(fPurchase, build(53), nil, "utm_source")
	require.Len(t, res.Groups, 51)
	assert.Equal(t, Group{Key: "(other)", Steps: []int{5, 1, 0, 0}}, res.Groups[50])
	res = compute30d(fPurchase, build(50), nil, "utm_source")
	require.Len(t, res.Groups, 50)
	assert.Equal(t, Group{Key: "(other)", Steps: []int{3, 1, 0, 0}}, res.Groups[0])
}

func TestCompute_DailyCoversEveryDayByEntryDayUTC(t *testing.T) {
	events := []Event{
		ev("a:A", "auth_code_sent", minPerDay+10), ev("a:A", "auth_done", minPerDay+11), ev("a:A", "checkout_start", minPerDay+12),
		ev("a:B", "auth_code_sent", minPerDay+20),
	}
	res := Compute(fWebAuth, events, nil, Query{From: t0, To: t0.Add(3 * 24 * time.Hour)})
	assert.Equal(t, []Day{{Date: "2026-09-01"}, {Date: "2026-09-02", Entered: 2, Completed: 1}, {Date: "2026-09-03"}}, res.Daily)

	cst := time.FixedZone("CST", 8*3600)
	entryAt := time.Date(2026, 9, 2, 7, 30, 0, 0, cst) // 2026-09-01 23:30 UTC
	events = []Event{
		ev("a:A", "auth_code_sent", 0, withAt(entryAt)),
		ev("a:A", "auth_done", 0, withAt(entryAt.Add(time.Hour))),
		ev("a:A", "checkout_start", 0, withAt(entryAt.Add(2*time.Hour))),
	}
	res = Compute(fWebAuth, events, nil, Query{From: t0.In(cst), To: t0.Add(2 * 24 * time.Hour).In(cst)})
	assert.Equal(t, []Day{{Date: "2026-09-01", Entered: 1, Completed: 1}, {Date: "2026-09-02"}}, res.Daily)

	res = Compute(fPurchase, []Event{ev("a:A", "page_view", 11*60), ev("a:B", "page_view", 25*60)}, nil,
		Query{From: t0.Add(10 * time.Hour), To: t0.Add(34 * time.Hour)})
	assert.Equal(t, []Day{{Date: "2026-09-01", Entered: 1}, {Date: "2026-09-02", Entered: 1}}, res.Daily)
}

func TestCompute_EmptyInputAndJSONShape(t *testing.T) {
	res := Compute(fWebAuth, nil, nil, Query{From: t0, To: t0.Add(2 * 24 * time.Hour), Group: "source"})
	require.Len(t, res.Steps, 3)
	assert.Equal(t, 1.0, res.Steps[0].RateFromPrev)
	assert.Equal(t, 0.0, res.Steps[0].RateFromFirst)
	assert.Len(t, res.Daily, 2)
	assert.NotNil(t, res.Groups)
	for _, to := range []time.Time{t0, t0.Add(-time.Hour)} {
		r := Compute(fPurchase, []Event{ev("a:A", "page_view", 0)}, nil, Query{From: t0, To: to})
		assert.NotNil(t, r.Daily)
		assert.Empty(t, r.Daily)
	}

	events := []Event{ev("a:A", "auth_code_sent", 0), ev("a:A", "auth_done", 2)}
	raw, err := json.Marshal(Compute(fWebAuth, events, nil, Query{From: t0, To: t0.Add(24 * time.Hour)}))
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"steps": [
			{"label":"Code sent","count":1,"rateFromPrev":1,"rateFromFirst":1,"medianSecFromPrev":null},
			{"label":"Logged in","count":1,"rateFromPrev":1,"rateFromFirst":1,"medianSecFromPrev":120},
			{"label":"Checkout","count":0,"rateFromPrev":0,"rateFromFirst":0,"medianSecFromPrev":null}
		],
		"daily": [{"date":"2026-09-01","entered":1,"completed":0}],
		"value": 0,
		"groups": []
	}`, string(raw))
}

func TestCompute_DoesNotMutateInput(t *testing.T) {
	events := []Event{ev("a:A", "pricing_view", 5), ev("a:A", "page_view", 0), ev("a:B", "page_view", 3)}
	before := slices.Clone(events)
	links := map[string]string{"A": "7"}
	compute30d(fPurchase, events, links, "source")
	assert.Equal(t, before, events)
	assert.Equal(t, map[string]string{"A": "7"}, links)
}

func TestCompute_EqualTimestampsUseInputOrder(t *testing.T) {
	events := []Event{
		ev("a:A", "pricing_view", 0),
		ev("a:A", "checkout_start", 1, withProp("plan", "first")),
		ev("a:A", "checkout_start", 1, withProp("plan", "second")),
	}
	assert.Equal(t, "first", compute30d(fPurchase, events, nil, "props.plan").Groups[0].Key)

	events = []Event{ev("a:A", "pricing_view", 0)}
	for i := 0; i < 200; i++ {
		events = append(events, ev("a:A", "checkout_start", 2-i%2, withProp("plan", fmt.Sprintf("p%03d", i))))
	}
	assert.Equal(t, "p001", compute30d(fPurchase, events, nil, "props.plan").Groups[0].Key)

	events = []Event{ev("a:A", "checkout_start", 0), ev("a:A", "pricing_view", 0)}
	assert.Equal(t, []int{1, 1, 1, 0}, counts(compute30d(fPurchase, events, nil, "")))
}

func TestCompute_ValueOnlyLastStepWithinWindow(t *testing.T) {
	events := []Event{
		ev("a:A", "page_view", 0, withPath("/guides/a")),
		ev("u:7", "signup", 5),
		ev("u:7", "purchase", 9, withValue(990)),
		ev("u:7", "renewal", 10*minPerDay, withValue(500)),
		ev("u:7", "renewal", 15*minPerDay, withValue(990)), // outside the 14-day window
		ev("u:7", "signup", 10, withValue(10000)),          // not a last-step event
	}
	res := compute30d(fGuide, events, map[string]string{"A": "7"}, "path")
	assert.Equal(t, []int{1, 1, 1}, counts(res))
	assert.Equal(t, int64(1490), res.Value)
	assert.Equal(t, int64(1490), res.Groups[0].Value)

	// People who did not complete add nothing; funnels not ending in a valued event sum to 0.
	events = []Event{ev("a:B", "page_view", 0, withPath("/guides/a")), ev("u:8", "purchase", 3, withValue(990))}
	assert.Equal(t, int64(0), compute30d(fGuide, events, map[string]string{"B": "8"}, "").Value)
	events = []Event{ev("a:A", "page_view", 0), ev("a:A", "install_view", 1), ev("a:A", "install_click", 2), ev("a:A", "purchase", 3, withValue(990))}
	assert.Equal(t, int64(0), compute30d(fInstall, events, nil, "").Value)
}

func TestCompute_GroupValuesSumToTotal(t *testing.T) {
	var events []Event
	links := map[string]string{}
	for i := 0; i < 55; i++ {
		anon, uid := fmt.Sprintf("S%d", i), fmt.Sprint(100+i)
		links[anon] = uid
		events = append(events,
			ev("a:"+anon, "page_view", 0, withPath(fmt.Sprintf("/guides/%02d", i))),
			ev("u:"+uid, "signup", 1),
			ev("u:"+uid, "purchase", 2, withValue(int64(i+1))))
	}
	res := compute30d(fGuide, events, links, "path")
	require.Len(t, res.Groups, 51)
	var sum int64
	for _, g := range res.Groups {
		sum += g.Value
	}
	assert.Equal(t, int64(55*56/2), res.Value)
	assert.Equal(t, res.Value, sum)
}

func TestCompute_UserDims(t *testing.T) {
	f := &FunnelDef{Key: "k", Steps: []StepDef{{Label: "a", Events: []string{"a"}}, {Label: "b", Events: []string{"b"}}}, Window: time.Hour}
	ev := []Event{
		{Name: "a", UserID: "1", At: t0}, {Name: "b", UserID: "1", At: t0.Add(time.Minute)},
		{Name: "a", AnonID: "x", At: t0}, // linked to user 2
		{Name: "a", AnonID: "y", At: t0}, // anon only
		{Name: "a", UserID: "3", At: t0}, // user without attributes
	}
	q := Query{From: t0, To: t0.Add(time.Hour), Group: "user.plan",
		Users: map[string]map[string]string{"1": {"plan": "pro"}, "2": {"plan": "free"}}}
	r := Compute(f, ev, map[string]string{"x": "2"}, q)
	got := map[string][]int{}
	for _, g := range r.Groups {
		got[g.Key] = g.Steps
	}
	assert.Equal(t, map[string][]int{"pro": {1, 1}, "free": {1, 0}, "unknown": {2, 0}}, got)
	q.Group, q.Filter = "", map[string]string{"user.plan": "pro"}
	assert.Equal(t, []int{1, 1}, counts(Compute(f, ev, map[string]string{"x": "2"}, q)))
}

// ---------- property tests over random fixtures, checked against a naive oracle ----------

type fixture struct {
	events   []Event
	links    map[string]string
	users    map[string]map[string]string
	from, to time.Time
}

func genFixture(seed int64, f *FunnelDef) fixture {
	rng := rand.New(rand.NewSource(seed))
	var names []string
	for _, s := range f.Steps {
		for _, e := range s.Events {
			if !slices.Contains(names, e) {
				names = append(names, e)
			}
		}
	}
	names = append(names, "noise")
	pick := func(xs ...string) string { return xs[rng.Intn(len(xs))] }
	fx := fixture{links: map[string]string{}, users: map[string]map[string]string{}, from: t0, to: t0.Add(10 * 24 * time.Hour)}
	type ident struct{ anon, user string }
	people := make([]ident, 5+rng.Intn(25))
	for i := range people {
		people[i].anon = fmt.Sprintf("a:x%d", i)
		switch rng.Intn(3) {
		case 1:
			people[i].user = fmt.Sprintf("u:%d", 1000+i)
			fx.links[fmt.Sprintf("x%d", i)] = fmt.Sprint(1000 + i)
		case 2:
			people[i].user = fmt.Sprintf("u:%d", 1000+i)
			people[i].anon = ""
		}
	}
	span := min(31*minPerDay, 6*int(f.Window/time.Minute))
	lead := span / 10
	n := 50 + rng.Intn(400)
	for _, off := range rng.Perm(span)[:n] {
		p := people[rng.Intn(len(people))]
		who := p.anon
		if who == "" || (p.user != "" && rng.Intn(2) == 0) {
			who = p.user
		}
		name := names[rng.Intn(len(names))]
		e := ev(who, name, off-lead, withUtm(pick("", "", "tw", "app")), withRef(pick("", "t.co")),
			withCountry(pick("", "JP", "US")), withProp("plan", pick("", "p1", "p2")))
		e.Path = []string{"/guides/a", "/guides/b", "/", ""}[off%4]
		if slices.Contains(serverEvents, name) {
			if e.UserID == "" {
				continue
			}
			e.Value = int64(off%7) * 100
		} else if rng.Intn(4) == 0 {
			e.Client = "app"
		}
		fx.events = append(fx.events, e)
	}
	// Drawn after the event loop so existing fixtures keep their events.
	for i, p := range people {
		if p.user != "" {
			fx.users[fmt.Sprint(1000+i)] = map[string]string{"plan": pick("", "gold", "silver")}
		}
	}
	for i := 0; i < 5; i++ {
		fx.events = append(fx.events, ev("", names[0], 31*minPerDay+i))
	}
	return fx
}

type oracleResult struct {
	counts  []int
	medians []*int64
	daily   map[string][2]int
	groups  map[string][]int
	values  map[string]int64
}

// oracle recomputes a funnel by brute force: every candidate entry, a linear scan per step.
func oracle(f *FunnelDef, events []Event, links map[string]string, q Query) oracleResult {
	n := len(f.Steps)
	out := oracleResult{counts: make([]int, n), medians: make([]*int64, n), daily: map[string][2]int{}, groups: map[string][]int{}, values: map[string]int64{}}
	gaps := make([][]int64, n)
	people := map[string][]int{}
	for i, e := range events {
		who := ""
		switch {
		case e.UserID != "":
			who = "u:" + e.UserID
		case e.AnonID == "":
			continue
		case links[e.AnonID] != "":
			who = "u:" + links[e.AnonID]
		default:
			who = "a:" + e.AnonID
		}
		people[who] = append(people[who], i)
	}
	earlier := func(a, b int) bool {
		if !events[a].At.Equal(events[b].At) {
			return events[a].At.Before(events[b].At)
		}
		return a < b
	}
	matches := func(s StepDef, e Event) bool {
		if !slices.Contains(s.Events, e.Name) {
			return false
		}
		for _, fl := range s.Filters {
			v := dimValue(&e, fl.Dim)
			if p, ok := strings.CutSuffix(fl.Value, "*"); ok {
				if !strings.HasPrefix(v, p) {
					return false
				}
			} else if v != fl.Value {
				return false
			}
		}
		return true
	}
	keyOf := func(dim, who string, walk []int) string {
		if k, ok := strings.CutPrefix(dim, "user."); ok {
			if uid, isUser := strings.CutPrefix(who, "u:"); isUser && q.Users[uid][k] != "" {
				return q.Users[uid][k]
			}
			return "unknown"
		}
		for _, i := range walk {
			if v := dimValue(&events[i], dim); v != "" {
				return v
			}
		}
		if dim == "source" {
			return "direct"
		}
		return "unknown"
	}
	for who, mine := range people {
		var best []int
		bestEntry := -1
		for _, cand := range mine {
			c := events[cand]
			if !matches(f.Steps[0], c) || c.At.Before(q.From) || !c.At.Before(q.To) {
				continue
			}
			walk := []int{cand}
			for s := 1; s < n; s++ {
				next := -1
				for _, i := range mine {
					e := events[i]
					if !matches(f.Steps[s], e) || e.At.Before(events[walk[len(walk)-1]].At) || e.At.After(c.At.Add(f.Window)) {
						continue
					}
					if next == -1 || earlier(i, next) {
						next = i
					}
				}
				if next == -1 {
					break
				}
				walk = append(walk, next)
			}
			if len(walk) > len(best) || (len(walk) == len(best) && earlier(cand, bestEntry)) {
				best, bestEntry = walk, cand
			}
		}
		if best == nil {
			continue
		}
		skip := false
		for dim, want := range q.Filter {
			if keyOf(dim, who, best) != want {
				skip = true
			}
		}
		if skip {
			continue
		}
		for s := range best {
			out.counts[s]++
			if s > 0 {
				gaps[s] = append(gaps[s], int64(events[best[s]].At.Sub(events[best[s-1]].At)/time.Second))
			}
		}
		day := events[bestEntry].At.UTC().Format("2006-01-02")
		d := out.daily[day]
		d[0]++
		var v int64
		if len(best) == n {
			d[1]++
			start := events[bestEntry].At
			for _, i := range mine {
				e := events[i]
				if slices.Contains(f.Steps[n-1].Events, e.Name) && !e.At.Before(start) && !e.At.After(start.Add(f.Window)) {
					v += e.Value
				}
			}
		}
		out.daily[day] = d
		out.values[""] += v
		if q.Group != "" {
			k := keyOf(q.Group, who, best)
			if out.groups[k] == nil {
				out.groups[k] = make([]int, n)
			}
			for s := range best {
				out.groups[k][s]++
			}
			out.values[k] += v
		}
	}
	for s := 1; s < n; s++ {
		if g := gaps[s]; len(g) > 0 {
			slices.Sort(g)
			m := g[(len(g)-1)/2]
			out.medians[s] = &m
		}
	}
	return out
}

func assertMatchesOracle(t *testing.T, f *FunnelDef, fx fixture, q Query) {
	t.Helper()
	got := Compute(f, fx.events, fx.links, q)
	want := oracle(f, fx.events, fx.links, q)
	require.Equal(t, want.counts, counts(got), "counts %+v", q)
	for i, s := range got.Steps {
		require.Equal(t, want.medians[i], s.MedianSecFromPrev, "median %d", i)
	}
	gotDaily := map[string][2]int{}
	for _, d := range got.Daily {
		if d.Entered != 0 || d.Completed != 0 {
			gotDaily[d.Date] = [2]int{d.Entered, d.Completed}
		}
	}
	require.Equal(t, want.daily, gotDaily)
	gotGroups := map[string][]int{}
	gotValues := map[string]int64{"": got.Value}
	for _, g := range got.Groups {
		gotGroups[g.Key] = g.Steps
		gotValues[g.Key] = g.Value
	}
	require.Equal(t, want.groups, gotGroups)
	for k := range gotValues {
		if _, ok := want.values[k]; !ok {
			want.values[k] = 0
		}
	}
	require.Equal(t, want.values, gotValues)
}

func TestComputeOracle_RandomFixtures(t *testing.T) {
	deep := map[string]int{}
	for _, f := range sampleFunnels {
		for seed := int64(1); seed <= 40; seed++ {
			fx := genFixture(seed, f)
			coarse := fx
			coarse.events = slices.Clone(fx.events)
			for i := range coarse.events {
				coarse.events[i].At = coarse.events[i].At.Truncate(6 * time.Hour)
			}
			base := Query{From: fx.from, To: fx.to}
			narrow := Query{From: fx.from.Add(36 * time.Hour), To: fx.from.Add(5*24*time.Hour + 7*time.Hour)}
			for name, c := range map[string]struct {
				fx fixture
				q  Query
			}{"exact": {fx, base}, "coarse": {coarse, base}, "narrow": {fx, narrow}} {
				t.Run(fmt.Sprintf("%s/seed%d/%s", f.Key, seed, name), func(t *testing.T) {
					for _, g := range []string{"", "source", "country", "props.plan", "path", "client", "user.plan"} {
						q := c.q
						q.Users = c.fx.users
						q.Group = g
						assertMatchesOracle(t, f, c.fx, q)
					}
					q := c.q
					q.Users = c.fx.users
					q.Filter = map[string]string{"country": "JP"}
					assertMatchesOracle(t, f, c.fx, q)
					q.Filter = map[string]string{"user.plan": "gold"}
					assertMatchesOracle(t, f, c.fx, q)
				})
			}
			r := Compute(f, fx.events, fx.links, base)
			deep[f.Key] = max(deep[f.Key], r.Steps[len(r.Steps)-1].Count)
		}
	}
	for _, f := range sampleFunnels {
		assert.Greater(t, deep[f.Key], 0, "%s: fixtures never complete the funnel", f.Key)
	}
}

func TestComputeProperty_ShuffleInvariant(t *testing.T) {
	for _, f := range sampleFunnels {
		for seed := int64(1); seed <= 10; seed++ {
			fx := genFixture(seed, f)
			for _, g := range []string{"", "source", "props.plan", "user.plan"} {
				q := Query{From: fx.from, To: fx.to, Group: g, Users: fx.users}
				want := Compute(f, fx.events, fx.links, q)
				rng := rand.New(rand.NewSource(99))
				for round := 0; round < 3; round++ {
					sh := slices.Clone(fx.events)
					rng.Shuffle(len(sh), func(i, j int) { sh[i], sh[j] = sh[j], sh[i] })
					require.Equal(t, want, Compute(f, sh, fx.links, q), "%s seed %d group %q", f.Key, seed, g)
				}
			}
		}
	}
}
