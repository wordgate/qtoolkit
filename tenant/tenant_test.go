package tenant

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func TestFrom(t *testing.T) {
	ctx := context.Background()
	if _, ok := From(ctx); ok {
		t.Error("empty context has a tenant")
	}
	if id, ok := From(With(ctx, int64(7))); !ok || id != int64(7) {
		t.Errorf("From = %v, %v", id, ok)
	}
	if _, ok := From(Bypass(With(ctx, int64(7)), "test")); ok {
		t.Error("a bypassed context still has a tenant")
	}
	// A job that bypasses, then loops over tenants, must be scoped inside the loop.
	if id, ok := From(With(Bypass(ctx, "test"), int64(7))); !ok || id != int64(7) {
		t.Errorf("With after Bypass = %v, %v", id, ok)
	}
}

func TestBind(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, c := range []struct {
		name   string
		id     any
		err    error
		status int
		body   string
	}{
		{"bound", int64(7), nil, 200, "7"},
		{"plain error", nil, errors.New("no row in memberships"), 403, `"code":403`},
		{"api error", nil, api.NewError(404, "no such tenant"), 404, "no such tenant"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logged []*gin.Error
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Next(); logged = c.Errors })
			r.Use(Bind(func(*gin.Context) (any, error) { return c.id, c.err }))
			r.GET("/", func(c *gin.Context) {
				id, _ := From(c.Request.Context())
				c.JSON(http.StatusOK, id)
			})
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.body) {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), "memberships") {
				t.Error("the client sees the internal error")
			}
			if c.name == "plain error" && (len(logged) != 1 || !errors.Is(logged[0].Err, c.err)) {
				t.Errorf("the cause is not in c.Errors: %v", logged)
			}
		})
	}
}
