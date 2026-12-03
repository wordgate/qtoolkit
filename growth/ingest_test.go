package growth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	chromeUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"
	iphoneUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1"
)

func useIngest(t *testing.T, h Hooks) *gin.Engine {
	t.Helper()
	useDB(t)
	resetRegistry()
	resetLimiter()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Mount(r.Group("/growth"), h)
	return r
}

func post(r http.Handler, body string, header ...string) int {
	req := httptest.NewRequest(http.MethodPost, "/growth/t", strings.NewReader(body))
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	req.Header.Set("User-Agent", chromeUA)
	req.RemoteAddr = "203.0.113.7:5555"
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

var eidSeq int

func eid() string {
	eidSeq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", eidSeq)
}

func item(name string, extra ...string) string {
	s := fmt.Sprintf(`{"eid":%q,"name":%q,"anon":"anon1","client":"web"`, eid(), name)
	for _, x := range extra {
		s += "," + x
	}
	return s + "}"
}

func body(items ...string) string { return `{"events":[` + strings.Join(items, ",") + `]}` }

func TestIngest_StoresEvent(t *testing.T) {
	r := useIngest(t, Hooks{
		Scope:  func(*gin.Context) string { return "shop1" },
		UserID: func(*gin.Context) string { return "42" },
		Enrich: func(c *gin.Context, e *Event) { e.Country = "JP"; e.AppVersion = "1.2.3" },
	})
	Events("page_view")
	at := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	code := post(r, body(item("page_view", fmt.Sprintf(`"at":%d`, at.UnixMilli()),
		`"path":"/pricing?utm_source=tw&utm_medium=social&utm_campaign=launch&x=1"`,
		`"ref":"https://T.co/abc?q=1"`, `"props":{"plan":"pro","n":3}`)), "User-Agent", iphoneUA)
	assert.Equal(t, http.StatusNoContent, code)
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	e := rows[0].toEvent()
	assert.Equal(t, "page_view", e.Name)
	assert.Equal(t, "shop1", e.Scope)
	assert.Equal(t, "42", e.UserID)
	assert.Equal(t, "anon1", e.AnonID)
	assert.Equal(t, "web", e.Client)
	assert.True(t, at.Equal(e.At), "at %v vs %v", at, e.At)
	assert.Equal(t, "/pricing", e.Path)
	assert.Equal(t, "tw", e.UtmSource)
	assert.Equal(t, "social", e.UtmMedium)
	assert.Equal(t, "launch", e.UtmCampaign)
	assert.Equal(t, "t.co", e.RefHost)
	assert.Equal(t, "mobile", e.Device)
	assert.Equal(t, "ios", e.OS)
	assert.Equal(t, "JP", e.Country)
	assert.Equal(t, "1.2.3", e.AppVersion)
	assert.Equal(t, Props{"plan": "pro", "n": float64(3)}, e.Props)
	assert.NotEmpty(t, e.EID)
}

func TestIngest_ServerOnlyAndUnknownDropped(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	ServerOnly("paid")
	post(r, body(item("paid"), item("nope"), item("page_view")))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "page_view", rows[0].Name)
}

func TestIngest_BadItemsDropped(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	post(r, body(`{"eid":"not-a-uuid","name":"page_view","anon":"a"}`, `{"name":"page_view","anon":"a"}`, item("page_view")))
	assert.Len(t, storedEvents(t), 1)
	assert.Equal(t, http.StatusNoContent, post(r, `{"events":`))
	assert.Equal(t, http.StatusNoContent, post(r, `garbage`))
}

func TestIngest_BodyUserIDIgnored(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	post(r, body(item("page_view", `"user":"999"`, `"user_id":"999"`, `"scope":"evil"`)))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].UserID)
	assert.Equal(t, "", rows[0].Scope)
}

func TestIngest_GPCStripsIdentity(t *testing.T) {
	r := useIngest(t, Hooks{UserID: func(*gin.Context) string { return "42" }})
	Events("page_view")
	post(r, body(item("page_view")), "Sec-GPC", "1")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].AnonID)
	assert.Equal(t, "", rows[0].UserID)
}

func TestIngest_BotDropped(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	for _, ua := range []string{"Googlebot/2.1", "Mozilla/5.0 HeadlessChrome/120", "Slackbot-LinkExpanding 1.0", "UptimeRobot/2.0 monitor", ""} {
		post(r, body(item("page_view")), "User-Agent", ua)
	}
	assert.Empty(t, storedEvents(t))
}

func TestIngest_AnyContentType(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	post(r, body(item("page_view")), "Content-Type", "application/json")
	post(r, body(item("page_view")), "Content-Type", "")
	assert.Len(t, storedEvents(t), 2)
}

func TestIngest_AtMostFiftyPerRequest(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	var items []string
	for i := 0; i < 60; i++ {
		items = append(items, item("page_view"))
	}
	post(r, body(items...))
	assert.Len(t, storedEvents(t), 50)
}

func TestIngest_RateLimited(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	for n := 0; n < 3; n++ {
		var items []string
		for i := 0; i < 50; i++ {
			items = append(items, item("page_view"))
		}
		assert.Equal(t, http.StatusNoContent, post(r, body(items...)))
	}
	assert.Len(t, storedEvents(t), 120)
	// Another IP still gets through.
	post(r, body(item("page_view")), "X-Forwarded-For", "198.51.100.9")
	assert.Len(t, storedEvents(t), 121)
}

func TestIngest_AtClamped(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	now := time.Now()
	post(r, body(
		item("page_view", fmt.Sprintf(`"at":%d`, now.Add(-30*24*time.Hour).UnixMilli())),
		item("page_view", fmt.Sprintf(`"at":%d`, now.Add(time.Hour).UnixMilli())),
		item("page_view"),
	))
	rows := storedEvents(t)
	require.Len(t, rows, 3)
	assert.WithinDuration(t, now.Add(-7*24*time.Hour), rows[0].At, time.Minute)
	assert.WithinDuration(t, now, rows[1].At, time.Minute)
	assert.WithinDuration(t, now, rows[2].At, time.Minute)
}
