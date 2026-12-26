package growth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/db"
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

func postW(r http.Handler, body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/growth/t", strings.NewReader(body))
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	req.Header.Set("User-Agent", chromeUA)
	req.RemoteAddr = "203.0.113.7:5555"
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
			continue
		}
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func post(r http.Handler, body string, header ...string) int {
	return postW(r, body, header...).Code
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

const uuidA = "11111111-1111-4111-8111-111111111111"

func anonItem(name, anon string, extra ...string) string {
	s := fmt.Sprintf(`{"eid":%q,"name":%q,"anon":%q,"client":"web"`, eid(), name, anon)
	for _, x := range extra {
		s += "," + x
	}
	return s + "}"
}

func setCookieDomain(t *testing.T, d string) {
	t.Helper()
	viper.Set("growth.cookie_domain", d)
	t.Cleanup(func() { viper.Set("growth.cookie_domain", "") })
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestIngest_SentCorrectsClock(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	now := time.Now()
	skew := time.Hour // client clock one hour fast
	b := fmt.Sprintf(`{"sent":%d,"events":[%s]}`, now.Add(skew).UnixMilli(),
		item("page_view", fmt.Sprintf(`"at":%d`, now.Add(skew-10*time.Minute).UnixMilli())))
	post(r, b)
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.WithinDuration(t, now.Add(-10*time.Minute), rows[0].At, 5*time.Second)
}

func TestIngest_SentGarbageStillClamped(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	now := time.Now()
	post(r, fmt.Sprintf(`{"sent":1,"events":[%s]}`, item("page_view", fmt.Sprintf(`"at":%d`, now.Add(-time.Hour).UnixMilli()))))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.WithinDuration(t, now, rows[0].At, 5*time.Second) // shifted into the future, clamped to now
}

func TestIngest_ExplicitUTMWins(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	post(r, body(item("page_view", `"path":"/p?utm_source=path&utm_medium=pm"`, `"utm_source":"touch"`, `"utm_campaign":"c1"`)))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "touch", rows[0].UtmSource)
	assert.Equal(t, "pm", rows[0].UtmMedium)
	assert.Equal(t, "c1", rows[0].UtmCampaign)
	assert.Equal(t, "/p", rows[0].Path)
}

func TestIngest_SetsAnonCookie(t *testing.T) {
	setCookieDomain(t, ".example.com")
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA)))
	c, err := http.ParseSetCookie(w.Header().Get("Set-Cookie"))
	require.NoError(t, err)
	assert.Equal(t, "growth_anon", c.Name)
	assert.Equal(t, uuidA, c.Value)
	assert.Equal(t, "example.com", c.Domain)
	assert.Equal(t, "/", c.Path)
	assert.Equal(t, 400*24*3600, c.MaxAge)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.False(t, c.HttpOnly)
}

func TestIngest_NoCookieWhenSame(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA)), "Cookie", "growth_anon="+uuidA)
	assert.Empty(t, w.Header().Get("Set-Cookie"))
	assert.Len(t, storedEvents(t), 1)
}

func TestIngest_NoCookieForNonUUIDAnon(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(item("page_view")))
	assert.Empty(t, w.Header().Get("Set-Cookie"))
	assert.Len(t, storedEvents(t), 1)
}

func TestIngest_NoCookieUnderGPC(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA)), "Sec-GPC", "1")
	assert.Empty(t, w.Header().Get("Set-Cookie"))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].AnonID)
}

func TestIngest_TouchStartsAndCarriesInBatch(t *testing.T) {
	setCookieDomain(t, ".x.com")
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(
		anonItem("page_view", uuidA, `"path":"/?utm_source=tw&utm_campaign=launch"`),
		anonItem("page_view", uuidA, `"path":"/pricing"`),
	), "Host", "app.x.com")
	rows := storedEvents(t)
	require.Len(t, rows, 2)
	for _, row := range rows {
		assert.Equal(t, "tw", row.UtmSource)
		assert.Equal(t, "launch", row.UtmCampaign)
	}
	c := cookieNamed(w, "growth_touch")
	require.NotNil(t, c)
	vals, err := url.ParseQuery(c.Value)
	require.NoError(t, err)
	assert.Equal(t, "tw", vals.Get("s"))
	assert.Equal(t, "launch", vals.Get("c"))
	assert.Equal(t, 30*24*3600, c.MaxAge)
	assert.Equal(t, "x.com", c.Domain)
}

func TestIngest_TouchSurvivesSubdomainHop(t *testing.T) {
	setCookieDomain(t, ".x.com")
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA, `"path":"/pricing"`, `"ref":"https://www.x.com/"`)),
		"Host", "app.x.com", "Cookie", "growth_touch=s=tw&c=launch&m=&r=")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "tw", rows[0].UtmSource)
	assert.Equal(t, "launch", rows[0].UtmCampaign)
	assert.Equal(t, "", rows[0].RefHost)
	assert.Nil(t, cookieNamed(w, "growth_touch"))
}

