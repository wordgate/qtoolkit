package growth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunnel_RegistersEventsFromSteps(t *testing.T) {
	resetRegistry()
	Funnel("checkout", "Checkout",
		Step("Saw checkout", "checkout_view"),
		Step("Clicked pay", "pay_click", "pay_retry"),
	)
	assert.True(t, eventAllowedFromClient("checkout_view"))
	assert.True(t, eventAllowedFromClient("pay_retry"))
	assert.False(t, eventAllowedFromClient("unknown"))
	f, ok := funnelByKey("checkout")
	require.True(t, ok)
	assert.Equal(t, "Checkout", f.Title)
	assert.Len(t, funnels(), 1)
}

func TestEvents_RegistersStandaloneEvents(t *testing.T) {
	resetRegistry()
	Events("plan_select")
	assert.True(t, eventAllowedFromClient("plan_select"))
	assert.True(t, eventRegistered("plan_select"))
}

func TestServerOnly_RejectedFromClient(t *testing.T) {
	resetRegistry()
	Funnel("checkout", "Checkout", Step("Saw", "checkout_view"), Step("Paid", "paid"))
	ServerOnly("paid")
	assert.False(t, eventAllowedFromClient("paid"))
	assert.True(t, eventRegistered("paid"))
	assert.True(t, isServerOnly("paid"))
}

func TestFunnel_InvalidDefinitionsPanic(t *testing.T) {
	resetRegistry()
	Funnel("a", "A", Step("s", "e"))
	assert.Panics(t, func() { Funnel("a", "A again", Step("s", "e")) })
	assert.Panics(t, func() { Funnel("", "No key", Step("s", "e")) })
	assert.Panics(t, func() { Funnel("b", "No steps") })
	assert.Panics(t, func() { Funnel("c", "Empty step", Step("s")) })
}

func TestFunnel_DefaultWindowAndChaining(t *testing.T) {
	resetRegistry()
	f := Funnel("a", "A", Step("s", "e"))
	assert.Equal(t, 7*24*time.Hour, f.Window)
	f.Within(time.Hour).Ask("Why?")
	assert.Equal(t, time.Hour, f.Window)
	assert.Equal(t, "Why?", f.Question)
}

func TestStep_WhereAppendsFilters(t *testing.T) {
	s := Step("Read guide", "page_view").Where("client", "web").Where("path", "/guides/*")
	assert.Equal(t, []Filter{{"client", "web"}, {"path", "/guides/*"}}, s.Filters)
	// Where must not alias the receiver's slice.
	base := Step("x", "e").Where("a", "1")
	s1, s2 := base.Where("b", "2"), base.Where("c", "3")
	assert.Equal(t, "b", s1.Filters[1].Dim)
	assert.Equal(t, "c", s2.Filters[1].Dim)
}
