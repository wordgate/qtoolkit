package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() { gin.SetMode(gin.TestMode) }

func call(method, target, body string, h gin.HandlerFunc) (*httptest.ResponseRecorder, *gin.Context) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
	h(c)
	return w, c
}

func TestOK(t *testing.T) {
	w, _ := call("GET", "/", "", func(c *gin.Context) { OK(c, gin.H{"id": 1}) })
	assert.Equal(t, 200, w.Code)
	assert.JSONEq(t, `{"code":0,"data":{"id":1}}`, w.Body.String())
}

func TestList(t *testing.T) {
	w, _ := call("GET", "/", "", func(c *gin.Context) { List(c, []int{7}, Page{Page: 2, PageSize: 10, Total: 11}) })
	assert.JSONEq(t, `{"code":0,"data":{"items":[7],"pagination":{"page":2,"pageSize":10,"total":11}}}`, w.Body.String())
}

func TestAnswer(t *testing.T) {
	w, c := call("GET", "/", "", func(c *gin.Context) { Answer(c, gin.H{"id": 1}, nil) })
	assert.Equal(t, 200, w.Code)
	assert.JSONEq(t, `{"code":0,"data":{"id":1}}`, w.Body.String())
	assert.False(t, c.IsAborted())

	w, c = call("GET", "/", "", func(c *gin.Context) { Answer(c, gin.H{"id": 1}, NewError(404, "not found")) })
	assert.Equal(t, 404, w.Code)
	assert.JSONEq(t, `{"code":404,"message":"not found"}`, w.Body.String())
	assert.True(t, c.IsAborted())
}

func TestFail_HTTPStatusFromCode(t *testing.T) {
	for code, status := range map[int]int{404: 404, 403007: 403, 422: 422, 99: 500, 200: 500, 0: 500, 999: 500, 4040: 500} {
		w, c := call("GET", "/", "", func(c *gin.Context) { Fail(c, NewError(code, "m")) })
		assert.Equal(t, status, w.Code, "code %d", code)
		assert.True(t, c.IsAborted())
	}
}

func TestFail_WrappedError(t *testing.T) {
	w, _ := call("GET", "/", "", func(c *gin.Context) { Fail(c, fmt.Errorf("save: %w", Invalid("name", "required"))) })
	assert.Equal(t, 422, w.Code)
	assert.JSONEq(t, `{"code":422,"message":"invalid argument","fields":{"name":"required"}}`, w.Body.String())
}

func TestFail_UnknownErrorHidesText(t *testing.T) {
	w, c := call("GET", "/", "", func(c *gin.Context) { Fail(c, errors.New("dsn root:pw")) })
	assert.Equal(t, 500, w.Code)
	assert.JSONEq(t, `{"code":500,"message":"server error"}`, w.Body.String())
	require.Len(t, c.Errors, 1)
	assert.Contains(t, c.Errors[0].Error(), "root:pw")
}

type form struct {
	Name     string `json:"name" binding:"required,max=3"`
	OpenMode string `json:"openMode" binding:"omitempty,oneof=a b"`
	Hidden   string `json:"-" binding:"max=1"`
	Child    struct {
		City string `json:"city" binding:"max=2"`
	} `json:"child"`
}

func TestValidate_JSONFieldNames(t *testing.T) {
	f := form{Name: "long", OpenMode: "x", Hidden: "long"}
	f.Child.City = "abc"
	var e *Error
	require.ErrorAs(t, Validate(&f), &e)
	assert.Equal(t, 422, e.Code)
	assert.Equal(t, map[string]string{"name": "max=3", "openMode": "oneof=a b", "Hidden": "max=1", "child.city": "max=2"}, e.Fields)

	require.ErrorAs(t, Validate(form{}), &e)
	assert.Equal(t, map[string]string{"name": "required"}, e.Fields)
	assert.NoError(t, Validate(form{Name: "ok"}))
}

func TestPageFrom(t *testing.T) {
	for q, want := range map[string]Page{
		"":                     {Page: 1, PageSize: 10},
		"page=0&pageSize=1000": {Page: 1, PageSize: 100},
		"page=x&pageSize=-5":   {Page: 1, PageSize: 10},
		"page=3&pageSize=20":   {Page: 3, PageSize: 20},
	} {
		var got Page
		call("GET", "/?"+q, "", func(c *gin.Context) { got = PageFrom(c) })
		assert.Equal(t, want, got, q)
	}
	assert.Equal(t, 40, Page{Page: 3, PageSize: 20}.Offset())
}

func TestPageFrom_HugePageDoesNotOverflow(t *testing.T) {
	var p Page
	call("GET", "/?page=9223372036854775807&pageSize=100", "", func(c *gin.Context) { p = PageFrom(c) })
	assert.Positive(t, p.Offset())
}

func bind(body string) (form, error) {
	var f form
	var err error
	call(http.MethodPost, "/", body, func(c *gin.Context) { err = Bind(c, &f) })
	return f, err
}

func TestBind(t *testing.T) {
	f, err := bind(`{"name":"ab"}`)
	require.NoError(t, err)
	assert.Equal(t, "ab", f.Name)

	for name, c := range map[string]struct {
		body   string
		fields map[string]string
	}{
		"rule":        {`{"name":""}`, map[string]string{"name": "required"}},
		"not json":    {`{`, map[string]string{"body": "invalid JSON"}},
		"empty":       {``, map[string]string{"body": "invalid JSON"}},
		"two values":  {`{"name":"a"}{"name":"b"}`, map[string]string{"body": "invalid JSON"}},
		"wrong type":  {`{"name":1}`, map[string]string{"name": "must be string"}},
		"nested type": {`{"name":"a","child":{"city":1}}`, map[string]string{"child.city": "must be string"}},
	} {
		_, err := bind(c.body)
		var e *Error
		require.ErrorAs(t, err, &e, name)
		assert.Equal(t, 422, e.Code, name)
		assert.Equal(t, c.fields, e.Fields, name)
	}
}

func TestBind_BodyTooLarge(t *testing.T) {
	body, _ := json.Marshal(map[string]string{"name": string(bytes.Repeat([]byte("a"), MaxBody))})
	_, err := bind(string(body))
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, map[string]string{"body": "larger than 1 MiB"}, e.Fields)
}