func TestIngest_NewCampaignReplacesTouch(t *testing.T) {
	setCookieDomain(t, ".x.com")
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA, `"path":"/?utm_source=fb"`)),
		"Host", "app.x.com", "Cookie", "growth_touch=s=tw&c=launch&m=&r=")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "fb", rows[0].UtmSource)
	assert.Equal(t, "", rows[0].UtmCampaign)
	c := cookieNamed(w, "growth_touch")
	require.NotNil(t, c)
	vals, err := url.ParseQuery(c.Value)
	require.NoError(t, err)
	assert.Equal(t, "fb", vals.Get("s"))
}

func TestIngest_ExternalRefStartsTouch(t *testing.T) {
	setCookieDomain(t, ".x.com")
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA, `"path":"/"`, `"ref":"https://news.example.org/a"`)),
		"Host", "app.x.com", "Cookie", "growth_touch=s=tw&c=launch&m=&r=")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].UtmSource)
	assert.Equal(t, "news.example.org", rows[0].RefHost)
	c := cookieNamed(w, "growth_touch")
	require.NotNil(t, c)
	vals, err := url.ParseQuery(c.Value)
	require.NoError(t, err)
	assert.Equal(t, "", vals.Get("s"))
	assert.Equal(t, "news.example.org", vals.Get("r"))
}

func TestIngest_SameHostRefIsInternal(t *testing.T) {
	setCookieDomain(t, "")
	r := useIngest(t, Hooks{})
	Events("page_view")
	postW(r, body(anonItem("page_view", uuidA, `"path":"/"`, `"ref":"https://app.x.com/x"`)), "Host", "app.x.com")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].RefHost)
}

func TestIngest_TouchIgnoredUnderGPC(t *testing.T) {
	setCookieDomain(t, ".x.com")
	r := useIngest(t, Hooks{})
	Events("page_view")
	w := postW(r, body(anonItem("page_view", uuidA, `"path":"/pricing"`)),
		"Host", "app.x.com", "Sec-GPC", "1", "Cookie", "growth_touch=s=tw&c=launch&m=&r=")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].UtmSource)
	assert.Empty(t, w.Header().Get("Set-Cookie"))
}

func TestIngest_RejectsNonV4EID(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	v5 := fmt.Sprintf(`{"eid":%q,"name":"page_view","anon":"anon1","client":"web"}`, EID("paid", "order-1"))
	post(r, body(v5, item("page_view")))
	assert.Len(t, storedEvents(t), 1)
}

func TestAnonID(t *testing.T) {
	for cookie, want := range map[string]string{"growth_anon=" + uuidA: uuidA, "growth_anon=nope": "", "": ""} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		if cookie != "" {
			c.Request.Header.Set("Cookie", cookie)
		}
		assert.Equal(t, want, AnonID(c), cookie)
	}
}

func useSecret(t *testing.T) string {
	t.Helper()
	viper.Set("growth.secret", string(testSecret))
	t.Cleanup(func() { viper.Set("growth.secret", "") })
	tok, err := Token("42", time.Hour)
	require.NoError(t, err)
	return tok
}

func tokenBody(gt string) string {
	return fmt.Sprintf(`{"gt":%q,"events":[%s]}`, gt, anonItem("page_view", uuidA))
}

func storedLinks(t *testing.T) []linkRow {
	t.Helper()
	flush()
	var links []linkRow
	require.NoError(t, db.Get().Find(&links).Error)
	return links
}

func TestIngest_TokenLinksAnon(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	post(r, tokenBody(useSecret(t)))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "42", rows[0].UserID)
	links := storedLinks(t)
	require.Len(t, links, 1)
	assert.Equal(t, uuidA, links[0].AnonID)
	assert.Equal(t, "42", links[0].UserID)
}

func TestIngest_HookUserWinsOverToken(t *testing.T) {
	r := useIngest(t, Hooks{UserID: func(*gin.Context) string { return "7" }})
	Events("page_view")
	post(r, tokenBody(useSecret(t)))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "7", rows[0].UserID)
	links := storedLinks(t)
	require.Len(t, links, 1)
	assert.Equal(t, uuidA, links[0].AnonID)
	assert.Equal(t, "7", links[0].UserID)
}

func TestIngest_InvalidTokenIgnored(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	useSecret(t)
	post(r, tokenBody("NDI.t85s00.AAAAAAAAAAAAAAAAAAAAAA"))
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].UserID)
	assert.Empty(t, storedLinks(t))
}

func TestIngest_TokenIgnoredUnderGPC(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	post(r, tokenBody(useSecret(t)), "Sec-GPC", "1")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "", rows[0].UserID)
	assert.Equal(t, "", rows[0].AnonID)
	assert.Empty(t, storedLinks(t))
}

