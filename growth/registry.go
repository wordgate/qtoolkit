// Package growth records product events and answers funnel questions:
// of the people who did A, how many reached Z, and where did they stop?
//
// Define funnels in Go, record events from the server with Track and from
// browsers / apps through the endpoint Mount serves, and read reports as JSON
// or with the <growth-funnel> element in growth.js:
//
//	var checkout = growth.Funnel("checkout", "Checkout",
//		growth.Step("Saw checkout", "checkout_view"),
//		growth.Step("Clicked pay", "pay_click"),
//		growth.Step("Paid", "paid"),
//	).Within(24 * time.Hour)
//
//	func init() { growth.ServerOnly("paid") }
//
//	growth.Mount(r.Group("/growth"), growth.Hooks{Scope: ..., UserID: ..., Admin: ...})
//	growth.Track(ctx, growth.Event{Name: "paid", UserID: "42", Value: 990})
package growth

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

const defaultWindow = 7 * 24 * time.Hour

// Filter restricts a step to events whose dimension equals Value.
// A Value ending in "*" is a prefix match.
type Filter struct {
	Dim, Value string
}

// StepDef is one funnel step: any of Events, passing every filter.
type StepDef struct {
	Label   string
	Events  []string
	Filters []Filter
}

// Step defines a step reached by any of the events.
func Step(label string, events ...string) StepDef {
	return StepDef{Label: label, Events: events}
}

// Where adds a filter: Where("client", "web"), Where("path", "/guides/*").
func (s StepDef) Where(dim, value string) StepDef {
	s.Filters = append(slices.Clip(s.Filters), Filter{dim, value})
	return s
}

// FunnelDef is a registered funnel: ordered steps and a window counted from entry.
type FunnelDef struct {
	Key, Title, Question string
	Steps                []StepDef
	Window               time.Duration
}

// Within sets the window (default 7 days): every later step must happen
// within this long after the entry step.
func (f *FunnelDef) Within(d time.Duration) *FunnelDef {
	f.Window = d
	return f
}

// Ask sets the one-line question the funnel answers, shown in reports.
func (f *FunnelDef) Ask(question string) *FunnelDef {
	f.Question = question
	return f
}

var (
	regMu      sync.RWMutex
	regFunnels []*FunnelDef
	regEvents  = map[string]bool{} // name → server only
)

// Funnel defines and registers a funnel. It panics on an empty or duplicate
// key, no steps, or a step without events: these are programming errors.
func Funnel(key, title string, steps ...StepDef) *FunnelDef {
	if key == "" || len(steps) == 0 {
		panic(fmt.Sprintf("growth: funnel %q needs a key and at least one step", key))
	}
	regMu.Lock()
	defer regMu.Unlock()
	for _, f := range regFunnels {
		if f.Key == key {
			panic(fmt.Sprintf("growth: funnel %q registered twice", key))
		}
	}
	for _, s := range steps {
		if len(s.Events) == 0 {
			panic(fmt.Sprintf("growth: funnel %q step %q has no events", key, s.Label))
		}
		for _, e := range s.Events {
			if _, ok := regEvents[e]; !ok {
				regEvents[e] = false
			}
		}
	}
	f := &FunnelDef{Key: key, Title: title, Steps: steps, Window: defaultWindow}
	regFunnels = append(regFunnels, f)
	return f
}

// Events registers events that are recorded but not (yet) part of any funnel.
func Events(names ...string) {
	regMu.Lock()
	defer regMu.Unlock()
	for _, n := range names {
		if _, ok := regEvents[n]; !ok {
			regEvents[n] = false
		}
	}
}

// ServerOnly marks events that only the server records (payments, signups).
// Clients sending them are ignored.
func ServerOnly(names ...string) {
	regMu.Lock()
	defer regMu.Unlock()
	for _, n := range names {
		regEvents[n] = true
	}
}

func funnelByKey(key string) (*FunnelDef, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	for _, f := range regFunnels {
		if f.Key == key {
			return f, true
		}
	}
	return nil, false
}

func funnels() []*FunnelDef {
	regMu.RLock()
	defer regMu.RUnlock()
	return slices.Clone(regFunnels)
}

func eventRegistered(name string) bool {
	regMu.RLock()
	defer regMu.RUnlock()
	_, ok := regEvents[name]
	return ok
}

func isServerOnly(name string) bool {
	regMu.RLock()
	defer regMu.RUnlock()
	return regEvents[name]
}

func eventAllowedFromClient(name string) bool {
	regMu.RLock()
	defer regMu.RUnlock()
	serverOnly, ok := regEvents[name]
	return ok && !serverOnly
}

// resetRegistry clears every registration (tests only).
func resetRegistry() {
	regMu.Lock()
	defer regMu.Unlock()
	regFunnels = nil
	regEvents = map[string]bool{}
}
