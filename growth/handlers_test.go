package growth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func get(r http.Handler, path string) (int, map[string]any) {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func adminOf(scopes ...string) func(*gin.Context) ([]string, bool) {
	return func(*gin.Context) ([]string, bool) { return scopes, true }
}

func useHandlers(t *testing.T, admin func(*gin.Context) ([]string, bool)) *gin.Engine {
	t.Helper()
	r := useIngest(t, Hooks{Admin: admin})
	Funnel("buy", "Buy", Step("Pricing", "pricing_view").Where("client", "web"), Step("Paid", "paid")).
		Within(24 * time.Hour).Ask("Who pays?")
	ServerOnly("paid")
	return r
}

func TestHandlers_ListFunnels(t *testing.T) {
	r := useHandlers(t, adminOf())
	code, out := get(r, "/growth/funnels")
	require.Equal(t, http.StatusOK, code)
	raw, _ := json.Marshal(out["funnels"])
	assert.JSONEq(t, `[{"key":"buy","title":"Buy","question":"Who pays?","windowHours":24,"steps":[
		{"label":"Pricing","events":["pricing_view"],"where":[{"dim":"client","value":"web"}]},
		{"label":"Paid","events":["paid"],"where":[]}]}]`, string(raw))
	assert.Contains(t, out["dims"], "source")
	assert.Contains(t, out["dims"], "utm_campaign")
	dropped, ok := out["dropped"].(map[string]any)
	require.True(t, ok, out)
	for _, k := range []string{"queue_full", "rate_limited", "bot", "invalid", "write_failed"} {
		assert.IsType(t, float64(0), dropped[k], k)
	}
}

func TestHandlers_Report(t *testing.T) {
	r := useHandlers(t, adminOf("s1"))
	track(t, Event{Name: "pricing_view", Scope: "s1", Client: "web", UserID: "1", Country: "JP", At: t0})
	track(t, Event{Name: "paid", Scope: "s1", UserID: "1", At: t0.Add(time.Hour), Value: 990})
	track(t, Event{Name: "pricing_view", Scope: "s1", Client: "web", UserID: "2", Country: "US", At: t0})
	track(t, Event{Name: "pricing_view", Scope: "s2", Client: "web", UserID: "3", Country: "JP", At: t0})
	flush()
	code, out := get(r, "/growth/funnels/buy?from=2026-09-01&to=2026-09-02&group=country")
	require.Equal(t, http.StatusOK, code, out)
	raw, _ := json.Marshal(out)
	var res Result
	require.NoError(t, json.Unmarshal(raw, &res))
	assert.Equal(t, []int{2, 1}, counts(res))
	assert.Equal(t, int64(990), res.Value)
	assert.Len(t, res.Daily, 2)
	assert.Equal(t, "JP", res.Groups[0].Key)

	code, out = get(r, "/growth/funnels/buy?from=2026-09-01&to=2026-09-02&filter=country:US&scope=s1")
	require.Equal(t, http.StatusOK, code, out)
	raw, _ = json.Marshal(out)
	require.NoError(t, json.Unmarshal(raw, &res))
	assert.Equal(t, []int{1, 0}, counts(res))
}

func TestHandlers_AllScopesWhenAdminAllowsAll(t *testing.T) {
	r := useHandlers(t, adminOf())
	track(t, Event{Name: "pricing_view", Scope: "s1", Client: "web", UserID: "1", At: t0})
	track(t, Event{Name: "pricing_view", Scope: "s2", Client: "web", UserID: "2", At: t0})
	flush()
	_, out := get(r, "/growth/funnels/buy?from=2026-09-01&to=2026-09-01")
	raw, _ := json.Marshal(out)
	var res Result
	require.NoError(t, json.Unmarshal(raw, &res))
	assert.Equal(t, 2, res.Steps[0].Count)
	_, out = get(r, "/growth/funnels/buy?from=2026-09-01&to=2026-09-01&scope=s2")
	raw, _ = json.Marshal(out)
	require.NoError(t, json.Unmarshal(raw, &res))
	assert.Equal(t, 1, res.Steps[0].Count)
}

func TestHandlers_ForbiddenScope(t *testing.T) {
	r := useHandlers(t, adminOf("A"))
	code, _ := get(r, "/growth/funnels/buy?scope=B")
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = get(r, "/growth/funnels/buy?scope=A")
	assert.Equal(t, http.StatusOK, code)
}

func TestHandlers_AdminDenied(t *testing.T) {
	for name, admin := range map[string]func(*gin.Context) ([]string, bool){
		"denied":  func(*gin.Context) ([]string, bool) { return nil, false },
		"no hook": nil,
	} {
		r := useHandlers(t, admin)
		code, _ := get(r, "/growth/funnels")
		assert.Equal(t, http.StatusForbidden, code, name)
		code, _ = get(r, "/growth/funnels/buy")
		assert.Equal(t, http.StatusForbidden, code, name)
	}
}

func TestHandlers_BadRequests(t *testing.T) {
	r := useHandlers(t, adminOf())
	for _, q := range []string{"from=2026-01-01&to=2026-09-01", "from=2026-09-02&to=2026-09-01", "from=x", "filter=nope:1", "filter=country", "group=nope"} {
		code, out := get(r, "/growth/funnels/buy?"+q)
		assert.Equal(t, http.StatusBadRequest, code, q)
		assert.NotEmpty(t, out["error"], q)
	}
	code, _ := get(r, "/growth/funnels/missing")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestHandlers_UserDims(t *testing.T) {
	r := useHandlers(t, adminOf())
	t.Cleanup(func() { Users(nil) })
	for _, q := range []string{"group=user.tier", "filter=user.tier:t1"} {
		code, out := get(r, "/growth/funnels/buy?from=2026-09-01&to=2026-09-02&"+q)
		assert.Equal(t, http.StatusBadRequest, code, q)
		assert.Contains(t, out["error"], "Users function", q)
	}
	code, out := get(r, "/growth/funnels/buy?group=user.")
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, out["error"], "unknown group dimension")
}
