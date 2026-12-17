// Package api is the HTTP contract shared by qtoolkit services: one response
// envelope, one error type, validation messages and pagination.
//
//	r.POST("/courses", func(c *gin.Context) {
//		var req struct {
//			Title string `json:"title" binding:"required,max=200"`
//		}
//		if err := api.Bind(c, &req); err != nil {
//			api.Fail(c, err)
//			return
//		}
//		api.OK(c, req)
//	})
package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

const (
	defaultPageSize = 10
	maxPageSize     = 100
	maxPage         = 1_000_000_000 // keeps Offset far from overflow
)

// Error is an error the client may see. Code is an HTTP status (404) or a
// status followed by three digits (403007).
type Error struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"` // JSON field name -> broken rule
}

func (e *Error) Error() string { return e.Message }

func (e *Error) status() int {
	s := e.Code
	if s >= 100_000 {
		s /= 1000
	}
	if s < 400 || s > 599 {
		return http.StatusInternalServerError
	}
	return s
}

func NewError(code int, message string) *Error { return &Error{Code: code, Message: message} }

// Invalid reports one bad field as a 422.
func Invalid(field, reason string) *Error { return invalid(map[string]string{field: reason}) }

func invalid(fields map[string]string) *Error {
	return &Error{Code: http.StatusUnprocessableEntity, Message: "invalid argument", Fields: fields}
}

// OK answers 200 with data.
func OK(c *gin.Context, data any) { c.JSON(http.StatusOK, gin.H{"code": 0, "data": data}) }

// List answers 200 with one page of items. items must not be a nil slice: it
// would be sent as null.
func List(c *gin.Context, items any, p Page) { OK(c, gin.H{"items": items, "pagination": p}) }

// Fail answers with err and aborts. Only an *Error, wrapped or not, reaches the
// client; anything else becomes a plain 500 and is recorded in c.Errors for the
// logger.
func Fail(c *gin.Context, err error) {
	var e *Error
	if !errors.As(err, &e) {
		_ = c.Error(err)
		e = NewError(http.StatusInternalServerError, "server error")
	}
	c.AbortWithStatusJSON(e.status(), e)
}

// Answer answers with v, or with err if there is one.
func Answer(c *gin.Context, v any, err error) {
	if err != nil {
		Fail(c, err)
		return
	}
	OK(c, v)
}

type Page struct {
	Page     int   `json:"page"`
	PageSize int   `json:"pageSize"`
	Total    int64 `json:"total"`
}

// PageFrom reads ?page and ?pageSize. Missing or bad values fall back to the
// defaults (1 and 10); pageSize is capped at 100.
func PageFrom(c *gin.Context) Page {
	return Page{Page: query(c, "page", 1, maxPage), PageSize: query(c, "pageSize", defaultPageSize, maxPageSize)}
}

func query(c *gin.Context, name string, def, max int) int {
	n, err := strconv.Atoi(c.Query(name))
	if err != nil || n < 1 {
		return def
	}
	return min(n, max)
}

func (p Page) Offset() int { return (p.Page - 1) * p.PageSize }
