// Package crud serves tested CRUD endpoints for a GORM model from a short
// declaration.
//
//	var Courses = crud.New[Course]().
//		Filter("level").
//		Search("title").
//		Sort("-created_at", "title").
//		BeforeSave(checkDates).
//		Action("publish", publish)
//
//	Courses.Mount(router, "/courses", db)
//
// The declaration names database columns; clients see JSON names. A client may
// write only fields tagged `crud:"write"` (create and update) or `crud:"create"`
// (create only). `binding` tags are the validation rules.
package crud

import (
	"context"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Op names an endpoint. The name of an action is also a valid Op for Use.
type Op string

const (
	List   Op = "list"   // GET path
	Get    Op = "get"    // GET path/:id
	Create Op = "create" // POST path
	Update Op = "update" // PATCH path/:id
	Delete Op = "delete" // DELETE path/:id
)

var allOps = []Op{List, Get, Create, Update, Delete}

// Resource is the declaration. Build it once, then Mount it.
type Resource[T any] struct {
	ops     []Op
	filters []string
	search  []string
	defSort string
	sorts   []string
	scope   func(*gin.Context, *gorm.DB) *gorm.DB
	use     map[Op][]gin.HandlerFunc
	before  func(ctx context.Context, tx *gorm.DB, old, row *T) error
	actions []action[T]
}

type action[T any] struct {
	name string
	run  func(ctx context.Context, tx *gorm.DB, row *T) error
}

// New declares a resource with all five endpoints.
func New[T any]() *Resource[T] {
	return &Resource[T]{ops: allOps, use: map[Op][]gin.HandlerFunc{}}
}

// Only limits the endpoints to ops. Actions are always served.
func (r *Resource[T]) Only(ops ...Op) *Resource[T] { r.ops = ops; return r }

// Filter lets a list be filtered by equality: Filter("is_active") accepts
// ?isActive=true. A value of the wrong type is a 422.
func (r *Resource[T]) Filter(columns ...string) *Resource[T] { r.filters = columns; return r }

// Search lets ?q= find a substring in any of the columns.
func (r *Resource[T]) Search(columns ...string) *Resource[T] { r.search = columns; return r }

// Sort sets the default order and the columns ?sort= accepts besides it. A "-"
// prefix means descending. Without Sort, lists are in primary key order.
func (r *Resource[T]) Sort(def string, allowed ...string) *Resource[T] {
	r.defSort, r.sorts = def, append([]string{strings.TrimPrefix(def, "-")}, allowed...)
	return r
}

// Scope limits the rows every endpoint can reach, actions included. A row
// outside is a 404. Scope does not judge the values being written: check those
// in BeforeSave. Call GORM scope functions directly, f(q), not through q.Scopes.
func (r *Resource[T]) Scope(f func(c *gin.Context, q *gorm.DB) *gorm.DB) *Resource[T] {
	r.scope = f
	return r
}

// Use runs handlers before one endpoint or action. Permission checks go here.
func (r *Resource[T]) Use(op Op, h ...gin.HandlerFunc) *Resource[T] {
	r.use[op] = append(r.use[op], h...)
	return r
}

// BeforeSave runs on create and update, inside the transaction, after the
// validation rules passed. old is nil on create. Changes to row are saved; an
// error rolls back. Return an *api.Error for anything the client should read.
func (r *Resource[T]) BeforeSave(f func(ctx context.Context, tx *gorm.DB, old, row *T) error) *Resource[T] {
	r.before = f
	return r
}

// Action serves POST path/:id/name. The row is locked, and what f changes in it
// is saved in the same transaction. BeforeSave does not run.
func (r *Resource[T]) Action(name string, f func(ctx context.Context, tx *gorm.DB, row *T) error) *Resource[T] {
	r.actions = append(r.actions, action[T]{name, f})
	return r
}

// Spec is the part of a declaration that crudtest derives its tests from.
type Spec struct {
	Ops     []Op
	Filters []string // columns
	Sorts   []string // columns, the default first; none = primary key order
	Actions []string
}

func (r *Resource[T]) Spec() Spec {
	s := Spec{Ops: slices.Clone(r.ops), Filters: slices.Clone(r.filters), Sorts: slices.Clone(r.sorts)}
	for _, a := range r.actions {
		s.Actions = append(s.Actions, a.name)
	}
	return s
}
