package crud

import (
	"context"
	"errors"
	"reflect"
	"regexp"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/crud/internal/field"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

func (m *mounted[T]) create(c *gin.Context) {
	set, err := m.changes(c, Create)
	if err != nil {
		api.Fail(c, err)
		return
	}
	var out *T
	ctx := c.Request.Context()
	err = m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := new(T)
		if err := m.apply(ctx, tx, set, nil, row); err != nil {
			return err
		}
		if err := tx.Omit(clause.Associations).Create(row).Error; err != nil {
			return m.refused(err)
		}
		out, err = m.reload(ctx, tx, row)
		return err
	})
	m.answer(c, out, err)
}

func (m *mounted[T]) update(c *gin.Context) {
	set, err := m.changes(c, Update)
	if err != nil {
		api.Fail(c, err)
		return
	}
	m.change(c, func(ctx context.Context, tx *gorm.DB, old, row *T) error {
		return m.apply(ctx, tx, set, old, row)
	})
}

func (m *mounted[T]) action(a action[T]) gin.HandlerFunc {
	return func(c *gin.Context) {
		m.change(c, func(ctx context.Context, tx *gorm.DB, _, row *T) error { return a.run(ctx, tx, row) })
	}
}

// change locks the row, lets mutate change it and writes the columns that
// differ, all in one transaction.
func (m *mounted[T]) change(c *gin.Context, mutate func(ctx context.Context, tx *gorm.DB, old, row *T) error) {
	var out *T
	ctx := c.Request.Context()
	err := m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Session(&gorm.Session{})
		old, err := m.load(c, locked)
		if err != nil {
			return err
		}
		// Read again instead of copying: a copy would share pointers and
		// slices with the row, and a change made through them would be lost.
		row, err := m.reload(ctx, locked, old)
		if err != nil {
			return err
		}
		if err := mutate(ctx, tx, old, row); err != nil {
			return err
		}
		if err := m.defaults(ctx, old, row); err != nil {
			return err
		}
		if columns := m.diff(ctx, old, row); len(columns) > 0 {
			if err := tx.Model(row).Select(columns).Updates(row).Error; err != nil {
				return m.refused(err)
			}
		}
		out, err = m.reload(ctx, tx, old)
		return err
	})
	m.answer(c, out, err)
}

func (m *mounted[T]) delete(c *gin.Context) {
	err := m.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		row, err := m.load(c, tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}))
		if err != nil {
			return err
		}
		return tx.Delete(row).Error
	})
	m.answer(c, gin.H{}, err)
}

// apply puts the client's values into row, then validates, looks for the rows it
// points to and calls the hook.
func (m *mounted[T]) apply(ctx context.Context, tx *gorm.DB, set []change, old, row *T) error {
	for _, s := range set {
		value(ctx, s.field, row).Set(s.value)
	}
	if err := m.defaults(ctx, old, row); err != nil {
		return err
	}
	if err := api.Validate(row); err != nil {
		return err
	}
	if err := m.parents(ctx, tx, old, row); err != nil {
		return err
	}
	if m.before != nil {
		return m.before(ctx, tx, old, row)
	}
	return nil
}

// parents checks that the rows exist which the client made this one belong to. It
// reads their model on tx, so a deleted row or one of another tenant is missing.
func (m *mounted[T]) parents(ctx context.Context, tx *gorm.DB, old, row *T) error {
	bad := map[string]string{}
	for _, rel := range m.schema.Relationships.BelongsTo {
		f := rel.References[0].ForeignKey
		id, empty := f.ValueOf(ctx, reflect.ValueOf(row).Elem())
		if empty || !writable(f, Create) || old != nil && same(ctx, f, old, row) {
			continue
		}
		var n int64
		key := clause.Eq{Column: column(rel.References[0].PrimaryKey.DBName), Value: id}
		if err := tx.Model(reflect.New(rel.FieldSchema.ModelType).Interface()).Where(key).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			bad[field.JSONName(f)] = "not found"
		}
	}
	return invalid(bad)
}

// defaults gives empty values the column's default. GORM does the same on
// create, but after validation and the hook, and not at all on update. A value
// that was already empty in the table stays.
func (m *mounted[T]) defaults(ctx context.Context, old, row *T) error {
	for _, f := range m.schema.Fields {
		if f.DefaultValueInterface == nil || !value(ctx, f, row).IsZero() || old != nil && value(ctx, f, old).IsZero() {
			continue
		}
		if err := f.Set(ctx, reflect.ValueOf(row).Elem(), f.DefaultValueInterface); err != nil {
			return err
		}
	}
	return nil
}

func (m *mounted[T]) diff(ctx context.Context, old, row *T) []string {
	var columns []string
	for _, f := range m.schema.Fields {
		if f.DBName != "" && !f.PrimaryKey && !same(ctx, f, old, row) {
			columns = append(columns, f.DBName)
		}
	}
	return columns
}

func same[T any](ctx context.Context, f *schema.Field, a, b *T) bool {
	return reflect.DeepEqual(value(ctx, f, a).Interface(), value(ctx, f, b).Interface())
}

// reload reads what the database stored. It ignores the scope: an action may
// move a row out of it.
func (m *mounted[T]) reload(ctx context.Context, tx *gorm.DB, row *T) (*T, error) {
	out := new(T)
	return out, tx.Where(m.matches(ctx, m.pk, row)).Take(out).Error
}

var quotedColumn = regexp.MustCompile(`(?i)column '([^']+)'`)

// refused turns a value the column cannot hold into a 422, if the client may
// write that column. Otherwise it stays a server error.
func (m *mounted[T]) refused(err error) error {
	var e *mysql.MySQLError
	if !errors.As(err, &e) {
		return err
	}
	reason := map[uint16]string{1048: "required", 1264: "out of range", 1406: "too long"}[e.Number]
	name := quotedColumn.FindStringSubmatch(e.Message)
	if reason == "" || name == nil {
		return err
	}
	if f := m.schema.FieldsByDBName[name[1]]; f != nil && writable(f, Create) {
		return api.Invalid(field.JSONName(f), reason)
	}
	return err
}
