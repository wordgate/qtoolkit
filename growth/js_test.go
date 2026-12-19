package growth

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestMount_ServesJS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Mount(r.Group("/growth"), Hooks{})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/growth/growth.js", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/javascript; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Equal(t, "public, max-age=300", w.Header().Get("Cache-Control"))
	assert.Contains(t, w.Body.String(), "customElements.define('growth-funnel'")
	assert.Contains(t, w.Body.String(), "'"+echartsFile+"'", "growth.js must load the bundle Mount serves")
}

func TestMount_ServesECharts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Mount(r.Group("/growth"), Hooks{})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/growth/echarts-6.1.0-common.min.js", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/javascript; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Equal(t, "public, max-age=31536000, immutable", w.Header().Get("Cache-Control"))
	assert.Contains(t, w.Body.String(), "echarts")
}

// Query strings may hold login or invite tokens; growth.js must not send them.
func TestGrowthJS_NoRawQueryOrReferrer(t *testing.T) {
	js := string(growthJS)
	assert.NotContains(t, js, "location.search, ref")
	assert.NotContains(t, js, "location.pathname + location.search")
	assert.NotContains(t, js, ": document.referrer")
}

// growth.js runs on Chrome 80 (kaitu.io's oldest supported browser): a syntax error there loses the tracking too.
// acorn's --ecma2020 rejects ES2021+ syntax such as class fields, private members, ??= and numeric separators.
func TestGrowthJS_ParsesAsES2020(t *testing.T) {
	out, err := exec.Command("npx", "--yes", "acorn@8", "--ecma2020", "--silent", "growth.js").CombinedOutput()
	assert.NoError(t, err, string(out))
}

// Methods newer than Chrome 80 that a parser cannot see.
func TestGrowthJS_NoAPIsAfterChrome80(t *testing.T) {
	js := string(growthJS)
	assert.NotContains(t, js, ".at(", "Array.prototype.at needs Chrome 92")
	assert.NotContains(t, js, ".replaceChildren(", "replaceChildren needs Chrome 86")
}
