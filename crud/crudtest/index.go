package crudtest

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm/schema"
)

// keyPart is a column of an index. Prefix is the length if only the start of the
// column is in it.
type keyPart struct {
	Name, Col string
	Prefix    *int
}

// indexes checks that the table has an index for the default sort, each Sort
// column and each Filter column. It reads the definitions: EXPLAIN would show a
// scan, because that is the fastest way through a small test table.
func (c *contract[T]) indexes(t *testing.T) {
	var parts []keyPart
	err := DB(t, new(T)).Table("information_schema.statistics").
		Select("index_name AS name, column_name AS col, sub_part AS prefix").
		Where("table_schema = DATABASE() AND table_name = ? AND index_type = ?", c.schema.Table, "BTREE").
		Order("index_name, seq_in_index").Scan(&parts).Error
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string][]keyPart{}
	for _, p := range parts {
		keys[p.Name] = append(keys[p.Name], p)
	}
	for name, key := range keys {
		if name != "PRIMARY" { // InnoDB ends each index with the primary key
			keys[name] = append(key, keys["PRIMARY"]...)
		}
	}

	sorts := c.spec.Sorts
	if len(sorts) == 0 {
		sorts = []string{c.pk.DBName}
	}
	checked := map[string]bool{}
	for i, col := range slices.Concat(sorts, c.spec.Filters) {
		if checked[col] {
			continue
		}
		checked[col] = true
		t.Run(col, func(t *testing.T) {
			if slices.Contains(c.noIndex, col) {
				t.Logf("not covered: index for %s: NoIndex", col)
				return
			}
			c.index(t, keys, c.schema.FieldsByDBName[col], i < len(sorts))
		})
	}
}

// index fails without an index that starts with f, or with the tenant and f.
func (c *contract[T]) index(t *testing.T, keys map[string][]keyPart, f *schema.Field, sort bool) {
	start := []string{f.DBName}
	tag := fmt.Sprintf("%s %q", f.Name, "index")
	if owner := c.schema.FieldsByDBName["tenant_id"]; owner != nil {
		start = []string{owner.DBName, f.DBName}
		name := "index:idx_" + c.schema.Table + "_" + f.DBName
		tag = fmt.Sprintf("%s %q, %s %q", owner.Name, name+",priority:1", f.Name, name+",priority:2")
	}
	for _, key := range keys {
		if len(key) < len(start) || sort && key[len(start)-1].Prefix != nil { // a prefix cannot sort
			continue
		}
		if slices.EqualFunc(key[:len(start)], start, func(p keyPart, col string) bool { return p.Col == col }) {
			return
		}
	}
	whole := ""
	if sort {
		whole = " in full length"
	}
	t.Errorf("no index of %s starts with (%s)%s, so the list reads too many rows. Add to the gorm tags: %s. If the table stays small: crudtest.NoIndex(%q)",
		c.schema.Table, strings.Join(start, ", "), whole, tag, f.DBName)
}
