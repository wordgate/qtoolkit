package crudtest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	driver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
)

func init() { gin.SetMode(gin.TestMode) }

type maker struct {
	ID uint64
}

type widget struct {
	ID        uint64         `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time      `json:"createdAt" gorm:"index"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`

	Name    string     `json:"name" gorm:"size:20;not null" crud:"write" binding:"required,max=20"`
	Code    *string    `json:"code" gorm:"size:20;unique" crud:"write" binding:"omitempty,min=2"`
	Mode    string     `json:"mode" gorm:"size:20;not null;default:auto;index" crud:"write" binding:"oneof=auto manual"`
	Qty     int        `json:"qty,omitempty" gorm:"not null;default:0;index" crud:"write" binding:"max=99"`
	Limit   *int       `json:"limit" gorm:"not null;default:5" crud:"write"`
	Labels  []string   `json:"labels" gorm:"serializer:json" crud:"write"`
	StartAt time.Time  `json:"startAt" gorm:"not null;index" crud:"write"`
	EndAt   *time.Time `json:"endAt" gorm:"index" crud:"write"`
	Active  bool       `json:"active" gorm:"not null;default:false;index"`
	Owner   string     `json:"owner" gorm:"size:20;not null;index" crud:"create" binding:"required"`
	MakerID *uint64    `json:"makerId" crud:"write"`
	Maker   *maker     `json:"maker"`
}

var codes int

func valid() widget {
	codes++
	code := fmt.Sprintf("c%d", codes)
	return widget{Name: "a", Code: &code, Qty: 3, Owner: "me", StartAt: time.Now(), Labels: []string{"x"}}
}

func widgets() *crud.Resource[widget] {
	return crud.New[widget]().Filter("active", "owner", "qty", "mode", "start_at", "end_at").Sort("-created_at")
}

func TestRun_PassesOnCorrectResource(t *testing.T) {
	signIn := func(c *gin.Context) { c.Set("user", "me") }
	mine := func(c *gin.Context, q *gorm.DB) *gorm.DB { return q.Where("owner = ?", c.GetString("user")) }
	t.Run("all", func(t *testing.T) { crudtest.Run(t, widgets(), valid) })
	t.Run("signed in", func(t *testing.T) { crudtest.Run(t, widgets().Scope(mine), valid, crudtest.With(signIn)) })
	t.Run("no create", func(t *testing.T) { crudtest.Run(t, widgets().Only(crud.List, crud.Get, crud.Update), valid) })
	t.Run("create only", func(t *testing.T) { crudtest.Run(t, widgets().Only(crud.Create), valid) })
}

func answer(c *gin.Context) { c.AbortWithStatusJSON(200, gin.H{"code": 0, "data": gin.H{}}) }

func query(key, value string) gin.HandlerFunc {
	return func(c *gin.Context) {
		q := c.Request.URL.Query()
		q.Del(key)
		if value != "" {
			q.Set(key, value)
		}
		c.Request.URL.RawQuery = q.Encode()
	}
}

// lenient repairs a bad body instead of letting it be refused.
func lenient(c *gin.Context) {
	var body map[string]any
	_ = json.NewDecoder(c.Request.Body).Decode(&body)
	if name, _ := body["name"].(string); name == "" || len(name) > 20 {
		body["name"] = "filled"
	}
	if body["mode"] != "manual" {
		body["mode"] = "auto"
	}
	delete(body, "active")
	b, _ := json.Marshal(body)
	c.Request.Body = io.NopCloser(bytes.NewReader(b))
}

var faults = map[string]struct {
	resource *crud.Resource[widget]
	caught   []string
}{
	"none": {widgets(), nil},
	"hook resets qty": {
		widgets().BeforeSave(func(_ context.Context, _ *gorm.DB, _, w *widget) error { w.Qty = 0; return nil }),
		[]string{"create", "patch/qty"},
	},
	"filter dropped":       {widgets().Use(crud.List, query("owner", "")), []string{"filter/owner"}},
	"bad option ignored":   {widgets().Use(crud.List, query("mode", "")), []string{"filter/mode"}},
	"page size ignored":    {widgets().Use(crud.List, query("pageSize", "50")), []string{"list/page"}},
	"get answers anything": {widgets().Use(crud.Get, answer), []string{"get", "get/404"}},
	"delete does nothing":  {widgets().Use(crud.Delete, answer), []string{"delete"}},
	"create repairs the body": {
		widgets().Use(crud.Create, lenient),
		[]string{"required/name", "max/name", "oneof/mode", "unwritable/active"},
	},
	"update repairs the body": {
		widgets().Use(crud.Update, lenient),
		[]string{"required/name", "unwritable/active"},
	},
}

// planted names the fault to run in a child process.
func planted() string { return os.Getenv("CRUDTEST_FAULT") }

// child runs the calling test with a planted fault, in a child process because
// the failures are expected.
func child(t *testing.T, fault string) (string, error) {
	t.Helper()
	crudtest.DB(t) // skips or fails without a server
	cfg, err := driver.ParseDSN(os.Getenv("QTOOLKIT_TEST_DSN"))
	require.NoError(t, err)
	cfg.DBName += "_child" // the child recreates its database
	test, _, _ := strings.Cut(t.Name(), "/")
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v")
	cmd.Env = append(os.Environ(), "CRUDTEST_FAULT="+fault, "QTOOLKIT_TEST_DSN="+cfg.FormatDSN())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A contract test that cannot fail proves nothing: run it on broken resources.
func TestRun_CatchesBrokenResource(t *testing.T) {
	if fault := planted(); fault != "" {
		crudtest.Run(t, faults[fault].resource, valid)
		return
	}
	for name, fault := range faults {
		t.Run(name, func(t *testing.T) {
			out, err := child(t, name)
			if fault.caught == nil {
				require.NoError(t, err, "%s", out)
				assert.Contains(t, out, "not covered: code: min=2")
				return
			}
			require.Error(t, err, "%s", out)
			for _, sub := range fault.caught {
				assert.Contains(t, out, "--- FAIL: TestRun_CatchesBrokenResource/"+sub+" ", "%s", out)
			}
		})
	}
}