// A cross-site page can POST to /t (text/plain needs no preflight); it must not be able to
// replace a visitor's anon id or campaign touch.
func TestIngest_NeverOverwritesAnonCookie(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	const uuidB = "22222222-2222-4222-8222-222222222222"
	w := postW(r, body(anonItem("page_view", uuidA)), "Cookie", "growth_anon="+uuidB)
	assert.Empty(t, w.Header().Values("Set-Cookie"))
}

func TestIngest_NoCookiesCrossSite(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	it := fmt.Sprintf(`{"eid":%q,"name":"page_view","anon":%q,"client":"web","path":"/?utm_source=evil"}`, eid(), uuidA)
	w := postW(r, body(it), "Sec-Fetch-Site", "cross-site")
	assert.Empty(t, w.Header().Values("Set-Cookie"))
	assert.Len(t, storedEvents(t), 1) // the event itself still counts
}

// A cross-site page can make a logged-in browser post events with an anon id of its choice;
// the request's user must not be applied, or that anon would be linked to the victim.
func TestIngest_NoUserCrossSite(t *testing.T) {
	r := useIngest(t, Hooks{UserID: func(c *gin.Context) string { v, _ := c.Cookie("uid"); return v }})
	Events("page_view")
	post(r, body(anonItem("page_view", uuidA)), "Sec-Fetch-Site", "cross-site", "Cookie", "uid=victim")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].UserID)
	assert.Empty(t, storedLinks(t))
}

// App webviews (capacitor://localhost, Tauri) post cross-site with a bearer token, which
// another site cannot forge: their user stays.
func TestIngest_UserCrossSiteWithBearer(t *testing.T) {
	r := useIngest(t, Hooks{UserID: func(c *gin.Context) string {
		if c.GetHeader("Authorization") == "Bearer good" {
			return "u1"
		}
		return ""
	}})
	Events("page_view")
	post(r, body(anonItem("page_view", uuidA)), "Sec-Fetch-Site", "cross-site", "Authorization", "Bearer good")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "u1", rows[0].UserID)
}

// A cross-site page can add any Authorization header itself. A hook that falls back to the
// session cookie when the bearer token is invalid must not see the visitor's cookies.
func TestIngest_CrossSiteJunkBearerNoCookieUser(t *testing.T) {
	r := useIngest(t, Hooks{UserID: func(c *gin.Context) string {
		if c.GetHeader("Authorization") == "Bearer good" {
			return "u1"
		}
		v, _ := c.Cookie("uid")
		return v
	}})
	Events("page_view")
	post(r, body(anonItem("page_view", uuidA)), "Sec-Fetch-Site", "cross-site", "Authorization", "Bearer junk", "Cookie", "uid=victim")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].UserID)
	assert.Empty(t, storedLinks(t))
}

// Session middleware ahead of growth reads the cookie before growth can drop it. A plain
// cross-site POST (no custom header, no preflight) must still get no user.
func TestIngest_CrossSiteSessionMiddlewareNoUser(t *testing.T) {
	useIngest(t, Hooks{})
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if v, err := c.Cookie("uid"); err == nil {
			c.Set("uid", v)
		}
	})
	Mount(r.Group("/growth"), Hooks{UserID: func(c *gin.Context) string { return c.GetString("uid") }})
	Events("page_view")
	post(r, body(anonItem("page_view", uuidA)), "Sec-Fetch-Site", "cross-site", "Cookie", "uid=victim")
	rows := storedEvents(t)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].UserID)
	assert.Empty(t, storedLinks(t))
}

// A token holder must not be able to stitch many browsers to one user in one request.
func TestIngest_TokenNeedsOneAnon(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	tok := useSecret(t)
	const uuidB = "22222222-2222-4222-8222-222222222222"
	post(r, fmt.Sprintf(`{"gt":%q,"events":[%s,%s]}`, tok, anonItem("page_view", uuidA), anonItem("page_view", uuidB)))
	for _, row := range storedEvents(t) {
		assert.Empty(t, row.UserID)
	}
	assert.Empty(t, storedLinks(t))
}

func TestIngest_DropCounters(t *testing.T) {
	r := useIngest(t, Hooks{})
	Events("page_view")
	resetCounters()
	post(r, body(item("page_view"), item("page_view")), "User-Agent", "Googlebot/2.1")
	post(r, "{not json")
	post(r, body(item("nope"), `{"eid":"bad","name":"page_view","anon":"a","client":"web"}`))
	many := make([]string, 51)
	for i := range many {
		many[i] = item("page_view")
	}
	post(r, body(many...))      // 50 accepted, 1 beyond the cap
	post(r, body(many[:50]...)) // eids reused: still counted by the limiter
	post(r, body(many[:30]...))
	assert.Equal(t, map[string]int64{"queue_full": 0, "rate_limited": 10, "bot": 2, "invalid": 4, "write_failed": 0}, droppedCounts())
}
