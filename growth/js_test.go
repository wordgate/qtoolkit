package growth

import (
	"net/http"
	"net/http/httptest"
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
