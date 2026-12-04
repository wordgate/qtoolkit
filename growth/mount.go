package growth

import (
	_ "embed"

	"github.com/gin-gonic/gin"
)

//go:embed growth.js
var growthJS []byte

// echartsFile is the vendored Apache ECharts "common" bundle (line, bar, legend, tooltip), loaded by
// <growth-funnel> only. The version is in the name, so it is cached for a year.
const echartsFile = "echarts-6.1.0-common.min.js"

//go:embed assets/echarts/echarts-6.1.0-common.min.js
var echartsJS []byte

// Hooks connect growth to the app's own request handling.
type Hooks struct {
	// Scope names the scope (tenant, brand, site) an incoming event belongs to.
	Scope func(c *gin.Context) string
	// UserID is the logged-in user from the request's own auth, "" if none.
	// The request body can never set a user. It is not called for cross-site requests
	// (Sec-Fetch-Site: cross-site) unless they carry "Authorization: Bearer ...", and for
	// those it must authenticate that token itself, never fall back to a session cookie or
	// to context set by session middleware: a hostile page can add a junk bearer header.
	UserID func(c *gin.Context) string
	// Admin returns the scopes this request may read reports for (empty = every
	// scope); false = forbidden. Without it every report request is forbidden.
	Admin func(c *gin.Context) ([]string, bool)
	// Enrich optionally fills fields from the request (country, app_version, ...).
	Enrich func(c *gin.Context, e *Event)
}

// Mount registers POST /t (ingest), GET /funnels, GET /funnels/:key, GET /growth.js and
// GET /echarts-<version>.min.js on g.
func Mount(g *gin.RouterGroup, h Hooks) {
	g.POST("/t", ingest(h))
	g.GET("/funnels", listFunnels(h))
	g.GET("/funnels/:key", getReport(h))
	g.GET("/growth.js", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=300")
		c.Data(200, "application/javascript; charset=utf-8", growthJS)
	})
	g.GET("/"+echartsFile, func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
		c.Data(200, "application/javascript; charset=utf-8", echartsJS)
	})
}
