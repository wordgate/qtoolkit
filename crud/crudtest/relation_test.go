package crudtest_test

import (
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
	"github.com/wordgate/qtoolkit/tenant"
)

type rack struct {
	ID       uint64 `json:"id" gorm:"primaryKey"`
	TenantID uint64 `json:"-" gorm:"not null;index"`
	Name     string `json:"name" gorm:"size:20;not null"`
}

// color belongs to no tenant.
type color struct {
	ID uint64 `json:"id" gorm:"primaryKey"`
}

type box struct {
	ID       uint64  `json:"id" gorm:"primaryKey"`
	TenantID uint64  `json:"-" gorm:"not null;index;index:idx_boxes_rack_id,priority:1"`
	RackID   uint64  `json:"rackId" gorm:"not null;index:idx_boxes_rack_id,priority:2" crud:"write" binding:"required"`
	Rack     *rack   `json:"rack,omitempty" gorm:"-:migration"`
	ColorID  *uint64 `json:"colorId" crud:"create"`
	Color    *color  `json:"-" gorm:"-:migration"`
	OwnerID  uint64  `json:"ownerId" gorm:"not null" crud:"write"`
}

func boxes() *crud.Resource[box] {
	return crud.New[box]().Filter("rack_id").
		Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB { return q.Preload("Rack") })
}

func validBox() box {
	one := uint64(1)
	return box{RackID: 1, ColorID: &one, OwnerID: 1}
}

func stock() []any { return []any{&rack{ID: 1, Name: "top"}, &color{ID: 1}} }

// bin has a real foreign key.
type bin struct {
	ID      uint64 `json:"id" gorm:"primaryKey"`
	ColorID uint64 `json:"colorId" gorm:"not null" crud:"write" binding:"required"`
	Color   *color `json:"-"`
}

var relationFaults = map[string]struct {
	run    func(t *testing.T)
	caught []string
	says   []string
}{
	"none": {
		run: func(t *testing.T) {
			crudtest.Run(t, boxes(), validBox, crudtest.Rows(stock), crudtest.Tenants(1, 2))
		},
		says: []string{
			"--- PASS: TestRows/parent/rackId/missing ", "--- PASS: TestRows/parent/rackId/tenant ", "--- PASS: TestRows/parent/colorId/missing ",
			"not covered: owner_id: the model has no relation for it, so nothing checks that the row exists",
		},
	},
	"foreign key": {
		run: func(t *testing.T) {
			crudtest.Run(t, crud.New[bin](), func() bin { return bin{ColorID: 1} }, crudtest.Rows(func() []any { return []any{&color{ID: 1}} }))
		},
		says: []string{"--- PASS: TestRows/parent/colorId/missing ", "not covered: patch colorId to a missing row"},
	},
	"left empty": {
		run: func(t *testing.T) {
			crudtest.Run(t, boxes(), func() box { return box{RackID: 1} }, crudtest.Rows(stock), crudtest.Tenants(1, 2))
		},
		says: []string{"not covered: parent colorId: valid() leaves it empty"},
	},
	"no rows": {
		run:    func(t *testing.T) { crudtest.Run(t, boxes(), validBox, crudtest.Tenants(1, 2)) },
		caught: []string{"create"},
	},
	"create checks nothing": {
		run: func(t *testing.T) {
			crudtest.Run(t, boxes().Use(crud.Create, answer), validBox, crudtest.Rows(stock), crudtest.Tenants(1, 2))
		},
		caught: []string{"parent/rackId/missing", "parent/rackId/tenant", "parent/colorId/missing"},
	},
	"update checks nothing": {
		run: func(t *testing.T) {
			crudtest.Run(t, boxes().Use(crud.Update, answer), validBox, crudtest.Rows(stock), crudtest.Tenants(1, 2))
		},
		caught: []string{"parent/rackId/missing", "parent/rackId/tenant"},
	},
	"create looks in the other tenant": {
		run: func(t *testing.T) {
			other := func(c *gin.Context) { c.Request = c.Request.WithContext(tenant.With(c.Request.Context(), 2)) }
			crudtest.Run(t, boxes().Use(crud.Create, other), validBox, crudtest.Rows(stock), crudtest.Tenants(1, 2))
		},
		caught: []string{"parent/rackId/tenant"},
	},
}

func TestRows(t *testing.T) {
	if fault := planted(); fault != "" {
		relationFaults[fault].run(t)
		return
	}
	for name, fault := range relationFaults {
		t.Run(name, func(t *testing.T) {
			out, err := child(t, name)
			if fault.caught == nil {
				require.NoError(t, err, "%s", out)
			} else {
				require.Error(t, err, "%s", out)
			}
			for _, sub := range fault.caught {
				assert.Contains(t, out, "--- FAIL: TestRows/"+sub+" ", "%s", out)
			}
			for _, s := range fault.says {
				assert.Contains(t, out, s, "%s", out)
			}
			assert.False(t, strings.Contains(out, "parent/colorId/tenant"), "a color has no tenant")
		})
	}
}
