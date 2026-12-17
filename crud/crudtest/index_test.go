package crudtest_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

// Each index counts for what the list needs it for.
type shelf struct {
	ID        uint64    `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time `json:"createdAt" gorm:"index:idx_shelf,priority:1"`
	Code      string    `json:"code" gorm:"size:20;not null;uniqueIndex"`
	Label     string    `json:"label" gorm:"size:20;not null;index:,length:5"` // enough to filter
	Color     string    `json:"color" gorm:"size:20;not null;index:idx_shelf,priority:2"`
}

type crate struct {
	ID        uint64    `json:"id" gorm:"primaryKey"`
	TenantID  uint64    `json:"-" gorm:"not null;index:idx_crate,priority:1;index:idx_crate_kind,priority:1"`
	CreatedAt time.Time `json:"createdAt" gorm:"index:idx_crate,priority:2;index:idx_crate_kind,priority:3"`
	Kind      string    `json:"kind" gorm:"size:20;not null;index:idx_crate_kind,priority:2"`
}

// In primary key order: InnoDB ends each index with the primary key.
type carton struct {
	ID       uint64 `json:"id" gorm:"primaryKey"`
	TenantID uint64 `json:"-" gorm:"not null;index"`
}

func validShelf() shelf {
	codes++
	return shelf{Code: fmt.Sprintf("c%d", codes), Label: "a", Color: "red"}
}

func TestIndex_Passes(t *testing.T) {
	shelves := func() *crud.Resource[shelf] { return crud.New[shelf]().Only(crud.List) }
	t.Run("one tenant", func(t *testing.T) {
		crudtest.Run(t, shelves().Filter("code", "label").Sort("-created_at", "code", "id"), validShelf)
	})
	t.Run("on purpose", func(t *testing.T) {
		crudtest.Run(t, shelves().Filter("color").Sort("label"), validShelf, crudtest.NoIndex("color", "label"))
	})
	t.Run("not listed", func(t *testing.T) {
		crudtest.Run(t, crud.New[shelf]().Only(crud.Get).Filter("color").Sort("label"), validShelf)
	})
	t.Run("tenants", func(t *testing.T) {
		crudtest.Run(t, crud.New[crate]().Only(crud.List).Filter("kind").Sort("-created_at"), func() crate { return crate{Kind: "a"} })
	})
	t.Run("tenants, primary key order", func(t *testing.T) {
		crudtest.Run(t, crud.New[carton]().Only(crud.List), func() carton { return carton{} })
	})
}

type bareShelf struct {
	ID        uint64    `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time `json:"createdAt"`
	Color     string    `json:"color" gorm:"size:20;not null"`
}

type swappedCrate struct {
	ID        uint64    `json:"id" gorm:"primaryKey"`
	TenantID  uint64    `json:"-" gorm:"not null;index:idx_swapped,priority:2"`
	CreatedAt time.Time `json:"createdAt" gorm:"index:idx_swapped,priority:1"`
	Kind      string    `json:"kind" gorm:"size:20;not null;index"` // reads the rows of all tenants
}

type swappedShelf struct {
	ID        uint64    `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time `json:"createdAt" gorm:"index:idx_swapped_shelf,priority:2"`
	Color     string    `json:"color" gorm:"size:20;not null;index:idx_swapped_shelf,priority:1"`
}

type oddShelf struct {
	ID    uint64 `json:"id" gorm:"primaryKey"`
	Label string `json:"label" gorm:"size:20;not null;index:,length:5"`
	Color string `json:"color" gorm:"size:20;not null;index:,class:FULLTEXT"`
}

var indexFaults = map[string]struct {
	run    func(t *testing.T)
	caught []string
	says   []string
}{
	"missing": {
		func(t *testing.T) {
			crudtest.Run(t, crud.New[bareShelf]().Only(crud.List).Filter("color").Sort("-created_at"),
				func() bareShelf { return bareShelf{Color: "red"} })
		},
		[]string{"created_at", "color"},
		[]string{`CreatedAt "index"`, `Color "index"`, `crudtest.NoIndex("color")`},
	},
	"wrong order": {
		func(t *testing.T) {
			crudtest.Run(t, crud.New[swappedShelf]().Only(crud.List).Sort("-created_at"),
				func() swappedShelf { return swappedShelf{Color: "red"} })
		},
		[]string{"created_at"}, nil,
	},
	"wrong order, tenants": {
		func(t *testing.T) {
			crudtest.Run(t, crud.New[swappedCrate]().Only(crud.List).Filter("kind").Sort("-created_at"),
				func() swappedCrate { return swappedCrate{Kind: "a"} })
		},
		[]string{"created_at", "kind"},
		[]string{`TenantID "index:idx_swapped_crates_kind,priority:1", Kind "index:idx_swapped_crates_kind,priority:2"`},
	},
	"not for this": {
		func(t *testing.T) {
			crudtest.Run(t, crud.New[oddShelf]().Only(crud.List).Filter("label", "color").Sort("label"),
				func() oddShelf { return oddShelf{Label: "a", Color: "red"} })
		},
		[]string{"label", "color"}, nil,
	},
}

func TestIndex_CatchesMissing(t *testing.T) {
	if fault := planted(); fault != "" {
		indexFaults[fault].run(t)
		return
	}
	for name, fault := range indexFaults {
		t.Run(name, func(t *testing.T) {
			out, err := child(t, name)
			require.Error(t, err, "%s", out)
			for _, col := range fault.caught {
				assert.Contains(t, out, "--- FAIL: TestIndex_CatchesMissing/index/"+col+" ")
			}
			for _, text := range fault.says {
				assert.Contains(t, out, text)
			}
		})
	}
}
