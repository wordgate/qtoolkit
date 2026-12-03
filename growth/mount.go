package growth

import (
	_ "embed"

	"github.com/gin-gonic/gin"
)

//go:embed growth.js
var growthJS []byte

// Hooks connect growth to the app's own request handling.
type Hooks struct {
	// Scope names the scope (tenant, brand, site) an incoming event belongs to.
	Scope func(c *gin.Context) string
	// UserID is the logged-in user from the request's own auth, "" if none.
	// The request body can never set a user.
	UserID func(c *gin.Context) string
	// Admin returns the scopes this request may read reports for (empty = every
	// scope); false = forbidden. Without it every report request is forbidden.
	Admin func(c *gin.Context) ([]string, bool)
	// Enrich optionally fills fields from the request (country, app_version, ...).
	Enrich func(c *gin.Context, e *Event)
}

// Mount registers POST /t (ingest), GET /funnels, GET /funnels/:key and GET /growth.js on g.
func Mount(g *gin.RouterGroup, h Hooks) {
	g.POST("/t", ingest(h))
	g.GET("/funnels", listFunnels(h))
	g.GET("/funnels/:key", getReport(h))
	g.GET("/growth.js", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=300")
		c.Data(200, "application/javascript; charset=utf-8", growthJS)
	})
}
