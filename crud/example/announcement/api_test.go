package announcement

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wordgate/qtoolkit/crud/crudtest"
)

func init() { gin.SetMode(gin.TestMode) }

func TestContract(t *testing.T) { crudtest.Run(t, Resource, Valid) }

func TestRules(t *testing.T) {
	past, future := time.Now().Unix()-60, time.Now().Unix()+3600
	for name, c := range map[string]struct {
		method, path, body string
		stored             func(*Announcement)
		status             int
		answer             string
	}{
		"not active after create":   {"POST", "", `{"message":"a","brand":"kaitu"}`, nil, 200, `"isActive":false`},
		"modes have defaults":       {"POST", "", `{"message":"a","brand":"kaitu"}`, nil, 200, `"openMode":"external","authMode":"none"`},
		"isActive needs the action": {"POST", "", `{"message":"a","brand":"kaitu","isActive":true}`, nil, 422, `"isActive":"not writable"`},
		"brand has no default":      {"POST", "", `{"message":"a"}`, nil, 422, `"brand":"required"`},
		"brand stays":               {"PATCH", "/1", `{"brand":"overleap"}`, nil, 422, `"brand":"not writable"`},
		"short version":             {"POST", "", `{"message":"a","brand":"kaitu","minVersion":"1.2"}`, nil, 422, `"minVersion":"must be x.y.z"`},
		"both versions":             {"POST", "", `{"message":"a","brand":"kaitu","minVersion":"v1.2.3","maxVersion":"1.2.x"}`, nil, 422, `{"maxVersion":"must be x.y.z","minVersion":"must be x.y.z"}`},
		"pre-release version":       {"PATCH", "/1", `{"maxVersion":"0.4.2-beta.1"}`, nil, 200, `"maxVersion":"0.4.2-beta.1"`},
		"version removed":           {"PATCH", "/1", `{"minVersion":""}`, nil, 200, `"minVersion":""`},
		"activate":                  {"POST", "/1/activate", ``, nil, 200, `"isActive":true`},
		"activate before expiry":    {"POST", "/1/activate", ``, func(a *Announcement) { a.ExpiresAt = future }, 200, `"isActive":true`},
		"activate expired":          {"POST", "/1/activate", ``, func(a *Announcement) { a.ExpiresAt = past }, 409, `cannot activate an expired announcement`},
		"deactivate expired":        {"POST", "/1/deactivate", ``, func(a *Announcement) { a.ExpiresAt, a.IsActive = past, true }, 200, `"isActive":false`},
		"filter by brand":           {"GET", "?brand=overleap", ``, nil, 200, `"total":0`},
		"filter by unknown brand":   {"GET", "?brand=nope", ``, nil, 422, `"brand":"oneof=kaitu overleap"`},
	} {
		t.Run(name, func(t *testing.T) {
			db, h := crudtest.DB(t, &Announcement{}), gin.New()
			Resource.Mount(h, "/announcements", db)
			row := Valid()
			if c.stored != nil {
				c.stored(&row)
			}
			require.NoError(t, db.Create(&row).Error)
			w := httptest.NewRecorder()
			path := "/announcements" + strings.Replace(c.path, "/1", fmt.Sprintf("/%d", row.ID), 1)
			h.ServeHTTP(w, httptest.NewRequest(c.method, path, strings.NewReader(c.body)))
			assert.Equal(t, c.status, w.Code, "%s", w.Body)
			assert.Contains(t, w.Body.String(), c.answer)
		})
	}
}
