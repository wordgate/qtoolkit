package crudtest_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
	"github.com/wordgate/qtoolkit/tenant"
)

type parcel struct {
	ID        uint64         `json:"id" gorm:"primaryKey"`
	TenantID  uint64         `json:"tenantId" gorm:"not null;index:idx_parcel_name,priority:1;index:idx_parcel_sent,priority:1"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
	Name      string         `json:"name" gorm:"size:20;not null;index:idx_parcel_name,priority:2" crud:"write" binding:"required,max=20"`
	Sent      bool           `json:"sent" gorm:"not null;default:false;index:idx_parcel_sent,priority:2"`
}

func validParcel() parcel { return parcel{Name: "a"} }

func parcels() *crud.Resource[parcel] {
	return crud.New[parcel]().Filter("sent", "name").Search("name").Sort("name").
		Action("send", func(_ context.Context, _ *gorm.DB, p *parcel) error { p.Sent = true; return nil })
}

func TestTenants_PassesOnCorrectResource(t *testing.T) {
	signIn := func(c *gin.Context) { c.Request = c.Request.WithContext(tenant.With(c.Request.Context(), 9)) }
	t.Run("all", func(t *testing.T) { crudtest.Run(t, parcels(), validParcel, crudtest.Tenants(1, 2)) })
	t.Run("signed in", func(t *testing.T) {
		crudtest.Run(t, parcels().Only(crud.List, crud.Create), validParcel, crudtest.With(signIn), crudtest.Tenants(1, 2))
	})
}

// The guard refuses tenant models on the handle it was opened from. Other tests
// of the package still use that of DB.
func TestTenants_LeavesDBAlone(t *testing.T) {
	crudtest.Run(t, parcels().Only(crud.Get), validParcel, crudtest.Tenants(1, 2))
	require.NoError(t, crudtest.DB(t, &parcel{}).Create(&parcel{Name: "a", TenantID: 1}).Error)
}

var tenantFaults = map[string]struct {
	run    func(t *testing.T)
	caught []string
}{
	"scope leaves the tenant": {
		func(t *testing.T) {
			all := func(c *gin.Context, q *gorm.DB) *gorm.DB {
				return q.WithContext(tenant.Bypass(c.Request.Context(), "planted"))
			}
			crudtest.Run(t, parcels().Scope(all), validParcel, crudtest.Tenants(1, 2))
		},
		[]string{"tenant/get", "tenant/list", "tenant/unbound"},
	},
	"handler leaves the tenant": {
		func(t *testing.T) {
			bypass := func(c *gin.Context) {
				c.Request = c.Request.WithContext(tenant.Bypass(c.Request.Context(), "planted"))
			}
			r := parcels().Use(crud.Update, bypass).Use(crud.Delete, bypass).Use("send", bypass)
			crudtest.Run(t, r, validParcel, crudtest.Tenants(1, 2))
		},
		[]string{"tenant/patch", "tenant/delete", "tenant/action/send", "tenant/unbound"},
	},
	"model without a tenant": {
		func(t *testing.T) { crudtest.Run(t, widgets(), valid, crudtest.Tenants(1, 2)) },
		[]string{"tenant/get", "tenant/patch", "tenant/delete", "tenant/list", "tenant/unbound"},
	},
}

func TestTenants_CatchesBrokenResource(t *testing.T) {
	if fault := planted(); fault != "" {
		tenantFaults[fault].run(t)
		return
	}
	for name, fault := range tenantFaults {
		t.Run(name, func(t *testing.T) {
			out, err := child(t, name)
			require.Error(t, err, "%s", out)
			for _, sub := range fault.caught {
				assert.Contains(t, out, "--- FAIL: TestTenants_CatchesBrokenResource/"+sub+" ", "%s", out)
			}
		})
	}
}

// Two tenants with the same data, through the whole path: Bind, crud, guard.
func TestCrud_OnGuardedHandle(t *testing.T) {
	s, err := tenant.Guard(crudtest.DB(t, &parcel{}).Session(&gorm.Session{}))
	require.NoError(t, err)
	for _, id := range []int{1, 2} {
		rows := []parcel{{Name: "10% off"}, {Name: "100 off"}, {Name: "old", Sent: true}}
		require.NoError(t, s.WithContext(tenant.With(t.Context(), id)).Create(&rows).Error)
	}
	h := gin.New()
	h.Use(tenant.Bind(func(c *gin.Context) (any, error) { return c.GetHeader("Tenant"), nil }))
	parcels().Mount(h, "/parcels", s)

	for query, want := range map[string][]string{
		"":                   {"10% off", "100 off", "old"},
		"?sort=-name":        {"old", "100 off", "10% off"},
		"?sent=true":         {"old"},
		"?q=off":             {"10% off", "100 off"},
		"?q=10%25":           {"10% off"},
		"?q=off&sent=true":   {},
		"?pageSize=1&page=2": {"100 off"},
	} {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "/parcels"+query, nil)
		r.Header.Set("Tenant", "1")
		h.ServeHTTP(w, r)
		var got struct{ Data struct{ Items []parcel } }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got), w.Body)
		names := []string{}
		for _, p := range got.Data.Items {
			names = append(names, p.Name)
			assert.EqualValues(t, 1, p.TenantID, query)
		}
		assert.Equal(t, want, names, "%s: %s", query, w.Body)
	}
}
